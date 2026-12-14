package ffi

import (
	"encoding/json"
	"os"
	"strconv"
	"testing"
)

// storeCloseRaceRounds is how many rounds TestReopenWithResetAfterResetStoreAndClose runs
// (PLAINPOST_CLOSE_RACE_ITERATIONS overrides it, to measure a rate).
func storeCloseRaceRounds() int {
	if n, err := strconv.Atoi(os.Getenv("PLAINPOST_CLOSE_RACE_ITERATIONS")); err == nil && n > 0 {
		return n
	}
	return 30
}

// The store-close race (P7-a1 review): ResetStore, Close, then a writer opening with Config.resetStore on the same
// directory. Close cancelled a write still running on the core's context (the reset's work), and database/sql
// closed that connection on its own goroutine after the store's Close returned; the reopen moved the file and its
// -wal/-shm aside under it, and its late close deleted the new file's sidecars, so the first read failed with
// "disk I/O error". The store's Close now waits for every connection.
func TestReopenWithResetAfterResetStoreAndClose(t *testing.T) {
	dir := t.TempDir()
	open := func(reset bool) int64 {
		raw, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": dir, "resetStore": reset})
		handle := Open(raw, Host{})
		if handle <= 0 {
			t.Fatalf("Open(resetStore %v) = %d", reset, handle)
		}
		return handle
	}
	rounds, failures := storeCloseRaceRounds(), 0
	handle := open(false)
	for i := 0; i < rounds; i++ {
		if response := decodeResponse(t, callSubmitted(handle, []byte(`{"request":{"kind":"ResetStore"}}`))); !response.Ok {
			t.Fatalf("round %d: ResetStore %+v", i, response.Error)
		}
		Close(handle)
		handle = open(true)
		if response := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"ChangesSince","seq":0,"limit":1}}`))); !response.Ok {
			failures++
			t.Logf("round %d: the first read after the reopen: %+v", i, response.Error)
		}
	}
	Close(handle)
	t.Logf("%d of %d reopened cores failed their first read", failures, rounds)
	if failures > 0 {
		t.Fatalf("%d of %d reopened cores failed their first read (a store connection outlived Close)", failures, rounds)
	}
}
