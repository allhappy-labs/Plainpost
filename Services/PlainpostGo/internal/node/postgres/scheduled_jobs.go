package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Transact runs fn in one serializable transaction with the repository's
// retry policy. Scheduler handlers and features use it to change their own
// state and publish typed notifications atomically.
func (r *Repository) Transact(ctx context.Context, fn func(pgx.Tx) error) error {
	if r == nil || r.pool == nil || fn == nil {
		return mail.ErrConflict
	}
	return r.transact(ctx, fn)
}

// ApplyScheduledJobOperation applies one verified device operation exactly
// once per idempotency key. A refused change (unknown kind, a job that is no
// longer scheduled, an observer veto) is a recorded "rejected" result, not an
// error; a stale writer authority or a reused key with a different request
// is scheduler.ErrConflict.
func (r *Repository) ApplyScheduledJobOperation(ctx context.Context, account identity.AccountID, op scheduler.SignedOperation, registry *scheduler.Registry) (scheduler.OperationResult, error) {
	if r == nil || r.pool == nil || account.IsZero() || op.IdempotencyKey == "" || !scheduler.ValidJobID(op.JobID) || op.Device.IsZero() {
		return scheduler.OperationResult{}, scheduler.ErrConflict
	}
	var result scheduler.OperationResult
	err := r.transact(ctx, func(tx pgx.Tx) error {
		var storedDigest []byte
		var storedState string
		err := tx.QueryRow(ctx, "SELECT request_digest,result_state FROM node_scheduled_job_operations WHERE account_id=$1 AND idempotency_key=$2", account.String(), op.IdempotencyKey).Scan(&storedDigest, &storedState)
		if err == nil {
			if !bytes.Equal(storedDigest, op.Digest[:]) {
				return scheduler.ErrConflict
			}
			result = scheduler.OperationResult{State: storedState}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := resolveClientMutationAuthority(ctx, tx, account, op.LogicalMailbox, op.AuthorityEpoch); err != nil {
			// Only a stale or unknown writer authority is a conflict; a
			// serialization failure or lost connection must reach transact
			// unchanged so it can retry.
			if errors.Is(err, mail.ErrStaleEpoch) || errors.Is(err, mail.ErrNotFound) {
				return scheduler.ErrConflict
			}
			return err
		}
		state, err := applyScheduledJobChange(ctx, tx, account, op, registry)
		if err != nil {
			return err
		}
		result = scheduler.OperationResult{State: state}
		_, err = tx.Exec(ctx, "INSERT INTO node_scheduled_job_operations(account_id,idempotency_key,request_digest,device_id,job_id,result_state) VALUES($1,$2,$3,$4,$5,$6)", account.String(), op.IdempotencyKey, op.Digest[:], op.Device.String(), op.JobID, state)
		return err
	})
	if errors.Is(err, scheduler.ErrConflict) {
		return scheduler.OperationResult{}, scheduler.ErrConflict
	}
	return result, err
}

// applyScheduledJobChange runs the change and the feature observer under one
// savepoint, so a veto leaves no job change behind.
func applyScheduledJobChange(ctx context.Context, tx pgx.Tx, account identity.AccountID, op scheduler.SignedOperation, registry *scheduler.Registry) (string, error) {
	savepoint, err := tx.Begin(ctx)
	if err != nil {
		return "", err
	}
	applied, err := applyScheduledJobChangeIn(ctx, savepoint, account, op, registry)
	if err != nil || !applied {
		_ = savepoint.Rollback(ctx)
		if err != nil && scheduleFailureIsTransient(err) {
			return "", err
		}
		return scheduler.ResultRejected, nil
	}
	if err := savepoint.Commit(ctx); err != nil {
		return "", err
	}
	return scheduler.ResultApplied, nil
}

func applyScheduledJobChangeIn(ctx context.Context, tx pgx.Tx, account identity.AccountID, op scheduler.SignedOperation, registry *scheduler.Registry) (bool, error) {
	mailboxID := identity.EncodeLogicalMailboxID(op.LogicalMailbox)
	switch op.Operation {
	case scheduler.OperationSchedule:
		if op.DueAt == nil || !scheduler.ValidKind(op.JobKind) || !scheduler.ValidPayloadFor(op.JobKind, op.Payload) || !registry.Has(op.JobKind) {
			return false, nil
		}
		tag, err := tx.Exec(ctx, "INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING", account.String(), op.JobID, op.LogicalMailbox.Bytes(), op.JobKind, op.DueAt.UTC(), op.Payload)
		if err != nil || tag.RowsAffected() != 1 {
			return false, err
		}
		job := scheduler.Job{ID: op.JobID, AccountID: account.String(), Kind: op.JobKind, DueAt: op.DueAt.UTC(), Payload: append([]byte(nil), op.Payload...), MailboxID: mailboxID}
		return observeSchedule(ctx, tx, registry, job, func(o scheduler.ScheduleObserver) error { return o.OnScheduled(ctx, tx, job) })
	case scheduler.OperationUpdate, scheduler.OperationCancel:
		var job scheduler.Job
		var state string
		err := tx.QueryRow(ctx, "SELECT kind,due_at,payload,state FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2 AND logical_mailbox=$3 FOR UPDATE", account.String(), op.JobID, op.LogicalMailbox.Bytes()).Scan(&job.Kind, &job.DueAt, &job.Payload, &state)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !scheduler.JobChangeable(state)) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		job.ID, job.AccountID, job.MailboxID, job.DueAt = op.JobID, account.String(), mailboxID, job.DueAt.UTC()
		if op.Operation == scheduler.OperationCancel {
			if _, err := tx.Exec(ctx, "UPDATE node_scheduled_jobs SET state='cancelled',updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2", account.String(), op.JobID); err != nil {
				return false, err
			}
			return observeSchedule(ctx, tx, registry, job, func(o scheduler.ScheduleObserver) error { return o.OnCancelled(ctx, tx, job) })
		}
		if (op.DueAt == nil && op.Payload == nil) || (op.Payload != nil && !scheduler.ValidPayloadFor(job.Kind, op.Payload)) {
			return false, nil
		}
		if op.DueAt != nil {
			job.DueAt = op.DueAt.UTC()
		}
		if op.Payload != nil {
			job.Payload = append([]byte(nil), op.Payload...)
		}
		if _, err := tx.Exec(ctx, "UPDATE node_scheduled_jobs SET due_at=$3,payload=$4,attempts=0,next_attempt_at=NULL,last_error=NULL,updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2", account.String(), op.JobID, job.DueAt, []byte(job.Payload)); err != nil {
			return false, err
		}
		return observeSchedule(ctx, tx, registry, job, func(o scheduler.ScheduleObserver) error { return o.OnUpdated(ctx, tx, job) })
	default:
		return false, nil
	}
}

