package clientapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// lifetimeProvider adds complete-collection enumeration to the synthetic
// CalDAV collection, so window refreshes run the production sync path.
type lifetimeProvider struct {
	*calendarLiveProvider
	fetches int
}

func (p *lifetimeProvider) Fetch(context.Context, calendar.Collection, string) (calendar.Batch, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fetches++
	batch := calendar.Batch{Reset: true, Complete: true, Checkpoint: fmt.Sprintf("lifetime-%d", p.fetches)}
	for _, r := range p.resources {
		batch.Resources = append(batch.Resources, r)
	}
	return batch, nil
}

// googleLiveProvider is a synthetic Google Calendar collection: master and
// provider-owned instances, conditional response patches with Google delivery.
type googleLiveProvider struct {
	mu        sync.Mutex
	col       calendar.Collection
	resources map[string]calendar.Resource
	responded []string
	revision  int
}

func (p *googleLiveProvider) Collections(context.Context) ([]calendar.Collection, error) {
	return []calendar.Collection{p.col}, nil
}
func (p *googleLiveProvider) Fetch(context.Context, calendar.Collection, string) (calendar.Batch, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	batch := calendar.Batch{Complete: true, Checkpoint: "google-lifetime"}
	for id, r := range p.resources {
		if !strings.Contains(id, "_") {
			batch.Resources = append(batch.Resources, r)
		}
	}
	return batch, nil
}
func (p *googleLiveProvider) Get(_ context.Context, _ calendar.Collection, id string) (calendar.Resource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.resources[id]
	if !ok {
		return calendar.Resource{}, calendar.ErrNotFound
	}
	return r, nil
}
func (p *googleLiveProvider) Put(context.Context, calendar.Collection, calendar.Resource, string) (calendar.Resource, error) {
	return calendar.Resource{}, fmt.Errorf("google edits are not part of this fixture")
}
func (p *googleLiveProvider) Respond(context.Context, calendar.Collection, calendar.Resource, string, calendar.Participation) (calendar.Resource, error) {
	return calendar.Resource{}, fmt.Errorf("unfrozen response path")
}
func (p *googleLiveProvider) ResolveInstance(_ context.Context, _ calendar.Collection, master calendar.Resource, rid, _ string) (calendar.Resource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var fields map[string]any
	if json.Unmarshal(master.Data, &fields) != nil || fields["recurrence"] == nil {
		return calendar.Resource{}, calendar.ErrConflict
	}
	id := master.ProviderID + "_" + strings.ReplaceAll(rid, "-", "")
	if existing, ok := p.resources[id]; ok {
		return existing, nil
	}
	delete(fields, "recurrence")
	fields["id"], fields["recurringEventId"], fields["etag"] = id, master.ProviderID, `"instance-1"`
	fields["originalStartTime"] = map[string]string{"date": rid}
	fields["start"] = map[string]string{"date": rid}
	day, _ := time.Parse("2006-01-02", rid)
	fields["end"] = map[string]string{"date": day.AddDate(0, 0, 1).Format("2006-01-02")}
	data, _ := json.Marshal(fields)
	instance := calendar.Resource{Account: master.Account, Connection: master.Connection, Calendar: master.Calendar, Kind: "google", ProviderID: id, Revision: `"instance-1"`, Data: data}
	p.resources[id] = instance
	return instance, nil
}
func (p *googleLiveProvider) RespondPrepared(ctx context.Context, _ calendar.Collection, source, prepared calendar.Resource, recipient string, participation calendar.Participation) (calendar.Resource, error) {
	if e := calendar.CheckDispatchFence(ctx); e != nil {
		return calendar.Resource{}, e
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	current, ok := p.resources[source.ProviderID]
	if !ok || current.Revision != source.Revision {
		return calendar.Resource{}, calendar.ErrConflict
	}
	var fields map[string]any
	_ = json.Unmarshal(current.Data, &fields)
	for _, raw := range fields["attendees"].([]any) {
		attendee := raw.(map[string]any)
		if strings.EqualFold(fmt.Sprint(attendee["email"]), recipient) {
			attendee["responseStatus"] = string(participation)
		}
	}
	p.revision++
	current.Revision = fmt.Sprintf(`"responded-%d"`, p.revision)
	fields["etag"] = current.Revision
	current.Data, _ = json.Marshal(fields)
	p.resources[source.ProviderID] = current
	p.responded = append(p.responded, source.ProviderID)
	return current, nil
}

func withMethod(ics string) string {
	return strings.Replace(ics, "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", 1)
}

// seriesCopyICS is a stored attendee copy of a weekly meeting whose organizer
// is in America/New_York.
const seriesCopyICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:weekly-ny\r\nDTSTAMP:20260913T120000Z\r\nSEQUENCE:2\r\nDTSTART;TZID=America/New_York:20261104T090000\r\nDTEND;TZID=America/New_York:20261104T100000\r\nRRULE:FREQ=WEEKLY;COUNT=10\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@example.test\r\nLOCATION:Organizer room\r\nSUMMARY:Weekly New York\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

const occurrenceInviteICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:weekly-ny\r\nDTSTAMP:20260913T130000Z\r\nSEQUENCE:2\r\nRECURRENCE-ID;TZID=America/New_York:20261111T090000\r\nDTSTART;TZID=America/New_York:20261111T090000\r\nDTEND;TZID=America/New_York:20261111T100000\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:me@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@example.test\r\nSUMMARY:Weekly New York\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func newIndexLifetime(t *testing.T, ics string) *invitationLifetime {
	t.Helper()
	l := newInvitationLifetime(t, ics, 0)
	provider := &lifetimeProvider{calendarLiveProvider: l.provider}
	factory := func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }
	l.runtime.Coordinator = calendar.NewCoordinator(l.repo, factory, newCalendarProjector(l.repo), time.Now)
	return l
}

