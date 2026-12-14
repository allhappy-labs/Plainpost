package clientapi

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type calendarManyConnectionsStub struct {
	calendarAPIStoreStub
	rows []calendar.Connection
}

func (s *calendarManyConnectionsStub) Connections(context.Context, identity.AccountID) ([]calendar.Connection, error) {
	return s.rows, nil
}

func calendarCatalogRows(p identity.AccountID, disabled, enabled int) []calendar.Connection {
	rows := []calendar.Connection{}
	for i := 0; i < disabled+enabled; i++ {
		rows = append(rows, calendar.Connection{ID: calendar.ConnectionID(fmt.Sprintf("10000000-0000-4000-8000-%012d", i)), Account: p, Generation: 2, Kind: "caldav", Delivery: "email", Enabled: i >= disabled})
	}
	return rows
}

// Terminal disconnected and superseded setup rows never crowd the catalog out
// of its closed 200-connection bound.
func TestCalendarConnectionsOmitTerminalRowsBeyondBound(t *testing.T) {
	s := calendarTestService()
	p := clientAPIHTTPPrincipalForPolicy()
	store := &calendarManyConnectionsStub{rows: calendarCatalogRows(p.AccountID, 201, 1)}
	s.calendar.Store = store
	result, err := s.CalendarConnections(context.Background(), p)
	if err != nil {
		t.Fatalf("catalog read with 201 terminal rows = %v", err)
	}
	if len(result.Connections) != 1 || result.Connections[0].ID != string(store.rows[201].ID) || !result.Connections[0].Enabled {
		t.Fatalf("catalog has %d connections, want only the active one", len(result.Connections))
	}
	if _, err := encodeCalendarFamily("connections-result", result); err != nil {
		t.Fatal(err)
	}
	// An account at the bound admits no further connection creation.
	store.rows = calendarCatalogRows(p.AccountID, 5, calendar.MaxCatalogConnections)
	secret := &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}
	setup := &calendarSetupStoreStub{}
	s.calendar.Setup, s.calendar.Secrets = setup, secret
	prepares := 0
	s.calendar.Prepare = func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
		prepares++
		return CalendarPreparedSetup{}, nil
	}
	q := CalendarConnectionCommand{OperationID: "over-bound", Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
	if _, err := s.ConfigureCalendar(context.Background(), p, q); ProblemCategory(err) != ProblemConflict || prepares != 0 || setup.record.OperationID != "" {
		t.Fatalf("connection creation over the catalog bound = %v prepares=%d record=%+v", err, prepares, setup.record)
	}
}

type calendarLimitSetupStub struct {
	calendarSetupStoreStub
	completed int
}

func (s *calendarLimitSetupStub) CompleteCalendarSetup(ctx context.Context, r calendar.SetupRecord, c calendar.Connection, cols []calendar.Collection) error {
	s.completed++
	return s.calendarSetupStoreStub.CompleteCalendarSetup(ctx, r, c, cols)
}

