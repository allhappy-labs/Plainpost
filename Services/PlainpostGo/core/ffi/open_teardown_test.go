package ffi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/reach"
)

// FFI-4: a panic at the end of Open tears down what had started: the writer's engine and goroutines, the store and
// its writer lock, the directory's registration. Before, the leaked writer kept the store (a retry failed -4) and
// its goroutines kept calling a host that had released its context.
func TestOpenPanicTearsDownWhatStarted(t *testing.T) {
	dir := t.TempDir()
	config, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": dir})
	var returned atomic.Bool
	var late atomic.Int64
	host := Host{
		Event: func([]byte) {
			if returned.Load() {
				late.Add(1)
			}
		},
		Request: func([]byte, uint64) {
			if returned.Load() {
				late.Add(1)
			}
		},
	}
	openTailHook = func() { panic("the end of Open") }
	handle := Open(config, host)
	openTailHook = nil
	returned.Store(true)
	if handle != OpenPanic {
		t.Fatalf("Open = %d, want OpenPanic", handle)
	}
	dirCores.mu.Lock()
	registered := len(dirCores.byDir[dirKey(dir)])
	dirCores.mu.Unlock()
	if registered != 0 {
		t.Fatalf("%d cores still registered on the directory", registered)
	}
	again := Open(config, Host{})
	if again <= 0 {
		t.Fatalf("a second writer's Open = %d: the panicked open still holds the store", again)
	}
	Close(again)
	time.Sleep(200 * time.Millisecond) // anything left running would call the host now
	if n := late.Load(); n > 0 {
		t.Fatalf("%d callbacks reached the host after Open returned OpenPanic", n)
	}
}

// A writer whose store can't be used (-4) leaves nothing behind either: the host may release its context then.
func TestOpenStoreUnusableLeavesNothingRunning(t *testing.T) {
	dir := t.TempDir()
	config, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": dir})
	first := Open(config, Host{})
	if first <= 0 {
		t.Fatalf("Open = %d", first)
	}
	defer Close(first)
	if second := Open(config, Host{}); second != OpenStoreUnusable {
		t.Fatalf("a second writer's Open = %d, want OpenStoreUnusable", second)
	}
	dirCores.mu.Lock()
	registered := len(dirCores.byDir[dirKey(dir)])
	dirCores.mu.Unlock()
	if registered != 1 {
		t.Fatalf("%d cores registered on the directory, want only the first writer", registered)
	}
}

// fakeParts are a Node client start that runs nothing.
type fakeParts struct{}

func (fakeParts) Start(context.Context) {}
func (fakeParts) Stop()                 {}

// FFI-4: the foreground lifecycle's Node client start runs on a goroutine Close waits for (c.inflight), so its log
// can't follow Close's return.
func TestLifecycleForegroundNodeClientStartIsTracked(t *testing.T) {
	writer, _ := openCore(t, nil, Host{})
	c := lookup(writer)
	builds := 0
	release := make(chan struct{})
	var releaseOnce sync.Once
	let := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(let) // before Close (cleanups run last first): a failing run doesn't leave Build blocked
	building := make(chan struct{})
	st := &nodeClientState{nodeAccountID: "acct", status: reach.StatusNoNode}
	st.client = nodeclient.NewClient(c.ctx, nodeclient.ClientOptions{Build: func(nodeclient.Config) (nodeclient.Parts, error) {
		builds++
		if builds == 1 {
			return fakeParts{}, nil
		}
		close(building)
		<-release
		return nil, errors.New("the Node is gone")
	}})
	coreNodeClients.Store(c, &nodeClients{clients: map[string]*nodeClientState{"acct": st}, order: []string{"acct"}, vaultOpen: true})
	if _, err := st.client.Start(nodeclient.Config{NodeAccountID: "acct"}); err != nil {
		t.Fatal(err)
	}
	Lifecycle(writer, LifecycleSuspending)
	Lifecycle(writer, LifecycleForeground)
	<-building // the foreground's start is in Build now, on its own goroutine
	waited := make(chan struct{})
	go func() {
		c.inflight.Wait()
		close(waited)
	}()
	select {
	case <-waited:
		t.Fatal("nothing in c.inflight while the foreground's Node client start runs: Close wouldn't wait for it")
	case <-time.After(100 * time.Millisecond):
	}
	let()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the start's goroutine never ended")
	}
}

