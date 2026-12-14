package device

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The device outbox's calendar messages (phase 7 decision 8, P7-e1): SubmitPreparedMIME's idempotent enqueue, the
// lane's pre-send fence, no Undo Send delay, the outcome hook, and the uncertain-send rule across a crash.

type calendarOutcomes struct {
	mu  sync.Mutex
	got []PreparedMIMEOutcome
}

func (o *calendarOutcomes) add(out PreparedMIMEOutcome) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got = append(o.got, out)
}

func (o *calendarOutcomes) all() []PreparedMIMEOutcome {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]PreparedMIMEOutcome(nil), o.got...)
}

// calendarOutbox is a device engine on f's store and accounts with the calendar hooks; fence answers the pre-send
// check (nil: let it go).
func (f *fixture) calendarOutbox(fence func(ctx context.Context, submissionID, accountID string) error) (*Engine, *calendarOutcomes) {
	f.t.Helper()
	outcomes := &calendarOutcomes{}
	if fence == nil {
		fence = func(context.Context, string, string) error { return nil }
	}
	engine := New(Config{Store: f.store, Accounts: f.accounts, CalendarFence: fence, TrustAnchorsDER: f.anchors(),
		Events: Events{CalendarMail: outcomes.add}})
	f.t.Cleanup(engine.Close)
	return engine, outcomes
}

func testReply(id string) PreparedMIME {
	mime := "From: " + testEmail + "\r\nTo: organizer@example.test\r\nSubject: Accepted: Planning\r\nMessage-ID: <" + id + "@plainpost.local>\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/calendar; method=REPLY; charset=UTF-8\r\n\r\nBEGIN:VCALENDAR\r\nMETHOD:REPLY\r\nEND:VCALENDAR\r\n"
	return PreparedMIME{SubmissionID: id, AccountID: testAccount, MessageID: "<" + id + "@plainpost.local>", From: testEmail,
		To: []string{"organizer@example.test"}, MIME: []byte(mime)}
}

