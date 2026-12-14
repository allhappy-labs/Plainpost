package duework

import (
	"context"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// dispatchLimit bounds the tenants one dispatch round wakes. When more are
// due, the next round continues after the last tenant this one woke (see
// Dispatcher.Tenants), so a tenant whose work stays due (a stuck job, events
// that cannot be relayed) never crowds out the others: every due tenant is
// woken within ceil(due/dispatchLimit) rounds.
const dispatchLimit = 1024

// DispatchInterval is the dispatcher's round: the longest a tenant's due work
// waits for its worker's wake (no worker passes sooner than its own gap).
const DispatchInterval = time.Second

// Due is one held tenant with work due, and its kinds.
type Due struct {
	Tenant tenant.ID
	Work   Work
}

// Dispatcher finds the tenants this process holds that have work due and
// wakes each one's workers of those kinds, which claim in the tenant's
// context (multi mode, one per process). It never claims or reads work itself.
type Dispatcher struct {
	// Tenants returns at most limit held tenants with work due at now
	// (Repository.DueWorkTenants bound to the process's lease holder), in
	// tenant ID order starting after after and wrapping around (zero: from
	// the start).
	Tenants func(ctx context.Context, now time.Time, after tenant.ID, limit int) ([]Due, error)
	// Wake is a non-blocking send to the tenant's workers of the kinds in work;
	// false when no local node runs it (its lease ended since the query).
	Wake func(id tenant.ID, work Work) bool
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Log, when set, receives a fixed code (DispatchFailed, DispatchRecovered)
	// from Run, never a tenant ID or an error's text: while rounds fail, the
	// workers pass only at their safety interval.
	Log func(code string)

	// tick is a test seam; zero means DispatchInterval.
	tick time.Duration
	// after is where the next round's answer starts: the last tenant of a
	// full answer, else zero. Only RunOnce touches it, which Run calls from
	// one goroutine.
	after tenant.ID
}

// The codes Dispatcher.Run logs: the first failed round of a streak, and the
// first round that worked after one.
const (
	DispatchFailed    = "dispatch_failed"
	DispatchRecovered = "dispatch_recovered"
)

func (d *Dispatcher) configured() error {
	if d == nil || d.Tenants == nil || d.Wake == nil {
		return errors.New("due work dispatcher is not configured")
	}
	return nil
}

func (d *Dispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// RunOnce wakes each tenant with work due once, for the kinds due. A tenant
// without a local node is skipped. An answer cut at the limit makes the next
// round start after its last tenant. Not for concurrent use.
func (d *Dispatcher) RunOnce(ctx context.Context) error {
	if err := d.configured(); err != nil {
		return err
	}
	due, err := d.Tenants(ctx, d.now(), d.after, dispatchLimit)
	if err != nil {
		return err
	}
	d.after = tenant.ID{}
	if len(due) >= dispatchLimit {
		d.after = due[len(due)-1].Tenant
	}
	for _, entry := range due {
		if entry.Work != 0 {
			_ = d.Wake(entry.Tenant, entry.Work)
		}
	}
	return nil
}

// Run calls RunOnce at start and then every DispatchInterval until ctx ends.
// A failed round is retried at the next tick and logged once per streak, with
// its recovery; Run returns nil once ctx ends.
func (d *Dispatcher) Run(ctx context.Context) error {
	if err := d.configured(); err != nil {
		return err
	}
	interval := DispatchInterval
	if d.tick > 0 {
		interval = d.tick
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	failing := false
	for {
		err := d.RunOnce(ctx)
		switch {
		case ctx.Err() != nil:
		case err != nil && !failing:
			failing = true
			d.log(DispatchFailed)
		case err == nil && failing:
			failing = false
			d.log(DispatchRecovered)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (d *Dispatcher) log(code string) {
	if d.Log != nil {
		d.Log(code)
	}
}
