package clientapi

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestCalendarConfigureJournalSurvivesCredentialCommitAndNeverReexchangesCode(t *testing.T) {
	s := calendarTestService()
	store := &calendarSetupStoreStub{}
	secret := &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}
	s.calendar.Store = store
	s.calendar.Setup = store
	s.calendar.Secrets = secret
	calls := 0
	s.calendar.Prepare = func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
		calls++
		return CalendarPreparedSetup{Credential: []byte(`{"token":"private"}`), AttendeeAddress: "owner@example.test", Delivery: "google", Collections: []calendar.Collection{}}, nil
	}
	p := clientAPIHTTPPrincipalForPolicy()
	q := CalendarConnectionCommand{OperationID: "setup-1", Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "single-use", CodeVerifier: "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
	store.failCompletion = true
	if _, err := s.ConfigureCalendar(context.Background(), p, q); err == nil {
		t.Fatal("failure hidden")
	}
	if calls != 1 {
		t.Fatal("first exchange", calls)
	}
	// Recreate the process-facing service using only persisted stores.
	next := calendarTestService()
	next.calendar = completeCalendarOwners(&CalendarRuntime{Store: store, Setup: store, Secrets: secret, Prepare: s.calendar.Prepare})
	store.failCompletion = false
	result, err := next.ConfigureCalendar(context.Background(), p, q)
	if err != nil || result.State != "confirmed" || result.Connection.ID == "" || calls != 1 {
		t.Fatal("replayed single-use code", calls, result, err)
	}
	q.Configuration.Google.AuthorizationCode = "changed"
	if _, err = next.ConfigureCalendar(context.Background(), p, q); err == nil {
		t.Fatal("idempotency body change accepted")
	}
	raw, _ := json.Marshal(result)
	if string(raw) == "" || contains(raw, "private") || contains(raw, "single-use") {
		t.Fatal("credential exposed")
	}
}
func TestCalendarConfigureRejectsCallerChosenNewID(t *testing.T) {
	s := calendarTestService()
	id := "caller-ID"
	q := CalendarConnectionCommand{OperationID: "op", ConnectionID: &id, Kind: "caldav"}
	if _, err := s.ConfigureCalendar(context.Background(), clientAPIHTTPPrincipalForPolicy(), q); err == nil {
		t.Fatal("caller chose ID")
	}
}

type calendarSetupStoreStub struct {
	calendar.Store
	calendar.SetupStore
	record         calendar.SetupRecord
	conn           calendar.Connection
	failCompletion bool
}

func (s *calendarSetupStoreStub) Connections(context.Context, identity.AccountID) ([]calendar.Connection, error) {
	if s.conn.ID == "" {
		return []calendar.Connection{}, nil
	}
	return []calendar.Connection{s.conn}, nil
}
func (s *calendarSetupStoreStub) CalendarSetup(_ context.Context, a identity.AccountID, id string) (calendar.SetupRecord, error) {
	if s.record.OperationID != id || s.record.Account != a {
		return calendar.SetupRecord{}, calendar.ErrNotFound
	}
	return s.record, nil
}
func (s *calendarSetupStoreStub) BeginCalendarSetup(_ context.Context, r calendar.SetupRecord, c calendar.Connection) (calendar.SetupRecord, error) {
	s.record = r
	// Like PostgreSQL: a reconnect changes the connection only on completion.
	if r.ExpectedGeneration == 0 {
		s.conn = c
	}
	return r, nil
}
func (s *calendarSetupStoreStub) AdvanceCalendarSetup(_ context.Context, r calendar.SetupRecord, from, to calendar.StepState) error {
	if s.record.State != from {
		return calendar.ErrConflict
	}
	s.record.State = to
	s.record.Result = r.Result
	return nil
}
func (s *calendarSetupStoreStub) CompleteCalendarSetup(_ context.Context, r calendar.SetupRecord, c calendar.Connection, cols []calendar.Collection) error {
	if s.failCompletion {
		return errors.New("commit interrupted")
	}
	s.record.State = "confirmed"
	s.record.Result = r.Result
	s.conn = c
	return nil
}

type calendarSecretStub struct {
	secrets.SecretStore
	values map[secrets.SecretRef][]byte
}