func observeSchedule(_ context.Context, _ pgx.Tx, registry *scheduler.Registry, job scheduler.Job, call func(scheduler.ScheduleObserver) error) (bool, error) {
	handler, ok := registry.Handler(job.Kind)
	if !ok {
		return true, nil
	}
	observer, ok := handler.(scheduler.ScheduleObserver)
	if !ok {
		return true, nil
	}
	if err := call(observer); err != nil {
		if scheduleFailureIsTransient(err) {
			return false, err
		}
		return false, nil
	}
	return true, nil
}

// scheduleFailureIsTransient reports a schedule change that failed for a reason
// that may pass (a serialization retry, a dropped connection, a key provider
// outage, or an observer's scheduler.Retryable such as a draft read that could
// not open its sealed content). It aborts the operation with no receipt, so the
// device's retry under the same idempotency key can still apply; only a veto
// is a recorded "rejected".
// A destroyed key or a sealed value that never opens is no such reason, even
// when an observer marked it Retryable: it stays a recorded rejection rather
// than an operation the device would retry for ever.
func scheduleFailureIsTransient(err error) bool {
	if scheduler.PermanentKeyError(err) {
		return false
	}
	var retry *scheduler.RetryableError
	return errors.As(err, &retry) || IsTransientError(err)
}

