package clientapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// readinessProvider serves the fixture calendar and fails another collection
// with a scripted error until it is cleared.
type readinessProvider struct {
	*lifetimeProvider
	mu     sync.Mutex
	failID calendar.CalendarID
	fail   error
}

func (p *readinessProvider) Fetch(ctx context.Context, col calendar.Collection, cp string) (calendar.Batch, error) {
	p.mu.Lock()
	failing := col.ID == p.failID
	fail := p.fail
	p.mu.Unlock()
	if failing {
		if fail != nil {
			return calendar.Batch{}, fail
		}
		return calendar.Batch{Reset: true, Complete: true, Checkpoint: "other-1"}, nil
	}
	return p.lifetimeProvider.Fetch(ctx, col, cp)
}

func (p *readinessProvider) recover() {
	p.mu.Lock()
	p.fail = nil
	p.mu.Unlock()
}

// Only collections the Node can synchronize gate UID index completeness: a
// collection that fails permanently (403) is excluded, while a transient
// failure keeps the connection pending with calendar_index_pending — no
// operation, no provider write — until a later complete sync.
func TestCalendarLiveIndexReadinessIgnoresUnsyncableCollections(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fail      error
		permanent bool
	}{
		{name: "caldav-403", fail: errors.New("caldav_http_403"), permanent: true},
		{name: "transient-503", fail: errors.New("caldav_http_503")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newInvitationLifetime(t, responseICS, 0)
			ctx := context.Background()
			l.deliver(t, "ready-"+tc.name, "host@example.test", "me@example.test", strings.Replace(responseICS, "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", 1))
			ready := l.read(t, "ready-"+tc.name)
			if len(ready) != 1 || ready[0].State != "actionable" {
				t.Fatalf("invitation before the calendar was added = %+v", ready)
			}
			// A card that loaded before the new calendar appeared still holds the
			// real revision; its response must be refused with the pending code.
			revision := ready[0].Revision
			other := calendar.Collection{ID: "other-cal", Connection: l.conn.ID, ProviderID: "https://calendar.example.test/other/", Writable: true}
			if err := l.repo.PutCollections(ctx, l.account, l.conn.ID, 1, []calendar.Collection{l.col, other}); err != nil {
				t.Fatal(err)
			}
			provider := &readinessProvider{lifetimeProvider: &lifetimeProvider{calendarLiveProvider: l.provider}, failID: other.ID, fail: tc.fail}
			factory := func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }
			coordinator := calendar.NewCoordinator(l.repo, factory, newCalendarProjector(l.repo), time.Now)
			l.runtime.Coordinator = coordinator
			l.runtime.Responses.ProviderFactory = factory
			pending := func(label string) {
				t.Helper()
				invitations := l.read(t, "ready-"+tc.name)
				if len(invitations) != 1 || invitations[0].State != "unresolved" || invitations[0].Revision != calendar.InvitationIndexPending || invitations[0].CalendarEventID != nil {
					t.Fatalf("%s: pending invitation read = %+v", label, invitations)
				}
				inv := invitations[0]
				status := calendar.Participation("accepted")
				q := calendar.Command{OperationID: "pending-" + label, Connection: l.conn.ID, Generation: 1, Event: inv.Event, Invitation: inv.ID, Revision: revision, Scope: "occurrence", Response: &status}
				_, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: q})
				recorder := httptest.NewRecorder()
				writeCalendarResult(recorder, "command-result", nil, err, 1<<20)
				if !errors.Is(err, calendar.ErrIndexPending) || recorder.Code != 409 || !strings.Contains(recorder.Body.String(), `"code":"calendar_index_pending"`) {
					t.Fatalf("%s: response while the index is pending = %v (%d %s)", label, err, recorder.Code, recorder.Body.String())
				}
				if _, err := l.repo.Operation(ctx, l.account, q.OperationID); !errors.Is(err, calendar.ErrNotFound) {
					t.Fatalf("%s: pending admission created an operation: %v", label, err)
				}
			}
			// The new calendar never synchronized: existence unknown.
			pending("before-sync")
			w := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
			_, _ = coordinator.Refresh(ctx, l.account, nil, w)
			if !tc.permanent {
				pending("after-transient-failure")
				provider.recover()
				if _, err := coordinator.Refresh(ctx, l.account, nil, w); err != nil {
					t.Fatalf("recovered refresh: %v", err)
				}
			}
			invitations := l.read(t, "ready-"+tc.name)
			if len(invitations) != 1 || invitations[0].State != "actionable" {
				t.Fatalf("invitation after readiness = %+v", invitations)
			}
			admitted, err := l.respond(t, invitations[0], "ready-accept", "accepted")
			if err != nil || admitted.Calendar != "pending" {
				t.Fatalf("response after readiness = %+v, %v", admitted, err)
			}
			sender := &calendarLiveMail{}
			l.drain(t, sender)
			if op, _ := l.repo.Operation(ctx, l.account, "ready-accept"); op.Receipt.Calendar != "confirmed" || l.provider.writes != 1 || len(l.provider.resources) != 1 || len(sender.messages) != 1 {
				t.Fatalf("response after readiness: receipt=%+v writes=%d resources=%d mail=%d", op.Receipt, l.provider.writes, len(l.provider.resources), len(sender.messages))
			}
		})
	}
}

