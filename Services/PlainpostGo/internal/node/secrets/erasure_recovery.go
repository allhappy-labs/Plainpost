package secrets

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

// ErasureRecovery is the only plaintext retained after account data erasure.
// It is sealed by the existing installation-envelope/master-key custody and
// contains no refresh, lease, provider, trust, endpoint, or private-key data.
type ErasureRecovery struct {
	AccountID    identity.AccountID
	TargetHandle [32]byte
	Credential   [32]byte
	Generation   uint64
}

const erasureRecoverySize = 4 + 1 + 16 + 32 + 32 + 8

func EncodeErasureRecovery(value ErasureRecovery) ([]byte, error) {
	if value.AccountID.IsZero() || value.TargetHandle == [32]byte{} || value.Credential == [32]byte{} || value.Generation == 0 {
		return nil, ErrInvalid
	}
	result := make([]byte, erasureRecoverySize)
	copy(result, []byte("PPER"))
	result[4] = 2
	account := [16]byte(value.AccountID)
	copy(result[5:21], account[:])
	copy(result[21:53], value.TargetHandle[:])
	copy(result[53:85], value.Credential[:])
	binary.BigEndian.PutUint64(result[85:93], value.Generation)
	return result, nil
}

func DecodeErasureRecovery(value []byte) (ErasureRecovery, error) {
	if len(value) != erasureRecoverySize || string(value[:4]) != "PPER" || value[4] != 2 {
		return ErasureRecovery{}, ErrCorrupt
	}
	var result ErasureRecovery
	var account [16]byte
	copy(account[:], value[5:21])
	result.AccountID = identity.AccountID(account)
	copy(result.TargetHandle[:], value[21:53])
	copy(result.Credential[:], value[53:85])
	result.Generation = binary.BigEndian.Uint64(value[85:93])
	if result.AccountID.IsZero() || result.TargetHandle == [32]byte{} || result.Credential == [32]byte{} || result.Generation == 0 {
		return ErasureRecovery{}, ErrCorrupt
	}
	return result, nil
}

// ErasureRecoveryDigest is a domain-separated, non-reversible binding for an
// exact canonical recovery document. It may be retained by the recovery owner
// after the cleanup credential itself has been wiped.
func ErasureRecoveryDigest(value ErasureRecovery) ([32]byte, error) {
	wire, err := EncodeErasureRecovery(value)
	if err != nil {
		return [32]byte{}, err
	}
	defer wipe(wipeStorePutPlaintext, wire)
	return sha256.Sum256(append([]byte("Plainpost.ErasureRecoveryDigest.v1"), wire...)), nil
}

// ReplaceInstallationDigestBoundErasureRecovery is the narrow atomic
// transform primitive. A nonzero expected digest is compared with the
// decrypted, row-locked current installation before any recovery replacement
// is committed; this keeps caller validation bound to the exact envelope.
func (s *PostgresSecretStore) ReplaceInstallationDigestBoundErasureRecovery(ctx context.Context, revision uint64, expected [32]byte, value ErasureRecovery) error {
	wire, err := EncodeErasureRecovery(value)
	if err != nil {
		return err
	}
	defer wipe(wipeStorePutPlaintext, wire)
	if expected == [32]byte{} {
		return ErrInvalid
	}
	_, err = s.installationMutation(ctx, revision, expected, wire, identity.AccountID{}, false)
	return err
}

func (s *PostgresSecretStore) LoadErasureRecovery(ctx context.Context) (ErasureRecovery, error) {
	record, err := s.LoadInstallation(ctx)
	if err != nil {
		return ErasureRecovery{}, err
	}
	defer wipe(wipeStorePutPlaintext, record.Plaintext)
	return DecodeErasureRecovery(record.Plaintext)
}

// FinalizeErasureRecovery removes only an exact, decrypted PPER envelope and
// its database key-state. Callers must retain the outer acknowledgement before
// invoking it; this store deliberately cannot acknowledge Central or remove a
// mounted/external master key.
func (s *PostgresSecretStore) FinalizeErasureRecovery(ctx context.Context, expectedDigest [32]byte) error {
	if expectedDigest == [32]byte{} {
		return ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return publicOperationError(err)
	}
	defer release()
	releaseKey, err := s.beginKeyLease(ctx)
	if err != nil {
		return publicOperationError(err)
	}
	defer releaseKey()
	for attempt := 0; attempt < 8; attempt++ {
		err = s.withTx(ctx, func(tx pgx.Tx) error {
			state, stateFound, stateErr := loadState(ctx, tx, true)
			if stateErr != nil {
				return unavailable(stateErr)
			}
			var envelope installationEnvelope
			err := tx.QueryRow(ctx, `SELECT algorithm,state_revision,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key
				FROM node_installation_state WHERE singleton=true FOR UPDATE`).Scan(&envelope.algorithm, &envelope.revision, &envelope.payloadNonce, &envelope.payloadCiphertext, &envelope.keyVersion, &envelope.wrapNonce, &envelope.wrappedDataKey)
			envelopeFound := !errors.Is(err, pgx.ErrNoRows)
			if err != nil && envelopeFound {
				return unavailable(err)
			}
			// Both records absent means a prior exact finalization committed. A
			// half-deletion is corruption, never idempotent success.
			if !stateFound && !envelopeFound && stateErr == nil {
				return nil
			}
			if !stateFound || !envelopeFound {
				return ErrConflict
			}
			if stateErr = s.validateStateLocked(state); stateErr != nil {
				return stateErr
			}
			envelope.keyVersion = KeyVersion(envelope.keyVersion)
			if envelope.keyVersion != state.active && (state.state != "rewrapping" || envelope.keyVersion != state.target) {
				return ErrCorrupt
			}
			key, ok := s.key(envelope.keyVersion)
			if !ok {
				return ErrKeyUnavailable
			}
			plaintext, openErr := openInstallationEnvelope(envelope, key)
			if openErr != nil {
				return openErr
			}
			actual, decodeErr := DecodeErasureRecovery(plaintext)
			wipe(wipeStorePutPlaintext, plaintext)
			if decodeErr != nil {
				return ErrConflict
			}
			actualDigest, digestErr := ErasureRecoveryDigest(actual)
			actual = ErasureRecovery{}
			if digestErr != nil || actualDigest != expectedDigest {
				return ErrConflict
			}
			result, deleteErr := tx.Exec(ctx, "DELETE FROM node_installation_state WHERE singleton=true")
			if deleteErr != nil || result.RowsAffected() != 1 {
				if deleteErr == nil {
					return ErrConflict
				}
				err = deleteErr
				return unavailable(err)
			}
			result, deleteErr = tx.Exec(ctx, "DELETE FROM node_secret_key_state WHERE singleton=true")
			if deleteErr != nil || result.RowsAffected() != 1 {
				if deleteErr == nil {
					return ErrConflict
				}
				err = deleteErr
				return unavailable(err)
			}
			return nil
		})
		if !errors.Is(err, errTransactionRetry) {
			break
		}
	}
	return publicOperationError(err)
}
