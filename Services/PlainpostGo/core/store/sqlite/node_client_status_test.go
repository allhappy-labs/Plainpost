//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// P6-fb: node_client_status (schema 10) and the reachability supervisor's store calls.

const statusNode = "40000000-0000-4000-8000-000000000917"

// A file from before node_client_status (P6-fb, schema 10; the version below this one) opens as this version: the
// carry-over brings the sources over, the new table starts empty (the supervisor writes it on its first cycle).
// It names no version number, so a later schema batch renumbers nothing here.
func TestAFileWithoutNodeClientStatusOpensWithItEmpty(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	old := openStore(t, dir, store.Writer)
	mustExec(t, old.db, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc-0', 'direct', 3, 0)`)
	mustExec(t, old.db, `DROP TABLE node_client_status`)
	mustExec(t, old.db, fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion-1))
	_ = old.Close()

	db := openStore(t, dir, store.Writer)
	if !db.WasReset() {
		t.Fatal("an older file isn't reset")
	}
	if pending, err := db.CarryOverPending(); pending || err != nil {
		t.Fatalf("CarryOverPending = %v, %v", pending, err)
	}
	if v := pragma[int](t, db.db, "user_version"); v != SchemaVersion || SchemaVersion < 10 {
		t.Fatalf("user_version = %d (SchemaVersion %d)", v, SchemaVersion)
	}
	if n := count(t, db.db, `SELECT COUNT(*) FROM account_mail_sources WHERE account_id = 'acc-0' AND generation = 3`); n != 1 {
		t.Fatal("the source wasn't carried over")
	}
	rows, err := db.NodeClientStatus(context.Background())
	if err != nil || len(rows) != 0 {
		t.Fatalf("status %v, %v", rows, err)
	}
}

