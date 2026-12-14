//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Tests of the FamilyQueued ops (confirmed and queued mail changes). They port the SQL semantics the Swift
// ConfirmedMailChangeTests and QueuedMailChangeTests (Tests/PlainpostNodeMailModeTests) exercise through the
// mirror and the router.

const (
	cqAccount = "acct-1"
	cqMessage = "msg-1"
	cqOp1     = "00000000-0000-4000-8000-000000000001"
	cqOp2     = "00000000-0000-4000-8000-000000000002"
	cqOp3     = "00000000-0000-4000-8000-000000000003"
)

var cqNow = time.Unix(1_800_000_000, 0)

func cqOpen(t *testing.T) *DB {
	t.Helper()
	db := openStore(t, t.TempDir(), store.Writer)
	cqExec(t, db, `INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES
		('mb-inbox', ?, 'INBOX', 'INBOX', NULL),
		('mb-archive', ?, 'Archive', 'Archive', '\Archive'),
		('mb-trash', ?, 'Trash', 'Trash', '\trash'),
		('mb-junk', ?, 'Junk', 'Junk', '\Junk')`, cqAccount, cqAccount, cqAccount, cqAccount)
	cqMessageIn(t, db, cqMessage, "INBOX", 1, 5, `\Seen`)
	return db
}

func cqMessageIn(t *testing.T, db *DB, id, path string, validity, uid int64, flags string) {
	t.Helper()
	cqExec(t, db, `INSERT INTO messages (id, from_email, subject, preview, smart_category, mailbox_path, account_id)
		VALUES (?, 'a@example.com', 's', 'p', 'personal', ?, ?)`, id, path, cqAccount)
	cqExec(t, db, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags, internal_date, byte_size)
		VALUES (?, ?, ?, ?, ?, ?, 1700000000.5, 1234)`, cqAccount, path, validity, uid, id, flags)
}

func cqExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if _, err := db.db.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func cqJournal(t *testing.T, db *DB, operationID, kind, state string, createdAt float64) {
	t.Helper()
	var route, folder any
	if state != "pending" && state != "failed" {
		route = "node"
	}
	if kind == "move" {
		folder = "Projects"
	}
	cqExec(t, db, `INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, created_at, updated_at, archive_mailbox)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, operationID, cqAccount, kind, route, state, cqMessage, createdAt, createdAt, folder)
}

func cqApply(t *testing.T, db *DB, ops ...map[string]any) []map[string]any {
	t.Helper()
	results, err := cqTry(db, ops...)
	if err != nil {
		t.Fatalf("ApplyOps: %v", err)
	}
	return results
}

func cqTry(db *DB, ops ...map[string]any) ([]map[string]any, error) {
	raw := make([]json.RawMessage, len(ops))
	for index, op := range ops {
		encoded, err := json.Marshal(op)
		if err != nil {
			return nil, err
		}
		raw[index] = encoded
	}
	results, err := db.ApplyOps(context.Background(), FamilyQueued, raw, func() time.Time { return cqNow })
	if err != nil {
		return nil, err
	}
	decoded := make([]map[string]any, len(results))
	for index, result := range results {
		if err := json.Unmarshal(result, &decoded[index]); err != nil {
			return nil, err
		}
	}
	return decoded, nil
}

// cqMemberships are the message's copies as "path|uidValidity|uid|flags".
func cqMemberships(t *testing.T, db *DB, messageID string) []string {
	t.Helper()
	rows, err := db.db.Query(`SELECT mailbox_path, uid_validity, uid, flags FROM mailbox_messages WHERE message_id = ?
		ORDER BY mailbox_path, uid_validity, uid`, messageID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var list []string
	for rows.Next() {
		var path, flags string
		var validity, uid int64
		if err := rows.Scan(&path, &validity, &uid, &flags); err != nil {
			t.Fatal(err)
		}
		list = append(list, strings.Join([]string{path, itoa(validity), itoa(uid), flags}, "|"))
	}
	return list
}

func itoa(v int64) string { b, _ := json.Marshal(v); return string(b) }

type cqConfirmedRow struct {
	Destination, RemovedKeys, DestinationKeys sql.NullString
	Flagged                                   sql.NullBool
	OperationID                               string
	ExpiresAt                                 sql.NullFloat64
}

func cqConfirmed(t *testing.T, db *DB, messageID string) *cqConfirmedRow {
	t.Helper()
	var row cqConfirmedRow
	err := db.db.QueryRow(`SELECT operation_id, destination, removed_keys, destination_keys, flagged, expires_at
		FROM mail_confirmed_changes WHERE message_id = ?`, messageID).
		Scan(&row.OperationID, &row.Destination, &row.RemovedKeys, &row.DestinationKeys, &row.Flagged, &row.ExpiresAt)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &row
}

func cqScalar[T any](t *testing.T, db *DB, query string, args ...any) T {
	t.Helper()
	var value T
	if err := db.db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("%q: %v", query, err)
	}
	return value
}

