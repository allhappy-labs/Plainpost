package clientapi

import (
	"context"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"testing"
)

func TestCalendarEditRuntimeWiredAndResponsesUnavailable(t *testing.T) {
	runtime := NewCalendarRuntime(&calendarAPIStoreStub{}, nil, nil, CalendarOAuthConfig{})
	if runtime.Command == nil {
		t.Fatal("edit handler unavailable")
	}
	p := clientAPIHTTPPrincipalForPolicy()
	response := calendar.Participation("accepted")
	if _, err := runtime.Command(context.Background(), p, calendar.Command{Response: &response}); err == nil {
		t.Fatal("response not implemented")
	}
}

func TestCalendarEditReplayDoesNotRequireStaleProjection(t *testing.T) {
	s := calendarTestService()
	p := clientAPIHTTPPrincipalForPolicy()
	store := &calendarAPIStoreStub{connection: calendar.Connection{ID: "10000000-0000-4000-8000-000000000001", Account: p.AccountID, Generation: 1, Enabled: true}}
	s.calendar.Store = store
	s.calendar.Command = func(context.Context, sessionauth.Principal, calendar.Command) (calendar.Receipt, error) {
		return calendar.Receipt{Calendar: "confirmed"}, nil
	}
	q := calendar.Command{OperationID: "op", Connection: store.connection.ID, Generation: 1, Event: "opaque", Revision: "v1", Scope: "occurrence", Edit: &calendar.Edit{Title: "Changed"}}
	r, err := s.SubmitCalendar(context.Background(), p, CalendarCommandRequest{Command: q})
	if err != nil || r.Receipt.Calendar != "confirmed" {
		t.Fatal(r, err)
	}
}
