package router_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// bulkWorld is a Node account in Node mode with n linked messages m0000…, its Node listing bulk_mail_intents.v1.
func bulkWorld(t *testing.T, n int) (*world, []string) {
	t.Helper()
	w := newWorld(t, worldSetup{Accounts: []string{"node"}})
	ids := make([]string, n)
	for index := range ids {
		ref := fmt.Sprintf("m%04d", index)
		if err := w.seedMessage(ref, 0, true); err != nil {
			t.Fatal(err)
		}
		ids[index] = "msg-" + ref
	}
	if _, err := w.db.SetNodeFeatures(w.ctx, nodeID, []string{policy.BulkMailIntentsCapability}); err != nil {
		t.Fatal(err)
	}
	w.traffic()
	return w, ids
}

func nodeJobPayload(t *testing.T, w *world, jobID string) (action, destination string, ids []string) {
	t.Helper()
	for _, job := range w.node.ScheduledJobs() {
		if job.ID != jobID {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(job.Payload)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Action          string   `json:"action"`
			DestinationPath string   `json:"destination_path"`
			MessageIDs      []string `json:"message_ids"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		return payload.Action, payload.DestinationPath, payload.MessageIDs
	}
	t.Fatalf("the Node holds no job %s", jobID)
	return "", "", nil
}

func countRows(t *testing.T, w *world, states ...sqlite.MailIntentState) int {
	t.Helper()
	rows, err := w.db.MailIntents(w.ctx, w.accounts[0], states...)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// #46: a 1,000-message Done of a Node account is one bulk job on the Node (one signed request, not one per message)
// and one undo entry; a partial failure is reported per message; Undo after the window inverts it as one more job.
func TestBulkArchiveOfAThousandMessagesIsOneJobAndOneUndo(t *testing.T) {
	w, ids := bulkWorld(t, 1000)
	started := time.Now()
	bulk, err := w.router.PerformBulkIntent(w.ctx, router.BulkIntent{Account: w.accounts[0], Kind: sqlite.MailIntentArchive, MessageIDs: ids,
		Options: router.IntentOptions{Undo: true, UndoTitle: "Done"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("journaled, shown and sent 1000 changes in %v", time.Since(started))
	requests, _ := w.traffic()
	if strings.Join(requests, ",") != "GET /v1/mail/accounts,POST /v1/mutations" {
		t.Fatalf("requests = %v, want one catalog read and one mutation", requests)
	}
	if jobs := w.node.ScheduledJobs(); len(jobs) != 1 || jobs[0].Kind != "bulk_mail" || jobs[0].ID != bulk.JobID {
		t.Fatalf("the Node holds %+v", jobs)
	}
	action, _, named := nodeJobPayload(t, w, bulk.JobID)
	if action != "archive" || len(named) != 1000 || named[0] != "node-m0000" || named[999] != "node-m0999" {
		t.Fatalf("payload %s over %d messages", action, len(named))
	}
	if len(bulk.Dispatches) != 1000 || bulk.UndoEntryID == "" || countRows(t, w, sqlite.MailIntentAdmitted) != 1000 {
		t.Fatalf("dispatches %d, entry %q", len(bulk.Dispatches), bulk.UndoEntryID)
	}
	stack, err := w.router.UndoStack(w.ctx, "")
	if err != nil || len(stack) != 1 || len(stack[0].Operations) != 1000 || stack[0].Title != "Done" {
		t.Fatalf("undo stack %d entries, %v", len(stack), err)
	}

	// The Node moves every message but ten (the provider refused them) and five it doesn't hold.
	failed, skipped := map[string]bool{}, map[string]bool{}
	for index := 0; index < 10; index++ {
		failed[fmt.Sprintf("node-m%04d", index)] = true
		skipped[fmt.Sprintf("node-m%04d", 990+index/2)] = true
	}
	if ran := w.node.RunBulkJobs(failed, skipped); ran != 1 {
		t.Fatalf("ran %d jobs", ran)
	}
	w.clock.Advance(router.BulkReadInterval)
	w.router.DispatchPending(w.ctx, w.accounts[0])
	if requests, _ := w.traffic(); strings.Join(requests, ",") != "POST /v1/bulk-mail-jobs/read" {
		t.Fatalf("requests = %v", requests)
	}
	if got := countRows(t, w, sqlite.MailIntentConfirmed); got != 985 {
		t.Fatalf("%d rows confirmed, want 985", got)
	}
	if got := countRows(t, w, sqlite.MailIntentFailed); got != 15 {
		t.Fatalf("%d rows failed, want 15", got)
	}
	if job, _ := w.db.BulkMailJob(w.ctx, bulk.JobID); job == nil || job.State != sqlite.BulkJobFailed {
		t.Fatalf("job %+v", job)
	}

	// Undo after the window: the 985 that moved go back to the Inbox as one bulk job.
	steps, err := w.router.Undo(w.ctx, bulk.UndoEntryID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 985 {
		t.Fatalf("undo took %d steps, want 985 inverses", len(steps))
	}
	jobs := w.node.ScheduledJobs()
	if len(jobs) != 2 {
		t.Fatalf("the Node holds %d jobs", len(jobs))
	}
	action, destination, named := nodeJobPayload(t, w, jobs[1].ID)
	if action != "move" || destination != "INBOX" || len(named) != 985 {
		t.Fatalf("inverse %s to %s over %d", action, destination, len(named))
	}
}

// #46: inside its window a batch is cancelled row by row and its job never leaves; a lost answer is replayed under
// the same key, so the Node holds one job.
func TestBulkUndoInsideTheWindowAndRetryAfterALostAnswer(t *testing.T) {
	w, ids := bulkWorld(t, 120)
	bulk, err := w.router.PerformBulkIntent(w.ctx, router.BulkIntent{Account: w.accounts[0], Kind: sqlite.MailIntentMarkRead, MessageIDs: ids,
		Options: router.IntentOptions{Undo: true, UndoWindow: 4 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	steps, err := w.router.Undo(w.ctx, bulk.UndoEntryID, nil)
	if err != nil || len(steps) != 120 || !steps[0].Cancelled {
		t.Fatalf("undo %d steps, %v", len(steps), err)
	}
	w.clock.Advance(5 * time.Second)
	w.router.DispatchPending(w.ctx, w.accounts[0])
	if requests, _ := w.traffic(); len(requests) != 0 || len(w.node.ScheduledJobs()) != 0 {
		t.Fatalf("a cancelled batch reached the Node: %v", requests)
	}
	if job, _ := w.db.BulkMailJob(w.ctx, bulk.JobID); job == nil || job.State != sqlite.BulkJobCancelled {
		t.Fatalf("job %+v", job)
	}

	// Another batch, whose answer is lost: the next pass posts the same bytes, the Node replays, one job.
	w.node.FailNextMutationAfterDispatch(1)
	w.sessions.failReconcile(1)
	second, err := w.router.PerformBulkIntent(w.ctx, router.BulkIntent{Account: w.accounts[0], Kind: sqlite.MailIntentMarkUnread, MessageIDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	job, _ := w.db.BulkMailJob(w.ctx, second.JobID)
	if job == nil || job.State != sqlite.BulkJobDispatching {
		t.Fatalf("job %+v", job)
	}
	first := append([]byte(nil), job.CanonicalOperation...)
	w.sessions.drainRetained()
	w.router.DispatchPending(w.ctx, w.accounts[0])
	job, _ = w.db.BulkMailJob(w.ctx, second.JobID)
	if job == nil || job.State != sqlite.BulkJobSubmitted || string(job.CanonicalOperation) != string(first) {
		t.Fatalf("job after the retry %+v", job)
	}
	if jobs := w.node.ScheduledJobs(); len(jobs) != 1 || jobs[0].ID != second.JobID {
		t.Fatalf("the Node holds %+v", jobs)
	}
}

// #46: a pure Direct account's batch never becomes a bulk intent.
func TestBulkIntentRefusesADirectAccount(t *testing.T) {
	w := newWorld(t, worldSetup{Accounts: []string{"direct"}})
	var ids []string
	for index := 0; index < router.BulkIntentMinimum; index++ {
		ref := fmt.Sprintf("m%02d", index)
		if err := w.seedMessage(ref, 0, false); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, "msg-"+ref)
	}
	if _, err := w.router.PerformBulkIntent(w.ctx, router.BulkIntent{Account: w.accounts[0], Kind: sqlite.MailIntentArchive, MessageIDs: ids}); err != router.ErrNotBulk {
		t.Fatalf("err = %v, want notBulk", err)
	}
}
