package clientapi

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

func calendarTestService() *Service {
	p := clientAPIHTTPPrincipalForPolicy()
	return &Service{currentAuthority: currentAuthorityLoaderStub{state: accounttrust.Head{Checkpoint: trust.TrustCheckpoint{Epoch: p.TrustEpoch, Revision: 1}, CommitWire: []byte("verified")}}, calendar: completeCalendarOwners(&CalendarRuntime{Store: &calendarAPIStoreStub{}})}
}
func TestCalendarCurrentAuthorityAndForeignConnection(t *testing.T) {
	s := calendarTestService()
	p := clientAPIHTTPPrincipalForPolicy()
	p.TrustEpoch++
	if _, err := s.CalendarConnections(context.Background(), p); err == nil {
		t.Fatal("stale principal accepted")
	}
	p = clientAPIHTTPPrincipalForPolicy()
	if _, err := s.DisconnectCalendar(context.Background(), p, CalendarDisconnectCommand{OperationID: "x", ConnectionID: "10000000-0000-4000-8000-000000000001", ExpectedGeneration: 1}); err == nil {
		t.Fatal("foreign connection accepted")
	}
	if _, err := s.CalendarCapabilities(context.Background(), sessionauth.Principal{}); err == nil {
		t.Fatal("empty principal accepted")
	}
}
func TestCalendarCommandsUnavailableAfterScopeValidation(t *testing.T) {
	s := calendarTestService()
	p := clientAPIHTTPPrincipalForPolicy()
	store := &calendarAPIStoreStub{connection: calendar.Connection{ID: "10000000-0000-4000-8000-000000000001", Account: p.AccountID, Generation: 1, Enabled: true}}
	s.calendar.Store = store
	s.calendar.Setup = store
	command := calendar.Command{OperationID: "op", Connection: store.connection.ID, Generation: 1, Event: "e", Revision: "r", Scope: "series", Edit: &calendar.Edit{Title: "edit"}}
	_, err := s.SubmitCalendar(context.Background(), p, CalendarCommandRequest{Command: command})
	if err == nil {
		t.Fatal("unwired write claimed success")
	}
}
func TestCalendarWindowPaginationNeverDropsDenseWeek(t *testing.T) {
	w := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	snapshot := CalendarWindowResult{Window: w, Coverage: "complete", RefreshedAt: "2026-09-13T00:00:00Z", Failures: map[string]string{}, Events: []CalendarEvent{}}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		// Every page must remain a schema-valid window result.
		at := calendar.CalendarTime{Kind: "date_time", Value: "2026-09-14T09:00:00Z", Timezone: "UTC"}
		snapshot.Events = append(snapshot.Events, CalendarEvent{ID: id, ConnectionID: "10000000-0000-4000-8000-000000000001", CalendarID: "cal", Start: at, End: at, Notes: strings.Repeat("x", 1<<20)})
	}
	p := clientAPIHTTPPrincipalForPolicy()
	request := CalendarWindowRequest{Window: w}
	first, err := paginateCalendar(snapshot, request, p)
	if err != nil || first.NextCursor == "" || len(first.Events) == 0 {
		t.Fatal("dense page", err)
	}
	raw, err := encodeCalendarFamily("window-result", first)
	if err != nil || len(raw) > CalendarWindowBytes {
		t.Fatal("page bound", err)
	}
	request.Cursor = first.NextCursor
	second, err := paginateCalendar(snapshot, request, p)
	if err != nil || len(first.Events)+len(second.Events) != 9 || second.NextCursor != "" {
		t.Fatal("pagination dropped events", err)
	}
	p.TrustEpoch++
	if _, err = paginateCalendar(snapshot, request, p); err == nil {
		t.Fatal("cursor crossed authority")
	}
}

type calendarAPIStoreStub struct {
	calendar.Store
	calendar.SetupStore
	connection calendar.Connection
}

func (s *calendarAPIStoreStub) Connections(context.Context, identity.AccountID) ([]calendar.Connection, error) {
	if s.connection.ID == "" {
		return []calendar.Connection{}, nil
	}
	return []calendar.Connection{s.connection}, nil
}
func (s *calendarAPIStoreStub) CalendarEvent(_ context.Context, a identity.AccountID, id calendar.EventID) (calendar.Event, error) {
	return calendar.Event{ID: id, Key: calendar.EventKey{Account: a, Connection: s.connection.ID, Calendar: "cal"}, Revision: "r"}, nil
}

