//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Ports the key assertions of NodeMailModeStoreTests / AccountMailSourceTests (mail sources) and the Node send
// reservation tests against the ops.

const (
	testNodeID   = "6f1c2a8e-4b7d-4c1e-9a3f-2d5e8b9c0a1f"
	testNodeID2  = "7f1c2a8e-4b7d-4c1e-9a3f-2d5e8b9c0a1f"
	testLogical  = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" // 43 chars, last 'A' = 0
	testLogical2 = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBA"
)

func nodeSource(account string, generation int64, mode string) map[string]any {
	return map[string]any{"accountID": account, "kind": "node_backed", "mode": mode, "nodeID": testNodeID,
		"logicalMailboxID": testLogical, "providerIdentity": "imap:user@example.test", "generation": generation}
}

func storedSource(t *testing.T, db *DB, account string) (kind string, mode *string, generation int64) {
	t.Helper()
	var m *string
	if err := db.db.QueryRow(`SELECT kind, mode, generation FROM account_mail_sources WHERE account_id = ?`, account).
		Scan(&kind, &m, &generation); err != nil {
		t.Fatal(err)
	}
	return kind, m, generation
}

func TestCreateNodeBackedAccountIsIdempotentPerNodeMailbox(t *testing.T) {
	db := journalStore(t)
	var created CreateNodeBackedAccountResult
	if err := applyJournal(t, db, "CreateNodeBackedAccount", map[string]any{"accountID": "acc",
		"source": nodeSource("acc", 1, "node"), "accountExists": false}, &created); err != nil {
		t.Fatal(err)
	}
	if !created.Created || created.AccountID != "acc" {
		t.Fatalf("created = %+v", created)
	}
	var inbox string
	if err := db.db.QueryRow(`SELECT path || special_use FROM mailboxes WHERE id = 'mbx_acc_inbox' AND account_id = 'acc'`).Scan(&inbox); err != nil || inbox != `INBOX\Inbox` {
		t.Fatalf("inbox = %q (%v)", inbox, err)
	}
	// The accounts change, then the source write (P6-e's sourceChanged).
	if c := changeKinds(t, db); len(c) != 2 || c[0].Kind != ChangeAccounts || fmt.Sprint(c[0].IDs) != "[acc]" ||
		c[1].Kind != ChangeSourceChanged || c[1].Source == nil || c[1].Source.To != "node" || c[1].Source.From != nil {
		t.Fatalf("changes = %+v", c)
	}
	// The same Node mailbox again (even under another account) returns the bound account, unchanged.
	if err := applyJournal(t, db, "CreateNodeBackedAccount", map[string]any{"accountID": "acc2",
		"source": nodeSource("acc2", 1, "node"), "accountExists": true}, &created); err != nil {
		t.Fatal(err)
	}
	if created.Created || created.AccountID != "acc" || len(changeKinds(t, db)) != 2 {
		t.Fatalf("rerun = %+v", created)
	}
	// Another mailbox whose account exists in the app DB is refused.
	other := nodeSource("acc3", 1, "node")
	other["logicalMailboxID"] = testLogical2
	wantRefusal(t, applyJournal(t, db, "CreateNodeBackedAccount", map[string]any{"accountID": "acc3", "source": other, "accountExists": true}, nil),
		RefusalAccountExists, "exists")
	// Shapes the op doesn't take.
	for label, source := range map[string]map[string]any{
		"fallback":     nodeSource("acc3", 1, "fallback"),
		"generation 2": nodeSource("acc3", 2, "node"),
		"other id":     nodeSource("accX", 1, "node"),
		"upper node": func() map[string]any {
			s := nodeSource("acc3", 1, "node")
			s["nodeID"] = strings.ToUpper(testNodeID)
			return s
		}(),
		"bad mailbox": func() map[string]any {
			s := nodeSource("acc3", 1, "node")
			s["logicalMailboxID"] = testLogical[:42] + "B"
			return s
		}(),
		"no provider": func() map[string]any { s := nodeSource("acc3", 1, "node"); s["providerIdentity"] = ""; return s }(),
	} {
		wantRefusal(t, applyJournal(t, db, "CreateNodeBackedAccount", map[string]any{"accountID": "acc3", "source": source, "accountExists": false}, nil),
			RefusalInvalidMailSource, label)
	}
}

