package reach

import (
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
)

// ActivityRecorder is NodeLaneActivity: when the lane was last taken and when the Node last answered, on the
// injected clock. It holds only instants, no request data. It is the lane's session.Activity: P6-t's lane
// (core/nodeclient/session, Session.slot) calls Acquired, Released and Response inside each request's
// slot, so HeldFor is only the time on the wire. Snapshot is Config.LaneActivity.
//
// Production wires it as the lane's Config.Activity. Wrapping a session from outside the lane is wrong there: Send
// waits for the slot first, so the hold would include the queue wait and a busy lane would read as held (the
// probe's inconclusive case). The tests' trackActivity does that only to drive the recorder.
type ActivityRecorder struct {
	clock nodeclient.Clock

	mu           sync.Mutex
	lastResponse time.Time
	answered     bool
	heldSince    time.Time
	held         bool
}

// NewActivityRecorder records on clock.
func NewActivityRecorder(clock nodeclient.Clock) *ActivityRecorder {
	return &ActivityRecorder{clock: clock}
}

// Acquired: a request took the lane.
func (a *ActivityRecorder) Acquired() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.heldSince, a.held = a.clock.Now(), true
}

// Released: the request let the lane go.
func (a *ActivityRecorder) Released() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.held = false
}

// Response records an answer. Only a 2xx shows the Node is reachable: a relay or proxy can answer 4xx (429, 404) or
// 5xx on its own.
func (a *ActivityRecorder) Response(status int) {
	if status < 200 || status > 299 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastResponse, a.answered = a.clock.Now(), true
}

// Snapshot is the activity now (always ok: the recorder exists).
func (a *ActivityRecorder) Snapshot() (LaneActivity, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.clock.Now()
	var activity LaneActivity
	if a.answered {
		activity.SinceLastResponse, activity.Answered = now.Sub(a.lastResponse), true
	}
	if a.held {
		activity.HeldFor, activity.Held = now.Sub(a.heldSince), true
	}
	return activity, true
}