func (s *calendarSecretStub) Get(_ context.Context, r secrets.SecretRef) ([]byte, error) {
	v, ok := s.values[r]
	if !ok {
		return nil, secrets.ErrNotFound
	}
	return append([]byte(nil), v...), nil
}
func (s *calendarSecretStub) Put(_ context.Context, r secrets.SecretRef, v []byte) error {
	s.values[r] = append([]byte(nil), v...)
	return nil
}
func (s *calendarSecretStub) Delete(_ context.Context, r secrets.SecretRef) error {
	delete(s.values, r)
	return nil
}

func TestCalendarProductionRuntimeHasReadAndSetupDependencies(t *testing.T) {
	store := &calendarSetupStoreStub{}
	runtime := NewCalendarRuntime(store, store, &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}, CalendarOAuthConfig{})
	if runtime == nil || runtime.Prepare == nil || runtime.Coordinator == nil || runtime.Command == nil || runtime.Invitations != nil {
		t.Fatal("composition capabilities drift")
	}
}

func (s *calendarSetupStoreStub) Collections(context.Context, identity.AccountID, []calendar.CalendarID) ([]calendar.Collection, error) {
	return []calendar.Collection{}, nil
}

func TestCalendarConfigureOverwritesObsoletePendingSecretForNewGeneration(t *testing.T) {
	s := calendarTestService()
	store := &calendarSetupStoreStub{}
	secret := &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}
	s.calendar.Store = store
	s.calendar.Setup = store
	s.calendar.Secrets = secret
	s.calendar.Prepare = func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
		return CalendarPreparedSetup{Credential: []byte("credential"), Delivery: "google", Collections: []calendar.Collection{}}, nil
	}
	p := clientAPIHTTPPrincipalForPolicy()
	id := "10000000-0000-4000-8000-000000000001"
	q := CalendarConnectionCommand{OperationID: "new-setup", ConnectionID: &id, ExpectedGeneration: 1, Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
	store.conn = calendar.Connection{Account: p.AccountID, ID: calendar.ConnectionID(id), Generation: 1, Kind: "google", Enabled: true}
	// The journal of a reconnect lives at the working (pre-completion) generation.
	ref, _ := secrets.NewCalendarGenerationSecretRef(p.AccountID, uuid.MustParse(id), 1, secrets.SecretKindCalendarSetupJournal)
	secret.values[ref] = []byte(`{"OperationID":"old-completed-operation"}`)
	if result, err := s.ConfigureCalendar(context.Background(), p, q); err != nil || result.State != "confirmed" {
		t.Fatal("obsolete cleanup blocked new setup", err)
	}
}

func TestCalendarConfigureRejectsCrossProviderReconnectBeforeSideEffects(t *testing.T) {
	for _, existingKind := range []calendar.ProviderKind{"google", "caldav"} {
		t.Run(string(existingKind), func(t *testing.T) {
			s := calendarTestService()
			p := clientAPIHTTPPrincipalForPolicy()
			id := "10000000-0000-4000-8000-000000000001"
			original := calendar.Connection{Account: p.AccountID, ID: calendar.ConnectionID(id), Generation: 1, Kind: existingKind, Enabled: true}
			store := &calendarSetupStoreStub{conn: original}
			secret := &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}
			s.calendar.Store, s.calendar.Setup, s.calendar.Secrets = store, store, secret
			calls := 0
			s.calendar.Prepare = func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
				calls++
				return CalendarPreparedSetup{Credential: []byte("private"), Delivery: "google"}, nil
			}
			q := CalendarConnectionCommand{OperationID: "replace-kind", ConnectionID: &id, ExpectedGeneration: 1, Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
			if existingKind == "google" {
				q.Kind = "caldav"
				q.Configuration = CalendarConfiguration{CalDAV: &CalendarCalDAVConfiguration{Endpoint: "https://calendar.example.test", Username: "user", Password: "private"}}
			}
			if _, err := s.ConfigureCalendar(context.Background(), p, q); err == nil {
				t.Fatal("cross-provider reconnect accepted")
			}
			if calls != 0 || len(secret.values) != 0 || store.record.OperationID != "" || store.conn.Kind != original.Kind || store.conn.Generation != original.Generation {
				t.Fatal("rejected reconnect changed provider state", calls, store.record, store.conn)
			}
		})
	}
}