// Discovery beyond the per-connection calendar bound fails the setup with the
// bounded calendar_limit code; nothing is promoted or persisted.
func TestCalendarSetupOverCalendarBoundFailsWithCalendarLimit(t *testing.T) {
	s := calendarTestService()
	p := clientAPIHTTPPrincipalForPolicy()
	store := &calendarLimitSetupStub{}
	secret := &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}
	s.calendar.Store, s.calendar.Setup, s.calendar.Secrets = store, store, secret
	discovered := []calendar.Collection{}
	for i := 0; i <= calendar.MaxConnectionCalendars; i++ {
		discovered = append(discovered, calendar.Collection{ProviderID: fmt.Sprintf("/cal/%03d/", i), Name: "Calendar", Timezone: "UTC", Writable: true})
	}
	s.calendar.Prepare = func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
		return CalendarPreparedSetup{Credential: []byte(`{"token":"private"}`), AttendeeAddress: "owner@example.test", Delivery: "google", Collections: discovered}, nil
	}
	q := CalendarConnectionCommand{OperationID: "too-many", Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
	result, err := s.ConfigureCalendar(context.Background(), p, q)
	if err != nil || result.State != "failed" || result.Code != "calendar_limit" || len(result.Connection.Calendars) != 0 {
		t.Fatalf("setup over bound = %+v %v", result, err)
	}
	// Only the account-scoped setup digest key remains.
	if store.completed != 0 || store.record.State != "failed" || len(secret.values) != 1 {
		t.Fatalf("over-bound setup promoted state: completed=%d state=%s secrets=%d", store.completed, store.record.State, len(secret.values))
	}
	if _, err := encodeCalendarFamily("connection-result", result); err != nil {
		t.Fatal(err)
	}
	again, err := s.ConfigureCalendar(context.Background(), p, q)
	if err != nil || again.State != "failed" || again.Code != "calendar_limit" {
		t.Fatalf("exact retry = %+v %v", again, err)
	}
	if _, err := s.CalendarConnections(context.Background(), p); err != nil {
		t.Fatalf("connections read after calendar_limit = %v", err)
	}
}

type calendarRecordingSecretStub struct {
	calendarSecretStub
	preparedWrites int
}

func (s *calendarRecordingSecretStub) Put(ctx context.Context, r secrets.SecretRef, v []byte) error {
	if strings.Contains(string(v), `"Prepared":{`) {
		s.preparedWrites++
	}
	if len(v) > secrets.MaxSecretValueBytes {
		return secrets.ErrInvalid
	}
	return s.calendarSecretStub.Put(ctx, r, v)
}

// Bound checks precede the prepared journal write, so neither an over-bound
// catalog nor an unjournalable one can strand the setup without an outcome.
func TestCalendarSetupBoundsPrecedePreparedJournal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		title string
		code  string
	}{
		{"over calendar bound", 300, "Calendar", "calendar_limit"},
		{"within bound but over journal ceiling", calendar.MaxConnectionCalendars, strings.Repeat("n", 400), "calendar_metadata_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := calendarTestService()
			p := clientAPIHTTPPrincipalForPolicy()
			store := &calendarLimitSetupStub{}
			secret := &calendarRecordingSecretStub{calendarSecretStub: calendarSecretStub{values: map[secrets.SecretRef][]byte{}}}
			s.calendar.Store, s.calendar.Setup, s.calendar.Secrets = store, store, secret
			discovered := []calendar.Collection{}
			for i := 0; i < tc.count; i++ {
				discovered = append(discovered, calendar.Collection{ProviderID: fmt.Sprintf("c_%064x@group.calendar.google.com", i), Name: tc.title, Timezone: "UTC", Writable: true})
			}
			s.calendar.Prepare = func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
				return CalendarPreparedSetup{Credential: []byte(strings.Repeat("c", 600)), Delivery: "google", Collections: discovered}, nil
			}
			q := CalendarConnectionCommand{OperationID: "bounded", Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
			result, err := s.ConfigureCalendar(context.Background(), p, q)
			if err != nil || result.State != "failed" || result.Code != tc.code {
				t.Fatalf("result = %s/%q %v", result.State, result.Code, err)
			}
			if secret.preparedWrites != 0 || store.completed != 0 || len(secret.values) != 1 || store.record.State != "failed" {
				t.Fatalf("prepared writes=%d completed=%d secrets=%d state=%s", secret.preparedWrites, store.completed, len(secret.values), store.record.State)
			}
			if _, err := encodeCalendarFamily("connection-result", result); err != nil {
				t.Fatal(err)
			}
			again, err := s.ConfigureCalendar(context.Background(), p, q)
			if err != nil || again.Code != tc.code || again.State != "failed" {
				t.Fatalf("exact retry = %s/%q %v", again.State, again.Code, err)
			}
		})
	}
}
