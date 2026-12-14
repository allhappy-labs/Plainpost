package calendarsqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

var nodeT0 = time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)

func TestNodeWindowCacheKeepsOrderAndTheNewestWindows(t *testing.T) {
	d, _ := openTestWriter(t, Options{})
	a := testAccount.String()
	if _, ok, err := d.NodeWindow(bg, a, "w0"); ok || err != nil {
		t.Fatalf("empty cache: %v %v", ok, err)
	}
	for i := 0; i < MaxNodeWindows+2; i++ {
		w := NodeWindow{Key: fmt.Sprintf("w%d", i), FetchedAt: nodeT0.Add(time.Duration(i) * time.Minute), RefreshedAt: "2026-11-12T09:00:00Z",
			Coverage: "complete", Failures: []byte(`{}`), Events: []NodeEvent{{ID: "b", Body: []byte(`{"id":"b"}`)}, {ID: "a", Body: []byte(`{"id":"a"}`)}}}
		if err := d.PutNodeWindow(bg, a, w); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := d.NodeWindowKeys(bg, a)
	if err != nil || len(keys) != MaxNodeWindows || keys[0] != fmt.Sprintf("w%d", MaxNodeWindows+1) {
		t.Fatalf("keys %v %v", keys, err)
	}
	if _, ok, _ := d.NodeWindow(bg, a, "w0"); ok {
		t.Fatal("the oldest window is kept")
	}
	w, ok, err := d.NodeWindow(bg, a, "w5")
	if !ok || err != nil || len(w.Events) != 2 || w.Events[0].ID != "b" || w.Coverage != "complete" || !w.FetchedAt.Equal(nodeT0.Add(5*time.Minute)) {
		t.Fatalf("window %+v %v %v", w, ok, err)
	}
	// Replacing a window replaces its events.
	if err := d.PutNodeWindow(bg, a, NodeWindow{Key: "w5", FetchedAt: nodeT0.Add(time.Hour), Failures: []byte(`{}`), Events: []NodeEvent{{ID: "c", Body: []byte(`{"id":"c"}`)}}}); err != nil {
		t.Fatal(err)
	}
	if w, _, _ := d.NodeWindow(bg, a, "w5"); len(w.Events) != 1 || w.Events[0].ID != "c" {
		t.Fatalf("replaced %+v", w)
	}
	// An event read alone and the newest copy win.
	if err := d.PutNodeEvent(bg, a, NodeEvent{ID: "a", Body: []byte(`{"id":"a","alone":true}`)}, nodeT0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	body, at, ok, err := d.NodeEvent(bg, a, "a")
	if !ok || err != nil || !strings.Contains(string(body), "alone") || !at.Equal(nodeT0.Add(2*time.Hour)) {
		t.Fatalf("event %s %v %v %v", body, at, ok, err)
	}
	if _, _, ok, _ := d.NodeEvent(bg, otherAcct.String(), "a"); ok {
		t.Fatal("another account's event")
	}
}

func TestNodeStateAndInvitations(t *testing.T) {
	d, _ := openTestWriter(t, Options{})
	a := testAccount.String()
	if err := d.PutNodeConnections(bg, a, []byte(`[]`), nodeT0); err != nil {
		t.Fatal(err)
	}
	if err := d.PutNodeCapabilities(bg, a, []byte(`{"enabled":true}`), nodeT0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	s, ok, err := d.NodeState(bg, a)
	if !ok || err != nil || string(s.Connections) != `[]` || string(s.Capabilities) != `{"enabled":true}` || !s.ConnectionsAt.Equal(nodeT0) {
		t.Fatalf("state %+v %v %v", s, ok, err)
	}
	if err := d.PutNodeInvitations(bg, a, map[string][]byte{"m1": []byte(`[{"id":"i"}]`), "m2": []byte(`[]`)}, nodeT0); err != nil {
		t.Fatal(err)
	}
	got, err := d.NodeInvitations(bg, a, []string{"m1", "m2", "m3"})
	if err != nil || len(got) != 2 || string(got["m2"].Body) != `[]` {
		t.Fatalf("invitations %v %v", got, err)
	}
	if err := d.ForgetNodeInvitations(bg, a); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.NodeInvitations(bg, a, []string{"m1"}); len(got) != 0 {
		t.Fatalf("forgotten %v", got)
	}
}

func TestNodeIntentLedger(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	a := testAccount.String()
	intent := NodeIntent{Account: a, OperationID: "op-1", Kind: "create", Command: []byte(`{}`), State: "following", CreatedAt: nodeT0, UpdatedAt: nodeT0, NextCheck: nodeT0.Add(time.Second)}
	if _, existed, err := d.AddNodeIntent(bg, intent); existed || err != nil {
		t.Fatalf("add %v %v", existed, err)
	}
	again := intent
	again.Kind = "response"
	if row, existed, err := d.AddNodeIntent(bg, again); !existed || err != nil || row.Kind != "create" {
		t.Fatalf("a repeat is the row there: %+v %v %v", row, existed, err)
	}
	if due, err := d.DueNodeIntents(bg, nodeT0, 10); len(due) != 0 || err != nil {
		t.Fatalf("not due yet %v %v", due, err)
	}
	due, err := d.DueNodeIntents(bg, nodeT0.Add(time.Second), 10)
	if len(due) != 1 || err != nil || due[0].OperationID != "op-1" {
		t.Fatalf("due %v %v", due, err)
	}
	next, ok, err := d.NextNodeIntentCheck(bg)
	if !ok || err != nil || !next.Equal(nodeT0.Add(time.Second)) {
		t.Fatalf("next %v %v %v", next, ok, err)
	}
	settled := due[0]
	settled.State, settled.Receipt, settled.NextCheck, settled.Checks, settled.UpdatedAt = "settled", []byte(`{"calendar":"confirmed"}`), time.Time{}, 1, nodeT0.Add(time.Minute)
	if err := d.UpdateNodeIntent(bg, settled); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := d.NextNodeIntentCheck(bg); ok {
		t.Fatal("a settled intent is still scheduled")
	}
	rows, err := d.NodeIntents(bg, a, []string{"op-1", "op-2"})
	if err != nil || len(rows) != 1 || rows["op-1"].State != "settled" || string(rows["op-1"].Receipt) != `{"calendar":"confirmed"}` {
		t.Fatalf("rows %+v %v", rows, err)
	}
	// The ledger is durable: a cache bump and a reset keep it; the window cache goes with the cache.
	if err := d.PutNodeWindow(bg, a, NodeWindow{Key: "w", FetchedAt: nodeT0, Failures: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.ExecContext(bg, `UPDATE calendar_store_meta SET value='1' WHERE key='cache_version'`); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := d.NodeWindow(bg, a, "w"); ok || !d.WasReset() {
		t.Fatal("the window cache outlived a cache bump")
	}
	if rows, _ := d.NodeIntents(bg, a, []string{"op-1"}); len(rows) != 1 {
		t.Fatal("a cache bump dropped the ledger")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = OpenWriterReset(bg, dir, Options{Epoch: "epoch-2"})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if rows, _ := d.NodeIntents(bg, a, []string{"op-1"}); len(rows) != 1 || rows["op-1"].State != "settled" {
		t.Fatalf("a reset dropped the ledger: %v", rows)
	}
	// Trimming drops what isn't followed any more; RemoveAccount erases the account's rows.
	if n, err := d.TrimNodeIntents(bg, nodeT0); n != 0 || err != nil {
		t.Fatalf("trim before %d %v", n, err)
	}
	if n, err := d.TrimNodeIntents(bg, nodeT0.Add(time.Hour)); n != 1 || err != nil {
		t.Fatalf("trim %d %v", n, err)
	}
	if _, _, err := d.AddNodeIntent(bg, intent); err != nil {
		t.Fatal(err)
	}
	if err := d.PutNodeConnections(bg, a, []byte(`[]`), nodeT0); err != nil {
		t.Fatal(err)
	}
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	if rows, _ := d.NodeIntents(bg, a, []string{"op-1"}); len(rows) != 0 {
		t.Fatal("RemoveAccount kept the ledger")
	}
	if _, ok, _ := d.NodeState(bg, a); ok {
		t.Fatal("RemoveAccount kept the cache")
	}
}

func TestNodeCacheReaderReadsAndRefusesWrites(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	a := testAccount.String()
	if err := d.PutNodeConnections(bg, a, []byte(`[]`), nodeT0); err != nil {
		t.Fatal(err)
	}
	r, err := Open(bg, dir, store.Reader, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if s, ok, err := r.NodeState(bg, a); !ok || err != nil || string(s.Connections) != `[]` {
		t.Fatalf("reader %+v %v %v", s, ok, err)
	}
	if err := r.PutNodeConnections(bg, a, nil, nodeT0); err != errReadOnly {
		t.Fatalf("reader write: %v", err)
	}
}

func TestNodeCacheQueryPlansUseIndexes(t *testing.T) {
	d, _ := openTestWriter(t, Options{})
	a := testAccount.String()
	for name, q := range map[string]struct {
		query string
		args  []any
		want  string
	}{
		"window":        {nodeWindowQuery, []any{a, "w"}, "PRIMARY KEY"},
		"window events": {nodeWindowEventsQuery, []any{a, "w"}, "calendar_node_events_order"},
		"event":         {nodeEventQuery, []any{a, "e"}, "calendar_node_events_id"},
		"invitations":   {nodeInvitationsQuery(2), []any{a, "m1", "m2"}, "PRIMARY KEY"},
		"intents":       {nodeIntentsQuery(2), []any{"o1", "o2"}, "calendar_node_intents_operation"},
		"due intents":   {dueNodeIntentsQuery, []any{int64(0), 10}, "calendar_node_intents_due"},
		"next intent":   {nextNodeIntentQuery, nil, "calendar_node_intents_due"},
	} {
		plan := queryPlan(t, d.db, q.query, q.args...)
		joined := strings.Join(plan, "\n")
		for _, line := range plan {
			if strings.HasPrefix(line, "SCAN ") && !strings.Contains(line, "USING") {
				t.Errorf("%s scans: %q", name, joined)
			}
		}
		if !strings.Contains(joined, q.want) {
			t.Errorf("%s doesn't use %s: %q", name, q.want, joined)
		}
	}
}

// An operation is the Node's: it is read under any account (the requested account's row first), found by
// AddNodeIntent under any account, and MoveNodeIntents hands an account's rows to another in one go, keeping the
// receiving account's row when both recorded the operation.
func TestNodeIntentsAreTheNodesOperations(t *testing.T) {
	d, _ := openTestWriter(t, Options{NodeScope: func(context.Context, string) (string, error) { return "node-1", nil }})
	a, b := testAccount.String(), "22222222-2222-4222-8222-222222222222"
	add := func(account, op string, at time.Time) {
		t.Helper()
		if _, existed, err := d.AddNodeIntent(bg, NodeIntent{Account: account, OperationID: op, Kind: "create", Command: []byte(`{}`),
			State: "following", CreatedAt: at, UpdatedAt: at}); err != nil || existed {
			t.Fatalf("add %s %s: existed %v %v", account, op, existed, err)
		}
	}
	add(a, "op-1", nodeT0)
	add(a, "op-shared", nodeT0)
	rows, err := d.NodeIntents(bg, b, []string{"op-1", "op-shared", "op-none"})
	if err != nil || len(rows) != 2 || rows["op-1"].Account != a {
		t.Fatalf("through another account: %+v %v", rows, err)
	}
	if held, existed, err := d.AddNodeIntent(bg, NodeIntent{Account: b, OperationID: "op-1", Kind: "create", Command: []byte(`{}`),
		State: "following", CreatedAt: nodeT0, UpdatedAt: nodeT0}); err != nil || !existed || held.Account != a {
		t.Fatalf("a repeat through another account: %+v %v %v", held, existed, err)
	}
	// Two rows of one operation (recorded before the ledger read by operation): the requested account's wins.
	if _, err := d.db.ExecContext(bg, `INSERT INTO calendar_node_intents(account_id,operation_id,kind,command,state,created_at,updated_at)
 VALUES(?,?,?,?,?,?,?)`, b, "op-shared", "create", []byte(`{}`), "settled", nanos(nodeT0), nanos(nodeT0)); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{a, b} {
		if rows, err := d.NodeIntents(bg, account, []string{"op-shared"}); err != nil || rows["op-shared"].Account != account {
			t.Fatalf("through %s: %+v %v", account, rows, err)
		}
	}
	moved, err := d.MoveNodeIntents(bg, a, b)
	if err != nil || len(moved) != 1 || moved[0] != "op-1" {
		t.Fatalf("moved %v %v", moved, err)
	}
	rows, err = d.NodeIntents(bg, a, []string{"op-1", "op-shared"})
	if err != nil || rows["op-1"].Account != b || rows["op-shared"].Account != b || rows["op-shared"].State != "settled" {
		t.Fatalf("after the move: %+v %v", rows, err)
	}
}

func TestNodeIntentScopeIsolation(t *testing.T) {
	scopes := map[string]string{"a": "node-1", "b": "node-1", "c": "node-2"}
	d, _ := openTestWriter(t, Options{NodeScope: func(_ context.Context, a string) (string, error) { return scopes[a], nil }})
	intent := NodeIntent{Account: "a", OperationID: "op", Kind: "create", Command: []byte(`{}`), State: "following", CreatedAt: nodeT0, UpdatedAt: nodeT0}
	if _, _, err := d.AddNodeIntent(bg, intent); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"c", "direct"} {
		rows, err := d.NodeIntents(bg, account, []string{"op"})
		if err != nil || len(rows) != 0 {
			t.Fatalf("%s read another Node's intent: %v %v", account, rows, err)
		}
		if moved, err := d.MoveNodeIntents(bg, "a", account); err != nil || len(moved) != 0 {
			t.Fatalf("cross-Node move: %v %v", moved, err)
		}
	}
	intent.Account = "c"
	if _, known, err := d.AddNodeIntent(bg, intent); err != nil || known {
		t.Fatalf("another Node's ID suppressed admission: %v %v", known, err)
	}
	delete(scopes, "a") // crash after source deletion; ownership must remain durable
	if rows, err := d.NodeIntents(bg, "b", []string{"op"}); err != nil || rows["op"].Account != "a" {
		t.Fatalf("same-Node recovery: %v %v", rows, err)
	}
	if moved, err := d.MoveNodeIntents(bg, "a", "b"); err != nil || len(moved) != 1 {
		t.Fatalf("handover: %v %v", moved, err)
	}
	intent.Account = "b"
	if _, known, err := d.AddNodeIntent(bg, intent); err != nil || !known {
		t.Fatalf("re-handover: %v %v", known, err)
	}
	if rows, err := d.NodeIntents(bg, "c", []string{"op"}); err != nil || rows["op"].Account != "c" {
		t.Fatalf("other Node changed: %v %v", rows, err)
	}
}

func TestNodeIntentMigrationFromV4(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	intent := NodeIntent{Account: testAccount.String(), OperationID: "legacy", Kind: "create", Command: []byte(`{}`), State: "following", CreatedAt: nodeT0, UpdatedAt: nodeT0}
	if _, _, err := d.AddNodeIntent(bg, intent); err != nil {
		t.Fatal(err)
	}
	// Reconstruct the actual v4 layout: no operation index and no ownership column.
	for _, query := range []string{`DROP INDEX calendar_node_intents_operation`, `DROP TABLE calendar_node_intent_scopes`, `UPDATE calendar_store_meta SET value='4' WHERE key='ops_version'`} {
		if _, err := d.db.ExecContext(bg, query); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		var err error
		d, err = Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
		if err != nil {
			t.Fatal(err)
		}
		if d.WasReset() {
			t.Fatal("additive migration reset the store")
		}
		rows, err := d.NodeIntents(bg, intent.Account, []string{"legacy"})
		if err != nil || rows["legacy"].State != "following" {
			t.Fatalf("lost durable row: %v %v", rows, err)
		}
		if plan := strings.Join(queryPlan(t, d.db, nodeIntentsQuery(1), "legacy"), " "); !strings.Contains(plan, "calendar_node_intents_operation") {
			t.Fatal(plan)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNodeIntentHandoverRollsBackWithAccountErase(t *testing.T) {
	a := testAccount.String()
	const b = "22222222-2222-4222-8222-222222222222"
	d, _ := openTestWriter(t, Options{
		NodeScope:      func(context.Context, string) (string, error) { return "node-1", nil },
		NodeIntentHeir: func(context.Context, string) (string, error) { return b, nil },
	})
	if _, _, err := d.AddNodeIntent(bg, NodeIntent{Account: a, OperationID: "op", Kind: "create", Command: []byte(`{}`), State: "following", CreatedAt: nodeT0, UpdatedAt: nodeT0}); err != nil {
		t.Fatal(err)
	}
	if err := d.PutNodeConnections(bg, a, []byte(`[]`), nodeT0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.ExecContext(bg, `CREATE TRIGGER fail_erase BEFORE DELETE ON calendar_node_state BEGIN SELECT RAISE(ABORT,'injected erase failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := d.EraseAccount(bg, testAccount, "device-a"); err == nil {
		t.Fatal("erase unexpectedly succeeded")
	}
	rows, err := d.NodeIntents(bg, b, []string{"op"})
	if err != nil || rows["op"].Account != a {
		t.Fatalf("handover escaped rollback: %v %v", rows, err)
	}
	if _, err := d.db.ExecContext(bg, `DROP TRIGGER fail_erase`); err != nil {
		t.Fatal(err)
	}
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	rows, err = d.NodeIntents(bg, b, []string{"op"})
	if err != nil || rows["op"].Account != b {
		t.Fatalf("handover lost at erase: %v %v", rows, err)
	}
}

func TestAbandonedNodeIntentSurvivesTrimAndReopen(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	a := testAccount.String()
	intent := NodeIntent{Account: a, OperationID: "abandoned", Kind: "create", State: "abandoned", Command: []byte(`{"private":"guest"}`), CreatedAt: nodeT0, UpdatedAt: nodeT0}
	if _, _, err := d.AddNodeIntent(bg, intent); err != nil {
		t.Fatal(err)
	}
	if _, err := d.TrimNodeIntents(bg, nodeT0.Add(31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	row, existed, err := d.AddNodeIntent(bg, intent)
	if err != nil || !existed || row.State != "abandoned" {
		t.Fatalf("lost give-up tombstone: %+v %v %v", row, existed, err)
	}
	if string(row.Command) != "{}" {
		t.Fatalf("private command retained: %s", row.Command)
	}
}
