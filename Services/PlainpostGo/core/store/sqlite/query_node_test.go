//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The Node reads (P6-q). What they answer over the Swift-captured fixture is ffi's TestNodeReadsMatchSwiftStoreThroughTheABI;
// here: node_client_status in NodeClientStatus's store calls (the Swift app DB has no such table, so the fixture
// can't hold it), and G6's "no full scan" over each read's statements.

func nodeSeededStore(t *testing.T) *DB {
	t.Helper()
	db := openStore(t, t.TempDir(), store.Writer)
	seed, err := os.ReadFile("testdata/query-fixture-node-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(context.Background(), func(tx *sql.Tx) error {
		return execAppScript(context.Background(), tx, string(seed))
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return db
}

// TestNodeClientStatusReadsThePersistedRowsAndTheAccounts: the status rows P6-fb's supervisor writes come back as
// written, and each Node-backed account carries its journal counts.
func TestNodeClientStatusReadsThePersistedRowsAndTheAccounts(t *testing.T) {
	db := nodeSeededStore(t)
	ctx := context.Background()
	since := time.Unix(1700000100, 250000000).UTC()
	if _, err := db.WriteNodeClientStatus(ctx, []NodeClientStatusRow{
		{NodeID: "node-1", State: NodeClientConnectedDirectly, Since: since, NodeBackedAccountCount: 2,
			LastProbe: NodeProbeTimedOut, LastProbeAt: since.Add(time.Minute)},
		{NodeID: "node-2", State: NodeClientConnected, Since: since, NodeBackedAccountCount: 1,
			LastProbe: NodeProbeHealthy, LastProbeAt: since},
	}); err != nil {
		t.Fatal(err)
	}
	nodes, err := db.NodeClientStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 || nodes[0].NodeID != "node-1" || nodes[0].State != NodeClientConnectedDirectly ||
		!nodes[0].Since.Equal(since) || nodes[1].LastProbe != NodeProbeHealthy {
		t.Fatalf("nodes = %+v", nodes)
	}
	accounts, err := db.NodeAccountStatuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []NodeAccountStatus{
		// acc-n1: waiting 01, 02, 04, 05, 14, 16, 17, 18; deferred 14; unreported 06, 07, 20 (08 was reported).
		{AccountID: "acc-n1", Mode: "node", NodeID: "node-1", Generation: 4, WaitingIntentCount: 8, DeferredIntentCount: 1, UnreportedSendOutcomeCount: 3},
		// acc-n2: waiting 10, 11, 19 (12 is a credential push); deferred 10, 11; unreported 09.
		{AccountID: "acc-n2", Mode: "fallback", NodeID: "node-1", Generation: 2, WaitingIntentCount: 3, DeferredIntentCount: 2, UnreportedSendOutcomeCount: 1},
		{AccountID: "acc-n3", Mode: "fallback", NodeID: "node-2", Generation: 0, WaitingIntentCount: 1, DeferredIntentCount: 1},
	}
	if len(accounts) != len(want) {
		t.Fatalf("accounts = %+v", accounts)
	}
	for i := range want {
		if accounts[i] != want[i] {
			t.Errorf("account %d = %+v, want %+v", i, accounts[i], want[i])
		}
	}
	passes, err := db.NodeMirrorPasses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// acc-d is Direct, but its leftover bootstrap row names node-1: nodeMirrorLastPassSucceededAt answered it too.
	if len(passes) != 3 || passes[0].AccountID != "acc-d" || passes[2].AccountID != "acc-n2" || passes[1].LastSucceededAt != 1700000000.5 {
		t.Fatalf("passes = %+v", passes)
	}
}

// TestNodeClientStatusDerivesTheDeviceStateFromTheAccounts (P6-q follow-up; P6-fb follow-up d): a missing or stale
// node_client_status row is unknown, never noNode; noNode is only "no Node-backed account".
func TestNodeClientStatusDerivesTheDeviceStateFromTheAccounts(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	fresh, stale := now.Add(-NodeClientStatusRefresh), now.Add(-NodeClientStatusStaleAfter-time.Second)
	row := func(node, state string, probeAt time.Time) NodeClientStatusRow {
		return NodeClientStatusRow{NodeID: node, State: state, Since: probeAt.Add(-time.Hour), NodeBackedAccountCount: 1,
			LastProbe: NodeProbeHealthy, LastProbeAt: probeAt}
	}
	account := func(id, node string) NodeAccountStatus {
		return NodeAccountStatus{AccountID: id, Mode: "node", NodeID: node}
	}
	type node struct {
		id, state string
		count     int
		hasRow    bool
	}
	for _, c := range []struct {
		name     string
		rows     []NodeClientStatusRow
		accounts []NodeAccountStatus
		state    string
		nodes    []node
	}{
		{"no account is noNode", nil, nil, NodeClientNoNode, nil},
		{"no account is noNode, whatever rows are left", []NodeClientStatusRow{row("node-1", NodeClientConnected, fresh)}, nil,
			NodeClientNoNode, nil},
		{"Node-backed accounts without rows are unknown, not noNode", nil,
			[]NodeAccountStatus{account("a", "node-1"), account("b", "node-1"), account("c", "node-2")}, NodeClientUnknown,
			[]node{{"node-1", NodeClientUnknown, 2, false}, {"node-2", NodeClientUnknown, 1, false}}},
		{"a fresh row is its state", []NodeClientStatusRow{row("node-1", NodeClientConnected, fresh)},
			[]NodeAccountStatus{account("a", "node-1")}, NodeClientConnected, []node{{"node-1", NodeClientConnected, 1, true}}},
		{"a fresh fallback row", []NodeClientStatusRow{row("node-1", NodeClientConnectedDirectly, now)},
			[]NodeAccountStatus{account("a", "node-1")}, NodeClientConnectedDirectly, []node{{"node-1", NodeClientConnectedDirectly, 1, true}}},
		{"a stale row is unknown", []NodeClientStatusRow{row("node-1", NodeClientConnected, stale)},
			[]NodeAccountStatus{account("a", "node-1")}, NodeClientUnknown, []node{{"node-1", NodeClientUnknown, 1, true}}},
		{"a row from the future (a clock change) is unknown", []NodeClientStatusRow{row("node-1", NodeClientConnected, now.Add(NodeClientStatusStaleAfter+time.Second))},
			[]NodeAccountStatus{account("a", "node-1")}, NodeClientUnknown, []node{{"node-1", NodeClientUnknown, 1, true}}},
		{"one Node without a row makes the device unknown", []NodeClientStatusRow{row("node-1", NodeClientConnected, fresh)},
			[]NodeAccountStatus{account("a", "node-1"), account("b", "node-2")}, NodeClientUnknown,
			[]node{{"node-1", NodeClientConnected, 1, true}, {"node-2", NodeClientUnknown, 1, false}}},
		{"reconnect outranks unknown and fallback", []NodeClientStatusRow{row("node-1", NodeClientReconnectRequired, fresh), row("node-3", NodeClientConnectedDirectly, fresh)},
			[]NodeAccountStatus{account("a", "node-1"), account("b", "node-2"), account("c", "node-3")}, NodeClientReconnectRequired,
			[]node{{"node-1", NodeClientReconnectRequired, 1, true}, {"node-2", NodeClientUnknown, 1, false}, {"node-3", NodeClientConnectedDirectly, 1, true}}},
		{"a wrong clock outranks reconnect (ENG-4)", []NodeClientStatusRow{row("node-1", NodeClientReconnectRequired, fresh), row("node-2", NodeClientClockWrong, fresh)},
			[]NodeAccountStatus{account("a", "node-1"), account("b", "node-2")}, NodeClientClockWrong,
			[]node{{"node-1", NodeClientReconnectRequired, 1, true}, {"node-2", NodeClientClockWrong, 1, true}}},
		{"a row no account names is left out", []NodeClientStatusRow{row("node-0", NodeClientReconnectRequired, fresh), row("node-1", NodeClientConnected, fresh)},
			[]NodeAccountStatus{account("a", "node-1")}, NodeClientConnected, []node{{"node-1", NodeClientConnected, 1, true}}},
	} {
		state, nodes := NodeClientDeviceStatus(c.rows, c.accounts, now)
		if state != c.state || len(nodes) != len(c.nodes) {
			t.Errorf("%s: state %q, nodes %+v; want %q, %d nodes", c.name, state, nodes, c.state, len(c.nodes))
			continue
		}
		for i, want := range c.nodes {
			got := nodes[i]
			if got.NodeID != want.id || got.State != want.state || got.NodeBackedAccountCount != want.count || (got.Row != nil) != want.hasRow {
				t.Errorf("%s: node %d = %+v, want %+v", c.name, i, got, want)
			}
		}
	}
}

// TestNodeClientStatusMirrorPassOfIsOneAccountsPass: mirrorPassOf answers NodeMirrorPasses' entry for one account.
func TestNodeClientStatusMirrorPassOfIsOneAccountsPass(t *testing.T) {
	db := nodeSeededStore(t)
	ctx := context.Background()
	all, err := db.NodeMirrorPasses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"acc-d", "acc-n1", "acc-n2", "acc-n3", "nope"} {
		got, err := db.NodeMirrorPassOf(ctx, account)
		if err != nil {
			t.Fatal(err)
		}
		var want []NodeMirrorPass
		for _, p := range all {
			if p.AccountID == account {
				want = append(want, p)
			}
		}
		if len(got) != len(want) || (len(got) == 1 && got[0] != want[0]) {
			t.Errorf("%s: %+v, want %+v", account, got, want)
		}
	}
}

