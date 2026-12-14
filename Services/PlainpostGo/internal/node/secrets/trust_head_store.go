package secrets

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/accountv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

const trustHeadAlgorithm = "aes-256-gcm+hkdf-sha256-trust-head-envelope-v1"

var trustHeadSpec = boundSingletonSpec{
	algorithm:    trustHeadAlgorithm,
	payloadLabel: "Plainpost.NodeTrustHead.Payload.v1",
	wrapLabel:    "Plainpost.NodeTrustHead.Wrap.v1",
	wrapKeyLabel: "Plainpost.NodeTrustHead.WrapKey.v1",
	// A head embeds its whole trust v2 state, up to 512 members
	// (accounttrust.MaxHeadPlaintextBytes); migration 0107 widened the row.
	maxPlaintext: MaxTrustHeadPlaintextBytes,
}

// MaxTrustHeadPlaintextBytes bounds the sealed trust head: 1 MiB, the
// node_trust_head row's bound since migration 0107.
const MaxTrustHeadPlaintextBytes = 1 << 20

// TrustHeadRecord is opaque canonical plaintext owned by the accounttrust
// package: the Node's own trusted head of the account's trust chain. The
// secret store only provides the encrypted CAS envelope and binds it to the
// activated account and local Node identity.
type TrustHeadRecord struct {
	Revision  uint64
	Plaintext []byte
	// Stamp identifies the stored ciphertext Plaintext came from; it is zero
	// on a record a write returns.
	Stamp TrustHeadStamp
}

// TrustHeadStamp identifies one stored trust head envelope: every write bumps
// the revision and seals under a fresh random payload nonce, so two loads
// that see one stamp saw one plaintext.
type TrustHeadStamp struct {
	Revision uint64
	Nonce    string
}

// TrustCommitRow is one public commit of the account's trust chain, written
// in the same transaction as the head that includes it.
type TrustCommitRow struct {
	Epoch, Revision      uint64
	CommitDigest         [32]byte
	PreviousCommitDigest *[32]byte
	CommitWire           []byte
	// EntryWire is the history entry with its evidence, or nil when the Node
	// holds only the commit. A later write may fill it in, never change it.
	EntryWire []byte
}

// ErrTrustCommitConflict means a row already holds another commit at the same
// chain position or digest. Nothing is written.
var ErrTrustCommitConflict = errors.New("node trust commit conflicts with the stored chain")

type trustHeadApply func(context.Context, pgx.Tx) error

// LoadTrustHead returns the stored trust head. found is false when none was
// ever stored, or when the stored one belongs to a different account or Node
// (an erased earlier activation); such a row is replaced by the next
// CompareAndSwapTrustHead with expected revision 0.
func (s *PostgresSecretStore) LoadTrustHead(ctx context.Context, account identity.AccountID, node identity.DeviceID) (TrustHeadRecord, bool, error) {
	revision, nonce, plain, found, err := s.loadBoundSingleton(ctx, "node_trust_head", trustHeadSpec, account, node)
	return TrustHeadRecord{Revision: revision, Plaintext: plain, Stamp: TrustHeadStamp{Revision: revision, Nonce: string(nonce)}}, found, err
}

// LoadTrustHeadStamp reads only the stored head's stamp, in one statement and
// without opening the envelope, so a caller holding the plaintext of a load
// with an equal stamp can keep it. found is false as for LoadTrustHead.
func (s *PostgresSecretStore) LoadTrustHeadStamp(ctx context.Context, account identity.AccountID, node identity.DeviceID) (TrustHeadStamp, bool, error) {
	if account.IsZero() || node.IsZero() {
		return TrustHeadStamp{}, false, ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return TrustHeadStamp{}, false, err
	}
	defer release()
	var storedAccount, storedNode string
	var revision uint64
	var nonce []byte
	err = s.pool.QueryRow(ctx, `SELECT account_id,node_id,state_revision,payload_nonce FROM node_trust_head WHERE singleton=true`).Scan(&storedAccount, &storedNode, &revision, &nonce)
	if errors.Is(err, pgx.ErrNoRows) {
		return TrustHeadStamp{}, false, nil
	}
	if err != nil {
		return TrustHeadStamp{}, false, publicOperationError(unavailable(err))
	}
	if storedAccount != account.String() || storedNode != node.String() {
		return TrustHeadStamp{}, false, nil
	}
	return TrustHeadStamp{Revision: revision, Nonce: string(nonce)}, true, nil
}

