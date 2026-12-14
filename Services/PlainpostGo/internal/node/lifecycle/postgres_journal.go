package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenantdb"
)

const cleanupJournalTimeout = 5 * time.Second

// PostgresJournal is the host-authoritative checkpoint owner. It stores only
// the authenticated anti-resurrection receipt; the cleanup credential remains
// solely inside the encrypted installation document.
type PostgresJournal struct {
	pool tenantdb.DB
	// base is the detached construction context (context.WithoutCancel).
	// Journal takes no context, so Load and Save run on it and keep the
	// constructing caller's tenant.
	base context.Context
}

func NewPostgresJournal(ctx context.Context, pool tenantdb.DB) (*PostgresJournal, error) {
	if ctx == nil || pool == nil {
		return nil, errors.New("cleanup checkpoint repository is unavailable")
	}
	return &PostgresJournal{pool: pool, base: context.WithoutCancel(ctx)}, nil
}

var _ Journal = (*PostgresJournal)(nil)

// PostgresEraseJournal stores the independently authenticated inner erase
// record. Record authentication is verified by the saga's process-local
// capability; neither credentials nor account identifiers are journal fields.
type PostgresEraseJournal struct {
	pool tenantdb.DB
}

// NewPostgresEraseJournal takes ctx like NewPostgresJournal, so both journals
// are built inside the caller's tenant. Every EraseJournal method takes its
// own context, so none needs a detached base.
func NewPostgresEraseJournal(ctx context.Context, pool tenantdb.DB) (*PostgresEraseJournal, error) {
	if ctx == nil || pool == nil {
		return nil, errors.New("erase journal configuration is invalid")
	}
	return &PostgresEraseJournal{pool: pool}, nil
}

var _ EraseJournal = (*PostgresEraseJournal)(nil)

func (journal *PostgresEraseJournal) Load(ctx context.Context) (*EraseRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if journal == nil || journal.pool == nil || ctx == nil {
		return nil, ErrUnavailable
	}
	bounded, cancel := context.WithTimeout(ctx, cleanupJournalTimeout)
	defer cancel()
	value, err := loadEraseRecord(bounded, journal.pool)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || !validStoredEraseRecord(value) {
		return nil, ErrConflict
	}
	return &value, nil
}

func (journal *PostgresEraseJournal) Save(ctx context.Context, next EraseRecord) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if journal == nil || journal.pool == nil || ctx == nil || next.Generation > math.MaxInt64 || !validStoredEraseRecord(next) {
		return ErrConflict
	}
	for attempt := 0; attempt < 4; attempt++ {
		err := journal.saveErase(ctx, next)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil || !retryableCheckpointError(err) || attempt == 3 {
			return err
		}
	}
	return ErrUnavailable
}