// ClaimDueJobs leases up to limit due jobs with FOR UPDATE SKIP LOCKED, so two
// workers never run one job. An expired lease is reclaimed; one that already
// used its last attempt is returned Exhausted for the worker to fail.
func (r *Repository) ClaimDueJobs(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int) ([]scheduler.Claim, error) {
	if r == nil || r.pool == nil || owner == "" || len(owner) > 128 || now.IsZero() || limit < 1 {
		return nil, scheduler.ErrConflict
	}
	now = now.UTC()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	var claims []scheduler.Claim
	for len(claims) < limit {
		var claim scheduler.Claim
		var logical []byte
		var attempts int
		err := tx.QueryRow(ctx, `SELECT account_id::text,id,logical_mailbox,kind,due_at,payload,attempts FROM node_scheduled_jobs
			WHERE (state='scheduled' AND due_at<=$1 AND (next_attempt_at IS NULL OR next_attempt_at<=$1)) OR (state='running' AND lease_until<=$1)
			ORDER BY due_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`, now).Scan(&claim.Job.AccountID, &claim.Job.ID, &logical, &claim.Job.Kind, &claim.Job.DueAt, &claim.Job.Payload, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, normalizeNodeError(err)
		}
		mailbox, err := identity.NewLogicalMailboxID(logical)
		if err != nil {
			return nil, err
		}
		claim.Job.MailboxID = identity.EncodeLogicalMailboxID(mailbox)
		claim.Job.DueAt = claim.Job.DueAt.UTC()
		claim.Owner = owner
		claim.LeaseUntil = now.Add(lease)
		claim.Exhausted = attempts >= scheduler.MaxAttempts
		if !claim.Exhausted {
			attempts++
		}
		claim.Job.Attempts = attempts
		if late := now.Sub(claim.Job.DueAt); late > scheduler.LateThreshold {
			claim.LateBy = late
		}
		var lateSeconds any
		if claim.LateBy > 0 {
			lateSeconds = int64(claim.LateBy / time.Second)
		}
		if _, err := tx.Exec(ctx, "UPDATE node_scheduled_jobs SET state='running',lease_owner=$3,lease_until=$4,attempts=$5,executed_at=$6,late_by_seconds=$7,updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2", claim.Job.AccountID, claim.Job.ID, owner, now.Add(lease), attempts, now, lateSeconds); err != nil {
			return nil, normalizeNodeError(err)
		}
		claims = append(claims, claim)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, normalizeNodeError(err)
	}
	return claims, nil
}

// DueJobTenants returns at most limit tenants whose runtime lease holder
// holds, unexpired, and that have a job due at now by the ClaimDueJobs
// predicate (multi mode). It needs no tenant in ctx: it reads only
// tenant IDs, through the SECURITY DEFINER plainpost_due_job_tenants, on the
// raw pool. The rebalancer keeps such tenants where they are, and
// plainpost_due_work_tenants (DueWorkTenants) asks it for the dispatcher's
// Jobs kind.
func (r *Repository) DueJobTenants(ctx context.Context, holder string, now time.Time, limit int) ([]tenant.ID, error) {
	if r == nil || r.raw == nil {
		return nil, errors.New("due job tenants: repository is not open")
	}
	if err := validTenantRuntimeHolder(holder); err != nil || now.IsZero() || limit < 1 {
		return nil, errors.New("due job tenants: invalid holder, time or limit")
	}
	rows, err := r.raw.Query(ctx, "SELECT due::text FROM plainpost_due_job_tenants($1, $2, $3) AS due", holder, now.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("due job tenants: %w", normalizeNodeError(err))
	}
	ids, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (tenant.ID, error) {
		var id string
		if err := row.Scan(&id); err != nil {
			return tenant.ID{}, err
		}
		return tenant.ParseID(id)
	})
	if err != nil {
		return nil, fmt.Errorf("due job tenants: %w", normalizeNodeError(err))
	}
	return ids, nil
}

func (r *Repository) CompleteJob(ctx context.Context, claim scheduler.Claim, _ time.Time) error {
	return r.finishJob(ctx, claim, "UPDATE node_scheduled_jobs SET state='done',lease_owner=NULL,lease_until=NULL,last_error=NULL,updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND state='running' AND lease_owner=$3 AND attempts=$4")
}

func (r *Repository) RetryJob(ctx context.Context, claim scheduler.Claim, next time.Time, reason string) error {
	return r.finishJob(ctx, claim, "UPDATE node_scheduled_jobs SET state='scheduled',lease_owner=NULL,lease_until=NULL,next_attempt_at=$5,last_error=$6,updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND state='running' AND lease_owner=$3 AND attempts=$4", next.UTC(), reason)
}