func TestWriteNodeClientStatusReplacesTheRowsAndReportsChanges(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	at := time.Date(2027, 1, 15, 8, 0, 0, 250_000_000, time.UTC)
	row := NodeClientStatusRow{NodeID: statusNode, State: NodeClientConnected, Since: at, NodeBackedAccountCount: 2,
		LastProbe: NodeProbeHealthy, LastProbeAt: at.Add(time.Second)}
	write := func(want bool, rows ...NodeClientStatusRow) {
		t.Helper()
		changed, err := db.WriteNodeClientStatus(ctx, rows)
		if err != nil || changed != want {
			t.Fatalf("changed %v, %v; want %v", changed, err, want)
		}
	}
	write(true, row)
	write(false, row) // the same row again changes nothing
	stored, err := db.NodeClientStatus(ctx)
	if err != nil || len(stored) != 1 || !stored[0].Since.Equal(at) || !stored[0].LastProbeAt.Equal(at.Add(time.Second)) ||
		stored[0].State != NodeClientConnected || stored[0].NodeBackedAccountCount != 2 || stored[0].LastProbe != NodeProbeHealthy {
		t.Fatalf("stored %+v, %v", stored, err)
	}
	other := row
	other.NodeID, other.State = "40000000-0000-4000-8000-000000000999", NodeClientConnectedDirectly
	row.State = NodeClientReconnectRequired
	write(true, row, other)
	if stored, _ := db.NodeClientStatus(ctx); len(stored) != 2 || stored[0].State != NodeClientReconnectRequired {
		t.Fatalf("stored %+v", stored)
	}
	// ENG-4: a wrong device clock is a state and a probe outcome of its own (schema 17).
	row.State, row.LastProbe = NodeClientClockWrong, NodeProbeClockWrong
	write(true, row, other)
	if stored, _ := db.NodeClientStatus(ctx); len(stored) != 2 || stored[0].State != NodeClientClockWrong || stored[0].LastProbe != NodeProbeClockWrong {
		t.Fatalf("stored %+v", stored)
	}
	write(true, other) // the first Node's row goes
	write(true)        // noNode: no rows
	write(false)
	for _, bad := range []NodeClientStatusRow{
		{NodeID: "40000000-0000-4000-8000-00000000ABCD", State: NodeClientConnected, NodeBackedAccountCount: 1, LastProbe: NodeProbeHealthy},
		{NodeID: statusNode, State: NodeClientConnected, NodeBackedAccountCount: 0, LastProbe: NodeProbeHealthy},
		{NodeID: statusNode, State: "noNode", NodeBackedAccountCount: 1, LastProbe: NodeProbeHealthy},
		{NodeID: statusNode, State: NodeClientConnected, NodeBackedAccountCount: 1, LastProbe: "fine"},
	} {
		if _, err := db.WriteNodeClientStatus(ctx, []NodeClientStatusRow{bad}); !errors.Is(err, ErrInvalidNodeClientStatus) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	if _, err := db.WriteNodeClientStatus(ctx, []NodeClientStatusRow{row, row}); !errors.Is(err, ErrInvalidNodeClientStatus) {
		t.Fatalf("a duplicate Node: %v", err)
	}
}

func joinNode(t *testing.T, db *DB, account string) store.MailSource {
	t.Helper()
	mode, node, logical, provider := "node", statusNode, "EREREREREREREREREREREREREREREREREREREREREREQ"[:43], "user@example.test"
	raw, _ := json.Marshal(struct {
		Kind string `json:"kind"`
		ReplaceMailSourceOp
	}{"ReplaceMailSource", ReplaceMailSourceOp{Source: AccountMailSource{AccountID: account, Kind: "node_backed", Mode: &mode,
		NodeID: &node, LogicalMailboxID: &logical, ProviderIdentity: &provider, Generation: 1}, ExpectedGeneration: 0}})
	if _, err := db.ApplyOps(context.Background(), FamilyJournal, []json.RawMessage{raw}, nil); err != nil {
		t.Fatal(err)
	}
	sources, err := db.MailSources(context.Background())
	if err != nil || len(sources) != 1 {
		t.Fatalf("%v %v", sources, err)
	}
	return sources[0]
}

func TestReplaceMailModeIsAGenerationCASWithTheHostFacts(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	source := joinNode(t, db, "acc-0")
	refusal := func(err error) Refusal {
		reason, _ := AsRefusal(err)
		return reason
	}
	if _, err := db.ReplaceMailMode(ctx, source, "fallback", MailModeFacts{DeliveryJobsUnresolved: true, JobsUnresolved: true}, nil); refusal(err) != RefusalOperationUnresolved {
		t.Fatalf("delivery job: %v", err)
	}
	if _, err := db.ReplaceMailMode(ctx, source, "fallback", MailModeFacts{DeletionPending: true}, nil); refusal(err) != RefusalGenerationConflict {
		t.Fatalf("deletion: %v", err)
	}
	end, err := db.ReplaceMailMode(ctx, source, "fallback", MailModeFacts{JobsUnresolved: true}, nil)
	if err != nil || end {
		t.Fatalf("fallback: %v %v", end, err)
	}
	if _, err := db.ReplaceMailMode(ctx, source, "node", MailModeFacts{}, nil); refusal(err) != RefusalGenerationConflict {
		t.Fatalf("a stale generation: %v", err)
	}
	sources, _ := db.MailSources(ctx)
	end, err = db.ReplaceMailMode(ctx, sources[0], "node", MailModeFacts{}, nil)
	if err != nil || !end {
		t.Fatalf("the return leaves direct sync: %v %v", end, err)
	}
	if _, err := db.ReplaceMailMode(ctx, store.MailSource{AccountID: "acc-1", Kind: "direct"}, "node", MailModeFacts{}, nil); refusal(err) != RefusalInvalidMailSource {
		t.Fatalf("a Direct source: %v", err)
	}
}

func TestNodeIntentsWaiting(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	insert := func(id, kind, route, state string) {
		t.Helper()
		var routeValue any
		if route != "" {
			routeValue = route
		}
		message, draft := any("msg"), any(nil)
		switch kind {
		case "send":
			message, draft = nil, "drf"
		case "credential_push":
			message = nil
		}
		if _, err := db.db.Exec(`INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at)
			VALUES (?, 'acc-0', ?, ?, ?, ?, ?, 0, 0)`, id, kind, routeValue, state, message, draft); err != nil {
			t.Fatal(err)
		}
	}
	want := func(settle, dispatch bool) {
		t.Helper()
		gotSettle, gotDispatch, err := db.NodeIntentsWaiting(ctx, "acc-0")
		if err != nil || gotSettle != settle || gotDispatch != dispatch {
			t.Fatalf("settle %v dispatch %v (%v), want %v %v", gotSettle, gotDispatch, err, settle, dispatch)
		}
	}
	want(false, false)
	insert("11111111-0000-4000-8000-000000000001", "mark_read", "direct", "confirmed")
	insert("11111111-0000-4000-8000-000000000002", "credential_push", "", "pending")
	want(false, false)
	insert("11111111-0000-4000-8000-000000000003", "send", "node", "uncertain")
	want(true, false)
	insert("11111111-0000-4000-8000-000000000004", "archive", "", "pending")
	want(true, true)
}

// #76: each Node's supervisor writes only its own row; an empty write deletes only that Node's.
func TestWriteNodeStatusOfLeavesTheOtherNodesRows(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	at := time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC)
	other := "40000000-0000-4000-8000-000000000918"
	rowA := NodeClientStatusRow{NodeID: statusNode, State: NodeClientConnected, Since: at, NodeBackedAccountCount: 1,
		LastProbe: NodeProbeHealthy, LastProbeAt: at}
	rowB := rowA
	rowB.NodeID, rowB.State = other, NodeClientConnectedDirectly
	for _, write := range []struct {
		node string
		row  NodeClientStatusRow
	}{{statusNode, rowA}, {other, rowB}} {
		if changed, err := db.WriteNodeStatusOf(ctx, write.node, []NodeClientStatusRow{write.row}); err != nil || !changed {
			t.Fatalf("write %s: %v %v", write.node, changed, err)
		}
	}
	rows, err := db.NodeClientStatus(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows %+v %v", rows, err)
	}
	if changed, err := db.WriteNodeStatusOf(ctx, statusNode, nil); err != nil || !changed {
		t.Fatalf("delete A: %v %v", changed, err)
	}
	if rows, err = db.NodeClientStatus(ctx); err != nil || len(rows) != 1 || rows[0].NodeID != other {
		t.Fatalf("after deleting A: %+v %v", rows, err)
	}
	if _, err := db.WriteNodeStatusOf(ctx, statusNode, []NodeClientStatusRow{rowB}); !errors.Is(err, ErrInvalidNodeClientStatus) {
		t.Fatalf("another Node's row under A's scope = %v", err)
	}
}
