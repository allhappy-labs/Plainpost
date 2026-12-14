package duework

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

type fakeDispatch struct {
	mu  sync.Mutex
	due []Due
	err error
	// errs, when set, are the errors of the first rounds, one each.
	errs    []error
	logs    []string
	known   map[tenant.ID]bool
	asked   []time.Time
	afters  []tenant.ID
	limits  []int
	woken   []tenant.ID
	work    []Work
	queried chan struct{}
}

var now = time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)

func dueAll(ids ...tenant.ID) []Due {
	due := make([]Due, 0, len(ids))
	for _, id := range ids {
		due = append(due, Due{Tenant: id, Work: Jobs})
	}
	return due
}

func (f *fakeDispatch) dispatcher() *Dispatcher {
	return &Dispatcher{
		Tenants: func(_ context.Context, at time.Time, after tenant.ID, limit int) ([]Due, error) {
			f.mu.Lock()
			f.asked = append(f.asked, at)
			f.afters = append(f.afters, after)
			f.limits = append(f.limits, limit)
			due, err := slices.Clone(f.due), f.err
			if len(f.errs) > 0 {
				err, f.errs = f.errs[0], f.errs[1:]
			}
			f.mu.Unlock()
			if f.queried != nil {
				f.queried <- struct{}{}
			}
			return due, err
		},
		Wake: func(id tenant.ID, work Work) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.woken = append(f.woken, id)
			f.work = append(f.work, work)
			return f.known[id]
		},
		Now: func() time.Time { return now },
		Log: func(code string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.logs = append(f.logs, code)
		},
	}
}

func (f *fakeDispatch) snapshot() (logs []string, woken []tenant.ID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.logs), slices.Clone(f.woken)
}

func TestDispatcherWakesEachDueTenant(t *testing.T) {
	a, b := tenant.NewID(), tenant.NewID()
	f := &fakeDispatch{due: dueAll(a, b), known: map[tenant.ID]bool{a: true, b: true}}
	if err := f.dispatcher().RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce = %v", err)
	}
	if !slices.Equal(f.woken, []tenant.ID{a, b}) {
		t.Fatalf("woken = %v, want [A B]", f.woken)
	}
	if len(f.asked) != 1 || !f.asked[0].Equal(now) || f.limits[0] != dispatchLimit || dispatchLimit < 1 {
		t.Fatalf("Tenants asked at %v with limit %v; want once at %v with %d", f.asked, f.limits, now, dispatchLimit)
	}
	// Nothing due wakes nobody.
	f.due, f.woken = nil, nil
	if err := f.dispatcher().RunOnce(context.Background()); err != nil || len(f.woken) != 0 {
		t.Fatalf("RunOnce(nothing due) = %v, woke %v", err, f.woken)
	}
}

func TestDispatcherSkipsUnknownTenant(t *testing.T) {
	a, b := tenant.NewID(), tenant.NewID()
	// A has no local worker (its lease moved since the query): B is still woken.
	f := &fakeDispatch{due: dueAll(a, b), known: map[tenant.ID]bool{b: true}}
	if err := f.dispatcher().RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce = %v, want no error for an unknown tenant", err)
	}
	if !slices.Equal(f.woken, []tenant.ID{a, b}) {
		t.Fatalf("woken = %v, want A tried and B woken", f.woken)
	}
}

func TestDispatcherReportsAQueryFailureAndKeepsRunning(t *testing.T) {
	a := tenant.NewID()
	f := &fakeDispatch{err: errors.New("database down"), known: map[tenant.ID]bool{a: true}}
	if err := f.dispatcher().RunOnce(context.Background()); err == nil || len(f.woken) != 0 {
		t.Fatalf("RunOnce(query failed) = %v, woke %v; want the error and no wake", err, f.woken)
	}
	// Run queries at once, survives the failure and returns nil when ctx ends.
	f.queried = make(chan struct{}, 4)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.dispatcher().Run(ctx) }()
	select {
	case <-f.queried:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not query at start")
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v after stop, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after stop")
	}
}

