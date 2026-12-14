package clientapi

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The provider is the only external fake. Repository publication, command
// admission, receipts, projection invalidation and coordinator refresh are real.
type recoveryProvider struct {
	calendar.Provider
	mu      sync.Mutex
	current calendar.Resource
	col     calendar.Collection
	writes  int
}

func (p *recoveryProvider) Collections(context.Context) ([]calendar.Collection, error) {
	return []calendar.Collection{p.col}, nil
}
func (p *recoveryProvider) Get(_ context.Context, _ calendar.Collection, id string) (calendar.Resource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id != p.current.ProviderID {
		return calendar.Resource{}, calendar.ErrNotFound
	}
	return p.current, nil
}
func (p *recoveryProvider) Fetch(context.Context, calendar.Collection, string) (calendar.Batch, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return calendar.Batch{Resources: []calendar.Resource{p.current}, Complete: true, Checkpoint: p.current.Revision}, nil
}
func (p *recoveryProvider) Put(_ context.Context, _ calendar.Collection, r calendar.Resource, expected string) (calendar.Resource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current.Revision != expected {
		return calendar.Resource{}, calendar.ErrConflict
	}
	p.writes++
	p.current = r
	p.current.Revision = "v2"
	return p.current, nil
}

// Interrupt after the original-window batch really committed. Publication has
// removed the moved event's mapping, before the separate new-window projection.
type interruptedEditStore struct {
	calendar.Store
	fail             bool
	stopConfirmation calendar.StepState
}

