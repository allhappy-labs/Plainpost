package calendar

import (
	"context"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
)

// A Direct Gmail account's Google Calendar, connected on its calendar grant, for the repair tests: the engine, the
// calendar file's path, and the connection the consent made.
func connectedGoogleCalendar(t *testing.T) (*Engine, string, string, []string) {
	t.Helper()
	ctx := context.Background()
	httpClient := &http.Client{Transport: newGoogleFake(t)}
	imap, _ := host.NewDeviceSecretRef(gdAccount, host.SecretKindIMAPPassword)
	smtp, _ := host.NewDeviceSecretRef(gdAccount, host.SecretKindSMTPPassword)
	vault := &memoryVault{values: map[host.SecretRef][]byte{imap: []byte("app password"), smtp: []byte("app password")}}
	tokens := accounts.New(accounts.Deps{Secrets: vault, HTTP: httpClient})
	if err := tokens.Register(accounts.Account{ID: gdAccount, Email: "me@example.com", Username: "me@example.com",
		IMAP: accounts.Endpoint{Host: "imap.gmail.com", Port: 993, Security: "ssl"}, SMTP: accounts.Endpoint{Host: "smtp.gmail.com", Port: 465, Security: "implicitTLS"},
		Auth: accounts.AuthPassword, IMAPPassword: imap, SMTPPassword: smtp, ClientID: gdClientID}); err != nil {
		t.Fatal(err)
	}
	clock := &testClock{now: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}
	outbox := newFakeOutbox()
	mailPort := &testMail{messages: map[string]calendarsqlite.MailMessage{}, aliases: []string{"me@example.com"}}
	engine := New(Config{Accounts: tokens, Secrets: vault, Outbox: func() Outbox { return outbox },
		Direct: func(context.Context, string) (bool, error) { return true, nil }, Network: DeviceNetworkWithRoots(nil, httpClient), Now: clock.Now})
	dir := t.TempDir()
	db, err := calendarsqlite.Open(ctx, dir, store.Writer, calendarsqlite.Options{Epoch: "e", Mail: mailPort, Now: clock.Now, SecretsRetired: engine.SecretsRetired})
	if err != nil {
		t.Fatal(err)
	}
	engine.Attach(db)
	t.Cleanup(func() {
		engine.Close()
		_ = db.Close()
	})
	code := &accounts.GoogleAuthorizationCode{Code: "4/synthetic-code", Verifier: strings.Repeat("v", 43), RedirectURI: "http://127.0.0.1:53682/oauth/mail/google"}
	result, err := engine.Configure(ctx, ConfigureRequest{AccountID: gdAccount, OperationID: "setup-g", GoogleGrant: code})
	if err != nil || result.State != "confirmed" || len(result.Connection.Calendars) != 2 {
		t.Fatalf("setup %+v %v", result, err)
	}
	var calendars []string
	for _, c := range result.Connection.Calendars {
		calendars = append(calendars, c.ID)
	}
	sort.Strings(calendars)
	return engine, filepath.Join(dir, store.CalendarFileName), result.Connection.ID, calendars
}

// rawCalendarFile runs statements on the calendar file beside the engine's store: what an older build or a dropped
// cache left behind.
func rawCalendarFile(t *testing.T, path string, statements ...string) {
	t.Helper()
	if err := calendarsqlite.ExecRaw(context.Background(), path, statements...); err != nil {
		t.Fatal(err)
	}
}

func googleConnections(t *testing.T, engine *Engine) (ids []string, calendars map[string][]string) {
	t.Helper()
	listed, err := engine.Connections(context.Background(), gdAccount)
	if err != nil {
		t.Fatal(err)
	}
	calendars = map[string][]string{}
	for _, c := range listed {
		if c.Kind != "google" || !c.Enabled {
			continue
		}
		ids = append(ids, c.ID)
		for _, col := range c.Calendars {
			calendars[c.ID] = append(calendars[c.ID], col.ID)
		}
		sort.Strings(calendars[c.ID])
	}
	return ids, calendars
}

// A second Google setup for the account (another device's Settings, a press while one ran, a Connect after the row
// went missing from the app's list) sets the account's one Google connection up again in place: every Direct Google
// connection runs on the account's one calendar grant, so a second would list the same calendars twice.
func TestCalendarDirectGoogleSetupReusesTheAccountsConnection(t *testing.T) {
	engine, _, connection, calendars := connectedGoogleCalendar(t)
	again, err := engine.Configure(context.Background(), ConfigureRequest{AccountID: gdAccount, OperationID: "setup-again", GoogleExistingGrant: true})
	if err != nil || again.State != "confirmed" || again.Connection.ID != connection {
		t.Fatalf("second setup %+v %v, want connection %s set up again", again, err, connection)
	}
	ids, listed := googleConnections(t, engine)
	if len(ids) != 1 || ids[0] != connection || strings.Join(listed[connection], ",") != strings.Join(calendars, ",") {
		t.Fatalf("connections %v %v, want only %s with %v", ids, listed, connection, calendars)
	}
}

// What an older build left on the owner's iPhone: two enabled Google connections for one account, and no calendar
// stored for either (the collections are cache: a cache-version change dropped them, and only a setup wrote them).
// The next refresh removes the extra connection and lists the kept one's calendars again under their old IDs, and its
// events show.
func TestCalendarDirectGoogleRefreshRepairsADuplicateAndLostCalendars(t *testing.T) {
	ctx := context.Background()
	engine, path, connection, calendars := connectedGoogleCalendar(t)
	extra := "00000000-0000-4000-8000-000000000001"
	rawCalendarFile(t, path,
		`INSERT INTO calendar_connections(account_id,id,generation,enabled,provider_kind,endpoint,username,sending_mailbox,attendee_address,delivery_owner)
		 SELECT account_id,'`+extra+`',generation,enabled,provider_kind,endpoint,username,sending_mailbox,attendee_address,delivery_owner FROM calendar_connections WHERE id='`+connection+`'`,
		`DELETE FROM calendar_collections`)
	ids, listed := googleConnections(t, engine)
	if len(ids) != 2 || len(listed) != 0 {
		t.Fatalf("before the refresh: %v %v, want two connections with no calendar", ids, listed)
	}

	if _, err := engine.Refresh(ctx, gdAccount, ptr(week()), false); err != nil {
		t.Fatal(err)
	}
	ids, listed = googleConnections(t, engine)
	// Neither has calendars, both generation 1: the lowest ID is kept.
	keep := min(connection, extra)
	if len(ids) != 1 || ids[0] != keep {
		t.Fatalf("after the refresh: %v, want only %s", ids, keep)
	}
	if len(listed[keep]) != 2 {
		t.Fatalf("calendars %v, want the account's two listed again", listed)
	}
	if keep == connection && strings.Join(listed[keep], ",") != strings.Join(calendars, ",") {
		t.Fatalf("calendars %v, want their old IDs %v", listed[keep], calendars)
	}
	view, err := engine.Window(ctx, gdAccount, week(), nil, false)
	if err != nil || len(view.Events) != 2 {
		t.Fatalf("window %+v %v, want the primary calendar's events", view, err)
	}
	if access, _ := engine.Access(ctx, gdAccount); access != AccessReady {
		t.Fatalf("access %s, want ready", access)
	}
}
