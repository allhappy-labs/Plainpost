package ffi

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Send & Done in the core (send_and_done.go): each pass run by hand on a writer whose loops are stopped, its clock
// moved by the test. The sends are core_jobs rows the test writes and moves (a device send), or a stubbed Node
// listing (a Node send); the Done is the real PerformAction through the router.

type sendAndDoneCore struct {
	t      *testing.T
	handle int64
	events *recorder
	c      *core
	db     *sqlite.DB

	mu   sync.Mutex
	now  time.Time
	node map[string]sendAndDoneNodeJob
	// listings counts the Node listings read.
	listings int
	// onListing, when set, runs as the Node is asked (a test's concurrent write).
	onListing func()
	// nodeDown: the Node can't be asked.
	nodeDown bool
}

func newSendAndDoneCore(t *testing.T) *sendAndDoneCore {
	t.Helper()
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	c := lookup(handle)
	<-c.stopLoops()
	s := &sendAndDoneCore{t: t, handle: handle, events: events, c: c, db: db, now: time.Now(), node: map[string]sendAndDoneNodeJob{}}
	previousNow, previousNode := sendAndDoneNow, sendAndDoneNodeJobs
	sendAndDoneNow = func() time.Time {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.now
	}
	sendAndDoneNodeJobs = func(string) (map[string]sendAndDoneNodeJob, bool) {
		s.mu.Lock()
		s.listings++
		hook := s.onListing
		s.mu.Unlock()
		if hook != nil {
			hook()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.nodeDown {
			return nil, false
		}
		out := map[string]sendAndDoneNodeJob{}
		for k, v := range s.node {
			out[k] = v
		}
		return out, true
	}
	t.Cleanup(func() { sendAndDoneNow, sendAndDoneNodeJobs = previousNow, previousNode })
	return s
}

func (s *sendAndDoneCore) exec(query string, args ...any) {
	s.t.Helper()
	if err := s.db.ExecForTest(context.Background(), query, args...); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sendAndDoneCore) advance(d time.Duration) {
	s.mu.Lock()
	s.now = s.now.Add(d)
	s.mu.Unlock()
}

// setNode lists jobID on the Node in state, due 5 s after the test's now (a send's Undo window and margin).
func (s *sendAndDoneCore) setNode(jobID, state string) {
	s.mu.Lock()
	due := s.now.Add(5 * time.Second)
	if job, ok := s.node[jobID]; ok {
		due = job.DueAt
	}
	s.node[jobID] = sendAndDoneNodeJob{State: state, DueAt: due}
	s.mu.Unlock()
}

func (s *sendAndDoneCore) setNodeDown(down bool) {
	s.mu.Lock()
	s.nodeDown = down
	s.mu.Unlock()
}

func (s *sendAndDoneCore) nodeListings() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listings
}

func (s *sendAndDoneCore) pass() time.Duration { return s.c.sendAndDonePass(context.Background()) }

