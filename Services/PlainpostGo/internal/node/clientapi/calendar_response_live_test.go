package clientapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// calendarLiveMail is the synthetic SMTP boundary. It records exact frozen bytes.
type calendarLiveMail struct {
	mu       sync.Mutex
	messages []calendar.MailSubmission
}

func (m *calendarLiveMail) Submit(ctx context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, q calendar.MailSubmission) (provider.OperationOutcome, error) {
	if e := calendar.CheckDispatchFence(ctx); e != nil {
		return provider.OperationOutcome{}, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	q.MIME = append([]byte(nil), q.MIME...)
	m.messages = append(m.messages, q)
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyMissing}, nil
}

// calendarLiveProvider is a synthetic CalDAV collection with conditional writes.
type calendarLiveProvider struct {
	mu        sync.Mutex
	col       calendar.Collection
	resources map[string]calendar.Resource
	writes    int
	revision  int
}

func (p *calendarLiveProvider) Collections(context.Context) ([]calendar.Collection, error) {
	return []calendar.Collection{p.col}, nil
}
func (p *calendarLiveProvider) Get(_ context.Context, _ calendar.Collection, id string) (calendar.Resource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.resources[id]
	if !ok {
		return calendar.Resource{}, calendar.ErrNotFound
	}
	return r, nil
}
func (p *calendarLiveProvider) Fetch(context.Context, calendar.Collection, string) (calendar.Batch, error) {
	return calendar.Batch{}, calendar.ErrInvalid
}
func (p *calendarLiveProvider) Respond(context.Context, calendar.Collection, calendar.Resource, string, calendar.Participation) (calendar.Resource, error) {
	return calendar.Resource{}, errors.New("unfrozen response path")
}
func (p *calendarLiveProvider) Put(ctx context.Context, _ calendar.Collection, r calendar.Resource, expected string) (calendar.Resource, error) {
	if e := calendar.CheckDispatchFence(ctx); e != nil {
		return calendar.Resource{}, e
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	current, ok := p.resources[r.ProviderID]
	if expected == "" && ok || expected != "" && (!ok || current.Revision != expected) {
		return calendar.Resource{}, calendar.ErrConflict
	}
	p.writes++
	p.revision++
	r.Revision = fmt.Sprintf("\"live-%d\"", p.revision)
	p.resources[r.ProviderID] = r
	return r, nil
}

type calendarLiveFixture struct {
	repo     *postgres.Repository
	account  identity.AccountID
	conn     calendar.Connection
	col      calendar.Collection
	source   calendar.Resource
	event    calendar.Event
	provider *calendarLiveProvider
	service  *Service
	runtime  *CalendarRuntime
}

func newCalendarLiveFixture(t *testing.T, attendee, ics string, day int) *calendarLiveFixture {
	t.Helper()
	repo, a, box := liveClientMutationRepository(t)
	ctx := context.Background()
	c := calendar.Connection{Account: a, ID: "10000000-0000-4000-8000-000000000091", Generation: 1, Kind: "caldav", Enabled: true, Delivery: "email", AttendeeAddress: attendee, SendingMailbox: box}
	col := calendar.Collection{ID: "response-cal", Connection: c.ID, ProviderID: "https://calendar.example.test/cal/", Writable: true}
	if e := repo.PutConnection(ctx, c, 0); e != nil {
		t.Fatal(e)
	}
	if e := repo.PutCollections(ctx, a, c.ID, 1, []calendar.Collection{col}); e != nil {
		t.Fatal(e)
	}
	source := calendar.Resource{Account: a, Connection: c.ID, Calendar: col.ID, Kind: "caldav", ProviderID: col.ProviderID + "event.ics", Revision: "\"v1\"", Data: []byte(ics)}
	// Day zero stores the resource without any browsed window mapping.
	var events []calendar.Event
	if day != 0 {
		doc, e := ical.Decode(source.Data)
		if e != nil {
			t.Fatal(e)
		}
		w := calendar.Window{Start: time.Date(2026, 9, day, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, day+1, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
		events, e = ical.Project(ctx, doc, calendar.EventKey{Account: a, Connection: c.ID, Calendar: col.ID, ProviderID: source.ProviderID}, w)
		if e != nil || len(events) != 1 {
			t.Fatal(events, e)
		}
		events[0].ID, events[0].Revision = "response-event", source.Revision
	}
	if e := repo.PublishProjection(ctx, a, c.ID, 1, col.ID, "", &calendar.Batch{Complete: true, Resources: []calendar.Resource{source}, Checkpoint: "first"}, time.Now(), events); e != nil {
		t.Fatal(e)
	}
	p := &calendarLiveProvider{col: col, resources: map[string]calendar.Resource{source.ProviderID: source}}
	factory := func(context.Context, calendar.Connection) (calendar.Provider, error) { return p, nil }
	runtime := &CalendarRuntime{Store: repo, Setup: repo}
	runtime.Responses = &calendar.ResponseService{Store: repo, ProviderFactory: factory, PrepareReply: prepareCalendarReply, PrepareUpdate: prepareCalendarUpdate, InspectResponse: inspectCalendarResponse,
		Authority: func(context.Context, identity.AccountID, uint64, calendar.Connection, bool) error { return nil }}
	wireCalendarEdits(runtime, factory)
	completeCalendarOwners(runtime)
	service := calendarTestService()
	service.calendar = runtime
	f := &calendarLiveFixture{repo: repo, account: a, conn: c, col: col, source: source, provider: p, service: service, runtime: runtime}
	if len(events) == 1 {
		f.event = events[0]
	}
	return f
}

func (f *calendarLiveFixture) worker(sender calendar.MailSubmitter, at time.Time) *calendar.Worker {
	// Each worker is a fresh process lifetime over the same durable journal.
	return &calendar.Worker{Service: f.runtime.Responses, Mail: sender, Reconcile: reconcileCalendarResponse, Now: func() time.Time { return at }}
}

func TestCalendarLiveResponseDurableAPIAndRestart(t *testing.T) {
	f := newCalendarLiveFixture(t, "me@example.test", responseICS, 14)
	ctx := context.Background()
	delta := mail.ProviderDelta{LogicalMailbox: f.conn.SendingMailbox, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, Revision: 1, Cursor: "c", Messages: []mail.Message{{ID: "response-message", ThreadID: "response-thread", From: []mail.Address{{Mailbox: "host@example.test"}}, To: []mail.Address{{Mailbox: "me@example.test"}}, ReceivedAt: time.Now()}}, Memberships: []mail.Membership{{LogicalMailbox: f.conn.SendingMailbox, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "1", MessageID: "response-message"}}}
	if _, e := f.repo.CommitProjectionDelta(ctx, f.account, delta); e != nil {
		t.Fatal(e)
	}
	invitations, e := ical.ParseInvitations(f.source.Data)
	if e != nil {
		t.Fatal(e)
	}
	inv := invitations[0]
	inv.ID, inv.Event, inv.MessageID, inv.Method, inv.State, inv.AttendeeAddress = "response-invite", "invitation-identity", "response-message", "REQUEST", "actionable", f.conn.AttendeeAddress
	if e = f.repo.UpsertInvitations(ctx, f.account, inv.MessageID, []calendar.Invitation{inv}); e != nil {
		t.Fatal(e)
	}
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.AccountID = f.account
	status := calendar.Participation("accepted")
	// The thread card names the invitation identity and revision, not a projected event.
	q := calendar.Command{OperationID: "response-op", Connection: f.conn.ID, Generation: 1, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: &status}
	admitted, e := f.service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: q})
	if e != nil || admitted.Receipt.Calendar != "pending" || admitted.Receipt.Delivery != "pending" || f.provider.writes != 0 {
		t.Fatal(admitted, e, f.provider.writes)
	}
	click := q
	click.OperationID = "response-second-click"
	// The Node dedupes it: the answer is the canonical operation's receipt, its ID the dedupe signal.
	if again, e := f.service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: click}); e != nil || again.Receipt != admitted.Receipt {
		t.Fatal("repeated click created another intent", again, e)
	}
	before, e := f.repo.Operation(ctx, f.account, q.OperationID)
	if e != nil || before.Frozen == nil || before.Frozen.Prepared.ProviderID != f.source.ProviderID || before.Frozen.Hidden {
		t.Fatal("thread response did not resolve the stored event", before.Frozen, e)
	}
	frozenMIME := append([]byte(nil), before.Frozen.Mail.MIME...)
	if !bytes.HasPrefix(frozenMIME, []byte("Message-ID: "+before.Frozen.Mail.MessageID+"\r\n")) || !bytes.Contains(frozenMIME, []byte("METHOD:REPLY")) {
		t.Fatalf("frozen MIME incomplete: %q", frozenMIME)
	}

	sender := &calendarLiveMail{}
	crashed := f.worker(sender, time.Now())
	crashed.Checkpoint = func(at string) error {
		if at == "after_provider" {
			return errors.New("injected process loss after provider write")
		}
		return nil
	}
	if e = crashed.RunOnce(ctx); e == nil || f.provider.writes != 1 || len(sender.messages) != 0 {
		t.Fatal("crash not injected at provider boundary", e, f.provider.writes)
	}
	if mid, _ := f.repo.Operation(ctx, f.account, q.OperationID); mid.Receipt.Calendar != "in_flight" {
		t.Fatal(mid.Receipt)
	}
	// Restart after the lease: reconcile by read-back, then submit exactly once.
	if e = f.worker(sender, time.Now().Add(time.Hour)).RunOnce(ctx); e != nil {
		t.Fatal(e)
	}
	for i := 2; i < 5; i++ {
		if e = f.worker(sender, time.Now().Add(time.Duration(i)*24*time.Hour)).RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
	}
	polled, e := f.service.CalendarReceipts(ctx, principal, CalendarOperationReadRequest{OperationIDs: []string{q.OperationID, click.OperationID}})
	if e != nil || len(polled.Receipts) != 2 {
		t.Fatal(polled, e)
	}
	alias := polled.Receipts[1]
	if alias.OperationID != click.OperationID {
		t.Fatal(alias)
	}
	alias.OperationID = q.OperationID
	if polled.Receipts[0] != alias {
		t.Fatal(polled, e)
	}
	got := polled.Receipts[0]
	// A relaunched card submits a fresh operation ID after the original reply settled.
	relaunched := q
	relaunched.OperationID = "response-after-relaunch"
	if again, err := f.service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: relaunched}); err != nil || again.Receipt != got {
		t.Fatal("relaunch duplicated a settled response", again, err)
	}
	if got.Calendar != "confirmed" || got.Delivery != "confirmed" || got.SentCopy != "missing" || got.Code != "submission_accepted" || f.provider.writes != 1 || len(sender.messages) != 1 {
		t.Fatal(got, f.provider.writes, len(sender.messages))
	}
	if !bytes.Equal(sender.messages[0].MIME, frozenMIME) || sender.messages[0].MessageID != before.Frozen.Mail.MessageID || sender.messages[0].To[0] != "host@example.test" {
		t.Fatal("submitted MIME differs from bytes frozen before the crash")
	}
	if !strings.Contains(string(f.provider.resources[f.source.ProviderID].Data), "PARTSTAT=ACCEPTED:mailto:me@example.test") {
		t.Fatal("attendee copy not written")
	}
	replay, e := f.service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: q})
	if e != nil || replay.Receipt != got {
		t.Fatal(replay, e)
	}
}