func cqChanges(t *testing.T, db *DB) map[string][]string {
	t.Helper()
	changes, err := db.ChangesSince(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	byKind := map[string][]string{}
	for _, change := range changes {
		byKind[change.Kind] = append(byKind[change.Kind], change.IDs...)
	}
	return byKind
}

func cqWithOp(t *testing.T, db *DB, fn func(o *OpTx) error) {
	t.Helper()
	if err := db.Update(context.Background(), func(tx *sql.Tx) error {
		return fn(&OpTx{Ctx: context.Background(), Tx: tx, Now: func() time.Time { return cqNow }})
	}); err != nil {
		t.Fatal(err)
	}
}

func cqKey(path string, validity, uid int64) StableMessageKey {
	return StableMessageKey{AccountID: cqAccount, MailboxPath: path, UIDValidity: validity, UID: uid}
}

func TestQueuedOpsAreRegistered(t *testing.T) {
	want := []string{"ReconcileQueuedMailChanges", "RecordConfirmedMailChange", "RestoreQueuedMailChangeForDirect",
		"SettleQueuedMailChange", "ShowNodeMailRuleRun", "ShowQueuedMailChange", "WithdrawQueuedMailChange"}
	if got := OpKinds(FamilyQueued); !reflect.DeepEqual(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
}

func TestRecordConfirmedNodeArchiveMovesTheInboxCopyToALocalPlaceholderAndHoldsIt(t *testing.T) {
	db := cqOpen(t)
	results := cqApply(t, db, map[string]any{
		"kind": "RecordConfirmedMailChange", "operationID": cqOp1, "intentKind": "archive", "messageID": cqMessage,
		"route": "node", "before": []StableMessageKey{cqKey("INBOX", 1, 5)}, "now": 1_800_000_000.25,
	})
	if results[0]["kind"] != "RecordConfirmedMailChangeResult" || len(results[0]) != 1 {
		t.Fatalf("result = %v", results[0])
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`Archive|0|-1|\Seen`}) {
		t.Fatalf("memberships = %v", got)
	}
	if path := cqScalar[string](t, db, "SELECT mailbox_path FROM messages WHERE id = ?", cqMessage); path != "Archive" {
		t.Fatalf("message folder = %q", path)
	}
	row := cqConfirmed(t, db, cqMessage)
	if row == nil || row.RemovedKeys.String != `[["INBOX",1,5]]` || row.Destination.String != "Archive" ||
		row.DestinationKeys.String != "[]" || row.Flagged.Valid || row.ExpiresAt.Valid || row.OperationID != cqOp1 {
		t.Fatalf("confirmed row = %+v", row)
	}
	if at := cqScalar[float64](t, db, "SELECT confirmed_at FROM mail_confirmed_changes"); at != 1_800_000_000.25 {
		t.Fatalf("confirmed_at = %v", at)
	}
	if got := cqChanges(t, db); !reflect.DeepEqual(got, map[string][]string{ChangeMailbox: {cqMessage}}) {
		t.Fatalf("changes = %v", got)
	}
}

func TestRecordConfirmedDirectDeleteHoldsWhatTheProviderRemoved(t *testing.T) {
	db := cqOpen(t)
	// The direct route already wrote the provider's result: the INBOX copy is now Trash UID 9.
	cqExec(t, db, "UPDATE mailbox_messages SET mailbox_path = 'Trash', uid_validity = 2, uid = 9")
	cqApply(t, db, map[string]any{
		"kind": "RecordConfirmedMailChange", "operationID": cqOp1, "intentKind": "delete", "messageID": cqMessage,
		"route": "direct", "before": []StableMessageKey{cqKey("INBOX", 1, 5)}, "now": 10,
	})
	row := cqConfirmed(t, db, cqMessage)
	if row == nil || row.RemovedKeys.String != `[["INBOX",1,5]]` || row.Destination.String != "Trash" {
		t.Fatalf("confirmed row = %+v", row)
	}
	// A kind that isn't a placement or star, and a message that's gone, write nothing.
	cqApply(t, db,
		map[string]any{"kind": "RecordConfirmedMailChange", "operationID": cqOp2, "intentKind": "mark_read",
			"messageID": cqMessage, "route": "node", "before": []StableMessageKey{}, "now": 11},
		map[string]any{"kind": "RecordConfirmedMailChange", "operationID": cqOp2, "intentKind": "archive",
			"messageID": "gone", "route": "node", "before": []StableMessageKey{}, "now": 11})
	if row := cqConfirmed(t, db, cqMessage); row.OperationID != cqOp1 {
		t.Fatalf("operation = %s", row.OperationID)
	}
	if _, err := cqTry(db, map[string]any{"kind": "RecordConfirmedMailChange", "operationID": cqOp2, "intentKind": "bogus",
		"messageID": cqMessage, "route": "node", "before": []StableMessageKey{}, "now": 11}); err == nil {
		t.Fatal("an unknown kind was accepted")
	} else if _, ok := err.(*InvalidOpError); !ok {
		t.Fatalf("err = %T %v", err, err)
	}
}

func TestHoldingConfirmedChangesLeavesStaleCoordinatesOutThenForgets(t *testing.T) {
	db := cqOpen(t)
	cqApply(t, db, map[string]any{
		"kind": "RecordConfirmedMailChange", "operationID": cqOp1, "intentKind": "delete", "messageID": cqMessage,
		"route": "node", "before": []StableMessageKey{cqKey("INBOX", 1, 5)}, "now": 10,
	})
	stale := []MirroredMembership{
		NewMirroredMembership(cqKey("INBOX", 1, 5), []string{"seen"}),
		NewMirroredMembership(cqKey("Trash", 3, 9), []string{"seen"}),
	}
	cqWithOp(t, db, func(o *OpTx) error {
		kept, err := holdingConfirmedChanges(o, cqMessage, stale)
		if err != nil {
			return err
		}
		if len(kept) != 1 || kept[0].Key.MailboxPath != "Trash" {
			t.Fatalf("kept = %v", kept)
		}
		return nil
	})
	if cqConfirmed(t, db, cqMessage) == nil {
		t.Fatal("a stale read ended the hold")
	}
	current := stale[1:]
	cqWithOp(t, db, func(o *OpTx) error {
		kept, err := holdingConfirmedChanges(o, cqMessage, current)
		if !reflect.DeepEqual(kept, current) {
			t.Fatalf("kept = %v", kept)
		}
		return err
	})
	if row := cqConfirmed(t, db, cqMessage); row != nil {
		t.Fatalf("a current read kept the hold: %+v", row)
	}
}

func TestAFlagHoldsUntilTheNodeShowsIt(t *testing.T) {
	db := cqOpen(t)
	cqApply(t, db, map[string]any{
		"kind": "RecordConfirmedMailChange", "operationID": cqOp1, "intentKind": "flag", "messageID": cqMessage,
		"route": "node", "before": []StableMessageKey{cqKey("INBOX", 1, 5)}, "now": 10,
	})
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`INBOX|1|5|\flagged \seen`}) {
		t.Fatalf("memberships = %v", got)
	}
	read := []MirroredMembership{NewMirroredMembership(cqKey("INBOX", 1, 5), []string{"seen"})}
	cqWithOp(t, db, func(o *OpTx) error {
		kept, err := holdingConfirmedChanges(o, cqMessage, read)
		if want := []MirroredMembership{NewMirroredMembership(cqKey("INBOX", 1, 5), []string{"flagged", "seen"})}; !reflect.DeepEqual(kept, want) {
			t.Fatalf("kept = %v", kept)
		}
		return err
	})
	if row := cqConfirmed(t, db, cqMessage); row == nil || !row.Flagged.Bool || row.RemovedKeys.Valid {
		t.Fatalf("row = %+v", row)
	}
	shows := []MirroredMembership{NewMirroredMembership(cqKey("INBOX", 1, 5), []string{"flagged", "seen"})}
	cqWithOp(t, db, func(o *OpTx) error {
		_, err := holdingConfirmedChanges(o, cqMessage, shows)
		return err
	})
	if row := cqConfirmed(t, db, cqMessage); row != nil {
		t.Fatal("the shown flag stayed held")
	}
}