func replaceArgs(source map[string]any, expected int64) map[string]any {
	return map[string]any{"source": source, "expectedGeneration": expected, "deliveryJobsUnresolved": false,
		"jobsUnresolved": false, "deletionPending": false}
}

func TestReplaceMailSourceIsACompareAndSwapWithItsFences(t *testing.T) {
	db := journalStore(t)
	var result ReplaceMailSourceResult
	// Direct (no row, generation 0) joins its Node. Joining waits only for delivery jobs (a sync running
	// meanwhile stops at its next write: TestASyncWriteRefusesAnAccountThatLeftDirect).
	join := replaceArgs(nodeSource("acc", 1, "node"), 0)
	join["jobsUnresolved"] = true
	if err := applyJournal(t, db, "ReplaceMailSource", join, &result); err != nil || !result.EndDirectWork {
		t.Fatalf("join = %+v (%v)", result, err)
	}
	if kind, mode, generation := storedSource(t, db, "acc"); kind != "node_backed" || *mode != "node" || generation != 1 {
		t.Fatalf("stored = %s %v %d", kind, mode, generation)
	}
	// A stale writer conflicts; the generation must be one ahead.
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("acc", 2, "fallback"), 0), nil), RefusalGenerationConflict, "stale")
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("acc", 3, "fallback"), 1), nil), RefusalGenerationConflict, "skip")
	// A mode-only move waits for delivery jobs, not others.
	fallback := replaceArgs(nodeSource("acc", 2, "fallback"), 1)
	fallback["deliveryJobsUnresolved"] = true
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", fallback, nil), RefusalOperationUnresolved, "delivery job")
	fallback = replaceArgs(nodeSource("acc", 2, "fallback"), 1)
	fallback["jobsUnresolved"] = true
	if err := applyJournal(t, db, "ReplaceMailSource", fallback, &result); err != nil || result.EndDirectWork {
		t.Fatalf("fallback = %+v (%v)", result, err)
	}
	// Back to node mode leaves direct sync: Direct work ends.
	if err := applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("acc", 3, "node"), 2), &result); err != nil || !result.EndDirectWork {
		t.Fatalf("back = %+v (%v)", result, err)
	}
	// A move to another Node isn't mode-only: every unresolved job holds it.
	moved := nodeSource("acc", 4, "node")
	moved["nodeID"] = testNodeID2
	args := replaceArgs(moved, 3)
	args["jobsUnresolved"] = true
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", args, nil), RefusalOperationUnresolved, "other node")
	// Unresolved sends and a pending deletion refuse it.
	db.db.Exec(`INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at) VALUES ('d', 'h', 'acc', 'submitting', 1, 1)`)
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("acc", 4, "fallback"), 3), nil), RefusalDirectSendUnresolved, "direct send")
	db.db.Exec(`UPDATE direct_send_intents SET state = 'sent'`)
	db.db.Exec(`INSERT INTO node_send_intents (account_id, source_generation, idempotency_key, canonical_operation_sha256, state, created_at, updated_at)
		VALUES ('acc', 3, 'k', zeroblob(32), 'pending', 1, 1)`)
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("acc", 4, "fallback"), 3), nil), RefusalNodeSendUnresolved, "node send")
	db.db.Exec(`UPDATE node_send_intents SET state = 'applied'`)
	args = replaceArgs(nodeSource("acc", 4, "fallback"), 3)
	args["deletionPending"] = true
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", args, nil), RefusalGenerationConflict, "deletion")
	// Back to Direct.
	direct := map[string]any{"accountID": "acc", "kind": "direct", "generation": 4}
	if err := applyJournal(t, db, "ReplaceMailSource", replaceArgs(direct, 3), &result); err != nil || result.EndDirectWork {
		t.Fatalf("direct = %+v (%v)", result, err)
	}
	if kind, mode, generation := storedSource(t, db, "acc"); kind != "direct" || mode != nil || generation != 4 {
		t.Fatalf("stored = %s %v %d", kind, mode, generation)
	}
}

