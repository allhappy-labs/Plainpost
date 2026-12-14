package admission

// Moved from internal/node/clientapi by P7-x2 with the code they test; names
// and assertions unchanged.

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func createForTest(repeat string) *calendar.Create {
	return &calendar.Create{Calendar: "me@example.test", Title: "Planning", Repeat: repeat, Guests: []string{}, Conference: "none",
		Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T09:30:00", Timezone: "Europe/Zurich"},
		End:   calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T10:00:00", Timezone: "Europe/Zurich"}}
}

// The ID named before the write is the one a window read of the provider's copy
// finds, repeating or not.
func TestPreparedGoogleEventIDMatchesTheProjectedEvent(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	conn := calendar.Connection{ID: "conn", Account: account, Generation: 1, Enabled: true, Kind: "google", AttendeeAddress: "me@example.test"}
	col := calendar.Collection{ID: "me@example.test", Connection: "conn", ProviderID: "me@example.test", Writable: true, SyncCollection: true}
	for _, repeat := range []string{"none", "daily", "weekdays", "weekly", "monthly", "yearly"} {
		create := createForTest(repeat)
		rule, err := calendar.RepeatRule(repeat, create.Start)
		if err != nil {
			t.Fatal(err)
		}
		id := calendar.GoogleEventID(calendar.CreateSeed(account, "op-"+repeat))
		prepared, err := PrepareCreate(context.Background(), conn, col, calendar.NewEvent{OperationID: "op", ProviderID: id, Title: create.Title, Start: create.Start, End: create.End, Rule: rule}, time.Now())
		if err != nil {
			t.Fatal(repeat, err)
		}
		var copyOfEvent map[string]any
		if err = json.Unmarshal(prepared.Resource.Data, &copyOfEvent); err != nil {
			t.Fatal(err)
		}
		copyOfEvent["iCalUID"], copyOfEvent["etag"] = id+"@google.com", `"v1"`
		copyOfEvent["organizer"] = map[string]any{"email": "ME@example.test", "self": true}
		copyOfEvent["creator"] = map[string]any{"email": "someone@example.test"}
		data, _ := json.Marshal(copyOfEvent)
		stored := calendar.Resource{Account: account, Connection: "conn", Calendar: col.ID, Kind: "google", ProviderID: id, Revision: `"v1"`, Data: data}
		w, err := CreateWindow(create.Start)
		if err != nil {
			t.Fatal(err)
		}
		events, err := google.ProjectStoredWindow(context.Background(), conn.AttendeeAddress, col, stored, w)
		if err != nil || len(events) == 0 {
			t.Fatal(repeat, len(events), err)
		}
		found := false
		for _, event := range events {
			found = found || event.ID == prepared.Event
		}
		if !found {
			t.Errorf("%s: %s is no event of the week", repeat, prepared.Event)
		}
	}
}

func TestInspectCalendarCreateReadsConferenceFailure(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	conn := calendar.Connection{ID: "conn", Account: account, Kind: "google", AttendeeAddress: "me@example.test"}
	col := calendar.Collection{ID: "me@example.test", Connection: "conn", ProviderID: "me@example.test", Writable: true, SyncCollection: true}
	create := createForTest("none")
	create.Conference = "google_meet"
	o := calendar.OperationRecord{Account: account, Command: calendar.Command{Create: create}, Frozen: &calendar.FrozenOperation{Prepared: calendar.Resource{ProviderID: "abc12"}}}
	body := func(extra string) []byte {
		return []byte(`{"id":"abc12","etag":"\"v1\"","iCalUID":"abc12@google.com","organizer":{"email":"me@example.test"},"start":{"dateTime":"2026-10-25T09:30:00+01:00"},"end":{"dateTime":"2026-10-25T10:00:00+01:00"}` + extra + `}`)
	}
	r := calendar.Resource{Kind: "google", ProviderID: "abc12", Revision: `"v1"`, Data: body("")}
	created, ok := InspectCreate(context.Background(), conn, col, r, o)
	if !ok || created.Code != "" || created.ID == "" {
		t.Fatalf("%+v %v", created, ok)
	}
	r.Data = body(`,"conferenceData":{"createRequest":{"status":{"statusCode":"failure"}}}`)
	if created, ok = InspectCreate(context.Background(), conn, col, r, o); !ok || created.Code != calendar.CreateCodeMeetUnavailable {
		t.Fatalf("%+v %v", created, ok)
	}
	r.Data = body(`,"status":"cancelled"`)
	if _, ok = InspectCreate(context.Background(), conn, col, r, o); ok {
		t.Fatal("a cancelled event proved this create")
	}
}

type meetProvider struct {
	calendar.Provider
	cols  []calendar.Collection
	reads int
	err   error
}

func (p *meetProvider) Collections(context.Context) ([]calendar.Collection, error) {
	p.reads++
	return p.cols, p.err
}

func TestCalendarMeetCacheIsPerAccountAndForgotten(t *testing.T) {
	provider := &meetProvider{cols: []calendar.Collection{{ProviderID: "work", Meet: true}}}
	runtime := &MeetCache{Providers: func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }}
	one, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	two, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000002")
	conn := calendar.Connection{ID: "conn", Account: one, Generation: 1, Enabled: true, Kind: "google"}
	runtime.Meets(context.Background(), []calendar.Connection{conn})
	other := conn
	other.Account = two
	runtime.Meets(context.Background(), []calendar.Connection{other})
	if provider.reads != 2 {
		t.Fatalf("an account read another's answer: %d", provider.reads)
	}
	runtime.Forget(one, "conn")
	runtime.Meets(context.Background(), []calendar.Connection{conn})
	if provider.reads != 3 {
		t.Fatalf("a disconnected connection kept its answer: %d", provider.reads)
	}
}