// TestNodeReadsUseTheirIndexes is G6's "no full scan" (phase 6 plan): every statement of each Node read walks an
// index on the journal, the links, the hidden rows, the messages and the Node sends. Whole-table reads are named:
// node_bulk_jobs (pending is every unsettled job), send_requests (no index orders the payload's members),
// account_mail_sources and the mirror's bootstrap and pass tables (a row per account or Node), node_client_status
// (a row per Node).
func TestNodeReadsUseTheirIndexes(t *testing.T) {
	db := nodeSeededStore(t)
	ctx := context.Background()
	var statements []struct {
		query string
		args  []any
	}
	db.trace = func(query string, args []any) {
		statements = append(statements, struct {
			query string
			args  []any
		}{query, args})
	}
	reads := map[string]func() error{
		"NodeClientStatus": func() error {
			_, err := db.NodeClientStatus(ctx)
			if err == nil {
				_, err = db.NodeAccountStatuses(ctx)
			}
			if err == nil {
				_, err = db.NodeMirrorPasses(ctx)
			}
			return err
		},
		"NodeClientStatus mirrorPassOf": func() error { _, err := db.NodeMirrorPassOf(ctx, "acc-n2"); return err },
		"NodeMessageLinks nodeMessages": func() error {
			_, err := db.NodeMessageLinksByNode(ctx, "acc-n1", []string{"n-001", "n-002"})
			return err
		},
		"NodeMessageLinks messageIDs": func() error { _, err := db.NodeMessageLinksByMessage(ctx, []string{"m1", "m4"}); return err },
		"NodeMessageLinks page":       func() error { _, err := db.NodeMessageLinkPage(ctx, "acc-n1", "", 50); return err },
		"MailIntents operationIDs": func() error {
			_, err := db.MailIntentsByOperation(ctx, []string{"00000000-0000-4000-8000-000000000001"})
			return err
		},
		"MailIntents waitingForNode":     func() error { _, err := db.MailIntentsWaitingForNode(ctx, []string{"m1", "m2"}); return err },
		"MailIntents unreportedSends":    func() error { _, err := db.UnreportedSendOutcomes(ctx, 0, "", 50); return err },
		"MailIntents latestSendsOf":      func() error { _, err := db.LatestSendIntents(ctx, "acc-n1"); return err },
		"MailIntents sends":              func() error { _, err := db.SendIntentsIn(ctx, []string{"failed"}, 20); return err },
		"MailIntents deferredInFallback": func() error { _, err := db.DeferredInFallback(ctx); return err },
		"NodeBulkJobs pending":           func() error { _, err := db.PendingNodeBulkJobs(ctx); return err },
		"NodeBulkJobs stillInMailbox":    func() error { _, err := db.NodeBulkJobStillInMailbox(ctx, "job-1"); return err },
		"NodeSendIntents":                func() error { _, err := db.UnresolvedNodeSends(ctx, "acc-n1"); return err },
	}
	// The reads that may sort their whole result (TEMP B-TREE FOR ORDER BY or DISTINCT): each answers a whole,
	// user-scale set, never a page. Filled from the plans; a page read added here is a regression.
	sortingReads := map[string]bool{
		"MailIntents deferredInFallback": true, // the fallback accounts' deferred rows, newest first
		"MailIntents latestSendsOf":      true, // one account's sends, by created_at
		"NodeSendIntents":                true, // one account's unresolved Node sends
		"NodeBulkJobs pending":           true, // the unsettled jobs and their rows
		"NodeBulkJobs stillInMailbox":    true, // one job's rows still in its mailbox
	}
	wholeTables := []string{"node_bulk_jobs", "send_requests", "account_mail_sources", "node_mirror_account_bootstrap",
		"node_mirror_pass_state", "node_client_status"}
	for name, read := range reads {
		statements = statements[:0]
		if err := read(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(statements) == 0 {
			t.Fatalf("%s traced no statement", name)
		}
		for _, s := range statements {
			for _, step := range explain(t, db, s.query, s.args) {
				// A page or key lookup walks its index in order: no MULTI-INDEX OR and no whole-result sort. Only
				// the reads that answer a whole (user-scale) set may sort it; a sort of the last ORDER BY term
				// (the ties of an indexed first term) is fine anywhere.
				if strings.HasPrefix(step, "MULTI-INDEX OR") ||
					(strings.HasPrefix(step, "USE TEMP B-TREE") && !strings.Contains(step, "LAST TERM") && !strings.Contains(step, "RIGHT PART")) {
					if !sortingReads[name] {
						t.Errorf("%s: %q in the plan of:\n%s", name, step, s.query)
					}
					continue
				}
				if !strings.HasPrefix(step, "SCAN ") || strings.Contains(step, " USING ") {
					continue
				}
				table := strings.Fields(strings.TrimPrefix(step, "SCAN "))[0]
				allowed := false
				for _, whole := range wholeTables {
					allowed = allowed || table == whole
				}
				// The pending jobs' hidden rows: every row of every unsettled job, in rowid order.
				allowed = allowed || (name == "NodeBulkJobs pending" && table == "node_bulk_hidden")
				if !allowed {
					t.Errorf("%s: %q in the plan of:\n%s", name, step, s.query)
				}
			}
		}
	}
}