func TestReleaseNodeBackedAccountToDirect(t *testing.T) {
	db := journalStore(t)
	if err := applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("acc", 1, "node"), 0), nil); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, applyJournal(t, db, "ReleaseNodeBackedAccountToDirect", map[string]any{"source": nodeSource("acc", 2, "node"), "deletionPending": false}, nil),
		RefusalGenerationConflict, "stale")
	wantRefusal(t, applyJournal(t, db, "ReleaseNodeBackedAccountToDirect", map[string]any{"source": nodeSource("acc", 1, "node"), "deletionPending": true}, nil),
		RefusalGenerationConflict, "deletion")
	wantRefusal(t, applyJournal(t, db, "ReleaseNodeBackedAccountToDirect", map[string]any{"source": map[string]any{"accountID": "acc", "kind": "direct", "generation": 1}, "deletionPending": false}, nil),
		RefusalGenerationConflict, "direct")
	if err := applyJournal(t, db, "ReleaseNodeBackedAccountToDirect", map[string]any{"source": nodeSource("acc", 1, "node"), "deletionPending": false}, nil); err != nil {
		t.Fatal(err)
	}
	if kind, mode, generation := storedSource(t, db, "acc"); kind != "direct" || mode != nil || generation != 2 {
		t.Fatalf("stored = %s %v %d", kind, mode, generation)
	}
}

func TestNodeSendReservationsFenceAndSettle(t *testing.T) {
	db := journalStore(t)
	if err := applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("acc", 1, "node"), 0), nil); err != nil {
		t.Fatal(err)
	}
	operation := []byte("signed-send")
	digest := sha256.Sum256(operation)
	reserve := func(extra map[string]any) error {
		args := map[string]any{"accountID": "acc", "expectedGeneration": 1, "nodeID": testNodeID, "logicalMailboxID": testLogical,
			"idempotencyKey": "key-1", "canonicalOperationSHA256": digest[:]}
		for k, v := range extra {
			args[k] = v
		}
		return applyJournal(t, db, "ReserveNodeSend", args, nil)
	}
	wantRefusal(t, reserve(map[string]any{"expectedGeneration": 2}), RefusalGenerationConflict, "generation")
	wantRefusal(t, reserve(map[string]any{"nodeID": testNodeID2}), RefusalGenerationConflict, "node")
	wantRefusal(t, reserve(map[string]any{"idempotencyKey": ""}), RefusalNodeSendMissingReservation, "empty key")
	wantRefusal(t, reserve(map[string]any{"canonicalOperationSHA256": digest[:31]}), RefusalNodeSendOperationMismatch, "short digest")
	wantRefusal(t, reserve(map[string]any{"canonicalOperation": []byte("other")}), RefusalNodeSendOperationMismatch, "bytes/digest")
	if err := reserve(nil); err != nil {
		t.Fatal(err)
	}
	// Again with the bytes: they're added.
	if err := reserve(map[string]any{"canonicalOperation": operation}); err != nil {
		t.Fatal(err)
	}
	var stored []byte
	var state string
	db.db.QueryRow(`SELECT canonical_operation, state FROM node_send_intents WHERE idempotency_key = 'key-1'`).Scan(&stored, &state)
	if string(stored) != string(operation) || state != "reserved" {
		t.Fatalf("stored = %q %s", stored, state)
	}
	other := sha256.Sum256([]byte("x"))
	wantRefusal(t, reserve(map[string]any{"canonicalOperationSHA256": other[:]}), RefusalNodeSendOperationMismatch, "other digest")
	// The fence holds the source.
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("acc", 2, "fallback"), 1), nil), RefusalNodeSendUnresolved, "fence")

	settle := func(state string, digest []byte) error {
		return applyJournal(t, db, "SettleNodeSend", map[string]any{"accountID": "acc", "expectedGeneration": 1,
			"idempotencyKey": "key-1", "canonicalOperationSHA256": digest, "state": state}, nil)
	}
	wantRefusal(t, settle("applied", other[:]), RefusalNodeSendOperationMismatch, "settle digest")
	if err := settle("delivery_uncertain", digest[:]); err != nil {
		t.Fatal(err)
	}
	db.db.QueryRow(`SELECT state FROM node_send_intents WHERE idempotency_key = 'key-1'`).Scan(&state)
	if state != "uncertain" {
		t.Fatalf("state = %s", state)
	}
	if err := settle("applied", digest[:]); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, settle("rejected", digest[:]), RefusalNodeSendMissingReservation, "terminal settle")
	wantRefusal(t, reserve(nil), RefusalNodeSendTerminalReservation, "terminal reserve")
	wantRefusal(t, applyJournal(t, db, "SettleNodeSend", map[string]any{"accountID": "acc", "expectedGeneration": 1,
		"idempotencyKey": "missing", "canonicalOperationSHA256": digest[:], "state": "applied"}, nil), RefusalNodeSendMissingReservation, "missing")
	if err := applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("acc", 2, "fallback"), 1), nil); err != nil {
		t.Fatalf("settled fence still holds: %v", err)
	}
	if n := len(changeKinds(t, db)); n != 4 { // two source writes: accounts and sourceChanged each
		t.Fatalf("reservations logged changes: %d entries", n)
	}
}