func (l *invitationLifetime) respond(t *testing.T, inv CalendarInvitation, operation, response string) (calendar.Receipt, error) {
	t.Helper()
	status := calendar.Participation(response)
	q := calendar.Command{OperationID: operation, Connection: l.conn.ID, Generation: l.conn.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: &status}
	result, err := l.service.SubmitCalendar(context.Background(), l.principal, CalendarCommandRequest{Command: q})
	return result.Receipt, err
}

func (l *invitationLifetime) drain(t *testing.T, sender *calendarLiveMail) {
	t.Helper()
	for i := 0; i < 3; i++ {
		if err := l.worker(sender, time.Now().Add(time.Duration(i)*time.Hour)).RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func replyBody(t *testing.T, m calendar.MailSubmission) string {
	t.Helper()
	return strings.ReplaceAll(string(calendarMIMEBody(t, m.MIME)), "\r\n ", "")
}

// A series invitation resolves to the stored recurring copy although no week
// containing it was ever browsed; the response updates that copy in place.
func TestCalendarLiveSeriesInvitationOutsideBrowsedWeeksUpdatesExistingCopy(t *testing.T) {
	l := newIndexLifetime(t, seriesCopyICS)
	ctx := context.Background()
	l.deliver(t, "series-message", "host@example.test", "me@example.test", withMethod(seriesCopyICS))
	invitations := l.read(t, "series-message")
	if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].CalendarEventID == nil {
		t.Fatalf("series invitation = %+v", invitations)
	}
	event, err := l.service.CalendarEvent(ctx, l.principal, CalendarEventRequest{EventID: string(*invitations[0].CalendarEventID)})
	if err != nil || !event.Event.Recurring || event.Event.Title != "Weekly New York" {
		t.Fatalf("resolved series event = %+v, %v", event, err)
	}
	if event.Event.ThreadID != "thread-series-message" || event.Event.MessageID != "series-message" {
		t.Fatalf("resolved event has no related thread: thread=%q message=%q", event.Event.ThreadID, event.Event.MessageID)
	}
	admitted, err := l.respond(t, invitations[0], "series-accept", "accepted")
	if err != nil || admitted.Calendar != "pending" {
		t.Fatalf("series response admission = %+v, %v", admitted, err)
	}
	sender := &calendarLiveMail{}
	l.drain(t, sender)
	op, _ := l.repo.Operation(ctx, l.account, "series-accept")
	if op.Receipt.Calendar != "confirmed" || op.Receipt.Delivery != "confirmed" || l.provider.writes != 1 || len(l.provider.resources) != 1 {
		t.Fatalf("series response receipt=%+v writes=%d resources=%d", op.Receipt, l.provider.writes, len(l.provider.resources))
	}
	stored := string(l.provider.resources[l.source.ProviderID].Data)
	if !strings.Contains(stored, "PARTSTAT=ACCEPTED:mailto:me@example.test") || strings.Contains(stored, "RECURRENCE-ID") || !strings.Contains(stored, "RRULE:FREQ=WEEKLY;COUNT=10") {
		t.Fatalf("series copy not updated in place:\n%s", stored)
	}
	reply := replyBody(t, sender.messages[0])
	if !strings.Contains(reply, "UID:weekly-ny") || strings.Contains(reply, "RECURRENCE-ID") || !strings.Contains(reply, "SEQUENCE:2") {
		t.Fatalf("series REPLY:\n%s", reply)
	}
}

// An occurrence invitation from an organizer in another timezone resolves to
// the stored series while the week is browsed in Europe/Zurich, and the
// response saves an override in that same resource.
func TestCalendarLiveOccurrenceInvitationAcrossTimezonesUpdatesExistingSeries(t *testing.T) {
	l := newIndexLifetime(t, seriesCopyICS)
	ctx := context.Background()
	zurich, _ := time.LoadLocation("Europe/Zurich")
	week := calendar.Window{Start: time.Date(2026, 11, 9, 0, 0, 0, 0, zurich), End: time.Date(2026, 11, 16, 0, 0, 0, 0, zurich), Timezone: "Europe/Zurich"}
	if _, err := l.service.CalendarWindow(ctx, l.principal, CalendarWindowRequest{Window: week, Refresh: true}); err != nil {
		t.Fatal(err)
	}
	l.deliver(t, "occurrence-message", "host@example.test", "me@example.test", occurrenceInviteICS)
	invitations := l.read(t, "occurrence-message")
	if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].CalendarEventID == nil {
		t.Fatalf("occurrence invitation = %+v", invitations)
	}
	event, err := l.service.CalendarEvent(ctx, l.principal, CalendarEventRequest{EventID: string(*invitations[0].CalendarEventID)})
	if err != nil {
		t.Fatal(err)
	}
	start, _ := time.Parse(time.RFC3339, event.Event.Start.Value)
	if want := time.Date(2026, 11, 11, 14, 0, 0, 0, time.UTC); !start.Equal(want) {
		t.Fatalf("resolved occurrence starts %s, want %s", event.Event.Start.Value, want)
	}
	if _, err := l.respond(t, invitations[0], "occurrence-decline", "declined"); err != nil {
		t.Fatal(err)
	}
	sender := &calendarLiveMail{}
	l.drain(t, sender)
	op, _ := l.repo.Operation(ctx, l.account, "occurrence-decline")
	if op.Receipt.Calendar != "confirmed" || op.Receipt.Delivery != "confirmed" || len(l.provider.resources) != 1 {
		t.Fatalf("occurrence response receipt=%+v resources=%d", op.Receipt, len(l.provider.resources))
	}
	stored := string(l.provider.resources[l.source.ProviderID].Data)
	if !strings.Contains(stored, "RECURRENCE-ID;TZID=America/New_York:20261111T090000") || strings.Count(stored, "BEGIN:VEVENT") != 2 || !strings.Contains(stored, "PARTSTAT=DECLINED:mailto:me@example.test") {
		t.Fatalf("override not saved in the existing series:\n%s", stored)
	}
	reply := replyBody(t, sender.messages[0])
	if !strings.Contains(reply, "RECURRENCE-ID;TZID=America/New_York:20261111T090000") || !strings.Contains(reply, "PARTSTAT=DECLINED") {
		t.Fatalf("occurrence REPLY:\n%s", reply)
	}
}

