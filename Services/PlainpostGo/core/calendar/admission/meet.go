package admission

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// MeetDeadline bounds all of one catalog read's Google calls.
var MeetDeadline = 8 * time.Second

const (
	calendarMeetFresh    = 5 * time.Minute
	calendarMeetRetry    = 30 * time.Second
	calendarMeetParallel = 4
)

// MeetCache holds which calendars of Google connections offer Meet. Its zero
// value is ready; without Providers every connection offers no Meet.
type MeetCache struct {
	// Providers opens a connection's provider to read Google's calendar list.
	Providers calendar.ProviderFactory
	meetMu    sync.Mutex
	meet      map[calendarMeetKey]calendarMeetEntry
}

// Meets is which calendars of the Google connections offer Meet. The catalog
// is stored at setup and never refreshed, so this reads Google's calendar list, held
// briefly: a catalog read is frequent, and admission rechecks anyway. All reads share
// one deadline, well inside the client's 20-second request timeout, and a calendar
// offers no Meet until Google has answered.
func (r *MeetCache) Meets(ctx context.Context, rows []calendar.Connection) map[calendar.ConnectionID]map[string]bool {
	out := make(map[calendar.ConnectionID]map[string]bool, len(rows))
	if r.Providers == nil {
		return out
	}
	bounded, cancel := context.WithTimeout(ctx, MeetDeadline)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, calendarMeetParallel)
	for _, c := range rows {
		if c.Kind != "google" || !c.Enabled {
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			// FFI-1: a panic reading Google's calendar list offers no Meet for that connection, as no answer does.
			var meet map[string]bool
			_ = safego.Guard("calendar admission: meet", safego.FaultFrom(ctx), func() error {
				meet = r.calendarMeetFor(bounded, c)
				return nil
			})
			mu.Lock()
			out[c.ID] = meet
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

func (r *MeetCache) calendarMeetFor(ctx context.Context, c calendar.Connection) map[string]bool {
	if r.Providers == nil || c.Kind != "google" || !c.Enabled {
		return nil
	}
	key := calendarMeetKey{c.Account, c.ID}
	now := time.Now()
	r.meetMu.Lock()
	entry, known := r.meet[key]
	r.meetMu.Unlock()
	if known && entry.generation == c.Generation && now.Before(entry.until) {
		return entry.calendars
	}
	next := calendarMeetEntry{generation: c.Generation, until: now.Add(calendarMeetRetry)}
	if known && entry.generation == c.Generation {
		next.calendars = entry.calendars
	}
	if provider, err := r.Providers(ctx, c); err == nil {
		if cols, err := provider.Collections(ctx); err == nil {
			next.until = now.Add(calendarMeetFresh)
			next.calendars = make(map[string]bool, len(cols))
			for _, col := range cols {
				next.calendars[col.ProviderID] = col.Meet
			}
		}
	}
	// A cancelled client says nothing about Meet: hold nothing. The shared deadline
	// expiring is a slow Google: hold the short retry, or each read waits it out again.
	if errors.Is(ctx.Err(), context.Canceled) {
		return next.calendars
	}
	r.meetMu.Lock()
	if r.meet == nil {
		r.meet = map[calendarMeetKey]calendarMeetEntry{}
	}
	r.meet[key] = next
	r.meetMu.Unlock()
	return next.calendars
}

// Forget drops a disconnected connection's answer.
func (r *MeetCache) Forget(a identity.AccountID, id calendar.ConnectionID) {
	r.meetMu.Lock()
	delete(r.meet, calendarMeetKey{a, id})
	r.meetMu.Unlock()
}

type calendarMeetKey struct {
	account    identity.AccountID
	connection calendar.ConnectionID
}

type calendarMeetEntry struct {
	generation uint64
	until      time.Time
	calendars  map[string]bool
}