// maxTrustCommitRowBytes bounds commit_wire and entry_wire (migration 0107):
// a 512-member v2 commit and its evidence fit.
const maxTrustCommitRowBytes = accountv1.TrustLimitsV2CommitRowMaxBytesValue

// CompareAndSwapTrustHead writes next when the stored revision is expected,
// and runs apply in the same transaction. expected 0 creates the row; any
// other mismatch is ErrConflict and nothing is written.
func (s *PostgresSecretStore) CompareAndSwapTrustHead(ctx context.Context, account identity.AccountID, node identity.DeviceID, expected uint64, next []byte, commits []TrustCommitRow) (TrustHeadRecord, error) {
	return s.compareAndSwapTrustHead(ctx, account, node, expected, next, commits, nil)
}

func (s *PostgresSecretStore) compareAndSwapTrustHead(ctx context.Context, account identity.AccountID, node identity.DeviceID, expected uint64, next []byte, commits []TrustCommitRow, effects trustHeadApply) (TrustHeadRecord, error) {
	for _, row := range commits {
		if row.Epoch == 0 || row.Revision == 0 || row.Epoch > 1<<62 || row.Revision > 1<<62 || len(row.CommitWire) == 0 || len(row.CommitWire) > maxTrustCommitRowBytes || len(row.EntryWire) > maxTrustCommitRowBytes {
			return TrustHeadRecord{}, ErrInvalid
		}
	}
	apply := func(ctx context.Context, tx pgx.Tx) error {
		for _, row := range commits {
			var previous []byte
			if row.PreviousCommitDigest != nil {
				previous = row.PreviousCommitDigest[:]
			}
			var entry []byte
			if len(row.EntryWire) > 0 {
				entry = row.EntryWire
			}
			// An existing row at this position is kept; it may only gain its
			// history entry. A different digest there is a conflicting chain.
			var digest []byte
			err := tx.QueryRow(ctx, `INSERT INTO node_trust_commits(account_id,epoch,revision,commit_digest,previous_commit_digest,commit_wire,entry_wire) VALUES($1,$2,$3,$4,$5,$6,$7)
				ON CONFLICT (tenant_id,account_id,epoch,revision) DO UPDATE SET entry_wire=COALESCE(node_trust_commits.entry_wire,EXCLUDED.entry_wire)
				RETURNING commit_digest`, account.String(), int64(row.Epoch), int64(row.Revision), row.CommitDigest[:], previous, row.CommitWire, entry).Scan(&digest)
			if isNonceConflict(err) {
				return ErrTrustCommitConflict
			}
			if err != nil {
				return unavailable(err)
			}
			if !bytesEqual(digest, row.CommitDigest[:]) {
				return ErrTrustCommitConflict
			}
		}
		if effects != nil {
			return effects(ctx, tx)
		}
		return nil
	}
	revision, err := s.compareAndSwapBoundSingleton(ctx, "node_trust_head", trustHeadSpec, account, node, expected, next, apply)
	if err != nil {
		return TrustHeadRecord{}, err
	}
	return TrustHeadRecord{Revision: revision, Plaintext: append([]byte(nil), next...)}, nil
}

