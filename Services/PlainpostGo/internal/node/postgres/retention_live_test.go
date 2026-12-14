package postgres

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/retention"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

// retentionClock is one cleanup pass's view of time: old is past the 7-day window,
// recent is inside it.
type retentionClock struct{ now, cutoff, old, recent time.Time }

func newRetentionClock() retentionClock {
	now := time.Now().UTC()
	cutoff := now.Add(-retention.DefaultRetention)
	return retentionClock{now: now, cutoff: cutoff, old: cutoff.Add(-time.Hour), recent: cutoff.Add(time.Hour)}
}

func retentionRepository(t *testing.T) (*Repository, identity.LogicalMailboxID) {
	t.Helper()
	repository, logical := liveRepository(t)
	retentionExec(t, repository, `INSERT INTO node_logical_mailboxes(account_id,id,authority_epoch) VALUES($1,$2,1) ON CONFLICT DO NOTHING`, liveAccount.String(), logical.Bytes())
	return repository, logical
}

func retentionExec(t *testing.T, repository *Repository, query string, args ...any) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func retentionCount(t *testing.T, repository *Repository, query string, args ...any) int {
	t.Helper()
	var count int
	if err := repository.pool.QueryRow(context.Background(), query, args...).Scan(&count); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return count
}

// pruneKind runs one kind to completion, as a pass does.
func pruneKind(t *testing.T, repository *Repository, kind retention.Kind, cutoff time.Time) int {
	t.Helper()
	total := 0
	for {
		deleted, err := repository.PruneFinished(context.Background(), kind, cutoff, 500)
		if err != nil {
			t.Fatalf("PruneFinished(%s) = %v", kind, err)
		}
		total += deleted
		if deleted < 500 {
			return total
		}
	}
}

