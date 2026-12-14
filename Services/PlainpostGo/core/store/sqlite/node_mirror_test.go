//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Tests of the FamilyMirror ops. They port the key assertions of the Swift NodeMailMirrorStoreTests,
// NodeMirrorUnreadCountsStoreTests and NodeBulkHiddenTests (Tests/PlainpostDBTests) for the SQL semantics.

const (
	mmAccount      = "acc-1"
	mmOther        = "acc-other"
	mmNode         = "abcdef00-0000-4000-8000-000000000801"
	mmOtherNode    = "abcdef00-0000-4000-8000-000000000802"
	mmLogical      = "LLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLL1"
	mmOtherLogical = "LLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLL2"
)

var mmNow = time.Unix(1_800_000_000, 0)

func mmScope(account, node, logical string) map[string]any {
	return map[string]any{"accountID": account, "nodeID": node, "logicalMailboxID": logical}
}

var mmDefaultScope = mmScope(mmAccount, mmNode, mmLogical)

func mmOpen(t *testing.T) *DB {
	t.Helper()
	return openStore(t, t.TempDir(), store.Writer)
}

func mmExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if _, err := db.db.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func mmScalar[T any](t *testing.T, db *DB, query string, args ...any) T {
	t.Helper()
	var v T
	if err := db.db.QueryRow(query, args...).Scan(&v); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return v
}

// mmNodeBacked makes the account Node-backed in mode for (node, logical).
func mmNodeBacked(t *testing.T, db *DB, account, node, logical, mode string) {
	t.Helper()
	mmExec(t, db, `INSERT OR REPLACE INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
		VALUES (?, 'node_backed', ?, ?, ?, 'imap:x', 1, 1)`, account, mode, node, logical)
}

func mmDirect(t *testing.T, db *DB, account string) {
	t.Helper()
	mmExec(t, db, `INSERT OR REPLACE INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES (?, 'direct', 1, 1)`, account)
}

