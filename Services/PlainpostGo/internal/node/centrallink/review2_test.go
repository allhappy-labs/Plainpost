package centrallink

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

func lastList(t *testing.T, h *harness) []linkwire.Recipient {
	t.Helper()
	if len(h.central.recipients) == 0 {
		t.Fatal("Central got no recipient list")
	}
	return h.central.recipients[len(h.central.recipients)-1]
}

// 3: once the erase fence is closed (or the erase journal says an erase
// is under way) the manager makes no Central call.
func TestErasingFencesTheLink(t *testing.T) {
	ctx := context.Background()
	h := linkedHarness(t)
	var erasing atomic.Bool
	h.manager.config.Erasing = func(context.Context) bool { return erasing.Load() }
	h.manager.config.Gate = NewGate()
	h.manager.pass(ctx, true)
	if record, _, _, _ := h.store.Load(ctx); record.State != linkwire.StateOn {
		t.Fatalf("link = %+v", record)
	}
	// The purge removed the record (as an erase does); the journal says an
	// erase is under way.
	erasing.Store(true)
	h.store = &MemoryStore{}
	h.manager.config.Store = h.store
	requests := h.central.requests
	h.manager.RelayRefused(401, "")
	h.clock.Advance(2 * ProbeAfterNotFound)
	h.manager.pass(ctx, true)
	h.manager.pass(ctx, false)
	if h.central.requests != requests {
		t.Fatalf("an erasing Node called Central %d times", h.central.requests-requests)
	}
	if _, _, found, _ := h.store.Load(ctx); found {
		t.Fatal("an erasing Node stored a link")
	}
	if _, err := h.manager.Install(ctx, h.principal(h.iphone), linkwire.LinkInstall{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("install while erasing = %v", err)
	}
	// The process fence alone holds too (the erase closes it before it
	// deletes the link).
	erasing.Store(false)
	h.manager.config.Gate.Close()
	h.manager.pass(ctx, true)
	if h.central.requests != requests {
		t.Fatal("a closed gate let a pass call Central")
	}
}

// 3: the gate waits for a pass in flight before it closes.
func TestGateCloseWaitsForAPassInFlight(t *testing.T) {
	gate := NewGate()
	if !gate.Enter() {
		t.Fatal("an open gate refused")
	}
	closed := make(chan struct{})
	go func() {
		gate.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close didn't wait for the pass in flight")
	case <-time.After(50 * time.Millisecond):
	}
	gate.Leave()
	<-closed
	if gate.Enter() || !gate.Closed() {
		t.Fatal("a closed gate let a pass in")
	}
}

// m1: a relay refusal's resync respects the sync backoff: Central refusing
// recipients doesn't get a PUT on every tick.
func TestRefusalResyncsRespectTheBackoff(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	h.central.set(func(central *fakeCentral) { central.recipientsStatus = http.StatusServiceUnavailable })
	syncs := len(h.central.recipients)
	puts := func() int { return h.central.requests }
	start := puts()
	for i := 0; i < 60; i++ {
		h.manager.RelayRefused(401, "")
		h.manager.pass(ctx, false)
		h.clock.Advance(5 * time.Second)
	}
	// Five minutes of a refusal every tick: 1+2+4+8+16+32+64+128 s of
	// backoff fits at most ~9 PUTs, plus the resumes (at most 3: 1, 2, 4 min).
	if made := puts() - start; made > 14 {
		t.Fatalf("Central got %d requests in 5 minutes of refusals", made)
	}
	if len(h.central.recipients) != syncs {
		t.Fatal("a refused list was recorded")
	}
}

// m1: a refusal a resume doesn't cure costs at most one resume per 5
// minutes after the first few, not one a minute forever.
func TestResumesBackOffAcrossSuccessfulResumes(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	for i := 0; i < 60; i++ {
		h.manager.RelayRefused(401, "")
		h.manager.pass(ctx, false)
		h.clock.Advance(time.Minute)
	}
	// 1, 2, 4, then 5 minutes: about 13 in an hour, never 60.
	if h.central.resumes > 15 {
		t.Fatalf("resumes in an hour of refusals = %d", h.central.resumes)
	}
	if h.central.resumes < 5 {
		t.Fatalf("resumes in an hour of refusals = %d, want them to keep going", h.central.resumes)
	}
}

// m1: an entitlement refusal (403 not-entitled) neither resumes nor
// resyncs; the status shows no features.
func TestEntitlementRefusalNeitherResumesNorResyncs(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	if ClassifyRelayRefusal(403, ProblemNotEntitled) != RefusalEntitlement || ClassifyRelayRefusal(403, "") != RefusalLink || ClassifyRelayRefusal(401, ProblemNotEntitled) != RefusalLink {
		t.Fatal("relay refusal classification")
	}
	syncs, resumes := len(h.central.recipients), h.central.resumes
	h.manager.RelayRefused(403, ProblemNotEntitled)
	if state, err := h.manager.State(context.Background()); err != nil || (state.State == linkwire.StateOn && state.Reason != linkwire.LinkReasonNotEntitled) {
		t.Fatalf("a refusal must say so, or it reads as a list not fetched: %+v %v", state, err)
	}
	state, _ := h.manager.State(ctx)
	if state.State != linkwire.StateOn || len(state.Features) != 0 {
		t.Fatalf("status after an entitlement refusal = %+v", state)
	}
	h.manager.pass(ctx, false)
	if h.central.resumes != resumes || len(h.central.recipients) != syncs {
		t.Fatal("an entitlement refusal resumed or resynced")
	}
	// The pass fetched the entitlements at once; Central lists push again,
	// so the features show again.
	if state, _ := h.manager.State(ctx); len(state.Features) != 1 {
		t.Fatalf("status once push is listed again = %+v", state)
	}
}

// m3: a Central without link routes (404) doesn't stop the link: it is
// kept, push doesn't go through it (the Node reports stopped), and it works
// again once Central answers.
func TestCentralWithoutLinkRoutesKeepsTheLink(t *testing.T) {
	ctx := context.Background()
	h := linkedHarness(t)
	h.manager.pass(ctx, true)
	h.central.set(func(central *fakeCentral) { central.noLinkRoutes = true })
	h.manager.RelayRefused(401, "")
	h.manager.pass(ctx, false)
	record, _, _, _ := h.store.Load(ctx)
	if record.State != linkwire.StateOn || !record.Unsupported || record.Active() {
		t.Fatalf("after Central lost its link routes: %+v", record)
	}
	if state, _ := h.manager.State(ctx); state.State != linkwire.StateStopped {
		t.Fatalf("the Node reports %q, want stopped", state.State)
	}
	// Asked again within the hour: nothing.
	requests := h.central.requests
	h.clock.Advance(10 * time.Minute)
	h.manager.pass(ctx, false)
	if h.central.requests > requests+1 {
		t.Fatalf("asked Central %d times within the hour", h.central.requests-requests)
	}
	h.central.set(func(central *fakeCentral) { central.noLinkRoutes = false })
	h.clock.Advance(ProbeAfterNotFound + time.Minute)
	h.manager.pass(ctx, false)
	record, _, _, _ = h.store.Load(ctx)
	if record.Unsupported || !record.Active() {
		t.Fatalf("after Central answered again: %+v", record)
	}
}

// m3: a refusal while the clocks are too far apart is no refusal of the
// link: it isn't stopped.
func TestClockSkewedRefusalDoesntStopTheLink(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	h.central.set(func(central *fakeCentral) {
		central.deleted = true // every request under the link is refused
		central.dateSkew = 10 * time.Minute
	})
	h.manager.RelayRefused(401, "")
	h.manager.pass(ctx, false)
	record, _, _, _ := h.store.Load(ctx)
	if record.State != linkwire.StateOn {
		t.Fatalf("a clock-skewed refusal stopped the link: %q", record.State)
	}
	// With the clocks right, the same refusal is a refusal.
	h.central.set(func(central *fakeCentral) { central.dateSkew = 0 })
	h.clock.Advance(maxBackoff + time.Minute)
	h.manager.RelayRefused(401, "")
	h.manager.pass(ctx, false)
	if record, _, _, _ := h.store.Load(ctx); record.State != linkwire.StateStopped {
		t.Fatalf("a refused resume = %q, want stopped", record.State)
	}
}

var _ = nodepostgres.PushTokenRow{}
