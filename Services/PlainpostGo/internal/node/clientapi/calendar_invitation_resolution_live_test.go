package clientapi

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The invitation identity (sha of organizer/UID/recurrence) never equals the
// provider-scoped stored event ID; the read resolves the projected event.
func TestCalendarLiveInvitationReadResolvesStoredEventAndDetails(t *testing.T) {
	f := newCalendarLiveFixture(t, "me@example.test", responseICS, 14)
	ctx := context.Background()
	delta := mail.ProviderDelta{LogicalMailbox: f.conn.SendingMailbox, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, Revision: 1, Cursor: "c", Messages: []mail.Message{{ID: "resolve-message", ThreadID: "resolve-thread", From: []mail.Address{{Mailbox: "host@example.test"}}, To: []mail.Address{{Mailbox: "me@example.test"}}, ReceivedAt: time.Now()}}, Memberships: []mail.Membership{{LogicalMailbox: f.conn.SendingMailbox, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "1", MessageID: "resolve-message"}}}
	if _, e := f.repo.CommitProjectionDelta(ctx, f.account, delta); e != nil {
		t.Fatal(e)
	}
	parsed, e := ical.ParseInvitations([]byte(responseICS))
	if e != nil {
		t.Fatal(e)
	}
	inv := parsed[0]
	inv.ID, inv.Event, inv.MessageID, inv.State, inv.AttendeeAddress, inv.Method = "resolve-invite", "invitation-identity", "resolve-message", "actionable", f.conn.AttendeeAddress, "REQUEST"
	if e = f.repo.UpsertInvitations(ctx, f.account, inv.MessageID, []calendar.Invitation{inv}); e != nil {
		t.Fatal(e)
	}
	f.runtime.Invitations = func(ctx context.Context, p sessionauth.Principal, ids []string) ([]calendar.Invitation, error) {
		return f.repo.Invitations(ctx, p.AccountID, ids)
	}
	provider := &lifetimeProvider{calendarLiveProvider: f.provider}
	f.runtime.Coordinator = calendar.NewCoordinator(f.repo, func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }, newCalendarProjector(f.repo), time.Now)
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.AccountID = f.account
	read := func() CalendarInvitation {
		t.Helper()
		result, err := f.service.CalendarInvitations(ctx, principal, CalendarInvitationReadRequest{MessageIDs: []string{"resolve-message"}})
		if err != nil || len(result.Invitations) != 1 {
			t.Fatal(result, err)
		}
		raw, err := encodeCalendarFamily("invitation-read-result", result)
		var decoded CalendarInvitationReadResult
		if err != nil || decodeCalendarFamily(raw, "invitation-read-result", &decoded) != nil {
			t.Fatalf("wire round trip failed: %s %v", raw, err)
		}
		return result.Invitations[0]
	}
	got := read()
	if got.CalendarEventID == nil || *got.CalendarEventID == got.Event {
		t.Fatalf("stored event not resolved: identity=%s resolved=%v", got.Event, got.CalendarEventID)
	}
	if got.Title != "Original" || got.Start == nil || got.Start.Value != "2026-09-14T09:00:00Z" || got.End == nil || got.End.Value != "2026-09-14T10:00:00Z" || got.MeetingURL != nil {
		t.Fatalf("payload details = %+v start=%v end=%v", got, got.Start, got.End)
	}
	if _, err := f.service.CalendarEvent(ctx, principal, CalendarEventRequest{EventID: string(got.Event)}); err == nil {
		t.Fatal("invitation identity unexpectedly names a stored event")
	}
	if event, err := f.service.CalendarEvent(ctx, principal, CalendarEventRequest{EventID: string(*got.CalendarEventID)}); err != nil || event.Event.ID != string(*got.CalendarEventID) || event.Event.Title != "Original" || event.Event.ThreadID != "resolve-thread" {
		t.Fatal("resolved event is not readable", event, err)
	}

	// A second projected copy of the same identity is ambiguous: never guessed.
	copyResource := f.source
	copyResource.ProviderID = f.col.ProviderID + "copy.ics"
	doc, e := ical.Decode(copyResource.Data)
	if e != nil {
		t.Fatal(e)
	}
	w := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	copies, e := ical.Project(ctx, doc, calendar.EventKey{Account: f.account, Connection: f.conn.ID, Calendar: f.col.ID, ProviderID: copyResource.ProviderID}, w)
	if e != nil || len(copies) != 1 {
		t.Fatal(copies, e)
	}
	copies[0].ID, copies[0].Revision = "response-event-copy", copyResource.Revision
	if e = f.repo.PublishProjection(ctx, f.account, f.conn.ID, 1, f.col.ID, "first", &calendar.Batch{Complete: true, Resources: []calendar.Resource{f.source, copyResource}, Checkpoint: "second"}, time.Now(), []calendar.Event{f.event, copies[0]}); e != nil {
		t.Fatal(e)
	}
	if got = read(); got.CalendarEventID != nil {
		t.Fatalf("ambiguous identity resolved to %s", *got.CalendarEventID)
	}
	if got.Title != "Original" {
		t.Fatal("details must not depend on resolution")
	}
}

