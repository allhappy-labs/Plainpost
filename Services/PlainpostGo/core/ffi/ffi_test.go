package ffi

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

func submitJSON(handle int64, callID uint64, request string) { Submit(handle, callID, []byte(request)) }

func TestHostEchoRoundTrip(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"debugHooks": true}, Host{})
	events.onHost = func(request []byte, token uint64) {
		var asked api.HostRequest
		if err := json.Unmarshal(request, &asked); err != nil || asked.HostDebugEcho == nil {
			HostReply(handle, token, []byte(`{"ok":false,"error":{"code":"host_failed","message":"not an echo"}}`))
			return
		}
		reply, _ := json.Marshal(api.HostResponse{Ok: true, Result: &api.HostResult{HostDebugEchoResult: &api.HostDebugEchoResult{Text: "echo: " + asked.HostDebugEcho.Text}}})
		HostReply(handle, token, reply)
	}
	replace(t, handle, events.host())
	submitJSON(handle, 1, `{"request":{"kind":"DebugHostEcho","text":"hi"}}`)
	response := events.callResult(t, 1)
	if !response.Ok || response.Result.DebugHostEchoResult == nil || response.Result.DebugHostEchoResult.Text != "echo: hi" {
		t.Fatalf("response = %+v", response)
	}
}

// replace swaps the host a test core reports to (openCore opens before the recorder knows the handle).
func replace(t *testing.T, handle int64, host Host) {
	t.Helper()
	c := lookup(handle)
	if c == nil {
		t.Fatal("no core")
	}
	c.host = host
}

func TestHostTimeoutWhenTheHostNeverAnswers(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"debugHooks": true, "hostTimeoutMs": 100}, Host{})
	replace(t, handle, events.host())
	started := time.Now()
	submitJSON(handle, 2, `{"request":{"kind":"DebugHostEcho","text":"anyone?"}}`)
	response := events.callResult(t, 2)
	if response.Ok || response.Error.Code != api.CoreErrorCodeHostTimeout {
		t.Fatalf("response = %+v, want host_timeout", response)
	}
	if elapsed := time.Since(started); elapsed < 100*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("answered after %v, want about the 100 ms host timeout", elapsed)
	}
	// A reply after the timeout is ignored, not delivered to a later request.
	events.mu.Lock()
	token := events.requests[0].token
	events.mu.Unlock()
	HostReply(handle, token, []byte(`{"ok":true,"result":{"kind":"DebugEchoResult","text":"late"}}`))
	if pending := len(lookup(handle).replies); pending != 0 {
		t.Fatalf("%d replies still pending after the timeout", pending)
	}
}

func TestHostTimeoutTheHostReports(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"debugHooks": true}, Host{})
	events.onHost = func(_ []byte, token uint64) {
		HostReply(handle, token, []byte(`{"ok":false,"error":{"code":"host_timeout","message":"the host port took over 200 ms"}}`))
	}
	replace(t, handle, events.host())
	submitJSON(handle, 3, `{"request":{"kind":"DebugHostEcho","text":"slow"}}`)
	if response := events.callResult(t, 3); response.Ok || response.Error.Code != api.CoreErrorCodeHostTimeout {
		t.Fatalf("response = %+v, want host_timeout", response)
	}
}

func TestHostFailureAndGarbageReplies(t *testing.T) {
	for name, reply := range map[string]string{
		"error":    `{"ok":false,"error":{"code":"internal","message":"no"}}`,
		"garbage":  `not json`,
		"noresult": `{"ok":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			events := newRecorder()
			handle, _ := openCore(t, map[string]any{"debugHooks": true}, Host{})
			events.onHost = func(_ []byte, token uint64) { HostReply(handle, token, []byte(reply)) }
			replace(t, handle, events.host())
			submitJSON(handle, 4, `{"request":{"kind":"DebugHostEcho","text":"x"}}`)
			if response := events.callResult(t, 4); response.Ok || response.Error.Code != api.CoreErrorCodeHostFailed {
				t.Fatalf("response = %+v, want host_failed", response)
			}
		})
	}
}

func TestCloseFailsAPendingHostRequestAndWaitsForIt(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"debugHooks": true}, Host{})
	replace(t, handle, events.host())
	submitJSON(handle, 5, `{"request":{"kind":"DebugHostEcho","text":"never"}}`)
	for {
		events.mu.Lock()
		asked := len(events.requests)
		events.mu.Unlock()
		if asked > 0 {
			break
		}
		<-events.changed
	}
	Close(handle) // returns only after the submitted request answered
	response := events.callResult(t, 5)
	if response.Ok || response.Error.Code != api.CoreErrorCodeClosed {
		t.Fatalf("response = %+v, want closed", response)
	}
	if got := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"Ping"}}`))); got.Ok || got.Error.Code != api.CoreErrorCodeClosed {
		t.Fatalf("a call after Close = %+v, want closed", got)
	}
}

