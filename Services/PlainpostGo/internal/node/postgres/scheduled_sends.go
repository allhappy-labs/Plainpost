package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	ScheduledSendSending   = "sending"
	ScheduledSendSent      = "sent"
	ScheduledSendUncertain = "uncertain"
	ScheduledSendFailed    = "failed"
)

type ScheduledSendRecord struct {
	JobID           string
	DraftID         mail.DraftID
	SendingRevision uint64
	State           string
	BeganAt         time.Time // when BeginScheduledSend ran: the send's lateness is BeganAt - due
	Reason          string    // the user-facing reason FinishScheduledSend was given ("" when sent)
}

const scheduledSendColumns = `job_id,draft_id,sending_revision,state,began_at,reason`

// scheduledSendHolderQuery lists the active scheduled_send jobs of a draft's own mailbox, in
// due order. It is served by the partial index node_scheduled_jobs_active_sends (0051).
const scheduledSendHolderQuery = `
		SELECT j.id, j.due_at, j.payload FROM node_scheduled_jobs j
		JOIN node_drafts d ON d.account_id=j.account_id AND d.id=$2 AND d.logical_mailbox=j.logical_mailbox
		WHERE j.account_id=$1 AND j.kind='scheduled_send' AND j.state IN ('scheduled','running')
		ORDER BY j.due_at, j.id`

// ScheduledSendHolder returns the scheduled_send job holding a draft: one that is scheduled
// or running, in the draft's own logical mailbox. Candidate rows are chosen in SQL by kind,
// state and mailbox only; the payload is decoded here, so a row whose payload cannot be read
// (which the scheduler refuses to accept, but must never be able to break this query) is
// skipped and logged instead of failing every draft read on the account.
func (r *Repository) ScheduledSendHolder(ctx context.Context, account identity.AccountID, draft mail.DraftID) (string, bool, error) {
	jobID, _, held, err := r.ScheduledSendHoldDue(ctx, account, draft)
	return jobID, held, err
}