func (journal *PostgresEraseJournal) saveErase(parent context.Context, next EraseRecord) error {
	ctx, cancel := context.WithTimeout(parent, cleanupJournalTimeout)
	defer cancel()
	tx, err := journal.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return ErrUnavailable
	}
	defer tx.Rollback(ctx)
	current, err := loadEraseRecord(ctx, tx)
	if errors.Is(err, pgx.ErrNoRows) {
		if next.Phase != ErasePhasePrepared {
			return ErrConflict
		}
		_, err = tx.Exec(ctx, `INSERT INTO node_erase_journal
            (singleton,version,target_handle,deletion_generation,phase,repository_digest,result_digest,outer_result_digest,operator_action_required,authentication_tag,updated_at)
            VALUES(TRUE,$1,$2,$3,$4,$5,$6,$7,$8,$9,clock_timestamp())`,
			next.Version, next.TargetHandle[:], int64(next.Generation), string(next.Phase), next.RepositoryDigest[:], next.ResultDigest[:], next.OuterResultDigest[:], next.OperatorAction, next.AuthenticationTag[:])
		if err != nil {
			return classifyCheckpointError(err)
		}
	} else if err != nil || !validStoredEraseRecord(current) {
		return ErrConflict
	} else if current != next {
		if current.Version != next.Version || current.TargetHandle != next.TargetHandle || current.Generation != next.Generation || !nextEraseRecord(current, next) {
			return ErrConflict
		}
		// Same key predicate as loadEraseRecord, so the write stays on the
		// tenant's (tenant_id, singleton) row for a role that bypasses RLS.
		_, err = tx.Exec(ctx, `UPDATE node_erase_journal SET
            phase=$1,repository_digest=$2,result_digest=$3,outer_result_digest=$4,operator_action_required=$5,authentication_tag=$6,updated_at=clock_timestamp()
            WHERE tenant_id=plainpost_current_tenant() AND singleton=TRUE`, string(next.Phase), next.RepositoryDigest[:], next.ResultDigest[:], next.OuterResultDigest[:], next.OperatorAction, next.AuthenticationTag[:])
		if err != nil {
			return classifyCheckpointError(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return classifyCheckpointError(err)
	}
	return nil
}

func validStoredEraseRecord(value EraseRecord) bool {
	if value.Version != 1 || value.TargetHandle == [32]byte{} || value.Generation == 0 || value.AuthenticationTag == [32]byte{} || !validErasePhase(value.Phase) {
		return false
	}
	if value.Phase == ErasePhasePrepared || value.Phase == ErasePhaseWritersStopped || value.Phase == ErasePhaseAttachmentsPurged {
		return value.RepositoryDigest == [32]byte{} && value.ResultDigest == [32]byte{} && value.OuterResultDigest == [32]byte{} && !value.OperatorAction
	}
	if value.RepositoryDigest == [32]byte{} {
		return false
	}
	if value.Phase == ErasePhaseDatabasePurged || value.Phase == ErasePhaseSecretsPurged {
		return value.ResultDigest == [32]byte{} && value.OuterResultDigest == [32]byte{} && !value.OperatorAction
	}
	if value.ResultDigest == [32]byte{} {
		return false
	}
	return (value.Phase != ErasePhaseAcknowledged) == (value.OuterResultDigest == [32]byte{})
}

// loadEraseRecord names the tenant explicitly, as loadCheckpoint does: RLS
// adds the predicate for the Node role, but a role that bypasses RLS would
// otherwise read another tenant's row.
func loadEraseRecord(ctx context.Context, query checkpointQuerier) (EraseRecord, error) {
	var value EraseRecord
	var target, repository, result, outer, tag []byte
	var generation int64
	err := query.QueryRow(ctx, `SELECT version,target_handle,deletion_generation,phase,repository_digest,result_digest,outer_result_digest,operator_action_required,authentication_tag
        FROM node_erase_journal WHERE tenant_id=plainpost_current_tenant() AND singleton=TRUE FOR UPDATE`).Scan(&value.Version, &target, &generation, &value.Phase, &repository, &result, &outer, &value.OperatorAction, &tag)
	if err != nil {
		return EraseRecord{}, err
	}
	if generation <= 0 || len(target) != 32 || len(repository) != 32 || len(result) != 32 || len(outer) != 32 || len(tag) != 32 {
		return EraseRecord{}, ErrConflict
	}
	value.Generation = uint64(generation)
	copy(value.TargetHandle[:], target)
	copy(value.RepositoryDigest[:], repository)
	copy(value.ResultDigest[:], result)
	copy(value.OuterResultDigest[:], outer)
	copy(value.AuthenticationTag[:], tag)
	return value, nil
}

// nextEraseRecord allows the next phase, or, at backups_purged and
// receipt_written, the saga rewriting the operator obligation once the
// operator attested (or a new external copy appeared): same phase and purge,
// another obligation and result.
func nextEraseRecord(current, next EraseRecord) bool {
	if nextErasePhase(current.Phase, next.Phase) {
		return true
	}
	return current.Phase == next.Phase && (next.Phase == ErasePhaseBackupsPurged || next.Phase == ErasePhaseReceiptWritten) && current.RepositoryDigest == next.RepositoryDigest && current.OuterResultDigest == next.OuterResultDigest && current.OperatorAction != next.OperatorAction
}

func nextErasePhase(current, next ErasePhase) bool {
	return current == ErasePhasePrepared && next == ErasePhaseWritersStopped ||
		current == ErasePhaseWritersStopped && next == ErasePhaseAttachmentsPurged ||
		current == ErasePhaseAttachmentsPurged && next == ErasePhaseDatabasePurged ||
		current == ErasePhaseDatabasePurged && next == ErasePhaseSecretsPurged ||
		current == ErasePhaseSecretsPurged && next == ErasePhaseBackupsPurged ||
		current == ErasePhaseBackupsPurged && next == ErasePhaseReceiptWritten ||
		current == ErasePhaseReceiptWritten && next == ErasePhaseAcknowledged
}

func (journal *PostgresJournal) Load() (*Checkpoint, error) {
	if journal == nil || journal.pool == nil || journal.base == nil {
		return nil, ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(journal.base, cleanupJournalTimeout)
	defer cancel()
	checkpoint, err := loadCheckpoint(ctx, journal.pool)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil || !validStoredCheckpoint(checkpoint) {
		return nil, ErrConflict
	}
	return &checkpoint, nil
}

func (journal *PostgresJournal) Save(next Checkpoint) error {
	if journal == nil || journal.pool == nil || journal.base == nil || !validStoredCheckpoint(next) {
		return ErrConflict
	}
	for attempt := 0; attempt != 4; attempt++ {
		if err := journal.save(next); err == nil {
			return nil
		} else if !retryableCheckpointError(err) || attempt == 3 {
			return err
		}
	}
	return ErrUnavailable
}

func (journal *PostgresJournal) save(next Checkpoint) error {
	ctx, cancel := context.WithTimeout(journal.base, cleanupJournalTimeout)
	defer cancel()
	tx, err := journal.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return ErrUnavailable
	}
	defer tx.Rollback(ctx)
	current, err := loadCheckpoint(ctx, tx)
	if errors.Is(err, pgx.ErrNoRows) {
		if next.Phase != PhasePrepared {
			return ErrConflict
		}
		_, err = tx.Exec(ctx, `INSERT INTO node_cleanup_checkpoint
            (singleton,version,target_handle,deletion_generation,phase,result_digest,authentication_tag,updated_at)
            VALUES(TRUE,$1,$2,$3,$4,$5,$6,clock_timestamp())`, next.Version, next.TargetHandle[:], int64(next.Generation), string(next.Phase), next.ResultDigest[:], next.AuthenticationTag[:])
		if err != nil {
			return classifyCheckpointError(err)
		}
	} else if err != nil || !validStoredCheckpoint(current) {
		return ErrConflict
	} else if current == next {
		// Exact replays are durable no-ops and do not move the timestamp.
	} else {
		if current.Version != next.Version || current.TargetHandle != next.TargetHandle || current.Generation != next.Generation || !nextCheckpoint(current, next) {
			return ErrConflict
		}
		// Same key predicate as loadCheckpoint, so the write stays on the
		// tenant's (tenant_id, singleton) row for a role that bypasses RLS.
		_, err = tx.Exec(ctx, `UPDATE node_cleanup_checkpoint
            SET phase=$1,result_digest=$2,authentication_tag=$3,updated_at=clock_timestamp()
            WHERE tenant_id=plainpost_current_tenant() AND singleton=TRUE`, string(next.Phase), next.ResultDigest[:], next.AuthenticationTag[:])
		if err != nil {
			return classifyCheckpointError(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return classifyCheckpointError(err)
	}
	return nil
}

type checkpointQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// loadCheckpoint names the tenant explicitly: RLS adds
// the same predicate for the Node role, but a role that bypasses RLS would
// otherwise scan the whole relation, and under SERIALIZABLE that relation-level
// read conflicts every concurrent first save (40001). The predicate keeps the
// read on the (tenant_id, singleton) key.
func loadCheckpoint(ctx context.Context, query checkpointQuerier) (Checkpoint, error) {
	var value Checkpoint
	var handle, digest, tag []byte
	var generation int64
	err := query.QueryRow(ctx, `SELECT version,target_handle,deletion_generation,phase,result_digest,authentication_tag
        FROM node_cleanup_checkpoint WHERE tenant_id=plainpost_current_tenant() AND singleton=TRUE FOR UPDATE`).Scan(&value.Version, &handle, &generation, &value.Phase, &digest, &tag)
	if err != nil {
		return Checkpoint{}, err
	}
	if generation <= 0 || len(handle) != 32 || len(digest) != 32 || len(tag) != 32 {
		return Checkpoint{}, ErrConflict
	}
	value.Generation = uint64(generation)
	copy(value.TargetHandle[:], handle)
	copy(value.ResultDigest[:], digest)
	copy(value.AuthenticationTag[:], tag)
	return value, nil
}

func validStoredCheckpoint(value Checkpoint) bool {
	if value.Version != 1 || value.TargetHandle == [32]byte{} || value.Generation == 0 || value.AuthenticationTag == [32]byte{} || !validPhase(value.Phase) {
		return false
	}
	return (value.Phase == PhasePurged || value.Phase == PhaseAcknowledged) == (value.ResultDigest != [32]byte{})
}

// nextCheckpoint allows the next phase, or rebinding a purged checkpoint to
// the inner saga's rewritten result (after an external-copy attestation).
func nextCheckpoint(current, next Checkpoint) bool {
	if nextCheckpointPhase(current.Phase, next.Phase) {
		return true
	}
	return current.Phase == PhasePurged && next.Phase == PhasePurged && next.ResultDigest != [32]byte{} && next.ResultDigest != current.ResultDigest
}

func nextCheckpointPhase(current, next Phase) bool {
	return current == PhasePrepared && next == PhaseStopped || current == PhaseStopped && next == PhasePurged || current == PhasePurged && next == PhaseAcknowledged
}

func classifyCheckpointError(err error) error {
	var databaseError *pgconn.PgError
	if errors.As(err, &databaseError) && (databaseError.Code == "23505" || databaseError.Code == "40001") {
		return fmt.Errorf("retry cleanup checkpoint: %w", err)
	}
	return ErrUnavailable
}

func retryableCheckpointError(err error) bool {
	var databaseError *pgconn.PgError
	return errors.As(err, &databaseError) && (databaseError.Code == "23505" || databaseError.Code == "40001")
}
