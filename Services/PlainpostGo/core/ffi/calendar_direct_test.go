package ffi

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/internal/caldavtest"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
)

// P7-e1 through the ABI: a Direct account's calendar on the device engine, against a CalDAV server and the device
// outbox's real SMTP send (the in-core SMTP fixture), and ResetStore's calendar half (the bounded wait, calendar_busy,
// force).

// The fixtures' days move with the clock (issue #12): they were written around a create on 2026-11-18, and the
// core sends a guest an invitation only for an event still ahead (invitation_past_event otherwise), so that create
// is tomorrow's now and every other date keeps its place around it (the standup five days before, the window from
// nine days before to five after).
var (
	directBerlin = func() *time.Location {
		location, err := time.LoadLocation("Europe/Berlin")
		if err != nil {
			panic(err)
		}
		return location
	}()
	directShift = func() int {
		tomorrow := time.Now().In(directBerlin).AddDate(0, 0, 1)
		day := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 0, 0, 0, 0, time.UTC)
		return int(day.Sub(time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)).Hours() / 24)
	}()
)

// directDay is November day of 2026 as the fixtures were written, moved by directShift.
func directDay(day int) time.Time { return time.Date(2026, 11, day+directShift, 0, 0, 0, 0, time.UTC) }

// directICalDay and directISODay spell directDay(day) as iCalendar (20261113) and ISO 8601 (2026-11-13) dates.
func directICalDay(day int) string { return directDay(day).Format("20060102") }
func directISODay(day int) string  { return directDay(day).Format(time.DateOnly) }

var directSeeded = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost tests//EN\r\nBEGIN:VEVENT\r\nUID:standup\r\nDTSTAMP:" + directICalDay(1) + "T090000Z\r\n" +
	"DTSTART;TZID=Europe/Berlin:" + directICalDay(13) + "T100000\r\nDTEND;TZID=Europe/Berlin:" + directICalDay(13) + "T103000\r\nSUMMARY:Standup\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

type directWorld struct {
	*accountWorld
	dav    *caldavtest.Server
	smtpID int64
}

// directEpoch is the core's "now" in the Direct calendar tests: before the fixed events below (the 13 November
// standup, the 18 November create), so an invitation is never past whatever the wall clock says.
var directEpoch = time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)

// pinnedClock is the wall clock moved to start at an epoch: time still passes (leases, waits and timers run as in
// production), but the dates the core judges against are the test's.
type pinnedClock struct{ offset time.Duration }

func newPinnedClock(epoch time.Time) pinnedClock { return pinnedClock{offset: epoch.Sub(time.Now())} }

func (c pinnedClock) Now() time.Time { return time.Now().Add(c.offset) }

func (pinnedClock) NewTimer(d time.Duration) nodeclient.Timer { return systemClock{}.NewTimer(d) }

// newDirectWorld is a writer core with acc_me registered (password; SMTP to the fixture, whose roots the outbox
// trusts) and a CalDAV server whose roots the calendar trusts. The core's clock starts at directEpoch.
func newDirectWorld(t *testing.T) *directWorld {
	t.Helper()
	nodeLaneTestOptions = &nodeLaneOptions{Clock: newPinnedClock(directEpoch)}
	t.Cleanup(func() { nodeLaneTestOptions = nil })
	dav := caldavtest.New(t)
	calendarTestRoots = dav.Roots()
	t.Cleanup(func() { calendarTestRoots, jobsTestAnchors = nil, nil })
	w := newAccountWorld(t, nil)
	port, der, smtpID := w.smtpFixture("plain", "pw")
	raw, err := base64.StdEncoding.DecodeString(der)
	if err != nil {
		t.Fatal(err)
	}
	jobsTestAnchors = [][]byte{raw}
	w.vault.set("acc_me/imapPassword", "pw")
	w.vault.set("acc_me/smtpPassword", "pw")
	w.register("password", "", port)
	w.ok(w.submit(`{"kind":"ResetStore","force":true}`)) // an outbox that trusts the fixture's roots
	// The host finishes its storage import before the reset outbox may enqueue.
	w.ok(w.submit(`{"kind":"CarryOverHeld"}`))
	return &directWorld{accountWorld: w, dav: dav, smtpID: smtpID}
}