func TestCalendarConnectionsReturnOpaqueCatalogAndRedactProviderCoordinates(t *testing.T) {
	s := calendarTestService()
	p := clientAPIHTTPPrincipalForPolicy()
	store := &calendarAPIStoreStub{connection: calendar.Connection{ID: "10000000-0000-4000-8000-000000000001", Account: p.AccountID, Generation: 1, Kind: "google", Endpoint: "https://private.test/resource", Username: "private-login", Delivery: "google", Enabled: true}}
	s.calendar.Store = store
	result, err := s.CalendarConnections(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Connections) != 1 || len(result.Connections[0].Calendars) != 1 || result.Connections[0].Calendars[0].ID != "opaque-calendar" {
		t.Fatal("catalog missing")
	}
	raw, err := encodeCalendarFamily("connections-result", result)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"provider-private", "private.test", "private-login", "accountID", "providerID"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("provider coordinate leaked", secret)
		}
	}
}
func (s *calendarAPIStoreStub) Collections(context.Context, identity.AccountID, []calendar.CalendarID) ([]calendar.Collection, error) {
	return []calendar.Collection{{ID: "opaque-calendar", Connection: s.connection.ID, ProviderID: "provider-private", Name: "Work", Timezone: "UTC", Writable: true}}, nil
}

type calendarCatalogStub struct {
	calendarAPIStoreStub
	collections []calendar.Collection
}

func (s *calendarCatalogStub) Collections(context.Context, identity.AccountID, []calendar.CalendarID) ([]calendar.Collection, error) {
	return s.collections, nil
}

// Provider catalog metadata is display-only; the Node fits it to the closed
// nativeCollection schema so one unusual calendar cannot fail the whole read.
func TestCalendarConnectionsFitClosedCollectionSchema(t *testing.T) {
	s := calendarTestService()
	p := clientAPIHTTPPrincipalForPolicy()
	connection := calendar.Connection{ID: "10000000-0000-4000-8000-000000000001", Account: p.AccountID, Generation: 1, Kind: "caldav", Delivery: "email", Enabled: true}
	vtimezone := "BEGIN:VCALENDAR\r\nPRODID:-//test//EN\r\nBEGIN:VTIMEZONE\r\nTZID:Europe/Zurich\r\nBEGIN:STANDARD\r\nDTSTART:19701025T030000\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\nEND:VCALENDAR\r\n"
	s.calendar.Store = &calendarCatalogStub{calendarAPIStoreStub: calendarAPIStoreStub{connection: connection}, collections: []calendar.Collection{
		{ID: "vtimezone", Connection: connection.ID, ProviderID: "/a/", Name: "Work", Color: "#112233FF", Timezone: vtimezone},
		{ID: "windows", Connection: connection.ID, ProviderID: "/b/", Name: strings.Repeat("é", 600), Color: strings.Repeat("#", 65), Timezone: "W. Europe Standard Time"},
		{ID: "iana", Connection: connection.ID, ProviderID: "/c/", Name: "Offsets", Color: "", Timezone: "Etc/GMT+5"},
	}}
	result, err := s.CalendarConnections(context.Background(), p)
	if err != nil || len(result.Connections) != 1 || len(result.Connections[0].Calendars) != 3 {
		t.Fatalf("catalog = %+v %v", result, err)
	}
	got := result.Connections[0].Calendars
	if got[0].Timezone != "Europe/Zurich" || got[0].Color != "#112233FF" {
		t.Fatalf("VTIMEZONE collection = %+v", got[0])
	}
	if got[1].Timezone != "" || got[1].Color != "" || utf8.RuneCountInString(got[1].Name) != 512 {
		t.Fatalf("unrepresentable collection metadata = %q %q %d", got[1].Timezone, got[1].Color, utf8.RuneCountInString(got[1].Name))
	}
	if got[2].Timezone != "Etc/GMT+5" {
		t.Fatalf("IANA offset zone = %q", got[2].Timezone)
	}
	if _, err := encodeCalendarFamily("connections-result", result); err != nil {
		t.Fatalf("catalog does not satisfy the closed schema: %v", err)
	}
}

type currentAuthorityLoaderStub struct{ state accounttrust.Head }

func (stub currentAuthorityLoaderStub) Load(context.Context) (accounttrust.Head, error) {
	return stub.state, nil
}