// TrustCommits returns the stored chain of account in order.
func (s *PostgresSecretStore) TrustCommits(ctx context.Context, account identity.AccountID) ([]TrustCommitRow, error) {
	if account.IsZero() {
		return nil, ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := s.pool.Query(ctx, `SELECT epoch,revision,commit_digest,previous_commit_digest,commit_wire,entry_wire FROM node_trust_commits WHERE account_id=$1 ORDER BY epoch,revision`, account.String())
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	var result []TrustCommitRow
	for rows.Next() {
		var row TrustCommitRow
		var epoch, revision int64
		var digest, previous []byte
		if err := rows.Scan(&epoch, &revision, &digest, &previous, &row.CommitWire, &row.EntryWire); err != nil {
			return nil, unavailable(err)
		}
		if epoch <= 0 || revision <= 0 || len(digest) != 32 || (previous != nil && len(previous) != 32) {
			return nil, ErrCorrupt
		}
		row.Epoch, row.Revision = uint64(epoch), uint64(revision)
		copy(row.CommitDigest[:], digest)
		if previous != nil {
			var value [32]byte
			copy(value[:], previous)
			row.PreviousCommitDigest = &value
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, unavailable(err)
	}
	return result, nil
}

// loadBoundSingleton reads one account- and Node-bound encrypted singleton:
// its revision, payload nonce and plaintext. table is always a package
// constant.
func (s *PostgresSecretStore) loadBoundSingleton(ctx context.Context, table string, spec boundSingletonSpec, account identity.AccountID, node identity.DeviceID) (uint64, []byte, []byte, bool, error) {
	if account.IsZero() || node.IsZero() {
		return 0, nil, nil, false, ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return 0, nil, nil, false, err
	}
	defer release()
	releaseKey, err := s.beginKeyLease(ctx)
	if err != nil {
		return 0, nil, nil, false, err
	}
	defer releaseKey()
	var selected boundSingletonEnvelope
	found := false
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		found = false
		state, stateFound, err := loadState(ctx, tx, false)
		if err := normalizeStateLoad(err, stateFound); err != nil {
			return err
		}
		if err := s.validateStateLocked(state); err != nil {
			return err
		}
		var storedAccount, storedNode string
		err = tx.QueryRow(ctx, `SELECT account_id,node_id,algorithm,state_revision,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key
			FROM `+table+` WHERE singleton=true`).Scan(&storedAccount, &storedNode, &selected.algorithm, &selected.revision, &selected.payloadNonce, &selected.payloadCiphertext, &selected.keyVersion, &selected.wrapNonce, &selected.wrappedDataKey)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return unavailable(err)
		}
		if storedAccount != account.String() || storedNode != node.String() {
			return nil
		}
		selected.keyVersion = KeyVersion(selected.keyVersion)
		if selected.keyVersion != state.active && (state.state != "rewrapping" || selected.keyVersion != state.target) {
			return ErrCorrupt
		}
		found = true
		return nil
	})
	if err != nil {
		return 0, nil, nil, false, publicOperationError(err)
	}
	if !found {
		return 0, nil, nil, false, nil
	}
	key, ok := s.key(selected.keyVersion)
	if !ok {
		return 0, nil, nil, false, ErrKeyUnavailable
	}
	plain, err := openBoundSingletonEnvelope(spec, selected, account, node, key)
	if err != nil {
		return 0, nil, nil, false, err
	}
	return selected.revision, selected.payloadNonce, plain, true, nil
}