func TestShowNodeMailRuleRunMovesJunkItemsAndExpires(t *testing.T) {
	db := cqOpen(t)
	cqExec(t, db, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
		VALUES (?, 'node_backed', 'node', 'node-1', ?, 'p', 1, 0)`, cqAccount, strings.Repeat("a", 43))
	cqMessageIn(t, db, "msg-2", "INBOX", 1, 6, "")
	cqMessageIn(t, db, "msg-3", "INBOX", 1, 7, "")
	cqExec(t, db, `INSERT INTO mail_rule_run_items (run_id, ordinal, message_id, account_id, actions_json, state) VALUES
		('run-1', 0, ?, ?, '["moveToJunk"]', 'node'),
		('run-1', 1, 'msg-2', ?, '["archive"]', 'node'),
		('run-1', 2, 'msg-3', ?, '["moveToJunk"]', 'node')`, cqMessage, cqAccount, cqAccount, cqAccount)
	cqExec(t, db, `INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state, audit_retry_at)
		VALUES (?, 'n-1', ?, 'complete', NULL), (?, 'n-2', 'msg-2', 'complete', NULL)`, cqAccount, cqMessage, cqAccount)
	// No Junk folder named for the account: nothing moves.
	results := cqApply(t, db, map[string]any{"kind": "ShowNodeMailRuleRun", "runID": "run-1", "junkFolders": []RuleRunJunkFolder{}, "now": 1000})
	if results[0]["shown"] != false {
		t.Fatalf("result = %v", results[0])
	}
	results = cqApply(t, db, map[string]any{"kind": "ShowNodeMailRuleRun", "runID": "run-1",
		"junkFolders": []RuleRunJunkFolder{{AccountID: cqAccount, Path: "Junk"}}, "now": 1000})
	if results[0]["kind"] != "ShowNodeMailRuleRunResult" || results[0]["shown"] != true {
		t.Fatalf("result = %v", results[0])
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`Junk|0|-1|\Seen`}) {
		t.Fatalf("memberships = %v", got)
	}
	// msg-2 isn't a Junk move; msg-3 has no link.
	if got := cqMemberships(t, db, "msg-3"); !reflect.DeepEqual(got, []string{"INBOX|1|7|"}) {
		t.Fatalf("unlinked message moved: %v", got)
	}
	row := cqConfirmed(t, db, cqMessage)
	if row == nil || row.ExpiresAt.Float64 != 1600 || row.OperationID != "run-1" {
		t.Fatalf("row = %+v", row)
	}
	if at := cqScalar[float64](t, db, "SELECT audit_retry_at FROM node_mirror_message_links WHERE node_message_id = 'n-1'"); at != 1600 {
		t.Fatalf("audit_retry_at = %v", at)
	}
	// The mirror cleared the retry; the hold that's still there keeps its look at expiry.
	cqExec(t, db, "UPDATE node_mirror_message_links SET audit_retry_at = NULL")
	cqWithOp(t, db, func(o *OpTx) error { return keepConfirmedChangeExpiryAudit(o, cqAccount, "n-1", cqMessage) })
	if at := cqScalar[float64](t, db, "SELECT audit_retry_at FROM node_mirror_message_links WHERE node_message_id = 'n-1'"); at != 1600 {
		t.Fatalf("audit_retry_at = %v", at)
	}
	// A stale read after expiry ends the hold (cqNow is far past 1600).
	stale := []MirroredMembership{NewMirroredMembership(cqKey("INBOX", 1, 5), nil)}
	cqWithOp(t, db, func(o *OpTx) error {
		kept, err := holdingConfirmedChanges(o, cqMessage, stale)
		if len(kept) != 1 {
			t.Fatalf("kept = %v", kept)
		}
		return err
	})
	if cqConfirmed(t, db, cqMessage) != nil {
		t.Fatal("the expired hold stayed")
	}
	cqWithOp(t, db, func(o *OpTx) error { return forgetConfirmedChange(o, cqMessage) })
}

func TestShowAndWithdrawAQueuedArchivePutsTheInboxCopyBack(t *testing.T) {
	db := cqOpen(t)
	cqExec(t, db, `INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state, audit_retry_at)
		VALUES (?, 'n-1', ?, 'complete', 99999999999)`, cqAccount, cqMessage)
	show := map[string]any{"kind": "ShowQueuedMailChange", "operationID": cqOp1, "intentKind": "archive", "messageID": cqMessage, "now": 50}
	results := cqApply(t, db, show)
	if results[0]["shown"] != true {
		t.Fatalf("result = %v", results[0])
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`Archive|0|-1|\Seen`}) {
		t.Fatalf("memberships = %v", got)
	}
	if text := cqScalar[string](t, db, "SELECT removed_keys FROM mail_queued_changes WHERE operation_id = ?", cqOp1); text != `[["INBOX",1,5,"\\Seen"]]` {
		t.Fatalf("removed_keys = %s", text)
	}
	// Already shown: nothing.
	if results := cqApply(t, db, show); results[0]["shown"] != false {
		t.Fatalf("shown twice: %v", results[0])
	}
	results = cqApply(t, db, map[string]any{"kind": "WithdrawQueuedMailChange", "operationID": cqOp1, "now": 60})
	if results[0]["withdrawn"] != true {
		t.Fatalf("result = %v", results[0])
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`INBOX|1|5|\Seen`}) {
		t.Fatalf("memberships = %v", got)
	}
	if path := cqScalar[string](t, db, "SELECT mailbox_path FROM messages WHERE id = ?", cqMessage); path != "INBOX" {
		t.Fatalf("folder = %s", path)
	}
	if cqConfirmed(t, db, cqMessage) != nil || cqScalar[int](t, db, "SELECT COUNT(*) FROM mail_queued_changes") != 0 {
		t.Fatal("rows left behind")
	}
	if at := cqScalar[float64](t, db, "SELECT audit_retry_at FROM node_mirror_message_links"); at != 60 {
		t.Fatalf("audit_retry_at = %v", at)
	}
	if results := cqApply(t, db, map[string]any{"kind": "WithdrawQueuedMailChange", "operationID": cqOp1, "now": 70}); results[0]["withdrawn"] != false {
		t.Fatalf("withdrew twice: %v", results[0])
	}
}

func TestARefusedStarGoesBackAndASettledOneStays(t *testing.T) {
	db := cqOpen(t)
	cqApply(t, db, map[string]any{"kind": "ShowQueuedMailChange", "operationID": cqOp1, "intentKind": "flag", "messageID": cqMessage, "now": 50})
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`INBOX|1|5|\flagged \seen`}) {
		t.Fatalf("memberships = %v", got)
	}
	results := cqApply(t, db, map[string]any{"kind": "RestoreQueuedMailChangeForDirect", "operationID": cqOp1})
	if results[0]["restored"] != false {
		t.Fatalf("a star was restored for direct: %v", results[0])
	}
	cqApply(t, db, map[string]any{"kind": "ShowQueuedMailChange", "operationID": cqOp2, "intentKind": "flag", "messageID": cqMessage, "now": 51})
	results = cqApply(t, db, map[string]any{"kind": "WithdrawQueuedMailChange", "operationID": cqOp2, "now": 60})
	if results[0]["withdrawn"] != true {
		t.Fatalf("result = %v", results[0])
	}
	// was_flagged was true at op 2's show (op 1 starred it): the star stays.
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`INBOX|1|5|\flagged \seen`}) {
		t.Fatalf("memberships = %v", got)
	}
}

func TestANewerChangeIsKeptWhenAnOlderOneIsWithdrawnAndInheritsItsCopies(t *testing.T) {
	db := cqOpen(t)
	cqJournal(t, db, cqOp1, "archive", "failed", 100)
	cqJournal(t, db, cqOp2, "move", "pending", 200)
	cqApply(t, db,
		map[string]any{"kind": "ShowQueuedMailChange", "operationID": cqOp1, "intentKind": "archive", "messageID": cqMessage, "now": 100},
		map[string]any{"kind": "ShowQueuedMailChange", "operationID": cqOp2, "intentKind": "move", "messageID": cqMessage, "folder": "Projects", "now": 200})
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`Projects|0|-1|\Seen`}) {
		t.Fatalf("memberships = %v", got)
	}
	results := cqApply(t, db, map[string]any{"kind": "WithdrawQueuedMailChange", "operationID": cqOp1, "now": 300})
	if results[0]["withdrawn"] != false {
		t.Fatalf("result = %v", results[0])
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`Projects|0|-1|\Seen`}) {
		t.Fatalf("the newer move was undone: %v", got)
	}
	if text := cqScalar[string](t, db, "SELECT removed_keys FROM mail_queued_changes WHERE operation_id = ?", cqOp2); text != `[["INBOX",1,5,"\\Seen"]]` {
		t.Fatalf("handed over = %s", text)
	}
	// The newer one ends without effect too: the INBOX copy it inherited comes back.
	cqExec(t, db, "UPDATE mail_intent_journal SET state = 'failed' WHERE operation_id = ?", cqOp2)
	results = cqApply(t, db, map[string]any{"kind": "WithdrawQueuedMailChange", "operationID": cqOp2, "now": 300})
	if results[0]["withdrawn"] != true {
		t.Fatalf("result = %v", results[0])
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`INBOX|1|5|\Seen`}) {
		t.Fatalf("memberships = %v", got)
	}
}

func TestReconcileSettlesConfirmedAndOrphanedRowsAndWithdrawsTheRest(t *testing.T) {
	db := cqOpen(t)
	cqMessageIn(t, db, "msg-2", "INBOX", 1, 6, "")
	cqJournal(t, db, cqOp1, "archive", "failed", 100)
	cqApply(t, db,
		map[string]any{"kind": "ShowQueuedMailChange", "operationID": cqOp1, "intentKind": "archive", "messageID": cqMessage, "now": 100},
		map[string]any{"kind": "ShowQueuedMailChange", "operationID": cqOp2, "intentKind": "archive", "messageID": "msg-2", "now": 100},
		map[string]any{"kind": "ShowQueuedMailChange", "operationID": cqOp3, "intentKind": "flag", "messageID": "msg-2", "now": 100})
	cqExec(t, db, `INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, created_at, updated_at)
		VALUES (?, ?, 'flag', 'node', 'admitted', 'msg-2', 1, 1)`, cqOp3, cqAccount)
	results := cqApply(t, db, map[string]any{"kind": "ReconcileQueuedMailChanges", "now": 400})
	if results[0]["kind"] != "ReconcileQueuedMailChangesResult" || results[0]["withdrawn"] != float64(1) {
		t.Fatalf("result = %v", results[0])
	}
	var left []string
	rows, _ := db.db.Query("SELECT operation_id FROM mail_queued_changes")
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		left = append(left, id)
	}
	rows.Close()
	sort.Strings(left)
	if !reflect.DeepEqual(left, []string{cqOp3}) {
		t.Fatalf("left = %v", left)
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`INBOX|1|5|\Seen`}) {
		t.Fatalf("withdrawn message = %v", got)
	}
	if got := cqMemberships(t, db, "msg-2"); !reflect.DeepEqual(got, []string{`Archive|0|-2|\flagged`}) {
		t.Fatalf("settled message = %v", got)
	}
}

func TestRestoreForDirectPutsTheRealInboxCopyBack(t *testing.T) {
	db := cqOpen(t)
	cqApply(t, db, map[string]any{"kind": "ShowQueuedMailChange", "operationID": cqOp1, "intentKind": "delete", "messageID": cqMessage, "now": 50})
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`Trash|0|-1|\Seen`}) {
		t.Fatalf("memberships = %v", got)
	}
	results := cqApply(t, db, map[string]any{"kind": "RestoreQueuedMailChangeForDirect", "operationID": cqOp1})
	if results[0]["restored"] != true {
		t.Fatalf("result = %v", results[0])
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`INBOX|1|5|\Seen`}) {
		t.Fatalf("memberships = %v", got)
	}
	if cqConfirmed(t, db, cqMessage) != nil || cqScalar[int](t, db, "SELECT COUNT(*) FROM mail_queued_changes") != 0 {
		t.Fatal("rows left behind")
	}
}

func TestConfirmedKeysTextIsJSONSerializations(t *testing.T) {
	keys := []StableMessageKey{cqKey("[Gmail]/Trash", 2, 1), cqKey("INBOX", 1, 9), cqKey("INBOX", 1, 3), cqKey(`Ünï "q"`, 0, -2)}
	text := encodeConfirmedKeys(keys)
	if want := `[["INBOX",1,3],["INBOX",1,9],["[Gmail]\/Trash",2,1],["Ünï \"q\"",0,-2]]`; text != want {
		t.Fatalf("text = %s, want %s", text, want)
	}
	decoded := decodeConfirmedKeys(text, cqAccount)
	if len(decoded) != 4 || decoded[2].MailboxPath != "[Gmail]/Trash" {
		t.Fatalf("decoded = %v", decoded)
	}
	if got := decodeConfirmedKeys(`[["INBOX",1],["A",1,2],["B","x",2]]`, cqAccount); len(got) != 1 || got[0].MailboxPath != "A" {
		t.Fatalf("decoded = %v", got)
	}
	if got := decodeConfirmedKeys(`{"a":1}`, cqAccount); len(got) != 0 {
		t.Fatalf("decoded = %v", got)
	}
}

// DS-5: a folder the server no longer lists leaves the cache with its provider copies: a message it alone held is
// soft-deleted, one that is also elsewhere stays, and a change's local placeholder in it is kept.
func TestPruneUnlistedMailboxesRemovesAGoneFolderAndItsCopies(t *testing.T) {
	db := cqOpen(t)
	cqMessageIn(t, db, "msg-archived", "Archive", 3, 9, `\Seen`)
	cqExec(t, db, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES
		(?, 'Archive', 3, 10, ?, ''), (?, 'Archive', 0, -1, ?, '')`, cqAccount, cqMessage, cqAccount, cqMessage)
	changed, erased, err := db.PruneUnlistedMailboxes(context.Background(), cqAccount, []string{"INBOX", "Trash", "Junk"})
	if err != nil || !changed || !reflect.DeepEqual(erased, []string{"msg-archived"}) {
		t.Fatalf("prune = %v, %v, %v; want the Archive-only message erased", changed, erased, err)
	}
	if n := cqScalar[int](t, db, "SELECT COUNT(*) FROM mailboxes WHERE path = 'Archive'"); n != 0 {
		t.Fatal("the gone folder is still cached")
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`Archive|0|-1|`, `INBOX|1|5|\Seen`}) {
		t.Fatalf("memberships of the message that is also in the Inbox = %v", got)
	}
	if deleted := cqScalar[int](t, db, "SELECT is_deleted FROM messages WHERE id = 'msg-archived'"); deleted != 1 {
		t.Fatal("the message only the gone folder held is not soft-deleted")
	}
	if deleted := cqScalar[int](t, db, "SELECT is_deleted FROM messages WHERE id = ?", cqMessage); deleted != 0 {
		t.Fatal("a message still in the Inbox was soft-deleted")
	}
	// Nothing to prune, and an empty listing prunes nothing.
	if changed, _, err := db.PruneUnlistedMailboxes(context.Background(), cqAccount, []string{"INBOX", "Trash", "Junk"}); err != nil || changed {
		t.Fatalf("second prune = %v, %v", changed, err)
	}
	if changed, _, err := db.PruneUnlistedMailboxes(context.Background(), cqAccount, nil); err != nil || changed {
		t.Fatalf("prune on an empty listing = %v, %v", changed, err)
	}
}
