package calendar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/internal/transcripttest"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Google variant of the end-to-end transcript (SPEC-H 8.1: a Direct Gmail account whose mail signs in with an app
// password connects Google Calendar with its own calendar-only Google sign-in). The Google fake answers with the
// recorded bodies of the device transcripts (the token answer, the calendar list, the primary calendar's events) and
// P7-v4's Google transcripts (the 409 a retried insert meets, the invitation event an RSVP patches), and keeps the state
// a flow needs (an inserted event, a patched response). The account engine redeems the calendar consent's code once
// and keeps the grant; its access token serves everything after; Google delivers the invitations and the RSVP, so no
// message goes through the outbox.

// recordedAnswer is a response body of one exchange of a recorded transcript.
func recordedAnswer(t *testing.T, file, caseID, method, target string) string {
	t.Helper()
	vectors, err := contracttest.Load("provider-fixtures", file)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range vectors.Cases {
		if c.ID != caseID {
			continue
		}
		var in struct {
			Exchanges []transcripttest.Exchange `json:"exchanges"`
		}
		if err := json.Unmarshal(c.Input, &in); err != nil {
			t.Fatal(err)
		}
		for _, x := range in.Exchanges {
			if x.Request.Method == method && strings.Contains(x.Request.Target, target) {
				return gdScrubber().Expand(string(x.Response.Body))
			}
		}
	}
	t.Fatalf("%s/%s has no %s %s answer", file, caseID, method, target)
	return ""
}

type googleFake struct {
	t        *testing.T
	mu       sync.Mutex
	token    string
	list     string
	events   map[string]map[string]map[string]any // calendar → id → event
	etag     int
	inserts  int
	patches  int
	refresh  int
	dropNext bool // the next insert applies, then its answer is lost
	conflict string
}

func newGoogleFake(t *testing.T) *googleFake {
	g := &googleFake{t: t, events: map[string]map[string]map[string]any{"me@example.com": {}, "team@group.calendar.google.com": {}}}
	g.token = recordedAnswer(t, gdTranscripts, "device-existing-grant-setup", "POST", "oauth2.googleapis.com/token")
	g.list = recordedAnswer(t, gdTranscripts, "device-existing-grant-setup", "GET", "/users/me/calendarList")
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(recordedAnswer(t, gdTranscripts, "device-calendar-sync-on-the-calendar-grant", "GET", "/calendars/me@example.com/events")), &page); err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		g.events["me@example.com"][item["id"].(string)] = item
	}
	var invite map[string]any
	if err := json.Unmarshal([]byte(recordedAnswer(t, "google-calendar-transcripts-v1.json", "google-respond-patches-self-attendee", "GET", "/events/invite1")), &invite); err != nil {
		t.Fatal(err)
	}
	g.events["me@example.com"]["invite1"] = invite
	g.conflict = recordedAnswer(t, "google-calendar-transcripts-v1.json", "google-create-409-reads-back-already-created", "POST", "/events?")
	return g
}

