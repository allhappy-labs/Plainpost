package postgres

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/retention"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
)

// snoozeMailInFolder is true while the projection still shows a message of snooze s in the
// snooze's folder: the folder worker's slow sweep needs the snooze (and its actions) to
// bring that mail back, however long ago the snooze ended.
const snoozeMailInFolder = `s.folder_path <> '' AND EXISTS (
			SELECT 1 FROM jsonb_array_elements(s.message_refs) ref
			JOIN node_messages msg ON msg.account_id=s.account_id
				AND (msg.id = ref->>'message_id' OR (COALESCE(ref->>'rfc_message_id','') <> '' AND msg.rfc_message_id = ref->>'rfc_message_id'))
			JOIN node_memberships membership ON membership.account_id=msg.account_id AND membership.message_id=msg.id AND membership.logical_mailbox=s.logical_mailbox
			JOIN node_provider_mailboxes provider ON provider.account_id=membership.account_id
				AND provider.logical_mailbox=membership.logical_mailbox AND provider.provider_mailbox_id=membership.provider_mailbox_id
				AND provider.epoch=membership.epoch AND provider.active AND provider.provider_mailbox_id=s.folder_path)`

// snoozeActionSource is the snooze feature's node_ingest_actions source; its source_ref is
// "<job ID>:<phase>" (package snooze). Job IDs never contain ':'.
const snoozeActionSource = "snooze"