// slowMeetProvider blocks until the request's deadline and tracks concurrency.
type slowMeetProvider struct {
	calendar.Provider
	mu           sync.Mutex
	active, peak int
}

func (p *slowMeetProvider) Collections(ctx context.Context) ([]calendar.Collection, error) {
	p.mu.Lock()
	p.active++
	if p.active > p.peak {
		p.peak = p.active
	}
	p.mu.Unlock()
	<-ctx.Done()
	p.mu.Lock()
	p.active--
	p.mu.Unlock()
	return nil, ctx.Err()
}

func TestCatalogMeetReadsShareADeadlineAndAreBounded(t *testing.T) {
	previous := MeetDeadline
	MeetDeadline = 50 * time.Millisecond
	defer func() { MeetDeadline = previous }()
	provider := &slowMeetProvider{}
	runtime := &MeetCache{Providers: func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }}
	rows := make([]calendar.Connection, 12)
	for i := range rows {
		rows[i] = calendar.Connection{ID: calendar.ConnectionID("c" + strconv.Itoa(i)), Generation: 1, Enabled: true, Kind: "google"}
	}
	started := time.Now()
	runtime.Meets(context.Background(), rows)
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("catalog read waited %v", elapsed)
	}
	if provider.peak > calendarMeetParallel || provider.peak == 0 {
		t.Fatalf("peak %d", provider.peak)
	}
}

func TestCalendarMeetDoesNotHoldACancelledRead(t *testing.T) {
	provider := &meetProvider{cols: []calendar.Collection{{ProviderID: "work", Meet: true}}, err: context.Canceled}
	runtime := &MeetCache{Providers: func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }}
	conn := calendar.Connection{ID: "conn", Generation: 1, Enabled: true, Kind: "google"}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	runtime.calendarMeetFor(cancelled, conn)
	provider.err = nil
	if got := runtime.calendarMeetFor(context.Background(), conn); !got["work"] {
		t.Fatalf("a cancelled read was held as no Meet: %v", got)
	}
}

// During a Google hang, the shared deadline's timeout is held, so each read doesn't
// wait it out again.
func TestCalendarMeetHoldsATimedOutRead(t *testing.T) {
	provider := &meetProvider{err: context.DeadlineExceeded}
	runtime := &MeetCache{Providers: func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }}
	conn := calendar.Connection{ID: "conn", Generation: 1, Enabled: true, Kind: "google"}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	runtime.calendarMeetFor(expired, conn)
	provider.err = nil
	reads := provider.reads
	runtime.calendarMeetFor(context.Background(), conn)
	if provider.reads != reads {
		t.Fatalf("a hang was read again at once: %d", provider.reads-reads)
	}
}

