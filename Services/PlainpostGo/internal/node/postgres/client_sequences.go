package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type clientSequenceStore interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type sequenceUnavailableError struct{ cause error }

func (err sequenceUnavailableError) Error() string { return sessionauth.ErrSequenceUnavailable.Error() }

func (err sequenceUnavailableError) Unwrap() error { return err.cause }

func (err sequenceUnavailableError) Is(target error) bool {
	return target == sessionauth.ErrSequenceUnavailable
}

func unavailableSequence(err error) error { return sequenceUnavailableError{cause: err} }

// Consume accepts a sequence only above this principal's durable record (or
// any sequence when there is no record), so each value is accepted at most
// once. It is intentionally one SQL command: ON CONFLICT locks the row and
// re-checks the predicate on its latest version, so concurrent exact or
// reordered requests cannot both pass, including after restart.
//
// A gap is accepted on purpose. The client signs only increasing values, and
// a Node whose database lost recent writes (a restore, a reset, a crash) must
// take the client's next value rather than wait forever for one the client
// already used. Freshness is checked before Consume, so a captured request
// can never be delivered more than once or after its five-minute window.
func (repository *Repository) Consume(ctx context.Context, principal sessionauth.Principal, sequence uint64, digest [sha256.Size]byte) error {
	store := repository.clientSequenceStore()
	if store == nil {
		return unavailableSequence(nil)
	}
	if principal.AccountID.IsZero() || principal.ClientID.IsZero() || principal.NodeID.IsZero() || principal.ClientID == principal.NodeID || principal.TrustEpoch.Uint64() == 0 || sequence == 0 {
		return sessionauth.ErrSequenceRejected
	}
	arguments := []any{principal.AccountID.String(), principal.ClientID.String(), principal.NodeID.String(), strconv.FormatUint(principal.TrustEpoch.Uint64(), 10), strconv.FormatUint(sequence, 10), digest[:]}
	accepted, err := store.Exec(ctx, `
INSERT INTO node_client_sequences(account_id,client_id,node_id,trust_epoch,last_sequence,last_request_digest)
VALUES ($1,$2,$3,$4::numeric,$5::numeric,$6)
ON CONFLICT (tenant_id,account_id,client_id,node_id,trust_epoch) DO UPDATE
SET last_sequence=EXCLUDED.last_sequence, last_request_digest=EXCLUDED.last_request_digest, updated_at=clock_timestamp()
WHERE node_client_sequences.last_sequence < EXCLUDED.last_sequence`, arguments...)
	if err != nil {
		return unavailableSequence(err)
	}
	if accepted.RowsAffected() == 1 {
		return nil
	}
	return repository.sequenceRefusal(ctx, store, arguments[:4], sequence, digest)
}

// ConsumeUnderTrust is Consume for a request authorized against the trust
// head with stamp (sessionauth.StampedSequences): one statement reads the
// stored head and consumes the sequence only when that head still carries
// stamp (its revision and payload nonce, for this account and Node). A head
// written since, by any process, consumes nothing and answers
// sessionauth.ErrTrustHeadChanged. The check runs in the statement that
// consumes, so a head change committed before it is always seen, as a
// separate stamp read before Consume saw it.
func (repository *Repository) ConsumeUnderTrust(ctx context.Context, principal sessionauth.Principal, sequence uint64, digest [sha256.Size]byte, stamp sessionauth.TrustStamp) error {
	store := repository.clientSequenceStore()
	if store == nil {
		return unavailableSequence(nil)
	}
	if principal.AccountID.IsZero() || principal.ClientID.IsZero() || principal.NodeID.IsZero() || principal.ClientID == principal.NodeID || principal.TrustEpoch.Uint64() == 0 || sequence == 0 {
		return sessionauth.ErrSequenceRejected
	}
	if stamp.Revision == 0 || stamp.Revision > math.MaxInt64 || len(stamp.Nonce) == 0 {
		return sessionauth.ErrTrustHeadChanged
	}
	arguments := []any{principal.AccountID.String(), principal.ClientID.String(), principal.NodeID.String(), strconv.FormatUint(principal.TrustEpoch.Uint64(), 10), strconv.FormatUint(sequence, 10), digest[:], int64(stamp.Revision), stamp.Nonce}
	var current, consumed bool
	err := store.QueryRow(ctx, `
WITH head AS (
  SELECT EXISTS (SELECT 1 FROM node_trust_head
    WHERE singleton AND account_id=$1::uuid AND node_id=$3::uuid AND state_revision=$7 AND payload_nonce=$8) AS current
), consumed AS (
  INSERT INTO node_client_sequences(account_id,client_id,node_id,trust_epoch,last_sequence,last_request_digest)
  SELECT $1::uuid,$2::uuid,$3::uuid,$4::numeric,$5::numeric,$6::bytea FROM head WHERE head.current
  ON CONFLICT (tenant_id,account_id,client_id,node_id,trust_epoch) DO UPDATE
  SET last_sequence=EXCLUDED.last_sequence, last_request_digest=EXCLUDED.last_request_digest, updated_at=clock_timestamp()
  WHERE node_client_sequences.last_sequence < EXCLUDED.last_sequence
  RETURNING 1
)
SELECT (SELECT current FROM head), EXISTS (SELECT 1 FROM consumed)`, arguments...).Scan(&current, &consumed)
	if err != nil {
		return unavailableSequence(err)
	}
	if !current {
		return sessionauth.ErrTrustHeadChanged
	}
	if consumed {
		return nil
	}
	return repository.sequenceRefusal(ctx, store, arguments[:4], sequence, digest)
}

