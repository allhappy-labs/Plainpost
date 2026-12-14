package secrets

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// LoadInstallation opens only an existing encrypted installation singleton.
// Unlike LoadOrInitializeInstallation it cannot create installation state.
func (s *PostgresSecretStore) LoadInstallation(ctx context.Context) (InstallationRecord, error) {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return InstallationRecord{}, err
	}
	defer release()
	releaseKey, err := s.beginKeyLease(ctx)
	if err != nil {
		return InstallationRecord{}, err
	}
	defer releaseKey()
	state, err := s.state(ctx)
	if err != nil {
		return InstallationRecord{}, publicOperationError(err)
	}
	if err := s.validateStateLocked(state); err != nil {
		return InstallationRecord{}, publicOperationError(err)
	}
	var selected installationEnvelope
	err = s.pool.QueryRow(ctx, `SELECT algorithm,state_revision,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key
		FROM node_installation_state WHERE singleton=true`).Scan(&selected.algorithm, &selected.revision, &selected.payloadNonce, &selected.payloadCiphertext, &selected.keyVersion, &selected.wrapNonce, &selected.wrappedDataKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return InstallationRecord{}, ErrInstallationMissing
	}
	if err != nil {
		return InstallationRecord{}, publicOperationError(unavailable(err))
	}
	selected.keyVersion = KeyVersion(selected.keyVersion)
	if selected.keyVersion != state.active && (state.state != "rewrapping" || selected.keyVersion != state.target) {
		return InstallationRecord{}, ErrCorrupt
	}
	key, ok := s.key(selected.keyVersion)
	if !ok {
		return InstallationRecord{}, ErrKeyUnavailable
	}
	plaintext, err := openInstallationEnvelope(selected, key)
	if err != nil {
		return InstallationRecord{}, err
	}
	return InstallationRecord{Revision: selected.revision, Plaintext: plaintext}, nil
}

// LoadOrInitializeInstallation is the sole installation envelope creation
// path. The caller supplies only a closed canonical identity document; a
// concurrent first boot returns the already committed document instead.
func (s *PostgresSecretStore) LoadOrInitializeInstallation(ctx context.Context, initial []byte) (InstallationRecord, error) {
	if len(initial) == 0 || len(initial) > 131072 {
		return InstallationRecord{}, ErrInvalid
	}
	return s.installationMutation(ctx, 0, [32]byte{}, initial, identity.AccountID{}, false)
}

// CompareAndSwapInstallation replaces the singleton only at an exact revision.
func (s *PostgresSecretStore) CompareAndSwapInstallation(ctx context.Context, revision uint64, next []byte) (InstallationRecord, error) {
	if revision == 0 || len(next) == 0 || len(next) > 131072 {
		return InstallationRecord{}, ErrInvalid
	}
	return s.installationMutation(ctx, revision, [32]byte{}, next, identity.AccountID{}, false)
}

// CompareAndSwapInstallationExact replaces the singleton only when both the
// revision and the exact plaintext previously loaded by the caller still
// match. This closes delete/reinitialize revision ABA for authorization-bound
// installation mutations.
func (s *PostgresSecretStore) CompareAndSwapInstallationExact(ctx context.Context, expected InstallationRecord, next []byte) (InstallationRecord, error) {
	if expected.Revision == 0 || len(expected.Plaintext) == 0 || len(expected.Plaintext) > 131072 || len(next) == 0 || len(next) > 131072 {
		return InstallationRecord{}, ErrInvalid
	}
	digest := sha256.Sum256(expected.Plaintext)
	if digest == ([32]byte{}) {
		return InstallationRecord{}, ErrInvalid
	}
	return s.installationMutation(ctx, expected.Revision, digest, next, identity.AccountID{}, false)
}

// CommitInstallation atomically inserts the real admitted account and replaces
// pending state. It is the only transaction that may make an installation
// active; callers cannot receive a transaction handle.
func (s *PostgresSecretStore) CommitInstallation(ctx context.Context, revision uint64, account identity.AccountID, next []byte) error {
	if revision == 0 || account.IsZero() || len(next) == 0 || len(next) > 131072 {
		return ErrInvalid
	}
	_, err := s.installationMutation(ctx, revision, [32]byte{}, next, account, true)
	return err
}