func (g *googleFake) reply(r *http.Request, status int, body string) *http.Response {
	h := http.Header{}
	h.Set("Content-Type", "application/json; charset=UTF-8")
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func (g *googleFake) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.URL.Host == "oauth2.googleapis.com" {
		g.refresh++
		if form, _ := url.ParseQuery(string(body)); form.Get("grant_type") == "authorization_code" {
			// The calendar consent's code: the recorded token answer, with the grant's refresh token.
			return g.reply(r, 200, strings.Replace(g.token, `"access_token"`, `"refresh_token":"synthetic-refresh-1","access_token"`, 1)), nil
		}
		return g.reply(r, 200, g.token), nil
	}
	if r.Header.Get("Authorization") != "Bearer synthetic-access-1" {
		return g.reply(r, 401, `{"error":{"code":401}}`), nil
	}
	path := strings.TrimPrefix(r.URL.Path, "/calendar/v3")
	if path == "/users/me/calendarList" {
		return g.reply(r, 200, g.list), nil
	}
	parts := strings.Split(strings.TrimPrefix(path, "/calendars/"), "/")
	if len(parts) < 2 || parts[1] != "events" {
		return g.reply(r, 404, `{"error":{"code":404,"errors":[{"reason":"notFound"}]}}`), nil
	}
	cal, _ := url.PathUnescape(parts[0])
	items := g.events[cal]
	if items == nil {
		return g.reply(r, 404, `{"error":{"code":404,"errors":[{"reason":"notFound"}]}}`), nil
	}
	encode := func(v any) string { raw, _ := json.Marshal(v); return string(raw) }
	switch {
	case r.Method == "GET" && len(parts) == 2:
		list := []any{}
		for _, item := range items {
			list = append(list, item)
		}
		g.etag++
		return g.reply(r, 200, encode(map[string]any{"kind": "calendar#events", "items": list, "nextSyncToken": fmt.Sprintf("sync-%d", g.etag)})), nil
	case r.Method == "GET" && len(parts) == 3:
		item, ok := items[parts[2]]
		if !ok {
			return g.reply(r, 404, `{"error":{"code":404,"errors":[{"reason":"notFound"}]}}`), nil
		}
		return g.reply(r, 200, encode(item)), nil
	case r.Method == "POST" && len(parts) == 2:
		var item map[string]any
		if json.Unmarshal(body, &item) != nil {
			return g.reply(r, 400, `{"error":{"code":400}}`), nil
		}
		id, _ := item["id"].(string)
		if _, exists := items[id]; exists {
			return g.reply(r, 409, g.conflict), nil
		}
		g.etag++
		g.inserts++
		item["kind"], item["etag"], item["status"], item["iCalUID"] = "calendar#event", fmt.Sprintf(`"%d"`, 6000+g.etag), "confirmed", id+"@google.com"
		item["organizer"] = map[string]any{"email": "me@example.com", "self": true}
		delete(item, "conferenceData")
		items[id] = item
		if g.dropNext {
			g.dropNext = false
			return nil, errors.New("connection reset by peer")
		}
		return g.reply(r, 200, encode(item)), nil
	case r.Method == "PATCH" && len(parts) == 3:
		item, ok := items[parts[2]]
		if !ok {
			return g.reply(r, 404, `{"error":{"code":404,"errors":[{"reason":"notFound"}]}}`), nil
		}
		if match := r.Header.Get("If-Match"); match != "" && match != item["etag"] {
			return g.reply(r, 412, `{"error":{"code":412}}`), nil
		}
		var patch struct {
			Attendees []map[string]any `json:"attendees"`
		}
		_ = json.Unmarshal(body, &patch)
		attendees, _ := item["attendees"].([]any)
		for _, a := range attendees {
			attendee := a.(map[string]any)
			for _, p := range patch.Attendees {
				if strings.EqualFold(attendee["email"].(string), p["email"].(string)) {
					attendee["responseStatus"] = p["responseStatus"]
				}
			}
		}
		g.etag++
		g.patches++
		item["etag"] = fmt.Sprintf(`"%d"`, 7000+g.etag)
		return g.reply(r, 200, encode(item)), nil
	}
	return g.reply(r, 404, `{"error":{"code":404,"errors":[{"reason":"notFound"}]}}`), nil
}

