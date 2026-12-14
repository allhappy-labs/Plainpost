//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// TestNodeReadsMatchSwiftStoreThroughTheABI (P6-q): every request of the Swift-captured Node fixture
// (core/store/sqlite/testdata/query-fixture-node-expected.json, CoreNodeQueryFixtureTests' capture), through Call,
// on the writer that holds the rows and on a reader of its file, answers what Swift's reads answered, as a JSON value.
func TestNodeReadsMatchSwiftStoreThroughTheABI(t *testing.T) {
	text, err := os.ReadFile("../store/sqlite/testdata/query-fixture-node-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Requests []struct {
			Name    string          `json:"name"`
			Request json.RawMessage `json:"request"`
			Result  json.RawMessage `json:"result"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Requests) < 25 {
		t.Fatalf("the fixture has %d requests", len(fixture.Requests))
	}
	kinds := map[string]bool{}
	dir := t.TempDir()
	writer, _ := openCore(t, map[string]any{"dataDir": dir}, Host{})
	seed, err := os.ReadFile("../store/sqlite/testdata/query-fixture-node-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := lookup(writer).sync.store.ExecAppScript(context.Background(), string(seed)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	for _, c := range fixture.Requests {
		var request struct {
			Kind string `json:"kind"`
		}
		_ = json.Unmarshal(c.Request, &request)
		kinds[request.Kind] = true
		for role, handle := range map[string]int64{"writer": writer, "reader": reader} {
			result := readOK(t, handle, string(c.Request))
			got, _ := json.Marshal(result)
			var left, right any
			_ = json.Unmarshal(got, &left)
			_ = json.Unmarshal(c.Result, &right)
			if !jsonEqual(left, right) {
				t.Errorf("%s (%s) differs from Swift:\nswift: %s\ncore:  %s", c.Name, role, c.Result, got)
			}
		}
	}
	for _, kind := range []string{"NodeClientStatus", "NodeMessageLinks", "MailIntents", "NodeBulkJobs", "NodeSendIntents", "SendRequestIDs"} {
		if !kinds[kind] {
			t.Errorf("the fixture has no %s request", kind)
		}
	}
}

// TestNodeClientStatusThroughTheABIReadsRowsAgainstTheAccounts (P6-fb follow-up d): over the fixture's Node-backed
// accounts (node-1: acc-n1, acc-n2; node-2: acc-n3), on a writer and a reader: no rows is unknown (not noNode); a
// fresh row is its state with since; a stale row is unknown, keeping its last probe and dropping since.
func TestNodeClientStatusThroughTheABIReadsRowsAgainstTheAccounts(t *testing.T) {
	dir := t.TempDir()
	writer, _ := openCore(t, map[string]any{"dataDir": dir}, Host{})
	db := lookup(writer).sync.store
	seed, err := os.ReadFile("../store/sqlite/testdata/query-fixture-node-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ExecAppScript(context.Background(), string(seed)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	check := func(why, wantState string, wantNodes string) {
		t.Helper()
		for role, handle := range map[string]int64{"writer": writer, "reader": reader} {
			result := readOK(t, handle, `{"kind":"NodeClientStatus"}`).NodeClientStatusResult
			if result == nil || result.State == nil || string(*result.State) != wantState || len(result.Accounts) != 3 {
				t.Fatalf("%s (%s): %+v", why, role, result)
			}
			var nodes []string
			for _, n := range result.Nodes {
				nodes = append(nodes, fmt.Sprintf("%s:%s:%d:since=%v:probe=%v", n.NodeID, n.State, n.NodeBackedAccountCount,
					n.Since != nil, n.LastProbeAt != nil))
			}
			if got := strings.Join(nodes, " "); got != wantNodes {
				t.Errorf("%s (%s): nodes %s, want %s", why, role, got, wantNodes)
			}
		}
	}
	check("no rows", "unknown", "node-1:unknown:2:since=false:probe=false node-2:unknown:1:since=false:probe=false")
	now := time.Now().UTC()
	if _, err := db.WriteNodeClientStatus(context.Background(), []sqlite.NodeClientStatusRow{
		{NodeID: "node-1", State: sqlite.NodeClientConnected, Since: now.Add(-time.Hour), NodeBackedAccountCount: 2,
			LastProbe: sqlite.NodeProbeHealthy, LastProbeAt: now},
		{NodeID: "node-2", State: sqlite.NodeClientConnectedDirectly, Since: now.Add(-time.Hour), NodeBackedAccountCount: 1,
			LastProbe: sqlite.NodeProbeTimedOut, LastProbeAt: now.Add(-sqlite.NodeClientStatusStaleAfter - time.Minute)},
	}); err != nil {
		t.Fatal(err)
	}
	check("node-1 fresh, node-2 stale", "unknown", "node-1:connected:2:since=true:probe=true node-2:unknown:1:since=false:probe=true")
	if _, err := db.WriteNodeClientStatus(context.Background(), []sqlite.NodeClientStatusRow{
		{NodeID: "node-1", State: sqlite.NodeClientConnected, Since: now.Add(-time.Hour), NodeBackedAccountCount: 2,
			LastProbe: sqlite.NodeProbeHealthy, LastProbeAt: now},
		{NodeID: "node-2", State: sqlite.NodeClientConnectedDirectly, Since: now.Add(-time.Hour), NodeBackedAccountCount: 1,
			LastProbe: sqlite.NodeProbeTimedOut, LastProbeAt: now},
	}); err != nil {
		t.Fatal(err)
	}
	check("both fresh", "connectedDirectly", "node-1:connected:2:since=true:probe=true node-2:connectedDirectly:1:since=true:probe=true")
	if pass := readOK(t, reader, `{"kind":"NodeClientStatus","mirrorPassOf":"acc-n2"}`).NodeClientStatusResult; pass == nil ||
		pass.State != nil || pass.Nodes != nil || pass.Accounts != nil || len(pass.MirrorPasses) != 1 || pass.MirrorPasses[0].AccountID != "acc-n2" {
		t.Fatalf("mirrorPassOf: %+v", pass)
	}
}

// TestNodeReadsRefuseAnyButOneSelector: a request naming no selector or two is invalid_request.
func TestNodeReadsRefuseAnyButOneSelector(t *testing.T) {
	handle, _ := openCore(t, map[string]any{"dataDir": t.TempDir()}, Host{})
	for _, request := range []string{
		`{"kind":"NodeMessageLinks"}`,
		`{"kind":"NodeMessageLinks","messageIDs":["m"],"page":{"accountID":"a","after":"","limit":1}}`,
		`{"kind":"MailIntents"}`,
		`{"kind":"MailIntents","deferredInFallback":false}`,
		`{"kind":"MailIntents","operationIDs":[],"latestSendsOf":"a"}`,
		`{"kind":"NodeBulkJobs","pending":false}`,
		`{"kind":"NodeBulkJobs","pending":true,"stillInMailbox":"j"}`,
		`{"kind":"SendRequestIDs"}`,
		`{"kind":"SendRequestIDs","status":"approved","deliveryOperationID":"o"}`,
	} {
		response := decodeResponse(t, Call(handle, []byte(`{"request":`+request+`}`)))
		if response.Ok || response.Error == nil || response.Error.Code != "invalid_request" {
			t.Errorf("%s: %+v", request, response.Error)
		}
	}
}

// TestNodeReadPageJSONCost is G6 (phase 6 plan): each new read's 50-row answer through the ABI costs at most 2 ms of
// ABI and JSON over the store's own read (the median of interleaved runs), over 10,000 journal rows and links.
// TestNodeReadsUseTheirIndexes (core/store/sqlite) checks the plans.
func TestNodeReadPageJSONCost(t *testing.T) {
	if raceEnabled {
		t.Skip("timing is meaningless under -race")
	}
	handle, _ := openCore(t, map[string]any{"dataDir": t.TempDir()}, Host{})
	db := lookup(handle).sync.store
	const n = 10000
	seed := fmt.Sprintf(`
INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
VALUES ('acc', 'node_backed', 'node', 'node-1', '%s', 'imap:me', 1, 0);
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview, smart_category, sent_at)
SELECT 'm' || printf('%%05d', i), 't' || i, 'acc', 'x@example.com', 's', 'p', 'personal', i FROM n;
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state)
SELECT 'acc', 'n' || printf('%%05d', i), 'm' || printf('%%05d', i), 'complete' FROM n;
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, created_at, updated_at, idempotency_key)
SELECT printf('00000000-0000-4000-8000-%%012d', i), 'acc', 'mark_read', 'node',
       CASE WHEN i %% 2 = 0 THEN 'admitted' ELSE 'confirmed' END, 'm' || printf('%%05d', i), i, i,
       printf('10000000-0000-4000-8000-%%012d', i) FROM n;
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, draft_id, created_at, updated_at, idempotency_key)
SELECT printf('20000000-0000-4000-8000-%%012d', i), 'acc', 'send', 'node', 'failed', 'd' || i, %d + i, %d + i,
       printf('30000000-0000-4000-8000-%%012d', i) FROM n;
