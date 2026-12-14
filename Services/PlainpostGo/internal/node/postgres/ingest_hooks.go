package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SetIngestRegistry installs the process-wide hook registry. It is set once at
// startup, before the sync runtime commits its first page, and never again: the
// field is read without a lock by every commit. In multi mode the process
// installs the one registry before any tenant starts, and the tenants share it.
func (r *Repository) SetIngestRegistry(registry *ingest.Registry) {
	if r != nil {
		r.ingestHooks = registry
	}
}

// OnIngestHookRetry sets the function told, after the commit, of each
// provider page that left an ingest hook retry: the tenant the commit ran
// under and the account. The multi-mode process wakes that tenant's ingest
// hook retry worker with it (duework.IngestHookRetries), which the due-work
// dispatcher cannot do. Nil removes it. notify must not block.
func (r *Repository) OnIngestHookRetry(notify func(tenant.ID, identity.AccountID)) {
	if r == nil {
		return
	}
	if notify == nil {
		r.ingestHookRetried.Store(nil)
		return
	}
	r.ingestHookRetried.Store(&notify)
}

func (r *Repository) ingestHookRetryRecorded(ctx context.Context, account identity.AccountID) {
	if notify := r.ingestHookRetried.Load(); notify != nil {
		(*notify)(r.tenantOf(ctx), account)
	}
}

// IngestRegistry is the installed hook registry (nil when none is).
func (r *Repository) IngestRegistry() *ingest.Registry {
	if r == nil {
		return nil
	}
	return r.ingestHooks
}

// ingestSavepoint is the name of the fence around one hook (or the arrival
// load). It is reused sequentially, never nested.
const ingestSavepoint = "plainpost_ingest_hook"

// ingestAbortsCommit reports whether err must abort the projection commit: a
// serialization failure (the whole page retries) or a cancelled context.
// Anything else a hook or the arrival load does is contained.
func ingestAbortsCommit(ctx context.Context, err error) bool {
	return retryable(err) || ctx.Err() != nil
}

// runIngestHooks runs every hook for the arrived messages, each fenced by its
// own savepoint. A hook error, panic or failed release rolls back that hook
// only and the commit continues; a serialization failure aborts the commit so
// it retries. Ingest is never stalled by a feature bug. retried reports
// whether a hook retry was recorded.
func runIngestHooks(ctx context.Context, tx pgx.Tx, registry *ingest.Registry, account identity.AccountID, logical identity.LogicalMailboxID, arrived []string) (retried bool, err error) {
	hooks := registry.Hooks()
	if len(hooks) == 0 || len(arrived) == 0 {
		return false, nil
	}
	var inbound []ingest.InboundMessage
	if err := inIngestSavepoint(ctx, tx, func() error {
		var err error
		inbound, err = loadInboundMessages(ctx, tx, account, logical, arrived)
		return err
	}); err != nil {
		if ingestAbortsCommit(ctx, err) || errors.Is(err, errIngestSavepointBroken) {
			return false, err
		}
		slog.Warn("node ingest could not load arrived mail; hooks run again later for this page")
		for _, hook := range hooks {
			recorded, err := recordIngestHookRetry(ctx, tx, account, logical, hook.Name(), arrived)
			if err != nil {
				return false, err
			}
			retried = retried || recorded
		}
		return retried, nil
	}
	if len(inbound) == 0 {
		return false, nil
	}
	for _, hook := range hooks {
		err := inIngestSavepoint(ctx, tx, func() error {
			// The hook gets a nested savepoint, so it can never commit or roll
			// back the page transaction itself.
			nested, err := tx.Begin(ctx)
			if err != nil {
				return err
			}
			effects, err := callIngestHook(ctx, hook, nested, inbound)
			if err == nil {
				err = recordIngestSuppressions(ctx, nested, account, hook.Name(), effects)
			}
			if err != nil {
				return err
			}
			return nested.Commit(ctx)
		})
		if err == nil {
			continue
		}
		if ingestAbortsCommit(ctx, err) || errors.Is(err, errIngestSavepointBroken) {
			return false, err
		}
		slog.Warn("node ingest hook failed", "hook", hook.Name())
		ids := make([]string, len(inbound))
		for i, message := range inbound {
			ids[i] = message.MessageID
		}
		recorded, err := recordIngestHookRetry(ctx, tx, account, logical, hook.Name(), ids)
		if err != nil {
			return false, err
		}
		retried = retried || recorded
	}
	return retried, nil
}