// Two stored copies of one identity are ambiguous: no event is referenced and
// a response never creates a third.
func TestCalendarLiveAmbiguousInvitationNeverCreatesCopy(t *testing.T) {
	l := newIndexLifetime(t, seriesCopyICS)
	ctx := context.Background()
	second := l.source
	second.ProviderID = l.col.ProviderID + "second.ics"
	l.provider.resources[second.ProviderID] = second
	if err := l.repo.PublishProjection(ctx, l.account, l.conn.ID, 1, l.col.ID, "first", &calendar.Batch{Complete: true, Resources: []calendar.Resource{l.source, second}, Checkpoint: "ambiguous"}, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	l.deliver(t, "ambiguous-message", "host@example.test", "me@example.test", withMethod(seriesCopyICS))
	invitations := l.read(t, "ambiguous-message")
	if len(invitations) != 1 || invitations[0].CalendarEventID != nil {
		t.Fatalf("ambiguous invitation resolved: %+v", invitations)
	}
	if _, err := l.respond(t, invitations[0], "ambiguous-accept", "accepted"); err == nil {
		t.Fatal("ambiguous invitation response admitted")
	}
	l.drain(t, &calendarLiveMail{})
	if l.provider.writes != 0 || len(l.provider.resources) != 2 {
		t.Fatalf("ambiguous response wrote: writes=%d resources=%d", l.provider.writes, len(l.provider.resources))
	}
}

// A newer invitation revision may be answered: only the attendee status of the
// existing copy changes and the REPLY carries the invitation's SEQUENCE. An
// invitation older than the copy is superseded.
func TestCalendarLiveUpdatedInvitationRespondsToExistingCopy(t *testing.T) {
	l := newIndexLifetime(t, seriesCopyICS)
	ctx := context.Background()
	newer := strings.NewReplacer("SEQUENCE:2", "SEQUENCE:3", "DTSTAMP:20260913T120000Z", "DTSTAMP:20260914T120000Z", "LOCATION:Organizer room", "LOCATION:New room").Replace(withMethod(seriesCopyICS))
	l.deliver(t, "newer-message", "host@example.test", "me@example.test", newer)
	invitations := l.read(t, "newer-message")
	if len(invitations) != 1 || invitations[0].State != "actionable" {
		t.Fatalf("newer invitation = %+v", invitations)
	}
	if _, err := l.respond(t, invitations[0], "newer-accept", "tentative"); err != nil {
		t.Fatalf("newer invitation response rejected: %v", err)
	}
	sender := &calendarLiveMail{}
	l.drain(t, sender)
	op, _ := l.repo.Operation(ctx, l.account, "newer-accept")
	if op.Receipt.Calendar != "confirmed" || op.Receipt.Delivery != "confirmed" || len(sender.messages) != 1 {
		t.Fatalf("newer response receipt=%+v mail=%d", op.Receipt, len(sender.messages))
	}
	stored := string(l.provider.resources[l.source.ProviderID].Data)
	if !strings.Contains(stored, "SEQUENCE:2") || !strings.Contains(stored, "LOCATION:Organizer room") || !strings.Contains(stored, "PARTSTAT=TENTATIVE:mailto:me@example.test") {
		t.Fatalf("untrusted newer payload replaced organizer-owned content:\n%s", stored)
	}
	if reply := replyBody(t, sender.messages[0]); !strings.Contains(reply, "SEQUENCE:3") || !strings.Contains(reply, "UID:weekly-ny") {
		t.Fatalf("REPLY does not carry the invitation revision:\n%s", reply)
	}

	older := newIndexLifetime(t, strings.Replace(seriesCopyICS, "SEQUENCE:2", "SEQUENCE:5", 1))
	older.deliver(t, "older-message", "host@example.test", "me@example.test", withMethod(seriesCopyICS))
	stale := older.read(t, "older-message")
	if len(stale) != 1 {
		t.Fatalf("older invitation = %+v", stale)
	}
	if _, err := older.respond(t, stale[0], "older-accept", "accepted"); err == nil {
		t.Fatal("invitation older than the stored copy was answered")
	}
	if older.provider.writes != 0 {
		t.Fatal("superseded invitation wrote the copy")
	}
}

const googleSeriesJSON = `{"id":"gseries","etag":"\"g-master\"","iCalUID":"allday-series@google.test","summary":"Daily all-day","status":"confirmed","organizer":{"email":"host@example.test"},"attendees":[{"email":"me@example.test","self":true,"responseStatus":"needsAction"},{"email":"guest@example.test","responseStatus":"accepted"}],"start":{"date":"2026-09-14"},"end":{"date":"2026-09-15"},"recurrence":["RRULE:FREQ=DAILY;COUNT=5"]}`

const googleOccurrenceInviteICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Google Inc//Google Calendar 70.9054//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:allday-series@google.test\r\nDTSTAMP:20260913T120000Z\r\nSEQUENCE:0\r\nRECURRENCE-ID;VALUE=DATE:20260916\r\nDTSTART;VALUE=DATE:20260916\r\nDTEND;VALUE=DATE:20260917\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:me@example.test\r\nSUMMARY:Daily all-day\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// A Google all-day occurrence invitation (RECURRENCE-ID yyyymmdd) resolves to
// its stored series outside browsed weeks, and the response is delivered by
// Google to the generated instance, never to the whole series.
func TestCalendarLiveGoogleOccurrenceInvitationRespondsToInstance(t *testing.T) {
	l := newIndexLifetime(t, seriesCopyICS)
	ctx := context.Background()
	conn := calendar.Connection{Account: l.account, ID: "10000000-0000-4000-8000-0000000000a9", Generation: 1, Kind: "google", Enabled: true, Delivery: "google", AttendeeAddress: "me@example.test"}
	col := calendar.Collection{ID: "google-primary", Connection: conn.ID, ProviderID: "me@example.test", Writable: true, Timezone: "UTC"}
	if err := l.repo.PutConnection(ctx, conn, 0); err != nil {
		t.Fatal(err)
	}
	if err := l.repo.PutCollections(ctx, l.account, conn.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	master := calendar.Resource{Account: l.account, Connection: conn.ID, Calendar: col.ID, Kind: "google", ProviderID: "gseries", Revision: `"g-master"`, Data: []byte(googleSeriesJSON)}
	if err := l.repo.PublishProjection(ctx, l.account, conn.ID, 1, col.ID, "", &calendar.Batch{Complete: true, Resources: []calendar.Resource{master}, Checkpoint: "google-unbrowsed"}, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	google := &googleLiveProvider{col: col, resources: map[string]calendar.Resource{master.ProviderID: master}}
	caldav := &lifetimeProvider{calendarLiveProvider: l.provider}
	factory := func(_ context.Context, c calendar.Connection) (calendar.Provider, error) {
		if c.Kind == "google" {
			return google, nil
		}
		return caldav, nil
	}
	l.runtime.Responses.ProviderFactory = factory
	l.runtime.Coordinator = calendar.NewCoordinator(l.repo, factory, newCalendarProjector(l.repo), time.Now)
	l.deliver(t, "google-occurrence", "host@example.test", "me@example.test", googleOccurrenceInviteICS)
	invitations := l.read(t, "google-occurrence")
	if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].CalendarEventID == nil {
		t.Fatalf("google occurrence invitation = %+v", invitations)
	}
	event, err := l.service.CalendarEvent(ctx, l.principal, CalendarEventRequest{EventID: string(*invitations[0].CalendarEventID)})
	if err != nil || event.Event.Start.Value != "2026-09-16" || event.Event.ConnectionID != string(conn.ID) {
		t.Fatalf("resolved google occurrence = %+v, %v", event.Event, err)
	}
	status := calendar.Participation("accepted")
	q := calendar.Command{OperationID: "google-occurrence-accept", Connection: conn.ID, Generation: 1, Event: invitations[0].Event, Invitation: invitations[0].ID, Revision: invitations[0].Revision, Scope: "occurrence", Response: &status}
	admitted, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: q})
	if err != nil || admitted.Receipt.Owner != "google" {
		t.Fatalf("google occurrence admission = %+v, %v", admitted, err)
	}
	l.drain(t, &calendarLiveMail{})
	op, _ := l.repo.Operation(ctx, l.account, q.OperationID)
	if op.Receipt.Calendar != "confirmed" || len(google.responded) != 1 || google.responded[0] != "gseries_20260916" {
		t.Fatalf("google response receipt=%+v responded=%v", op.Receipt, google.responded)
	}
	if !bytes.Contains(google.resources["gseries"].Data, []byte(`"responseStatus":"needsAction"`)) {
		t.Fatal("the whole series was answered instead of the occurrence")
	}
}

