package postgres

import (
	"context"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ParkedDueAt is the due time of a parked job: it never comes due, so the worker never runs
// it, but a device can still cancel or update it like any scheduled job.
var ParkedDueAt = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// Feature job helpers. Each touches only a job in state 'scheduled', which the worker isn't
// running, inside the caller's transaction (an ingest hook's savepoint or a scheduler
// observer's transaction). They complement the platform's device operations, which can
// change only 'scheduled' jobs, and give hooks the in-transaction control they need.

func (r *Repository) CancelScheduledJobInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) (bool, error) {
	return featureJobUpdate(ctx, tx, account, jobID, `UPDATE node_scheduled_jobs SET state='cancelled', updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND state='scheduled'`)
}

func (r *Repository) MakeScheduledJobDueInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string, now time.Time) (bool, error) {
	return featureJobUpdate(ctx, tx, account, jobID, `UPDATE node_scheduled_jobs SET due_at=$3, next_attempt_at=NULL, updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND state='scheduled'`, now.UTC())
}

func (r *Repository) FailScheduledJobInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID, reason string) (bool, error) {
	reason = truncateUTF8(reason, 512)
	return featureJobUpdate(ctx, tx, account, jobID, `UPDATE node_scheduled_jobs SET state='failed', last_error=$3, updated_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND state='scheduled'`, reason)
}

// ParkScheduledJobInTx adds a parked job beside sourceJobID: same account, mailbox and kind,
// payload as given, due ParkedDueAt. It returns mail.ErrNotFound when the source job does not
// exist (nothing was parked). Parking an id that already exists is a no-op success only when
// that job is the parked sibling (same mailbox and kind as the source, due ParkedDueAt), so a
// re-run of the handler that parks it is safe; any other job under that id is mail.ErrConflict,
// because job ids are chosen by devices and one could already hold the id a handler parks at.
func (r *Repository) ParkScheduledJobInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, sourceJobID, parkedJobID string, payload []byte) error {
	if tx == nil || account.IsZero() || sourceJobID == "" || parkedJobID == "" || len(parkedJobID) > 128 {
		return mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload)
		SELECT account_id,$3,logical_mailbox,kind,$4,$5 FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2
		ON CONFLICT DO NOTHING`, account.String(), sourceJobID, parkedJobID, ParkedDueAt, payload)
	if err != nil {
		return normalizeNodeError(err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	// Nothing inserted: the source job does not exist, or the parked id is taken. A re-run of
	// the handler (handlers are idempotent) finds its own parked sibling there: that is success.
	var source, parked, sibling bool
	if err := tx.QueryRow(ctx, `SELECT
			EXISTS(SELECT 1 FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2),
			EXISTS(SELECT 1 FROM node_scheduled_jobs WHERE account_id=$1 AND id=$3),
			EXISTS(SELECT 1 FROM node_scheduled_jobs p JOIN node_scheduled_jobs s ON s.account_id=p.account_id AND s.id=$2
				WHERE p.account_id=$1 AND p.id=$3 AND p.logical_mailbox=s.logical_mailbox AND p.kind=s.kind AND p.due_at=$4)`,
		account.String(), sourceJobID, parkedJobID, ParkedDueAt).Scan(&source, &parked, &sibling); err != nil {
		return normalizeNodeError(err)
	}
	switch {
	case sibling:
		return nil
	case !source:
		return mail.ErrNotFound
	default:
		return mail.ErrConflict
	}
}

// truncateUTF8 cuts s to at most max bytes without splitting a multibyte character.
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

func featureJobUpdate(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID, query string, extra ...any) (bool, error) {
	if tx == nil || account.IsZero() || jobID == "" {
		return false, mail.ErrConflict
	}
	tag, err := tx.Exec(ctx, query, append([]any{account.String(), jobID}, extra...)...)
	if err != nil {
		return false, normalizeNodeError(err)
	}
	return tag.RowsAffected() == 1, nil
}