func mmTry(db *DB, ops ...map[string]any) ([]map[string]any, error) {
	raw := make([]json.RawMessage, len(ops))
	for index, op := range ops {
		encoded, err := json.Marshal(op)
		if err != nil {
			return nil, err
		}
		raw[index] = encoded
	}
	results, err := db.ApplyOps(context.Background(), FamilyMirror, raw, func() time.Time { return mmNow })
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

// mmApplyFamily applies one op of another family (a source change).
func mmApplyFamily(t *testing.T, db *DB, family OpFamily, op map[string]any) {
	t.Helper()
	raw, err := json.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ApplyOps(context.Background(), family, []json.RawMessage{raw}, func() time.Time { return mmNow }); err != nil {
		t.Fatalf("%v: %v", op["kind"], err)
	}
}

func mmApply(t *testing.T, db *DB, op map[string]any) map[string]any {
	t.Helper()
	results, err := mmTry(db, op)
	if err != nil {
		t.Fatalf("%v: %v", op["kind"], err)
	}
	return results[0]
}

func mmRefused(t *testing.T, db *DB, op map[string]any, want Refusal) {
	t.Helper()
	_, err := mmTry(db, op)
	if got, ok := AsRefusal(err); !ok || got != want {
		t.Fatalf("%v: err %v, want refusal %s", op["kind"], err, want)
	}
}

func mmMembership(path string, validity, uid int64, flags ...string) map[string]any {
	if flags == nil {
		flags = []string{}
	}
	return map[string]any{"key": map[string]any{"accountID": mmAccount, "mailboxPath": path, "uidValidity": validity, "uid": uid}, "flags": flags}
}

func mmMessage(id string) map[string]any {
	return map[string]any{
		"id": id, "from": "a@example.test", "subject": "Hi", "preview": "Hi", "body": "Body of " + id,
		"isSeen": false, "mailboxPath": "INBOX", "isDeleted": false,
		"references": []string{}, "to": []string{"b@example.test"}, "cc": []string{},
	}
}

func mmMetadata() map[string]any {
	return map[string]any{"to": []string{}, "cc": []string{}, "bcc": []string{}, "attachments": []any{}, "messageIdentifiers": []string{}}
}

type mmCommit struct {
	message      map[string]any
	nodeMessage  string
	memberships  []map[string]any
	notification map[string]any
	preserve     bool
	hydration    string
	attachments  []string
	// providerThread and listUnsubscribe are the Node's thread ID and List-Unsubscribe ("" leaves them out).
	providerThread  string
	listUnsubscribe string
	scope           map[string]any
}

func (c mmCommit) op() map[string]any {
	if c.notification == nil {
		c.notification = map[string]any{"kind": "ineligible"}
	}
	if c.hydration == "" {
		c.hydration = "complete"
	}
	if c.attachments == nil {
		c.attachments = []string{}
	}
	if c.scope == nil {
		c.scope = mmDefaultScope
	}
	op := map[string]any{
		"kind": "CommitMirroredMessage", "message": c.message, "metadata": mmMetadata(), "scope": c.scope,
		"nodeMessageID": c.nodeMessage, "memberships": c.memberships, "notification": c.notification,
		"preserveExistingBodies": c.preserve, "hydration": c.hydration, "nodeAttachmentIDs": c.attachments,
	}
	if c.providerThread != "" {
		op["providerThreadID"] = c.providerThread
	}
	if c.listUnsubscribe != "" {
		op["listUnsubscribe"] = c.listUnsubscribe
	}
	return op
}

func mmCommitOne(t *testing.T, db *DB, nodeMessage, messageID string, uid int64) map[string]any {
	t.Helper()
	return mmApply(t, db, mmCommit{message: mmMessage(messageID), nodeMessage: nodeMessage,
		memberships: []map[string]any{mmMembership("INBOX", 7, uid)}}.op())
}

// mmMemberships are the message's copies as "path|uidValidity|uid|flags".
func mmMemberships(t *testing.T, db *DB, messageID string) []string {
	t.Helper()
	rows, err := db.db.Query(`SELECT mailbox_path, uid_validity, uid, flags FROM mailbox_messages WHERE message_id = ?
		ORDER BY mailbox_path, uid_validity, uid`, messageID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	list := []string{}
	for rows.Next() {
		var path, flags string
		var validity, uid int64
		if err := rows.Scan(&path, &validity, &uid, &flags); err != nil {
			t.Fatal(err)
		}
		list = append(list, fmt.Sprintf("%s|%d|%d|%s", path, validity, uid, flags))
	}
	return list
}

func mmLinked(t *testing.T, db *DB, nodeMessage string) *string {
	t.Helper()
	var id string
	err := db.db.QueryRow("SELECT message_id FROM node_mirror_message_links WHERE account_id = ? AND node_message_id = ?", mmAccount, nodeMessage).Scan(&id)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &id
}

// mmChangedIDs are the ids every logged change of kind names, sorted and deduplicated.
func mmChangedIDs(t *testing.T, db *DB, kind string) []string {
	t.Helper()
	changes, err := db.ChangesSince(context.Background(), 0, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, change := range changes {
		if change.Kind == kind {
			for _, id := range change.IDs {
				set[id] = true
			}
		}
	}
	ids := []string{}
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func mmBootstrap(scope map[string]any, cursor string, complete bool, state string) map[string]any {
	return map[string]any{
		"accountID": scope["accountID"], "nodeID": scope["nodeID"], "logicalMailboxID": scope["logicalMailboxID"],
		"snapshotCursor": cursor, "complete": complete, "reconcileState": state, "snapshotGeneration": 0,
		"sweepPending": false, "needsReseed": false, "everComplete": false,
	}
}

func mmSaveBootstrap(t *testing.T, db *DB, bootstrap map[string]any) {
	t.Helper()
	mmApply(t, db, map[string]any{"kind": "SaveNodeMirrorAccountBootstrap", "bootstrap": bootstrap, "accountExists": true})
}

func mmFetchBootstrap(t *testing.T, db *DB, account string) string {
	t.Helper()
	var cursor, state string
	var complete, sweep, reseed, ever bool
	var generation int64
	var retry sql.NullFloat64
	err := db.db.QueryRow(`SELECT snapshot_cursor, complete, reconcile_state, snapshot_generation, sweep_pending, snapshot_retry_at,
		needs_reseed, ever_complete FROM node_mirror_account_bootstrap WHERE account_id = ?`, account).
		Scan(&cursor, &complete, &state, &generation, &sweep, &retry, &reseed, &ever)
	if err == sql.ErrNoRows {
		return "none"
	}
	if err != nil {
		t.Fatal(err)
	}
	retryText := "nil"
	if retry.Valid {
		retryText = fmt.Sprint(retry.Float64)
	}
	return fmt.Sprintf("cursor=%s complete=%v state=%s gen=%d sweep=%v retry=%s reseed=%v ever=%v",
		cursor, complete, state, generation, sweep, retryText, reseed, ever)
}

func TestMirrorCursorIsACompareAndSwapAndResetReopensOnlyThatNode(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmNodeBacked(t, db, mmOther, mmOtherNode, mmOtherLogical, "node")
	first := map[string]any{"nodeID": mmNode, "deltaCursor": "c1", "revision": "1", "complete": false}
	second := map[string]any{"nodeID": mmNode, "deltaCursor": "c2", "revision": "2", "complete": true}
	mmApply(t, db, map[string]any{"kind": "SaveNodeMirrorCursor", "cursor": first})
	mmRefused(t, db, map[string]any{"kind": "SaveNodeMirrorCursor", "cursor": first}, RefusalGenerationConflict)
	mmRefused(t, db, map[string]any{"kind": "SaveNodeMirrorCursor", "cursor": second, "expected": second}, RefusalGenerationConflict)
	mmApply(t, db, map[string]any{"kind": "SaveNodeMirrorCursor", "cursor": second, "expected": first})
	if got := mmScalar[string](t, db, "SELECT delta_cursor || revision || complete FROM node_mirror_cursors WHERE node_id = ?", mmNode); got != "c221" {
		t.Errorf("cursor = %q", got)
	}
	upper := map[string]any{"nodeID": strings.ToUpper(mmNode), "deltaCursor": "c", "revision": "1", "complete": false}
	mmRefused(t, db, map[string]any{"kind": "SaveNodeMirrorCursor", "cursor": upper}, RefusalInvalidMirrorPayload)

	mmSaveBootstrap(t, db, mmBootstrap(mmDefaultScope, "s9", true, "audit"))
	other := mmScope(mmOther, mmOtherNode, mmOtherLogical)
	mmSaveBootstrap(t, db, mmBootstrap(other, "s3", true, "none"))
	mmApply(t, db, map[string]any{"kind": "ResetNodeMirror", "nodeID": mmNode})
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM node_mirror_cursors"); n != 0 {
		t.Errorf("cursors left: %d", n)
	}
	// A reset never downgrades a pending audit; it opens a new generation with a sweep and keeps everComplete.
	if got, want := mmFetchBootstrap(t, db, mmAccount), "cursor= complete=false state=audit gen=1 sweep=true retry=nil reseed=false ever=true"; got != want {
		t.Errorf("bootstrap = %s, want %s", got, want)
	}
	if got, want := mmFetchBootstrap(t, db, mmOther), "cursor=s3 complete=true state=none gen=0 sweep=false retry=nil reseed=false ever=true"; got != want {
		t.Errorf("other bootstrap = %s, want %s", got, want)
	}
	if ids := mmChangedIDs(t, db, ChangeMailbox); len(ids) != 0 {
		t.Errorf("bookkeeping logged mailbox changes %v", ids)
	}
}

func TestMirrorBootstrapRowsMayPrecedeTheFlipButNeverTakeAnotherBinding(t *testing.T) {
	db := mmOpen(t)
	// Direct account (handover seeds before the flip).
	mmDirect(t, db, mmAccount)
	mmSaveBootstrap(t, db, mmBootstrap(mmDefaultScope, "", false, "none"))
	// accountExists false: the Swift wrapper found no such account.
	missing := mmBootstrap(mmScope("acc-missing", mmNode, mmLogical), "", false, "none")
	mmRefused(t, db, map[string]any{"kind": "SaveNodeMirrorAccountBootstrap", "bootstrap": missing, "accountExists": false}, RefusalMirrorScopeChanged)
	mmRefused(t, db, map[string]any{"kind": "SeedNodeMirrorAccount", "scope": mmScope("acc-missing", mmNode, mmLogical), "accountExists": false}, RefusalMirrorScopeChanged)

	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	wrong := mmScope(mmAccount, mmOtherNode, mmLogical)
	mmRefused(t, db, map[string]any{"kind": "SaveNodeMirrorAccountBootstrap", "bootstrap": mmBootstrap(wrong, "", false, "none"), "accountExists": true}, RefusalMirrorScopeChanged)
	mmRefused(t, db, map[string]any{"kind": "SeedNodeMirrorAccount", "scope": wrong, "accountExists": true}, RefusalMirrorScopeChanged)
	mmRefused(t, db, map[string]any{"kind": "RebindNodeMirrorAccount", "scope": wrong, "accountExists": true}, RefusalMirrorScopeChanged)
	mmSaveBootstrap(t, db, mmBootstrap(mmDefaultScope, "s1", false, "none"))
	if got := mmFetchBootstrap(t, db, mmAccount); !strings.HasPrefix(got, "cursor=s1 complete=false") {
		t.Errorf("bootstrap = %s", got)
	}
	// Fallback mode still allows bookkeeping for the same binding, but no mail write.
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "fallback")
	mmSaveBootstrap(t, db, mmBootstrap(mmDefaultScope, "s2", false, "none"))
	mmRefused(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op(), RefusalMirrorScopeChanged)
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM messages"); n != 0 {
		t.Errorf("messages = %d", n)
	}
}

func TestMirrorSeedStartsFreshOrReBootstrapsTheSameBindingAndRebindsAnother(t *testing.T) {
	db := mmOpen(t)
	mmDirect(t, db, mmAccount)
	seed := map[string]any{"kind": "SeedNodeMirrorAccount", "scope": mmDefaultScope, "accountExists": true}
	mmApply(t, db, seed)
	if got, want := mmFetchBootstrap(t, db, mmAccount), "cursor= complete=false state=none gen=0 sweep=false retry=nil reseed=false ever=false"; got != want {
		t.Errorf("seeded = %s", got)
	}
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmCommitOne(t, db, "n1", "m1", 1)
	row := mmBootstrap(mmDefaultScope, "s9", true, "audit")
	row["snapshotRetryAt"] = 1_900_000_000.0
	row["needsReseed"] = true
	mmSaveBootstrap(t, db, row)
	// Re-seeding the same binding keeps links, a pending audit, the retry time and everComplete.
	mmApply(t, db, seed)
	if got, want := mmFetchBootstrap(t, db, mmAccount), "cursor= complete=false state=audit gen=1 sweep=true retry=1.9e+09 reseed=false ever=true"; got != want {
		t.Errorf("re-seeded = %s, want %s", got, want)
	}
	if mmLinked(t, db, "n1") == nil {
		t.Error("re-seed dropped the link")
	}
	// A seed for another binding is a rebind: links go, the bootstrap starts over.
	mmNodeBacked(t, db, mmAccount, mmOtherNode, mmLogical, "node")
	mmApply(t, db, map[string]any{"kind": "SeedNodeMirrorAccount", "scope": mmScope(mmAccount, mmOtherNode, mmLogical), "accountExists": true})
	if mmLinked(t, db, "n1") != nil {
		t.Error("seeding another binding kept the old link")
	}
	if got := mmFetchBootstrap(t, db, mmAccount); !strings.HasSuffix(got, "ever=false") || !strings.Contains(got, "gen=0") {
		t.Errorf("rebound = %s", got)
	}
	mmRefused(t, db, map[string]any{"kind": "SeedNodeMirrorAccount", "scope": mmScope(mmAccount, strings.ToUpper(mmNode), mmLogical), "accountExists": true}, RefusalInvalidMirrorPayload)
	mmRefused(t, db, map[string]any{"kind": "SeedNodeMirrorAccount", "scope": mmScope(mmAccount, mmNode, "short"), "accountExists": true}, RefusalInvalidMirrorPayload)
}

func TestMirrorRebindDropsTheOldLinksAndKeepsLocalMail(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmCommitOne(t, db, "n1", "m1", 1)
	mmSaveBootstrap(t, db, mmBootstrap(mmDefaultScope, "s1", true, "none"))
	mmApply(t, db, map[string]any{"kind": "RebindNodeMirrorAccount", "scope": mmDefaultScope, "accountExists": true})
	if mmLinked(t, db, "n1") != nil {
		t.Error("link kept")
	}
	if got, want := mmFetchBootstrap(t, db, mmAccount), "cursor= complete=false state=none gen=0 sweep=false retry=nil reseed=false ever=false"; got != want {
		t.Errorf("bootstrap = %s", got)
	}
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM messages WHERE id = 'm1'"); n != 1 {
		t.Error("local mail removed")
	}
}

