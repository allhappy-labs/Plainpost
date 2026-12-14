package clientapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/google/uuid"
)

func TestCalendarLiveConfigureReplayAfterDisconnectPreservesTerminalResult(t *testing.T) {
	repository, account, _ := liveClientMutationRepository(t)
	ctx := context.Background()
	secret, err := repository.NewSecretStore(ctx, calendarLiveAPIKeySource{}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer secret.Close()
	p := clientAPIHTTPPrincipalForPolicy()
	p.AccountID = account
	calls := 0
	prepare := func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
		calls++
		return CalendarPreparedSetup{Credential: []byte("single-use credential"), AttendeeAddress: "owner@example.test", Delivery: "google", Collections: []calendar.Collection{{ProviderID: "private-provider-id", Name: "Work", Timezone: "UTC", Writable: true}}}, nil
	}
	service := calendarTestService()
	service.calendar = completeCalendarOwners(&CalendarRuntime{Store: repository, Setup: repository, Secrets: secret, Prepare: prepare})
	q := CalendarConnectionCommand{OperationID: "setup-replay", Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "single-use-code", CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
	first, err := service.ConfigureCalendar(ctx, p, q)
	if err != nil || first.State != "confirmed" || calls != 1 {
		t.Fatal("configure", first, err, calls)
	}
	connID := calendar.ConnectionID(first.Connection.ID)
	journal, _ := secrets.NewCalendarSecretRef(account, uuid.MustParse(first.Connection.ID), secrets.SecretKindCalendarSetupJournal)
	credential, _ := secrets.NewCalendarSecretRef(account, uuid.MustParse(first.Connection.ID), secrets.SecretKindCalendarOAuthCredential)
	// Simulate interrupted post-commit encrypted-journal cleanup.
	if err = secret.Put(ctx, journal, []byte("sensitive intent")); err != nil {
		t.Fatal(err)
	}
	if _, err = secret.Get(ctx, credential); err != nil {
		t.Fatal(err)
	}
	if _, err = service.DisconnectCalendar(ctx, p, CalendarDisconnectCommand{OperationID: "disconnect", ConnectionID: first.Connection.ID, ExpectedGeneration: 1}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []secrets.SecretRef{journal, credential} {
		if _, err = secret.Get(ctx, ref); !errors.Is(err, secrets.ErrNotFound) {
			t.Fatal("secret retained", err)
		}
	}
	cols, err := repository.Collections(ctx, account, nil)
	if err != nil || len(cols) != 0 {
		t.Fatal("catalog retained", err)
	}
	resources, err := repository.Resources(ctx, account, nil)
	if err != nil || len(resources) != 0 {
		t.Fatal("resources retained", err)
	}
	retained, err := repository.CalendarSetup(ctx, account, q.OperationID)
	if err != nil || retained.State != "confirmed" || retained.Result == "" {
		t.Fatal("terminal history missing", err)
	}
	for _, secretText := range []string{"single-use-code", "single-use credential", "sensitive intent", "private-provider-id", "CodeVerifier"} {
		if strings.Contains(retained.Result, secretText) {
			t.Fatal("terminal metadata leaked setup/provider material")
		}
	}
	reopened := calendarTestService()
	reopened.calendar = completeCalendarOwners(&CalendarRuntime{Store: repository, Setup: repository, Secrets: secret, Prepare: prepare})
	again, err := reopened.ConfigureCalendar(ctx, p, q)
	if err != nil || !reflect.DeepEqual(again, first) || calls != 1 {
		t.Fatal("delayed replay changed terminal result or exchanged again", again, err, calls)
	}
	changed := q
	changed.Configuration.Google = &CalendarGoogleConfiguration{AuthorizationCode: "different", CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}
	if _, err = reopened.ConfigureCalendar(ctx, p, changed); ProblemCategory(err) != ProblemConflict {
		t.Fatal("changed body accepted", err)
	}
	another := q
	another.OperationID = "new-operation"
	if _, err = reopened.ConfigureCalendar(ctx, p, another); ProblemCategory(err) != ProblemConflict {
		t.Fatal("consumed code reused", err)
	}
	if calls != 1 {
		t.Fatal("Prepare called again", calls)
	}
	rows, err := repository.Connections(ctx, account)
	if err != nil || len(rows) != 1 || rows[0].ID != connID || rows[0].Enabled {
		t.Fatal("replay created UUID or enabled connection", rows, err)
	}
	if _, err = repository.PurgeAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	if err = repository.PurgeSecretsAndRoot(ctx, account); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.CalendarSetup(ctx, account, q.OperationID); !errors.Is(err, calendar.ErrNotFound) {
		t.Fatal("account erasure retained setup history", err)
	}
}

type calendarLiveAPIKeySource struct{}

func (calendarLiveAPIKeySource) LoadMasterKeys() (secrets.KeySet, error) {
	return secrets.KeySet{CurrentVersion: 1, Current: [32]byte{42}}, nil
}

// A long setup history (201 failed Google attempts and disconnected
// connections) and an over-bound discovery never break the native catalog.
func TestCalendarLiveCatalogStaysWithinBoundsAfterSetupHistory(t *testing.T) {
	repository, account, _ := liveClientMutationRepository(t)
	ctx := context.Background()
	secret, err := repository.NewSecretStore(ctx, calendarLiveAPIKeySource{}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer secret.Close()
	p := clientAPIHTTPPrincipalForPolicy()
	p.AccountID = account
	var discovered []calendar.Collection
	failPrepare := false
	prepare := func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
		if failPrepare {
			return CalendarPreparedSetup{}, errors.New("provider exchange failed")
		}
		return CalendarPreparedSetup{Credential: []byte("credential"), AttendeeAddress: "owner@example.test", Delivery: "google", Collections: discovered}, nil
	}
	service := calendarTestService()
	service.calendar = completeCalendarOwners(&CalendarRuntime{Store: repository, Setup: repository, Secrets: secret, Prepare: prepare})
	google := func(operation string) CalendarConnectionCommand {
		return CalendarConnectionCommand{OperationID: operation, Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code-" + operation, CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
	}
	discovered = []calendar.Collection{{ProviderID: "active-calendar", Name: "Work", Timezone: "UTC", Writable: true}}
	active, err := service.ConfigureCalendar(ctx, p, google("active"))
	if err != nil || active.State != "confirmed" {
		t.Fatal("active setup", active, err)
	}
	for i := 0; i < 3; i++ {
		gone, err := service.ConfigureCalendar(ctx, p, google(fmt.Sprintf("gone-%d", i)))
		if err != nil || gone.State != "confirmed" {
			t.Fatal(gone, err)
		}
		if _, err = service.DisconnectCalendar(ctx, p, CalendarDisconnectCommand{OperationID: fmt.Sprintf("disconnect-%d", i), ConnectionID: gone.Connection.ID, ExpectedGeneration: 1}); err != nil {
			t.Fatal(err)
		}
	}
	failPrepare = true
	var firstFailed, lastFailed CalendarConnectionResult
	for i := 0; i <= calendar.MaxCatalogConnections; i++ {
		failed, err := service.ConfigureCalendar(ctx, p, google(fmt.Sprintf("failed-%03d", i)))
		// A definitive provider failure settles failed (only an ambiguous Google
		// code exchange is uncertain).
		if err != nil || failed.State != "failed" {
			t.Fatalf("failed attempt %d = %+v %v", i, failed, err)
		}
		if i == 0 {
			firstFailed = failed
		}
		lastFailed = failed
	}
	rows, err := repository.Connections(ctx, account)
	if err != nil || len(rows) != 1+3+calendar.MaxCatalogConnections+1 {
		t.Fatalf("history rows = %d %v", len(rows), err)
	}
	catalog, err := service.CalendarConnections(ctx, p)
	if err != nil {
		t.Fatalf("catalog read after 201 failed attempts = %v", err)
	}
	ids := map[string]bool{}
	for _, c := range catalog.Connections {
		ids[c.ID] = true
	}
	if len(catalog.Connections) != 2 || !ids[active.Connection.ID] || !ids[lastFailed.Connection.ID] {
		t.Fatalf("catalog = %v, want active %s and newest failed %s", ids, active.Connection.ID, lastFailed.Connection.ID)
	}
	if _, err := encodeCalendarFamily("connections-result", catalog); err != nil {
		t.Fatal(err)
	}
	// A superseded attempt keeps its terminal history for exact retries, but is
	// fenced and holds no setup material.
	if replay, err := service.ConfigureCalendar(ctx, p, google("failed-000")); err != nil || !reflect.DeepEqual(replay, firstFailed) {
		t.Fatalf("superseded exact retry = %+v %v", replay, err)
	}
	journal, _ := secrets.NewCalendarSecretRef(account, uuid.MustParse(firstFailed.Connection.ID), secrets.SecretKindCalendarSetupJournal)
	if _, err := secret.Get(ctx, journal); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("superseded setup journal retained: %v", err)
	}

	failPrepare = false
	discovered = nil
	for i := 0; i <= calendar.MaxConnectionCalendars; i++ {
		discovered = append(discovered, calendar.Collection{ProviderID: fmt.Sprintf("calendar-%03d", i), Name: "Calendar", Timezone: "UTC", Writable: true})
	}
	limited, err := service.ConfigureCalendar(ctx, p, google("too-many"))
	if err != nil || limited.State != "failed" || limited.Code != "calendar_limit" {
		t.Fatalf("over-bound discovery = %+v %v", limited, err)
	}
	cols, err := repository.Collections(ctx, account, nil)
	if err != nil || len(cols) != 1 {
		t.Fatalf("over-bound discovery persisted calendars: %d %v", len(cols), err)
	}
	credential, _ := secrets.NewCalendarSecretRef(account, uuid.MustParse(limited.Connection.ID), secrets.SecretKindCalendarOAuthCredential)
	journal, _ = secrets.NewCalendarSecretRef(account, uuid.MustParse(limited.Connection.ID), secrets.SecretKindCalendarSetupJournal)
	for _, ref := range []secrets.SecretRef{credential, journal} {
		if _, err := secret.Get(ctx, ref); !errors.Is(err, secrets.ErrNotFound) {
			t.Fatalf("over-bound discovery retained a secret: %v", err)
		}
	}
	catalog, err = service.CalendarConnections(ctx, p)
	if err != nil || len(catalog.Connections) != 2 {
		t.Fatalf("catalog after calendar_limit = %d %v", len(catalog.Connections), err)
	}
	if replay, err := service.ConfigureCalendar(ctx, p, google("too-many")); err != nil || !reflect.DeepEqual(replay, limited) {
		t.Fatalf("calendar_limit exact retry = %+v %v", replay, err)
	}
}

// calendarGoogleShapedCollections models Google calendar-list entries: group
// calendar IDs of about 90 characters, short names and IANA zones.
func calendarGoogleShapedCollections(count int) []calendar.Collection {
	out := make([]calendar.Collection, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, calendar.Collection{ProviderID: fmt.Sprintf("c_%064x@group.calendar.google.com", i), Name: fmt.Sprintf("Team calendar %03d", i), Color: "#9fe1e7", Timezone: "America/Los_Angeles", Writable: true, Scheduling: true, SyncCollection: true})
	}
	return out
}

// Realistically sized discovery against the real encrypted secret store: an
// over-bound catalog fails with calendar_limit before any journal write, a
// full 200-calendar catalog completes, and a within-bound catalog whose
// prepared journal exceeds the secret ceiling fails with
// calendar_metadata_limit. No failure leaves a replay that loses the outcome.
func TestCalendarLiveSetupCatalogLimitsWithRealisticCollections(t *testing.T) {
	repository, account, _ := liveClientMutationRepository(t)
	ctx := context.Background()
	secret, err := repository.NewSecretStore(ctx, calendarLiveAPIKeySource{}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer secret.Close()
	p := clientAPIHTTPPrincipalForPolicy()
	p.AccountID = account
	var discovered []calendar.Collection
	prepares := 0
	credential := []byte(strings.Repeat("c", 600))
	service := calendarTestService()
	service.calendar = completeCalendarOwners(&CalendarRuntime{Store: repository, Setup: repository, Secrets: secret, Prepare: func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
		prepares++
		return CalendarPreparedSetup{Credential: credential, AttendeeAddress: "owner@example.test", Delivery: "google", Collections: discovered}, nil
	}})
	google := func(operation string) CalendarConnectionCommand {
		return CalendarConnectionCommand{OperationID: operation, Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code-" + operation, CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
	}
	assertNothingPersisted := func(t *testing.T, result CalendarConnectionResult) {
		t.Helper()
		id := uuid.MustParse(result.Connection.ID)
		for _, kind := range []secrets.SecretKind{secrets.SecretKindCalendarOAuthCredential, secrets.SecretKindCalendarSetupJournal} {
			ref, _ := secrets.NewCalendarSecretRef(account, id, kind)
			if _, err := secret.Get(ctx, ref); !errors.Is(err, secrets.ErrNotFound) {
				t.Fatalf("failed setup retained %s: %v", kind, err)
			}
		}
		cols, err := repository.Collections(ctx, account, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, col := range cols {
			if string(col.Connection) == result.Connection.ID {
				t.Fatal("failed setup persisted calendars")
			}
		}
	}

	t.Run("300 Google-shaped calendars", func(t *testing.T) {
		discovered = calendarGoogleShapedCollections(300)
		before := prepares
		limited, err := service.ConfigureCalendar(ctx, p, google("google-300"))
		if err != nil || limited.State != "failed" || limited.Code != "calendar_limit" || prepares != before+1 {
			t.Fatalf("300 calendars = %+v %v", limited, err)
		}
		assertNothingPersisted(t, limited)
		if _, err := encodeCalendarFamily("connection-result", limited); err != nil {
			t.Fatal(err)
		}
		replay, err := service.ConfigureCalendar(ctx, p, google("google-300"))
		if err != nil || !reflect.DeepEqual(replay, limited) || prepares != before+1 {
			t.Fatalf("exact retry = %+v %v prepares=%d", replay, err, prepares-before)
		}
	})
	t.Run("200 Google-shaped calendars", func(t *testing.T) {
		discovered = calendarGoogleShapedCollections(calendar.MaxConnectionCalendars)
		raw, _ := json.Marshal(calendarSetupJournal{OperationID: "google-200", Prepared: &CalendarPreparedSetup{Credential: credential, AttendeeAddress: "owner@example.test", Delivery: "google", Collections: discovered}})
		t.Logf("prepared journal for 200 Google-shaped calendars: %d bytes (secret ceiling %d)", len(raw), secrets.MaxSecretValueBytes)
		full, err := service.ConfigureCalendar(ctx, p, google("google-200"))
		if err != nil || full.State != "confirmed" || full.Code != "" || len(full.Connection.Calendars) != calendar.MaxConnectionCalendars {
			t.Fatalf("200 calendars = state=%s code=%q calendars=%d %v", full.State, full.Code, len(full.Connection.Calendars), err)
		}
		catalog, err := service.CalendarConnections(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := encodeCalendarFamily("connections-result", catalog)
		if err != nil || len(encoded) > 1<<20 {
			t.Fatalf("full catalog encoding = %d bytes %v", len(encoded), err)
		}
	})
	t.Run("200 calendars with long CalDAV-style names", func(t *testing.T) {
		discovered = calendarGoogleShapedCollections(calendar.MaxConnectionCalendars)
		for i := range discovered {
			discovered[i].Name = strings.Repeat("n", 400)
		}
		oversized, err := service.ConfigureCalendar(ctx, p, google("long-200"))
		if err != nil || oversized.State != "failed" || oversized.Code != "calendar_metadata_limit" {
			t.Fatalf("oversized journal = %+v %v", oversized, err)
		}
		assertNothingPersisted(t, oversized)
		if _, err := encodeCalendarFamily("connection-result", oversized); err != nil {
			t.Fatalf("calendar_metadata_limit result is not a valid wire result: %v", err)
		}
		replay, err := service.ConfigureCalendar(ctx, p, google("long-200"))
		if err != nil || !reflect.DeepEqual(replay, oversized) {
			t.Fatalf("exact retry = %+v %v", replay, err)
		}
	})
}
