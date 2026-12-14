//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// TestSyncStateReadsMatchSwiftStoreThroughTheABI answers every rows case of the sync-state fixture
// (CoreSyncStateQueryFixtureTests' dump of the Swift store's statements) through Call, on a reader core.
func TestSyncStateReadsMatchSwiftStoreThroughTheABI(t *testing.T) {
	text, err := os.ReadFile("../store/sqlite/testdata/query-fixture-sync-state-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name       string          `json:"name"`
			Kind       string          `json:"kind"`
			Op         string          `json:"op"`
			AccountID  string          `json:"accountID"`
			AccountIDs []string        `json:"accountIDs"`
			Result     json.RawMessage `json:"result"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	writer, dir := openCore(t, nil, Host{})
	seed, err := os.ReadFile("../store/sqlite/testdata/query-fixture-sync-state-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := lookup(writer).sync.store.ExecAppScript(context.Background(), string(seed)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	ran := 0
	for _, c := range fixture.Cases {
		if c.Kind != "rows" {
			continue
		}
		var request api.Request
		var answer func(api.Result) any
		switch c.Op {
		case "syncPreferences":
			request.SyncPreferences = &api.SyncPreferences{AccountID: c.AccountID}
			answer = func(r api.Result) any { return r.SyncPreferencesResult }
		case "syncStatus":
			request.SyncStatus = &api.SyncStatus{AccountIDs: nonNil(c.AccountIDs)}
			answer = func(r api.Result) any { return r.SyncStatusResult.Accounts }
		default:
			t.Fatalf("%s: unknown op %q", c.Name, c.Op)
		}
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		for _, handle := range []int64{writer, reader} {
			got, _ := json.Marshal(answer(readOK(t, handle, string(body))))
			var left, right any
			_ = json.Unmarshal(got, &left)
			_ = json.Unmarshal(c.Result, &right)
			if op, ok := left.(map[string]any); ok {
				delete(op, "kind")
			}
			// The Node mirror progress fields (P6-f) are not in the Swift capture: Swift read them with its own
			// statements (nodeMirrorAccountBootstrap, nodeMirrorListedCount). TestSyncStatusReadsTheNodeMirrorProgress
			// pins them.
			if accounts, ok := left.([]any); ok {
				for _, account := range accounts {
					if fields, ok := account.(map[string]any); ok {
						delete(fields, "mirrorBootstrapComplete")
						delete(fields, "mirrorBootstrapEverComplete")
						delete(fields, "mirrorListedCount")
					}
				}
			}
			if !jsonEqual(left, right) {
				t.Errorf("%s differs from Swift:\nswift: %s\ncore:  %s", c.Name, c.Result, got)
			}
		}
		ran++
	}
	if ran < 11 {
		t.Fatalf("ran %d cases", ran)
	}
}