func TestDispatcherRefusesAnIncompleteConfiguration(t *testing.T) {
	var nilDispatcher *Dispatcher
	for name, d := range map[string]*Dispatcher{
		"nil":        nilDispatcher,
		"no tenants": {Wake: func(tenant.ID, Work) bool { return true }},
		"no wake":    {Tenants: func(context.Context, time.Time, tenant.ID, int) ([]Due, error) { return nil, nil }},
	} {
		if err := d.RunOnce(context.Background()); err == nil {
			t.Errorf("%s: RunOnce accepted it", name)
		}
		if err := d.Run(context.Background()); err == nil {
			t.Errorf("%s: Run accepted it", name)
		}
	}
}

// A failed round is logged once per streak with a fixed code; Run retries at
// the next tick, wakes the due tenants once the query works, and logs the
// recovery.
func TestDispatcherRunLogsAFailureStreakAndRecoversAtTheNextTick(t *testing.T) {
	a := tenant.NewID()
	failure := errors.New("permission denied for function plainpost_due_work_tenants")
	f := &fakeDispatch{due: dueAll(a), known: map[tenant.ID]bool{a: true}, errs: []error{failure, failure}}
	d := f.dispatcher()
	d.tick = 10 * time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	deadline := time.After(5 * time.Second)
	for {
		if _, woken := f.snapshot(); len(woken) > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("Run did not recover at a later tick")
		case <-time.After(5 * time.Millisecond):
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v after stop", err)
	}
	logs, woken := f.snapshot()
	if !slices.Equal(logs, []string{DispatchFailed, DispatchRecovered}) {
		t.Fatalf("logs = %v, want one failure for the streak of two, then the recovery", logs)
	}
	if woken[0] != a {
		t.Fatalf("woken = %v, want A once the query worked", woken)
	}
	for _, code := range logs {
		if strings.Contains(code, a.String()) || strings.Contains(code, "permission") {
			t.Fatalf("log code %q carries a tenant ID or error text", code)
		}
	}
}

// Each tenant is woken for exactly the kinds due there; a row with no kind
// wakes nothing.
func TestDispatcherWakesTheKindsDue(t *testing.T) {
	a, b, c := tenant.NewID(), tenant.NewID(), tenant.NewID()
	f := &fakeDispatch{due: []Due{{Tenant: a, Work: Calendar | Events}, {Tenant: b, Work: BulkActions}, {Tenant: c}}, known: map[tenant.ID]bool{a: true, b: true, c: true}}
	if err := f.dispatcher().RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce = %v", err)
	}
	if !slices.Equal(f.woken, []tenant.ID{a, b}) || !slices.Equal(f.work, []Work{Calendar | Events, BulkActions}) {
		t.Fatalf("woken %v with %v; want A for calendar and events, B for bulk actions", f.woken, f.work)
	}
}

// TestDispatcherContinuesAfterAFullAnswer: a round whose answer filled the
// limit makes the next round start after its last tenant; a round that did
// not fill it starts the next from the beginning.
func TestDispatcherContinuesAfterAFullAnswer(t *testing.T) {
	full := make([]tenant.ID, dispatchLimit)
	for i := range full {
		full[i] = tenant.NewID()
	}
	f := &fakeDispatch{due: dueAll(full...)}
	d := f.dispatcher()
	ctx := context.Background()
	if err := d.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.due = dueAll(full[:3]...)
	f.mu.Unlock()
	if err := d.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	want := []tenant.ID{{}, full[dispatchLimit-1], {}}
	if !slices.Equal(f.afters, want) {
		t.Fatalf("rounds started after %v, want %v", f.afters, want)
	}
}

// TestDispatcherKeepsItsPlaceAfterAFailedRound: a failed round does not move
// where the next one starts.
func TestDispatcherKeepsItsPlaceAfterAFailedRound(t *testing.T) {
	full := make([]tenant.ID, dispatchLimit)
	for i := range full {
		full[i] = tenant.NewID()
	}
	f := &fakeDispatch{due: dueAll(full...)}
	d := f.dispatcher()
	ctx := context.Background()
	if err := d.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.errs = []error{errors.New("down")}
	f.mu.Unlock()
	if err := d.RunOnce(ctx); err == nil {
		t.Fatal("failed round reported no error")
	}
	if err := d.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	last := full[dispatchLimit-1]
	want := []tenant.ID{{}, last, last}
	if !slices.Equal(f.afters, want) {
		t.Fatalf("rounds started after %v, want %v", f.afters, want)
	}
}