// directMessage stores a message of the Direct account undoAccount in mailbox (thread t1).
func (s *sendAndDoneCore) directMessage(id, mailbox string, uid int) {
	s.exec(`INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, rfc_message_id, sent_at)
		VALUES (?, ?, 't1', 'a@example.test', 'Plan', '', 'personal', ?, ?, 0)`, id, undoAccount, mailbox, "<"+id+"@example.test>")
	s.exec(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, ?, 7, ?, ?)`,
		undoAccount, mailbox, uid, id)
}

// job writes an undoSend job of undoAccount due in a few seconds.
func (s *sendAndDoneCore) job(id string) {
	due := sqlite.TimeSeconds(s.now.Add(5 * time.Second))
	s.exec(`INSERT INTO core_jobs (id, kind, account_id, due_at, run_at, payload_json, state, created_at, expected_source_generation)
		VALUES (?, 'undoSend', ?, ?, ?, '{}', 'scheduled', ?, 0)`, id, undoAccount, due, due, due)
}

func (s *sendAndDoneCore) finishJob(id, state string) {
	at := sqlite.TimeSeconds(s.now)
	if state == "failed" {
		s.exec(`UPDATE core_jobs SET state = 'failed', finished_at = ?, failure_reason = 'refused' WHERE id = ?`, at, id)
		return
	}
	s.exec(`UPDATE core_jobs SET state = ?, finished_at = ?, claimed_at = ? WHERE id = ?`, state, at, at, id)
}

func (s *sendAndDoneCore) arm(id, account, messageID string, sends ...map[string]any) {
	s.t.Helper()
	s.armWith(id, account, messageID, nil, sends...)
}

// armWith arms with more request members (reach, leftOut).
func (s *sendAndDoneCore) armWith(id, account, messageID string, more map[string]any, sends ...map[string]any) {
	s.t.Helper()
	if sends == nil {
		sends = []map[string]any{}
	}
	request := map[string]any{"kind": "ArmSendAndDone", "id": id, "accountID": account, "messageID": messageID, "sends": sends,
		"undoWindowMs": 60000}
	for k, v := range more {
		request[k] = v
	}
	response := callCore(s.t, s.handle, request)
	if !response.Ok {
		s.t.Fatalf("ArmSendAndDone = %+v", response.Error)
	}
}

// send names a job; the core tells its route.
func jobSend(jobID string) map[string]any { return map[string]any{"jobID": jobID} }

// record is the stored record of id.
func (s *sendAndDoneCore) record(id string) sqlite.SendAndDoneRecord {
	s.t.Helper()
	record, found, err := s.db.SendAndDone(context.Background(), id)
	if err != nil || !found {
		s.t.Fatalf("record %s: found %v, %v", id, found, err)
	}
	return record
}

// status is SendAndDoneStatus of id; nil when the core doesn't hold it.
func (s *sendAndDoneCore) status(id string) *api.SendAndDoneStatusResult {
	s.t.Helper()
	response := callCore(s.t, s.handle, map[string]any{"kind": "SendAndDoneStatus", "id": id})
	if !response.Ok {
		if response.Error != nil && response.Error.Code == api.CoreErrorCodeNotFound {
			return nil
		}
		s.t.Fatalf("SendAndDoneStatus = %+v", response.Error)
	}
	return response.Result.SendAndDoneStatusResult
}

// ended is the SendAndDoneEnded events so far.
func (s *sendAndDoneCore) ended() []api.SendAndDoneEnded {
	var out []api.SendAndDoneEnded
	for _, e := range s.events.snapshot() {
		if e.Event.SendAndDoneEnded != nil {
			out = append(out, *e.Event.SendAndDoneEnded)
		}
	}
	return out
}

func (s *sendAndDoneCore) outcome(id string) string {
	s.t.Helper()
	st := s.status(id)
	if st == nil {
		s.t.Fatalf("no status for %s", id)
	}
	if st.Armed {
		return "armed"
	}
	return string(*st.Outcome)
}

func TestSendAndDoneMarksTheConversationDoneOnceItsSendWent(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.directMessage("m0", "INBOX", 2)    // the conversation's other Inbox message
	s.directMessage("mS", "Sent", 3)     // the reply's Sent copy: not the Inbox's
	s.directMessage("other", "INBOX", 4) // another conversation
	s.exec(`UPDATE messages SET thread_id = 't2' WHERE id = 'other'`)
	s.job("job-1")
	s.arm("sd-1", undoAccount, "m1", jobSend("job-1"))

	// Inside the undo window: nothing yet, and the next look comes once the job is due.
	wait := s.pass()
	if wait <= 0 || wait > 8*time.Second {
		t.Fatalf("pass wants the next in %v, want by the job's due time", wait)
	}
	if inboxCopies(t, s.db, "m1") != 1 || s.outcome("sd-1") != "armed" {
		t.Fatal("marked Done before the send went")
	}

	s.advance(6 * time.Second)
	s.finishJob("job-1", "done")
	if wait := s.pass(); wait != 0 {
		t.Fatalf("pass wants another in %v after the Done", wait)
	}
	for _, id := range []string{"m1", "m0"} {
		if inboxCopies(t, s.db, id) != 0 {
			t.Fatalf("%s is still in the Inbox", id)
		}
	}
	if inboxCopies(t, s.db, "other") != 1 {
		t.Fatal("another conversation was marked Done")
	}
	st := s.status("sd-1")
	if st.Armed || *st.Outcome != api.SendAndDoneOutcomeDone || st.UndoEntryID == nil || st.MessageID != "m1" {
		t.Fatalf("status = %+v", st)
	}
	ended := s.ended()
	if len(ended) != 1 || ended[0].Outcome != api.SendAndDoneOutcomeDone || deref(ended[0].UndoEntryID) != *st.UndoEntryID {
		t.Fatalf("ended = %+v", ended)
	}
	// One undo entry, the Done's, the person's.
	var done []api.UndoEntry
	for _, entry := range undoStack(t, s.handle) {
		if entry.ID == *st.UndoEntryID {
			done = append(done, entry)
		}
	}
	if len(done) != 1 || done[0].Title != "Done" {
		t.Fatalf("undo stack = %+v", undoStack(t, s.handle))
	}
	rows, err := s.db.DumpRows(context.Background(), `SELECT actor FROM mail_intent_journal WHERE message_id = 'm1'`)
	if err != nil || len(rows) != 1 {
		t.Fatalf("journal = %v, %v", rows, err)
	}
	var actor api.ActionActor
	if err := json.Unmarshal([]byte(rows[0]["actor"].(string)), &actor); err != nil || actor.Origin != api.ActionActorOriginHuman {
		t.Fatalf("actor = %s (%v)", rows[0]["actor"], err)
	}

	// A pass later makes it again nothing; ten minutes on the record goes.
	s.pass()
	if len(s.ended()) != 1 {
		t.Fatal("the end was told twice")
	}
	s.advance(sendAndDoneKept + time.Second) // the record keeps seconds as a float
	s.pass()
	if s.status("sd-1") != nil {
		t.Fatal("the ended record outlived its ten minutes")
	}
}

func TestSendAndDoneUndoSendCancelsTheDone(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.job("job-1")
	s.arm("sd-1", undoAccount, "m1", jobSend("job-1"))
	s.pass()
	response := callCore(t, s.handle, map[string]any{"kind": "CancelJob", "jobID": "job-1"})
	if !response.Ok || !response.Result.CancelJobResult.Cancelled {
		t.Fatalf("CancelJob = %+v", response)
	}
	if s.outcome("sd-1") != "cancelled" {
		t.Fatalf("outcome = %s", s.outcome("sd-1"))
	}
	s.advance(time.Minute)
	s.pass()
	if inboxCopies(t, s.db, "m1") != 1 {
		t.Fatal("an undone send marked its conversation Done")
	}
	if ended := s.ended(); len(ended) != 1 || ended[0].Outcome != api.SendAndDoneOutcomeCancelled {
		t.Fatalf("ended = %+v", ended)
	}
	// Armed again under the same ID after its end: it stays as it ended.
	s.arm("sd-1", undoAccount, "m1")
	s.pass()
	if inboxCopies(t, s.db, "m1") != 1 || s.outcome("sd-1") != "cancelled" {
		t.Fatal("a re-arm of an ended Send & Done made a Done")
	}
}

func TestSendAndDoneJobGoneBeforeTheArmIsCancelled(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.arm("sd-1", undoAccount, "m1", jobSend("job-never"))
	s.pass()
	if s.outcome("sd-1") != "cancelled" || inboxCopies(t, s.db, "m1") != 1 {
		t.Fatalf("outcome = %s", s.outcome("sd-1"))
	}
}

func TestSendAndDoneFailedSendDoesNoDone(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.job("job-1")
	s.arm("sd-1", undoAccount, "m1", jobSend("job-1"))
	s.advance(6 * time.Second)
	s.finishJob("job-1", "failed")
	s.pass()
	if s.outcome("sd-1") != "notSent" || inboxCopies(t, s.db, "m1") != 1 {
		t.Fatalf("outcome = %s", s.outcome("sd-1"))
	}
}

func TestSendAndDoneWaitsForEverySend(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.job("job-1")
	s.job("job-2")
	s.arm("sd-1", undoAccount, "m1", jobSend("job-1"), jobSend("job-2"))
	s.advance(6 * time.Second)
	s.finishJob("job-1", "done")
	if wait := s.pass(); wait <= 0 || wait > sendAndDoneLongestWait {
		t.Fatalf("pass wants the next in %v, want a look by %v", wait, sendAndDoneLongestWait)
	}
	if inboxCopies(t, s.db, "m1") != 1 {
		t.Fatal("Done before the batch's last send went")
	}
	s.finishJob("job-2", "done")
	s.pass()
	if s.outcome("sd-1") != "done" || inboxCopies(t, s.db, "m1") != 0 {
		t.Fatalf("outcome = %s", s.outcome("sd-1"))
	}
}

func TestSendAndDoneWithNoSendsIsDoneAtOnce(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.arm("sd-1", undoAccount, "m1")
	s.pass()
	if s.outcome("sd-1") != "done" || inboxCopies(t, s.db, "m1") != 0 {
		t.Fatalf("outcome = %s (%s)", s.outcome("sd-1"), deref(s.status("sd-1").Failure))
	}
}

func TestSendAndDoneExpiresAfterADay(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.job("job-1")
	s.exec(`UPDATE core_jobs SET state = 'running' WHERE id = 'job-1'`)
	s.arm("sd-1", undoAccount, "m1", jobSend("job-1"))
	s.advance(schedule.MissedSendAfter + time.Second)
	s.pass()
	if s.outcome("sd-1") != "expired" || inboxCopies(t, s.db, "m1") != 1 {
		t.Fatalf("outcome = %s", s.outcome("sd-1"))
	}
}

func TestSendAndDoneOnANodeBackedAccount(t *testing.T) {
	s := newSendAndDoneCore(t)
	seedNodeAccount(t, s.db, "node", "n1")
	s.setNode("nj-1", "scheduled")
	s.arm("sd-1", intentAccount, "n1", jobSend("nj-1"))
	if route := s.record("sd-1").Sends[0].Route; route != sqlite.SendAndDoneRouteNode {
		t.Fatalf("route = %s, want the core to tell a Node-backed account's send", route)
	}
	// Inside its Undo window: the next look comes once the Node's job is due, and doesn't hold a RunFor window.
	if wait := s.pass(); wait <= 0 || wait > 8*time.Second {
		t.Fatalf("pass wants the next in %v, want by the job's due time", wait)
	}
	if s.c.sendAndDone.holds.Load() || !s.c.sendAndDone.nodeArms.Load() {
		t.Fatal("a wait on the Node holds a RunFor window, or isn't followed on a mirror commit")
	}
	s.setNode("nj-1", "done")
	s.advance(sendAndDoneNodeGap)
	s.pass()
	if s.outcome("sd-1") != "done" || inboxCopies(t, s.db, "n1") != 0 {
		t.Fatalf("outcome = %s, inbox %d", s.outcome("sd-1"), inboxCopies(t, s.db, "n1"))
	}
	// The Node-backed archive is the router's store-first intent, waiting for the Node.
	rows, err := s.db.DumpRows(context.Background(), `SELECT kind FROM mail_intent_journal WHERE message_id = 'n1'`)
	if err != nil || len(rows) != 1 || rows[0]["kind"] != "archive" {
		t.Fatalf("journal = %v, %v", rows, err)
	}
}

func TestSendAndDoneNodeSendUndoneFailedOrNeverListed(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		after       time.Duration
		want        string
	}{
		{"cancelled on the Node", "cancelled", 0, "cancelled"},
		{"failed on the Node", "failed", 0, "notSent"},
		{"not listed yet", "", 0, "armed"},
		{"never listed", "", sendAndDoneUnlisted + time.Second, "notSent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSendAndDoneCore(t)
			seedNodeAccount(t, s.db, "node", "n1")
			if tc.state != "" {
				s.setNode("nj-1", tc.state)
			}
			s.arm("sd-1", intentAccount, "n1", jobSend("nj-1"))
			s.advance(tc.after)
			s.pass()
			if got := s.outcome("sd-1"); got != tc.want || inboxCopies(t, s.db, "n1") != 1 {
				t.Fatalf("outcome = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestSendAndDoneRefusesABadID(t *testing.T) {
	s := newSendAndDoneCore(t)
	response := callCore(t, s.handle, map[string]any{"kind": "ArmSendAndDone", "id": "a b", "accountID": undoAccount,
		"messageID": "m1", "sends": []any{}})
	if response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("ArmSendAndDone = %+v", response)
	}
}

func TestSendAndDoneKeyIsAStableUUID(t *testing.T) {
	a, b := sendAndDoneKey("sd-1"), sendAndDoneKey("sd-1")
	if a != b || !canonicalUUIDForTest(a) || a == sendAndDoneKey("sd-2") {
		t.Fatalf("keys %s, %s", a, b)
	}
}

func canonicalUUIDForTest(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
				return false
			}
		}
	}
	return true
}

// Finding 1: the Done takes the conversation as it was when it was armed; a reply that lands after Send stays.
func TestSendAndDoneLeavesAReplyThatCameAfterTheArm(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.directMessage("m0", "INBOX", 2)
	s.job("job-1")
	s.arm("sd-1", undoAccount, "m1", jobSend("job-1"))
	s.directMessage("late", "INBOX", 3) // the thread's new message, after Send
	s.advance(6 * time.Second)
	s.finishJob("job-1", "done")
	s.pass()
	if s.outcome("sd-1") != "done" {
		t.Fatalf("outcome = %s", s.outcome("sd-1"))
	}
	if inboxCopies(t, s.db, "m1") != 0 || inboxCopies(t, s.db, "m0") != 0 {
		t.Fatal("the conversation as armed wasn't marked Done")
	}
	if inboxCopies(t, s.db, "late") != 1 {
		t.Fatal("a reply that came after Send was archived with the Done")
	}
}

// Finding 1: a message of the snapshot no longer in the Inbox at the Done is skipped, not refused.
func TestSendAndDoneSkipsACopyArchivedMeanwhile(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.directMessage("m0", "INBOX", 2)
	s.arm("sd-1", undoAccount, "m1", jobSend("job-1"))
	s.exec(`DELETE FROM mailbox_messages WHERE message_id = 'm0'`)
	s.job("job-1")
	s.finishJob("job-1", "done")
	s.pass()
	if got := s.outcome("sd-1"); got != "done" {
		t.Fatalf("outcome = %s (%s)", got, deref(s.status("sd-1").Failure))
	}
}

// Finding 3: the Done reaches what the window hid: the message alone (scope message), the conversation only for a
// row in the Inbox (requireMember), and never a copy in a folder left out.
func TestSendAndDoneTakesTheShellsReach(t *testing.T) {
	for _, tc := range []struct {
		name     string
		more     map[string]any
		inInbox  bool
		archived []string
		kept     []string
	}{
		{"message", map[string]any{"reach": map[string]any{"scope": "message"}}, true, []string{"m1"}, []string{"m0", "mF"}},
		{"reader", map[string]any{"reach": map[string]any{"scope": "conversation", "requireMember": false}}, true,
			[]string{"m1", "m0", "mF"}, nil},
		{"reader, a folder left out", map[string]any{"reach": map[string]any{"scope": "conversation"},
			"leftOut": map[string]any{"folders": []any{map[string]any{"accountID": undoAccount, "paths": []string{"Projects"}}},
				"ownAddresses": []string{}}}, true, []string{"m1", "m0"}, []string{"mF"}},
		{"threaded list, a row outside the Inbox", map[string]any{"reach": map[string]any{"scope": "conversation", "requireMember": true}},
			false, nil, []string{"m0", "mF"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSendAndDoneCore(t)
			mailbox := "INBOX"
			if !tc.inInbox {
				mailbox = "Archive"
			}
			s.directMessage("m1", mailbox, 1)
			s.directMessage("m0", "INBOX", 2)
			s.directMessage("mF", "INBOX", 3)
			s.exec(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, 'Projects', 7, 9, 'mF')`, undoAccount)
			s.armWith("sd-1", undoAccount, "m1", tc.more)
			s.pass()
			for _, id := range tc.archived {
				if inboxCopies(t, s.db, id) != 0 {
					t.Errorf("%s wasn't marked Done", id)
				}
			}
			for _, id := range tc.kept {
				if inboxCopies(t, s.db, id) != 1 {
					t.Errorf("%s was marked Done, out of the window's reach", id)
				}
			}
		})
	}
}

