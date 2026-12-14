package calendarsqlite

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/calendar/storerules"
)

// G5: a window read selects resources by their stored spans (WindowResources) and must project exactly what the read
// over every resource projects, for every kind of resource the span reads conservatively: zoned, floating, all-day
// and UTC times, far zones, durations, series without and with an end, moved and cancelled occurrences, RDATE, a
// custom VTIMEZONE, Google resources, unparseable bytes and tombstones.

const spanHead = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost span//EN\r\n"

func spanEvent(uid, lines string) string {
	return "BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261101T090000Z\r\nSUMMARY:" + uid + "\r\n" + lines + "END:VEVENT\r\n"
}

var spanResources = map[string]string{
	"zoned":       spanHead + spanEvent("zoned", "DTSTART;TZID=Europe/Berlin:20261116T100000\r\nDTEND;TZID=Europe/Berlin:20261116T110000\r\n") + "END:VCALENDAR\r\n",
	"far-east":    spanHead + spanEvent("far-east", "DTSTART;TZID=Pacific/Kiritimati:20261123T010000\r\nDTEND;TZID=Pacific/Kiritimati:20261123T020000\r\n") + "END:VCALENDAR\r\n",
	"far-west":    spanHead + spanEvent("far-west", "DTSTART;TZID=Pacific/Pago_Pago:20261115T230000\r\nDTEND;TZID=Pacific/Pago_Pago:20261115T233000\r\n") + "END:VCALENDAR\r\n",
	"floating":    spanHead + spanEvent("floating", "DTSTART:20261122T233000\r\nDTEND:20261123T003000\r\n") + "END:VCALENDAR\r\n",
	"utc":         spanHead + spanEvent("utc", "DTSTART:20261120T120000Z\r\nDTEND:20261120T130000Z\r\n") + "END:VCALENDAR\r\n",
	"all-day":     spanHead + spanEvent("all-day", "DTSTART;VALUE=DATE:20261116\r\nDTEND;VALUE=DATE:20261117\r\n") + "END:VCALENDAR\r\n",
	"no-end-date": spanHead + spanEvent("no-end-date", "DTSTART;VALUE=DATE:20261122\r\n") + "END:VCALENDAR\r\n",
	"duration":    spanHead + spanEvent("duration", "DTSTART:20261109T200000Z\r\nDURATION:P8D\r\n") + "END:VCALENDAR\r\n",
	"long-ago":    spanHead + spanEvent("long-ago", "DTSTART:20190101T100000Z\r\nDTEND:20190101T110000Z\r\n") + "END:VCALENDAR\r\n",
	"next-year":   spanHead + spanEvent("next-year", "DTSTART:20271116T100000Z\r\nDTEND:20271116T110000Z\r\n") + "END:VCALENDAR\r\n",
	"weekly":      spanHead + spanEvent("weekly", "DTSTART;TZID=Europe/Zurich:20240101T090000\r\nDTEND;TZID=Europe/Zurich:20240101T093000\r\nRRULE:FREQ=WEEKLY\r\nEXDATE;TZID=Europe/Zurich:20261116T090000\r\n") + "END:VCALENDAR\r\n",
	"ended":       spanHead + spanEvent("ended", "DTSTART:20250101T090000Z\r\nDTEND:20250101T093000Z\r\nRRULE:FREQ=DAILY;UNTIL=20250201T000000Z\r\n") + "END:VCALENDAR\r\n",
	"moved": spanHead + spanEvent("moved", "DTSTART:20250105T090000Z\r\nDTEND:20250105T100000Z\r\nRRULE:FREQ=WEEKLY;COUNT=3\r\n") +
		spanEvent("moved", "RECURRENCE-ID:20250112T090000Z\r\nDTSTART:20261118T090000Z\r\nDTEND:20261118T100000Z\r\n") + "END:VCALENDAR\r\n",
	"moved-out": spanHead + spanEvent("moved-out", "DTSTART:20261116T090000Z\r\nDTEND:20261116T100000Z\r\n") +
		spanEvent("moved-out", "RECURRENCE-ID:20261116T090000Z\r\nDTSTART:20300101T090000Z\r\nDTEND:20300101T100000Z\r\n") + "END:VCALENDAR\r\n",
	"rdate": spanHead + spanEvent("rdate", "DTSTART:20200101T090000Z\r\nDTEND:20200101T100000Z\r\nRDATE:20261119T090000Z\r\n") + "END:VCALENDAR\r\n",
	"custom-zone": spanHead + "BEGIN:VTIMEZONE\r\nTZID:Custom/Plus13\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+1300\r\nTZOFFSETTO:+1300\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
		spanEvent("custom-zone", "DTSTART;TZID=Custom/Plus13:20261123T100000\r\nDTEND;TZID=Custom/Plus13:20261123T110000\r\n") + "END:VCALENDAR\r\n",
	"broken": "BEGIN:VCALENDAR\r\nnot a calendar",
}