func TestCalendarMeetIsReadFromTheProviderAndHeldBriefly(t *testing.T) {
	provider := &meetProvider{cols: []calendar.Collection{{ProviderID: "work", Meet: true}, {ProviderID: "home"}}}
	runtime := &MeetCache{Providers: func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }}
	conn := calendar.Connection{ID: "conn", Generation: 1, Enabled: true, Kind: "google"}
	meet := runtime.calendarMeetFor(context.Background(), conn)
	if !meet["work"] || meet["home"] {
		t.Fatalf("meet %v", meet)
	}
	runtime.calendarMeetFor(context.Background(), conn)
	if provider.reads != 1 {
		t.Fatalf("reads %d", provider.reads)
	}
	conn.Generation = 2
	runtime.calendarMeetFor(context.Background(), conn)
	if provider.reads != 2 {
		t.Fatalf("a new generation kept the old answer: %d", provider.reads)
	}
	if got := runtime.calendarMeetFor(context.Background(), calendar.Connection{ID: "dav", Generation: 1, Enabled: true, Kind: "caldav"}); got != nil || provider.reads != 2 {
		t.Fatalf("CalDAV read the provider: %v %d", got, provider.reads)
	}
	// A failed read keeps what was known.
	runtime.meet[calendarMeetKey{conn.Account, conn.ID}] = calendarMeetEntry{generation: 2, calendars: meet}
	provider.err = calendar.ErrConflict
	if got := runtime.calendarMeetFor(context.Background(), conn); !got["work"] {
		t.Fatalf("failed read lost the answer: %v", got)
	}
}

func caldavCreateCoordinates(t *testing.T) (calendar.Connection, calendar.Collection, identity.AccountID) {
	t.Helper()
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	conn := calendar.Connection{ID: "conn", Account: account, Generation: 1, Enabled: true, Kind: "caldav", Delivery: "email", AttendeeAddress: "me@example.test"}
	return conn, calendar.Collection{ID: "cal", Connection: "conn", ProviderID: "https://dav.example.test/cal/", Writable: true}, account
}

func TestPreparedCalDAVEventIDMatchesTheProjectedEvent(t *testing.T) {
	conn, col, account := caldavCreateCoordinates(t)
	for _, repeat := range []string{"none", "daily", "weekdays", "weekly", "monthly", "yearly"} {
		create := createForTest(repeat)
		rule, err := calendar.RepeatRule(repeat, create.Start)
		if err != nil {
			t.Fatal(err)
		}
		seed := calendar.CreateSeed(account, "op-"+repeat)
		e := calendar.NewEvent{OperationID: "op", ProviderID: col.ProviderID + calendar.CalDAVResourceName(seed), UID: calendar.CalDAVUID(seed), Organizer: conn.AttendeeAddress, Title: create.Title, Start: create.Start, End: create.End, Rule: rule, Guests: []string{"ada@example.test"}}
		prepared, err := PrepareCreate(context.Background(), conn, col, e, time.Now())
		if err != nil {
			t.Fatal(repeat, err)
		}
		w, err := CreateWindow(create.Start)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := ical.Decode(prepared.Resource.Data)
		if err != nil {
			t.Fatal(err)
		}
		events, err := ical.Project(context.Background(), doc, calendar.EventKey{Account: account, Connection: conn.ID, Calendar: col.ID, ProviderID: e.ProviderID}, w)
		if err != nil || len(events) == 0 {
			t.Fatal(repeat, len(events), err)
		}
		found := false
		for _, event := range events {
			found = found || event.ID == prepared.Event
		}
		if !found {
			t.Errorf("%s: %s is no event of the week", repeat, prepared.Event)
		}
	}
}

// A basic server may normalise DTSTAMP; that copy still proves the create.
func TestCalDAVCreateWithARewrittenStampIsProven(t *testing.T) {
	conn, col, account := caldavCreateCoordinates(t)
	seed := calendar.CreateSeed(account, "op")
	create := createForTest("none")
	e := calendar.NewEvent{OperationID: "op", ProviderID: col.ProviderID + calendar.CalDAVResourceName(seed), UID: calendar.CalDAVUID(seed), Organizer: conn.AttendeeAddress, Title: create.Title, Start: create.Start, End: create.End, Guests: []string{"ada@example.test"}}
	now := time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)
	prepared, err := PrepareCreate(context.Background(), conn, col, e, now)
	if err != nil {
		t.Fatal(err)
	}
	rewritten, err := PrepareCreate(context.Background(), conn, col, e, now.AddDate(0, 0, 8))
	if err != nil {
		t.Fatal(err)
	}
	o := calendar.OperationRecord{Account: account, Command: calendar.Command{Create: create}, Frozen: &calendar.FrozenOperation{Prepared: prepared.Resource, Attendee: conn.AttendeeAddress}}
	stored := rewritten.Resource
	stored.Revision = `"v1"`
	if _, ok := InspectCreate(context.Background(), conn, col, stored, o); !ok {
		t.Fatal("a normalised DTSTAMP left the create unproven")
	}
}