func (s *PostgresSecretStore) installationMutation(ctx context.Context, expected uint64, expectedPlaintextDigest [32]byte, next []byte, account identity.AccountID, activate bool) (InstallationRecord, error) {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return InstallationRecord{}, err
	}
	defer release()
	releaseKey, err := s.beginKeyLease(ctx)
	if err != nil {
		return InstallationRecord{}, err
	}
	defer releaseKey()
	nextCopy := append([]byte(nil), next...)
	defer wipe(wipeStorePutPlaintext, nextCopy)
	var selected installationEnvelope
	var created bool
	for attempt := 0; attempt < 8; attempt++ {
		err = s.withTx(ctx, func(tx pgx.Tx) error {
			state, found, err := loadState(ctx, tx, false)
			if err := normalizeStateLoad(err, found); err != nil {
				return err
			}
			if err := s.validateStateLocked(state); err != nil {
				return err
			}
			version := state.active
			if state.state == "rewrapping" {
				version = state.target
			}
			master, ok := s.key(version)
			if !ok {
				return ErrKeyUnavailable
			}
			var previous installationEnvelope
			err = tx.QueryRow(ctx, `SELECT algorithm,state_revision,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key
				FROM node_installation_state WHERE singleton=true FOR UPDATE`).Scan(&previous.algorithm, &previous.revision, &previous.payloadNonce, &previous.payloadCiphertext, &previous.keyVersion, &previous.wrapNonce, &previous.wrappedDataKey)
			if errors.Is(err, pgx.ErrNoRows) {
				if expected != 0 {
					return ErrConflict
				}
				sealed, sealErr := sealInstallationEnvelope(1, nextCopy, version, master, s.opts.entropy)
				if sealErr != nil {
					return sealErr
				}
				selected, created = sealed, true
				_, err = tx.Exec(ctx, `INSERT INTO node_installation_state(singleton,state_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key)
					VALUES(true,$1,$2,$3,$4,$5,$6,$7)`, sealed.revision, sealed.algorithm, sealed.payloadNonce, sealed.payloadCiphertext, uint64(sealed.keyVersion), sealed.wrapNonce, sealed.wrappedDataKey)
				if isNonceConflict(err) {
					return errNonceRetry
				}
				return unavailable(err)
			}
			if err != nil {
				return unavailable(err)
			}
			previous.keyVersion = KeyVersion(previous.keyVersion)
			if previous.keyVersion != state.active && (state.state != "rewrapping" || previous.keyVersion != state.target) {
				return ErrCorrupt
			}
			if expected == 0 {
				selected = previous
				return nil
			}
			if previous.revision != expected {
				return ErrConflict
			}
			if expectedPlaintextDigest != [32]byte{} {
				previousKey, found := s.key(previous.keyVersion)
				if !found {
					return ErrKeyUnavailable
				}
				plaintext, openErr := openInstallationEnvelope(previous, previousKey)
				if openErr != nil {
					return openErr
				}
				actual := sha256.Sum256(plaintext)
				wipe(wipeStorePutPlaintext, plaintext)
				if actual != expectedPlaintextDigest {
					return ErrConflict
				}
			}
			sealed, sealErr := sealInstallationEnvelope(expected+1, nextCopy, version, master, s.opts.entropy)
			if sealErr != nil {
				return sealErr
			}
			if activate {
				if _, err = tx.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1) ON CONFLICT(tenant_id,id) DO NOTHING", account.String()); err != nil {
					return unavailable(err)
				}
				if s.opts.installationFailpoint != nil {
					if err := s.opts.installationFailpoint(afterInstallationAccountInsert); err != nil {
						return unavailable(err)
					}
				}
			}
			var updateTag pgconn.CommandTag
			updateTag, err = tx.Exec(ctx, `UPDATE node_installation_state SET state_revision=$1,algorithm=$2,payload_nonce=$3,payload_ciphertext=$4,key_version=$5,wrap_nonce=$6,wrapped_data_key=$7,updated_at=clock_timestamp()
				WHERE singleton=true AND state_revision=$8`, sealed.revision, sealed.algorithm, sealed.payloadNonce, sealed.payloadCiphertext, uint64(sealed.keyVersion), sealed.wrapNonce, sealed.wrappedDataKey, expected)
			if err != nil {
				return unavailable(err)
			}
			if err := requireSingleInstallationStateUpdate(updateTag); err != nil {
				return err
			}
			if s.opts.installationFailpoint != nil {
				if err := s.opts.installationFailpoint(afterInstallationStateRewrite); err != nil {
					return unavailable(err)
				}
			}
			selected, created = sealed, false
			return nil
		})
		if errors.Is(err, errNonceRetry) || errors.Is(err, errTransactionRetry) {
			continue
		}
		break
	}
	if err != nil {
		return InstallationRecord{}, publicOperationError(err)
	}
	if selected.revision == 0 {
		return InstallationRecord{}, ErrUnavailable
	}
	key, ok := s.key(selected.keyVersion)
	if !ok {
		return InstallationRecord{}, ErrKeyUnavailable
	}
	plaintext, err := openInstallationEnvelope(selected, key)
	if err != nil {
		return InstallationRecord{}, err
	}
	_ = created // documents the first-boot branch without widening the return API.
	return InstallationRecord{Revision: selected.revision, Plaintext: plaintext}, nil
}

func requireSingleInstallationStateUpdate(tag pgconn.CommandTag) error {
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}
