package calendar

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
)

func calDAVConfiguration(endpoint string) *setup.CalDAVConfiguration {
	return &setup.CalDAVConfiguration{Endpoint: endpoint, Username: "me", Password: "dav-secret", ApprovedRedirectOrigins: []string{}}
}

const seededEvent = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost tests//EN\r\nBEGIN:VEVENT\r\nUID:standup\r\nDTSTAMP:20261101T090000Z\r\n" +
	"DTSTART;TZID=Europe/Berlin:20261113T100000\r\nDTEND;TZID=Europe/Berlin:20261113T103000\r\nSUMMARY:Standup\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

const invitationRequest = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Organizer//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:review-2026@example.test\r\n" +
	"DTSTAMP:20261110T090000Z\r\nDTSTART:20261116T150000Z\r\nDTEND:20261116T160000Z\r\nSEQUENCE:0\r\nSUMMARY:Review\r\n" +
	"ORGANIZER;CN=Olga:mailto:organizer@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:" + testEmail + "\r\n" +
	"ATTENDEE;PARTSTAT=ACCEPTED:mailto:organizer@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func week() calendar.Window {
	return calendar.Window{Start: time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC), Timezone: "Europe/Berlin"}
}

func createCommand(operationID, connection, calendarID string, guests ...string) calendar.Command {
	if guests == nil {
		guests = []string{}
	}
	return calendar.Command{OperationID: operationID, Connection: calendar.ConnectionID(connection), Generation: 1, Scope: "occurrence",
		Create: &calendar.Create{Calendar: calendar.CalendarID(calendarID), Title: "Design sync", Repeat: "none", Guests: guests, Conference: "none",
			Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-11-18T10:00:00", Timezone: "Europe/Berlin"},
			End:   calendar.CalendarTime{Kind: "date_time", Value: "2026-11-18T11:00:00", Timezone: "Europe/Berlin"}}}
}