// Ingest hook retries (NS-6). A hook that failed inside a page's commit was
// rolled back alone and the page committed without it: no rule ran on those
// messages, no snooze or follow-up saw its reply, and nothing tried again.
// The page now leaves a node_ingest_hook_retries row for the hook and its
// messages; RetryIngestHooks (the ingest hook retry worker, woken by the
// commit and timed to the earliest retry due) runs the hook on them again in
// its own transaction, with back-off, a bounded number of times.
const (
	ingestHookRetryAttempts = 8
	ingestHookRetryBatch    = 20
	ingestHookRetryFirst    = time.Minute
	ingestHookRetryCeiling  = time.Hour
)

// ingestHookRetryDelay is the wait before attempt number attempts+1.
func ingestHookRetryDelay(attempts int) time.Duration {
	delay := ingestHookRetryFirst
	for i := 0; i < attempts && delay < ingestHookRetryCeiling; i++ {
		delay *= 2
	}
	return min(delay, ingestHookRetryCeiling)
}

// recordIngestHookRetry leaves the retry row in the page transaction, under
// the ingest savepoint: a row that can't be written (a schema from before
// 0111) is logged and the page still commits, as a failed hook always did.
// recorded reports whether the row was written.
func recordIngestHookRetry(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, hook string, ids []string) (recorded bool, err error) {
	if len(ids) == 0 {
		return false, nil
	}
	err = inIngestSavepoint(ctx, tx, func() error {
		_, err := tx.Exec(ctx, `INSERT INTO node_ingest_hook_retries(account_id,logical_mailbox,hook,message_ids,next_attempt_at)
			VALUES($1,$2,$3,$4,clock_timestamp()+$5::interval)`, account.String(), logical.Bytes(), hook, ids, ingestHookRetryFirst.String())
		return err
	})
	if err == nil {
		return true, nil
	}
	if ingestAbortsCommit(ctx, err) || errors.Is(err, errIngestSavepointBroken) {
		return false, err
	}
	slog.Warn("node ingest hook retry not recorded; the hook is not run again for this page", "hook", hook)
	return false, nil
}