// SW-1: a release ends what the account still had on its way to the Node. Those rows can never settle afterwards
// (the router settles Node rows of Node-backed accounts only), so they stayed "waiting" for good and the change
// shown early kept the message out of the mailbox the Direct sync reads.
func TestAReleaseEndsTheAccountsNodeRouteChangesAndPutsTheirMessagesBack(t *testing.T) {
	db := cqOpen(t)
	if err := applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource(cqAccount, 1, "node"), 0), nil); err != nil {
		t.Fatal(err)
	}
	cqJournal(t, db, cqOp1, "archive", "admitted", 10)
	cqApply(t, db, map[string]any{"kind": "ShowQueuedMailChange", "operationID": cqOp1, "intentKind": "archive", "messageID": cqMessage, "now": 50})
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`Archive|0|-1|\Seen`}) {
		t.Fatalf("shown memberships = %v", got)
	}
	// A change of another account, and one that never left, are not the release's to end.
	cqExec(t, db, `INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, created_at, updated_at)
		VALUES (?, 'other', 'archive', 'node', 'admitted', 'x', 1, 1), (?, ?, 'flag', NULL, 'pending', ?, 2, 2)`, cqOp2, cqOp3, cqAccount, cqMessage)

	if err := applyJournal(t, db, "ReleaseNodeBackedAccountToDirect", map[string]any{"source": nodeSource(cqAccount, 1, "node"), "deletionPending": false}, nil); err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, id := range []string{cqOp1, cqOp2, cqOp3} {
		states[id] = cqScalar[string](t, db, "SELECT state FROM mail_intent_journal WHERE operation_id = ?", id)
	}
	if states[cqOp1] != "unconfirmed_after_removal" || states[cqOp2] != "admitted" || states[cqOp3] != "pending" {
		t.Fatalf("states = %v", states)
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`INBOX|1|5|\Seen`}) {
		t.Fatalf("memberships after the release = %v, want the Inbox copy back", got)
	}
	if n := cqScalar[int](t, db, "SELECT COUNT(*) FROM mail_queued_changes WHERE operation_id = ?", cqOp1); n != 0 {
		t.Fatalf("the shown change stayed queued")
	}
}