// TestCalendarDirectEndToEnd is the row's transcript of a Direct account's calendar: setup → sync → window → create
// → a lost reply → the retry makes ONE event → an RSVP sends ONE REPLY.
func TestCalendarDirectEndToEnd(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.dav.Put("standup.ics", seededEvent)

	if access, _ := w.engine.Access(ctx, testAccountID); access != AccessConnect {
		t.Fatalf("access before setup %q, want connect", access)
	}
	connection := w.configureCalDAV("setup-1")
	if access, _ := w.engine.Access(ctx, testAccountID); access != AccessReady {
		t.Fatalf("access after setup %q", access)
	}
	if n := w.vault.calendarSecrets(); n != 1 {
		t.Fatalf("%d calendar secrets, want the connection's one", n)
	}
	// An exact retry of the setup answers its stored result.
	again, err := w.engine.Configure(ctx, ConfigureRequest{AccountID: testAccountID, OperationID: "setup-1", CalDAV: calDAVConfiguration(w.dav.Endpoint())})
	if err != nil || again.Connection.ID != connection || again.State != "confirmed" {
		t.Fatalf("setup retry %+v %v", again, err)
	}
	connections, err := w.engine.Connections(ctx, testAccountID)
	if err != nil || len(connections) != 1 || connections[0].AttendeeAddress != testEmail || connections[0].SendingMailbox == "" || connections[0].Calendars[0].Color != "#3366ff" {
		t.Fatalf("connections %+v %v", connections, err)
	}
	calendarID := connections[0].Calendars[0].ID

	// Sync: the window is stale until a refresh reads the provider.
	view, err := w.engine.Window(ctx, testAccountID, week(), nil, false)
	if err != nil || !view.Stale {
		t.Fatalf("window before refresh %+v %v", view, err)
	}
	if _, err := w.engine.Refresh(ctx, testAccountID, ptr(week()), true); err != nil {
		t.Fatal(err)
	}
	view, err = w.engine.Window(ctx, testAccountID, week(), nil, false)
	if err != nil || view.Stale || len(view.Events) != 1 || view.Events[0].Event.Title != "Standup" || view.Events[0].Color != "#3366ff" {
		t.Fatalf("window %+v %v", view, err)
	}
	if hidden, _ := w.engine.Window(ctx, testAccountID, week(), []string{calendarID}, false); len(hidden.Events) != 0 {
		t.Fatal("a hidden calendar's events are shown")
	}

	// Create with a guest; the provider applies the PUT, but its reply is lost.
	w.dav.DropNextPutReply()
	command := createCommand("create-1", connection, calendarID, "ada@example.test")
	receipt, err := w.engine.Command(ctx, testAccountID, command)
	if err != nil || receipt.Calendar != "pending" {
		t.Fatalf("create %+v %v", receipt, err)
	}
	w.pass()
	// The lost reply is read back, never written again: the provider's copy proves the create.
	if got := w.journal("create-1"); !strings.HasPrefix(got, "confirmed/") {
		t.Fatalf("after the lost reply %s, want the read-back to confirm it", got)
	}
	// The app retries the same command (its reply was lost too): the same operation, never a second one.
	retry, err := w.engine.Command(ctx, testAccountID, command)
	if err != nil || retry.OperationID != "create-1" {
		t.Fatalf("retry %+v %v", retry, err)
	}
	w.passUntil(func() bool { return strings.HasPrefix(w.journal("create-1"), "confirmed/") })
	if n := w.dav.PutCount(); n != 1 {
		t.Fatalf("%d PUTs, want one write", n)
	}
	if n := w.dav.Count(); n != 2 {
		t.Fatalf("%d events on the server, want the seeded one and ONE new event", n)
	}
	// The invitation to the guest is queued in the outbox, then sent once.
	w.passUntil(func() bool { return w.journal("create-1") == "confirmed/queued" })
	if got := w.receipt("create-1"); got != "confirmed/in_flight" {
		t.Fatalf("wire receipt %s: a queued delivery reads in_flight", got)
	}
	w.outbox.run(t, w.engine)
	if got := w.journal("create-1"); got != "confirmed/confirmed" {
		t.Fatalf("after the outbox %s", got)
	}
	if requests := w.outbox.sentWith("REQUEST"); len(requests) != 1 || requests[0].To[0] != "ada@example.test" {
		t.Fatalf("invitations %+v", requests)
	}

	// RSVP to an invitation that came by mail: ONE REPLY.
	w.mail.messages["msg-invite"] = calendarsqlite.MailMessage{Ref: device.MessageRef(testAccountID, "INBOX", 1, 7), ThreadID: "thr-1",
		From: []string{"organizer@example.test"}, Recipients: []string{testEmail}}
	a := w.engine.accountID(testAccountID)
	if err := w.store.SaveInvitationParts(ctx, a, "msg-invite", []mail.CalendarPart{{Path: "2", Method: "REQUEST", ContentType: "text/calendar", Bytes: []byte(invitationRequest)}}); err != nil {
		t.Fatal(err)
	}
	invitations, err := w.engine.Invitations(ctx, testAccountID, []string{"msg-invite"})
	if err != nil || len(invitations) != 1 || invitations[0].State != "actionable" {
		t.Fatalf("invitations %+v %v", invitations, err)
	}
	accepted := calendar.Participation("accepted")
	rsvp := calendar.Command{OperationID: "rsvp-1", Connection: calendar.ConnectionID(connection), Generation: 1, Scope: "occurrence",
		Event: invitations[0].Event, Invitation: invitations[0].ID, Revision: invitations[0].Revision, Response: &accepted}
	if _, err := w.engine.Command(ctx, testAccountID, rsvp); err != nil {
		t.Fatalf("rsvp: %v", err)
	}
	w.passUntil(func() bool { return w.journal("rsvp-1") == "confirmed/queued" })
	// The same RSVP again (a second tap, a lost reply) is the same operation.
	if _, err := w.engine.Command(ctx, testAccountID, rsvp); err != nil {
		t.Fatalf("rsvp retry: %v", err)
	}
	w.outbox.run(t, w.engine)
	w.pass()
	w.outbox.run(t, w.engine)
	if replies := w.outbox.sentWith("REPLY"); len(replies) != 1 || replies[0].To[0] != "organizer@example.test" || replies[0].From != testEmail {
		t.Fatalf("replies %+v", replies)
	}
	if got := w.journal("rsvp-1"); got != "confirmed/confirmed" {
		t.Fatalf("rsvp %s", got)
	}
	if n := w.dav.UIDCount("review-2026@example.test"); n != 1 {
		t.Fatalf("%d attendee copies, want one", n)
	}
}