// Finding 2: a later arm of the same ID with no sends never drops the job an earlier one named: the Done still
// waits for it, and Undo Send still takes it back.
func TestSendAndDoneLaterArmKeepsTheEarlierSends(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.job("job-1")
	s.arm("sd-1", undoAccount, "m1", jobSend("job-1"))
	s.arm("sd-1", undoAccount, "m1") // the shell's no-sends arm, after the job's
	s.pass()
	if s.outcome("sd-1") != "armed" || inboxCopies(t, s.db, "m1") != 1 {
		t.Fatal("a no-sends arm made the Done though its job is still to send")
	}
	if sends := s.record("sd-1").Sends; len(sends) != 1 || sends[0].JobID != "job-1" || sends[0].Route != sqlite.SendAndDoneRouteDevice {
		t.Fatalf("sends = %+v", sends)
	}
	// One armed first with no sends, not yet made, gains the job.
	s.directMessage("m2", "INBOX", 2)
	s.exec(`UPDATE messages SET thread_id = 't2' WHERE id = 'm2'`)
	s.job("job-2")
	s.arm("sd-2", undoAccount, "m2")
	s.arm("sd-2", undoAccount, "m2", jobSend("job-2"))
	s.pass()
	if s.outcome("sd-2") != "armed" {
		t.Fatalf("outcome = %s, want it waiting for the job it gained", s.outcome("sd-2"))
	}
	callCore(t, s.handle, map[string]any{"kind": "CancelJob", "jobID": "job-1"})
	if s.outcome("sd-1") != "cancelled" {
		t.Fatalf("Undo Send left sd-1 %s", s.outcome("sd-1"))
	}
}