func TestMirrorMarkAccountsExcludedFlagsOnlyUnmirroredAccountsOfTheNode(t *testing.T) {
	db := mmOpen(t)
	for _, account := range []string{"a1", "a2", "a3"} {
		mmDirect(t, db, account)
		mmSaveBootstrap(t, db, mmBootstrap(mmScope(account, mmNode, mmLogical), "", false, "none"))
	}
	mmDirect(t, db, "b1")
	mmSaveBootstrap(t, db, mmBootstrap(mmScope("b1", mmOtherNode, mmLogical), "", false, "none"))
	mmApply(t, db, map[string]any{"kind": "MarkNodeMirrorAccountsExcluded", "nodeID": mmNode, "mirrored": []string{"a1", "a3"}})
	if got := mmScalar[string](t, db, "SELECT group_concat(account_id) FROM (SELECT account_id FROM node_mirror_account_bootstrap WHERE needs_reseed = 1 ORDER BY account_id)"); got != "a2" {
		t.Errorf("flagged %q", got)
	}
	mmApply(t, db, map[string]any{"kind": "MarkNodeMirrorAccountsExcluded", "nodeID": mmNode, "mirrored": []string{}})
	if got := mmScalar[string](t, db, "SELECT group_concat(account_id) FROM (SELECT account_id FROM node_mirror_account_bootstrap WHERE needs_reseed = 1 ORDER BY account_id)"); got != "a1,a2,a3" {
		t.Errorf("flagged %q", got)
	}
}

func TestMirrorCommitLinksEveryMembershipAndRemovesOnlyThisNodeMessagesUnlistedMemberships(t *testing.T) {
	db := mmOpen(t)
	// No source, then another binding: nothing is written.
	mmRefused(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op(), RefusalMirrorScopeChanged)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmRefused(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", scope: mmScope(mmAccount, mmNode, mmOtherLogical),
		memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op(), RefusalMirrorScopeChanged)

	inbox := mmMembership("INBOX", 7, 5, "seen")
	archive := mmMembership("Archive", 7, 9, "seen", "flagged")
	arrival := mmNow.Add(-time.Minute)
	result := mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{archive, inbox},
		notification: map[string]any{"kind": "candidate", "providerArrivalAt": float64(arrival.Unix())}, attachments: []string{"att-a", "att-b"}}.op())
	if result["kind"] != "CommitMirroredMessageResult" || result["insertedCanonicalMessage"] != true || result["insertedMembership"] != true {
		t.Fatalf("result = %v", result)
	}
	candidate, _ := result["newMailCandidate"].(map[string]any)
	if candidate == nil || candidate["messageID"] != "m1" || candidate["accountID"] != mmAccount || candidate["providerArrivalAt"] != float64(arrival.Unix()) {
		t.Errorf("newMailCandidate = %v", result["newMailCandidate"])
	}
	if got, want := mmMemberships(t, db, "m1"), []string{`Archive|7|9|\flagged \seen`, `INBOX|7|5|\seen`}; !reflect.DeepEqual(got, want) {
		t.Errorf("memberships = %v", got)
	}
	if got := mmScalar[string](t, db, "SELECT mailbox_path || is_seen || is_flagged || labels_json || references_json || to_emails FROM messages WHERE id = 'm1'"); got != "INBOX11[][]b@example.test" {
		t.Errorf("message = %q", got)
	}
	if got := mmScalar[float64](t, db, "SELECT internal_date FROM mailbox_messages WHERE message_id = 'm1' AND mailbox_path = 'INBOX'"); got != float64(arrival.Unix()) {
		t.Errorf("internal_date = %v", got)
	}
	if got := mmScalar[string](t, db, "SELECT group_concat(node_attachment_id) FROM (SELECT node_attachment_id FROM node_mirror_attachment_links WHERE message_id = 'm1' ORDER BY ordinal)"); got != "att-a,att-b" {
		t.Errorf("attachment links = %q", got)
	}
	if got := mmScalar[string](t, db, "SELECT group_concat(path || ':' || name || ':' || COALESCE(special_use, '-')) FROM (SELECT * FROM mailboxes ORDER BY path)"); got != `Archive:Archive:\Archive,INBOX:INBOX:\Inbox` {
		t.Errorf("mailboxes = %q", got)
	}
	if got := mmScalar[string](t, db, "SELECT id FROM mailboxes WHERE path = 'INBOX'"); got != "mbx_acc-1_mirror_83ecb521bf320f677287e8b9" {
		t.Errorf("mailbox id = %q", got)
	}

	// The message leaves INBOX on the Node; a second commit inserts no canonical row and raises no candidate.
	again := mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{archive},
		notification: map[string]any{"kind": "candidate", "providerArrivalAt": float64(arrival.Unix())}}.op())
	if again["insertedCanonicalMessage"] != false || again["newMailCandidate"] != nil {
		t.Errorf("again = %v", again)
	}
	if got := mmMemberships(t, db, "m1"); !reflect.DeepEqual(got, []string{`Archive|7|9|\flagged \seen`}) {
		t.Errorf("memberships after leaving INBOX = %v", got)
	}
	if got := mmScalar[string](t, db, "SELECT mailbox_path FROM messages WHERE id = 'm1'"); got != "Archive" {
		t.Errorf("mailbox_path = %q", got)
	}
	// Another Node message with the same local message; neither removes the other's memberships.
	mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n2", memberships: []map[string]any{mmMembership("Sent", 7, 3)}}.op())
	mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{archive}}.op())
	if got := mmMemberships(t, db, "m1"); !reflect.DeepEqual(got, []string{`Archive|7|9|\flagged \seen`, "Sent|7|3|"}) {
		t.Errorf("shared memberships = %v", got)
	}
	if got := mmChangedIDs(t, db, ChangeMailbox); !reflect.DeepEqual(got, []string{"m1"}) {
		t.Errorf("mailbox changes = %v", got)
	}
}