func TestCalendarOperationReadReportsUnknownSeparately(t *testing.T) {
	s := calendarTestService()
	store := &operationReadStore{calendarAPIStoreStub: calendarAPIStoreStub{}, known: map[string]calendar.OperationRecord{}}
	p := clientAPIHTTPPrincipalForPolicy()
	store.known["known"] = calendar.OperationRecord{Account: p.AccountID, Receipt: calendar.Receipt{OperationID: "known", Owner: "email", Calendar: "pending", Delivery: "pending", Event: "e", Revision: "r"}}
	s.calendar.Store = store
	result, err := s.CalendarReceipts(context.Background(), p, CalendarOperationReadRequest{OperationIDs: []string{"known", "never-admitted"}})
	if err != nil || len(result.Receipts) != 1 || len(result.UnknownOperationIDs) != 1 || result.UnknownOperationIDs[0] != "never-admitted" {
		t.Fatal(result, err)
	}
	raw, err := encodeCalendarFamily("operation-read-result", result)
	var decoded CalendarOperationReadResult
	if err != nil || decodeCalendarFamily(raw, "operation-read-result", &decoded) != nil {
		t.Fatal("unknown-operation wire", string(raw), err)
	}
	// Any other durable/authority failure remains a problem, not "unknown".
	store.failure = calendar.ErrTrustChanged
	if _, err := s.CalendarReceipts(context.Background(), p, CalendarOperationReadRequest{OperationIDs: []string{"known"}}); err == nil {
		t.Fatal("trust failure reported as a receipt read")
	}
	foreign := p
	foreign.AccountID = identity.AccountID{7}
	store.failure = nil
	store.known["foreign"] = calendar.OperationRecord{Account: foreign.AccountID}
	if _, err := s.CalendarReceipts(context.Background(), p, CalendarOperationReadRequest{OperationIDs: []string{"foreign"}}); err == nil {
		t.Fatal("account mismatch reported as known")
	}
}

type operationReadStore struct {
	calendarAPIStoreStub
	known   map[string]calendar.OperationRecord
	failure error
}

func (s *operationReadStore) Operation(_ context.Context, _ identity.AccountID, id string) (calendar.OperationRecord, error) {
	if s.failure != nil {
		return calendar.OperationRecord{}, s.failure
	}
	record, ok := s.known[id]
	if !ok {
		return calendar.OperationRecord{}, calendar.ErrNotFound
	}
	return record, nil
}