// Each prune statement deletes at most $2 rows finished before $1, oldest first, that no
// other record still depends on. The finished state and the timestamp are the table's own:
// the moment the row reached the state it can no longer leave.
var pruneStatements = map[retention.Kind]string{
	// Ended snoozes (returned, cancelled, failed; updated_at is when they ended, or when a
	// rescue last touched them). Kept while their job could still run, while any of their
	// Node actions is in flight, and while their mail still shows in the snooze folder.
	retention.KindSnoozes: `DELETE FROM node_snoozes AS target USING (
		SELECT s.account_id, s.job_id FROM node_snoozes s
		WHERE s.state IN ('returned','cancelled','failed') AND s.updated_at < $1
			AND NOT EXISTS (SELECT 1 FROM node_scheduled_jobs j WHERE j.account_id=s.account_id AND j.id=s.job_id AND j.state IN ('scheduled','running'))
			AND NOT EXISTS (SELECT 1 FROM node_ingest_actions a WHERE a.account_id=s.account_id AND a.source='` + snoozeActionSource + `'
				AND split_part(a.source_ref, ':', 1)=s.job_id AND a.state IN ('pending','running'))
			AND NOT (` + snoozeMailInFolder + `)
		ORDER BY s.updated_at, s.account_id, s.job_id LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.job_id=doomed.job_id`,

	// Answered or dismissed follow-ups (updated_at is the transition). A device can't
	// re-open them; kept while the job they name could still run.
	retention.KindFollowUps: `DELETE FROM node_follow_ups AS target USING (
		SELECT f.account_id, f.follow_up_id FROM node_follow_ups f
		WHERE f.state IN ('satisfied','dismissed') AND f.updated_at < $1
			AND NOT EXISTS (SELECT 1 FROM node_scheduled_jobs j WHERE j.account_id=f.account_id AND j.id=f.job_id AND j.state IN ('scheduled','running'))
		ORDER BY f.updated_at, f.account_id, f.follow_up_id LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.follow_up_id=doomed.follow_up_id`,

	// Send Later journal rows (updated_at is the settle time). Only a run of its job reads
	// one (a "sending" row stops a resend), so a row goes once its job can't run again.
	retention.KindScheduledSends: `DELETE FROM node_scheduled_sends AS target USING (
		SELECT s.account_id, s.job_id FROM node_scheduled_sends s
		WHERE s.updated_at < $1
			AND NOT EXISTS (SELECT 1 FROM node_scheduled_jobs j WHERE j.account_id=s.account_id AND j.id=s.job_id AND j.state IN ('scheduled','running'))
		ORDER BY s.updated_at, s.account_id, s.job_id LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.job_id=doomed.job_id`,

	// Finished jobs (done, failed, cancelled: no operation or worker changes them again;
	// updated_at is when they finished). Kept while an open follow-up or a live snooze
	// still names the job. The device operations that created them
	// (node_scheduled_job_operations) are never deleted: they make a retried schedule
	// a no-op instead of a second job.
	retention.KindScheduledJobs: `DELETE FROM node_scheduled_jobs AS target USING (
		SELECT j.account_id, j.id FROM node_scheduled_jobs j
		WHERE j.state IN ('done','failed','cancelled') AND j.updated_at < $1
			AND NOT EXISTS (SELECT 1 FROM node_follow_ups f WHERE f.account_id=j.account_id AND f.job_id=j.id AND f.state IN ('pending','due'))
			AND NOT EXISTS (SELECT 1 FROM node_snoozes s WHERE s.account_id=j.account_id AND s.job_id=j.id AND s.state IN ('awaiting_folder','active','returning'))
		ORDER BY j.updated_at, j.account_id, j.id LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.id=doomed.id`,

	// Settled Node actions (done, failed; completed_at). A snooze reads its whole action
	// history (which moves landed, how often a rescue failed), so a snooze's actions go only
	// once the snooze itself is gone.
	retention.KindIngestActions: `DELETE FROM node_ingest_actions AS target USING (
		SELECT a.account_id, a.id FROM node_ingest_actions a
		WHERE a.state IN ('done','failed') AND a.completed_at < $1
			AND (a.source <> '` + snoozeActionSource + `' OR NOT EXISTS (SELECT 1 FROM node_snoozes s WHERE s.account_id=a.account_id AND s.job_id=split_part(a.source_ref, ':', 1)))
		ORDER BY a.completed_at, a.account_id, a.id LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.id=doomed.id`,

	// New-mail push suppressions (created_at, at ingest). Only a new-mail push reads one,
	// and a message received more than 15 minutes ago never pushes.
	retention.KindNotificationSuppressions: `DELETE FROM node_ingest_notification_suppressions AS target USING (
		SELECT n.account_id, n.message_id FROM node_ingest_notification_suppressions n
		WHERE n.created_at < $1
		ORDER BY n.created_at, n.account_id, n.message_id LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.message_id=doomed.message_id`,

	// Rule decisions (done, failed, skipped; updated_at). A decision is also the marker that
	// keeps a rule from acting on a message twice (mail moved back to the Inbox stays), so it
	// goes only once its message and every copy under its Message-ID are gone from the
	// projection. A Junk move skipped for want of a Junk folder waits to be requeued.
	retention.KindRuleActions: `DELETE FROM node_rule_message_actions AS target USING (
		SELECT d.account_id, d.logical_mailbox, d.message_id, d.action FROM node_rule_message_actions d
		WHERE d.state IN ('done','failed','skipped') AND d.updated_at < $1
			AND NOT (d.state='skipped' AND d.action='moveToJunk' AND d.last_error IS NOT DISTINCT FROM 'no_junk_mailbox')
			AND NOT EXISTS (SELECT 1 FROM node_messages m WHERE m.account_id=d.account_id AND m.id=d.message_id)
			AND (d.rfc_message_id IS NULL OR NOT EXISTS (SELECT 1 FROM node_messages m WHERE m.account_id=d.account_id AND m.rfc_message_id=d.rfc_message_id))
		ORDER BY d.updated_at, d.account_id, d.logical_mailbox, d.message_id, d.action LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.logical_mailbox=doomed.logical_mailbox
			AND target.message_id=doomed.message_id AND target.action=doomed.action`,

	// Existing-mail rule runs (created_at). A run closes its device request; while the
	// request record is live, deleting the run would run it again.
	retention.KindRuleRuns: `DELETE FROM node_rule_runs AS target USING (
		SELECT r.account_id, r.run_id FROM node_rule_runs r
		WHERE r.created_at < $1
			AND NOT EXISTS (SELECT 1 FROM node_user_records u WHERE u.account_id=r.account_id AND u.kind=$3 AND u.record_id=r.run_id AND NOT u.deleted)
		ORDER BY r.created_at, r.account_id, r.run_id LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.run_id=doomed.run_id`,

	// Notification publications whose every envelope finished before the window (terminal;
	// created_at). Deleting one deletes its recipients and envelopes. Kept while its
	// projection revision or typed event is not yet marked relayed, so the publisher finds
	// its stored batch. A later replay of the same message can't push again: nothing older
	// than 15 minutes is pushed.
	retention.KindNotificationPublications: `DELETE FROM node_notification_publications AS target USING (
		SELECT p.account_id, p.revision FROM node_notification_publications p
		WHERE p.terminal AND p.created_at < $1
			AND NOT EXISTS (SELECT 1 FROM node_notification_envelopes e WHERE e.account_id=p.account_id AND e.revision=p.revision
				AND (e.outcome IS NULL OR e.outcome='retryable' OR e.completed_at >= $1))
			AND (p.revision >= $3 OR NOT EXISTS (SELECT 1 FROM node_projection_outbox o WHERE o.account_id=p.account_id AND o.revision=p.revision AND o.published_at IS NULL))
			AND (p.revision < $3 OR NOT EXISTS (SELECT 1 FROM node_notification_events ev WHERE ev.account_id=p.account_id AND ev.sequence=p.revision-$3 AND ev.published_at IS NULL))
		ORDER BY p.created_at, p.account_id, p.revision LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.revision=doomed.revision`,

	// Relayed typed events (published or skipped; published_at). The drain reads only
	// unrelayed events, and the account's sequence head is kept, so no sequence (or outbox
	// key) is reused. Kept while the job that published it ("<kind>:<job ID>") could run
	// again: its event ID keeps a rerun from pushing twice.
	retention.KindNotificationEvents: `DELETE FROM node_notification_events AS target USING (
		SELECT e.account_id, e.event_id FROM node_notification_events e
		WHERE e.published_at IS NOT NULL AND e.published_at < $1
			AND NOT EXISTS (SELECT 1 FROM node_scheduled_jobs j WHERE j.account_id=e.account_id
				AND j.kind=split_part(e.event_id, ':', 1) AND j.id=split_part(e.event_id, ':', 2) AND j.state IN ('scheduled','running'))
		ORDER BY e.published_at, e.account_id, e.event_id LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.event_id=doomed.event_id`,

	// Finished new-event journal rows: a guest list, notes and any frozen invitation mail.
	// Nothing can act on one again: the calendar step settled with no mail pending, or an
	// uncertain write used its last read and can't be claimed. created_at is the only
	// timestamp, and the window is days against a settling time of hours. A retry after
	// this meets the event by its derived identity on its first write, so it makes no
	// second event and mails nobody again. The byte match avoids parsing every old row:
	// inside a JSON string a quote is escaped, so only the member itself matches.
	retention.KindCalendarCreates: `DELETE FROM node_calendar_operations AS target USING (
		SELECT o.account_id, o.operation_id FROM node_calendar_operations o
		WHERE o.created_at < $1 AND position('"create":'::bytea in o.command) > 0
			AND ((o.calendar_state IN ('confirmed','failed') AND o.delivery_state NOT IN ('pending','in_flight'))
				OR (o.calendar_state='uncertain' AND o.reconcile_attempts >= ` + strconv.Itoa(calendarReconcileAttempts) + `))
		ORDER BY o.created_at, o.account_id, o.operation_id LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.operation_id=doomed.operation_id`,

	// Draft uploads past their lifetime (expires_at; the worker passes the current time,
	// not the retention cutoff). Deleting one deletes its chunks.
	retention.KindDraftUploads: `DELETE FROM node_draft_uploads AS target USING (
		SELECT u.account_id, u.digest, u.total_bytes FROM node_draft_uploads u
		WHERE u.expires_at <= $1
		ORDER BY u.expires_at, u.account_id, u.digest, u.total_bytes LIMIT $2) AS doomed
		WHERE target.account_id=doomed.account_id AND target.digest=doomed.digest AND target.total_bytes=doomed.total_bytes`,
}