func (r *Repository) FailJob(ctx context.Context, claim scheduler.Claim, _ time.Time, reason string, observe func(context.Context, scheduler.Tx) error) error {
	return r.transact(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE node_scheduled_jobs SET state='failed',lease_owner=NULL,lease_until=NULL,last_error=$5,updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND state='running' AND lease_owner=$3 AND attempts=$4", claim.Job.AccountID, claim.Job.ID, claim.Owner, claim.Job.Attempts, reason)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return scheduler.ErrLeaseLost
		}
		if observe != nil {
			return observe(ctx, tx)
		}
		return nil
	})
}

// PendingFailureNotices reads up to limit failed jobs of the tenant in ctx whose
// FailureObserver has not run (failed by plainpost_fail_held_sends).
func (r *Repository) PendingFailureNotices(ctx context.Context, limit int) ([]scheduler.FailureNotice, error) {
	if r == nil || r.pool == nil || limit < 1 {
		return nil, scheduler.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT account_id::text,id,logical_mailbox,kind,due_at,payload,attempts,coalesce(last_error,'') FROM node_scheduled_jobs
		WHERE failure_notice_pending ORDER BY account_id,id LIMIT $1`, limit)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var notices []scheduler.FailureNotice
	for rows.Next() {
		var notice scheduler.FailureNotice
		var logical []byte
		if err := rows.Scan(&notice.Job.AccountID, &notice.Job.ID, &logical, &notice.Job.Kind, &notice.Job.DueAt, &notice.Job.Payload, &notice.Job.Attempts, &notice.Reason); err != nil {
			return nil, normalizeNodeError(err)
		}
		mailbox, err := identity.NewLogicalMailboxID(logical)
		if err != nil {
			return nil, err
		}
		notice.Job.MailboxID = identity.EncodeLogicalMailboxID(mailbox)
		notice.Job.DueAt = notice.Job.DueAt.UTC()
		notices = append(notices, notice)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return notices, nil
}

// SettleFailureNotice clears a pending notice and runs observe in the same
// transaction, so observe runs once: an error from it leaves the notice
// pending, and a notice already settled does nothing.
func (r *Repository) SettleFailureNotice(ctx context.Context, notice scheduler.FailureNotice, observe func(context.Context, scheduler.Tx) error) error {
	return r.transact(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE node_scheduled_jobs SET failure_notice_pending=false,updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND failure_notice_pending", notice.Job.AccountID, notice.Job.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 || observe == nil {
			return nil
		}
		return observe(ctx, tx)
	})
}

// RenewJobLease extends the lease of a job this claim still holds. The attempt
// count fences a claim whose lease expired and was taken again by the same owner.
func (r *Repository) RenewJobLease(ctx context.Context, claim scheduler.Claim, until time.Time) error {
	if r == nil || r.pool == nil {
		return scheduler.ErrLeaseLost
	}
	tag, err := r.pool.Exec(ctx, "UPDATE node_scheduled_jobs SET lease_until=$4,updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND state='running' AND lease_owner=$3 AND attempts=$5", claim.Job.AccountID, claim.Job.ID, claim.Owner, until.UTC(), claim.Job.Attempts)
	if err != nil {
		return normalizeNodeError(err)
	}
	if tag.RowsAffected() != 1 {
		return scheduler.ErrLeaseLost
	}
	return nil
}

// DeferJob returns a claimed job to 'scheduled', due again at next, without counting the
// attempt the claim used (scheduler.DeferredError: not ready yet, no failure).
func (r *Repository) DeferJob(ctx context.Context, claim scheduler.Claim, next time.Time, reason string) error {
	return r.finishJob(ctx, claim, "UPDATE node_scheduled_jobs SET state='scheduled',lease_owner=NULL,lease_until=NULL,attempts=GREATEST(attempts-1,0),next_attempt_at=$5,last_error=$6,updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND state='running' AND lease_owner=$3 AND attempts=$4", next.UTC(), reason)
}

// HoldExhaustedJob returns an Exhausted claim to 'scheduled' for next with its
// attempts unchanged (still MaxAttempts or more), so the next claim is Exhausted
// again and the worker retries only the failure, never the handler.
func (r *Repository) HoldExhaustedJob(ctx context.Context, claim scheduler.Claim, next time.Time, reason string) error {
	return r.finishJob(ctx, claim, "UPDATE node_scheduled_jobs SET state='scheduled',lease_owner=NULL,lease_until=NULL,next_attempt_at=$5,last_error=$6,updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND state='running' AND lease_owner=$3 AND attempts=$4", next.UTC(), reason)
}

// ReleaseJob returns a claimed job to 'scheduled' without counting the attempt
// the claim used, so a Node that shut down mid-run sends late instead of
// failing (or running out of attempts).
func (r *Repository) ReleaseJob(ctx context.Context, claim scheduler.Claim) error {
	return r.finishJob(ctx, claim, "UPDATE node_scheduled_jobs SET state='scheduled',lease_owner=NULL,lease_until=NULL,attempts=GREATEST(attempts-1,0),next_attempt_at=NULL,updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND state='running' AND lease_owner=$3 AND attempts=$4")
}

func (r *Repository) finishJob(ctx context.Context, claim scheduler.Claim, query string, extra ...any) error {
	args := append([]any{claim.Job.AccountID, claim.Job.ID, claim.Owner, claim.Job.Attempts}, extra...)
	tag, err := r.pool.Exec(ctx, query, args...)
	if err != nil {
		return normalizeNodeError(err)
	}
	if tag.RowsAffected() != 1 {
		return scheduler.ErrLeaseLost
	}
	return nil
}

// scheduledJobsFinishedLimit caps only the finished jobs a listing carries.
const scheduledJobsFinishedLimit = 500

// ScheduledJobs lists one kind's jobs for a logical mailbox, oldest due first:
// every active job (scheduled or running, the only non-terminal states the
// table's CHECK allows) with no limit, plus the most recently finished ones from the last 30 days, capped at
// scheduledJobsFinishedLimit. The finished-record cleanup (package retention) deletes finished
// jobs after its window, 7 days by default, so in practice the listing carries that much. A
// device that finds its held send gone after its time says it may have been sent (it never
// sends it again blindly). Devices reconcile against this list, so an active
// job must never be cut off; a missing scheduled send would be returned to
// Drafts while the Node still sends it.
//
// Each job carries its payload's size, and a bulk_mail job its payload's SHA-256 (the listing's summary, #46). A
// bulk_mail payload over scheduler.MaxPayloadBytes (a core bulk intent's message IDs) is not read at all
// (scheduler.ListsPayload): ten of them would pass the listing's 1 MiB response cap, and BulkMailJob reads one.
func (r *Repository) ScheduledJobs(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, kind string) ([]scheduler.JobView, error) {
	if r == nil || r.pool == nil || account.IsZero() || !scheduler.ValidKind(kind) {
		return nil, scheduler.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT id,kind,due_at,
			CASE WHEN kind=$5 AND octet_length(payload)>$6 THEN NULL ELSE payload END,
			octet_length(payload),CASE WHEN kind=$5 THEN sha256(payload) END,
			state,late_by_seconds,last_error FROM (
		SELECT id,kind,due_at,payload,state,late_by_seconds,COALESCE(last_error,'') AS last_error FROM node_scheduled_jobs
			WHERE account_id=$1 AND logical_mailbox=$2 AND kind=$3 AND state IN ('scheduled','running')
		UNION ALL
		(SELECT id,kind,due_at,payload,state,late_by_seconds,COALESCE(last_error,'') AS last_error FROM node_scheduled_jobs
			WHERE account_id=$1 AND logical_mailbox=$2 AND kind=$3 AND state IN ('done','failed','cancelled') AND updated_at > clock_timestamp() - interval '30 days'
			ORDER BY updated_at DESC,id DESC LIMIT $4)
		) listing ORDER BY due_at,id`, account.String(), logical.Bytes(), kind, scheduledJobsFinishedLimit, scheduler.KindBulkMail, scheduler.MaxPayloadBytes)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	jobs := []scheduler.JobView{}
	for rows.Next() {
		var job scheduler.JobView
		if err := rows.Scan(&job.ID, &job.Kind, &job.DueAt, &job.Payload, &job.PayloadBytes, &job.PayloadDigest, &job.State, &job.LateBySeconds, &job.LastError); err != nil {
			return nil, normalizeNodeError(err)
		}
		job.DueAt = job.DueAt.UTC()
		jobs = append(jobs, job)
	}
	return jobs, normalizeNodeError(rows.Err())
}