// RetryIngestHooks runs the account's due hook retries, each in its own
// transaction, and returns when the earliest retry still waiting is due (the
// zero time when none waits; now or earlier when more are due than this
// pass's batch). A hook that is no longer registered, or whose messages are
// gone, has nothing to decide: its row goes. A hook that fails again waits
// longer; after ingestHookRetryAttempts it is given up, with a warning. On
// an error the retries are still there: next is now, so the caller tries
// again after its own wait.
func (r *Repository) RetryIngestHooks(ctx context.Context, account identity.AccountID, now time.Time) (next time.Time, err error) {
	if r == nil || r.pool == nil || account.IsZero() || r.ingestHooks == nil {
		return time.Time{}, nil
	}
	type retry struct {
		id       string
		logical  []byte
		hook     string
		ids      []string
		attempts int
	}
	rows, err := r.pool.Query(ctx, `SELECT id,logical_mailbox,hook,message_ids,attempts FROM node_ingest_hook_retries
		WHERE account_id=$1 AND next_attempt_at<=$2 ORDER BY next_attempt_at,id LIMIT $3`, account.String(), now, ingestHookRetryBatch)
	if err != nil {
		return now, normalizeNodeError(err)
	}
	var due []retry
	for rows.Next() {
		var row retry
		if err := rows.Scan(&row.id, &row.logical, &row.hook, &row.ids, &row.attempts); err != nil {
			rows.Close()
			return now, normalizeNodeError(err)
		}
		due = append(due, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return now, normalizeNodeError(err)
	}
	hooks := map[string]ingest.Hook{}
	for _, hook := range r.ingestHooks.Hooks() {
		hooks[hook.Name()] = hook
	}
	for _, row := range due {
		if ctx.Err() != nil {
			return now, ctx.Err()
		}
		logical, err := identity.NewLogicalMailboxID(row.logical)
		if err != nil {
			return now, err
		}
		hook, known := hooks[row.hook]
		failed := false
		err = r.transact(ctx, func(tx pgx.Tx) error {
			failed = false
			// The row is locked first: two workers never run one retry twice.
			var held string
			if err := tx.QueryRow(ctx, "SELECT id FROM node_ingest_hook_retries WHERE account_id=$1 AND id=$2 FOR UPDATE", account.String(), row.id).Scan(&held); errors.Is(err, pgx.ErrNoRows) {
				return nil
			} else if err != nil {
				return err
			}
			if known {
				err := inIngestSavepoint(ctx, tx, func() error {
					inbound, err := loadInboundMessages(ctx, tx, account, logical, row.ids)
					if err != nil || len(inbound) == 0 {
						return err
					}
					nested, err := tx.Begin(ctx)
					if err != nil {
						return err
					}
					effects, err := callIngestHook(ctx, hook, nested, inbound)
					if err == nil {
						err = recordIngestSuppressions(ctx, nested, account, hook.Name(), effects)
					}
					if err != nil {
						return err
					}
					return nested.Commit(ctx)
				})
				if err != nil && (ingestAbortsCommit(ctx, err) || errors.Is(err, errIngestSavepointBroken)) {
					return err
				}
				failed = err != nil
			}
			if failed && row.attempts+1 < ingestHookRetryAttempts {
				_, err := tx.Exec(ctx, "UPDATE node_ingest_hook_retries SET attempts=attempts+1,next_attempt_at=$3 WHERE account_id=$1 AND id=$2",
					account.String(), row.id, now.Add(ingestHookRetryDelay(row.attempts+1)))
				return err
			}
			_, err := tx.Exec(ctx, "DELETE FROM node_ingest_hook_retries WHERE account_id=$1 AND id=$2", account.String(), row.id)
			return err
		})
		if err != nil {
			return now, normalizeNodeError(err)
		}
		switch {
		case failed && row.attempts+1 >= ingestHookRetryAttempts:
			slog.Warn("node ingest hook retry given up", "hook", row.hook, "messages", len(row.ids), "attempts", row.attempts+1)
		case failed:
			slog.Warn("node ingest hook retry failed", "hook", row.hook, "attempts", row.attempts+1)
		}
	}
	var earliest *time.Time
	if err := r.pool.QueryRow(ctx, "SELECT min(next_attempt_at) FROM node_ingest_hook_retries WHERE account_id=$1", account.String()).Scan(&earliest); err != nil {
		return now, normalizeNodeError(err)
	}
	if earliest == nil {
		return time.Time{}, nil
	}
	return earliest.UTC(), nil
}

var errIngestSavepointBroken = errors.New("ingest savepoint could not be restored")

// inIngestSavepoint runs fn under the ingest savepoint. On success the
// savepoint is released. On a contained failure it rolls back to the
// savepoint (which also recovers a transaction aborted by fn's SQL error) and
// returns fn's error. If the savepoint itself cannot be restored the page
// transaction is unusable and errIngestSavepointBroken is returned.
func inIngestSavepoint(ctx context.Context, tx pgx.Tx, fn func() error) error {
	if _, err := tx.Exec(ctx, "SAVEPOINT "+ingestSavepoint); err != nil {
		return errors.Join(errIngestSavepointBroken, err)
	}
	err := fn()
	if err == nil {
		_, err = tx.Exec(ctx, "RELEASE SAVEPOINT "+ingestSavepoint)
	}
	if err == nil || ingestAbortsCommit(ctx, err) {
		return err
	}
	if _, rollbackErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+ingestSavepoint); rollbackErr != nil {
		return errors.Join(errIngestSavepointBroken, rollbackErr)
	}
	if _, releaseErr := tx.Exec(ctx, "RELEASE SAVEPOINT "+ingestSavepoint); releaseErr != nil {
		return errors.Join(errIngestSavepointBroken, releaseErr)
	}
	return err
}