// Findings 4 and 7: a device send that waits to try again is handed to the core's scheduler, so the Done is made
// then, as the Mac's "Sending later" made it; one still being sent is looked at again with a growing wait that
// holds a RunFor window (it is this core's own work).
func TestSendAndDoneDeviceSendRetryingOrGoing(t *testing.T) {
	s := newSendAndDoneCore(t)
	s.directMessage("m1", "INBOX", 1)
	s.job("job-1")
	s.arm("sd-1", undoAccount, "m1", jobSend("job-1"))
	s.advance(8 * time.Second) // past its due time and the margin
	s.exec(`UPDATE core_jobs SET state = 'running', attempts = 1 WHERE id = 'job-1'`)
	var waits []time.Duration
	for range 4 {
		waits = append(waits, s.pass())
	}
	for i, wait := range waits {
		if want := backoff(i, sendAndDoneFirstWait, sendAndDoneLongestWait); wait != want {
			t.Fatalf("waits = %v, want each one doubled from %v", waits, sendAndDoneFirstWait)
		}
	}
	if !s.c.sendAndDone.holds.Load() {
		t.Fatal("a send going out on this device doesn't hold a RunFor window")
	}
	// Its attempt didn't reach the server: back to scheduled, to try again later.
	s.exec(`UPDATE core_jobs SET state = 'scheduled', run_at = ? WHERE id = 'job-1'`, sqlite.TimeSeconds(s.now.Add(time.Hour)))
	s.pass()
	if s.outcome("sd-1") != "done" || inboxCopies(t, s.db, "m1") != 0 {
		t.Fatalf("outcome = %s, want the Done made once the core holds the retry", s.outcome("sd-1"))
	}
}