func TestMirrorCommitCandidateNeedsAnArrivalAndAnInboxInsert(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	for i, c := range []struct {
		path         string
		notification map[string]any
	}{
		{"INBOX", map[string]any{"kind": "candidate"}},
		{"INBOX", map[string]any{"kind": "establishWatermark"}},
		{"Archive", map[string]any{"kind": "candidate", "providerArrivalAt": 1.0}},
	} {
		id := fmt.Sprintf("m%d", i)
		result := mmApply(t, db, mmCommit{message: mmMessage(id), nodeMessage: "n" + id,
			memberships: []map[string]any{mmMembership(c.path, 7, int64(i+1))}, notification: c.notification}.op())
		if result["newMailCandidate"] != nil {
			t.Errorf("%d: candidate %v", i, result["newMailCandidate"])
		}
	}
	mmRefused(t, db, mmCommit{message: mmMessage("x"), nodeMessage: "nx", memberships: []map[string]any{mmMembership("INBOX", 7, 99)}, hydration: "failed"}.op(), RefusalInvalidMirrorPayload)
	labelled := mmMessage("x")
	labelled["labels"] = []string{"Work"}
	mmRefused(t, db, mmCommit{message: labelled, nodeMessage: "nx", memberships: []map[string]any{mmMembership("INBOX", 7, 99)}}.op(), RefusalInvalidMirrorPayload)
	for _, bad := range [][]map[string]any{
		{},
		{mmMembership("INBOX", 0, 1)},
		{mmMembership("INBOX", 7, 0)},
		{mmMembership("", 7, 1)},
		{mmMembership("INBOX", 7, 1), mmMembership("INBOX", 7, 1)},
	} {
		mmRefused(t, db, mmCommit{message: mmMessage("x"), nodeMessage: "nx", memberships: bad}.op(), RefusalInvalidMirrorPayload)
	}
	foreign := mmMembership("INBOX", 7, 1)
	foreign["key"].(map[string]any)["accountID"] = mmOther
	mmRefused(t, db, mmCommit{message: mmMessage("x"), nodeMessage: "nx", memberships: []map[string]any{foreign}}.op(), RefusalInvalidMirrorPayload)
	mmRefused(t, db, mmCommit{message: mmMessage("x"), nodeMessage: "", memberships: []map[string]any{mmMembership("INBOX", 7, 50)}}.op(), RefusalInvalidMirrorPayload)
}

func TestMirrorCommitRefusesAKeyBoundToAnotherLocalMessageAndWritesNothing(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmCommitOne(t, db, "n1", "m1", 1)
	mmRefused(t, db, mmCommit{message: mmMessage("m2"), nodeMessage: "n2", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op(), RefusalMessageIdentityMismatch)
	// A Node message linked to another local message refuses too.
	mmRefused(t, db, mmCommit{message: mmMessage("m2"), nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 2)}}.op(), RefusalMessageIdentityMismatch)
	if got := mmScalar[string](t, db, "SELECT group_concat(id) FROM messages"); got != "m1" {
		t.Errorf("messages = %q", got)
	}
	if mmLinked(t, db, "n2") != nil {
		t.Error("n2 linked")
	}
}

func TestMirrorCommitCanPreserveABodyTheNodePageOmitted(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	first := mmMessage("m1")
	first["body"] = "Full body"
	first["bodyHTML"] = "<p>Full</p>"
	first["listUnsubscribeJSON"] = `{"links":["a"]}`
	mmApply(t, db, mmCommit{message: first, nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op())
	omitted := mmMessage("m1")
	omitted["body"] = ""
	omitted["preview"] = "new preview"
	omitted["listUnsubscribeJSON"] = `{"links":["b"]}`
	mmApply(t, db, mmCommit{message: omitted, nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)},
		preserve: true, hydration: "pending"}.op())
	if got := mmScalar[string](t, db, "SELECT (SELECT body_text FROM message_bodies WHERE message_id = messages.id) || '|' || preview || '|' || (SELECT body_html FROM message_bodies WHERE message_id = messages.id) || '|' || list_unsubscribe_json FROM messages WHERE id = 'm1'"); got != `Full body|Hi|<p>Full</p>|{"links":["a"]}` {
		t.Errorf("kept = %q (replacingBodies drops listUnsubscribe, as in Swift)", got)
	}
	// A link that was already hydrated stays hydrated.
	if got := mmScalar[string](t, db, "SELECT hydration_state FROM node_mirror_message_links WHERE node_message_id = 'n1'"); got != "complete" {
		t.Errorf("hydration = %q", got)
	}
	// Without a stored body to keep, an empty body is the preview (MessageSummary's init).
	fresh := mmMessage("m2")
	fresh["body"] = ""
	mmApply(t, db, mmCommit{message: fresh, nodeMessage: "n2", memberships: []map[string]any{mmMembership("INBOX", 7, 2)}, preserve: true, hydration: "pending"}.op())
	if got := mmScalar[string](t, db, "SELECT (SELECT body_text FROM message_bodies WHERE message_id = messages.id) || '|' || hydration_state FROM messages JOIN node_mirror_message_links l ON l.message_id = messages.id WHERE id = 'm2'"); got != "Hi|pending" {
		t.Errorf("fresh = %q", got)
	}
}

func TestMirrorCommitThreadsAndClassifiesOnlyInsideTheGuardedTransaction(t *testing.T) {
	db := mmOpen(t)
	root := mmMessage("m1")
	root["rfcMessageID"] = "<root@x>"
	root["replyTo"] = "r@x"
	mmRefused(t, db, mmCommit{message: root, nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op(), RefusalMirrorScopeChanged)
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM threads"); n != 0 {
		t.Errorf("threads = %d", n)
	}
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmApply(t, db, mmCommit{message: root, nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)},
		listUnsubscribe: "<mailto:leave@x>"}.op())
	rootThread := threading.ThreadID(mmAccount, "<root@x>", "", nil, "", "")
	if got := mmScalar[string](t, db, "SELECT thread_id || '|' || header_thread_id || '|' || smart_category FROM messages WHERE id = 'm1'"); got != rootThread+"|"+rootThread+"|newsletter" {
		t.Errorf("root = %q", got)
	}
	if got := mmScalar[string](t, db, "SELECT account_id || '|' || subject_normalized || '|' || participant_emails FROM threads WHERE id = ?", rootThread); got != mmAccount+"|hi|a@example.test\nb@example.test\nr@x" {
		t.Errorf("thread row = %q", got)
	}
	// A reply naming only its parent joins the root's thread (the header rule), and its participants join the row.
	reply := mmMessage("m2")
	reply["rfcMessageID"] = "<reply@x>"
	reply["inReplyTo"] = "<root@x>"
	reply["from"] = "carol@example.test"
	reply["subject"] = "Re: Hi"
	mmApply(t, db, mmCommit{message: reply, nodeMessage: "n2", memberships: []map[string]any{mmMembership("INBOX", 7, 2)}}.op())
	if got := mmScalar[string](t, db, "SELECT thread_id || '|' || smart_category FROM messages WHERE id = 'm2'"); got != rootThread+"|personal" {
		t.Errorf("reply = %q", got)
	}
	if got := mmScalar[string](t, db, "SELECT subject_normalized || '|' || participant_emails FROM threads WHERE id = ?", rootThread); got != "hi|a@example.test\nb@example.test\ncarol@example.test\nr@x" {
		t.Errorf("thread row = %q", got)
	}
	// A grandchild that arrived first, naming only the reply, had a thread of its own; when the reply's parent
	// arrives it joins, and its move is logged.
	before := lastSeq(t, db)
	late := mmMessage("m3")
	late["rfcMessageID"] = "<late@x>"
	late["inReplyTo"] = "<third@x>"
	mmApply(t, db, mmCommit{message: late, nodeMessage: "n3", memberships: []map[string]any{mmMembership("INBOX", 7, 3)}}.op())
	third := mmMessage("m4")
	third["rfcMessageID"] = "<third@x>"
	third["inReplyTo"] = "<reply@x>"
	mmApply(t, db, mmCommit{message: third, nodeMessage: "n4", memberships: []map[string]any{mmMembership("INBOX", 7, 4)}}.op())
	if got := queryStrings(t, db, "SELECT DISTINCT thread_id FROM messages"); !reflect.DeepEqual(got, []string{rootThread}) {
		t.Errorf("threads = %v", got)
	}
	if got := queryStrings(t, db, "SELECT id FROM threads"); !reflect.DeepEqual(got, []string{rootThread}) {
		t.Errorf("thread rows = %v, want the vacated one gone", got)
	}
	moves := rethreads(t, db, before)
	if len(moves) != 1 || moves[0].Detail == nil || moves[0].Detail.Message != "m3" || moves[0].Detail.To != rootThread ||
		moves[0].Detail.From == nil || *moves[0].Detail.From != threading.ThreadID(mmAccount, "<late@x>", "<third@x>", nil, "", "") {
		t.Errorf("moves = %+v", moves)
	}
	if got := mmScalar[string](t, db, "SELECT thread_id FROM mail_search_documents WHERE message_id = 'm3'"); got != rootThread {
		t.Errorf("search document thread = %q", got)
	}
	// A rewrite keeps the stored category.
	mmApply(t, db, mmCommit{message: root, nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op())
	if got := mmScalar[string](t, db, "SELECT smart_category FROM messages WHERE id = 'm1'"); got != "newsletter" {
		t.Errorf("category = %q", got)
	}
}

