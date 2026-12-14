//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The user-record sync's tables (P6-u1): the schema 11 → 12 migration, the carry-over of a waiting change and the
// host's inbox across a bump, and the ordering and replay rules of the outbox. The engine's behaviour over them is
// core/nodeclient/userrecords' tests.

func TestSchema11FileGainsTheSyncTables(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	rule := mustRule(t, blockRule)
	applyDefs(t, db, DefinitionOp{PutRule: &rule})
	for _, table := range []string{"core_user_record_outbox", "core_user_record_remote", "core_user_record_repull",
		"core_user_record_sync_state", "core_user_record_kinds", "core_user_record_inbox", "core_reminder_removed_mailboxes"} {
		mustExec(t, db.db, `DROP TABLE `+table)
	}
	mustExec(t, db.db, `PRAGMA user_version = 11`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	if !db.WasReset() || pragma[int](t, db.db, "user_version") != SchemaVersion || SchemaVersion < 12 {
		t.Fatal("a schema 11 file wasn't started over at the current version")
	}
	if defs := readDefs(t, db, DefinitionMailRules); len(defs.MailRules) != 1 {
		t.Fatalf("the definitions didn't carry over: %+v", defs)
	}
	// The rule written before the sync existed waits for nothing: the first upload sends it.
	if pending, err := db.UserRecordPendingChanges(context.Background(), testURNode, rules.RecordKind); err != nil || len(pending) != 0 {
		t.Fatalf("pending %+v, %v", pending, err)
	}
	if changes, ready, err := db.PrepareUserRecordInitialUpload(context.Background(), testURNode, rules.RecordKind); err != nil || !ready ||
		len(changes) != 1 || string(changes[0].Payload) != blockRule {
		t.Fatalf("initial upload %+v %v %v", changes, ready, err)
	}
}

func TestTheSyncStateCarriesOverASchemaBump(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	rule := mustRule(t, blockRule)
	applyDefs(t, db, DefinitionOp{PutRule: &rule})
	if _, err := db.SetUserRecordKinds(ctx, []UserRecordKindSetting{{Kind: "template.v1", Active: true}}); err != nil {
		t.Fatal(err)
	}
	if err := db.PutHostUserRecordChange(ctx, "template.v1", "t1", "op-t1", []byte(`{"v":1}`), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ApplyRemoteUserRecords(ctx, testURNode, "template.v1", []RemoteUserRecord{{RecordID: "t2", Revision: 4, Payload: []byte(`{"v":2}`)}}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveUserRecordSyncState(ctx, []byte(`{"lastNode":"n","nodes":{"n":{"cursor":4}}}`)); err != nil {
		t.Fatal(err)
	}
	pending, _ := db.UserRecordPendingChanges(ctx, testURNode, rules.RecordKind)
	hostPending, _ := db.UserRecordPendingChanges(ctx, testURNode, "template.v1")
	inbox, _, _ := db.HostUserRecordEntries(ctx, nil, 10)
	mustExec(t, db.db, `PRAGMA user_version = 999`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	if !db.WasReset() {
		t.Fatal("WasReset = false")
	}
	afterPending, _ := db.UserRecordPendingChanges(ctx, testURNode, rules.RecordKind)
	afterHost, _ := db.UserRecordPendingChanges(ctx, testURNode, "template.v1")
	afterInbox, _, _ := db.HostUserRecordEntries(ctx, nil, 10)
	state, _ := db.LoadUserRecordSyncState(ctx)
	kinds, _ := db.UserRecordKinds(ctx)
	if !reflect.DeepEqual(pending, afterPending) || len(afterPending) != 1 || !reflect.DeepEqual(hostPending, afterHost) ||
		!reflect.DeepEqual(inbox, afterInbox) || len(afterInbox) != 1 || string(state) != `{"lastNode":"n","nodes":{"n":{"cursor":4}}}` ||
		len(kinds) != 1 || !kinds[0].Host {
		t.Fatalf("after the bump: %+v %+v %+v %s %+v", afterPending, afterHost, afterInbox, state, kinds)
	}
	// A new inbox entry never reuses a carried seq.
	if err := db.ResetUserRecordRemoteState(ctx, testURNode, "template.v1"); err != nil {
		t.Fatal(err)
	}
	if entries, _, _ := db.HostUserRecordEntries(ctx, nil, 10); len(entries) != 1 || entries[0].Entry != UserRecordEntryReset || entries[0].Seq <= afterInbox[0].Seq {
		t.Fatalf("entries %+v", entries)
	}
}

func TestTheOutboxKeepsOneChangePerRecordInOrder(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	rule := mustRule(t, blockRule)
	applyDefs(t, db, DefinitionOp{PutRule: &rule})
	first, _ := db.UserRecordPendingChanges(ctx, testURNode, rules.RecordKind)
	// The same record again is no change (no new operation); an edit replaces the waiting one under a new operation.
	applyDefs(t, db, DefinitionOp{PutRule: &rule})
	if again, _ := db.UserRecordPendingChanges(ctx, testURNode, rules.RecordKind); !reflect.DeepEqual(first, again) {
		t.Fatalf("an unchanged write queued again: %+v", again)
	}
	applyDefs(t, db, DefinitionOp{DeleteRule: rule.ID})
	deleted, _ := db.UserRecordPendingChanges(ctx, testURNode, rules.RecordKind)
	if len(deleted) != 1 || deleted[0].Payload != nil || deleted[0].OperationID == first[0].OperationID {
		t.Fatalf("pending %+v", deleted)
	}
	// Acknowledging the older operation leaves the newer change.
	if err := db.AcknowledgeUserRecordChanges(ctx, testURNode, rules.RecordKind, []string{first[0].OperationID}); err != nil {
		t.Fatal(err)
	}
	if left, _ := db.UserRecordPendingChanges(ctx, testURNode, rules.RecordKind); len(left) != 1 {
		t.Fatalf("pending %+v", left)
	}
	// The host's operation IDs: the same one again changes nothing; one naming another record is refused.
	if _, err := db.SetUserRecordKinds(ctx, []UserRecordKindSetting{{Kind: "template.v1", Active: true}}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := db.PutHostUserRecordChange(ctx, "template.v1", "t1", "op-1", []byte(`{"v":1}`), ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.PutHostUserRecordChange(ctx, "template.v1", "t2", "op-1", []byte(`{"v":1}`), ""); err == nil {
		t.Fatal("an operation ID reused for another record")
	}
	// An acknowledgement past the last entry can't answer a request made later.
	if _, err := db.AckHostUserRecordEntries(ctx, "template.v1", 1_000_000); err != nil {
		t.Fatal(err)
	}
	if _, ready, err := db.PrepareUserRecordInitialUpload(ctx, testURNode, "template.v1"); err != nil || ready {
		t.Fatalf("ready %v %v", ready, err)
	}
	if _, ready, _ := db.PrepareUserRecordInitialUpload(ctx, testURNode, "template.v1"); ready {
		t.Fatal("a request answered by an acknowledgement sent before it")
	}
}

// A host kind's first-upload request made after a schema bump waits for the host: the inbox's sequence doesn't
// restart below what the host already acknowledged (delivered_through is carried over, sqlite_sequence isn't).
func TestAFirstUploadRequestAfterABumpWaitsForTheHost(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	const kind = "template.v1"
	if _, err := db.SetUserRecordKinds(ctx, []UserRecordKindSetting{{Kind: kind, Active: true}}); err != nil {
		t.Fatal(err)
	}
	for revision := int64(1); revision <= 3; revision++ {
		if _, err := db.ApplyRemoteUserRecords(ctx, testURNode, kind, []RemoteUserRecord{{RecordID: "t", Revision: revision, Payload: []byte(`{"v":1}`)}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.AckHostUserRecordEntries(ctx, kind, 3); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db.db, `PRAGMA user_version = 999`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	if !db.WasReset() {
		t.Fatal("WasReset = false")
	}
	if _, ready, err := db.PrepareUserRecordInitialUpload(ctx, testURNode, kind); err != nil || ready {
		t.Fatalf("first call: ready %v, %v", ready, err)
	}
	if _, ready, err := db.PrepareUserRecordInitialUpload(ctx, testURNode, kind); err != nil || ready {
		t.Fatalf("the host never answered the request, yet the first upload reads as done (ready %v, %v)", ready, err)
	}
}

func TestHostResetWithdrawsUnreadOldHistoryAndUploadRequests(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	kind := "template.v1"
	if _, err := db.SetUserRecordKinds(ctx, []UserRecordKindSetting{{Kind: kind, Active: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ApplyRemoteUserRecords(ctx, testURNode, kind, []RemoteUserRecord{{RecordID: "old-node", Revision: 100, Payload: []byte(`{}`)}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.PrepareUserRecordInitialUpload(ctx, testURNode, kind); err != nil {
		t.Fatal(err)
	}
	if err := db.AcknowledgeUserRecordChanges(ctx, testURNode, kind, []string{"accepted-old-op"}); err != nil {
		t.Fatal(err)
	}
	if err := db.ResetUserRecordRemoteState(ctx, testURNode, kind); err != nil {
		t.Fatal(err)
	}
	entries, _, err := db.HostUserRecordEntries(ctx, []string{kind}, 200)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Entry != UserRecordEntryAcknowledged || entries[1].Entry != UserRecordEntryReset {
		t.Fatalf("old history survived reset: %+v", entries)
	}
}

// testURNode is the Node the single-Node store tests sync with: the personal membership's.
var testURNode = UserRecordNode{ID: "30000000-0000-4000-8000-000000000003", Personal: true}

// #76: a file carried from before schema 31 holds Node rows without their Node; the sync's first pass forgets them
// (the statuses too) and starts every Node over. Rows of a named Node and waiting changes stay.
func TestForgettingTheUnscopedNodeState(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	mustExec(t, db.db, `INSERT INTO core_user_record_remote (kind, record_id, revision, deleted, node_id) VALUES
        ('mail_rule.v1', 'old', 4, 0, ''), ('mail_rule.v1', 'kept', 5, 0, '`+testURNode.ID+`')`)
	mustExec(t, db.db, `INSERT INTO core_mail_rule_status (rule_id, revision, payload_json, node_id) VALUES ('old', 1, '{}', ''),
        ('kept', 2, '{}', '`+testURNode.ID+`')`)
	mustExec(t, db.db, `INSERT INTO core_user_record_outbox (kind, record_id, operation_id, payload, queued_seq) VALUES
        ('mail_rule.v1', 'waiting', 'op-w', NULL, 1)`)
	if err := db.ForgetUnscopedUserRecordRemoteState(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rowsText(t, db, `SELECT record_id || '@' || node_id FROM core_user_record_remote ORDER BY record_id`); got != "kept@"+testURNode.ID {
		t.Fatalf("remote rows %q", got)
	}
	if got := rowsText(t, db, `SELECT rule_id FROM core_mail_rule_status ORDER BY rule_id`); got != "kept" {
		t.Fatalf("statuses %q", got)
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_user_record_outbox`); n != 1 {
		t.Fatalf("outbox %d", n)
	}
}

// #76: a re-pull is taken per Node: an account removed from the team Node's membership re-pulls the team Node's
// rules, never the personal Node's; a restart (SetUserRecordKinds) is recorded for each running Node.
func TestARepullIsTakenByTheRemovedAccountsNode(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	team := UserRecordNode{ID: "50000000-0000-4000-8000-000000000005"}
	mustExec(t, db.db, `INSERT INTO core_user_record_repull (kind, node_id, account_ids_json) VALUES ('mail_rule.v1', '`+team.ID+`', '[]')`)
	mustExec(t, db.db, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 1, 0)`)
	if taken, err := db.TakeUserRecordRepullIfAccountAdded(ctx, testURNode, rules.RecordKind); err != nil || taken {
		t.Fatalf("the personal Node took the team Node's re-pull: %v %v", taken, err)
	}
	if taken, err := db.TakeUserRecordRepullIfAccountAdded(ctx, team, rules.RecordKind); err != nil || !taken {
		t.Fatalf("the team Node's re-pull: %v %v", taken, err)
	}
	if _, err := db.SetUserRecordKinds(ctx, []UserRecordKindSetting{{Kind: rules.RecordKind, Active: true, Restart: true}},
		testURNode.ID, team.ID); err != nil {
		t.Fatal(err)
	}
	for _, n := range []UserRecordNode{testURNode, team} {
		if taken, err := db.TakeUserRecordRepullIfAccountAdded(ctx, n, rules.RecordKind); err != nil || !taken {
			t.Fatalf("%s's restart: %v %v", n.ID, taken, err)
		}
	}
}

// A released membership's Node takes its conversation objects with it (schema 23 with #76): the objects it let the
// device read and their cursors always; its unsent object writes only when it was a team's. Another Node's objects
// and the Direct-local writes stay.
func TestAReleasedNodeTakesItsConversationObjects(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	scope := strings.Repeat("s", 43)
	other := "60000000-0000-4000-8000-000000000006"
	for _, team := range []bool{false, true} {
		db := openStore(t, t.TempDir(), store.Writer)
		released := "50000000-0000-4000-8000-00000000000A" // as a Node may name itself: compared without case
		for i, node := range []string{released, other} {
			mustExec(t, db.db, fmt.Sprintf(`INSERT INTO core_conversation_objects (node_id, scope_id, object_id, conversation_key,
                object_kind, owner, visibility) VALUES ('%s', '%s', 's.%d', 'k', 'note', 'p', 'scope')`, node, scope, i))
			mustExec(t, db.db, fmt.Sprintf(`INSERT INTO core_conversation_object_sync (node_id, scope_id) VALUES ('%s', '%s')`, node, scope))
		}
		for i, node := range []string{released, other, ""} {
			mustExec(t, db.db, fmt.Sprintf(`INSERT INTO core_conversation_object_outbox (scope_id, object_id, node_id, payload,
                operation_id) VALUES ('%s', 'a.%d', '%s', x'7b7d', 'op-%d')`, scope, i, node, i))
		}
		changed, err := db.ReleaseUserRecordsOfNode(ctx, released, team)
		if err != nil || !changed {
			t.Fatalf("team %v: release %v %v", team, changed, err)
		}
		if got := rowsText(t, db, `SELECT node_id FROM core_conversation_objects`); got != other {
			t.Errorf("team %v: objects of %q stay", team, got)
		}
		if got := rowsText(t, db, `SELECT node_id FROM core_conversation_object_sync`); got != other {
			t.Errorf("team %v: cursors of %q stay", team, got)
		}
		want := 3
		if team {
			want = 2
		}
		if n := count(t, db.db, `SELECT count(*) FROM core_conversation_object_outbox`); n != want {
			t.Errorf("team %v: %d unsent object writes, want %d", team, n, want)
		}
		if n := count(t, db.db, `SELECT count(*) FROM core_conversation_object_outbox WHERE node_id IN ('', ?)`, other); n != 2 {
			t.Errorf("team %v: the other Node's and the Direct-local writes: %d", team, n)
		}
	}
}