// PruneFinished deletes at most limit finished records of kind older than cutoff, in one
// serializable transaction, and reports how many it deleted.
func (r *Repository) PruneFinished(ctx context.Context, kind retention.Kind, cutoff time.Time, limit int) (int, error) {
	if kind == retention.KindReminderRecords {
		if r == nil || r.pool == nil || cutoff.IsZero() || limit < 1 || limit > 10_000 {
			return 0, fmt.Errorf("%w: retention prune %q", mail.ErrConflict, kind)
		}
		return r.tombstoneExpiredReminderRecords(ctx, cutoff, limit)
	}
	if kind == retention.KindActivity {
		if r == nil || r.pool == nil || cutoff.IsZero() || limit < 1 || limit > 10_000 {
			return 0, fmt.Errorf("%w: retention prune %q", mail.ErrConflict, kind)
		}
		deleted, err := r.ExpireActivity(ctx, cutoff, limit)
		return int(deleted), err
	}
	query, ok := pruneStatements[kind]
	if r == nil || r.pool == nil || !ok || cutoff.IsZero() || limit < 1 || limit > 10_000 {
		return 0, fmt.Errorf("%w: retention prune %q", mail.ErrConflict, kind)
	}
	args := []any{cutoff.UTC(), limit}
	switch kind {
	case retention.KindRuleRuns:
		args = append(args, userrecord.KindMailRuleApply)
	case retention.KindNotificationPublications:
		args = append(args, int64(notification.EventPublicationKeyBase))
	}
	var deleted int
	err := r.transact(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, query, args...)
		if err != nil {
			return err
		}
		deleted = int(tag.RowsAffected())
		return nil
	})
	if err != nil {
		return 0, normalizeNodeError(err)
	}
	return deleted, nil
}

var _ retention.Store = (*Repository)(nil)