// A Google calendar the account can only see free/busy for is never synced, so
// it never holds the connection's UID index pending; the readable calendar's
// first complete sync makes invitations resolvable.
func TestCalendarLiveGoogleFreeBusyCalendarDoesNotBlockResolution(t *testing.T) {
	repo, a, box := liveClientMutationRepository(t)
	ctx := context.Background()
	conn := calendar.Connection{Account: a, ID: "10000000-0000-4000-8000-0000000000f1", Generation: 1, Kind: "google", Enabled: true, Delivery: "google", AttendeeAddress: "me@example.test", SendingMailbox: box}
	primary := calendar.Collection{ID: "me@example.test", Connection: conn.ID, ProviderID: "me@example.test", Writable: true, Scheduling: true, SyncCollection: true}
	busy := calendar.Collection{ID: "busy@group.calendar.google.com", Connection: conn.ID, ProviderID: "busy@group.calendar.google.com", SyncCollection: false, Unreadable: true}
	if err := repo.PutConnection(ctx, conn, 0); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutCollections(ctx, a, conn.ID, 1, []calendar.Collection{primary, busy}); err != nil {
		t.Fatal(err)
	}
	stored, err := repo.Collections(ctx, a, nil)
	if err != nil || len(stored) != 2 {
		t.Fatalf("collections = %+v, %v", stored, err)
	}
	for _, col := range stored {
		if col.Unreadable != (col.ID == busy.ID) {
			t.Fatalf("unreadable flag not persisted: %+v", col)
		}
	}
	v := calendar.Invitation{UID: "g-event@google.test", Organizer: "host@example.test", AttendeeAddress: "me@example.test", Method: "REQUEST"}
	if _, err := repo.ResolveInvitation(ctx, a, conn.ID, v); !errors.Is(err, calendar.ErrIndexPending) {
		t.Fatalf("resolution before the readable calendar synced = %v, want index pending", err)
	}
	event := calendar.Resource{Account: a, Connection: conn.ID, Calendar: primary.ID, Kind: "google", ProviderID: "g-event", Revision: `"g1"`, Data: []byte(`{"id":"g-event","etag":"\"g1\"","iCalUID":"g-event@google.test","status":"confirmed","organizer":{"email":"host@example.test"},"attendees":[{"email":"me@example.test","self":true,"responseStatus":"needsAction"}],"start":{"dateTime":"2026-09-15T09:00:00Z"},"end":{"dateTime":"2026-09-15T10:00:00Z"}}`)}
	if err := repo.PublishProjection(ctx, a, conn.ID, 1, primary.ID, "", &calendar.Batch{Complete: true, Resources: []calendar.Resource{event}, Checkpoint: "sync-1"}, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	match, err := repo.ResolveInvitation(ctx, a, conn.ID, v)
	if err != nil || match.ProviderID != "g-event" {
		t.Fatalf("resolution after the readable calendar synced = %+v, %v", match, err)
	}
}