func TestMirrorCommitStoresOnlyGmailThreadIDs(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	scoped := "gm2." + strings.Repeat("0a", 20)
	for _, c := range []struct{ node, want string }{
		{"1789", "1789"},
		{scoped, scoped},
		{strings.Repeat("ab", 32), ""},          // a generic message's own identity
		{"gm2." + strings.Repeat("0A", 20), ""}, // not the Node's form
		{"gm2.0a", ""},                          // too short
		{"thread-1", ""},                        // a test fixture's
		{strings.Repeat("9", 21), ""},           // past 64 bits
	} {
		mmExec(t, db, "DELETE FROM messages")
		mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)},
			providerThread: c.node}.op())
		if got := mmScalar[sql.NullString](t, db, "SELECT provider_thread_id FROM messages WHERE id = 'm1'"); got.String != c.want {
			t.Errorf("%q: stored %v, want %q", c.node, got, c.want)
		}
	}
	// A commit without one keeps the stored one; the thread stays the header rule's (decision 11).
	mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)},
		providerThread: scoped}.op())
	mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op())
	if got := mmScalar[string](t, db, "SELECT provider_thread_id FROM messages WHERE id = 'm1'"); got != scoped {
		t.Errorf("provider thread = %q", got)
	}
	if got, want := mmScalar[string](t, db, "SELECT thread_id FROM messages WHERE id = 'm1'"), threading.ThreadID(mmAccount, "", "", nil, "Hi", "a@example.test"); got != want {
		t.Errorf("thread = %q, want the header rule's %q", got, want)
	}
}

func TestLeavingTheNodeForDirectDropsItsNamespacedGmailThreadIDs(t *testing.T) {
	db := mmOpen(t)
	scoped := "gm2." + strings.Repeat("0a", 20)
	// A logical mailbox ID a source change accepts (base64url of 32 bytes).
	const validLogical = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE"
	scope := mmScope(mmAccount, mmNode, validLogical)
	setUp := func(t *testing.T) {
		mmExec(t, db, "DELETE FROM mailbox_messages")
		mmExec(t, db, "DELETE FROM node_mirror_message_links")
		mmExec(t, db, "DELETE FROM messages")
		mmExec(t, db, "DELETE FROM account_mail_sources")
		mmNodeBacked(t, db, mmAccount, mmNode, validLogical, "node")
		mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)},
			providerThread: scoped, scope: scope}.op())
		mmApply(t, db, mmCommit{message: mmMessage("m2"), nodeMessage: "n2", memberships: []map[string]any{mmMembership("INBOX", 7, 2)},
			providerThread: "1789", scope: scope}.op())
	}
	check := func(t *testing.T) {
		t.Helper()
		if got := queryStrings(t, db, "SELECT id || '=' || COALESCE(provider_thread_id, '-') FROM messages ORDER BY id"); !reflect.DeepEqual(got, []string{"m1=-", "m2=1789"}) {
			t.Errorf("provider threads = %v", got)
		}
	}
	source := map[string]any{"accountID": mmAccount, "kind": "direct", "generation": 2}
	t.Run("ReplaceMailSource", func(t *testing.T) {
		setUp(t)
		mmApplyFamily(t, db, FamilyJournal, map[string]any{"kind": "ReplaceMailSource", "source": source, "expectedGeneration": 1,
			"deliveryJobsUnresolved": false, "jobsUnresolved": false, "deletionPending": false})
		check(t)
	})
	t.Run("ReleaseNodeBackedAccountToDirect", func(t *testing.T) {
		setUp(t)
		mmApplyFamily(t, db, FamilyJournal, map[string]any{"kind": "ReleaseNodeBackedAccountToDirect", "deletionPending": false,
			"source": map[string]any{"accountID": mmAccount, "kind": "node_backed", "mode": "node", "nodeID": mmNode,
				"logicalMailboxID": validLogical, "providerIdentity": "imap:x", "generation": 1}})
		check(t)
	})
	t.Run("a mode change keeps them", func(t *testing.T) {
		setUp(t)
		fallback := "fallback"
		mmApplyFamily(t, db, FamilyJournal, map[string]any{"kind": "ReplaceMailSource", "expectedGeneration": 1,
			"deliveryJobsUnresolved": false, "jobsUnresolved": false, "deletionPending": false,
			"source": map[string]any{"accountID": mmAccount, "kind": "node_backed", "mode": fallback, "nodeID": mmNode,
				"logicalMailboxID": validLogical, "providerIdentity": "imap:x", "generation": 2}})
		if got := mmScalar[string](t, db, "SELECT provider_thread_id FROM messages WHERE id = 'm1'"); got != scoped {
			t.Errorf("provider thread = %q", got)
		}
	})
}