func TestResourceSpanReadsEachShape(t *testing.T) {
	day := func(s string) time.Time { v, _ := time.Parse("20060102T150405", s); return v }
	for name, c := range map[string]struct {
		from, to         time.Time
		endless, bounded bool
	}{
		"zoned":    {day("20261116T100000"), day("20261116T110000"), false, true},
		"all-day":  {day("20261116T000000"), day("20261117T000000"), false, true},
		"duration": {day("20261109T200000"), day("20261117T200000"), false, true},
		"weekly":   {day("20240101T090000"), day("20240101T093000"), true, true},
		"moved":    {day("20250105T090000"), day("20261118T100000"), true, true},
		"rdate":    {bounded: false},
		"broken":   {bounded: false},
	} {
		from, to, endless, ok := ical.ResourceSpan([]byte(spanResources[name]))
		if ok != c.bounded || ok && (!from.Equal(c.from.Add(-ical.SpanMargin)) || !to.Equal(c.to.Add(ical.SpanMargin)) || endless != c.endless) {
			t.Errorf("%s: span %v–%v endless %v ok %v", name, from, to, endless, ok)
		}
	}
	if start, end := storerules.ResourceSpan(calendar.Resource{Kind: "google", Data: []byte(`{}`)}); start != storerules.SpanUnboundedStart || end != storerules.SpanUnboundedEnd {
		t.Errorf("a Google resource's span is %d–%d, want unbounded", start, end)
	}
	if _, end := storerules.ResourceSpan(calendar.Resource{Kind: "caldav", Data: []byte(spanResources["weekly"])}); end != storerules.SpanUnboundedEnd {
		t.Errorf("a series without an end ends at %d", end)
	}
}

// fullStore hides WindowResources and ReadVersion: its coordinator reads every resource, every time.
type fullStore struct{ calendar.Store }