`, strings.Repeat("L", 43), n, n, n, n, n, n)
	if err := db.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ids := func(format string, from int) []string {
		out := make([]string, 50)
		for i := range out {
			out[i] = fmt.Sprintf(format, from+2*i)
		}
		return out
	}
	quoted := func(values []string) string {
		raw, _ := json.Marshal(values)
		return string(raw)
	}
	operations := ids("00000000-0000-4000-8000-%012d", 5000)
	messages := ids("m%05d", 5000)
	reads := []struct {
		name    string
		request string
		store   func(context.Context) (int, error)
	}{
		{"MailIntents operationIDs", `{"kind":"MailIntents","operationIDs":` + quoted(operations) + `}`,
			func(ctx context.Context) (int, error) {
				r, err := db.MailIntentsByOperation(ctx, operations)
				return len(r), err
			}},
		{"MailIntents waitingForNode", `{"kind":"MailIntents","waitingForNode":` + quoted(messages) + `}`,
			func(ctx context.Context) (int, error) {
				r, err := db.MailIntentsWaitingForNode(ctx, messages)
				return len(r), err
			}},
		{"MailIntents unreportedSends", `{"kind":"MailIntents","unreportedSends":{"after":0,"afterOperationID":"","limit":50}}`,
			func(ctx context.Context) (int, error) {
				r, err := db.UnreportedSendOutcomes(ctx, 0, "", 50)
				return len(r), err
			}},
		{"NodeMessageLinks messageIDs", `{"kind":"NodeMessageLinks","messageIDs":` + quoted(messages) + `}`,
			func(ctx context.Context) (int, error) {
				r, err := db.NodeMessageLinksByMessage(ctx, messages)
				return len(r), err
			}},
		{"NodeMessageLinks page", `{"kind":"NodeMessageLinks","page":{"accountID":"acc","after":"n05000","limit":50}}`,
			func(ctx context.Context) (int, error) {
				r, err := db.NodeMessageLinkPage(ctx, "acc", "n05000", 50)
				return len(r), err
			}},
	}
	median := func(samples []time.Duration) time.Duration {
		sorted := slices.Clone(samples)
		slices.Sort(sorted)
		return sorted[len(sorted)/2]
	}
	ctx := context.Background()
	for _, read := range reads {
		request := []byte(`{"request":` + read.request + `}`)
		calls := make([]time.Duration, 0, 100)
		stores := make([]time.Duration, 0, 100)
		for range 100 {
			start := time.Now()
			count, err := read.store(ctx)
			if err != nil || count != 50 {
				t.Fatalf("%s: %d rows, %v", read.name, count, err)
			}
			stores = append(stores, time.Since(start))
			start = time.Now()
			response := decodeResponse(t, Call(handle, request))
			calls = append(calls, time.Since(start))
			if !response.Ok {
				t.Fatalf("%s: %+v", read.name, response.Error)
			}
		}
		call, alone := median(calls), median(stores)
		t.Logf("G6 %s: through Call median %v, the store alone %v, ABI and JSON %v (budget 2 ms)", read.name, call, alone, call-alone)
		if call-alone > 2*time.Millisecond {
			t.Errorf("G6 %s: ABI and JSON cost %v (median), over 2 ms", read.name, call-alone)
		}
	}
}