// Findings 4 and 7: a Node send queued past its due time is handed to the Node's scheduler: the Done is made then,
// not when the Node sends it (hours later for a Node that is behind). Listings are rate-limited whatever the
// nudges, and an unreachable Node backs off without holding a RunFor window.
func TestSendAndDoneNodeSendQueuedRateLimitedAndUnreachable(t *testing.T) {
	s := newSendAndDoneCore(t)
	seedNodeAccount(t, s.db, "node", "n1")
	s.setNode("nj-1", "scheduled")
	s.arm("sd-1", intentAccount, "n1", jobSend("nj-1"))
	s.pass()
	for range 5 { // nudges in a burst (mirror commits): one listing
		s.pass()
	}
	if got := s.nodeListings(); got != 1 {
		t.Fatalf("listings = %d in a burst, want 1", got)
	}
	// Past its due time, still scheduled on the Node: queued there, so the Done is made.
	s.advance(8 * time.Second)
	s.pass()
	if s.outcome("sd-1") != "done" || inboxCopies(t, s.db, "n1") != 0 {
		t.Fatalf("outcome = %s, want the Done once the Node holds it past its Undo window", s.outcome("sd-1"))
	}

	u := newSendAndDoneCore(t)
	seedNodeAccount(t, u.db, "node", "n1")
	u.setNodeDown(true)
	u.arm("sd-1", intentAccount, "n1", jobSend("nj-1"))
	var waits []time.Duration
	for range 4 {
		waits = append(waits, u.pass())
		u.advance(sendAndDoneNodeLongestWait)
	}
	for i, wait := range waits {
		if want := backoff(i, sendAndDoneNodeFirstWait, sendAndDoneNodeLongestWait); wait != want {
			t.Fatalf("waits = %v, want a back-off from %v", waits, sendAndDoneNodeFirstWait)
		}
	}
	if u.c.sendAndDone.holds.Load() {
		t.Fatal("a wait on an unreachable Node holds a RunFor window")
	}
	if u.outcome("sd-1") != "armed" {
		t.Fatalf("outcome = %s", u.outcome("sd-1"))
	}
}