func TestMirrorIncomingWriteSemantics(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	// A stored message with a seen intent the read acknowledges, a provisional key, a completed rule hold.
	mmExec(t, db, `INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, labels_json, bcc_emails)
		VALUES ('m1', 'a@x', 's', 'p', 'work', ?, '["Kept"]', 'old@x')`, mmAccount)
	mmExec(t, db, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, 'INBOX', 0, -3, 'm1')`, mmAccount)
	mmExec(t, db, `INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES ('m1', 1, 1)`)
	mmExec(t, db, `INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at, moved_uid_validity, moved_uid)
		VALUES ('m1', ?, 'skipInbox', '[]', 1, 7, 1)`, mmAccount)
	message := mmMessage("m1")
	message["isSeen"] = true
	message["references"] = []string{"<a/b@x>", "q\"uote"}
	message["sentAt"] = 1_700_000_000.25
	op := mmCommit{message: message, nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 5, "seen")}}.op()
	op["metadata"].(map[string]any)["bcc"] = []string{"c@x", "d@x"}
	result := mmApply(t, db, op)
	if result["insertedCanonicalMessage"] != false || result["insertedMembership"] != true {
		t.Errorf("result = %v", result)
	}
	if got := mmScalar[string](t, db, "SELECT labels_json || '|' || references_json || '|' || bcc_emails || '|' || smart_category || '|' || sent_at || '|' || thread_id FROM messages WHERE id = 'm1'"); got != `["Kept"]|["<a\/b@x>","q\"uote"]|c@x`+"\n"+`d@x|work|1700000000.25|`+threading.ThreadID(mmAccount, "", "", []string{"<a/b@x>"}, "", "") {
		t.Errorf("message = %q", got)
	}
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM message_seen_intents"); n != 0 {
		t.Error("observed seen intent kept")
	}
	if got := mmMemberships(t, db, "m1"); !reflect.DeepEqual(got, []string{`INBOX|7|5|\seen`}) {
		t.Errorf("provisional key kept: %v", got)
	}
	if !mmScalar[sql.NullFloat64](t, db, "SELECT released_at FROM mail_rule_message_actions").Valid {
		t.Error("completed rule hold not released")
	}
}

func TestMirrorSyncMembershipsAndRemoveMarkTheMessageDeletedLikeDirectSync(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmCommitOne(t, db, "n1", "m1", 1)
	sync := func(node string, memberships ...map[string]any) map[string]any {
		return map[string]any{"kind": "SyncMirroredMemberships", "scope": mmDefaultScope, "nodeMessageID": node, "memberships": memberships}
	}
	if got := mmApply(t, db, sync("unknown", mmMembership("INBOX", 7, 4))); got["value"] != false {
		t.Errorf("unknown = %v", got)
	}
	// A pending seen intent wins over the Node's flags until a read matches it.
	mmExec(t, db, `INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES ('m1', 0, 1)`)
	if got := mmApply(t, db, sync("n1", mmMembership("Archive", 7, 2, "seen"))); got["value"] != true {
		t.Errorf("sync = %v", got)
	}
	if got := mmMemberships(t, db, "m1"); !reflect.DeepEqual(got, []string{`Archive|7|2|\seen`}) {
		t.Errorf("memberships = %v", got)
	}
	if got := mmScalar[int](t, db, "SELECT is_seen FROM messages WHERE id = 'm1'"); got != 0 {
		t.Error("seen intent lost to the Node's flags")
	}
	mmApply(t, db, sync("n1", mmMembership("Archive", 7, 2)))
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM message_seen_intents"); n != 0 {
		t.Error("matching seen intent kept")
	}
	if got := mmScalar[string](t, db, "SELECT group_concat(path) FROM mailboxes"); !strings.Contains(got, "Archive") {
		t.Errorf("mailboxes = %q", got)
	}
	remove := map[string]any{"kind": "RemoveMirroredMessage", "nodeMessageID": "n1", "scope": mmDefaultScope}
	if got := mmApply(t, db, remove); got["value"] != true {
		t.Errorf("remove = %v", got)
	}
	if got := mmApply(t, db, remove); got["value"] != false {
		t.Errorf("second remove = %v", got)
	}
	if got := mmMemberships(t, db, "m1"); len(got) != 0 {
		t.Errorf("memberships = %v", got)
	}
	if got := mmScalar[int](t, db, "SELECT is_deleted FROM messages WHERE id = 'm1'"); got != 1 {
		t.Error("not marked deleted")
	}
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM node_mirror_membership_links"); n != 0 {
		t.Errorf("membership links = %d", n)
	}
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "fallback")
	mmRefused(t, db, sync("n1", mmMembership("INBOX", 7, 1)), RefusalMirrorScopeChanged)
	mmRefused(t, db, remove, RefusalMirrorScopeChanged)
}

func mmReopenAndComplete(t *testing.T, db *DB, listed ...string) {
	t.Helper()
	mmApply(t, db, map[string]any{"kind": "ResetNodeMirror", "nodeID": mmNode})
	if listed == nil {
		listed = []string{}
	}
	mmApply(t, db, map[string]any{"kind": "MarkNodeMirrorLinksListed", "accountID": mmAccount, "nodeMessageIDs": listed})
	mmExec(t, db, "UPDATE node_mirror_account_bootstrap SET complete = 1 WHERE account_id = ?", mmAccount)
}

func mmDirectArchive(t *testing.T, db *DB, messageID string) {
	t.Helper()
	mmExec(t, db, "DELETE FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX'", messageID)
	mmExec(t, db, "INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, 'Archive', 7, 9, ?)", mmAccount, messageID)
}

func TestMirrorSweepRemovesOnlyLinksTheFreshSnapshotDidNotList(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	for index, id := range []string{"kept", "listed", "gone"} {
		mmCommitOne(t, db, id, "m-"+id, int64(index+1))
	}
	mmSaveBootstrap(t, db, mmBootstrap(mmDefaultScope, "", true, "none"))
	mmApply(t, db, map[string]any{"kind": "ResetNodeMirror", "nodeID": mmNode})
	mmCommitOne(t, db, "kept", "m-kept", 1)
	mmApply(t, db, map[string]any{"kind": "MarkNodeMirrorLinksListed", "accountID": mmAccount, "nodeMessageIDs": []string{"listed"}})
	sweep := map[string]any{"kind": "SweepUnlistedMirroredMessages", "scope": mmDefaultScope}
	if got := mmApply(t, db, sweep); got["removed"] != 0.0 {
		t.Errorf("before complete: %v", got)
	}
	mmExec(t, db, "UPDATE node_mirror_account_bootstrap SET complete = 1, reconcile_state = 'awaiting_baseline'")
	if got := mmApply(t, db, sweep); got["removed"] != 0.0 {
		t.Errorf("awaiting baseline: %v", got)
	}
	mmExec(t, db, "UPDATE node_mirror_account_bootstrap SET reconcile_state = 'none'")
	if got := mmApply(t, db, sweep); got["removed"] != 1.0 {
		t.Errorf("sweep: %v", got)
	}
	if mmLinked(t, db, "gone") != nil || mmLinked(t, db, "kept") == nil || mmLinked(t, db, "listed") == nil {
		t.Error("wrong links swept")
	}
	if got := mmScalar[int](t, db, "SELECT is_deleted FROM messages WHERE id = 'm-gone'"); got != 1 {
		t.Error("swept message not deleted")
	}
	if got := mmScalar[int](t, db, "SELECT sweep_pending FROM node_mirror_account_bootstrap"); got != 0 {
		t.Error("sweep still pending")
	}
	if got := mmApply(t, db, sweep); got["removed"] != 0.0 {
		t.Errorf("second sweep: %v", got)
	}
}

func TestMirrorSweepKeepsDirectAddedMembershipsWhileASuccessorLinkRemains(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmCommitOne(t, db, "n1", "m1", 1)
	mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n2", memberships: []map[string]any{mmMembership("Sent", 7, 4)}}.op())
	mmSaveBootstrap(t, db, mmBootstrap(mmDefaultScope, "", true, "none"))
	mmDirectArchive(t, db, "m1")
	mmReopenAndComplete(t, db, "n2")
	if got := mmApply(t, db, map[string]any{"kind": "SweepUnlistedMirroredMessages", "scope": mmDefaultScope}); got["removed"] != 1.0 {
		t.Errorf("sweep: %v", got)
	}
	if mmLinked(t, db, "n1") != nil {
		t.Error("n1 kept")
	}
	if got := mmMemberships(t, db, "m1"); !reflect.DeepEqual(got, []string{"Archive|7|9|", "Sent|7|4|"}) {
		t.Errorf("memberships = %v", got)
	}
	if got := mmScalar[int](t, db, "SELECT is_deleted FROM messages WHERE id = 'm1'"); got != 0 {
		t.Error("deleted")
	}
}

func TestMirrorSweepOfTheLastLinkRemovesAStaleDirectArchiveMembership(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmCommitOne(t, db, "n1", "m1", 1)
	mmSaveBootstrap(t, db, mmBootstrap(mmDefaultScope, "", true, "none"))
	mmDirectArchive(t, db, "m1")
	mmReopenAndComplete(t, db)
	if got := mmApply(t, db, map[string]any{"kind": "SweepUnlistedMirroredMessages", "scope": mmDefaultScope}); got["removed"] != 1.0 {
		t.Errorf("sweep: %v", got)
	}
	if got := mmMemberships(t, db, "m1"); len(got) != 0 {
		t.Errorf("memberships = %v", got)
	}
	if got := mmScalar[int](t, db, "SELECT is_deleted FROM messages WHERE id = 'm1'"); got != 1 {
		t.Error("not deleted")
	}
	if got := mmChangedIDs(t, db, ChangeMailbox); !reflect.DeepEqual(got, []string{"m1"}) {
		t.Errorf("changes = %v", got)
	}
}

func TestMirrorAuditRetriesClearOnResolution(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmCommitOne(t, db, "n1", "m1", 1)
	mmCommitOne(t, db, "n2", "m2", 2)
	mmApply(t, db, map[string]any{"kind": "ScheduleMirrorAuditRetry", "accountID": mmAccount, "nodeMessageIDs": []string{"n1", "n2"}, "at": 1_800_003_600.0})
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM node_mirror_message_links WHERE audit_retry_at = 1800003600"); n != 2 {
		t.Errorf("scheduled = %d", n)
	}
	mmApply(t, db, map[string]any{"kind": "SyncMirroredMemberships", "scope": mmDefaultScope, "nodeMessageID": "n1", "memberships": []any{mmMembership("INBOX", 7, 1)}})
	mmCommitOne(t, db, "n2", "m2", 2)
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM node_mirror_message_links WHERE audit_retry_at IS NOT NULL"); n != 0 {
		t.Errorf("retries left = %d", n)
	}
}

func TestMirrorHydrationBacksOffAndCompletes(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}, hydration: "pending"}.op())
	fail := map[string]any{"kind": "FailMirrorHydration", "messageID": "m1", "scope": mmDefaultScope, "now": 1_800_000_000.0, "jitter": 1.0}
	mmApply(t, db, fail)
	if got := mmScalar[string](t, db, "SELECT hydration_state || hydration_attempts || ':' || hydration_next_at FROM node_mirror_message_links"); got != "failed1:1800000060.0" {
		t.Errorf("first failure = %q", got)
	}
	fail["jitter"] = 0.1 // clamped to 0.5
	mmApply(t, db, fail)
	if got := mmScalar[float64](t, db, "SELECT hydration_next_at FROM node_mirror_message_links"); got != 1_800_000_060 {
		t.Errorf("second failure next = %v", got)
	}
	// A failed link stays failed when a page commits it pending again.
	mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}, hydration: "pending"}.op())
	if got := mmScalar[string](t, db, "SELECT hydration_state FROM node_mirror_message_links"); got != "failed" {
		t.Errorf("state = %q", got)
	}
	attachment := map[string]any{"partPath": "2.1", "filename": "a.txt", "mimeType": "text/plain", "byteCount": 3, "sha256": "abc", "data": []byte("abc")}
	complete := map[string]any{"kind": "CompleteMirrorHydration", "messageID": "m1", "scope": mmDefaultScope,
		"textBody": "Hello   there\n\nhttps://example.test/x", "htmlBody": "", "attachments": []any{attachment}}
	mmApply(t, db, complete)
	if got := mmScalar[string](t, db, "SELECT (SELECT body_text FROM message_bodies WHERE message_id = messages.id) || '|' || preview || '|' || COALESCE((SELECT body_html FROM message_bodies WHERE message_id = messages.id), 'NULL') FROM messages"); got != "Hello   there\n\nhttps://example.test/x|Hello there|NULL" {
		t.Errorf("bodies = %q", got)
	}
	if got := mmScalar[string](t, db, "SELECT part_path || ordinal || filename || byte_count || CAST(payload AS TEXT) FROM incoming_message_attachments"); got != "2.10a.txt3abc" {
		t.Errorf("attachment = %q", got)
	}
	if got := mmScalar[string](t, db, "SELECT hydration_state FROM node_mirror_message_links"); got != "complete" {
		t.Errorf("state = %q", got)
	}
	// A complete link is never marked failed.
	mmApply(t, db, fail)
	if got := mmScalar[string](t, db, "SELECT hydration_state FROM node_mirror_message_links"); got != "complete" {
		t.Errorf("state after fail = %q", got)
	}
	for _, bad := range []map[string]any{
		{"partPath": "01", "filename": "a", "byteCount": 1, "sha256": "x", "data": []byte("a")},
		{"partPath": "1.", "filename": "a", "byteCount": 1, "sha256": "x", "data": []byte("a")},
		{"partPath": "+1", "filename": "a", "byteCount": 1, "sha256": "x", "data": []byte("a")},
		{"partPath": "1", "filename": "", "byteCount": 1, "sha256": "x", "data": []byte("a")},
		{"partPath": "1", "filename": "a", "byteCount": 2, "sha256": "x", "data": []byte("a")},
	} {
		complete["attachments"] = []any{bad}
		mmRefused(t, db, complete, RefusalInvalidMirrorPayload)
	}
	complete["attachments"] = []any{attachment, attachment}
	mmRefused(t, db, complete, RefusalInvalidMirrorPayload)
	complete["attachments"] = []any{}
	complete["messageID"] = "unlinked"
	mmRefused(t, db, complete, RefusalMirrorScopeChanged)
}

func TestMirrorWithdrawSeenIntentShowsTheMirroredReadState(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmApply(t, db, mmCommit{message: mmMessage("m1"), nodeMessage: "n1",
		memberships: []map[string]any{mmMembership("Archive", 7, 2), mmMembership("inbox", 7, 1, "seen")}}.op())
	mmExec(t, db, "INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES ('m1', 0, 1)")
	mmExec(t, db, "UPDATE messages SET is_seen = 0")
	withdraw := map[string]any{"kind": "WithdrawSeenIntent", "messageID": "m1", "desiredSeen": true}
	if got := mmApply(t, db, withdraw); got["value"] != false {
		t.Errorf("newer change withdrawn: %v", got)
	}
	withdraw["desiredSeen"] = false
	if got := mmApply(t, db, withdraw); got["value"] != true {
		t.Errorf("withdraw = %v", got)
	}
	// INBOX (any case) first: its \seen wins over Archive's unread copy.
	if got := mmScalar[int](t, db, "SELECT is_seen FROM messages"); got != 1 {
		t.Error("read state not restored")
	}
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM message_seen_intents"); n != 0 {
		t.Error("intent kept")
	}
	// No copy at all: the opposite of what was wanted.
	mmExec(t, db, "DELETE FROM mailbox_messages")
	mmExec(t, db, "INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES ('m1', 1, 1)")
	withdraw["desiredSeen"] = true
	mmApply(t, db, withdraw)
	if got := mmScalar[int](t, db, "SELECT is_seen FROM messages"); got != 0 {
		t.Error("no copy: expected unread")
	}
}

func TestMirrorRemoveLegacyNodeHandleMailboxes(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmDirect(t, db, mmOther)
	mmExec(t, db, `INSERT INTO mailboxes (id, account_id, name, path) VALUES
		('mbx_acc-1_node_abc', ?, 'h', 'h'), ('mbx_acc-1_mirror_abc', ?, 'k', 'k'), ('mbxXacc-1_node_x', ?, 'l', 'l'),
		('mbx_acc-other_node_abc', ?, 'd', 'd')`, mmAccount, mmAccount, mmAccount, mmOther)
	mmApply(t, db, map[string]any{"kind": "RemoveLegacyNodeHandleMailboxes"})
	if got := mmScalar[string](t, db, "SELECT group_concat(id) FROM (SELECT id FROM mailboxes ORDER BY id)"); got != "mbxXacc-1_node_x,mbx_acc-1_mirror_abc,mbx_acc-other_node_abc" {
		t.Errorf("mailboxes = %q", got)
	}
}

func TestMirrorRecordPassSucceeded(t *testing.T) {
	db := mmOpen(t)
	mmApply(t, db, map[string]any{"kind": "RecordNodeMirrorPassSucceeded", "nodeID": strings.ToUpper(mmNode), "at": 5.0})
	mmApply(t, db, map[string]any{"kind": "RecordNodeMirrorPassSucceeded", "nodeID": mmNode, "at": 6.0})
	if got := mmScalar[string](t, db, "SELECT node_id || ':' || last_succeeded_at FROM node_mirror_pass_state"); got != mmNode+":6.0" {
		t.Errorf("pass state = %q", got)
	}
}

func TestMirrorUnreadCountsSaveAndClear(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	for i := int64(1); i <= 3; i++ {
		mmCommitOne(t, db, fmt.Sprintf("n%d", i), fmt.Sprintf("m%d", i), i)
	}
	save := map[string]any{"kind": "SaveNodeMirrorUnreadCounts", "scope": mmDefaultScope, "readAt": 10.0, "counts": []any{
		map[string]any{"mailboxPath": "INBOX", "unread": 400, "inbox": true},
		map[string]any{"mailboxPath": "inbox", "unread": 55, "inbox": false},
		map[string]any{"mailboxPath": "Work", "unread": 0, "inbox": false},
	}}
	if got := mmApply(t, db, save); got["value"] != true {
		t.Errorf("save = %v", got)
	}
	if got := mmScalar[string](t, db, "SELECT group_concat(path_key || ':' || mailbox_path || ':' || is_inbox || ':' || server_unread || ':' || local_unread) FROM (SELECT * FROM node_mirror_unread_counts ORDER BY path_key)"); got != "INBOX:INBOX:1:455:3,Work:Work:0:0:0" {
		t.Errorf("rows = %q", got)
	}
	if got := mmApply(t, db, save); got["value"] != false {
		t.Errorf("same counts again = %v", got)
	}
	shown, err := db.FolderUnreadCounts(context.Background(), mmAccount)
	if err != nil || shown["INBOX"] != 455 {
		t.Errorf("shown = %v, %v", shown, err)
	}
	bad := map[string]any{"kind": "SaveNodeMirrorUnreadCounts", "scope": mmDefaultScope, "readAt": 10.0,
		"counts": []any{map[string]any{"mailboxPath": "X", "unread": -1, "inbox": false}}}
	mmRefused(t, db, bad, RefusalInvalidMirrorPayload)
	bad["counts"] = []any{map[string]any{"mailboxPath": strings.Repeat("é", 1025), "unread": 1, "inbox": false}}
	mmRefused(t, db, bad, RefusalInvalidMirrorPayload)
	save["scope"] = mmScope(mmAccount, mmOtherNode, mmLogical)
	mmRefused(t, db, save, RefusalMirrorScopeChanged)

	clear := map[string]any{"kind": "ClearNodeMirrorUnreadCounts", "accountID": mmAccount}
	if got := mmApply(t, db, clear); got["value"] != true {
		t.Errorf("clear = %v", got)
	}
	if got := mmApply(t, db, clear); got["value"] != false {
		t.Errorf("clear again = %v", got)
	}
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM node_mirror_unread_counts"); n != 0 {
		t.Errorf("rows left = %d", n)
	}
}

func TestMirrorBulkJobHidesAndReleasesItsRows(t *testing.T) {
	db := mmOpen(t)
	for i, path := range []string{"INBOX", "Archive", "inbox"} {
		id := fmt.Sprintf("m%d", i)
		mmExec(t, db, `INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id) VALUES (?, 'a', 's', 'p', 'personal', ?)`, id, mmAccount)
		mmExec(t, db, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, ?, 7, ?, ?)`, mmAccount, path, i+1, id)
	}
	// A message with no membership falls back to its own mailbox_path.
	mmExec(t, db, `INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, mailbox_path) VALUES ('m9', 'a', 's', 'p', 'personal', ?, 'INBOX')`, mmAccount)
	job := map[string]any{"jobID": "job-1", "accountID": mmAccount, "mailboxPath": "Inbox", "payload": []byte("{}"), "dueAt": 100.0,
		"scheduled": false, "rows": []any{
			map[string]any{"messageID": "m2", "conversationKey": "c2"},
			map[string]any{"messageID": "m0", "conversationKey": "c0"},
			map[string]any{"messageID": "m1", "conversationKey": "c1"},
			map[string]any{"messageID": "m9", "conversationKey": "c9"},
			map[string]any{"messageID": "m0", "conversationKey": "dup"},
		}}
	mmApply(t, db, map[string]any{"kind": "HideForNodeBulkJob", "job": job})
	if got := mmScalar[string](t, db, "SELECT CAST(payload AS TEXT) || ':' || created_at || ':' || scheduled FROM node_bulk_jobs"); got != "{}:100.0:0" {
		t.Errorf("job = %q", got)
	}
	if _, err := mmTry(db, map[string]any{"kind": "HideForNodeBulkJob", "job": job}); err == nil {
		t.Error("a second job with the same ID was recorded")
	}
	mmApply(t, db, map[string]any{"kind": "MarkNodeBulkJobScheduled", "jobID": "job-1"})
	if got := mmScalar[int](t, db, "SELECT scheduled FROM node_bulk_jobs"); got != 1 {
		t.Error("not scheduled")
	}
	result := mmApply(t, db, map[string]any{"kind": "ReleaseNodeBulkJob", "jobID": "job-1"})
	rows, _ := json.Marshal(result["rows"])
	if string(rows) != `[{"conversationKey":"c2","messageID":"m2"},{"conversationKey":"c0","messageID":"m0"},{"conversationKey":"c9","messageID":"m9"}]` {
		t.Errorf("released rows = %s", rows)
	}
	if n := mmScalar[int](t, db, "SELECT COUNT(*) FROM node_bulk_hidden"); n != 0 {
		t.Errorf("hidden rows left = %d", n)
	}
	if got := mmApply(t, db, map[string]any{"kind": "ReleaseNodeBulkJob", "jobID": "job-1"}); fmt.Sprint(got["rows"]) != "[]" {
		t.Errorf("unknown job rows = %v", got["rows"])
	}
	if got := mmChangedIDs(t, db, ChangeMailbox); !reflect.DeepEqual(got, []string{"m0", "m1", "m2", "m9"}) {
		t.Errorf("changes = %v", got)
	}
}

