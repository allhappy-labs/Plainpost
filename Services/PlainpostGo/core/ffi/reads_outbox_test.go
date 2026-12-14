//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"os"
	"testing"
)

// TestOutboxReadsMatchSwiftStoreThroughTheABI: every request of the Swift-captured outbox fixture
// (core/store/sqlite/testdata/query-fixture-outbox-expected.json) through Call, on the writer that holds the rows and
// on a reader of its file, answers what Swift's SQL answered, as a JSON value.
func TestOutboxReadsMatchSwiftStoreThroughTheABI(t *testing.T) {
	text, err := os.ReadFile("../store/sqlite/testdata/query-fixture-outbox-expected.json")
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
	if len(fixture.Requests) < 30 {
		t.Fatalf("the fixture has %d requests", len(fixture.Requests))
	}
	dir := t.TempDir()
	writer, _ := openCore(t, map[string]any{"dataDir": dir}, Host{})
	seed, err := os.ReadFile("../store/sqlite/testdata/query-fixture-outbox-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := lookup(writer).sync.store.ExecAppScript(context.Background(), string(seed)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	for _, c := range fixture.Requests {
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
}