func TestCalendarLiveOrganizerUpdateThroughEditRoute(t *testing.T) {
	for _, tc := range []struct {
		name, ics, sequence, recurrence string
		day                             int
		scope                           calendar.Scope
		guests                          string
	}{
		{name: "single meeting", ics: responseICS, day: 14, scope: "series", sequence: "SEQUENCE:5", guests: "me@example.test,guest@example.test"},
		// A first occurrence edit adds an override cloned from the master.
		{name: "first occurrence override", ics: recurringOrganizerICS, day: 15, scope: "occurrence", sequence: "SEQUENCE:4", recurrence: "RECURRENCE-ID:20260915T090000Z", guests: "me@example.test,guest@example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCalendarLiveFixture(t, "host@example.test", tc.ics, tc.day)
			ctx := context.Background()
			principal := clientAPIHTTPPrincipalForPolicy()
			principal.AccountID = f.account
			if tc.recurrence != "" && (!f.event.Recurring || f.event.Key.RecurrenceID == "") {
				t.Fatalf("fixture event is not an occurrence: %+v", f.event.Key)
			}
			q := calendar.Command{OperationID: "organizer-update", Connection: f.conn.ID, Generation: 1, Event: f.event.ID, Revision: f.source.Revision, Scope: tc.scope, Edit: &calendar.Edit{Title: "Moved agenda"}}
			admitted, e := f.service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: q})
			if e != nil || admitted.Receipt.Owner != "email" || admitted.Receipt.Calendar != "pending" || admitted.Receipt.Delivery != "pending" || f.provider.writes != 0 {
				t.Fatal("basic CalDAV organizer update not admitted durably", admitted, e)
			}
			sender := &calendarLiveMail{}
			for i := 0; i < 3; i++ {
				if e = f.worker(sender, time.Now().Add(time.Duration(i)*time.Hour)).RunOnce(ctx); e != nil {
					t.Fatal(e)
				}
			}
			op, e := f.repo.Operation(ctx, f.account, q.OperationID)
			if e != nil || op.Receipt.Calendar != "confirmed" || op.Receipt.Delivery != "confirmed" || f.provider.writes != 1 || len(sender.messages) != 1 {
				t.Fatal(op.Receipt, e, f.provider.writes, len(sender.messages))
			}
			sent := sender.messages[0]
			if sent.From != "host@example.test" || strings.Join(sent.To, ",") != tc.guests || !bytes.Contains(sent.MIME, []byte("METHOD:REQUEST")) || !bytes.Contains(sent.MIME, []byte(tc.sequence)) || !bytes.Contains(sent.MIME, []byte("SUMMARY:Moved agenda")) || !bytes.Contains(sent.MIME, []byte(tc.recurrence)) {
				t.Fatalf("organizer REQUEST not frozen to verified guests: %+v %q", sent, sent.MIME)
			}
			written := f.provider.resources[f.source.ProviderID].Data
			if !bytes.Contains(written, []byte(tc.sequence)) || !bytes.Contains(written, []byte(tc.recurrence)) {
				t.Fatalf("significant update did not increment SEQUENCE in the calendar write: %q", written)
			}
		})
	}
}