func (s *interruptedEditStore) AdvanceOperation(ctx context.Context, a identity.AccountID, id string, prior, next calendar.Receipt) error {
	if next.Calendar == "confirmed" && s.stopConfirmation != "" {
		if s.stopConfirmation == "uncertain" {
			uncertain := prior
			uncertain.Calendar = "uncertain"
			if err := s.Store.AdvanceOperation(ctx, a, id, prior, uncertain); err != nil {
				return err
			}
		}
		return errors.New("interrupted before confirmation")
	}
	return s.Store.AdvanceOperation(ctx, a, id, prior, next)
}
func (s *interruptedEditStore) PublishProjection(ctx context.Context, a identity.AccountID, c calendar.ConnectionID, g uint64, id calendar.CalendarID, cp string, b *calendar.Batch, at time.Time, events []calendar.Event) error {
	if err := s.Store.PublishProjection(ctx, a, c, g, id, cp, b, at, events); err != nil {
		return err
	}
	if s.fail && b != nil {
		return errors.New("interrupted after old-window commit")
	}
	return nil
}
func TestCalendarLiveMovedEditRecoversAfterProjectionRemoval(t *testing.T) {
	for _, state := range []calendar.StepState{"confirmed", "in_flight", "uncertain"} {
		t.Run(string(state), func(t *testing.T) { testCalendarLiveMovedEditRecovery(t, state) })
	}
}
func testCalendarLiveMovedEditRecovery(t *testing.T, state calendar.StepState) {
	repo, a, _ := liveClientMutationRepository(t)
	ctx := context.Background()
	conn := calendar.Connection{Account: a, ID: "10000000-0000-4000-8000-000000000099", Generation: 1, Kind: "caldav", Enabled: true, Delivery: "email"}
	col := calendar.Collection{ID: "recovery-calendar", Connection: conn.ID, ProviderID: "https://calendar.example.test/private/", Timezone: "UTC", Writable: true}
	if err := repo.PutConnection(ctx, conn, 0); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutCollections(ctx, a, conn.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	provider := &recoveryProvider{col: col, current: calendar.Resource{Account: a, Connection: conn.ID, Calendar: col.ID, Kind: "caldav", ProviderID: col.ProviderID + "event.ics", Revision: "v1", Data: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:recovery-event\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nSUMMARY:Original\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}}
	project := func(ctx context.Context, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
		doc, err := ical.Decode(r.Data)
		if err != nil {
			return nil, err
		}
		events, err := ical.Project(ctx, doc, calendar.EventKey{Account: a, Connection: conn.ID, Calendar: col.ID, ProviderID: r.ProviderID}, w)
		for i := range events {
			events[i].Revision = r.Revision
		}
		return events, err
	}
	factory := func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }
	store := &interruptedEditStore{Store: repo}
	runtime := &CalendarRuntime{Store: store, Setup: repo, Coordinator: calendar.NewCoordinator(store, factory, project, time.Now)}
	runtime.Responses = &calendar.ResponseService{Store: store, Authority: func(context.Context, identity.AccountID, uint64, calendar.Connection, bool) error { return nil }}
	wireCalendarEdits(runtime, factory)
	completeCalendarOwners(runtime)
	service := calendarTestService()
	service.calendar = runtime
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.AccountID = a
	w := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	initial, err := runtime.Coordinator.Refresh(ctx, a, []calendar.CalendarID{col.ID}, w)
	if err != nil || len(initial.Events) != 1 {
		t.Fatal(initial, err)
	}
	event := initial.Events[0]
	q := calendar.Command{OperationID: "moved-operation", Connection: conn.ID, Generation: 1, Event: event.ID, Revision: event.Revision, Scope: "occurrence", Edit: &calendar.Edit{Title: "Moved", Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-11-15T09:00:00Z", Timezone: "UTC"}, End: calendar.CalendarTime{Kind: "date_time", Value: "2026-11-15T10:00:00Z", Timezone: "UTC"}}}
	store.fail = true
	if state != "confirmed" {
		store.stopConfirmation = state
	}
	if _, err = service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: q}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatal("expected interrupted refresh", err)
	}
	if state != "confirmed" {
		if _, err = runtime.Coordinator.Refresh(ctx, a, []calendar.CalendarID{col.ID}, w); err == nil {
			t.Fatal("expected old-window refresh interruption")
		}
	}
	if _, _, err = repo.EventResource(ctx, a, event.ID); !errors.Is(err, calendar.ErrNotFound) {
		t.Fatal("old-window publication did not remove mapping", err)
	}
	original, err := repo.Operation(ctx, a, q.OperationID)
	if err != nil || original.Receipt.Calendar != state {
		t.Fatal(original, err)
	}
	if original.ResolvedEvent == nil || original.ResolvedEvent.Key.ProviderID != provider.current.ProviderID || original.ResolvedEvent.Revision != "v1" || original.ResolvedEvent.Start.Value != "2026-09-14T09:00:00Z" {
		t.Fatal("admission did not freeze resource identity", original)
	}
	// A new intent still cannot resolve a vanished projection, even for the same ID.
	freshIntent := q
	freshIntent.OperationID = "different-operation"
	if _, err = service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: freshIntent}); ProblemCategory(err) != ProblemConflict {
		t.Fatal("new intent bypassed projection conflict", err)
	}
	// Recreate all service/coordinator instances to exclude in-memory recovery.
	recovered := calendarTestService()
	next := &CalendarRuntime{Store: repo, Setup: repo, Coordinator: calendar.NewCoordinator(repo, factory, project, time.Now)}
	next.Responses = &calendar.ResponseService{Store: repo, Authority: func(context.Context, identity.AccountID, uint64, calendar.Connection, bool) error { return nil }}
	wireCalendarEdits(next, factory)
	completeCalendarOwners(next)
	recovered.calendar = next
	expected := original.Receipt
	expected.Calendar = "confirmed"
	expected.Revision = "v2"
	result, err := recovered.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: q})
	if err != nil || result.Receipt != expected {
		t.Fatalf("lost original receipt on replay: got=%+v want=%+v err=%v", result.Receipt, expected, err)
	}
	actual, _, err := repo.EventResource(ctx, a, event.ID)
	if err != nil || actual.Title != "Moved" || actual.Start.Value != "2026-11-15T09:00:00Z" || actual.Revision != "v2" {
		t.Fatal("moved event was not republished", actual, err)
	}
	final, err := repo.Operation(ctx, a, q.OperationID)
	if err != nil || final.Digest != original.Digest || string(final.RequestBody) != string(original.RequestBody) || final.Receipt != expected {
		t.Fatal("immutable operation drift", final, err)
	}
	if provider.writes != 1 {
		t.Fatal("provider write repeated", provider.writes)
	}
	changed := q
	edited := *q.Edit
	edited.Title = "Changed intent"
	changed.Edit = &edited
	if _, err = recovered.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: changed}); ProblemCategory(err) != ProblemConflict {
		t.Fatal("changed admitted body accepted", err)
	}
	foreign := principal
	foreign.AccountID, _ = identity.ParseAccountID("20000000-0000-4000-8000-000000000001")
	if _, err = recovered.SubmitCalendar(ctx, foreign, CalendarCommandRequest{Command: q}); ProblemCategory(err) != ProblemConflict {
		t.Fatal("foreign account replay accepted", err)
	}
	stale := q
	stale.Generation = 2
	if _, err = recovered.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: stale}); ProblemCategory(err) != ProblemConflict {
		t.Fatal("generation replay accepted", err)
	}
	if err = repo.Disconnect(ctx, a, conn.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err = recovered.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: q}); ProblemCategory(err) != ProblemConflict {
		t.Fatal("disconnected replay accepted", err)
	}
	if provider.writes != 1 {
		t.Fatal("disconnected write", provider.writes)
	}
}
