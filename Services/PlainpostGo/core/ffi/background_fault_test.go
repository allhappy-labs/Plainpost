package ffi

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
)

// TestBackgroundPanicBecomesACoreFault (FFI-1): a RunFor participant runs on a goroutine of its own, which the
// export's recover doesn't reach. One that panics fails alone: the host gets a CoreFault with the participant's site
// and the panicking stack, the other participants still run, and the core keeps answering.
func TestBackgroundPanicBecomesACoreFault(t *testing.T) {
	unsealRegistries(t)
	oldRuns := runForParticipants
	t.Cleanup(func() { runForParticipants = oldRuns })
	runForParticipants = append([]runForParticipant(nil), oldRuns...)
	ran := make(chan struct{}, 1)
	registerRunForParticipant(runForParticipant{Name: "poison", Concurrent: true, Run: func(*core, context.Context, time.Time) error {
		var poisoned map[string]int
		poisoned["event"]++ // a nil map write: a runtime panic, as a decoder's would be
		return nil
	}})
	registerRunForParticipant(runForParticipant{Name: "healthy", Run: func(*core, context.Context, time.Time) error {
		ran <- struct{}{}
		return nil
	}})
	w := newAccountWorld(t, nil)
	response := w.submit(`{"kind":"RunFor","deadlineMs":1000}`)
	if response.Ok || response.Error == nil {
		t.Fatalf("RunFor = %+v, want the poison participant's failure", response)
	}
	select {
	case <-ran:
	default:
		t.Fatal("a participant beside the one that panicked didn't run")
	}
	fault := w.events.waitFor(t, "CoreFault", func(e api.EventEnvelope) bool {
		return e.Event.CoreFault != nil && e.Event.CoreFault.Site == "runFor: poison"
	}).Event.CoreFault
	if !strings.Contains(fault.Message, "nil map") || !strings.Contains(fault.Stack, "background_fault_test.go") {
		t.Fatalf("fault = %+v, want the panic's value and stack", fault)
	}
	if got := decodeResponse(t, Call(w.handle, []byte(`{"request":{"kind":"Ping"}}`))); !got.Ok {
		t.Fatalf("the core stopped answering after a background panic: %+v", got)
	}
}

// TestBackgroundFaultReachesTheHost: the core's context carries backgroundFault, so work deep below the wiring
// (safego.Report on a context derived from c.ctx) reaches the host as a CoreFault.
func TestBackgroundFaultReachesTheHost(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	c := lookup(handle)
	if c == nil {
		t.Fatal("no core for the handle")
	}
	derived, cancel := context.WithCancel(context.WithoutCancel(c.ctx))
	defer cancel()
	safego.Report(derived, safego.Recovered("deep below", "boom"))
	fault := events.waitFor(t, "CoreFault", func(e api.EventEnvelope) bool {
		return e.Event.CoreFault != nil && e.Event.CoreFault.Site == "deep below"
	}).Event.CoreFault
	if fault.Message != "boom" || fault.Stack == "" {
		t.Fatalf("fault = %+v", fault)
	}
}
