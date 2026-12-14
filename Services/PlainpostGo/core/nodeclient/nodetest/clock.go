package nodetest

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
)

// Epoch is where a Clock starts by default: the vectors' "time starts at 0".
var Epoch = time.Unix(0, 0).UTC()

// Clock is a manual nodeclient.Clock: time moves only on Advance, and a timer fires when Advance reaches
// it, in deadline order (ties in creation order). Nothing here reads the wall clock.
type Clock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*clockTimer
	serial uint64
	added  chan struct{}
}

var _ nodeclient.Clock = (*Clock)(nil)

// NewClock starts a clock at start.
func NewClock(start time.Time) *Clock { return &Clock{now: start, added: make(chan struct{})} }

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *Clock) NewTimer(d time.Duration) nodeclient.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.serial++
	timer := &clockTimer{clock: c, deadline: c.now.Add(d), serial: c.serial, ch: make(chan time.Time, 1)}
	if d <= 0 {
		timer.fired = true
		timer.ch <- c.now
		return timer
	}
	c.timers = append(c.timers, timer)
	close(c.added)
	c.added = make(chan struct{})
	return timer
}

// Advance moves the clock by d, firing every timer that comes due.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	target := c.now.Add(d)
	sort.SliceStable(c.timers, func(i, j int) bool {
		if !c.timers[i].deadline.Equal(c.timers[j].deadline) {
			return c.timers[i].deadline.Before(c.timers[j].deadline)
		}
		return c.timers[i].serial < c.timers[j].serial
	})
	kept := c.timers[:0]
	for _, timer := range c.timers {
		if timer.deadline.After(target) {
			kept = append(kept, timer)
			continue
		}
		if timer.deadline.After(c.now) {
			c.now = timer.deadline
		}
		timer.fired = true
		timer.ch <- c.now
	}
	c.timers = kept
	c.now = target
}

// Pending is the number of timers waiting to fire.
func (c *Clock) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

// WaitForTimers blocks until at least n timers are waiting, so a test can advance only once the code
// under test is parked on the clock. It returns ctx's error if ctx ends first.
func (c *Clock) WaitForTimers(ctx context.Context, n int) error {
	for {
		c.mu.Lock()
		count, added := len(c.timers), c.added
		c.mu.Unlock()
		if count >= n {
			return nil
		}
		select {
		case <-added:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type clockTimer struct {
	clock    *Clock
	deadline time.Time
	serial   uint64
	ch       chan time.Time
	fired    bool
}

func (t *clockTimer) C() <-chan time.Time { return t.ch }

func (t *clockTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if t.fired {
		return false
	}
	for index, timer := range t.clock.timers {
		if timer == t {
			t.clock.timers = append(t.clock.timers[:index], t.clock.timers[index+1:]...)
			break
		}
	}
	t.fired = true
	return true
}