func ptr[T any](v T) *T { return &v }

// A crash after the enqueue, before the step was recorded queued: the step is still pending, the next claim
// enqueues again and finds the row it made. One message.
func TestCalendarCrashAfterEnqueueBeforeQueuedSendsOneMessage(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	connection := w.configureCalDAV("setup-1")
	connections, _ := w.engine.Connections(ctx, testAccountID)
	if _, err := w.engine.Command(ctx, testAccountID, createCommand("create-crash", connection, connections[0].Calendars[0].ID, "ada@example.test")); err != nil {
		t.Fatal(err)
	}
	crashed := errors.New("crash")
	inst := w.engine.current()
	inst.worker.Checkpoint = func(at string) error {
		if at == "after_enqueue" {
			return crashed
		}
		return nil
	}
	w.passUntil(func() bool { return len(w.outbox.enqueues) > 0 })
	if got := w.journal("create-crash"); got != "confirmed/pending" {
		t.Fatalf("after the crash %s, want the delivery still pending", got)
	}
	w.restart()
	w.passUntil(func() bool { return w.journal("create-crash") == "confirmed/queued" })
	if n := len(w.outbox.rows); n != 1 || len(w.outbox.enqueues) != 2 {
		t.Fatalf("%d outbox rows from %d enqueues, want one row", n, len(w.outbox.enqueues))
	}
	w.outbox.run(t, w.engine)
	if n := len(w.outbox.sentWith("REQUEST")); n != 1 {
		t.Fatalf("%d messages, want one", n)
	}
	if got := w.journal("create-crash"); got != "confirmed/confirmed" {
		t.Fatalf("%s", got)
	}
}

// A restart with queued steps: the outcome the hook never delivered (the process died) is reconciled from the
// outbox; a row that's gone (and no carry-over holds it) is uncertain, never sent again.
func TestCalendarRestartReconcilesQueuedSteps(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	connection := w.configureCalDAV("setup-1")
	connections, _ := w.engine.Connections(ctx, testAccountID)
	cal := connections[0].Calendars[0].ID
	for _, id := range []string{"create-a", "create-b", "create-c"} {
		command := createCommand(id, connection, cal, "ada@example.test")
		command.Create.Title = "Event " + id
		if _, err := w.engine.Command(ctx, testAccountID, command); err != nil {
			t.Fatal(err)
		}
	}
	w.passUntil(func() bool {
		return w.journal("create-a") == "confirmed/queued" && w.journal("create-b") == "confirmed/queued" && w.journal("create-c") == "confirmed/queued"
	})
	// The outbox sent a and failed b while the process was gone; c's row is lost with the mail file.
	w.outbox.settle("create-a", device.PreparedSent)
	w.outbox.settle("create-b", device.PreparedFailed)
	delete(w.outbox.rows, "create-c")
	w.restart()
	w.pass()
	if got := w.journal("create-a"); got != "confirmed/confirmed" {
		t.Fatalf("a: %s", got)
	}
	if got := w.journal("create-b"); got != "confirmed/failed" {
		t.Fatalf("b: %s", got)
	}
	if got := w.journal("create-c"); got != "confirmed/uncertain" {
		t.Fatalf("c: %s, want uncertain (never sent again)", got)
	}
	enqueues := len(w.outbox.enqueues)
	w.pass()
	if len(w.outbox.enqueues) != enqueues {
		t.Fatal("a settled or uncertain delivery was enqueued again")
	}
}