func (w *directWorld) configure(operationID string) api.CalendarConnectionResult {
	w.t.Helper()
	result := w.ok(w.submit(fmt.Sprintf(`{"kind":"CalendarConfigure","accountID":"acc_me","command":{"kind":"caldav","operationID":%q,"expectedGeneration":0,`+
		`"caldav":{"endpoint":%q,"username":%q,"password":%q,"approvedRedirectOrigins":[]}}}`, operationID, w.dav.Endpoint(), caldavtest.Username, caldavtest.Password))).CalendarConnectionResult
	if result == nil || result.State != api.CalendarWireStepStateConfirmed || len(result.Connection.Calendars) != 1 {
		w.t.Fatalf("configure: %+v", result)
	}
	return *result
}

func (w *directWorld) receipt(operationID string) api.CalendarWireReceipt {
	w.t.Helper()
	receipts := w.ok(w.call(fmt.Sprintf(`{"kind":"CalendarReceipts","accountID":"acc_me","operationIDs":[%q]}`, operationID))).CalendarReceiptsResult
	if receipts == nil || len(receipts.Receipts) != 1 {
		w.t.Fatalf("receipts: %+v", receipts)
	}
	return receipts.Receipts[0]
}

func (w *directWorld) waitReceipt(operationID string, done func(api.CalendarWireReceipt) bool) api.CalendarWireReceipt {
	w.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		r := w.receipt(operationID)
		if done(r) {
			return r
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("receipt %s stays %+v", operationID, r)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (w *directWorld) smtpMessages() []api.DebugSMTPFixtureMessage {
	w.t.Helper()
	return w.ok(w.call(fmt.Sprintf(`{"kind":"DebugSMTPFixtureReport","fixtureID":%d}`, w.smtpID))).DebugSMTPFixtureReportResult.Messages
}

// directCreate creates "Design sync" tomorrow at 10:00 in Berlin (directDay(18)): still ahead, so its guests are
// invited.
func directCreate(operationID string, connection api.CalendarWireConnection, guests string) string {
	day := directISODay(18)
	return fmt.Sprintf(`{"kind":"CalendarCommand","accountID":"acc_me","command":{"operationID":%q,"connectionID":%q,"generation":%d,"eventID":"","invitationID":"","revision":"","scope":"occurrence",`+
		`"create":{"calendarID":%q,"title":"Design sync","location":"","notes":"","start":{"kind":"date_time","value":"%sT10:00:00","timezone":"Europe/Berlin"},`+
		`"end":{"kind":"date_time","value":"%sT11:00:00","timezone":"Europe/Berlin"},"repeat":"none","guests":[%s],"conference":"none"}}}`,
		operationID, connection.ID, connection.Generation, connection.Calendars[0].ID, day, day, guests)
}

var directWindow = `"window":{"start":"` + directBerlinMidnight(9) + `","end":"` + directBerlinMidnight(23) + `","timezone":"Europe/Berlin"}`

// directBerlinTime is hour o'clock on directDay(day) in Berlin.
func directBerlinTime(day, hour int) time.Time {
	d := directDay(day)
	return time.Date(d.Year(), d.Month(), d.Day(), hour, 0, 0, 0, directBerlin)
}

// directBerlinMidnight is the start of directDay(day) in Berlin, as RFC 3339 (2026-11-09T00:00:00+01:00).
func directBerlinMidnight(day int) string { return directBerlinTime(day, 0).Format(time.RFC3339) }

func TestCalendarDirectThroughTheABI(t *testing.T) {
	w := newDirectWorld(t)
	w.dav.Put("standup.ics", directSeeded)

	access := w.ok(w.call(`{"kind":"CalendarAccess","accountID":"acc_me"}`)).CalendarAccessResult
	if access.Route != api.CalendarRouteDirect || access.State != api.CalendarAccessStateConnect {
		t.Fatalf("access before setup %+v", access)
	}
	if caps := w.ok(w.submit(`{"kind":"CalendarCapabilities","accountID":"acc_me"}`)).CalendarCapabilitiesResult; !caps.Enabled || len(caps.Providers) != 1 {
		t.Fatalf("capabilities %+v", caps)
	}
	result := w.configure("setup-1")
	connection := result.Connection
	// The password is in the calendar scope of the vault, never in the store.
	key := "acc_me/calendarPassword/" + connection.ID
	if stored := w.vault.value(key); !strings.Contains(stored, "generations") {
		t.Fatalf("calendar secret %q (vault %v)", stored, w.vault.entries())
	}
	if access := w.ok(w.call(`{"kind":"CalendarAccess","accountID":"acc_me"}`)).CalendarAccessResult; access.State != api.CalendarAccessStateReady {
		t.Fatalf("access after setup %+v", access)
	}

	refreshed := w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["acc_me"],` + directWindow + `,"subscribe":true}`)).CalendarRefreshResult
	if len(refreshed.Accounts) != 1 || refreshed.Accounts[0].Problem != nil || refreshed.Accounts[0].RefreshedAt == nil {
		t.Fatalf("refresh %+v", refreshed.Accounts)
	}
	window := w.ok(w.call(`{"kind":"CalendarWindow","accountIDs":["acc_me"],` + directWindow + `,"showDeclined":false}`)).CalendarWindowResult
	if len(window.Events) != 1 || window.Events[0].Event.Title != "Standup" || window.Events[0].Color != "#3366ff" || window.Accounts[0].Stale ||
		window.Events[0].StartInstant != directBerlinTime(13, 10).UnixMilli() {
		t.Fatalf("window %+v", window)
	}
	event := w.ok(w.call(fmt.Sprintf(`{"kind":"CalendarEvent","accountID":"acc_me","eventID":%q}`, window.Events[0].Event.ID))).CalendarEventResult
	if event.Event.Title != "Standup" {
		t.Fatalf("event %+v", event)
	}

	// A create with a guest: written once, its invitation sent once through the device outbox's SMTP.
	receipt := w.ok(w.submit(directCreate("create-1", connection, `"ada@example.com"`))).CalendarCommandResult.Receipt
	if receipt.Calendar != api.CalendarWireStepStatePending {
		t.Fatalf("receipt %+v", receipt)
	}
	// The app's retry (its reply lost) is the same operation.
	if again := w.ok(w.submit(directCreate("create-1", connection, `"ada@example.com"`))).CalendarCommandResult.Receipt; again.OperationID != "create-1" {
		t.Fatalf("retry %+v", again)
	}
	done := w.waitReceipt("create-1", func(r api.CalendarWireReceipt) bool { return r.Delivery == api.CalendarWireStepStateConfirmed })
	if done.Calendar != api.CalendarWireStepStateConfirmed || done.EventID == "" {
		t.Fatalf("receipt %+v", done)
	}
	messages := w.smtpMessages()
	if len(messages) != 1 || messages[0].From != "me@example.com" || len(messages[0].To) != 1 || messages[0].To[0] != "ada@example.com" {
		t.Fatalf("SMTP %+v", messages)
	}
	data, _ := base64.StdEncoding.DecodeString(messages[0].DataBase64)
	if !strings.Contains(string(data), "method=REQUEST") {
		t.Fatalf("the message isn't an iMIP REQUEST:\n%s", data)
	}
	if n := w.dav.PutCount(); n != 1 {
		t.Fatalf("%d PUTs", n)
	}
	w.events.waitFor(t, "calendarChanged receipts", func(e api.EventEnvelope) bool {
		return e.Event.CalendarChanged != nil && e.Event.CalendarChanged.Scope == api.CalendarChangedScopeReceipts
	})

	// A disconnect deletes the calendar-scope password and leaves mail's untouched.
	disconnected := w.ok(w.submit(fmt.Sprintf(`{"kind":"CalendarDisconnect","accountID":"acc_me","operationID":"disconnect-1","connectionID":%q,"expectedGeneration":1}`, connection.ID))).CalendarConnectionResult
	if disconnected.State != api.CalendarWireStepStateConfirmed {
		t.Fatalf("disconnect %+v", disconnected)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, left := w.vault.secret(key)
		if !left {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the disconnect left the CalDAV password")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if w.vault.value("acc_me/smtpPassword") != "pw" {
		t.Fatal("the disconnect touched mail's credentials")
	}
}

// ResetStore's calendar half (decision 6): a write in flight past the bound is calendar_busy and nothing changes;
// force goes on and carries the step over as uncertain, whose read-back then confirms ONE event.
func TestCalendarDirectResetStoreBusyAndForce(t *testing.T) {
	w := newDirectWorld(t)
	calendarResetBound = 300 * time.Millisecond
	t.Cleanup(func() { calendarResetBound = 15 * time.Second })
	connection := w.configure("setup-1").Connection
	release := w.dav.HoldPuts()
	t.Cleanup(release)
	w.ok(w.submit(directCreate("create-held", connection, "")))
	w.waitReceipt("create-held", func(r api.CalendarWireReceipt) bool { return r.Calendar == api.CalendarWireStepStateInFlight })

	start := time.Now()
	busy := w.submit(`{"kind":"ResetStore"}`)
	if busy.Ok || busy.Error.Code != api.CoreErrorCodeCalendarBusy || busy.Error.CalendarBusy == nil || busy.Error.CalendarBusy.Steps < 1 {
		t.Fatalf("ResetStore = %+v", busy.Error)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the bounded wait took %v", elapsed)
	}
	// Nothing changed: the calendar still answers, the step still in flight.
	if r := w.receipt("create-held"); r.Calendar != api.CalendarWireStepStateInFlight {
		t.Fatalf("after calendar_busy %+v", r)
	}

	forced := w.submit(`{"kind":"ResetStore","force":true}`)
	if !forced.Ok {
		t.Fatalf("forced ResetStore = %+v", forced.Error)
	}
	release()
	// The carried-over step is uncertain (or already read back); the read-back confirms it, written once.
	w.waitReceipt("create-held", func(r api.CalendarWireReceipt) bool { return r.Calendar == api.CalendarWireStepStateConfirmed })
	if n := w.dav.PutCount(); n != 1 {
		t.Fatalf("%d PUTs across the forced reset, want one", n)
	}
	if n := w.dav.Count(); n != 1 {
		t.Fatalf("%d events, want one", n)
	}
}

// Decision 16 through the core's hook: Direct → Node disconnects the device calendar.
func TestCalendarDirectSourceHook(t *testing.T) {
	w := newDirectWorld(t)
	connection := w.configure("setup-1").Connection
	c := lookup(w.handle)
	w.ok(w.call(`{"kind":"JournalIntent","ops":[{"kind":"CacheAccountSetup","accountID":"acc_me","directSource":true,
		"inbox":{"id":"mbx_acc_me_inbox","name":"INBOX","path":"INBOX","specialUse":"\\Inbox"}}]}`))
	w.ok(w.call(`{"kind":"JournalIntent","ops":[{"kind":"ReplaceMailSource","expectedGeneration":1,"deliveryJobsUnresolved":false,
		"jobsUnresolved":false,"deletionPending":false,"source":{"accountID":"acc_me","kind":"node_backed","mode":"node",
		"nodeID":"6f1c2a8e-4b7d-4c1e-9a3f-2d5e8b9c0a1f","logicalMailboxID":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"providerIdentity":"imap:me@example.com","generation":2}}]}`))
	if err := c.calendarSourceChanged(c.ctx, "acc_me", api.CalendarRouteDirect, api.CalendarRouteNode); err != nil {
		t.Fatal(err)
	}
	engine, err := c.writerEngine(c.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if connections, err := engine.Connections(c.ctx, "acc_me"); err != nil || len(connections) != 0 {
		t.Fatalf("connections after the switch %+v %v", connections, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, left := w.vault.secret("acc_me/calendarPassword/" + connection.ID)
		if !left {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the switch left the CalDAV password")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var directInvitation = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Organizer//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:review-abi@example.org\r\n" +
	"DTSTAMP:" + directICalDay(10) + "T090000Z\r\nDTSTART:" + directICalDay(16) + "T150000Z\r\nDTEND:" + directICalDay(16) + "T160000Z\r\nSEQUENCE:0\r\nSUMMARY:Review\r\n" +
	"ORGANIZER;CN=Olga:mailto:organizer@example.org\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:me@example.com\r\n" +
	"ATTENDEE;PARTSTAT=ACCEPTED:mailto:organizer@example.org\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// seedInvitationMail stores a received message and its calendar part, as a device sync (P7-i1's hook) would.
func (w *directWorld) seedInvitationMail(messageID, ics string) {
	w.t.Helper()
	c := lookup(w.handle)
	ctx := c.ctx
	if err := c.sync.store.ExecForTest(ctx, `INSERT INTO messages (id, thread_id, from_email, subject, preview, smart_category, account_id, to_emails)
        VALUES (?, 'thr-invite', 'organizer@example.org', 'Invitation: Review', 'Review', 'primary', 'acc_me', 'me@example.com')`, messageID); err != nil {
		w.t.Fatal(err)
	}
	if err := c.sync.store.ExecForTest(ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc_me', 'INBOX', 1, 42, ?)`, messageID); err != nil {
		w.t.Fatal(err)
	}
	db, release, err := c.calendarStore(ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	defer release()
	account, _ := device.AccountIdentity("acc_me")
	if err := db.SaveInvitationParts(ctx, account, messageID, []mail.CalendarPart{{Path: "2", Method: "REQUEST", ContentType: "text/calendar", Bytes: []byte(ics)}}); err != nil {
		w.t.Fatal(err)
	}
}

// An RSVP through the ABI: the invitation read from the mail, the response, ONE REPLY through the outbox's SMTP,
// and a repeated tap is the same operation.
func TestCalendarDirectRSVPSendsOneReply(t *testing.T) {
	w := newDirectWorld(t)
	connection := w.configure("setup-1").Connection
	w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["acc_me"],` + directWindow + `,"subscribe":false}`))
	w.seedInvitationMail("msg-invite", directInvitation)
	invitations := w.ok(w.call(`{"kind":"CalendarInvitations","accountID":"acc_me","messageIDs":["msg-invite"]}`)).CalendarInvitationsResult.Invitations
	if len(invitations) != 1 || invitations[0].State != api.CalendarWireInvitationStateActionable || invitations[0].Title != "Review" {
		t.Fatalf("invitations %+v", invitations)
	}
	v := invitations[0]
	rsvp := fmt.Sprintf(`{"kind":"CalendarCommand","accountID":"acc_me","command":{"operationID":"rsvp-1","connectionID":%q,"generation":%d,"eventID":%q,"invitationID":%q,"revision":%q,"scope":"occurrence","response":"accepted"}}`,
		connection.ID, connection.Generation, v.EventID, v.ID, v.Revision)
	w.ok(w.submit(rsvp))
	w.ok(w.submit(rsvp)) // a transport retry
	// A relaunched card generates a new operation ID for the same invitation revision.
	w.ok(w.submit(strings.Replace(rsvp, "rsvp-1", "rsvp-after-relaunch", 1)))
	done := w.waitReceipt("rsvp-1", func(r api.CalendarWireReceipt) bool { return r.Delivery == api.CalendarWireStepStateConfirmed })
	if done.Owner != api.CalendarWireDeliveryEmail || done.Calendar != api.CalendarWireStepStateConfirmed {
		t.Fatalf("rsvp %+v", done)
	}
	w.ok(w.submit(strings.Replace(rsvp, "rsvp-1", "rsvp-after-confirmation", 1)))
	messages := w.smtpMessages()
	if len(messages) != 1 || messages[0].To[0] != "organizer@example.org" {
		t.Fatalf("SMTP %+v", messages)
	}
	data, _ := base64.StdEncoding.DecodeString(messages[0].DataBase64)
	if !strings.Contains(string(data), "method=REPLY") || !strings.Contains(string(data), "PARTSTAT=ACCEPTED") {
		t.Fatalf("not an accepting REPLY:\n%s", data)
	}
	if n := w.dav.UIDCount("review-abi@example.org"); n != 1 {
		t.Fatalf("%d attendee copies", n)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(w.smtpMessages()); n != 1 {
		t.Fatalf("%d messages after the repeat", n)
	}
}

// G5: a reader core keeps its engine (and its window answers, at one data_version) across calls; a write by the
// writer core is still read at once.
func TestCalendarDirectReaderWindowFollowsTheWriter(t *testing.T) {
	w := newDirectWorld(t)
	w.dav.Put("standup.ics", directSeeded)
	connection := w.configure("setup-1").Connection
	w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["acc_me"],` + directWindow + `,"subscribe":false}`))
	readerEvents := newRecorder()
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": lookup(w.handle).config.DataDir}, readerEvents.host())
	mustOK(t, calendarSubmitted(t, reader, readerEvents, 1, `{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":"127.0.0.1","port":993,"security":"ssl"},"smtp":{"host":"127.0.0.1","port":465,"security":"implicitTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`))
	titles := func() []string {
		window := mustOK(t, calendarCall(t, reader, `{"kind":"CalendarWindow","accountIDs":["acc_me"],`+directWindow+`,"showDeclined":false}`)).CalendarWindowResult
		var out []string
		for _, e := range window.Events {
			out = append(out, e.Event.Title)
		}
		return out
	}
	for range 3 {
		if got := titles(); len(got) != 1 || got[0] != "Standup" {
			t.Fatalf("reader window %v", got)
		}
	}
	w.ok(w.submit(directCreate("create-1", connection, "")))
	w.waitReceipt("create-1", func(r api.CalendarWireReceipt) bool { return r.Calendar == api.CalendarWireStepStateConfirmed })
	deadline := time.Now().Add(5 * time.Second)
	for got := titles(); len(got) != 2; got = titles() {
		if time.Now().After(deadline) {
			t.Fatalf("the reader still reads %v after the writer's create", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