func seedRetentionJob(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, id, kind, state string, updated time.Time) {
	t.Helper()
	retentionExec(t, repository, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload,state,lease_owner,lease_until,updated_at)
		VALUES($1,$2,$3,$4,$5,'{}',$6,CASE WHEN $6='running' THEN 'test-owner' END,CASE WHEN $6='running' THEN $5::timestamptz END,$5)`,
		liveAccount.String(), id, logical.Bytes(), kind, updated, state)
}

func remainingJobs(t *testing.T, repository *Repository) map[string]bool {
	t.Helper()
	rows, err := repository.pool.Query(context.Background(), `SELECT id FROM node_scheduled_jobs WHERE account_id=$1`, liveAccount.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[id] = true
	}
	return ids
}

func requireKept(t *testing.T, label string, present map[string]bool, kept, deleted []string) {
	t.Helper()
	for _, id := range kept {
		if !present[id] {
			t.Errorf("%s %q was deleted, want kept", label, id)
		}
	}
	for _, id := range deleted {
		if present[id] {
			t.Errorf("%s %q was kept, want deleted", label, id)
		}
	}
}

func idSet(t *testing.T, repository *Repository, query string) map[string]bool {
	t.Helper()
	rows, err := repository.pool.Query(context.Background(), query, liveAccount.String())
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[id] = true
	}
	return ids
}

func TestLiveRetentionDeletesOnlyOldFinishedScheduledJobs(t *testing.T) {
	repository, logical := retentionRepository(t)
	clock := newRetentionClock()
	for _, job := range []struct{ id, kind, state string }{
		{"old-done", "scheduled_send", "done"},
		{"old-failed", "scheduled_send", "failed"},
		{"old-cancelled", "follow_up", "cancelled"},
		{"old-scheduled", "scheduled_send", "scheduled"},
		{"old-running", "scheduled_send", "running"},
		{"old-parked", "follow_up", "scheduled"},
		{"old-standing-follow-up", "follow_up", "done"},
		{"old-live-snooze", "snooze_return", "cancelled"},
	} {
		seedRetentionJob(t, repository, logical, job.id, job.kind, job.state, clock.old)
	}
	seedRetentionJob(t, repository, logical, "recent-done", "scheduled_send", "done", clock.recent)
	// An open follow-up and a live snooze still name their (already finished) jobs.
	retentionExec(t, repository, `INSERT INTO node_follow_ups(account_id,follow_up_id,logical_mailbox,draft_id,rfc_message_id,due_at,state,job_id,updated_at)
		VALUES($1,'fu-open',$2,'draft-1','<d1@plainpost.local>',$3,'due','old-standing-follow-up',$3)`, liveAccount.String(), logical.Bytes(), clock.old)
	retentionExec(t, repository, `INSERT INTO node_snoozes(account_id,job_id,logical_mailbox,thread_id,wake_at,message_refs,state,updated_at)
		VALUES($1,'old-live-snooze',$2,'T',$3,'[{"message_id":"m1"}]','active',$3)`, liveAccount.String(), logical.Bytes(), clock.old)
	// The idempotency record of the device operation that made a job is never removed.
	retentionExec(t, repository, `INSERT INTO node_scheduled_job_operations(account_id,idempotency_key,request_digest,device_id,job_id,result_state,created_at)
		VALUES($1,'op-old',$2,'20000000-0000-4000-8000-000000000802','old-done','applied',$3)`, liveAccount.String(), bytes.Repeat([]byte{1}, 32), clock.old)

	if deleted := pruneKind(t, repository, retention.KindScheduledJobs, clock.cutoff); deleted != 3 {
		t.Fatalf("deleted = %d, want 3", deleted)
	}
	requireKept(t, "job", remainingJobs(t, repository),
		[]string{"old-scheduled", "old-running", "old-parked", "old-standing-follow-up", "old-live-snooze", "recent-done"},
		[]string{"old-done", "old-failed", "old-cancelled"})
	if got := retentionCount(t, repository, `SELECT count(*) FROM node_scheduled_job_operations WHERE account_id=$1`, liveAccount.String()); got != 1 {
		t.Fatalf("job operations = %d, want the idempotency record kept", got)
	}
}

func TestLiveRetentionDeletesInBoundedBatches(t *testing.T) {
	repository, logical := retentionRepository(t)
	clock := newRetentionClock()
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		seedRetentionJob(t, repository, logical, "job-"+id, "scheduled_send", "done", clock.old)
	}
	var batches []int
	for {
		deleted, err := repository.PruneFinished(context.Background(), retention.KindScheduledJobs, clock.cutoff, 3)
		if err != nil {
			t.Fatal(err)
		}
		batches = append(batches, deleted)
		if deleted < 3 {
			break
		}
	}
	if len(batches) != 3 || batches[0] != 3 || batches[1] != 3 || batches[2] != 1 {
		t.Fatalf("batches = %v, want [3 3 1]", batches)
	}
	if _, err := repository.PruneFinished(context.Background(), retention.KindScheduledJobs, clock.cutoff, 0); err == nil {
		t.Fatal("a zero limit must be refused")
	}
	if _, err := repository.PruneFinished(context.Background(), retention.Kind("unknown"), clock.cutoff, 3); err == nil {
		t.Fatal("an unknown kind must be refused")
	}
}

func TestLiveRetentionDeletesScheduledSendJournalsOfFinishedJobs(t *testing.T) {
	repository, logical := retentionRepository(t)
	clock := newRetentionClock()
	seedRetentionJob(t, repository, logical, "job-done", "scheduled_send", "done", clock.old)
	seedRetentionJob(t, repository, logical, "job-running", "scheduled_send", "running", clock.old)
	seedRetentionJob(t, repository, logical, "job-recent", "scheduled_send", "done", clock.recent)
	for _, send := range []struct {
		job, state string
		updated    time.Time
	}{
		{"job-done", "sent", clock.old},
		// A rerun of a running job reads its journal: a "sending" row must never go.
		{"job-running", "sending", clock.old},
		{"job-recent", "sent", clock.recent},
		{"job-gone", "uncertain", clock.old},
	} {
		retentionExec(t, repository, `INSERT INTO node_scheduled_sends(account_id,job_id,draft_id,sending_revision,state,updated_at,began_at) VALUES($1,$2,'draft',1,$3,$4,$4)`,
			liveAccount.String(), send.job, send.state, send.updated)
	}
	if deleted := pruneKind(t, repository, retention.KindScheduledSends, clock.cutoff); deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}
	requireKept(t, "journal", idSet(t, repository, `SELECT job_id FROM node_scheduled_sends WHERE account_id=$1`),
		[]string{"job-running", "job-recent"}, []string{"job-done", "job-gone"})
}

func TestLiveRetentionDeletesOnlyEndedFollowUps(t *testing.T) {
	repository, logical := retentionRepository(t)
	clock := newRetentionClock()
	seedRetentionJob(t, repository, logical, "job-active", "follow_up", "scheduled", clock.old)
	for _, followUp := range []struct {
		id, state, job string
		updated        time.Time
	}{
		{"old-satisfied", "satisfied", "job-x", clock.old},
		{"old-dismissed", "dismissed", "job-y", clock.old},
		{"old-pending", "pending", "job-z", clock.old},
		{"old-due", "due", "job-parked", clock.old},
		{"recent-satisfied", "satisfied", "job-w", clock.recent},
		{"old-satisfied-job-active", "satisfied", "job-active", clock.old},
	} {
		retentionExec(t, repository, `INSERT INTO node_follow_ups(account_id,follow_up_id,logical_mailbox,draft_id,rfc_message_id,due_at,state,job_id,updated_at)
			VALUES($1,$2,$3,'draft',$4,$5,$6,$7,$5)`, liveAccount.String(), followUp.id, logical.Bytes(), "<"+followUp.id+"@plainpost.local>", followUp.updated, followUp.state, followUp.job)
	}
	if deleted := pruneKind(t, repository, retention.KindFollowUps, clock.cutoff); deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}
	requireKept(t, "follow-up", idSet(t, repository, `SELECT follow_up_id FROM node_follow_ups WHERE account_id=$1`),
		[]string{"old-pending", "old-due", "recent-satisfied", "old-satisfied-job-active"},
		[]string{"old-satisfied", "old-dismissed"})
}

func seedRetentionSnooze(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, job, state, folder, refs string, updated time.Time) {
	t.Helper()
	retentionExec(t, repository, `INSERT INTO node_snoozes(account_id,job_id,logical_mailbox,thread_id,folder_path,wake_at,message_refs,state,updated_at)
		VALUES($1,$2,$3,'T-'||$2,$4,$6,$5::jsonb,$7,$6)`, liveAccount.String(), job, logical.Bytes(), folder, refs, updated, state)
}

func seedRetentionAction(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, message, source, ref, state string, completed *time.Time) {
	t.Helper()
	retentionExec(t, repository, `INSERT INTO node_ingest_actions(account_id,id,logical_mailbox,message_id,kind,destination_role,source,source_ref,state,lease_owner,lease_until,completed_at)
		VALUES($1,gen_random_uuid(),$2,$3,'move','inbox',$4,$5,$6,CASE WHEN $6='running' THEN 'test-owner' END,CASE WHEN $6='running' THEN clock_timestamp() END,$7)`,
		liveAccount.String(), logical.Bytes(), message, source, ref, state, completed)
}

func TestLiveRetentionDeletesOnlyEndedSnoozesNothingStillNeeds(t *testing.T) {
	repository, logical := retentionRepository(t)
	clock := newRetentionClock()
	// The stranded snooze's mail still shows in its folder: the slow sweep needs the row
	// (and its action history) to bring that mail back.
	seedThread(t, repository, logical, "Snoozed", provider.SpecialUseNone, []seedMessage{
		{ID: "m-stranded", Thread: "TS", RFC: "<stranded@x>", Subject: "s", Sender: "Ada", Received: clock.old},
	})
	refs := `[{"message_id":"m-gone","rfc_message_id":"<gone@x>"}]`
	seedRetentionSnooze(t, repository, logical, "old-returned", "returned", "Snoozed", refs, clock.old)
	seedRetentionSnooze(t, repository, logical, "old-cancelled", "cancelled", "", refs, clock.old)
	seedRetentionSnooze(t, repository, logical, "old-failed", "failed", "Snoozed", refs, clock.old)
	seedRetentionSnooze(t, repository, logical, "old-active", "active", "Snoozed", refs, clock.old)
	seedRetentionSnooze(t, repository, logical, "old-returning", "returning", "Snoozed", `[{"message_id":"m-r"}]`, clock.old)
	seedRetentionSnooze(t, repository, logical, "old-awaiting", "awaiting_folder", "", `[{"message_id":"m-a"}]`, clock.old)
	seedRetentionSnooze(t, repository, logical, "recent-returned", "returned", "Snoozed", refs, clock.recent)
	seedRetentionSnooze(t, repository, logical, "old-stranded", "returned", "Snoozed", `[{"message_id":"m-stranded","rfc_message_id":"<stranded@x>"}]`, clock.old)
	seedRetentionSnooze(t, repository, logical, "old-moving", "returned", "Snoozed", refs, clock.old)
	seedRetentionSnooze(t, repository, logical, "old-job-active", "cancelled", "", refs, clock.old)
	seedRetentionAction(t, repository, logical, "m-gone", "snooze", "old-moving:rescue", "pending", nil)
	seedRetentionJob(t, repository, logical, "old-job-active", "snooze_return", "running", clock.old)

	if deleted := pruneKind(t, repository, retention.KindSnoozes, clock.cutoff); deleted != 3 {
		t.Fatalf("deleted = %d, want 3", deleted)
	}
	requireKept(t, "snooze", idSet(t, repository, `SELECT job_id FROM node_snoozes WHERE account_id=$1`),
		[]string{"old-active", "old-returning", "old-awaiting", "recent-returned", "old-stranded", "old-moving", "old-job-active"},
		[]string{"old-returned", "old-cancelled", "old-failed"})
}

func TestLiveRetentionDeletesSettledNodeActionsOnlyOnceTheirSnoozeIsGone(t *testing.T) {
	repository, logical := retentionRepository(t)
	clock := newRetentionClock()
	old, recent := clock.old, clock.recent
	seedRetentionSnooze(t, repository, logical, "snooze-kept", "returned", "Snoozed", `[{"message_id":"m1"}]`, clock.recent)
	for _, action := range []struct {
		message, source, ref, state string
		completed                   *time.Time
	}{
		{"old-done", "other", "r", "done", &old},
		{"old-failed", "other", "r", "failed", &old},
		{"old-pending", "other", "r", "pending", nil},
		{"old-running", "other", "r", "running", nil},
		{"recent-done", "other", "r", "done", &recent},
		// A live snooze reads its whole action history: which moves landed, how often a
		// rescue failed. Its actions go only after the snooze itself is gone.
		{"snooze-kept-in", "snooze", "snooze-kept:in", "done", &old},
		{"snooze-gone-in", "snooze", "snooze-gone:in", "done", &old},
		{"snooze-gone-rescue", "snooze", "snooze-gone:rescue", "failed", &old},
	} {
		seedRetentionAction(t, repository, logical, action.message, action.source, action.ref, action.state, action.completed)
	}
	if deleted := pruneKind(t, repository, retention.KindIngestActions, clock.cutoff); deleted != 4 {
		t.Fatalf("deleted = %d, want 4", deleted)
	}
	requireKept(t, "action", idSet(t, repository, `SELECT message_id FROM node_ingest_actions WHERE account_id=$1`),
		[]string{"old-pending", "old-running", "recent-done", "snooze-kept-in"},
		[]string{"old-done", "old-failed", "snooze-gone-in", "snooze-gone-rescue"})
}

func TestLiveRetentionDeletesOldNotificationSuppressions(t *testing.T) {
	repository, _ := retentionRepository(t)
	clock := newRetentionClock()
	retentionExec(t, repository, `INSERT INTO node_ingest_notification_suppressions(account_id,message_id,hook,created_at) VALUES($1,'m-old','rules',$2),($1,'m-recent','rules',$3)`,
		liveAccount.String(), clock.old, clock.recent)
	if deleted := pruneKind(t, repository, retention.KindNotificationSuppressions, clock.cutoff); deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	requireKept(t, "suppression", idSet(t, repository, `SELECT message_id FROM node_ingest_notification_suppressions WHERE account_id=$1`),
		[]string{"m-recent"}, []string{"m-old"})
}

func seedRetentionMessage(t *testing.T, repository *Repository, id, rfc string) {
	t.Helper()
	retentionExec(t, repository, `INSERT INTO node_threads(account_id,id) VALUES($1,$2) ON CONFLICT DO NOTHING`, liveAccount.String(), "T-"+id)
	retentionExec(t, repository, `INSERT INTO node_messages(account_id,id,thread_id,sender,subject,received_at,search_document,rfc_message_id) VALUES($1,$2,$3,'Ada','s',clock_timestamp(),to_tsvector('simple',''),$4)`,
		liveAccount.String(), id, "T-"+id, rfc)
}

func TestLiveRetentionDeletesRuleDecisionsOnlyForMailThatIsGone(t *testing.T) {
	repository, logical := retentionRepository(t)
	clock := newRetentionClock()
	// A decision is the "a rule already acted on this message" marker: while the message,
	// or a copy under its Message-ID (a generic IMAP message moved to Junk), still exists,
	// it keeps mail the user moved back to the Inbox from being moved again.
	seedRetentionMessage(t, repository, "m-present", "<present@x>")
	seedRetentionMessage(t, repository, "m-junk-copy", "<moved@x>")
	for _, decision := range []struct {
		message, rfc, action, state, lastError string
		updated                                time.Time
	}{
		{"m-gone-done", "<gone1@x>", "moveToJunk", "done", "", clock.old},
		{"m-gone-failed", "<gone2@x>", "markAsRead", "failed", "provider", clock.old},
		{"m-gone-skipped", "", "skipInbox", "skipped", "not_in_inbox", clock.old},
		{"m-present", "<present@x>", "moveToJunk", "done", "", clock.old},
		{"m-moved", "<moved@x>", "moveToJunk", "done", "", clock.old},
		{"m-gone-pending", "<gone3@x>", "moveToJunk", "pending", "", clock.old},
		{"m-gone-running", "<gone4@x>", "skipInbox", "running", "", clock.old},
		// Waiting for the account to gain a Junk folder: requeued once it has one.
		{"m-gone-awaiting-junk", "<gone5@x>", "moveToJunk", "skipped", "no_junk_mailbox", clock.old},
		{"m-gone-recent", "<gone6@x>", "moveToJunk", "done", "", clock.recent},
	} {
		var rfc, lastError any
		if decision.rfc != "" {
			rfc = decision.rfc
		}
		if decision.lastError != "" {
			lastError = decision.lastError
		}
		retentionExec(t, repository, `INSERT INTO node_rule_message_actions(account_id,logical_mailbox,message_id,rfc_message_id,action,rule_ids,state,lease_owner,lease_until,last_error,updated_at)
			VALUES($1,$2,$3,$4,$5,'["r1"]',$6,CASE WHEN $6='running' THEN 'test-owner' END,CASE WHEN $6='running' THEN clock_timestamp() END,$7,$8)`,
			liveAccount.String(), logical.Bytes(), decision.message, rfc, decision.action, decision.state, lastError, decision.updated)
	}
	if deleted := pruneKind(t, repository, retention.KindRuleActions, clock.cutoff); deleted != 3 {
		t.Fatalf("deleted = %d, want 3", deleted)
	}
	requireKept(t, "decision", idSet(t, repository, `SELECT message_id FROM node_rule_message_actions WHERE account_id=$1`),
		[]string{"m-present", "m-moved", "m-gone-pending", "m-gone-running", "m-gone-awaiting-junk", "m-gone-recent"},
		[]string{"m-gone-done", "m-gone-failed", "m-gone-skipped"})
}

func TestLiveRetentionDeletesRuleRunsOnlyOnceTheirRequestIsGone(t *testing.T) {
	repository, _ := retentionRepository(t)
	clock := newRetentionClock()
	device := "20000000-0000-4000-8000-000000000802"
	// A run row closes its "also move existing mail" request: while the request record is
	// live, removing the run would make the Node run it again.
	retentionExec(t, repository, `INSERT INTO node_user_records(account_id,kind,record_id,revision,payload,deleted,updated_by_device) VALUES
		($1,$2,'run-live',1,'{}',false,$3),($1,$2,'run-deleted',2,NULL,true,$3)`, liveAccount.String(), userrecord.KindMailRuleApply, device)
	retentionExec(t, repository, `INSERT INTO node_rule_runs(account_id,run_id,rule_id,matched,created_at) VALUES
		($1,'run-live','r1',1,$2),($1,'run-deleted','r1',1,$2),($1,'run-no-record','r1',0,$2),($1,'run-recent','r1',0,$3)`,
		liveAccount.String(), clock.old, clock.recent)
	if deleted := pruneKind(t, repository, retention.KindRuleRuns, clock.cutoff); deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}
	requireKept(t, "run", idSet(t, repository, `SELECT run_id FROM node_rule_runs WHERE account_id=$1`),
		[]string{"run-live", "run-recent"}, []string{"run-deleted", "run-no-record"})
}

func TestLiveRetentionDeletesRelayedNotificationEventsWithoutReusingSequences(t *testing.T) {
	repository, logical := retentionRepository(t)
	clock := newRetentionClock()
	seedRetentionJob(t, repository, logical, "job-active", "follow_up", "running", clock.old)
	retentionExec(t, repository, `INSERT INTO node_notification_event_heads(account_id,sequence) VALUES($1,5)`, liveAccount.String())
	for _, event := range []struct {
		id       string
		sequence int
		outcome  string
		at       time.Time
	}{
		{"scheduled_send:job-a", 1, "published", clock.old},
		{"snooze_return:job-b", 2, "skipped", clock.old},
		{"scheduled_send:job-c", 3, "", clock.old},
		{"follow_up:job-d", 4, "published", clock.recent},
		// The job that published it may still run again: its event ID keeps a rerun from
		// pushing twice.
		{"follow_up:job-active", 5, "published", clock.old},
	} {
		var published, outcome any
		if event.outcome != "" {
			published, outcome = event.at, event.outcome
		}
		retentionExec(t, repository, `INSERT INTO node_notification_events(account_id,event_id,sequence,logical_mailbox,kind,thread_id,message_id,sender,subject,created_at,published_at,outcome)
			VALUES($1,$2,$3,$4,'follow_up_due','T','M','Ada','Lunch',$5,$6,$7)`, liveAccount.String(), event.id, event.sequence, logical.Bytes(), event.at, published, outcome)
	}
	if deleted := pruneKind(t, repository, retention.KindNotificationEvents, clock.cutoff); deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}
	requireKept(t, "event", idSet(t, repository, `SELECT event_id FROM node_notification_events WHERE account_id=$1`),
		[]string{"scheduled_send:job-c", "follow_up:job-d", "follow_up:job-active"},
		[]string{"scheduled_send:job-a", "snooze_return:job-b"})
	// The head is untouched, so the next event takes a new sequence (and a new outbox key).
	event := notification.Event{ID: "follow_up:job-new", Kind: protocolnotification.KindFollowUpDue, MailboxID: identity.EncodeLogicalMailboxID(logical), ThreadID: "T", MessageID: "M", Sender: "Ada", Subject: "Lunch"}
	if err := repository.Transact(context.Background(), func(tx notification.EventTx) error {
		return notification.EventPublisher{Sealer: repository.ContentSealer()}.PublishEvent(context.Background(), tx, liveAccount.String(), event)
	}); err != nil {
		t.Fatal(err)
	}
	if got := retentionCount(t, repository, `SELECT sequence FROM node_notification_events WHERE account_id=$1 AND event_id='follow_up:job-new'`, liveAccount.String()); got != 6 {
		t.Fatalf("next sequence = %d, want 6", got)
	}
}

func fill32(seed byte) []byte { return bytes.Repeat([]byte{seed}, 32) }

func revisionBytes(revision int64) []byte {
	value := make([]byte, 32)
	binary.BigEndian.PutUint64(value[24:], uint64(revision))
	value[0] = 0xAA
	return value
}

// seedRetentionPublication writes one publication with one recipient and one envelope.
// An empty outcome leaves the envelope pending.
func seedRetentionPublication(t *testing.T, repository *Repository, revision int64, terminal bool, created time.Time, outcome string, completed time.Time) {
	t.Helper()
	device := "20000000-0000-4000-8000-000000000901"
	key := append([]byte{4}, bytes.Repeat([]byte{7}, 64)...)
	retentionExec(t, repository, `INSERT INTO node_notification_publications(account_id,revision,recipient_set_digest,trust_epoch,trust_revision,trust_head,terminal,created_at) VALUES($1,$2,$3,1,1,$4,$5,$6)`,
		liveAccount.String(), revision, fill32(1), fill32(2), terminal, created)
	retentionExec(t, repository, `INSERT INTO node_notification_publication_recipients(account_id,revision,recipient_device_id,routing_handle,agreement_public_key) VALUES($1,$2,$3,$4,$5)`,
		liveAccount.String(), revision, device, fill32(3), key)
	var outcomeValue, completedValue any
	if outcome != "" {
		outcomeValue, completedValue = outcome, completed
	}
	retentionExec(t, repository, `INSERT INTO node_notification_envelopes(account_id,revision,envelope_digest,replay_id,recipient_device_id,routing_handle,agreement_public_key,producer_device_id,logical_mailbox_id,producer_generation,trust_epoch,trust_revision,trust_head,collapse_digest,expires_at,envelope,outcome,completed_at)
		VALUES($1,$2,$3,$3,$4,$5,$6,$4,$7,1,1,1,$8,$9,$10,'\x01',$11,$12)`,
		liveAccount.String(), revision, revisionBytes(revision), device, fill32(3), key, fill32(5), fill32(2), fill32(6), created.Add(time.Hour), outcomeValue, completedValue)
}

func TestLiveRetentionDeletesFinishedNotificationPublicationsWithTheirEnvelopes(t *testing.T) {
	repository, logical := retentionRepository(t)
	clock := newRetentionClock()
	eventBase := int64(notification.EventPublicationKeyBase)
	seedRetentionPublication(t, repository, 1, true, clock.old, "accepted", clock.old)
	seedRetentionPublication(t, repository, 2, false, clock.old, "", time.Time{})
	seedRetentionPublication(t, repository, 3, true, clock.recent, "accepted", clock.recent)
	// A delivery that finished inside the window keeps its publication.
	seedRetentionPublication(t, repository, 4, true, clock.old, "expired", clock.recent)
	// Its projection revision is not yet marked published: the publisher will ask again.
	seedRetentionPublication(t, repository, 5, true, clock.old, "accepted", clock.old)
	retentionExec(t, repository, `INSERT INTO node_projection_outbox(account_id,revision,cursor,created_at) VALUES($1,5,'c5',$2)`, liveAccount.String(), clock.old)
	// A relayed typed event, and one whose event is not yet marked relayed.
	seedRetentionPublication(t, repository, eventBase+1, true, clock.old, "accepted", clock.old)
	seedRetentionPublication(t, repository, eventBase+2, true, clock.old, "accepted", clock.old)
	retentionExec(t, repository, `INSERT INTO node_notification_events(account_id,event_id,sequence,logical_mailbox,kind,thread_id,message_id,sender,subject,created_at)
		VALUES($1,'follow_up:job-2',2,$2,'follow_up_due','T','M','Ada','Lunch',$3)`, liveAccount.String(), logical.Bytes(), clock.old)

	if deleted := pruneKind(t, repository, retention.KindNotificationPublications, clock.cutoff); deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}
	present := map[int64]bool{}
	rows, err := repository.pool.Query(context.Background(), `SELECT revision FROM node_notification_publications WHERE account_id=$1`, liveAccount.String())
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var revision int64
		if err := rows.Scan(&revision); err != nil {
			t.Fatal(err)
		}
		present[revision] = true
	}
	rows.Close()
	for _, revision := range []int64{2, 3, 4, 5, eventBase + 2} {
		if !present[revision] {
			t.Errorf("publication %d was deleted, want kept", revision)
		}
	}
	for _, revision := range []int64{1, eventBase + 1} {
		if present[revision] {
			t.Errorf("publication %d was kept, want deleted", revision)
		}
		if got := retentionCount(t, repository, `SELECT (SELECT count(*) FROM node_notification_envelopes WHERE account_id=$1 AND revision=$2)+(SELECT count(*) FROM node_notification_publication_recipients WHERE account_id=$1 AND revision=$2)`, liveAccount.String(), revision); got != 0 {
			t.Errorf("publication %d left %d envelope/recipient rows", revision, got)
		}
	}
}

// TestLiveRetentionPassLeavesDeviceSyncedRecordsAlone runs a whole pass and checks what
// devices read by cursor or replay by idempotency key is still there.
func TestLiveRetentionPassLeavesDeviceSyncedRecordsAlone(t *testing.T) {
	repository, logical := retentionRepository(t)
	clock := newRetentionClock()
	device := "20000000-0000-4000-8000-000000000802"
	retentionExec(t, repository, `INSERT INTO node_user_record_heads(account_id,revision) VALUES($1,2)`, liveAccount.String())
	retentionExec(t, repository, `INSERT INTO node_user_records(account_id,kind,record_id,revision,payload,deleted,updated_at,updated_by_device) VALUES
		($1,'mail_rule.v1','rule-deleted',1,NULL,true,$2,$3),($1,'mail_rule.v1','rule-live',2,'{}',false,$2,$3)`, liveAccount.String(), clock.old, device)
	retentionExec(t, repository, `INSERT INTO node_user_record_operations(account_id,operation_id,request_digest,kind,record_id,result_revision,result_deleted,created_at)
		VALUES($1,'op-1',$2,'mail_rule.v1','rule-deleted',1,true,$3)`, liveAccount.String(), fill32(9), clock.old)
	seedRetentionJob(t, repository, logical, "job-old", "scheduled_send", "done", clock.old)

	worker := &retention.Worker{Store: repository, Now: func() time.Time { return clock.now }}
	result, err := worker.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Deleted[retention.KindScheduledJobs] != 1 {
		t.Fatalf("result = %#v, want the old job deleted", result)
	}
	page, err := repository.UserRecordChanges(context.Background(), liveAccount, 0, 10)
	if err != nil || len(page.Records) != 2 || !page.Records[0].Deleted || page.Revision != 2 {
		t.Fatalf("user record changes after a pass = %#v, %v; want both records, the tombstone included", page, err)
	}
	if got := retentionCount(t, repository, `SELECT count(*) FROM node_user_record_operations WHERE account_id=$1`, liveAccount.String()); got != 1 {
		t.Fatalf("user record operations = %d, want kept", got)
	}
}

// Reminder and Auto Done records end as tombstones under a new revision, so every device hears; other kinds and
// records inside the window stay.
func TestLiveRetentionTombstonesReminderRecordsAfterThirtyDays(t *testing.T) {
	repository, _ := retentionRepository(t)
	old := time.Now().Add(-31 * 24 * time.Hour)
	put(t, repository, "op-old-return", userrecord.KindReminderReturn, "old", `{"kind":"reminder_return.v1"}`)
	put(t, repository, "op-old-seen", userrecord.KindReminderSeen, "old", `{"kind":"reminder_seen.v1"}`)
	put(t, repository, "op-old-auto-done", userrecord.KindAutoDone, "old", `{"kind":"auto_done.v1"}`)
	put(t, repository, "op-new-return", userrecord.KindReminderReturn, "new", `{"kind":"reminder_return.v1"}`)
	put(t, repository, "op-old-template", userrecord.KindTemplate, "old", `{"kind":"template.v1"}`)
	retentionExec(t, repository, "UPDATE node_user_records SET updated_at=$1 WHERE record_id='old'", old)
	head, err := repository.UserRecordChanges(context.Background(), liveAccount, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(-retention.ReminderRecordRetention)
	if got := pruneKind(t, repository, retention.KindReminderRecords, cutoff); got != 3 {
		t.Fatalf("tombstoned = %d", got)
	}
	if got := pruneKind(t, repository, retention.KindReminderRecords, cutoff); got != 0 {
		t.Fatalf("a second pass tombstoned %d", got)
	}
	page, err := repository.UserRecordChanges(context.Background(), liveAccount, head.Revision, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 3 {
		t.Fatalf("changes = %+v", page.Records)
	}
	for _, record := range page.Records {
		if !record.Deleted || record.RecordID != "old" || record.Payload != nil {
			t.Fatalf("record = %+v", record)
		}
	}
	if payload, ok, err := repository.liveUserRecordPayload(context.Background(), liveAccount, userrecord.KindTemplate, "old"); err != nil || !ok || len(payload) == 0 {
		t.Fatalf("template = %s %t %v", payload, ok, err)
	}
	if _, ok, err := repository.liveUserRecordPayload(context.Background(), liveAccount, userrecord.KindReminderReturn, "new"); err != nil || !ok {
		t.Fatalf("new return = %t %v", ok, err)
	}
}

// A device that rewrites a reminder record after retention read it as expired keeps its write: the
// tombstone checks, in its own transaction, that the record is still the expired version (PG-5).
func TestLiveRetentionKeepsReminderRecordRewrittenAfterTheRead(t *testing.T) {
	repository, _ := retentionRepository(t)
	old := time.Now().Add(-31 * 24 * time.Hour)
	put(t, repository, "op-old-seen", userrecord.KindReminderSeen, "raced", `{"kind":"reminder_seen.v1"}`)
	put(t, repository, "op-old-return", userrecord.KindReminderReturn, "expired", `{"kind":"reminder_return.v1"}`)
	retentionExec(t, repository, "UPDATE node_user_records SET updated_at=$1 WHERE record_id IN ('raced','expired')", old)
	rewritten := false
	afterReminderRetentionRead = func() {
		put(t, repository, "op-new-seen", userrecord.KindReminderSeen, "raced", `{"kind":"reminder_seen.v1","again":true}`)
		rewritten = true
	}
	t.Cleanup(func() { afterReminderRetentionRead = nil })
	cutoff := time.Now().Add(-retention.ReminderRecordRetention)
	ended, err := repository.PruneFinished(context.Background(), retention.KindReminderRecords, cutoff, 500)
	if err != nil {
		t.Fatal(err)
	}
	if !rewritten {
		t.Fatal("the race hook did not run")
	}
	if ended != 1 {
		t.Fatalf("tombstoned = %d, want only the record nobody rewrote", ended)
	}
	payload, ok, err := repository.liveUserRecordPayload(context.Background(), liveAccount, userrecord.KindReminderSeen, "raced")
	if err != nil || !ok || !bytes.Contains(payload, []byte("again")) {
		t.Fatalf("rewritten record = %s %t %v", payload, ok, err)
	}
	if _, ok, err := repository.liveUserRecordPayload(context.Background(), liveAccount, userrecord.KindReminderReturn, "expired"); err != nil || ok {
		t.Fatalf("expired record still live = %t %v", ok, err)
	}
}
