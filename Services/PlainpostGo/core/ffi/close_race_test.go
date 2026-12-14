package ffi

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestNoEventAfterCloseReturns races Close against Submit, Call, Lifecycle and HostReply from
// several goroutines and fails on any event delivered after Close returned: such an event is a
// callback into a host that may already have freed its context. Run with -race, it also
// catches a WaitGroup Add racing Wait.
func TestNoEventAfterCloseReturns(t *testing.T) {
	dir := t.TempDir()
	config := []byte(`{"apiVersion":1,"role":"writer","dataDir":"` + dir + `"}`)
	ping := []byte(`{"request":{"kind":"Ping"}}`)
	rounds := 3000
	if testing.Short() {
		rounds = 300
	}
	var late, panics atomic.Int64
	for round := 0; round < rounds; round++ {
		var closed atomic.Bool
		handle := Open(config, Host{Event: func([]byte) {
			if closed.Load() {
				late.Add(1)
			}
		}})
		if handle <= 0 {
			t.Fatalf("Open = %d", handle)
		}
		var workers sync.WaitGroup
		start := make(chan struct{})
		for worker := 0; worker < 4; worker++ {
			workers.Add(1)
			go func(worker int) {
				defer workers.Done()
				defer func() {
					if recover() != nil {
						panics.Add(1)
					}
				}()
				<-start
				for j := 0; j < 20; j++ {
					switch (worker + j) % 4 {
					case 0, 1:
						Submit(handle, uint64(j), ping)
					case 2:
						Call(handle, ping)
					default:
						Lifecycle(handle, LifecycleBackground)
						HostReply(handle, uint64(j), []byte(`{"ok":true}`))
					}
				}
			}(worker)
		}
		close(start)
		time.Sleep(time.Duration(round%5) * time.Microsecond)
		if round%7 == 0 {
			go Close(handle) // a second Close racing the first must also not return early
		}
		Close(handle)
		closed.Store(true)
		workers.Wait()
	}
	time.Sleep(time.Millisecond)
	if panics.Load() > 0 {
		t.Errorf("%d entry points panicked", panics.Load())
	}
	if late.Load() > 0 {
		t.Errorf("%d events were delivered after Close returned", late.Load())
	}
}

func TestClosedCoreRefusesEveryEntryPoint(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	Close(handle)
	if response := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"Ping"}}`))); response.Ok || response.Error.Code != "closed" {
		t.Fatalf("Call after Close = %+v, want closed", response)
	}
	Submit(handle, 9, []byte(`{"request":{"kind":"Ping"}}`))
	Lifecycle(handle, LifecycleBackground)
	HostReply(handle, 1, []byte(`{"ok":true}`))
	time.Sleep(20 * time.Millisecond)
	if got := events.snapshot(); len(got) != 0 {
		t.Fatalf("a closed core emitted %d events: %+v", len(got), got)
	}
}