func TestLifecycleLogsEachStateAndRejectsUnknownOnes(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	for _, state := range []int32{LifecycleBackground, LifecycleSuspending, LifecycleForeground, LifecycleTerminating, 9} {
		Lifecycle(handle, state)
	}
	var lines []string
	for _, event := range events.snapshot() {
		if event.Event.LogEvent != nil {
			lines = append(lines, string(event.Event.LogEvent.Level)+" "+event.Event.LogEvent.Message)
		}
	}
	want := []string{"debug lifecycle: background", "debug lifecycle: suspending", "debug lifecycle: foreground",
		"debug lifecycle: terminating", "warning lifecycle: unknown state 9"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("log = %q, want %q", lines, want)
	}
	if got := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"Ping"}}`))); !got.Ok {
		t.Fatalf("the core stopped answering after lifecycle changes: %+v", got)
	}
}

func TestPanicFaultCarriesTheGoStackAndTraceID(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"debugHooks": true}, events.host())
	response := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"DebugPanic"},"traceID":"t-7"}`)))
	if response.Ok || response.Error.Code != api.CoreErrorCodePanic || !strings.Contains(response.Error.Message, "nil map") {
		t.Fatalf("response = %+v", response)
	}
	fault := events.waitFor(t, "CoreFault", func(e api.EventEnvelope) bool { return e.Event.CoreFault != nil }).Event.CoreFault
	if fault.Site != "pp_core_call" || fault.TraceID == nil || *fault.TraceID != "t-7" ||
		!strings.Contains(fault.Stack, "ffi.debugPanic") || !strings.Contains(fault.Stack, "ffi.go:") {
		t.Fatalf("fault = %+v", fault)
	}
	if got := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"Ping"}}`))); !got.Ok {
		t.Fatalf("the core stopped answering after a panic: %+v", got)
	}
}

func TestEventsAreNumberedInDeliveryOrder(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	const count = 200
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			submitJSON(handle, uint64(100+i), `{"request":{"kind":"Ping"}}`)
		}()
	}
	wg.Wait()
	for i := range count {
		events.callResult(t, uint64(100+i))
	}
	for index, event := range events.snapshot() {
		if event.Seq != int64(index+1) {
			t.Fatalf("event %d has seq %d", index, event.Seq)
		}
	}
}

func TestOpenSetsUpTheCrashFile(t *testing.T) {
	_, dir := openCore(t, map[string]any{"memoryLimitBytes": 64 << 20}, Host{})
	if !exists(crashFile(dir)) {
		t.Fatalf("%s wasn't created", crashFile(dir))
	}
	_, readerDir := openCore(t, map[string]any{"role": "reader"}, Host{})
	if !exists(filepath.Join(readerDir, "core-crash-reader.txt")) || exists(crashFile(readerDir)) {
		t.Fatal("a reader core writes core-crash-reader.txt, not the writer's file")
	}
}

// TestFatalErrorWritesTheGoTraceToTheCrashFile runs a child copy of this test binary that opens a core and
// schedules a fatal Go error: the child dies with SIGABRT (traceback=crash) and core-crash.txt keeps the
// faulting goroutine's frames, which the OS crash report doesn't have (Spec A9).
func TestFatalErrorWritesTheGoTraceToTheCrashFile(t *testing.T) {
	if dir := os.Getenv("PP_CORE_FATAL_CHILD_DIR"); dir != "" {
		config := fmt.Sprintf(`{"apiVersion":%d,"role":"writer","dataDir":%q,"debugHooks":true}`, APIVersion, dir)
		handle := Open([]byte(config), Host{})
		Call(handle, []byte(`{"request":{"kind":"DebugFatalError","delayMs":10}}`))
		time.Sleep(5 * time.Second)
		os.Exit(0) // not reached
	}
	dir := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestFatalErrorWritesTheGoTraceToTheCrashFile$")
	child.Env = append(os.Environ(), "PP_CORE_FATAL_CHILD_DIR="+dir, "GOTRACEBACK=")
	output, err := child.CombinedOutput()
	if err == nil {
		t.Fatalf("the child exited cleanly: %s", output)
	}
	trace, readErr := os.ReadFile(crashFile(dir))
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, want := range []string{"nil pointer dereference", "ffi.debugFatalError", "ffi.go:"} {
		if !strings.Contains(string(trace), want) {
			t.Fatalf("core-crash.txt lacks %q:\n%s", want, trace)
		}
	}
}
