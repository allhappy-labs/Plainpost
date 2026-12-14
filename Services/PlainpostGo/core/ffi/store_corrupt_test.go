package ffi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// STO-5: a response whose error says the store file is damaged answers store_corrupt, whatever code its request's
// mapping gave it, and the writer in this process stops writing; logged once per core. Other errors pass unchanged.
func TestADamagedStoreAnswersStoreCorrupt(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlite.Open(context.Background(), dir, store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var logged int
	c := &core{config: api.Config{DataDir: dir}, host: Host{Event: func([]byte) { logged++ }}}

	plain := errorResponse(api.CoreErrorCodeInternal, "core store: no such draft")
	if got := c.storeCorruptResponse(plain); got.Error.Code != api.CoreErrorCodeInternal {
		t.Fatalf("an ordinary error became %s", got.Error.Code)
	}
	if err := db.SetClientMetaValue(context.Background(), "client.x", "1"); err != nil {
		t.Fatalf("a write before any damage: %v", err)
	}

	for _, response := range []api.ResponseEnvelope{
		errorResponse(api.CoreErrorCodeInternal, "core store: read rows: database disk image is malformed"),
		errorResponse(api.CoreErrorCodeStoreUnavailable, store.ErrCorrupt.Error()+": writes stopped"),
		// FTS5's own wording in newer SQLite (macOS's), for a read of a damaged search index.
		errorResponse(api.CoreErrorCodeSearchFailed, `core store: search: fts5: corrupt structure record for table "mail_search_fts"`),
	} {
		got := c.storeCorruptResponse(response)
		if got.Ok || got.Error.Code != api.CoreErrorCodeStoreCorrupt || got.Error.Message != response.Error.Message {
			t.Fatalf("%q answered %+v", response.Error.Message, got.Error)
		}
	}
	if logged != 1 {
		t.Fatalf("logged %d times, want once", logged)
	}
	if err := db.SetClientMetaValue(context.Background(), "client.x", "2"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("a write after a read saw the damage: %v, want store.ErrCorrupt", err)
	}
}

// STO-9: the writer runs the maintenance pass on its own (here 10 ms after open): the search index gets its first
// optimize without anyone asking. Close (the test's cleanup) waits for a running pass and stops the loop.
func TestTheWriterRunsTheMaintenancePass(t *testing.T) {
	delay := storeMaintenanceDelay
	storeMaintenanceDelay = 10 * time.Millisecond
	t.Cleanup(func() { storeMaintenanceDelay = delay })
	writer, _ := openCore(t, nil, newRecorder().host())
	c := lookup(writer)
	deadline := time.Now().Add(10 * time.Second)
	for {
		release := c.useStore()
		db := c.sync.store
		var ok bool
		var err error
		if db != nil {
			_, ok, err = db.SearchOptimizedAt(context.Background())
		}
		release()
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the maintenance loop never ran a pass")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
