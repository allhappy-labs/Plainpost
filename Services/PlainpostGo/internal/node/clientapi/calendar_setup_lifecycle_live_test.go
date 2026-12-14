package clientapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

type setupLifecycle struct {
	service *Service
	secret  *secrets.PostgresSecretStore
	account identity.AccountID
	fail    map[string]error
	calls   map[string]int
}

func newSetupLifecycle(t *testing.T) (*setupLifecycle, func() []calendar.Connection) {
	t.Helper()
	repository, account, box := liveClientMutationRepository(t)
	ctx := context.Background()
	secret, err := repository.NewSecretStore(ctx, calendarLiveAPIKeySource{}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(secret.Close)
	l := &setupLifecycle{secret: secret, account: account, fail: map[string]error{}, calls: map[string]int{}}
	prepare := func(_ context.Context, q CalendarConnectionCommand) (CalendarPreparedSetup, error) {
		l.calls[q.OperationID]++
		if err := l.fail[q.OperationID]; err != nil {
			return CalendarPreparedSetup{}, err
		}
		address := ""
		if q.AttendeeAddress != nil {
			address = *q.AttendeeAddress
		}
		return CalendarPreparedSetup{Credential: []byte(`{"password":"` + q.OperationID + `"}`), AttendeeAddress: address, Delivery: "email", Collections: []calendar.Collection{{ProviderID: "https://dav.example.test/cal/", Name: "Work", Timezone: "UTC", Writable: true}}}, nil
	}
	l.service = calendarTestService()
	l.service.calendar = completeCalendarOwners(&CalendarRuntime{Store: repository, Setup: repository, Secrets: secret, Prepare: prepare})
	_ = box
	connections := func() []calendar.Connection {
		rows, err := repository.Connections(ctx, account)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	return l, connections
}

func caldavSetup(operation, password string, connection *string, generation uint64) CalendarConnectionCommand {
	attendee, box := "me@example.test", strings.Repeat("A", 43)
	return CalendarConnectionCommand{OperationID: operation, ConnectionID: connection, ExpectedGeneration: generation, Kind: "caldav", AttendeeAddress: &attendee, SendingMailboxID: &box,
		Configuration: CalendarConfiguration{CalDAV: &CalendarCalDAVConfiguration{Endpoint: "https://dav.example.test/", Username: "me", Password: password, ApprovedRedirectOrigins: []string{}}}}
}

// A CalDAV setup whose discovery fails is failed, not uncertain; its encrypted
// journal (with the password) is erased; its row stays visible with its failure
// state but is never enabled or counted as a responding identity.
func TestCalendarLiveFailedSetupErasesJournalAndIsNeverAnIdentity(t *testing.T) {
	l, connections := newSetupLifecycle(t)
	ctx := context.Background()
	p := clientAPIHTTPPrincipalForPolicy()
	p.AccountID = l.account
	l.fail["typo"] = errors.New("caldav authentication failed")
	failed, err := l.service.ConfigureCalendar(ctx, p, caldavSetup("typo", "wrong-password", nil, 0))
	if err != nil || failed.State != "failed" || failed.Connection.Enabled {
		t.Fatalf("failed CalDAV setup = %+v, %v", failed, err)
	}
	journal, _ := secrets.NewCalendarSecretRef(p.AccountID, uuid.MustParse(failed.Connection.ID), secrets.SecretKindCalendarSetupJournal)
	if _, err := l.secret.Get(ctx, journal); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("terminal setup kept its journal: %v", err)
	}
	ok, err := l.service.ConfigureCalendar(ctx, p, caldavSetup("fixed", "right-password", nil, 0))
	if err != nil || ok.State != "confirmed" || !ok.Connection.Enabled {
		t.Fatalf("corrected setup = %+v, %v", ok, err)
	}
	responding := 0
	for _, c := range connections() {
		if c.Enabled && strings.EqualFold(c.AttendeeAddress, "me@example.test") {
			responding++
		}
	}
	if responding != 1 {
		t.Fatalf("responding identities = %d, want 1", responding)
	}
	catalog, err := l.service.CalendarConnections(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	var visibleFailed, visibleOK bool
	for _, c := range catalog.Connections {
		switch c.ID {
		case failed.Connection.ID:
			visibleFailed = !c.Enabled
		case ok.Connection.ID:
			visibleOK = c.Enabled
		}
	}
	if !visibleFailed || !visibleOK {
		t.Fatalf("catalog = %+v", catalog.Connections)
	}
	// An exact retry of the failed setup returns its terminal result, without
	// re-running discovery with the retained password.
	again, err := l.service.ConfigureCalendar(ctx, p, caldavSetup("typo", "wrong-password", nil, 0))
	if err != nil || again.State != "failed" || l.calls["typo"] != 1 {
		t.Fatalf("failed setup replay = %+v, %v, calls=%d", again, err, l.calls["typo"])
	}
}

// The setup request digest never lets a stored row confirm a guessed password.
func TestCalendarLiveSetupDigestIsKeyed(t *testing.T) {
	l, connections := newSetupLifecycle(t)
	ctx := context.Background()
	p := clientAPIHTTPPrincipalForPolicy()
	p.AccountID = l.account
	q := caldavSetup("digest", "guessable", nil, 0)
	if _, err := l.service.ConfigureCalendar(ctx, p, q); err != nil {
		t.Fatal(err)
	}
	record, err := l.service.calendar.Setup.CalendarSetup(ctx, p.AccountID, "digest")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := EncodeCalendarJSON(q)
	if record.Digest == sha256.Sum256(body) {
		t.Fatal("setup digest is an unkeyed hash of the request including the password")
	}
	_ = connections
}

// A failed reconnect leaves the working connection and its credential
// untouched; a successful one advances the generation.
func TestCalendarLiveFailedReconnectKeepsWorkingConnection(t *testing.T) {
	l, connections := newSetupLifecycle(t)
	ctx := context.Background()
	p := clientAPIHTTPPrincipalForPolicy()
	p.AccountID = l.account
	created, err := l.service.ConfigureCalendar(ctx, p, caldavSetup("create", "first", nil, 0))
	if err != nil || created.State != "confirmed" {
		t.Fatal(created, err)
	}
	id := created.Connection.ID
	credential, _ := secrets.NewCalendarSecretRef(p.AccountID, uuid.MustParse(id), secrets.SecretKindCalendarPassword)
	storedGeneration := func() uint64 {
		t.Helper()
		raw, err := l.secret.Get(ctx, credential)
		if err != nil {
			t.Fatal(err)
		}
		var stored calendarStoredCredential
		if json.Unmarshal(raw, &stored) != nil {
			t.Fatal("credential shape")
		}
		return stored.Generation
	}
	l.fail["reconnect-fail"] = errors.New("caldav authentication failed")
	failed, err := l.service.ConfigureCalendar(ctx, p, caldavSetup("reconnect-fail", "typo", &id, 1))
	if err != nil || failed.State != "failed" {
		t.Fatalf("failed reconnect = %+v, %v", failed, err)
	}
	for _, c := range connections() {
		if string(c.ID) == id && (c.Generation != 1 || !c.Enabled) {
			t.Fatalf("failed reconnect changed the working connection: %+v", c)
		}
	}
	if storedGeneration() != 1 {
		t.Fatal("failed reconnect replaced the working credential")
	}
	if _, err := l.service.calendarConnection(ctx, p, id, 1); err != nil {
		t.Fatalf("working connection unusable after failed reconnect: %v", err)
	}
	next, err := l.service.ConfigureCalendar(ctx, p, caldavSetup("reconnect-ok", "second", &id, 1))
	if err != nil || next.State != "confirmed" || next.Connection.Generation != 2 {
		t.Fatalf("reconnect = %+v, %v", next, err)
	}
	if storedGeneration() != 2 {
		t.Fatal("reconnect credential not promoted at the new generation")
	}
}