func TestCalendarDirectGoogleEndToEnd(t *testing.T) {
	ctx := context.Background()
	fake := newGoogleFake(t)
	httpClient := &http.Client{Transport: fake}
	imap, _ := host.NewDeviceSecretRef(gdAccount, host.SecretKindIMAPPassword)
	smtp, _ := host.NewDeviceSecretRef(gdAccount, host.SecretKindSMTPPassword)
	ref, _ := host.NewDeviceSecretRef(gdAccount, host.SecretKindGoogleCalendarRefreshToken)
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
	db, err := calendarsqlite.Open(ctx, t.TempDir(), store.Writer, calendarsqlite.Options{Epoch: "e", Mail: mailPort, Now: clock.Now, SecretsRetired: engine.SecretsRetired})
	if err != nil {
		t.Fatal(err)
	}
	engine.Attach(db)
	t.Cleanup(func() {
		engine.Close()
		_ = db.Close()
	})

	// Google Calendar for an app-password Gmail account: no calendar grant yet, so a setup on the grant the account
	// holds asks for one (access_not_granted, before any request); the calendar consent's code then connects it: one
	// exchange, the grant kept under the calendar's own key, the mail's passwords untouched.
	if caps, _ := engine.Capabilities(gdAccount); len(caps.Providers) != 2 || caps.Providers[0] != "google" {
		t.Fatalf("capabilities %+v", caps)
	}
	result, err := engine.Configure(ctx, ConfigureRequest{AccountID: gdAccount, OperationID: "setup-none", GoogleExistingGrant: true})
	if err != nil || result.State != "failed" || result.Code != "access_not_granted" || fake.refresh != 0 {
		t.Fatalf("setup without a grant %+v %v (%d token calls)", result, err, fake.refresh)
	}
	if access, _ := engine.Access(ctx, gdAccount); access != AccessNeedsCalendarAccess {
		t.Fatalf("access %s, want needsCalendarAccess", access)
	}
	code := &accounts.GoogleAuthorizationCode{Code: "4/synthetic-code", Verifier: strings.Repeat("v", 43), RedirectURI: "http://127.0.0.1:53682/oauth/mail/google"}
	result, err = engine.Configure(ctx, ConfigureRequest{AccountID: gdAccount, OperationID: "setup-g", GoogleGrant: code})
	if err != nil || result.State != "confirmed" || result.Connection.Kind != "google" || result.Connection.AttendeeAddress != "me@example.com" || len(result.Connection.Calendars) != 2 {
		t.Fatalf("setup %+v %v", result, err)
	}
	if n := vault.calendarSecrets(); n != 0 {
		t.Fatalf("%d calendar secrets: a Google connection stores none", n)
	}
	if access, _ := engine.Access(ctx, gdAccount); access != AccessReady {
		t.Fatalf("access %s, want ready", access)
	}
	// Its exact retry answers the same result without redeeming the code again.
	if again, err := engine.Configure(ctx, ConfigureRequest{AccountID: gdAccount, OperationID: "setup-g", GoogleGrant: code}); err != nil || again.State != "confirmed" || fake.refresh != 1 {
		t.Fatalf("retry %+v %v (%d token calls)", again, err, fake.refresh)
	}
	connection := result.Connection.ID
	var primary string
	for _, c := range result.Connection.Calendars {
		if c.Name == "me@example.com" {
			primary = c.ID
		}
	}

	// Sync and the window.
	if _, err := engine.Refresh(ctx, gdAccount, ptr(week()), false); err != nil {
		t.Fatal(err)
	}
	view, err := engine.Window(ctx, gdAccount, week(), nil, false)
	if err != nil || view.Stale || len(view.Events) != 2 {
		t.Fatalf("window %+v %v", view, err)
	}

	// Create; the insert applies but its answer is lost. The retry of the command is the same operation, and the
	// worker's second insert meets the transcript's 409 and reads the event back: ONE event.
	fake.dropNext = true
	command := createCommand("create-g", connection, primary, "guest@example.test")
	if _, err := engine.Command(ctx, gdAccount, command); err != nil {
		t.Fatal(err)
	}
	inst := engine.current()
	for i := 0; i < 10; i++ {
		engine.Pass(ctx)
		if _, err := engine.Command(ctx, gdAccount, command); err != nil {
			t.Fatal(err)
		}
		op, _ := db.Operation(ctx, engine.accountID(gdAccount), "create-g")
		if op.Receipt.Calendar == "confirmed" {
			break
		}
		clock.Advance(3 * time.Hour)
	}
	op, err := db.Operation(ctx, engine.accountID(gdAccount), "create-g")
	if err != nil || op.Receipt.Calendar != "confirmed" || op.Receipt.Owner != "google" || op.Receipt.Delivery != "not_needed" {
		t.Fatalf("create receipt %+v %v (%v)", op.Receipt, err, inst != nil)
	}
	if fake.inserts != 1 {
		t.Fatalf("%d inserts, want ONE event", fake.inserts)
	}

	// RSVP to the transcript's invitation (Review, invite-uid@example.test) that came by mail: Google patches the self
	// attendee once and delivers the reply; nothing goes through the outbox.
	mailPort.messages["msg-g"] = calendarsqlite.MailMessage{Ref: device.MessageRef(gdAccount, "INBOX", 1, 9), From: []string{"organizer@example.test"}, Recipients: []string{"me@example.com"}}
	request := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Organizer//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:invite-uid@example.test\r\nDTSTAMP:20261110T090000Z\r\n" +
		"DTSTART:20261112T150000Z\r\nDTEND:20261112T160000Z\r\nSEQUENCE:2\r\nSUMMARY:Review\r\nORGANIZER:mailto:organizer@example.test\r\n" +
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:me@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if err := db.SaveInvitationParts(ctx, engine.accountID(gdAccount), "msg-g", []mail.CalendarPart{{Path: "2", Method: "REQUEST", ContentType: "text/calendar", Bytes: []byte(request)}}); err != nil {
		t.Fatal(err)
	}
	invitations, err := engine.Invitations(ctx, gdAccount, []string{"msg-g"})
	if err != nil || len(invitations) != 1 || invitations[0].State != "actionable" {
		t.Fatalf("invitations %+v %v", invitations, err)
	}
	accepted := calendar.Participation("accepted")
	rsvp := calendar.Command{OperationID: "rsvp-g", Connection: calendar.ConnectionID(connection), Generation: 1, Scope: "occurrence",
		Event: invitations[0].Event, Invitation: invitations[0].ID, Revision: invitations[0].Revision, Response: &accepted}
	if _, err := engine.Command(ctx, gdAccount, rsvp); err != nil {
		t.Fatalf("rsvp: %v", err)
	}
	for i := 0; i < 6; i++ {
		engine.Pass(ctx)
		if _, err := engine.Command(ctx, gdAccount, rsvp); err != nil {
			t.Fatal(err)
		}
		clock.Advance(3 * time.Hour)
	}
	op, err = db.Operation(ctx, engine.accountID(gdAccount), "rsvp-g")
	if err != nil || op.Receipt.Calendar != "confirmed" || op.Receipt.Owner != "google" {
		t.Fatalf("rsvp receipt %+v %v", op.Receipt, err)
	}
	if fake.patches != 1 {
		t.Fatalf("%d PATCHes, want ONE reply", fake.patches)
	}
	if len(outbox.enqueues) != 0 {
		t.Fatalf("Google's calendar mailed through the outbox: %v", outbox.enqueues)
	}
	// One token call: the code's exchange; its access token served everything after.
	if fake.refresh != 1 {
		t.Fatalf("%d token calls, want one", fake.refresh)
	}
	if !bytes.Equal(vault.values[ref], []byte("synthetic-refresh-1")) {
		t.Fatal("the calendar grant changed")
	}
	if !bytes.Equal(vault.values[imap], []byte("app password")) || !bytes.Equal(vault.values[smtp], []byte("app password")) {
		t.Fatal("the mail's passwords changed")
	}
	// The mail still signs in with its app password: no Google mail grant was written, and its state is untouched.
	mailGrant, _ := host.NewDeviceSecretRef(gdAccount, host.SecretKindGoogleRefreshToken)
	if _, written := vault.values[mailGrant]; written {
		t.Fatal("the calendar's sign-in wrote a Google mail grant")
	}
	if account, _ := tokens.Account(gdAccount); account.Auth != accounts.AuthPassword {
		t.Fatalf("mail auth %s, want password", account.Auth)
	}
	if state, _ := tokens.State(gdAccount); state != accounts.StateOK {
		t.Fatalf("mail state %s, want ok", state)
	}
	// The last Google connection's disconnect forgets the calendar grant without a request (it is never revoked:
	// revoking would end the client's every grant for the person).
	if _, err := engine.Disconnect(ctx, DisconnectRequest{AccountID: gdAccount, OperationID: "disconnect-g", ConnectionID: connection, ExpectedGeneration: 1}); err != nil {
		t.Fatal(err)
	}
	if fake.refresh != 1 {
		t.Fatal("the disconnect reached Google")
	}
	if bytes.Equal(vault.values[ref], []byte("synthetic-refresh-1")) {
		t.Fatal("the disconnect kept the calendar grant")
	}
	if access, _ := engine.Access(ctx, gdAccount); access != AccessConnect {
		t.Fatalf("access %s after the disconnect, want connect", access)
	}
	// The account's erasure (the apps' deletion) deletes a calendar grant in the background.
	_ = vault.Put(ctx, ref, []byte("synthetic-refresh-1"))
	if err := engine.EraseAccount(ctx, gdAccount); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := vault.Get(ctx, ref); errors.Is(err, host.ErrSecretNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the erasure kept the calendar grant")
		}
	}
}