// The native window route passes a nil calendar selection, which PostgreSQL
// resolves to every enabled calendar; disconnected calendars stay excluded.
func TestCalendarLiveWindowNilSelectionReadsEnabledCalendars(t *testing.T) {
	repo, a, _ := liveClientMutationRepository(t)
	ctx := context.Background()
	providers := map[calendar.ConnectionID]*recoveryProvider{}
	for i, id := range []calendar.ConnectionID{"10000000-0000-4000-8000-0000000000a1", "10000000-0000-4000-8000-0000000000a2"} {
		conn := calendar.Connection{Account: a, ID: id, Generation: 1, Kind: "caldav", Enabled: true, Delivery: "email"}
		col := calendar.Collection{ID: calendar.CalendarID(fmt.Sprintf("window-calendar-%d", i)), Connection: id, ProviderID: fmt.Sprintf("https://calendar.example.test/%d/", i), Timezone: "UTC", Writable: true}
		if err := repo.PutConnection(ctx, conn, 0); err != nil {
			t.Fatal(err)
		}
		if err := repo.PutCollections(ctx, a, id, 1, []calendar.Collection{col}); err != nil {
			t.Fatal(err)
		}
		data := fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:window-%d\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nSUMMARY:Calendar %d\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", i, i)
		providers[id] = &recoveryProvider{col: col, current: calendar.Resource{Account: a, Connection: id, Calendar: col.ID, Kind: "caldav", ProviderID: col.ProviderID + "event.ics", Revision: "v1", Data: []byte(data)}}
	}
	project := func(ctx context.Context, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
		doc, err := ical.Decode(r.Data)
		if err != nil {
			return nil, err
		}
		events, err := ical.Project(ctx, doc, calendar.EventKey{Account: a, Connection: r.Connection, Calendar: r.Calendar, ProviderID: r.ProviderID}, w)
		for i := range events {
			events[i].Revision = r.Revision
		}
		return events, err
	}
	factory := func(_ context.Context, c calendar.Connection) (calendar.Provider, error) { return providers[c.ID], nil }
	service := calendarTestService()
	service.calendar = completeCalendarOwners(&CalendarRuntime{Store: repo, Setup: repo, Coordinator: calendar.NewCoordinator(repo, factory, project, time.Now)})
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.AccountID = a
	window := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	titles := func() []string {
		t.Helper()
		result, err := service.CalendarWindow(ctx, principal, CalendarWindowRequest{Window: window, Refresh: true})
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, e := range result.Events {
			out = append(out, e.Title)
		}
		sort.Strings(out)
		return out
	}
	if got := strings.Join(titles(), ","); got != "Calendar 0,Calendar 1" {
		t.Fatal("nil window selection must return every enabled calendar's events:", got)
	}
	if err := repo.Disconnect(ctx, a, "10000000-0000-4000-8000-0000000000a2", 1); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(titles(), ","); got != "Calendar 0" {
		t.Fatal("disconnected calendar returned by nil window selection:", got)
	}
}
