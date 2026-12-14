package reach

import (
	"testing"
	"time"
)

// The nine NodeReachabilityHysteresisTests, ported 1:1 (names kept).

// observation is one Observe call and what it must return ("" for no flip).
type observation struct {
	healthy bool
	at      time.Duration
	want    Mode
}

func observeAll(t *testing.T, h *Hysteresis, start time.Time, steps []observation) {
	t.Helper()
	for index, step := range steps {
		got, flipped := h.Observe(step.healthy, start.Add(step.at))
		if !flipped {
			got = ""
		}
		if got != step.want {
			t.Fatalf("observation %d (healthy %v at %v): got %q, want %q", index, step.healthy, step.at, got, step.want)
		}
	}
}

var origin = time.Unix(1_000_000, 0)

func TestFallbackRequiresSustainedFailureAndRecoveryRequiresSustainedHealth(t *testing.T) {
	h := NewHysteresis(Production, ModeNode)
	s := time.Second
	observeAll(t, &h, origin, []observation{
		{false, 0, ""}, {false, 30 * s, ""},
		{true, 35 * s, ""}, // a flap resets the window
		{false, 40 * s, ""}, {false, 84 * s, ""}, {false, 85 * s, ModeFallback},
		{true, 90 * s, ""}, {true, 119 * s, ""}, {true, 120 * s, ModeNode},
	})
	if Production.UnhealthyWindow != 45*time.Second {
		t.Fatal(Production.UnhealthyWindow)
	}
}

// From an iPhone: its accounts fell back at 06:58 and were still in fallback at 08:08. On a device the first
// answer after a fallback returns the accounts to the Node.
func TestOnADeviceTheFirstAnswerAfterAFallbackReturnsToTheNode(t *testing.T) {
	h := NewHysteresis(Device, ModeFallback)
	observeAll(t, &h, origin, []observation{{true, 0, ModeNode}})
}

// A Node that drops again soon after is still damped: a flap needs the doubled window.
func TestOnADeviceAFlappingNodeStillNeedsSustainedHealth(t *testing.T) {
	h := NewHysteresis(Device, ModeNode)
	s := time.Second
	observeAll(t, &h, origin, []observation{
		{false, 0, ""}, {false, 45 * s, ModeFallback}, {true, 50 * s, ModeNode},
		{false, 60 * s, ""}, {false, 105 * s, ModeFallback},
		{true, 110 * s, ""}, // a flap within the flap memory
		{true, 169 * s, ""}, {true, 170 * s, ModeNode},
	})
}

func TestProductionPolicyMatchesTheSpecRange(t *testing.T) {
	p := Production
	if p.UnhealthyWindow != 45*time.Second || p.HealthyWindow != 30*time.Second || p.ProbeInterval != 10*time.Second ||
		p.ProbeTimeout != 10*time.Second {
		t.Fatalf("%+v", p)
	}
	if p.UnhealthyWindow < 30*time.Second || p.UnhealthyWindow > 60*time.Second {
		t.Fatal("unhealthy window outside the spec range")
	}
}

func TestAnUnhealthyObservationDuringRecoveryRestartsTheHealthyWindow(t *testing.T) {
	h := NewHysteresis(Production, ModeFallback)
	s := time.Second
	observeAll(t, &h, origin, []observation{
		{true, 0, ""}, {true, 29 * s, ""}, {false, 29*s + 500*time.Millisecond, ""},
		{true, 30 * s, ""}, {true, 59 * s, ""}, {true, 60 * s, ModeNode},
	})
	if h.Mode() != ModeNode {
		t.Fatal(h.Mode())
	}
}

func TestHealthBeforeFallbackNeverCountsTowardRecovery(t *testing.T) {
	h := NewHysteresis(Production, ModeNode)
	s := time.Second
	observeAll(t, &h, origin, []observation{
		{true, 0, ""}, {false, 1 * s, ""}, {false, 46 * s, ModeFallback},
		// The first healthy probe after entry starts the window; nothing earlier counts.
		{true, 47 * s, ""}, {true, 76 * s, ""}, {true, 77 * s, ModeNode},
	})
}

func TestAFlappingNodeIsHeldInFallbackLongerEachTime(t *testing.T) {
	h := NewHysteresis(Production, ModeNode)
	now := origin
	step := func(healthy bool, advance time.Duration, want Mode) {
		t.Helper()
		now = now.Add(advance)
		got, flipped := h.Observe(healthy, now)
		if !flipped {
			got = ""
		}
		if got != want {
			t.Fatalf("at %v: got %q, want %q", now.Sub(origin), got, want)
		}
	}
	required := func(want time.Duration) {
		t.Helper()
		if got := h.RequiredHealthyWindow(); got != want {
			t.Fatalf("required %v, want %v", got, want)
		}
	}
	s := time.Second
	// Flap 1: fallback, then back after the base 30 s window.
	step(false, 0, "")
	step(false, 45*s, ModeFallback)
	required(30 * s)
	step(true, s, "")
	step(true, 30*s, ModeNode)
	// Flap 2 soon after the reconnect: the dwell doubles.
	step(false, s, "")
	step(false, 45*s, ModeFallback)
	required(60 * s)
	step(true, s, "")
	step(true, 30*s, "") // a flapping Node is not trusted after 30 s
	step(true, 30*s, ModeNode)
	// A fallback long after the last reconnect starts from the base window again.
	step(false, 3600*s, "")
	step(false, 45*s, ModeFallback)
	required(30 * s)
}

func TestTheFlapDwellIsCapped(t *testing.T) {
	p := Production
	h := NewHysteresis(p, ModeNode)
	now := origin
	expect := func(healthy bool, want Mode) {
		t.Helper()
		got, flipped := h.Observe(healthy, now)
		if !flipped {
			got = ""
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	for range 12 {
		expect(false, "")
		now = now.Add(p.UnhealthyWindow)
		expect(false, ModeFallback)
		if h.RequiredHealthyWindow() > p.MaximumHealthyWindow {
			t.Fatal("over the maximum")
		}
		now = now.Add(time.Second)
		expect(true, "")
		now = now.Add(h.RequiredHealthyWindow())
		expect(true, ModeNode)
		now = now.Add(time.Second)
	}
	if h.RequiredHealthyWindow() != p.MaximumHealthyWindow {
		t.Fatal(h.RequiredHealthyWindow())
	}
}

func TestRestartingInFallbackStaysInFallbackUntilSustainedHealth(t *testing.T) {
	h := NewHysteresis(Production, ModeFallback)
	observeAll(t, &h, origin, []observation{{false, 0, ""}, {false, 600 * time.Second, ""}})
	if h.Mode() != ModeFallback {
		t.Fatal(h.Mode())
	}
}

// The doubling never overflows a custom policy with a huge maximum.
func TestTheRequiredWindowNeverOverflows(t *testing.T) {
	huge := NewPolicy(time.Second, 30*time.Second, time.Second, time.Second, time.Hour*24*365*100, time.Duration(1<<62), time.Second, nil)
	h := NewHysteresis(huge, ModeNode)
	h.flaps = 40
	if got := h.RequiredHealthyWindow(); got <= 0 || got > huge.MaximumHealthyWindow {
		t.Fatalf("required %v", got)
	}
}