// callIngestHook turns a hook panic into an ordinary hook error.
func callIngestHook(ctx context.Context, hook ingest.Hook, tx ingest.Tx, inbound []ingest.InboundMessage) (effects ingest.Effects, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			effects, err = ingest.Effects{}, fmt.Errorf("ingest hook panicked: %v", recovered)
		}
	}()
	return hook.OnInbound(ctx, tx, inbound)
}

func loadInboundMessages(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, ids []string) ([]ingest.InboundMessage, error) {
	rows, err := tx.Query(ctx, `SELECT m.id, m.thread_id, COALESCE(NULLIF(m.from_addresses->0->>'mailbox',''), m.sender),
		ARRAY(SELECT a->>'mailbox' FROM jsonb_array_elements(COALESCE(m.to_addresses,'[]'::jsonb)) AS a WHERE a->>'mailbox' IS NOT NULL),
		ARRAY(SELECT a->>'mailbox' FROM jsonb_array_elements(COALESCE(m.cc_addresses,'[]'::jsonb)) AS a WHERE a->>'mailbox' IS NOT NULL),
		m.recipients, m.subject, m.received_at, COALESCE(m.rfc_message_id,''), m.auto_submitted,
		ARRAY(SELECT value FROM jsonb_array_elements_text(m.in_reply_to) WITH ORDINALITY AS e(value, position) ORDER BY position),
		ARRAY(SELECT value FROM jsonb_array_elements_text(m.message_references) WITH ORDINALITY AS e(value, position) ORDER BY position),
		EXISTS (SELECT 1 FROM node_memberships mb
			JOIN node_provider_mailboxes p ON p.account_id=mb.account_id AND p.logical_mailbox=mb.logical_mailbox AND p.provider_mailbox_id=mb.provider_mailbox_id AND p.epoch=mb.epoch AND p.active
			JOIN node_provider_mailbox_roles r ON r.account_id=p.account_id AND r.logical_mailbox=p.logical_mailbox AND r.provider_mailbox_id=p.provider_mailbox_id AND r.provider_epoch=p.epoch AND r.special_use='inbox'
			WHERE mb.account_id=m.account_id AND mb.logical_mailbox=$2 AND mb.message_id=m.id),
		`+membershipWithRole("sent")+`
		FROM node_messages m WHERE m.account_id=$1 AND m.id = ANY($3::text[]) ORDER BY m.received_at, m.id`, account.String(), logical.Bytes(), ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	mailboxID := identity.EncodeLogicalMailboxID(logical)
	var inbound []ingest.InboundMessage
	for rows.Next() {
		message := ingest.InboundMessage{AccountID: account.String(), MailboxID: mailboxID}
		if err := rows.Scan(&message.MessageID, &message.ThreadID, &message.From, &message.To, &message.CC, &message.Recipients, &message.Subject, &message.ReceivedAt, &message.RFCMessageID, &message.AutoSubmitted, &message.InReplyTo, &message.References, &message.InInbox, &message.InSent); err != nil {
			return nil, err
		}
		message.ReceivedAt = message.ReceivedAt.UTC()
		inbound = append(inbound, message)
	}
	return inbound, rows.Err()
}

func recordIngestSuppressions(ctx context.Context, tx pgx.Tx, account identity.AccountID, hook string, effects ingest.Effects) error {
	for messageID, suppress := range effects.SuppressNotification {
		if !suppress {
			continue
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_ingest_notification_suppressions(account_id,message_id,hook) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", account.String(), messageID, hook); err != nil {
			return err
		}
	}
	return nil
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := values[:0:0]
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}