// After SMTP acceptance, before the outcome reached the calendar: the outbox's row is uncertain, the step follows,
// and nothing sends it again.
func TestCalendarUncertainSendIsNeverResent(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	connection := w.configureCalDAV("setup-1")
	connections, _ := w.engine.Connections(ctx, testAccountID)
	if _, err := w.engine.Command(ctx, testAccountID, createCommand("create-u", connection, connections[0].Calendars[0].ID, "ada@example.test")); err != nil {
		t.Fatal(err)
	}
	w.passUntil(func() bool { return w.journal("create-u") == "confirmed/queued" })
	w.outbox.mu.Lock()
	w.outbox.rows["create-u"].State = device.PreparedUncertain
	out := *w.outbox.rows["create-u"]
	w.outbox.mu.Unlock()
	w.engine.SettleMail(out)
	if got := w.journal("create-u"); got != "confirmed/uncertain" {
		t.Fatalf("%s", got)
	}
	enqueues := len(w.outbox.enqueues)
	w.clock.Advance(24 * time.Hour)
	w.pass()
	w.pass()
	if len(w.outbox.enqueues) != enqueues {
		t.Fatal("an uncertain delivery was enqueued again")
	}
}

// A queued message whose connection was reconnected (a newer generation) is cancelled by the fence and its step
// fails as superseded.
func TestCalendarSupersededGenerationFenceCancels(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	connection := w.configureCalDAV("setup-1")
	connections, _ := w.engine.Connections(ctx, testAccountID)
	if _, err := w.engine.Command(ctx, testAccountID, createCommand("create-s", connection, connections[0].Calendars[0].ID, "ada@example.test")); err != nil {
		t.Fatal(err)
	}
	w.passUntil(func() bool { return w.journal("create-s") == "confirmed/queued" })
	// Reconnect: generation 2 supersedes the queued message's generation 1.
	result, err := w.engine.Configure(ctx, ConfigureRequest{AccountID: testAccountID, OperationID: "setup-2", ConnectionID: connection, ExpectedGeneration: 1,
		CalDAV: calDAVConfiguration(w.dav.Endpoint())})
	if err != nil || result.State != "confirmed" || result.Connection.Generation != 2 {
		t.Fatalf("reconnect %+v %v", result, err)
	}
	w.outbox.run(t, w.engine)
	if n := len(w.outbox.sentWith("REQUEST")); n != 0 {
		t.Fatalf("%d messages: a superseded message went out", n)
	}
	op, err := w.store.Operation(ctx, w.engine.accountID(testAccountID), "create-s")
	if err != nil || op.Receipt.Delivery != "failed" || op.Receipt.Code != calendar.CodeSuperseded {
		t.Fatalf("receipt %+v %v", op.Receipt, err)
	}
	// The reconnect kept only the new generation's password.
	if n := w.vault.calendarSecrets(); n != 1 {
		t.Fatalf("%d calendar secrets", n)
	}
}

// Decision 16: Direct → Node disconnects the device calendar (rows, password) and cancels its queued mail; the
// Google grant (there is none here) is never touched.
func TestCalendarSourceChangeToNodeDisconnects(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	connection := w.configureCalDAV("setup-1")
	connections, _ := w.engine.Connections(ctx, testAccountID)
	if _, err := w.engine.Command(ctx, testAccountID, createCommand("create-n", connection, connections[0].Calendars[0].ID, "ada@example.test")); err != nil {
		t.Fatal(err)
	}
	w.passUntil(func() bool { return w.journal("create-n") == "confirmed/queued" })
	w.direct = false
	if err := w.engine.SourceChanged(ctx, testAccountID, true, time.Second); err != nil {
		t.Fatal(err)
	}
	if access, _ := w.engine.Access(ctx, testAccountID); access != AccessConnect {
		t.Fatalf("access after the switch %q", access)
	}
	if after, _ := w.engine.Connections(ctx, testAccountID); len(after) != 0 {
		t.Fatalf("connections after the switch %+v", after)
	}
	deadline := time.Now().Add(2 * time.Second)
	for w.vault.calendarSecrets() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := w.vault.calendarSecrets(); n != 0 {
		t.Fatalf("%d calendar secrets left after the switch", n)
	}
	w.outbox.run(t, w.engine)
	if n := len(w.outbox.sentWith("REQUEST")); n != 0 {
		t.Fatal("queued mail went out after the switch to the Node")
	}
	// Commands are refused now.
	if _, err := w.engine.Command(ctx, testAccountID, createCommand("create-after", connection, connections[0].Calendars[0].ID)); err == nil {
		t.Fatal("a command after the switch was admitted")
	}
}

