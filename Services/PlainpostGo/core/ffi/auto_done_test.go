package ffi

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Auto Done in the core (auto_done.go): the Swift AutoDoneCoordinator's behaviour tests (Tests/PlainpostUITests/
// AutoLabels/AutoDoneTests.swift until the loop moved here), each pass run by hand on a writer whose loops are
// stopped, so nothing else passes meanwhile.

const autoDoneLabel = "lbl-promo"

// autoDoneCore is a writer over a seeded store with a Smart Inbox label with Auto Done, the AI switch on, its loops
// stopped, and its archives recorded (fail names the messages whose archive fails).
type autoDoneCore struct {
	t      *testing.T
	handle int64
	events *recorder
	c      *core
	db     *sqlite.DB
	now    time.Time

	mu       sync.Mutex
	archived []string
	fail     map[string]bool
}

func newAutoDoneCore(t *testing.T) *autoDoneCore {
	t.Helper()
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	c := lookup(handle)
	<-c.stopLoops()
	a := &autoDoneCore{t: t, handle: handle, events: events, c: c, db: db, now: time.Now(), fail: map[string]bool{}}
	previousNow, previousFault := autoDoneNow, autoDoneArchiveFault
	autoDoneNow = func() time.Time {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.now
	}
	autoDoneArchiveFault = func(id string) string {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.archived = append(a.archived, id)
		if a.fail[id] {
			return "the test's failure"
		}
		return ""
	}
	t.Cleanup(func() { autoDoneNow, autoDoneArchiveFault = previousNow, previousFault })
	a.exec(`INSERT INTO mail_labels (id, title, normalized_title, description, smart_inbox_enabled, created_at, updated_at, auto_done)
		VALUES (?, 'Promotions', 'promotions', 'Offers', 1, 0, 0, 1)`, autoDoneLabel)
	if _, err := db.SetAutoDoneHostEnabled(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	return a
}

func (a *autoDoneCore) exec(query string, args ...any) {
	a.t.Helper()
	if err := a.db.ExecForTest(context.Background(), query, args...); err != nil {
		a.t.Fatal(err)
	}
}

// insert stores a message of undoAccount in its INBOX (thread t1 unless named), sent after Auto Done was turned on,
// labelled by the Smart Inbox unless labelled is false.
func (a *autoDoneCore) insert(id, thread string, labelled bool) {
	a.insertFrom(id, thread, "promo@x.example", time.Now().Add(time.Minute))
	if labelled {
		a.exec(`INSERT INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at)
			VALUES (?, ?, 'smartInbox', '', 0)`, id, autoDoneLabel)
	}
}

func (a *autoDoneCore) insertFrom(id, thread, from string, sentAt time.Time) {
	a.t.Helper()
	uid := len(a.messages()) + 1
	a.exec(`INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, rfc_message_id, sent_at)
		VALUES (?, ?, ?, ?, 'S', '', 'personal', 'INBOX', ?, ?)`, id, undoAccount, thread, from, "<"+id+"@x.example>",
		float64(sentAt.Unix()))
	a.exec(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, 'INBOX', 7, ?, ?)`,
		undoAccount, uid, id)
}

func (a *autoDoneCore) messages() []map[string]any {
	rows, err := a.db.DumpRows(context.Background(), `SELECT id FROM messages`)
	if err != nil {
		a.t.Fatal(err)
	}
	return rows
}

func (a *autoDoneCore) pass() time.Duration { return a.c.autoDonePass(context.Background()) }

func (a *autoDoneCore) calls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.archived)
}

func (a *autoDoneCore) advance(d time.Duration) {
	a.mu.Lock()
	a.now = a.now.Add(d)
	a.mu.Unlock()
}

func (a *autoDoneCore) setFailing(ids ...string) {
	a.mu.Lock()
	a.fail = map[string]bool{}
	for _, id := range ids {
		a.fail[id] = true
	}
	a.mu.Unlock()
}

// logged is each message's auto_done_log reason ("" for none).
func (a *autoDoneCore) logged(ids ...string) []string {
	a.t.Helper()
	out := make([]string, len(ids))
	for i, id := range ids {
		rows, err := a.db.DumpRows(context.Background(), `SELECT reason FROM auto_done_log WHERE message_id = ?`, id)
		if err != nil {
			a.t.Fatal(err)
		}
		if len(rows) == 1 {
			out[i] = rows[0]["reason"].(string)
		}
	}
	return out
}

func (a *autoDoneCore) failing() bool {
	a.t.Helper()
	response := callCore(a.t, a.handle, map[string]any{"kind": "AutoDoneStatus"})
	if !response.Ok || response.Result.AutoDoneStatusResult == nil {
		a.t.Fatalf("AutoDoneStatus = %+v (error %+v)", response, response.Error)
	}
	return response.Result.AutoDoneStatusResult.Failing
}

func sorted(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

// nodeMessage is a Node-backed account's mirrored message (seedNodeAccount), labelled with Auto Done's label: the
// real route, whose store-first archive waits for the Node (no client runs).
func (a *autoDoneCore) nodeMessage(id string) {
	seedNodeAccount(a.t, a.db, "node", id)
	a.exec(`UPDATE messages SET sent_at = ?, thread_id = 't-node' WHERE id = ?`, float64(time.Now().Add(time.Minute).Unix()), id)
	a.exec(`INSERT INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at)
		VALUES (?, ?, 'smartInbox', '', 0)`, id, autoDoneLabel)
}

// outbox is the auto_done.v1 records queued for the Node, as record ID → payload.
func (a *autoDoneCore) outbox() map[string]string {
	rows, err := a.db.DumpRows(context.Background(), `SELECT record_id, CAST(payload AS TEXT) AS payload FROM core_user_record_outbox WHERE kind = 'auto_done.v1'`)
	if err != nil {
		a.t.Fatal(err)
	}
	out := map[string]string{}
	for _, row := range rows {
		out[row["record_id"].(string)] = row["payload"].(string)
	}
	return out
}

func TestAutoDoneArchivesAsTheRuleAndLogsIt(t *testing.T) {
	a := newAutoDoneCore(t)
	autoDoneArchiveFault = nil // the real route: a store-first archive through the router
	a.nodeMessage("m1")
	if wait := a.pass(); wait != 0 {
		t.Fatalf("pass wants another in %v (%s)", wait, a.c.autoDone.lastFailure)
	}
	if got := a.logged("m1"); got[0] != sqlite.AutoDoneDone {
		t.Fatalf("log = %v", got)
	}
	if inboxCopies(t, a.db, "m1") != 0 {
		t.Fatal("m1 is still in the Inbox")
	}
	rows, err := a.db.DumpRows(context.Background(), `SELECT kind, actor, not_before FROM mail_intent_journal WHERE message_id = 'm1'`)
	if err != nil || len(rows) != 1 {
		t.Fatalf("journal = %v, %v", rows, err)
	}
	var actor api.ActionActor
	if err := json.Unmarshal([]byte(rows[0]["actor"].(string)), &actor); err != nil || actor.Origin != "rule" || rows[0]["kind"] != "archive" ||
		rows[0]["not_before"] != nil {
		t.Fatalf("journal row %v (actor %+v, %v)", rows[0], actor, err)
	}
	activity, err := a.db.DumpRows(context.Background(), `SELECT origin, action FROM core_activity WHERE target_id = 'm1'`)
	if err != nil || len(activity) != 1 || activity[0]["origin"] != "rule" || activity[0]["action"] != "mail.archive" {
		t.Fatalf("activity = %v, %v", activity, err)
	}
	// Every device hears of it through the account's Node, keyed by the Node's message ID.
	payload := a.outbox()[triage.AutoDoneRecordID("node-m1")]
	record, err := triage.DecodeAutoDoneRecord([]byte(payload))
	if err != nil || record.MessageID != "node-m1" || record.LabelID != autoDoneLabel || record.Reason != "done" {
		t.Fatalf("auto_done.v1 = %s (%+v, %v)", payload, record, err)
	}
	// A second pass finds nothing: the log keeps it.
	a.pass()
	if rows, _ := a.db.DumpRows(context.Background(), `SELECT 1 FROM mail_intent_journal WHERE message_id = 'm1'`); len(rows) != 1 {
		t.Fatalf("archived again: %v", rows)
	}
}

// E takes the whole conversation; so does Auto Done, once and on every Inbox message of it.
func TestAutoDoneTakesTheConversationOnce(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("older", "t1", false)
	a.insert("m1", "t1", true)
	a.insert("m2", "t1", true)
	a.insert("elsewhere", "t2", false)
	a.pass()
	if got := sorted(a.calls()); !slices.Equal(got, []string{"m1", "m2", "older"}) {
		t.Fatalf("archived %v", got)
	}
	if got := a.logged("m1", "m2", "older", "elsewhere"); !slices.Equal(got, []string{"done", "done", "done", ""}) {
		t.Fatalf("log %v: what went along was auto-done too", got)
	}
}

func TestAutoDoneNotDoneAfterAutoDoneIsNeverRedone(t *testing.T) {
	a := newAutoDoneCore(t)
	autoDoneArchiveFault = nil
	a.nodeMessage("m1")
	a.pass()
	if a.logged("m1")[0] != sqlite.AutoDoneDone {
		t.Fatalf("log %v (%s)", a.logged("m1"), a.c.autoDone.lastFailure)
	}
	// ⇧E: the person moves it back to the Inbox (store first, as the apps do).
	moved := submitIntent(t, a.handle, a.events, 1, map[string]any{"kind": "MailboxAction", "accountID": intentAccount,
		"messageID": "m1", "action": "move", "destination": "INBOX", "operationID": "2d6e9e3a-7c2f-4b8a-9e3c-9f4a5b6c7d8e", "undoWindowMs": 0})
	if !moved.Ok {
		t.Fatalf("move back = %+v", moved.Error)
	}
	if got := a.logged("m1"); got[0] != sqlite.AutoDoneKept {
		t.Fatalf("log %v, want kept", got)
	}
	if got := a.outbox()[triage.AutoDoneRecordID("node-m1")]; !strings.Contains(got, `"reason":"kept"`) {
		t.Fatalf("auto_done.v1 = %s, want kept", got)
	}
	a.pass()
	if rows, _ := a.db.DumpRows(context.Background(), `SELECT 1 FROM mail_intent_journal WHERE message_id = 'm1' AND kind = 'archive'`); len(rows) != 1 {
		t.Fatalf("⇧E didn't stick: %v", rows)
	}
}

func TestAutoDoneRetriesAFailedArchiveAfterTenMinutes(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("m1", "t1", true)
	a.setFailing("m1")
	if wait := a.pass(); wait != autoDoneRetryDelay {
		t.Fatalf("next pass in %v, want the retry's", wait)
	}
	if len(a.calls()) != 1 || a.logged("m1")[0] != "" {
		t.Fatalf("calls %v, log %v: logged on success only", a.calls(), a.logged("m1"))
	}
	if !a.failing() {
		t.Fatal("AutoDoneStatus doesn't say it is failing")
	}
	a.pass()
	if len(a.calls()) != 1 {
		t.Fatal("tried again at once: store changes come fast")
	}
	a.advance(autoDoneRetryDelay + time.Second)
	a.setFailing()
	a.pass()
	if len(a.calls()) != 2 || a.logged("m1")[0] != sqlite.AutoDoneDone {
		t.Fatalf("calls %v, log %v", a.calls(), a.logged("m1"))
	}
	if a.failing() {
		t.Fatal("still failing after the retry went")
	}
	// AI off: nothing will be tried, so the line doesn't say it will.
	a.insert("m2", "t2", true)
	a.setFailing("m2")
	a.pass()
	if !a.failing() {
		t.Fatal("m2's failure isn't shown")
	}
	if response := callCore(t, a.handle, map[string]any{"kind": "SetAutoDoneHost", "enabled": false}); !response.Ok {
		t.Fatalf("SetAutoDoneHost = %+v", response.Error)
	}
	a.pass()
	if a.failing() {
		t.Fatal("failing with AI off")
	}
}

func TestAutoDoneAFailedSiblingWaitsItsOwnRetry(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("m1", "t1", true)
	a.insert("m2", "t1", true)
	a.setFailing("m1", "m2")
	a.pass()
	first := len(a.calls())
	if first != 1 {
		t.Fatalf("calls %v: it stops at the first failure; the other is its conversation", a.calls())
	}
	a.pass()
	if len(a.calls()) != first {
		t.Fatal("neither message is tried again before its time")
	}
	a.advance(autoDoneRetryDelay + time.Second)
	a.setFailing()
	a.pass()
	if got := sorted(a.calls()[first:]); !slices.Equal(got, []string{"m1", "m2"}) {
		t.Fatalf("retried %v", got)
	}
}

func TestAutoDoneNothingWhenAIIsOff(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("m1", "t1", true)
	if response := callCore(t, a.handle, map[string]any{"kind": "SetAutoDoneHost", "enabled": false}); !response.Ok {
		t.Fatalf("SetAutoDoneHost = %+v", response.Error)
	}
	a.pass()
	if len(a.calls()) != 0 {
		t.Fatalf("archived %v with AI off", a.calls())
	}
	if response := callCore(t, a.handle, map[string]any{"kind": "SetAutoDoneHost", "enabled": true}); !response.Ok {
		t.Fatalf("SetAutoDoneHost = %+v", response.Error)
	}
	a.pass()
	if !slices.Equal(a.calls(), []string{"m1"}) {
		t.Fatalf("archived %v", a.calls())
	}
}

func TestAutoDoneTheWholeConversationDecides(t *testing.T) {
	for _, tc := range []struct {
		name  string
		seed  func(a *autoDoneCore)
		about string
	}{
		{"a pinned sibling", func(a *autoDoneCore) {
			a.insertFrom("boss", "t1", "boss@x.example", time.Now().Add(time.Minute))
			a.exec(`INSERT INTO core_sender_split_overrides (address, target_split_id, updated_at, record_id) VALUES ('boss@x.example', 'important', 0, 's_boss')`)
		}, "a sender pinned to Important keeps it"},
		{"a sibling from before Auto Done", func(a *autoDoneCore) {
			a.insertFrom("old", "t1", "a@x.example", time.Now().Add(-time.Hour))
		}, "mail from before Auto Done keeps it"},
		{"an excluded sibling", func(a *autoDoneCore) {
			a.insertFrom("kept", "t1", "a@x.example", time.Now().Add(time.Minute))
			a.exec(`INSERT INTO message_label_exclusions (message_id, label_id, created_at) VALUES ('kept', ?, 0)`, autoDoneLabel)
		}, "a message the label was taken off keeps it"},
		{"a conversation the account wrote in", func(a *autoDoneCore) {
			a.exec(`INSERT INTO core_accounts (account_id, email, username, auth_kind, imap_host, imap_port, imap_security, smtp_host,
				smtp_port, smtp_security, created_at, updated_at)
				VALUES (?, 'me@x.example', 'me', 'password', 'imap.x.example', 993, 'ssl', 'smtp.x.example', 465, 'implicitTLS', 0, 0)`, undoAccount)
			a.insertFrom("mine", "t1", "me@x.example", time.Now().Add(time.Minute))
		}, "written in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAutoDoneCore(t)
			a.insert("promo", "t1", true)
			tc.seed(a)
			a.pass()
			if len(a.calls()) != 0 {
				t.Fatalf("archived %v: %s", a.calls(), tc.about)
			}
		})
	}
}

func TestAutoDoneWaitsWhileTheConversationIsOpenThenGoes(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("m1", "t1", true)
	hold := func(request map[string]any) {
		t.Helper()
		request["kind"], request["enabled"] = "SetAutoDoneHost", true
		if response := callCore(t, a.handle, request); !response.Ok {
			t.Fatalf("SetAutoDoneHost = %+v", response.Error)
		}
	}
	hold(map[string]any{"messageIDs": []string{"m1"}, "holdSeconds": 180})
	if wait := a.pass(); wait != autoDoneHeldDelay || len(a.calls()) != 0 {
		t.Fatalf("open: wait %v, calls %v", wait, a.calls())
	}
	hold(map[string]any{"conversationKeys": []string{"t1"}, "holdSeconds": 180})
	if wait := a.pass(); wait != autoDoneHeldDelay || len(a.calls()) != 0 {
		t.Fatalf("a parked reply: wait %v, calls %v", wait, a.calls())
	}
	// A quit app (in another process) holds nothing: the lease ends.
	a.advance(180*time.Second + time.Second)
	a.pass()
	if !slices.Equal(a.calls(), []string{"m1"}) {
		t.Fatalf("after the lease: calls %v", a.calls())
	}
}

func TestAutoDoneWaitsForASavedReplyDraft(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("m1", "t1", true)
	a.exec(`INSERT INTO drafts (id, payload_json) VALUES ('drf_1', ?)`,
		fmt.Sprintf(`{"createdBy":"local-user","sourceThreadID":"t1","accountID":%q}`, undoAccount))
	if wait := a.pass(); wait != autoDoneHeldDelay || len(a.calls()) != 0 {
		t.Fatalf("a saved reply: wait %v, calls %v", wait, a.calls())
	}
	a.exec(`DELETE FROM drafts`)
	a.pass()
	if !slices.Equal(a.calls(), []string{"m1"}) {
		t.Fatalf("calls %v", a.calls())
	}
}

func TestSetAutoDoneHostIsTheWritersAndKeepsTheSwitch(t *testing.T) {
	dir := t.TempDir()
	handle, db := openIntentCore(t, dir, newRecorder())
	if on, err := db.AutoDoneHostEnabled(context.Background()); err != nil || on {
		t.Fatalf("enabled before a host said = %t, %v", on, err)
	}
	if response := callCore(t, handle, map[string]any{"kind": "SetAutoDoneHost", "enabled": true, "holdSeconds": 0}); errorCode(response) != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("holdSeconds 0 = %+v", response)
	}
	if response := callCore(t, handle, map[string]any{"kind": "SetAutoDoneHost", "enabled": true}); !response.Ok {
		t.Fatalf("SetAutoDoneHost = %+v", response.Error)
	}
	Close(handle)
	handle, db = openIntentCore(t, dir, newRecorder())
	if on, err := db.AutoDoneHostEnabled(context.Background()); err != nil || !on {
		t.Fatalf("the switch after a reopen = %t, %v", on, err)
	}
	if response := callCore(t, handle, map[string]any{"kind": "AutoDoneStatus"}); !response.Ok || response.Result.AutoDoneStatusResult.Failing {
		t.Fatalf("AutoDoneStatus = %+v", response)
	}
}

// The loop runs on the writer's wake group: a Smart Inbox labelling nudges it, and it marks the mail Done.
func TestAutoDoneRunsWhenTheSmartInboxLabels(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	var mu sync.Mutex
	var archived []string
	previous := autoDoneArchiveFault
	autoDoneArchiveFault = func(id string) string {
		mu.Lock()
		defer mu.Unlock()
		archived = append(archived, id)
		return ""
	}
	t.Cleanup(func() { autoDoneArchiveFault = previous })
	a := &autoDoneCore{t: t, handle: handle, events: events, c: lookup(handle), db: db}
	a.exec(`INSERT INTO mail_labels (id, title, normalized_title, description, smart_inbox_enabled, created_at, updated_at, auto_done)
		VALUES (?, 'Promotions', 'promotions', 'Offers', 1, 0, 0, 1)`, autoDoneLabel)
	a.insert("m1", "t1", false)
	if response := callCore(t, handle, map[string]any{"kind": "SetAutoDoneHost", "enabled": true}); !response.Ok {
		t.Fatalf("SetAutoDoneHost = %+v", response.Error)
	}
	labelled := callCore(t, handle, map[string]any{"kind": "SetAILabels", "messageID": "m1", "labelIDs": []string{autoDoneLabel}})
	if !labelled.Ok {
		t.Fatalf("SetAILabels = %+v", labelled.Error)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && a.logged("m1")[0] == "" {
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(archived, []string{"m1"}) || a.logged("m1")[0] != sqlite.AutoDoneDone {
		t.Fatalf("archived %v, log %v", archived, a.logged("m1"))
	}
}

// Finding 4: a message whose archive failed more than 64 times still gets a real attempt. The failed tries are a
// prefix of its stable IDs, so the next ID is the first one past them, never a failed one (the journal would answer
// `failed` for good while the line says it will try again).
func TestAutoDoneOperationIDPastManyFailedTries(t *testing.T) {
	for _, failedTries := range []uint64{0, 1, 63, 64, 65, 200, 1000} {
		reads := 0
		id, err := autoDoneOperationIDWith("m1", func(id string) (bool, error) {
			reads++
			for attempt := range failedTries {
				if id == autoDoneAttemptID("m1", attempt) {
					return true, nil
				}
			}
			return false, nil
		})
		if err != nil || id != autoDoneAttemptID("m1", failedTries) {
			t.Fatalf("%d failed tries: id %s (%v), want try %d's", failedTries, id, err, failedTries)
		}
		if reads > 24 {
			t.Fatalf("%d failed tries took %d reads", failedTries, reads)
		}
	}
	// The IDs are the ones earlier builds journaled (a try already going is the same operation).
	if want := router.OperationIDDerivedFrom("plainpost.auto-done\x00m1\x003"); autoDoneAttemptID("m1", 3) != want {
		t.Fatalf("try 3 = %s, want %s", autoDoneAttemptID("m1", 3), want)
	}
}

// Finding 4 through the journal: 70 failed rows for a message, then its next archive is a new operation.
func TestAutoDoneArchiveAfterTheFailedTriesIsANewOperation(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("m1", "t1", true)
	for attempt := range uint64(70) {
		a.exec(`INSERT INTO mail_intent_journal (operation_id, account_id, kind, message_id, state, created_at, updated_at)
			VALUES (?, ?, 'archive', 'm1', 'failed', 0, 0)`, autoDoneAttemptID("m1", attempt), undoAccount)
	}
	id, err := autoDoneOperationID(context.Background(), a.db, "m1")
	if err != nil || id != autoDoneAttemptID("m1", 70) {
		t.Fatalf("id %s, %v: want try 70's", id, err)
	}
}

// Finding 5: opening another conversation in place of the held one (the same number of holds) frees the first at
// once, not at the held timer.
func TestAutoDoneSwitchingTheOpenConversationWakesTheLoop(t *testing.T) {
	a := newAutoDoneCore(t)
	woke := make(chan struct{}, 8)
	release := a.c.autoDone.nudge.Listen(func() { woke <- struct{}{} })
	defer release()
	hold := func(ids ...string) {
		t.Helper()
		if response := callCore(t, a.handle, map[string]any{"kind": "SetAutoDoneHost", "enabled": true, "messageIDs": ids}); !response.Ok {
			t.Fatalf("SetAutoDoneHost = %+v", response.Error)
		}
	}
	drain := func() int {
		n := 0
		for {
			select {
			case <-woke:
				n++
			default:
				return n
			}
		}
	}
	hold("a1")
	drain()
	hold("a1") // the same hold renewed: nothing freed
	if n := drain(); n != 0 {
		t.Fatalf("a renewal woke the loop %d times", n)
	}
	hold("b1") // A closed, B opened
	if n := drain(); n == 0 {
		t.Fatal("switching from A to B didn't wake the loop: A waits for the held timer")
	}
	hold("b1", "b2")
	if n := drain(); n != 0 {
		t.Fatal("holding more woke the loop")
	}
}

// Finding 6: a Direct move to the Inbox whose request is cancelled once the move went still writes kept.
func TestAutoDoneKeptFromAMoveWhoseRequestWasCancelled(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("m1", "t1", true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	keepMovedToInbox(ctx, a.db, api.MailboxAction{AccountID: undoAccount, MessageID: "m1", Action: api.MailboxActionActionMove,
		Destination: some("INBOX")})
	if got := a.logged("m1")[0]; got != sqlite.AutoDoneKept {
		t.Fatalf("m1 = %q, want kept", got)
	}
}

// Undo of an archive that already left journals its inverse, a move to the Inbox: the person kept it (decision 5).
func TestAutoDoneKeptFromAnUndoInverse(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("m1", "t1", true)
	archived := submitIntent(t, a.handle, a.events, 1, map[string]any{"kind": "MailboxAction", "accountID": undoAccount, "messageID": "m1",
		"action": "archive", "operationID": opA4, "undoWindowMs": 600000, "undoTitle": "Done"})
	if !archived.Ok || archived.Result.MailIntentDispatch.UndoEntryID == nil {
		t.Fatalf("MailboxAction = %+v (error %+v)", archived, archived.Error)
	}
	if got := a.logged("m1")[0]; got != sqlite.AutoDoneLeftInbox {
		t.Fatalf("after the archive m1 = %q, want leftInbox", got)
	}
	// It left (the provider took it): Undo can't cancel it, so it journals the inverse.
	a.exec(`UPDATE mail_intent_journal SET state = 'confirmed', route = 'direct' WHERE operation_id = ?`, opA4)
	undone := submitIntent(t, a.handle, a.events, 2, map[string]any{"kind": "Undo", "entryID": *archived.Result.MailIntentDispatch.UndoEntryID,
		"actor": person})
	if !undone.Ok || len(undone.Result.UndoResult.Steps) != 1 || undone.Result.UndoResult.Steps[0].UndoneBy != api.UndoStepUndoneByInverse {
		t.Fatalf("Undo = %+v (error %+v)", undone, undone.Error)
	}
	if got := a.logged("m1")[0]; got != sqlite.AutoDoneKept {
		t.Fatalf("after the Undo m1 = %q, want kept", got)
	}
}

// A Node account's bulk move to the Inbox (one bulk intent) keeps each labelled message it moved.
func TestAutoDoneKeptFromABulkMoveToTheInbox(t *testing.T) {
	a := newAutoDoneCore(t)
	ids := make([]string, 60)
	for index := range ids {
		ids[index] = fmt.Sprintf("msg-%03d", index)
	}
	seedNodeMessages(t, a.db, "node", []string{policy.BulkMailIntentsCapability}, ids)
	for _, id := range ids[:59] {
		a.exec(`INSERT INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at)
			VALUES (?, ?, 'smartInbox', '', 0)`, id, autoDoneLabel)
	}
	a.exec(`UPDATE mailbox_messages SET mailbox_path = 'Archive'`)
	a.exec(`UPDATE messages SET mailbox_path = 'Archive'`)
	moved := perform(t, a.handle, a.events, 1, map[string]any{"action": map[string]any{"kind": "mail.move", "messageIDs": ids, "destination": "INBOX"},
		"actor": person, "context": present, "idempotencyKey": actionKey})
	result := actionResult(t, moved)
	if result.Status != api.ActionResultStatusQueued && result.Status != api.ActionResultStatusDone {
		t.Fatalf("result %+v", result)
	}
	if jobs, err := a.db.BulkMailJobs(context.Background(), intentAccount, sqlite.BulkJobPending); err != nil || len(jobs) != 1 {
		t.Fatalf("jobs = %+v, %v: not one bulk intent", jobs, err)
	}
	logged := a.logged(ids...)
	for index, id := range ids {
		want := sqlite.AutoDoneKept
		if index == 59 {
			want = "" // no Auto Done label, no row
		}
		if logged[index] != want {
			t.Fatalf("%s = %q, want %q", id, logged[index], want)
		}
	}
}

// Auto Done's own store-first archive takes the Inbox copy out, which notes leftInbox; when it fails and the copy is
// back in the Inbox, that row goes, so the retry may take it (it never left).
func TestAutoDoneAFailedArchiveLeavesNoLeftInboxRow(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("m1", "t1", true)
	a.insert("m2", "t2", true)
	autoDoneArchiveFault = func(id string) string {
		// What the real route leaves behind a failure: the row its store-first change wrote, the copy put back
		// (m2's copy stays out: someone else archived it meanwhile).
		a.exec(`INSERT OR IGNORE INTO auto_done_log (message_id, label_id, account_id, done_at, reason) VALUES (?, ?, ?, 0, 'leftInbox')`,
			id, autoDoneLabel, undoAccount)
		if id == "m2" {
			a.exec(`DELETE FROM mailbox_messages WHERE message_id = 'm2'`)
		}
		return "the test's failure"
	}
	a.pass()
	if got := a.logged("m1", "m2"); got[0] != "" || got[1] != sqlite.AutoDoneLeftInbox {
		t.Fatalf("log %v: m1 is back in the Inbox (no row); m2 left (its row stays)", got)
	}
}

// Finding 3: a host in the core's own process (the iPhone app) holds without a lease: suspended, it can't renew while
// the core runs passes in its background windows, so the open conversation stays held until the host lets it go.
func TestAutoDoneHoldsWithoutALeaseLastUntilTheHostLetsGo(t *testing.T) {
	a := newAutoDoneCore(t)
	a.insert("m1", "t1", true)
	hold := func(ids ...string) {
		t.Helper()
		if response := callCore(t, a.handle, map[string]any{"kind": "SetAutoDoneHost", "enabled": true, "messageIDs": ids}); !response.Ok {
			t.Fatalf("SetAutoDoneHost = %+v", response.Error)
		}
	}
	hold("m1")
	a.advance(6 * time.Hour) // the app suspended with the conversation open
	if wait := a.pass(); wait != autoDoneHeldDelay || len(a.calls()) != 0 {
		t.Fatalf("hours later: wait %v, calls %v: the open conversation was marked Done", wait, a.calls())
	}
	hold()
	a.pass()
	if !slices.Equal(a.calls(), []string{"m1"}) {
		t.Fatalf("after the host let go: calls %v", a.calls())
	}
}
