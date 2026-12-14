package ffi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// recorder is a test host: it keeps every event and host request it gets.
type recorder struct {
	mu       sync.Mutex
	events   []api.EventEnvelope
	requests []hostCall
	changed  chan struct{}
	onHost   func(request []byte, token uint64)
	// hostAnswers are the onHost goroutines still running (joinHost).
	hostAnswers sync.WaitGroup
	// resultAt is when each CallResult reached the host callback, by callID: the core's own moment of answering,
	// before this test goroutine has to be scheduled again to see it.
	resultAt map[int64]stamp
}

// stamp is a moment as the wall clock and as the CPU time the whole process had used by then.
type stamp struct {
	wall time.Time
	cpu  time.Duration
}

func now() stamp { return stamp{time.Now(), processCPU()} }

// processCPU is the CPU time (user and system, every thread) the test process has used so far.
func processCPU() time.Duration {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

type hostCall struct {
	request []byte
	token   uint64
}

func newRecorder() *recorder {
	return &recorder{changed: make(chan struct{}, 1024), resultAt: map[int64]stamp{}}
}

func (r *recorder) host() Host {
	return Host{
		Event: func(event []byte) {
			arrived := now()
			var envelope api.EventEnvelope
			if err := json.Unmarshal(event, &envelope); err != nil {
				panic("an event isn't an eventEnvelope: " + err.Error() + ": " + string(event))
			}
			r.mu.Lock()
			r.events = append(r.events, envelope)
			if result := envelope.Event.CallResult; result != nil {
				r.resultAt[result.CallID] = arrived
			}
			r.mu.Unlock()
			r.changed <- struct{}{}
		},
		Request: func(request []byte, token uint64) {
			r.mu.Lock()
			r.requests = append(r.requests, hostCall{append([]byte(nil), request...), token})
			onHost := r.onHost
			r.mu.Unlock()
			r.changed <- struct{}{}
			if onHost != nil {
				r.hostAnswers.Add(1)
				go func() {
					defer r.hostAnswers.Done()
					onHost(request, token)
				}()
			}
		},
	}
}

// joinHost waits for the host answers the core asked for. A test registers it before it opens the core, so it runs
// after the core's Close: a request the core made is answered (or refused as closed) before the test ends.
func (r *recorder) joinHost() { r.hostAnswers.Wait() }

func (r *recorder) snapshot() []api.EventEnvelope {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]api.EventEnvelope(nil), r.events...)
}

// waitFor waits until match finds an event, or fails the test.
func (r *recorder) waitFor(t *testing.T, what string, match func(api.EventEnvelope) bool) api.EventEnvelope {
	t.Helper()
	return r.waitForWithin(t, what, 10*time.Second, match)
}

// waitForWithin is waitFor with its own bound, for a call whose work scales
// with the machine's load (a sync of thousands of messages).
func (r *recorder) waitForWithin(t *testing.T, what string, within time.Duration, match func(api.EventEnvelope) bool) api.EventEnvelope {
	t.Helper()
	deadline := time.After(within)
	for {
		for _, event := range r.snapshot() {
			if match(event) {
				return event
			}
		}
		select {
		case <-r.changed:
		case <-deadline:
			t.Fatalf("no %s event in %d events", what, len(r.snapshot()))
		}
	}
}

// callResultAt is when callID's CallResult reached the host callback (zero before it did).
func (r *recorder) callResultAt(callID uint64) stamp {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resultAt[int64(callID)]
}

func (r *recorder) callResult(t *testing.T, callID uint64) api.ResponseEnvelope {
	t.Helper()
	return r.callResultWithin(t, callID, 10*time.Second)
}

func (r *recorder) callResultWithin(t *testing.T, callID uint64, within time.Duration) api.ResponseEnvelope {
	t.Helper()
	event := r.waitForWithin(t, "CallResult", within, func(e api.EventEnvelope) bool {
		return e.Event.CallResult != nil && e.Event.CallResult.CallID == int64(callID)
	})
	return event.Event.CallResult.Response
}

// testChannelActor is the channel a test core opens with: the app's person.
var testChannelActor = map[string]any{"origin": "human", "surface": "ui"}

func openCore(t testing.TB, config map[string]any, host Host) (int64, string) {
	t.Helper()
	dir := t.TempDir()
	// The channel is the app's person unless the test names another, or none (channelActor: nil), as the core-api
	// vectors' readers do (TF-14).
	full := map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": dir, "channelActor": testChannelActor}
	for key, value := range config {
		full[key] = value
		if key == "channelActor" && value == nil {
			delete(full, key)
		}
	}
	raw, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	handle := Open(raw, host)
	if handle <= 0 {
		t.Fatalf("Open(%s) = %d", raw, handle)
	}
	t.Cleanup(func() { Close(handle) })
	return handle, dir
}

func decodeResponse(t *testing.T, raw []byte) api.ResponseEnvelope {
	t.Helper()
	var response api.ResponseEnvelope
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatalf("not a responseEnvelope: %v: %s", err, raw)
	}
	return response
}

func crashFile(dir string) string { return filepath.Join(dir, CrashFileName(api.CoreRoleWriter, "")) }

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// callSubmitted answers a submit-only request (ResetStore, CarryOverHeld) on the caller's goroutine, as Submit's
// goroutine would, for a test that wants the answer without a recorder: the same dispatch, with submitted true.
func callSubmitted(handle int64, raw []byte) []byte {
	c := enter(handle)
	if c == nil {
		return failure(api.CoreErrorCodeClosed, "no open core has this handle")
	}
	defer c.inflight.Done()
	envelope, err := decodeRequest(raw)
	if err != nil {
		return failure(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	return encodeResponse(c.dispatch(ctx, envelope, true))
}