// sequenceRefusal reads the stream's last record after a refused consume:
// the same request again, or a sequence at or below the last one.
func (repository *Repository) sequenceRefusal(ctx context.Context, store clientSequenceStore, stream []any, sequence uint64, digest [sha256.Size]byte) error {
	var previous uint64
	var previousDigest []byte
	err := store.QueryRow(ctx, `
SELECT last_sequence, last_request_digest FROM node_client_sequences
WHERE account_id=$1 AND client_id=$2 AND node_id=$3 AND trust_epoch=$4::numeric`, stream...).Scan(&previous, &previousDigest)
	if err != nil {
		return unavailableSequence(err)
	}
	if previous == sequence && len(previousDigest) == sha256.Size && string(previousDigest) == string(digest[:]) {
		return sessionauth.ErrSequenceAlreadyConsumed
	}
	return sessionauth.SequenceRejection{Last: previous}
}

// Reconcile is the stale-retry path: it only establishes whether this exact
// signed transcript was already consumed. It has no INSERT or UPDATE, so a
// stale unconsumed request cannot advance the sequence or reach dispatch.
func (repository *Repository) Reconcile(ctx context.Context, principal sessionauth.Principal, sequence uint64, digest [sha256.Size]byte) error {
	store := repository.clientSequenceStore()
	if store == nil {
		return unavailableSequence(nil)
	}
	if principal.AccountID.IsZero() || principal.ClientID.IsZero() || principal.NodeID.IsZero() || principal.ClientID == principal.NodeID || principal.TrustEpoch.Uint64() == 0 || sequence == 0 {
		return sessionauth.ErrSequenceRejected
	}
	arguments := []any{principal.AccountID.String(), principal.ClientID.String(), principal.NodeID.String(), strconv.FormatUint(principal.TrustEpoch.Uint64(), 10)}
	var previous uint64
	var previousDigest []byte
	err := store.QueryRow(ctx, `
SELECT last_sequence, last_request_digest FROM node_client_sequences
WHERE account_id=$1 AND client_id=$2 AND node_id=$3 AND trust_epoch=$4::numeric`, arguments...).Scan(&previous, &previousDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return sessionauth.ErrSequenceRejected
	}
	if err != nil {
		return unavailableSequence(err)
	}
	if previous == sequence && len(previousDigest) == sha256.Size && string(previousDigest) == string(digest[:]) {
		return sessionauth.ErrSequenceAlreadyConsumed
	}
	return sessionauth.ErrSequenceRejected
}

// ClientLastSeen reports, for each client of account on node, when this Node
// last accepted one of its signed requests: the newest updated_at of its
// sequence streams, over every trust epoch. Consume and ConsumeUnderTrust set
// updated_at only when a sequence is accepted, so a replay, a refused request
// or a device that lost its session never moves it.
func (repository *Repository) ClientLastSeen(ctx context.Context, account identity.AccountID, node identity.DeviceID) (map[identity.DeviceID]time.Time, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || node.IsZero() {
		return nil, unavailableSequence(nil)
	}
	rows, err := repository.pool.Query(ctx, `
SELECT client_id::text, max(updated_at) FROM node_client_sequences
WHERE account_id=$1 AND node_id=$2
GROUP BY client_id`, account.String(), node.String())
	if err != nil {
		return nil, unavailableSequence(err)
	}
	defer rows.Close()
	seen := map[identity.DeviceID]time.Time{}
	for rows.Next() {
		var client string
		var at time.Time
		if err := rows.Scan(&client, &at); err != nil {
			return nil, unavailableSequence(err)
		}
		id, err := identity.ParseDeviceID(client)
		if err != nil {
			return nil, errors.New("stored client sequence is malformed")
		}
		seen[id] = at
	}
	if err := rows.Err(); err != nil {
		return nil, unavailableSequence(err)
	}
	return seen, nil
}

func (repository *Repository) clientSequenceStore() clientSequenceStore {
	if repository == nil {
		return nil
	}
	if repository.sequenceStore != nil {
		return repository.sequenceStore
	}
	return repository.pool
}

var (
	_ sessionauth.SequenceRepository = (*Repository)(nil)
	_ sessionauth.StampedSequences   = (*Repository)(nil)
)

func IsSequenceRejected(err error) bool { return errors.Is(err, sessionauth.ErrSequenceRejected) }