// FFI-5 (the Annex repro): a lifecycle call doesn't wait behind a ResetStore that waits for swap, here held by a
// read that takes 1.5 s; it took the reset's whole wait before.
func TestLifecycleDoesNotWaitBehindAResetStore(t *testing.T) {
	events := newRecorder()
	writer, _ := openCore(t, nil, events.host())
	c := lookup(writer)
	c.sync.swap.RLock() // a long read in flight
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			c.sync.swap.RUnlock()
		}
	}
	defer unlock()
	Submit(writer, 1, []byte(`{"request":{"kind":"ResetStore"}}`))
	waitUntil(t, "the reset to wait for swap", func() bool {
		c.sync.mu.Lock()
		defer c.sync.mu.Unlock()
		return c.sync.resetGate != nil
	})
	time.Sleep(20 * time.Millisecond) // into swap.Lock: the next RLock queues behind it
	for _, state := range []int32{LifecycleBackground, LifecycleSuspending, LifecycleForeground, LifecycleSuspending} {
		done := make(chan time.Duration, 1)
		started := time.Now()
		go func() {
			Lifecycle(writer, state)
			done <- time.Since(started)
		}()
		select {
		case took := <-done:
			if took > 250*time.Millisecond {
				t.Errorf("Lifecycle(%d) took %v during a reset", state, took)
			}
		case <-time.After(1500 * time.Millisecond):
			unlock()
			t.Fatalf("Lifecycle(%d) waited for the reset's swap", state)
		}
	}
	unlock()
	if reset := events.callResult(t, 1); !reset.Ok {
		t.Fatalf("ResetStore = %+v", reset.Error)
	}
	// The reset's new engine took on the last word (suspending): a foreground resumes it.
	c.sync.lifecycleMu.Lock()
	suspended, live := c.sync.suspended, c.sync.live.Load()
	c.sync.lifecycleMu.Unlock()
	if !suspended || live == nil || live != c.sync.engine {
		t.Fatalf("after the reset: suspended %v, live %p, engine %p", suspended, live, c.sync.engine)
	}
	Lifecycle(writer, LifecycleForeground)
}

// FFI-5: CarryOverHeld cancels the running read submits before it takes swap, as ResetStore does, so a long search
// holds neither it nor the reads (and lifecycle calls, before) queued behind it.
func TestCarryOverHeldCancelsALongSearch(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 100k messages")
	}
	events := newRecorder()
	writer, _ := openCore(t, nil, events.host())
	c := lookup(writer)
	if reset := decodeResponse(t, callSubmitted(writer, []byte(`{"request":{"kind":"ResetStore"}}`))); !reset.Ok {
		t.Fatalf("ResetStore = %+v", reset.Error) // a held file for CarryOverHeld to bring over
	}
	seedLongSearch(t, writer)
	Submit(writer, 7, []byte(longSearch))
	waitUntil(t, "the search to start", func() bool {
		c.sync.mu.Lock()
		defer c.sync.mu.Unlock()
		return len(c.sync.readSubmits) == 1
	})
	time.Sleep(20 * time.Millisecond) // into the query: see mattnInterruptRace
	carried := decodeResponse(t, callSubmitted(writer, []byte(`{"request":{"kind":"CarryOverHeld"}}`)))
	if !carried.Ok || carried.Result.CarryOverHeldResult.Carried != 1 {
		t.Fatalf("CarryOverHeld = %+v", carried)
	}
	if search := events.callResult(t, 7); search.Ok || search.Error.Code != api.CoreErrorCodeStoreUnavailable {
		t.Fatalf("the search during CarryOverHeld = %+v, want store_unavailable (cut short)", search)
	}
	c.sync.mu.Lock()
	gate := c.sync.resetGate
	c.sync.mu.Unlock()
	if gate != nil {
		t.Fatal("the reset gate stayed open after CarryOverHeld")
	}
}

// FFI-6: ResetStore and CarryOverHeld stop the sync and wait for it, so pp_core_call refuses them on a writer.
func TestResetStoreAndCarryOverHeldAreSubmitOnly(t *testing.T) {
	writer, _ := openCore(t, nil, Host{})
	for _, kind := range []string{"ResetStore", "CarryOverHeld"} {
		response := decodeResponse(t, Call(writer, []byte(`{"request":{"kind":"`+kind+`"}}`)))
		if response.Ok || response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
			t.Fatalf("%s through call = %+v, want unsupported_request", kind, response)
		}
	}
	reader, _ := openCore(t, map[string]any{"role": "reader"}, Host{})
	if response := decodeResponse(t, callSubmitted(reader, []byte(`{"request":{"kind":"ResetStore"}}`))); response.Ok ||
		response.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("a reader's submitted ResetStore = %+v, want forbidden", response)
	}
}

// FFI-3: an opener with Config.crashFileTag (the Mac's plainpost CLI on the app's directory) writes its own crash
// file and leaves the app reader's alone; a tag that would name another opener's file is an invalid config.
func TestCrashFileTagKeepsTheAppsCrashFile(t *testing.T) {
	dir := t.TempDir()
	appTrace := []byte("goroutine 1 [running]: the app's reader crashed\n")
	if err := os.WriteFile(filepath.Join(dir, "core-crash-reader.txt"), appTrace, 0o600); err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "reader", "dataDir": dir, "crashFileTag": "cli"})
	handle := Open(config, Host{})
	if handle <= 0 {
		t.Fatalf("Open = %d", handle)
	}
	Close(handle)
	if kept, _ := os.ReadFile(filepath.Join(dir, "core-crash-reader.txt")); string(kept) != string(appTrace) {
		t.Fatalf("the app reader's crash file is now %q", kept)
	}
	if !exists(filepath.Join(dir, "core-crash-cli.txt")) {
		t.Fatal("the tagged opener has no crash file of its own")
	}
	for _, tag := range []string{"reader", "previous", "CLI", "", "a-b", "abcdefghijklmnopq"} {
		bad, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "reader", "dataDir": dir, "crashFileTag": tag})
		if got := Open(bad, Host{}); got != OpenInvalidConfig {
			if got > 0 {
				Close(got)
			}
			t.Errorf("crashFileTag %q: Open = %d, want OpenInvalidConfig", tag, got)
		}
	}
}
