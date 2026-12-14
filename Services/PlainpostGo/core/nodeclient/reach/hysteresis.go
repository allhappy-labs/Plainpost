// Package reach is the Sync Node reachability supervisor in the core (phase 6 plan, P6-fb): the port of the
// Swift NodeReachabilityHysteresis (PlainpostCore) and NodeReachabilitySupervisor (PlainpostNodeMailMode).
//
// The supervisor probes the device's Node every ProbeInterval and feeds each answer to one Hysteresis per Node the
// accounts are bound to. When a Node stays unhealthy for UnhealthyWindow its accounts fall back to direct sync;
// when it stays healthy long enough they return to it. Each move is a generation compare-and-swap of the account's
// mail source with the host's app-DB facts read right before it, so a stale or refused flip is retried on the next
// tick. Its published status is persisted in node_client_status on transitions only (decision 6). It reads no wall
// clock: every window runs on the injected nodeclient.Clock.
package reach

import "time"

// Policy is NodeReachabilityPolicy: the supervisor's timing.
type Policy struct {
	// UnhealthyWindow: sustained failure before Node-backed accounts fall back (spec range 30–60 s).
	UnhealthyWindow time.Duration
	// HealthyWindow: sustained health, after a flapping fallback, before the accounts return (doubled per flap).
	HealthyWindow time.Duration
	// ProbeInterval: time between probe starts.
	ProbeInterval time.Duration
	// ProbeTimeout: a probe with no answer after this long counts as unhealthy.
	ProbeTimeout time.Duration
	// FlapMemory: a fallback entered within this long after the last return is a flap.
	FlapMemory time.Duration
	// MaximumHealthyWindow: the longest healthy window a flapping Node is held to (at least HealthyWindow).
	MaximumHealthyWindow time.Duration
	// SettleInterval: minimum time between settle passes over admitted/uncertain intents while the Node stays up.
	SettleInterval time.Duration
	// FirstReturnWindow: sustained health needed to leave a fallback that is not a flap. The service waits
	// HealthyWindow; a device, which checks only while its app is open, returns on the first answer (zero).
	FirstReturnWindow time.Duration
}

// NewPolicy is NodeReachabilityPolicy.init: firstReturn nil is HealthyWindow, and the maximum is never below the
// healthy window.
func NewPolicy(unhealthy, healthy, probeInterval, probeTimeout, flapMemory, maximum, settle time.Duration, firstReturn *time.Duration) Policy {
	policy := Policy{UnhealthyWindow: unhealthy, HealthyWindow: healthy, ProbeInterval: probeInterval, ProbeTimeout: probeTimeout,
		FlapMemory: flapMemory, MaximumHealthyWindow: max(maximum, healthy), SettleInterval: settle, FirstReturnWindow: healthy}
	if firstReturn != nil {
		policy.FirstReturnWindow = *firstReturn
	}
	return policy
}

var zeroWindow time.Duration

// Production is the Mac service's timing (NodeReachabilityPolicy.production).
var Production = NewPolicy(45*time.Second, 30*time.Second, 10*time.Second, 10*time.Second, 600*time.Second, 600*time.Second,
	60*time.Second, nil)

// Device is the iPhone's (NodeReachabilityPolicy.device): Production, except that a fallback that isn't a flap
// ends at the Node's first answer.
var Device = NewPolicy(Production.UnhealthyWindow, Production.HealthyWindow, Production.ProbeInterval, Production.ProbeTimeout,
	Production.FlapMemory, Production.MaximumHealthyWindow, Production.SettleInterval, &zeroWindow)

// Mode is a Node-backed account's mode: following its Node, or synced directly while the Node is away.
type Mode string

const (
	ModeNode     Mode = "node"
	ModeFallback Mode = "fallback"
)

// Hysteresis is NodeReachabilityHysteresis: from a series of health observations, when a Node's accounts fall back
// and when they return.
//
//   - In node mode only an unbroken run of unhealthy observations spanning UnhealthyWindow falls back; one healthy
//     observation restarts the run.
//   - In fallback only an unbroken run of healthy observations spanning RequiredHealthyWindow returns. The run
//     starts at the first healthy observation after the fallback began (the dwell time).
//   - Flap damping: a fallback within FlapMemory of the last return doubles the required window (capped at
//     MaximumHealthyWindow); one after a longer stable period starts from FirstReturnWindow again.
type Hysteresis struct {
	policy        Policy
	mode          Mode
	runStart      time.Time
	hasRun        bool
	lastReconnect time.Time
	hasReconnect  bool
	flaps         int
}

// NewHysteresis starts in mode.
func NewHysteresis(policy Policy, mode Mode) Hysteresis {
	return Hysteresis{policy: policy, mode: mode}
}

// Mode is the current mode.
func (h *Hysteresis) Mode() Mode { return h.mode }

// RequiredHealthyWindow is the sustained health needed to leave the current fallback.
func (h *Hysteresis) RequiredHealthyWindow() time.Duration {
	maximum := h.policy.MaximumHealthyWindow
	if h.flaps <= 0 {
		return min(h.policy.FirstReturnWindow, maximum)
	}
	window := h.policy.HealthyWindow
	for range min(h.flaps, 32) {
		if window > maximum/2 {
			return maximum
		}
		window *= 2
		if window >= maximum {
			return maximum
		}
	}
	return min(window, maximum)
}

// Observe records one observation at instant and returns the mode it flipped to, if it completed a window.
func (h *Hysteresis) Observe(healthy bool, at time.Time) (Mode, bool) {
	switch h.mode {
	case ModeNode:
		if healthy {
			h.hasRun = false
			return "", false
		}
		if !h.hasRun {
			h.runStart, h.hasRun = at, true
		}
		if at.Sub(h.runStart) < h.policy.UnhealthyWindow {
			return "", false
		}
		if h.hasReconnect && at.Sub(h.lastReconnect) < h.policy.FlapMemory {
			h.flaps++
		} else {
			h.flaps = 0
		}
		h.mode, h.hasRun = ModeFallback, false
		return ModeFallback, true
	default:
		if !healthy {
			h.hasRun = false
			return "", false
		}
		if !h.hasRun {
			h.runStart, h.hasRun = at, true
		}
		if at.Sub(h.runStart) < h.RequiredHealthyWindow() {
			return "", false
		}
		h.mode, h.hasRun = ModeNode, false
		h.lastReconnect, h.hasReconnect = at, true
		return ModeNode, true
	}
}