// SW-1, second trigger: the router reads the source, signs, then begins. A release in between must not fix a Node
// route on the row.
func TestADispatchCannotFixANodeRouteAfterTheAccountLeftItsNode(t *testing.T) {
	db := journalStore(t)
	if err := applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("acc", 1, "node"), 0), nil); err != nil {
		t.Fatal(err)
	}
	journalOne(t, db, 1, MailIntentArchive, 1)
	journalOne(t, db, 2, MailIntentArchive, 1)
	if r := mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(1), "route": "node", "now": 5.0}); r.State != MailIntentDispatching {
		t.Fatalf("node-backed begin = %+v", r)
	}
	// The first row was dispatching when the release landed: it ends unconfirmed. The second had not begun.
	if err := applyJournal(t, db, "ReleaseNodeBackedAccountToDirect", map[string]any{"source": nodeSource("acc", 1, "node"), "deletionPending": false}, nil); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, applyJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(2), "route": "node", "now": 6.0}, nil),
		RefusalGenerationConflict, "node route after the release")
	if r := mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(2), "route": "direct", "now": 7.0}); r.State != MailIntentDispatching || *r.Route != MailIntentRouteDirect {
		t.Fatalf("direct begin after the release = %+v", r)
	}
}

// SW-2: joining a Node settles the Direct work still under way, in the join's transaction. A read change not pushed
// yet becomes a change the router sends to the Node; a Direct change that began leaving long ago and never got its
// answer ends failed with its shown change withdrawn; one that began leaving a moment ago makes the join wait.
func TestJoiningANodeCarriesDirectWorkOver(t *testing.T) {
	db := cqOpen(t)
	join := func() error {
		return applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource(cqAccount, 1, "node"), 0), nil)
	}
	now := int64(5000) // applyJournal's clock
	// A read change whose device job has not reached the server.
	cqExec(t, db, `INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES (?, 1, ?)`, cqMessage, now)
	cqExec(t, db, `INSERT INTO core_mutations (id, kind, account_id, message_id, idempotency_key, payload_json, state, available_at, created_at, updated_at)
		VALUES ('mut_seen', 'seen', ?, ?, 'seen-key', '{}', 'queued', ?, ?, ?)`, cqAccount, cqMessage, now, now, now)
	// A Direct archive that began leaving a moment ago: the join waits for it.
	cqExec(t, db, `INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, created_at, updated_at)
		VALUES (?, ?, 'archive', 'direct', 'dispatching', ?, ?, ?)`, cqOp1, cqAccount, cqMessage, now-5, now-5)
	wantRefusal(t, join(), RefusalOperationUnresolved, "a change in flight")
	if n := cqScalar[int](t, db, "SELECT COUNT(*) FROM account_mail_sources WHERE account_id = ? AND kind = 'node_backed'", cqAccount); n != 0 {
		t.Fatal("the refused join flipped the account")
	}
	// The same change, left dispatching for ten minutes: its answer is lost.
	cqExec(t, db, `UPDATE mail_intent_journal SET updated_at = ? WHERE operation_id = ?`, now-600, cqOp1)
	if err := join(); err != nil {
		t.Fatalf("join = %v", err)
	}
	if state := cqScalar[string](t, db, "SELECT state FROM mail_intent_journal WHERE operation_id = ?", cqOp1); state != "failed" {
		t.Fatalf("the lost Direct change is %q, want failed", state)
	}
	var kind, state string
	var route sql.NullString
	if err := db.db.QueryRow(`SELECT kind, state, route FROM mail_intent_journal WHERE account_id = ? AND message_id = ? AND operation_id != ?`,
		cqAccount, cqMessage, cqOp1).Scan(&kind, &state, &route); err != nil {
		t.Fatalf("no change was journaled for the unpushed read: %v", err)
	}
	if kind != "mark_read" || state != "pending" || route.Valid {
		t.Fatalf("carried read change = %s %s route %v; want mark_read pending with no route", kind, state, route)
	}
	if state := cqScalar[string](t, db, "SELECT state FROM core_mutations WHERE id = 'mut_seen'"); state != "cancelled" {
		t.Fatalf("the device's seen job is %q, want cancelled", state)
	}
	// The device no longer queues seen jobs for the account.
	pending, err := db.PendingSeenIntents(context.Background())
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending seen intents of a Node account = %v, %v; want none", pending, err)
	}
}
