package postgres

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ErrDataExportTooLarge says an account's data is more than a data export may hold.
var ErrDataExportTooLarge = errors.New("data export exceeds its bound")

// LiveUserRecords lists the account's live records, kind then record ID, opened. It stops with
// ErrDataExportTooLarge as soon as the payload bytes read pass maxPayloadBytes, before it reads
// more rows or opens any payload.
func (r *Repository) LiveUserRecords(ctx context.Context, account identity.AccountID, maxPayloadBytes int) ([]userrecord.Record, error) {
	if r == nil || r.pool == nil || account.IsZero() || maxPayloadBytes < 0 {
		return nil, userrecord.ErrInvalid
	}
	rows, err := r.pool.Query(ctx, "SELECT kind,record_id,revision,payload,payload_sealed,deleted,updated_at FROM node_user_records WHERE account_id=$1 AND NOT deleted ORDER BY kind,record_id", account.String())
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	records, err := r.scanUserRecordsBounded(ctx, account, rows, maxPayloadBytes)
	if err != nil {
		return nil, err
	}
	if records == nil {
		records = []userrecord.Record{}
	}
	return records, nil
}

// ActiveScheduledJob is one scheduled or running job of any kind.
type ActiveScheduledJob struct {
	scheduler.JobView
	LogicalMailbox identity.LogicalMailboxID
}

// ActiveScheduledJobs lists the account's jobs in state scheduled or running, of every kind,
// oldest due first. It does not read payload or last_error, which hold message content.
func (r *Repository) ActiveScheduledJobs(ctx context.Context, account identity.AccountID) ([]ActiveScheduledJob, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return nil, scheduler.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT id,kind,logical_mailbox,due_at,state FROM node_scheduled_jobs
		WHERE account_id=$1 AND state IN ('scheduled','running') ORDER BY due_at,id`, account.String())
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	jobs := []ActiveScheduledJob{}
	for rows.Next() {
		var job ActiveScheduledJob
		var logical []byte
		if err := rows.Scan(&job.ID, &job.Kind, &logical, &job.DueAt, &job.State); err != nil {
			return nil, normalizeNodeError(err)
		}
		if job.LogicalMailbox, err = identity.NewLogicalMailboxID(logical); err != nil {
			return nil, mail.ErrConflict
		}
		job.DueAt = job.DueAt.UTC()
		jobs = append(jobs, job)
	}
	return jobs, normalizeNodeError(rows.Err())
}

// OpenFollowUps lists the account's follow-ups still waiting (pending or due), oldest due first.
func (r *Repository) OpenFollowUps(ctx context.Context, account identity.AccountID) ([]FollowUp, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT `+followUpColumns+` FROM node_follow_ups WHERE account_id=$1 AND state IN ('pending','due') ORDER BY due_at,follow_up_id`, account.String())
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	result := []FollowUp{}
	for rows.Next() {
		followUp, err := scanFollowUp(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, followUp)
	}
	return result, normalizeNodeError(rows.Err())
}