func TestMirrorFoundationJSONArray(t *testing.T) {
	if got := foundationJSONArray(nil); got != "[]" {
		t.Errorf("nil = %q", got)
	}
	if got := foundationJSONArray([]string{"a/b", "é \x01\t<>&"}); got != `["a\/b","é`+" "+`\u0001\t<>&"]` {
		t.Errorf("escaped = %q", got)
	}
}

func TestMirrorOpsAreRegistered(t *testing.T) {
	want := []string{"ClearNodeMirrorUnreadCounts", "CommitMirroredMessage", "CompleteMirrorHydration", "FailMirrorHydration",
		"HideForNodeBulkJob", "MarkNodeBulkJobScheduled", "MarkNodeMirrorAccountsExcluded", "MarkNodeMirrorLinksListed",
		"RebindNodeMirrorAccount", "RecordDesiredSeen", "RecordNodeMirrorPassSucceeded", "ReleaseNodeBulkJob", "RemoveLegacyNodeHandleMailboxes",
		"RemoveMirroredMessage", "ResetNodeMirror", "SaveNodeMirrorAccountBootstrap", "SaveNodeMirrorCursor",
		"SaveNodeMirrorUnreadCounts", "ScheduleMirrorAuditRetry", "SeedNodeMirrorAccount", "SweepUnlistedMirroredMessages",
		"SyncMirroredMemberships", "WithdrawSeenIntent"}
	if got := OpKinds(FamilyMirror); !reflect.DeepEqual(got, want) {
		t.Errorf("kinds = %v", got)
	}
	// Strict decoding: an unknown member is an invalid op.
	db := mmOpen(t)
	_, err := mmTry(db, map[string]any{"kind": "ResetNodeMirror", "nodeID": mmNode, "extra": 1})
	var invalid *InvalidOpError
	if !errors.As(err, &invalid) {
		t.Errorf("unknown member: %v", err)
	}
}