// SW-4: a crash between the mail source's flip and the calendar half left the device calendar connected to an
// account a Node now serves. The first pass after the open disconnects it.
func TestCalendarOpenDisconnectsAnAccountSwitchedToTheNodeBeforeACrash(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.configureCalDAV("setup-1")
	w.pass()
	if before, _ := w.engine.Connections(ctx, testAccountID); len(before) != 1 {
		t.Fatalf("connections before the switch %+v", before)
	}
	// The switch committed the mail source; the process died before SourceChanged ran.
	w.direct = false
	w.restart()
	w.pass()
	if after, _ := w.engine.Connections(ctx, testAccountID); len(after) != 0 {
		t.Fatalf("connections after the restart %+v", after)
	}
	deadline := time.Now().Add(2 * time.Second)
	for w.vault.calendarSecrets() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := w.vault.calendarSecrets(); n != 0 {
		t.Fatalf("%d calendar secrets left after the restart", n)
	}
}

// A Direct account keeps its calendar across a restart: the check only disconnects what a Node serves.
func TestCalendarOpenKeepsADirectAccountsConnection(t *testing.T) {
	w := newWorld(t)
	w.configureCalDAV("setup-1")
	w.restart()
	w.pass()
	w.pass()
	if after, _ := w.engine.Connections(context.Background(), testAccountID); len(after) != 1 {
		t.Fatalf("connections after the restart %+v", after)
	}
}

// The bounded wait of ResetStore's calendar half: busy while a step is in flight, then settled.
func TestCalendarQuiesceIsBoundedAndForceCarriesOver(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	connection := w.configureCalDAV("setup-1")
	connections, _ := w.engine.Connections(ctx, testAccountID)
	if _, err := w.engine.Command(ctx, testAccountID, createCommand("create-q", connection, connections[0].Calendars[0].ID)); err != nil {
		t.Fatal(err)
	}
	// Hold the provider write: the step stays in flight past the bound.
	release := make(chan struct{})
	inst := w.engine.current()
	inst.worker.Checkpoint = func(at string) error {
		if at == "before_provider" {
			<-release
		}
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.pass()
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		steps, _ := w.store.UnsettledSteps(ctx)
		if steps > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	start := time.Now()
	err := w.engine.Quiesce(ctx, 100*time.Millisecond, false)
	var busy *BusyError
	if !errors.As(err, &busy) || busy.Steps < 1 {
		t.Fatalf("quiesce: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("the wait took %v", elapsed)
	}
	// Refused: the worker claims again (nothing changed). Force goes on even with the step in flight.
	if err := w.engine.Quiesce(ctx, 50*time.Millisecond, true); err != nil {
		t.Fatalf("forced quiesce: %v", err)
	}
	close(release)
	<-done
	w.engine.Detach(ctx)
	_ = w.store.Close()
	// The carry-over makes an in-flight step uncertain; the retry is safe by the create's derived identity.
	w.open("epoch-2", true)
	if got := w.journal("create-q"); !strings.HasPrefix(got, "confirmed/") && !strings.HasPrefix(got, "uncertain/") {
		t.Fatalf("after the forced reset %s", got)
	}
	if !w.store.WasReset() {
		t.Fatal("the reset file isn't WasReset")
	}
	// The worker waits for the resync (F1), then settles the create: one event.
	w.passUntil(func() bool { return strings.HasPrefix(w.journal("create-q"), "confirmed/") })
	if n := w.dav.UIDCount(""); n < 0 {
		t.Fatal("unreachable")
	}
	if n := w.dav.PutCount(); n != 1 {
		t.Fatalf("%d PUTs across the reset, want one", n)
	}
}