func TestCalendarEditPreparePreservesGoogleFieldsAndBlocksUnsafeScope(t *testing.T) {
	raw := []byte(`{"id":"event","summary":"Old","start":{"dateTime":"2026-09-14T09:00:00Z","timeZone":"UTC"},"end":{"dateTime":"2026-09-14T10:00:00Z","timeZone":"UTC"},"conferenceData":{"id":"keep"},"recurrence":["RRULE:FREQ=WEEKLY"]}`)
	r := calendar.Resource{Kind: "google", ProviderID: "event", Revision: "v1", Data: raw}
	result, err := PrepareEdit(r, "2026-09-14T09:00:00Z", "series", calendar.Edit{Title: "Changed"})
	if err != nil || !strings.Contains(string(result.Data), `"conferenceData"`) {
		t.Fatal(string(result.Data), err)
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(result.Data, &fields)
	if string(fields["summary"]) != `"Changed"` {
		t.Fatal(string(result.Data))
	}
	if _, err = PrepareEdit(r, "2026-09-14T09:00:00Z", "occurrence", calendar.Edit{Title: "Changed"}); err == nil {
		t.Fatal("generated occurrence wrote master")
	}
	edit := calendar.Edit{Start: calendar.CalendarTime{Kind: "date", Value: "2026-09-15", Timezone: "UTC"}, End: calendar.CalendarTime{Kind: "date", Value: "2026-09-16", Timezone: "UTC"}}
	if _, err = PrepareEdit(r, "", "series", edit); err == nil {
		t.Fatal("unsafe series timing accepted")
	}
}

func TestCalendarEditCalDAVPolicy(t *testing.T) {
	for _, tc := range []struct {
		attendees           string
		scheduling, allowed bool
	}{{"", false, true}, {"ATTENDEE:mailto:guest@example.test\r\n", false, false}, {"ATTENDEE:mailto:guest@example.test\r\n", true, true}} {
		r := calendar.Resource{Kind: "caldav", Data: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nORGANIZER:mailto:me@example.test\r\n" + tc.attendees + "END:VEVENT\r\nEND:VCALENDAR\r\n")}
		e, _, err := InspectEdit(calendar.Connection{Kind: "caldav", AttendeeAddress: "me@example.test"}, calendar.Collection{Writable: true, Scheduling: tc.scheduling}, r, "", "occurrence")
		if err != nil || e.CanEditOccurrence != tc.allowed {
			t.Fatal(e, err)
		}
	}
}

// An event whose text had to be fitted for display is never editable: the
// server re-inspection refuses it even if a client submits an edit.
func TestCalendarEditRefusesTextFittedForDisplay(t *testing.T) {
	long := strings.Repeat("t", 70000)
	r := calendar.Resource{Kind: "google", ProviderID: "g-title", Revision: `"g3"`, Data: []byte(`{"id":"g-title","etag":"\"g3\"","iCalUID":"g-title@google.test","summary":"` + long + `","status":"confirmed","organizer":{"email":"me@example.test","self":true},"start":{"dateTime":"2026-09-17T10:00:00Z"},"end":{"dateTime":"2026-09-17T11:00:00Z"}}`)}
	conn := calendar.Connection{Kind: "google", AttendeeAddress: "me@example.test"}
	col := calendar.Collection{ProviderID: "primary", Writable: true}
	e, _, err := InspectEdit(conn, col, r, "", "series")
	if err != nil || e.CanEditOccurrence || e.CanEditSeries || e.DisabledReason != calendar.TextTooLongReason {
		t.Fatalf("oversized text remained editable: occurrence=%v series=%v reason=%q err=%v", e.CanEditOccurrence, e.CanEditSeries, e.DisabledReason, err)
	}
}