// A mirrored message is in the device's search index, as a synced one is: the iPhone's search and Ask Mail find
// Sync Node mail by its subject, and a removal the Node reports marks the row deleted.
func TestMirrorCommitWritesTheSearchDocument(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	message := mmMessage("m1")
	message["subject"] = "Analytical engine notes"
	mmApply(t, db, mmCommit{message: message, nodeMessage: "n1",
		memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op())
	if got := mmScalar[string](t, db,
		"SELECT subject || '|' || account_id || '|' || is_inbox || '|' || is_deleted FROM mail_search_documents WHERE message_id = 'm1'"); got != "Analytical engine notes|"+mmAccount+"|1|0" {
		t.Errorf("search document = %q", got)
	}
	if n := mmScalar[int](t, db, `SELECT COUNT(*) FROM mail_search_fts WHERE mail_search_fts MATCH 'analytical engine'`); n != 1 {
		t.Errorf("full-text matches = %d", n)
	}
	remove := map[string]any{"kind": "RemoveMirroredMessage", "nodeMessageID": "n1", "scope": mmDefaultScope}
	if got := mmApply(t, db, remove); got["value"] != true {
		t.Fatalf("remove = %v", got)
	}
	if got := mmScalar[int](t, db, "SELECT is_deleted FROM mail_search_documents WHERE message_id = 'm1'"); got != 1 {
		t.Error("the removed message's search document isn't marked deleted")
	}
}