func TestSubmitPreparedMIMEEnqueuesOnceByID(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	ctx := context.Background()
	engine, outcomes := f.calendarOutbox(nil)
	first, err := engine.SubmitPreparedMIME(ctx, testReply("op-reply-1"))
	if err != nil || first.State != PreparedQueued {
		t.Fatalf("first enqueue: %+v %v", first, err)
	}
	// A second enqueue of the same ID (the worker's retry after a crash between the enqueue and the step's queued
	// record) answers the same row: one message.
	second, err := engine.SubmitPreparedMIME(ctx, testReply("op-reply-1"))
	if err != nil || second.State != PreparedQueued {
		t.Fatalf("second enqueue: %+v %v", second, err)
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'calendarMail'`); n != 1 {
		t.Fatalf("%d outbox rows, want 1", n)
	}
	engine.RunJournal()
	if n := len(f.server.Submissions()); n != 1 {
		t.Fatalf("%d submissions, want 1", n)
	}
	// Once sent, an enqueue of the same ID answers the outcome and sends nothing more.
	third, err := engine.SubmitPreparedMIME(ctx, testReply("op-reply-1"))
	if err != nil || third.State != PreparedSent {
		t.Fatalf("enqueue after the send: %+v %v", third, err)
	}
	engine.RunJournal()
	if n := len(f.server.Submissions()); n != 1 {
		t.Fatalf("%d submissions after a repeat enqueue, want 1", n)
	}
	got := outcomes.all()
	if len(got) != 1 || got[0].State != PreparedSent || got[0].SubmissionID != "op-reply-1" || got[0].AccountID != testAccount {
		t.Fatalf("outcomes %+v", got)
	}
	state, found, err := engine.PreparedMIMEState(ctx, "op-reply-1")
	if err != nil || !found || state.State != PreparedSent || state.SentCopy == "" {
		t.Fatalf("state %+v %v %v", state, found, err)
	}
	if _, found, _ := engine.PreparedMIMEState(ctx, "op-never"); found {
		t.Fatal("an ID never enqueued is found")
	}
}

func TestSubmitPreparedMIMEHasNoUndoDelay(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	engine, _ := f.calendarOutbox(nil)
	before := time.Now()
	if _, err := engine.SubmitPreparedMIME(context.Background(), testReply("op-rsvp")); err != nil {
		t.Fatal(err)
	}
	rows := f.rows(`SELECT available_at, state FROM core_mutations WHERE idempotency_key = 'calendar-mail:op-rsvp'`)
	if len(rows) != 1 || rows[0]["state"] != sqlite.MutationQueued {
		t.Fatalf("rows %v", rows)
	}
	// Due at once: an RSVP never waits for an Undo Send window, and no undoSend job carries it.
	if at := rows[0]["available_at"].(float64); at > float64(time.Now().UnixNano())/1e9 || at < float64(before.Add(-time.Second).UnixNano())/1e9 {
		t.Fatalf("available_at %v is not now", at)
	}
	if n := f.count(`SELECT count(*) FROM core_jobs`); n != 0 {
		t.Fatalf("%d jobs: calendar mail is never an undoSend job", n)
	}
	due, ok, err := f.store.NextMutationDue(context.Background())
	if err != nil || !ok || due.After(time.Now()) {
		t.Fatalf("next due %v %v %v", due, ok, err)
	}
}

func TestCalendarOutboxFenceCancelsASupersededMessage(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	var asked []string
	engine, outcomes := f.calendarOutbox(func(_ context.Context, submissionID, accountID string) error {
		asked = append(asked, submissionID+"/"+accountID)
		return ErrCalendarSuperseded
	})
	if _, err := engine.SubmitPreparedMIME(context.Background(), testReply("op-old-generation")); err != nil {
		t.Fatal(err)
	}
	engine.RunJournal()
	if len(asked) != 1 || asked[0] != "op-old-generation/"+testAccount {
		t.Fatalf("fence asked %v", asked)
	}
	if n := len(f.server.Submissions()); n != 0 {
		t.Fatalf("%d submissions: a superseded message went out", n)
	}
	if got := outcomes.all(); len(got) != 1 || got[0].State != PreparedCancelled {
		t.Fatalf("outcomes %+v", got)
	}
	if rows := f.rows(`SELECT state FROM core_mutations WHERE kind = 'calendarMail'`); rows[0]["state"] != sqlite.MutationCancelled {
		t.Fatalf("row %v", rows)
	}
}

func TestCalendarOutboxFenceThatCannotAnswerRetries(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	busy := errors.New("the calendar store is being reset")
	calls := 0
	engine, outcomes := f.calendarOutbox(func(context.Context, string, string) error {
		calls++
		if calls == 1 {
			return busy
		}
		return nil
	})
	if _, err := engine.SubmitPreparedMIME(context.Background(), testReply("op-wait")); err != nil {
		t.Fatal(err)
	}
	engine.RunJournal()
	if n := len(f.server.Submissions()); n != 0 || len(outcomes.all()) != 0 {
		t.Fatalf("a fence that couldn't answer sent or ended the message: %d %v", n, outcomes.all())
	}
	if rows := f.rows(`SELECT state FROM core_mutations WHERE kind = 'calendarMail'`); rows[0]["state"] != sqlite.MutationQueued {
		t.Fatalf("row %v: it waits", rows)
	}
	if err := f.store.ExecForTest(context.Background(), `UPDATE core_mutations SET available_at = 0 WHERE kind = 'calendarMail'`); err != nil {
		t.Fatal(err)
	}
	engine.RunJournal()
	if n := len(f.server.Submissions()); n != 1 {
		t.Fatalf("%d submissions after the retry, want 1", n)
	}
}

func TestCalendarOutboxCancelsWhenTheAccountLeftDirect(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	engine, outcomes := f.calendarOutbox(nil)
	if _, err := engine.SubmitPreparedMIME(context.Background(), testReply("op-switched")); err != nil {
		t.Fatal(err)
	}
	// The account switched to the Node (P6-e's source fence): the queued message never goes from the device.
	if err := f.store.ExecForTest(context.Background(), `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
        VALUES (?, 'node_backed', 'node', 'node-1', ?, ?, 2, 0)`, testAccount, strings.Repeat("A", 43), testEmail); err != nil {
		t.Fatal(err)
	}
	engine.RunJournal()
	if n := len(f.server.Submissions()); n != 0 {
		t.Fatalf("%d submissions after the switch", n)
	}
	if got := outcomes.all(); len(got) != 1 || got[0].State != PreparedCancelled {
		t.Fatalf("outcomes %+v", got)
	}
}

func TestCalendarOutboxSendDroppedAfterDataIsUncertainAndNeverResent(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	_, smtpEndpoint := f.server.Endpoints()
	smtpAddress := net.JoinHostPort(smtpEndpoint.Host, strconv.Itoa(int(smtpEndpoint.Port)))
	dropping := f.withDialer(func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil || address != smtpAddress {
			return conn, err
		}
		return &dropAfterData{Conn: conn}, nil
	})
	outcomes := &calendarOutcomes{}
	engine := New(Config{Store: f.store, Accounts: dropping.cfg.Accounts, TrustAnchorsDER: f.anchors(),
		CalendarFence: func(context.Context, string, string) error { return nil }, Events: Events{CalendarMail: outcomes.add}})
	t.Cleanup(engine.Close)
	reply := testReply("op-lost-ack")
	reply.MIME = append(reply.MIME, []byte(strings.Repeat("X-Padding: a long line for the DATA write\r\n", 120))...)
	if _, err := engine.SubmitPreparedMIME(context.Background(), reply); err != nil {
		t.Fatal(err)
	}
	engine.RunJournal()
	if got := outcomes.all(); len(got) != 1 || got[0].State != PreparedUncertain {
		t.Fatalf("outcomes %+v", got)
	}
	// Never sent again: a repeat enqueue answers uncertain, and the journal has nothing due.
	again, err := engine.SubmitPreparedMIME(context.Background(), reply)
	if err != nil || again.State != PreparedUncertain {
		t.Fatalf("repeat enqueue %+v %v", again, err)
	}
	if _, ok, _ := f.store.NextMutationDue(context.Background()); ok {
		t.Fatal("an uncertain calendar message is due again")
	}
}

// A crash after SMTP acceptance, before the outcome was recorded: the row was running. The next start makes it
// uncertain, never sends it again, and tells the calendar.
func TestCalendarOutboxCrashWhileSendingIsUncertain(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	ctx := context.Background()
	engine, _ := f.calendarOutbox(nil)
	if _, err := engine.SubmitPreparedMIME(ctx, testReply("op-crashed")); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.store.ClaimDueMutation(ctx, time.Now()); err != nil || !found {
		t.Fatalf("claim: %v %v", found, err)
	}
	restarted, outcomes := f.calendarOutbox(nil)
	if err := restarted.StartJournal(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	restarted.RunJournal()
	if n := len(f.server.Submissions()); n != 0 {
		t.Fatalf("%d submissions: resent after the crash", n)
	}
	if got := outcomes.all(); len(got) != 1 || got[0].State != PreparedUncertain || got[0].SubmissionID != "op-crashed" {
		t.Fatalf("outcomes %+v", got)
	}
	if state, _, _ := restarted.PreparedMIMEState(ctx, "op-crashed"); state.State != PreparedUncertain {
		t.Fatalf("state %+v", state)
	}
}

func TestSubmitPreparedMIMERefusesAnIncompleteMessage(t *testing.T) {
	f := newFixture(t, nil)
	engine, _ := f.calendarOutbox(nil)
	for _, m := range []PreparedMIME{{AccountID: testAccount, From: testEmail, To: []string{"a@example.test"}, MIME: []byte("x")},
		{SubmissionID: "x", From: testEmail, To: []string{"a@example.test"}, MIME: []byte("x")},
		{SubmissionID: "x", AccountID: testAccount, From: testEmail, MIME: []byte("x")}} {
		var refusal *sqlite.ActionRefusal
		if _, err := engine.SubmitPreparedMIME(context.Background(), m); !errors.As(err, &refusal) {
			t.Fatalf("%+v: %v", m, err)
		}
	}
}

// R7 review nit: a fence that can't answer yet because a calendar carry-over is pending (ErrCalendarNotReady) doesn't
// spend the message's send attempts: after many such retries the row still has every attempt for the SMTP send.
func TestCalendarOutboxNotReadyFenceKeepsTheAttempts(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	var mu sync.Mutex
	now := time.Now().Add(time.Minute) // the row is due at once
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	notReady := 2 * calendarMailAttempts
	fence := func(context.Context, string, string) error {
		mu.Lock()
		defer mu.Unlock()
		if notReady > 0 {
			notReady--
			return errors.Join(errors.New("calendar: unavailable: a calendar carry-over is pending"), ErrCalendarNotReady)
		}
		return nil
	}
	engine := New(Config{Store: f.store, Accounts: f.accounts, CalendarFence: fence, TrustAnchorsDER: f.anchors(), Now: clock})
	t.Cleanup(engine.Close)
	if _, err := engine.SubmitPreparedMIME(context.Background(), testReply("op-waits")); err != nil {
		t.Fatal(err)
	}
	for range 2 * calendarMailAttempts {
		engine.RunJournal()
		mu.Lock()
		now = now.Add(time.Hour)
		mu.Unlock()
	}
	rows := f.rows(`SELECT attempt, state FROM core_mutations WHERE idempotency_key = 'calendar-mail:op-waits'`)
	if len(rows) != 1 || rows[0]["state"] != sqlite.MutationQueued || rows[0]["attempt"].(int64) != 0 {
		t.Fatalf("after the not-ready fence: %v", rows)
	}
	engine.RunJournal()
	if n := len(f.server.Submissions()); n != 1 {
		t.Fatalf("%d submissions once the fence answers", n)
	}
}
