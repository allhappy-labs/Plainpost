package clientapi

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func createForTest(repeat string) *calendar.Create {
	return &calendar.Create{Calendar: "me@example.test", Title: "Planning", Repeat: repeat, Guests: []string{}, Conference: "none",
		Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T09:30:00", Timezone: "Europe/Zurich"},
		End:   calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T10:00:00", Timezone: "Europe/Zurich"}}
}

type createRoutingStore struct{ calendarAPIStoreStub }

func (*createRoutingStore) Operation(context.Context, identity.AccountID, string) (calendar.OperationRecord, error) {
	return calendar.OperationRecord{}, calendar.ErrNotFound
}

func TestRuntimeRoutesCreateToCreateService(t *testing.T) {
	runtime := NewCalendarRuntime(&createRoutingStore{}, nil, nil, CalendarOAuthConfig{})
	if runtime.Worker.InspectCreate == nil || runtime.Worker.RefreshCreate == nil {
		t.Fatal("worker can't finish a create")
	}
	runtime.Responses.Authority = func(context.Context, identity.AccountID, uint64, calendar.Connection, bool) error { return nil }
	p := clientAPIHTTPPrincipalForPolicy()
	create := createForTest("none")
	command := calendar.Command{OperationID: "op", Connection: "10000000-0000-4000-8000-000000000001", Generation: 1, Scope: "occurrence", Create: create}
	_, err := runtime.Command(context.Background(), p, command)
	// The stub store holds no such connection: the create service looked for it,
	// where the edit service would have refused a command without an edit.
	if !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatalf("create went elsewhere: %v", err)
	}
}