func TestWindowResourcesProjectWhatEveryResourceProjects(t *testing.T) {
	d, _ := openTestWriter(t, Options{})
	conn := calendar.Connection{ID: connID, Account: testAccount, Generation: 1, Kind: "caldav", Endpoint: "https://dav.example.test", Delivery: "caldav_server", AttendeeAddress: "me@example.test", Enabled: true}
	if err := d.PutConnection(bg, conn, 0); err != nil {
		t.Fatal(err)
	}
	if err := d.PutCollections(bg, testAccount, connID, 1, []calendar.Collection{{ID: calID, Connection: connID, ProviderID: "/cal/", Name: "Work", Writable: true, Timezone: "Europe/Berlin"}}); err != nil {
		t.Fatal(err)
	}
	var resources []calendar.Resource
	for name, data := range spanResources {
		resources = append(resources, calendar.Resource{Account: testAccount, Connection: connID, Calendar: calID, Kind: "caldav", ProviderID: "/cal/" + name + ".ics", Revision: "v1", Data: []byte(data)})
	}
	// A tombstone keeps its bytes' span; its projection is empty either way.
	resources = append(resources, calendar.Resource{Account: testAccount, Connection: connID, Calendar: calID, Kind: "caldav", ProviderID: "/cal/gone.ics", Revision: "v1", Deleted: true,
		Data: []byte(spanResources["zoned"])})
	batch := calendar.Batch{Complete: true, Reset: true, Checkpoint: "cp1", Resources: resources}
	if err := d.PublishProjection(bg, testAccount, connID, 1, calID, "", &batch, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	project := func(ctx context.Context, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
		doc, err := ical.Decode(r.Data)
		if err != nil {
			return nil, err
		}
		events, err := ical.Project(ctx, doc, calendar.EventKey{Account: r.Account, Connection: r.Connection, Calendar: r.Calendar, ProviderID: r.ProviderID}, w)
		for i := range events {
			events[i].Revision = r.Revision
		}
		return events, err
	}
	windowed := calendar.NewCoordinator(d, nil, project, time.Now)
	full := calendar.NewCoordinator(fullStore{d}, nil, project, time.Now)
	selected, projected := 0, 0
	compare := func(stage string) {
		t.Helper()
		for _, zone := range []string{"Europe/Berlin", "Pacific/Kiritimati", "Pacific/Pago_Pago", "UTC"} {
			location, _ := time.LoadLocation(zone)
			for _, days := range []int{1, 7, 31} {
				for offset := -3; offset <= 12; offset++ {
					start := time.Date(2026, 11, 9, 0, 0, 0, 0, location).AddDate(0, 0, offset)
					w := calendar.Window{Start: start, End: start.AddDate(0, 0, days), Timezone: zone}
					got, gotErr := windowed.Read(bg, testAccount, nil, w)
					want, wantErr := full.Read(bg, testAccount, nil, w)
					if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) || got.Coverage != want.Coverage || !reflect.DeepEqual(got.Events, want.Events) || !reflect.DeepEqual(got.Failures, want.Failures) {
						t.Fatalf("%s: %s %d days from %s: windowed %d events %q %v %v, every resource %d events %q %v %v", stage, zone, days, start.Format(time.DateOnly),
							len(got.Events), got.Coverage, got.Failures, gotErr, len(want.Events), want.Coverage, want.Failures, wantErr)
					}
					projected += len(want.Events)
					if picked, err := d.WindowResources(bg, testAccount, []calendar.CalendarID{calID}, w); err != nil {
						t.Fatal(err)
					} else {
						selected += len(picked)
					}
				}
			}
		}
	}
	compare("as synced")
	// An invitation apply (FinishInvitationJob) rewrites a resource's bytes in place: here the organizer moved the
	// meeting from 20 Nov to 15 Dec. The windows over its new week must select it, and the old week must not.
	moved := strings.Replace(spanResources["utc"], "DTSTART:20261120T120000Z\r\nDTEND:20261120T130000Z", "DTSTART:20261215T120000Z\r\nDTEND:20261215T130000Z", 1)
	applyInvitation(t, d, conn, calendar.Collection{ID: calID, Connection: connID, ProviderID: "/cal/"}, "/cal/utc.ics", "v1", calendar.Resource{
		Account: testAccount, Connection: connID, Calendar: calID, Kind: "caldav", ProviderID: "/cal/utc.ics", Revision: "v2", Data: []byte(moved)})
	december := calendar.Window{Start: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	if picked, err := d.WindowResources(bg, testAccount, []calendar.CalendarID{calID}, december); err != nil || !hasResource(picked, "/cal/utc.ics") {
		t.Fatalf("the week of 14 Dec selected %d resources %v, without the moved meeting", len(picked), err)
	}
	november := calendar.Window{Start: time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	if picked, err := d.WindowResources(bg, testAccount, []calendar.CalendarID{calID}, november); err != nil || hasResource(picked, "/cal/utc.ics") {
		t.Fatalf("the week of 16 Nov still selects the moved meeting (%v)", err)
	}
	compare("after an invitation apply")
	if projected < 500 {
		t.Fatalf("the windows projected only %d events", projected)
	}
	// The selection is narrower than the calendar: the span left out what it could.
	if all := 2 * 4 * 3 * 16 * len(resources); selected >= all {
		t.Fatalf("the windows selected %d of %d resource reads", selected, all)
	}
}

// The read cache and the read-time publication's memo (G5) never outlive a write: a sync that changes a resource is
// read at once, and the event it publishes is the one CalendarEvent finds.
func TestWindowReadCachesFollowWrites(t *testing.T) {
	d, _ := openTestWriter(t, Options{})
	conn := calendar.Connection{ID: connID, Account: testAccount, Generation: 1, Kind: "caldav", Endpoint: "https://dav.example.test", Delivery: "caldav_server", AttendeeAddress: "me@example.test", Enabled: true}
	if err := d.PutConnection(bg, conn, 0); err != nil {
		t.Fatal(err)
	}
	if err := d.PutCollections(bg, testAccount, connID, 1, []calendar.Collection{{ID: calID, Connection: connID, ProviderID: "/cal/", Name: "Work", Writable: true}}); err != nil {
		t.Fatal(err)
	}
	resource := func(revision, title string) calendar.Resource {
		data := spanHead + spanEvent("cached", "DTSTART:20261118T090000Z\r\nDTEND:20261118T100000Z\r\n") + "END:VCALENDAR\r\n"
		data = strings.Replace(data, "SUMMARY:cached", "SUMMARY:"+title, 1)
		return calendar.Resource{Account: testAccount, Connection: connID, Calendar: calID, Kind: "caldav", ProviderID: "/cal/cached.ics", Revision: revision, Data: []byte(data)}
	}
	publish := func(checkpoint, expected string, r calendar.Resource) {
		t.Helper()
		batch := calendar.Batch{Complete: true, Checkpoint: checkpoint, Resources: []calendar.Resource{r}}
		if err := d.PublishProjection(bg, testAccount, connID, 1, calID, expected, &batch, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	project := func(ctx context.Context, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
		doc, err := ical.Decode(r.Data)
		if err != nil {
			return nil, err
		}
		events, err := ical.Project(ctx, doc, calendar.EventKey{Account: r.Account, Connection: r.Connection, Calendar: r.Calendar, ProviderID: r.ProviderID}, w)
		for i := range events {
			events[i].Revision = r.Revision
		}
		return events, err
	}
	c := calendar.NewCoordinator(d, nil, project, time.Now)
	w := calendar.Window{Start: time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	read := func(want string) {
		t.Helper()
		for range 3 { // the second and third reads are the caches'
			got, err := c.Read(bg, testAccount, nil, w)
			if err != nil || len(got.Events) != 1 || got.Events[0].Title != want {
				t.Fatalf("read %+v %v, want %q", got.Events, err, want)
			}
			stored, err := d.CalendarEvent(bg, testAccount, got.Events[0].ID)
			if err != nil || stored.Title != want {
				t.Fatalf("CalendarEvent %+v %v, want %q", stored, err, want)
			}
		}
	}
	publish("cp1", "", resource("v1", "First"))
	read("First")
	publish("cp2", "cp1", resource("v2", "Second"))
	read("Second")
}

// OperationReceipts answers each operation's receipt, generation, reconcile attempts and lease as Operation does, and
// leaves out what Operation finds through an alias or not at all.
func TestOperationReceiptsMatchOperation(t *testing.T) {
	d, _ := openTestWriter(t, Options{})
	seedConnection(t, d, "caldav_server")
	var ids []string
	for i := range 5 {
		op := begin(t, d, frozenResponse(fmt.Sprintf("op-%d", i), "accepted"))
		if i%2 == 1 {
			advance(t, d, op, "in_flight")
		}
		ids = append(ids, op.Command.OperationID)
	}
	batch, err := d.OperationReceipts(bg, testAccount, append(ids, "unknown"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := batch["unknown"]; ok || len(batch) != len(ids) {
		t.Fatalf("batch %v", batch)
	}
	for _, id := range ids {
		want, err := d.Operation(bg, testAccount, id)
		if err != nil {
			t.Fatal(err)
		}
		got := batch[id]
		if got.Receipt != want.Receipt || got.Generation != want.Generation || got.ReconcileAttempts != want.ReconcileAttempts || !got.LeaseUntil.Equal(want.LeaseUntil) || got.Account != want.Account {
			t.Errorf("%s: batch %+v, Operation %+v", id, got, want)
		}
	}
}

// ResolveInvitations answers each invitation as ResolveInvitation does: found, absent, ambiguous, invalid.
func TestResolveInvitationsMatchResolveInvitation(t *testing.T) {
	d, _ := openTestWriter(t, Options{})
	seedConnection(t, d, "caldav_server")
	var resources []calendar.Resource
	for i, data := range []string{
		spanHead + spanEvent("found@x", "DTSTART:20261118T090000Z\r\nORGANIZER:mailto:boss@example.org\r\n") + "END:VCALENDAR\r\n",
		spanHead + spanEvent("twice@x", "DTSTART:20261118T090000Z\r\nORGANIZER:mailto:boss@example.org\r\n") + "END:VCALENDAR\r\n",
		spanHead + spanEvent("twice@x", "DTSTART:20261119T090000Z\r\nORGANIZER:mailto:boss@example.org\r\n") + "END:VCALENDAR\r\n",
	} {
		resources = append(resources, calendar.Resource{Account: testAccount, Connection: connID, Calendar: calID, Kind: "caldav", ProviderID: fmt.Sprintf("/cal/r%d.ics", i), Revision: "v1", Data: []byte(data)})
	}
	if err := d.CommitBatch(bg, testAccount, connID, 1, calID, calendar.Batch{Resources: resources, Checkpoint: "c-2", Complete: true, Reset: true}); err != nil {
		t.Fatal(err)
	}
	invitations := []calendar.Invitation{
		{UID: "found@x", Organizer: "boss@example.org"}, {UID: "twice@x", Organizer: "boss@example.org"},
		{UID: "absent@x", Organizer: "boss@example.org"}, {UID: ""}, {UID: "found@x", Organizer: "other@example.org"},
	}
	matches, errs, err := d.ResolveInvitations(bg, testAccount, connID, invitations)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range invitations {
		want, wantErr := d.ResolveInvitation(bg, testAccount, connID, v)
		if !reflect.DeepEqual(matches[i], want) || fmt.Sprint(errs[i]) != fmt.Sprint(wantErr) {
			t.Errorf("%q: batch %+v %v, one by one %+v %v", v.UID, matches[i], errs[i], want, wantErr)
		}
	}
	if errs[0] != nil || errs[1] == nil || errs[2] == nil {
		t.Fatalf("the cases aren't the ones meant: %v", errs)
	}
}

func hasResource(rs []calendar.Resource, providerID string) bool {
	for _, r := range rs {
		if r.ProviderID == providerID {
			return true
		}
	}
	return false
}

// applyInvitation writes next over the resource at providerID (revision expected) the way the reconciler does: an
// uncertain invitation job finished with its result.
func applyInvitation(t *testing.T, d *DB, conn calendar.Connection, collection calendar.Collection, providerID, expected string, next calendar.Resource) {
	t.Helper()
	const message, id = "msg-apply", "inv-apply"
	if _, err := d.db.ExecContext(bg, "INSERT INTO calendar_invitations(account_id,message_id,invitation_id,uid,invitation) VALUES(?,?,?,?,?)", testAccount.String(), message, id, "utc", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.ExecContext(bg, "INSERT INTO calendar_invitation_jobs(account_id,invitation_id,message_id,state) VALUES(?,?,?,'uncertain')", testAccount.String(), id, message); err != nil {
		t.Fatal(err)
	}
	target := calendar.InvitationTarget{Connection: conn, Collection: collection, Resource: calendar.Resource{ProviderID: providerID, Revision: expected}}
	if err := d.FinishInvitationJob(bg, testAccount, id, "done", &calendar.InvitationResult{Target: target, Resource: next}); err != nil {
		t.Fatal(err)
	}
}