// Finding 4: a Node send the Node listed, then couldn't be asked about, is queued there once its due time passed.
func TestSendAndDoneNodeListedThenUnreachableIsQueued(t *testing.T) {
	s := newSendAndDoneCore(t)
	seedNodeAccount(t, s.db, "node", "n1")
	s.setNode("nj-1", "scheduled")
	s.arm("sd-1", intentAccount, "n1", jobSend("nj-1"))
	s.pass()
	if s.record("sd-1").Sends[0].DueAt == 0 {
		t.Fatal("the Node's due time wasn't kept")
	}
	s.setNodeDown(true)
	s.advance(8 * time.Second)
	s.pass()
	if s.outcome("sd-1") != "done" {
		t.Fatalf("outcome = %s", s.outcome("sd-1"))
	}
}

// Finding 8: a pass that read the record before a cancel never writes it back over the cancel, and the end is told
// once.
func TestSendAndDonePassNeverWritesOverACancel(t *testing.T) {
	s := newSendAndDoneCore(t)
	seedNodeAccount(t, s.db, "node", "n1")
	s.setNode("nj-1", "scheduled")
	s.arm("sd-1", intentAccount, "n1", jobSend("nj-1"))
	s.onListing = func() {
		release := s.c.useStore()
		defer release()
		s.c.cancelSendAndDone(context.Background(), "nj-1") // Undo Send while the pass asks the Node
	}
	s.pass() // it learns the Node's due time (a change to write) after the cancel
	s.onListing = nil
	if got := s.outcome("sd-1"); got != "cancelled" {
		t.Fatalf("outcome = %s: a stale pass wrote over the cancel", got)
	}
	s.setNode("nj-1", "done")
	s.advance(time.Minute)
	s.pass()
	if ended := s.ended(); len(ended) != 1 || ended[0].Outcome != api.SendAndDoneOutcomeCancelled {
		t.Fatalf("ended = %+v, want one cancelled", ended)
	}
	if inboxCopies(t, s.db, "n1") != 1 {
		t.Fatal("an undone send was marked Done")
	}
}

func TestSendAndDoneRecordWritesAreCompareAndSet(t *testing.T) {
	s := newSendAndDoneCore(t)
	ctx := context.Background()
	record := sqlite.SendAndDoneRecord{ID: "sd-1", AccountID: undoAccount, MessageID: "m1", Sends: []sqlite.SendAndDoneSend{}}
	if ok, err := s.db.InsertSendAndDone(ctx, record); !ok || err != nil {
		t.Fatalf("insert = %v, %v", ok, err)
	}
	if ok, _ := s.db.InsertSendAndDone(ctx, record); ok {
		t.Fatal("a second insert replaced the record")
	}
	stored := s.record("sd-1")
	stale := stored
	stored.Outcome = "cancelled"
	if ok, err := s.db.UpdateSendAndDone(ctx, stored); !ok || err != nil {
		t.Fatalf("update = %v, %v", ok, err)
	}
	stale.Making = true
	if ok, _ := s.db.UpdateSendAndDone(ctx, stale); ok {
		t.Fatal("a write over a stale version held")
	}
	if got := s.record("sd-1"); got.Outcome != "cancelled" || got.Making || got.Version != 2 {
		t.Fatalf("record = %+v", got)
	}
}