// ScheduledJobsAwaiting lists the account's jobs of kind not yet run:
// scheduled (parked ones included), and running ones whose lease expired (a
// runtime that stopped mid-run left them), oldest due first. A tenant's
// erase reads its pending scheduled sends with it.
func (r *Repository) ScheduledJobsAwaiting(ctx context.Context, account identity.AccountID, kind string) ([]scheduler.Job, error) {
	if r == nil || r.pool == nil || account.IsZero() || !scheduler.ValidKind(kind) {
		return nil, scheduler.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT id,logical_mailbox,due_at,payload,attempts FROM node_scheduled_jobs
		WHERE account_id=$1 AND kind=$2 AND (state='scheduled' OR (state='running' AND lease_until<=clock_timestamp())) ORDER BY due_at,id`, account.String(), kind)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var jobs []scheduler.Job
	for rows.Next() {
		job := scheduler.Job{AccountID: account.String(), Kind: kind}
		var logical []byte
		var attempts int16
		if err := rows.Scan(&job.ID, &logical, &job.DueAt, &job.Payload, &attempts); err != nil {
			return nil, normalizeNodeError(err)
		}
		mailbox, err := identity.NewLogicalMailboxID(logical)
		if err != nil {
			return nil, mail.ErrConflict
		}
		job.MailboxID, job.DueAt, job.Attempts = identity.EncodeLogicalMailboxID(mailbox), job.DueAt.UTC(), int(attempts)
		jobs = append(jobs, job)
	}
	return jobs, normalizeNodeError(rows.Err())
}

// ScheduledJobsRunning counts the account's jobs of kind that are running
// under a live lease: a run may still be under way (or a stopped runtime's
// lease has not lapsed yet), so they cannot be taken over until it expires.
func (r *Repository) ScheduledJobsRunning(ctx context.Context, account identity.AccountID, kind string) (int, error) {
	if r == nil || r.pool == nil || account.IsZero() || !scheduler.ValidKind(kind) {
		return 0, scheduler.ErrConflict
	}
	var count int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM node_scheduled_jobs WHERE account_id=$1 AND kind=$2 AND state='running' AND lease_until>clock_timestamp()`,
		account.String(), kind).Scan(&count); err != nil {
		return 0, normalizeNodeError(err)
	}
	return count, nil
}