type multiCollectionProvider struct {
	*calendarLiveProvider
	cols []calendar.Collection
}

func (p *multiCollectionProvider) Collections(context.Context) ([]calendar.Collection, error) {
	return p.cols, nil
}

const unseenInviteICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:unseen-multi\r\nDTSTAMP:20260913T120000Z\r\nSEQUENCE:0\r\nDTSTART:20260920T090000Z\r\nDTEND:20260920T100000Z\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:me@example.test\r\nSUMMARY:Unseen multi\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// With more than one writable calendar the destination of a new attendee copy
// must be chosen: the Node requires targetCalendarID, validates it, and
// freezes the target before any provider write.
func TestCalendarLiveUnseenInvitationRequiresValidTargetCalendar(t *testing.T) {
	l := newIndexLifetime(t, seriesCopyICS)
	ctx := context.Background()
	home := calendar.Collection{ID: "home-cal", Connection: l.conn.ID, ProviderID: "https://calendar.example.test/home/", Writable: true}
	readOnly := calendar.Collection{ID: "shared-cal", Connection: l.conn.ID, ProviderID: "https://calendar.example.test/shared/", Writable: false}
	if err := l.repo.PutCollections(ctx, l.account, l.conn.ID, 1, []calendar.Collection{l.col, home, readOnly}); err != nil {
		t.Fatal(err)
	}
	// The new calendars complete their first (empty) synchronization, so the
	// invitation's absence from every calendar is known.
	for _, col := range []calendar.Collection{home, readOnly} {
		if err := l.repo.PublishProjection(ctx, l.account, l.conn.ID, 1, col.ID, "", &calendar.Batch{Complete: true, Checkpoint: "empty"}, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	provider := &multiCollectionProvider{calendarLiveProvider: l.provider, cols: []calendar.Collection{l.col, home, readOnly}}
	l.runtime.Responses.ProviderFactory = func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }
	l.deliver(t, "unseen-multi", "host@example.test", "me@example.test", unseenInviteICS)
	invitations := l.read(t, "unseen-multi")
	if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].CalendarEventID != nil {
		t.Fatalf("unseen invitation = %+v", invitations)
	}
	inv := invitations[0]
	command := func(operation string, target *calendar.CalendarID) calendar.Command {
		status := calendar.Participation("accepted")
		return calendar.Command{OperationID: operation, Connection: l.conn.ID, Generation: 1, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: &status, TargetCalendar: target}
	}
	_, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: command("no-target", nil)})
	if !errors.Is(err, calendar.ErrTargetCalendarRequired) || ProblemCategory(err) != ProblemConflict {
		t.Fatalf("missing destination = %v", err)
	}
	recorder := httptest.NewRecorder()
	writeCalendarResult(recorder, "command-result", nil, err, 1<<20)
	if recorder.Code != 409 || !strings.Contains(recorder.Body.String(), `"code":"target_calendar_required"`) {
		t.Fatalf("problem = %d %s", recorder.Code, recorder.Body.String())
	}
	for _, bad := range []calendar.CalendarID{"shared-cal", "unknown-cal"} {
		target := bad
		if _, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: command("bad-"+string(bad), &target)}); err == nil {
			t.Fatalf("invalid destination %s admitted", bad)
		}
	}
	target := home.ID
	admitted, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: command("home-target", &target)})
	if err != nil || admitted.Receipt.Calendar != "pending" {
		t.Fatalf("chosen destination admission = %+v, %v", admitted, err)
	}
	op, err := l.repo.Operation(ctx, l.account, "home-target")
	if err != nil || op.Frozen == nil || op.Frozen.Target.ID != home.ID || op.Command.TargetCalendar == nil || *op.Command.TargetCalendar != home.ID {
		t.Fatalf("frozen destination = %+v, %v", op.Frozen, err)
	}
	l.drain(t, &calendarLiveMail{})
	written := false
	for id := range l.provider.resources {
		written = written || strings.HasPrefix(id, home.ProviderID)
	}
	if !written {
		t.Fatal("attendee copy not written to the chosen calendar")
	}
}