// ScheduledSendHoldDue is ScheduledSendHolder with the holding job's due time: a reminder
// waiting for that send must come due after it.
func (r *Repository) ScheduledSendHoldDue(ctx context.Context, account identity.AccountID, draft mail.DraftID) (string, time.Time, bool, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || draft.Validate() != nil {
		return "", time.Time{}, false, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, scheduledSendHolderQuery, account.String(), string(draft))
	if err != nil {
		return "", time.Time{}, false, normalizeNodeError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var jobID string
		var due time.Time
		var payload []byte
		if err := rows.Scan(&jobID, &due, &payload); err != nil {
			return "", time.Time{}, false, normalizeNodeError(err)
		}
		var decoded struct {
			DraftID string `json:"draft_id"`
		}
		if json.Unmarshal(payload, &decoded) != nil {
			slog.Warn("node scheduled_send job has an unreadable payload; ignored when finding a draft's hold", "job", jobID)
			continue
		}
		if decoded.DraftID == string(draft) {
			return jobID, due.UTC(), true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", time.Time{}, false, normalizeNodeError(err)
	}
	return "", time.Time{}, false, nil
}

func (r *Repository) ScheduledSendRecordByJob(ctx context.Context, account identity.AccountID, jobID string) (ScheduledSendRecord, error) {
	if r == nil || r.pool == nil || account.IsZero() || jobID == "" {
		return ScheduledSendRecord{}, mail.ErrConflict
	}
	return scanScheduledSend(r.pool.QueryRow(ctx, `SELECT `+scheduledSendColumns+` FROM node_scheduled_sends WHERE account_id=$1 AND job_id=$2`, account.String(), jobID))
}

func scanScheduledSend(row pgx.Row) (ScheduledSendRecord, error) {
	var record ScheduledSendRecord
	var draft string
	err := row.Scan(&record.JobID, &draft, &record.SendingRevision, &record.State, &record.BeganAt, &record.Reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return ScheduledSendRecord{}, mail.ErrNotFound
	}
	if err != nil {
		return ScheduledSendRecord{}, normalizeNodeError(err)
	}
	record.DraftID = mail.DraftID(draft)
	record.BeganAt = record.BeganAt.UTC()
	return record, nil
}

// ErrScheduledSendHeld refuses a Begin whose tenant is paused or suspended, or
// whose job a resume has failed: a claim made before a pause never submits after it.
var ErrScheduledSendHeld = errors.New("scheduled send is held by a pause")

// checkSendMayBegin is the last gate before the provider. It locks the job, so a
// resume's failing and this Begin's journal row have an order. A job with no row
// is a caller that holds none. Single mode has no lifecycle to read.
func (r *Repository) checkSendMayBegin(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) error {
	var state string
	err := tx.QueryRow(ctx, `SELECT state FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2 FOR UPDATE`, account.String(), jobID).Scan(&state)
	switch {
	case err == nil && state == "failed":
		return ErrScheduledSendHeld
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	id, ok := tenant.IDFrom(ctx)
	if !ok {
		return nil
	}
	var lifecycle string
	err = tx.QueryRow(ctx, `SELECT lifecycle FROM plainpost_tenant_record_by_id($1)`, id.String()).Scan(&lifecycle)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if lifecycle == string(tenant.Paused) || lifecycle == string(tenant.Suspended) {
		return ErrScheduledSendHeld
	}
	return nil
}

// BeginScheduledSend moves the draft appended → send_pending and records "sending" in one
// transaction, before any provider I/O. mail.ErrConflict means the draft is no longer
// appended at draft.Revision (a save or another send got there first).
func (r *Repository) BeginScheduledSend(ctx context.Context, account identity.AccountID, jobID string, draft mail.Draft, now time.Time) (mail.Draft, error) {
	if r == nil || r.pool == nil || account.IsZero() || jobID == "" {
		return mail.Draft{}, mail.ErrConflict
	}
	var sending mail.Draft
	err := r.transact(ctx, func(tx pgx.Tx) error {
		if err := r.checkSendMayBegin(ctx, tx, account, jobID); err != nil {
			return err
		}
		current, err := r.readDraftTx(ctx, tx, account, draft.ID, true)
		if err != nil {
			return err
		}
		if current.Revision != draft.Revision || current.SyncState != mail.DraftAppended || current.DeletedAt != nil || current.ProviderRef == nil {
			return mail.ErrConflict
		}
		next := current.Clone()
		next.Revision++
		next.SyncState = mail.DraftSendPending
		next.UpdatedAt = now
		if err := r.updateDraftTx(ctx, tx, account, next, current); err != nil {
			if errors.Is(err, mail.ErrRevisionMismatch) {
				return mail.ErrConflict
			}
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO node_scheduled_sends(account_id,job_id,draft_id,sending_revision,state,began_at) VALUES($1,$2,$3,$4,'sending',$5)`,
			account.String(), jobID, string(next.ID), next.Revision, now.UTC()); err != nil {
			return err
		}
		sending = next
		return nil
	})
	if errors.Is(err, ErrScheduledSendHeld) {
		return mail.Draft{}, ErrScheduledSendHeld
	}
	if err != nil {
		return mail.Draft{}, normalizeNodeError(err)
	}
	return sending, nil
}

// FinishScheduledSend settles a "sending" record from the provider outcome, with the draft
// transitions a signed send makes (finalizeDraftChildTransition): applied → delete_pending,
// uncertain → send_uncertain, refused → appended. reason is the user-facing text kept with the
// row, so a later run reports the same refusal.
func (r *Repository) FinishScheduledSend(ctx context.Context, account identity.AccountID, jobID string, outcome provider.OperationOutcome, reason string, now time.Time) error {
	if r == nil || r.pool == nil || account.IsZero() || jobID == "" {
		return mail.ErrConflict
	}
	return normalizeNodeError(r.transact(ctx, func(tx pgx.Tx) error {
		record, err := scanScheduledSend(tx.QueryRow(ctx, `SELECT `+scheduledSendColumns+` FROM node_scheduled_sends WHERE account_id=$1 AND job_id=$2 FOR UPDATE`, account.String(), jobID))
		if err != nil || record.State != ScheduledSendSending {
			return err
		}
		current, err := r.readDraftTx(ctx, tx, account, record.DraftID, true)
		if err != nil {
			return err
		}
		if current.Revision != record.SendingRevision || current.SyncState != mail.DraftSendPending {
			return mail.ErrConflict
		}
		next := current.Clone()
		next.Revision++
		next.UpdatedAt = now
		state := ScheduledSendFailed
		switch outcome.State {
		case provider.OutcomeApplied:
			deletedAt := now
			next.SyncState, next.DeletedAt, state = mail.DraftDeletePending, &deletedAt, ScheduledSendSent
		case provider.OutcomeDeliveryUncertain:
			next.SyncState, state = mail.DraftSendUncertain, ScheduledSendUncertain
		default:
			next.SyncState = mail.DraftAppended
		}
		if err := r.updateDraftTx(ctx, tx, account, next, current); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE node_scheduled_sends SET state=$3, reason=$4, updated_at=clock_timestamp() WHERE account_id=$1 AND job_id=$2`, account.String(), jobID, state, truncateUTF8(reason, 512))
		return err
	}))
}

// AbortScheduledSend undoes BeginScheduledSend when nothing reached the provider.
func (r *Repository) AbortScheduledSend(ctx context.Context, account identity.AccountID, jobID string, now time.Time) error {
	if r == nil || r.pool == nil || account.IsZero() || jobID == "" {
		return mail.ErrConflict
	}
	return normalizeNodeError(r.transact(ctx, func(tx pgx.Tx) error {
		record, err := scanScheduledSend(tx.QueryRow(ctx, `SELECT `+scheduledSendColumns+` FROM node_scheduled_sends WHERE account_id=$1 AND job_id=$2 FOR UPDATE`, account.String(), jobID))
		if err != nil || record.State != ScheduledSendSending {
			return err
		}
		current, err := r.readDraftTx(ctx, tx, account, record.DraftID, true)
		if err != nil {
			return err
		}
		if current.Revision != record.SendingRevision || current.SyncState != mail.DraftSendPending {
			return mail.ErrConflict
		}
		next := current.Clone()
		next.Revision++
		next.SyncState = mail.DraftAppended
		next.UpdatedAt = now
		if err := r.updateDraftTx(ctx, tx, account, next, current); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM node_scheduled_sends WHERE account_id=$1 AND job_id=$2`, account.String(), jobID)
		return err
	}))
}