func TestCalendarInvitationReadResolutionScopeAndAmbiguity(t *testing.T) {
	p := clientAPIHTTPPrincipalForPolicy()
	payload := []byte(responseICS)
	parsed, err := ical.ParseInvitations(payload)
	if err != nil {
		t.Fatal(err)
	}
	inv := parsed[0]
	inv.ID, inv.Event, inv.MessageID, inv.State, inv.AttendeeAddress, inv.Method = "i", "invitation-identity", "m", "actionable", "me@example.test", "REQUEST"
	for name, tc := range map[string]struct {
		connections []calendar.Connection
		matches     map[calendar.ConnectionID]string
		conflict    bool
		want        string
	}{
		"single":              {connections: []calendar.Connection{{ID: "a", Account: p.AccountID, Enabled: true, AttendeeAddress: "ME@example.test"}}, matches: map[calendar.ConnectionID]string{"a": "stored"}, want: "projected-stored"},
		"two connections":     {connections: []calendar.Connection{{ID: "a", Account: p.AccountID, Enabled: true, AttendeeAddress: "me@example.test"}, {ID: "b", Account: p.AccountID, Enabled: true, AttendeeAddress: "me@example.test"}}, matches: map[calendar.ConnectionID]string{"a": "stored", "b": "other"}},
		"ambiguous in store":  {connections: []calendar.Connection{{ID: "a", Account: p.AccountID, Enabled: true, AttendeeAddress: "me@example.test"}}, conflict: true},
		"other attendee":      {connections: []calendar.Connection{{ID: "a", Account: p.AccountID, Enabled: true, AttendeeAddress: "someone@example.test"}}, matches: map[calendar.ConnectionID]string{"a": "stored"}},
		"disabled connection": {connections: []calendar.Connection{{ID: "a", Account: p.AccountID, AttendeeAddress: "me@example.test"}}, matches: map[calendar.ConnectionID]string{"a": "stored"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := calendarTestService()
			store := &resolutionStore{connections: tc.connections, matches: tc.matches, conflict: tc.conflict}
			s.calendar.Store = store
			s.calendar.Coordinator = resolutionProjector{}
			s.calendar.Invitations = func(context.Context, sessionauth.Principal, []string) ([]calendar.Invitation, error) {
				return []calendar.Invitation{inv}, nil
			}
			result, err := s.CalendarInvitations(context.Background(), p, CalendarInvitationReadRequest{MessageIDs: []string{"m"}})
			if err != nil || len(result.Invitations) != 1 {
				t.Fatal(result, err)
			}
			got := result.Invitations[0].CalendarEventID
			if tc.want == "" && got != nil || tc.want != "" && (got == nil || string(*got) != tc.want) {
				t.Fatalf("calendarEventID = %v, want %q", got, tc.want)
			}
			if result.Invitations[0].Title != "Original" || result.Invitations[0].Event != "invitation-identity" {
				t.Fatal("details or invitation identity lost", result.Invitations[0])
			}
			if tc.want != "" && store.linked != 1 {
				t.Fatalf("resolved invitation was not linked: %d", store.linked)
			}
		})
	}
}

type resolutionStore struct {
	calendarAPIStoreStub
	connections []calendar.Connection
	matches     map[calendar.ConnectionID]string
	conflict    bool
	linked      int
}

func (s *resolutionStore) Connections(context.Context, identity.AccountID) ([]calendar.Connection, error) {
	return s.connections, nil
}
func (s *resolutionStore) ResolveInvitation(_ context.Context, _ identity.AccountID, c calendar.ConnectionID, _ calendar.Invitation) (calendar.InvitationMatch, error) {
	if s.conflict {
		return calendar.InvitationMatch{}, calendar.ErrConflict
	}
	if provider, ok := s.matches[c]; ok {
		return calendar.InvitationMatch{Connection: c, Calendar: "cal", ProviderID: provider}, nil
	}
	return calendar.InvitationMatch{}, calendar.ErrNotFound
}
func (s *resolutionStore) LinkInvitation(context.Context, identity.AccountID, calendar.InvitationMatch, calendar.Invitation) error {
	s.linked++
	return nil
}
func (s *resolutionStore) UIDResources(context.Context, identity.AccountID, calendar.ConnectionID, calendar.CalendarID, string) ([]calendar.Resource, error) {
	return nil, nil
}

type resolutionProjector struct{ calendarWindowReader }

func (resolutionProjector) ProjectInvitationEvent(_ context.Context, _ identity.AccountID, match calendar.InvitationMatch, _ string, _ *time.Time) (calendar.EventID, error) {
	return calendar.EventID("projected-" + match.ProviderID), nil
}