// compareAndSwapBoundSingleton is the shared CAS writer for account- and
// Node-bound encrypted singletons. table is always a package constant.
func (s *PostgresSecretStore) compareAndSwapBoundSingleton(ctx context.Context, table string, spec boundSingletonSpec, account identity.AccountID, node identity.DeviceID, expected uint64, next []byte, apply trustHeadApply) (uint64, error) {
	if account.IsZero() || node.IsZero() || len(next) == 0 || len(next) > spec.maxPlaintext {
		return 0, ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	releaseKey, err := s.beginKeyLease(ctx)
	if err != nil {
		return 0, err
	}
	defer releaseKey()
	copyNext := append([]byte(nil), next...)
	defer wipe(wipeStorePutPlaintext, copyNext)
	var selected boundSingletonEnvelope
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
			var storedAccount, storedNode string
			var storedRevision uint64
			err = tx.QueryRow(ctx, `SELECT account_id,node_id,state_revision FROM `+table+` WHERE singleton=true FOR UPDATE`).Scan(&storedAccount, &storedNode, &storedRevision)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return unavailable(err)
			}
			exists := err == nil
			sameBinding := exists && storedAccount == account.String() && storedNode == node.String()
			revision := expected + 1
			switch {
			case !exists && expected == 0:
			case exists && !sameBinding && expected == 0:
				// A previous activation's row can never be opened under this
				// account/Node binding; it is replaced, not resumed.
				if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE singleton=true`); err != nil {
					return unavailable(err)
				}
				exists = false
			case sameBinding && storedRevision == expected && expected != 0:
			default:
				return ErrConflict
			}
			if apply != nil {
				if err := apply(ctx, tx); err != nil {
					return err
				}
			}
			sealed, sealErr := sealBoundSingletonEnvelope(spec, revision, copyNext, account, node, version, master, s.opts.entropy)
			if sealErr != nil {
				return sealErr
			}
			if !exists {
				_, err = tx.Exec(ctx, `INSERT INTO `+table+`(singleton,account_id,node_id,state_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key)
					VALUES(true,$1,$2,$3,$4,$5,$6,$7,$8,$9)`, account.String(), node.String(), sealed.revision, sealed.algorithm, sealed.payloadNonce, sealed.payloadCiphertext, uint64(sealed.keyVersion), sealed.wrapNonce, sealed.wrappedDataKey)
			} else {
				_, err = tx.Exec(ctx, `UPDATE `+table+` SET state_revision=$1,algorithm=$2,payload_nonce=$3,payload_ciphertext=$4,key_version=$5,wrap_nonce=$6,wrapped_data_key=$7,updated_at=clock_timestamp()
					WHERE singleton=true AND state_revision=$8`, sealed.revision, sealed.algorithm, sealed.payloadNonce, sealed.payloadCiphertext, uint64(sealed.keyVersion), sealed.wrapNonce, sealed.wrappedDataKey, expected)
			}
			if isNonceConflict(err) {
				return errNonceRetry
			}
			if err != nil {
				return unavailable(err)
			}
			selected = sealed
			return nil
		})
		if errors.Is(err, errNonceRetry) || errors.Is(err, errTransactionRetry) {
			continue
		}
		break
	}
	if err != nil {
		return 0, publicOperationError(err)
	}
	return selected.revision, nil
}

// rewrapBoundSingletonLocked moves one bound singleton envelope, if any, from
// the active key generation to target inside a rotation batch. table is
// always a package constant.
func (s *PostgresSecretStore) rewrapBoundSingletonLocked(ctx context.Context, tx pgx.Tx, table string, spec boundSingletonSpec, active, target KeyVersion, oldKey, newKey *[32]byte) (bool, error) {
	var envelope boundSingletonEnvelope
	var storedAccount, storedNode string
	err := tx.QueryRow(ctx, `SELECT account_id,node_id,algorithm,state_revision,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key
		FROM `+table+` WHERE singleton=true AND key_version=$1 FOR UPDATE`, uint64(active)).Scan(&storedAccount, &storedNode, &envelope.algorithm, &envelope.revision, &envelope.payloadNonce, &envelope.payloadCiphertext, &envelope.keyVersion, &envelope.wrapNonce, &envelope.wrappedDataKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, unavailable(err)
	}
	accountID, accountErr := identity.ParseAccountID(storedAccount)
	nodeID, nodeErr := identity.ParseDeviceID(storedNode)
	if accountErr != nil || nodeErr != nil {
		return false, ErrCorrupt
	}
	envelope.keyVersion = KeyVersion(envelope.keyVersion)
	next, err := rewrapBoundSingletonEnvelope(spec, envelope, accountID, nodeID, oldKey, target, newKey, s.opts.entropy)
	if err != nil {
		return false, err
	}
	defer wipe(wipeStoreRotationWrapNonce, next.wrapNonce)
	defer wipe(wipeStoreRotationWrappedKey, next.wrappedDataKey)
	_, err = tx.Exec(ctx, "UPDATE "+table+" SET key_version=$1,wrap_nonce=$2,wrapped_data_key=$3,updated_at=clock_timestamp() WHERE singleton=true AND state_revision=$4", uint64(target), next.wrapNonce, next.wrappedDataKey, envelope.revision)
	if isNonceConflict(err) {
		return false, errNonceRetry
	}
	if err != nil {
		return false, unavailable(err)
	}
	return true, nil
}