// ScheduledSendsCreatedSince counts the account's scheduled_send jobs created at or after
// since, whatever their state now (the daily cap of spec §12.5).
func (r *Repository) ScheduledSendsCreatedSince(ctx context.Context, account identity.AccountID, since time.Time) (int, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return 0, scheduler.ErrConflict
	}
	var count int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM node_scheduled_jobs WHERE account_id=$1 AND kind=$2 AND created_at>=$3`,
		account.String(), scheduler.KindScheduledSend, since.UTC()).Scan(&count); err != nil {
		return 0, normalizeNodeError(err)
	}
	return count, nil
}

// ScheduledJobExists says whether the account has a job with this ID, in any state.
func (r *Repository) ScheduledJobExists(ctx context.Context, account identity.AccountID, jobID string) (bool, error) {
	if r == nil || r.pool == nil || account.IsZero() || !scheduler.ValidJobID(jobID) {
		return false, scheduler.ErrConflict
	}
	var exists bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2)`, account.String(), jobID).Scan(&exists); err != nil {
		return false, normalizeNodeError(err)
	}
	return exists, nil
}

// CancelAwaitingScheduledJobInTx cancels one job ScheduledJobsAwaiting lists:
// scheduled, or running with its lease expired.
func (r *Repository) CancelAwaitingScheduledJobInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) (bool, error) {
	return featureJobUpdate(ctx, tx, account, jobID, `UPDATE node_scheduled_jobs SET state='cancelled',lease_owner=NULL,lease_until=NULL,updated_at=clock_timestamp()
		WHERE account_id=$1 AND id=$2 AND (state='scheduled' OR (state='running' AND lease_until<=clock_timestamp()))`)
}

var _ scheduler.Store = (*Repository)(nil)
