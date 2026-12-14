package ffi

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// R4: Reset Mail Storage on a running writer. The file is held aside, a new one (a new epoch) takes its place,
// StoreReset follows, the user content comes over at CarryOverHeld (R4-F4), and the core keeps working.
func TestResetStoreSwapsTheWritersFile(t *testing.T) {
	w := newAccountWorld(t, nil)
	before := w.ok(w.call(`{"kind":"ChangesSince","seq":0,"limit":10}`)).ChangesSinceResult
	draft := `{"id":"drf_keep","accountID":"acc_me","from":"me@example.com","to":["you@example.com"],"subject":"Keep","bodyPlain":"me","createdBy":"user","aiGenerated":false}`
	w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft + `}`))

	reset := w.ok(w.submit(`{"kind":"ResetStore"}`)).ResetStoreResult
	if reset == nil || reset.Epoch == "" || reset.Epoch == before.Epoch || !reset.CarryOverPending {
		t.Fatalf("ResetStore = %+v (epoch before %q)", reset, before.Epoch)
	}
	w.events.waitFor(t, "StoreReset", func(e api.EventEnvelope) bool { return e.Event.StoreReset != nil })
	after := w.ok(w.call(`{"kind":"ChangesSince","seq":0,"limit":10}`)).ChangesSinceResult
	if after.Epoch != reset.Epoch {
		t.Fatalf("ChangesSince epoch %q, ResetStore said %q", after.Epoch, reset.Epoch)
	}
	// The draft is held until CarryOverHeld (DeleteDraft refuses a draft the store doesn't have), then it is back.
	if response := w.call(`{"kind":"DeleteDraft","draftID":"drf_keep"}`); response.Ok {
		t.Fatal("the held draft is in the new file before CarryOverHeld")
	}
	carried := w.ok(w.submit(`{"kind":"CarryOverHeld"}`)).CarryOverHeldResult
	if carried == nil || carried.Carried != 1 || carried.CarryOverPending {
		t.Fatalf("CarryOverHeld = %+v", carried)
	}
	if again := w.ok(w.submit(`{"kind":"CarryOverHeld"}`)).CarryOverHeldResult; again.Carried != 0 || again.CarryOverPending {
		t.Fatalf("a second CarryOverHeld = %+v", again)
	}
	// The draft came back, and the store takes writes again.
	if response := w.call(`{"kind":"DeleteDraft","draftID":"drf_keep"}`); !response.Ok {
		t.Fatalf("DeleteDraft after the reset = %+v", response.Error)
	}
	w.ok(w.call(`{"kind":"Checkpoint","waitMs":1000}`))
}

// R4 go-core 9: a second writer on the same data directory fails Open with -4 (store unusable), not -3; a reader
// opens; Config.resetStore on the next writer starts a new file.
func TestASecondWriterFailsOpenAndResetStoreConfigStartsOver(t *testing.T) {
	first, dir := openCore(t, nil, Host{})
	raw, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": dir})
	if handle := Open(raw, Host{}); handle != OpenStoreUnusable {
		Close(handle)
		t.Fatalf("second writer Open = %d, want %d", handle, OpenStoreUnusable)
	}
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	epoch := decodeResponse(t, Call(reader, []byte(`{"request":{"kind":"ChangesSince","seq":0,"limit":1}}`))).Result.ChangesSinceResult.Epoch
	Close(first)

	events := newRecorder()
	raw, _ = json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": dir, "resetStore": true})
	handle := Open(raw, events.host())
	if handle <= 0 {
		t.Fatalf("Open with resetStore = %d", handle)
	}
	t.Cleanup(func() { Close(handle) })
	events.waitFor(t, "StoreReset", func(e api.EventEnvelope) bool { return e.Event.StoreReset != nil })
	again := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"ChangesSince","seq":0,"limit":1}}`))).Result.ChangesSinceResult.Epoch
	if again == "" || again == epoch {
		t.Fatalf("epoch after resetStore %q, before %q", again, epoch)
	}
	if asides, _ := sqlite.AsideFiles(filepath.Join(dir, store.FileName)); len(asides) != 0 {
		t.Fatalf("an empty store's aside file stayed: %v", asides)
	}
}

// R4 go-core 8: pp_core_lifecycle(suspending) returns at once, and the Checkpoint request is how a host waits.
func TestLifecycleReturnsAtOnce(t *testing.T) {
	w := newAccountWorld(t, nil)
	started := time.Now()
	Lifecycle(w.handle, LifecycleSuspending)
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("Lifecycle took %v", elapsed)
	}
	if result := w.ok(w.call(`{"kind":"Checkpoint","waitMs":1000}`)).CheckpointResult; result == nil || !result.Stopped {
		t.Fatalf("Checkpoint = %+v", result)
	}
	Lifecycle(w.handle, LifecycleForeground)
}

// ResetStore while other requests use the store: no race, no deadlock, and every request answers (ok, or closed
// or store_unavailable while the swap runs).
func TestResetStoreUnderConcurrentRequests(t *testing.T) {
	w := newAccountWorld(t, nil)
	stop := make(chan struct{})
	var workers sync.WaitGroup
	requests := []string{
		`{"kind":"MailSources"}`,
		`{"kind":"ChangesSince","seq":0,"limit":5}`,
		`{"kind":"SaveDraft","draft":{"id":"drf_race","accountID":"acc_me","from":"me@example.com","to":["you@example.com"],"subject":"S","bodyPlain":"b","createdBy":"user","aiGenerated":false}}`,
		`{"kind":"Checkpoint","waitMs":5}`,
		`{"kind":"TrimChanges","belowSeq":1}`,
	}
	for _, request := range requests {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				response := decodeResponse(t, Call(w.handle, []byte(`{"request":`+request+`}`)))
				if !response.Ok && response.Error.Code != api.CoreErrorCodeClosed && response.Error.Code != api.CoreErrorCodeStoreUnavailable &&
					response.Error.Code != api.CoreErrorCodeForbidden {
					t.Errorf("%s = %+v", request, response.Error)
					return
				}
			}
		}()
	}
	for range 3 {
		if response := w.submit(`{"kind":"ResetStore"}`); !response.Ok {
			t.Fatalf("ResetStore = %+v", response.Error)
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(stop)
	workers.Wait()
}

// CarryOverHeld is the writer's: a reader answers forbidden.
func TestCarryOverHeldNeedsTheWriter(t *testing.T) {
	_, dir := openCore(t, nil, Host{})
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	response := decodeResponse(t, callSubmitted(reader, []byte(`{"request":{"kind":"CarryOverHeld"}}`)))
	if response.Ok || response.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("reader CarryOverHeld = %+v", response)
	}
}
