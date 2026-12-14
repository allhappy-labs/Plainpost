package caldav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	calendarical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
)

const eventData = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:event\r\nDTSTAMP:20260913T120000Z\r\nDTSTART:20260914T120000Z\r\nDTEND:20260914T130000Z\r\nSEQUENCE:3\r\nRRULE:FREQ=DAILY;COUNT=2\r\nORGANIZER:mailto:organizer@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:alice@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:bob@example.test\r\nX-VENDOR:keep\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:event\r\nRECURRENCE-ID:20260915T120000Z\r\nDTSTART:20260915T140000Z\r\nDTEND:20260915T150000Z\r\nORGANIZER:mailto:organizer@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:alice@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestConditionalPutAndConflict(t *testing.T) {
	calls := 0
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "PUT" {
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(500)
			return
		}
		if r.Header.Get("Content-Type") != "text/calendar; charset=utf-8" {
			t.Error("wrong content type")
		}
		if calls == 1 {
			if r.Header.Get("If-Match") != `"old"` || r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Schedule-Tag-Match") != `"schedule"` {
				t.Error("missing existing/scheduling preconditions")
			}
			w.WriteHeader(412)
			return
		}
		if r.Header.Get("If-None-Match") != "*" || r.Header.Get("If-Match") != "" {
			t.Error("missing create precondition")
		}
		w.Header().Set("ETag", `"new"`)
		w.Header().Set("Schedule-Tag", `"next"`)
		w.WriteHeader(201)
	})
	col := calendar.Collection{ProviderID: s.URL + "/cal/", Writable: true}
	resource := calendar.Resource{ProviderID: "new.ics", Data: []byte(eventData), ScheduleTag: `"schedule"`}
	if _, err := c.Put(context.Background(), col, resource, `"old"`); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	resource.ScheduleTag = ""
	result, err := c.Put(context.Background(), col, resource, "")
	if err != nil || result.Revision != `"new"` || result.ScheduleTag != `"next"` || calls != 2 {
		t.Fatalf("%+v %v calls %d", result, err, calls)
	}
}

func schedulingFixture(t *testing.T, advertise, properties, privilege bool, writeStatus int) (*Client, calendar.Collection, *int) {
	calls := new(int)
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			*calls++
			data, _ := io.ReadAll(r.Body)
			doc, e := calendarical.Decode(data)
			if e != nil {
				t.Error(e)
			} else {
				if len(doc.Calendar.Events()) != 2 || len(calendarical.Values(doc, "ATTENDEE")) != 3 || !strings.Contains(string(data), "PARTSTAT=ACCEPTED:mailto:alice@example.test") || !strings.Contains(string(data), "X-VENDOR:keep") || strings.Contains(string(data), "METHOD:REPLY") {
					t.Errorf("destructive attendee update %s", data)
				}
			}
			if r.Header.Get("If-Match") != `"old"` || r.Header.Get("If-Schedule-Tag-Match") != `"schedule"` {
				t.Error("unconditional scheduling write")
			}
			w.Header().Set("ETag", `"updated"`)
			w.WriteHeader(writeStatus)
			return
		}
		if advertise {
			w.Header().Set("DAV", "1, calendar-access, calendar-auto-schedule")
		}
		if r.Method == "OPTIONS" {
			w.WriteHeader(200)
			return
		}
		switch r.URL.Path {
		case "/.well-known/caldav":
			p := `<c:calendar-home-set><d:href>/home/</d:href></c:calendar-home-set>`
			if properties {
				p += `<c:calendar-user-address-set><d:href>mailto:alice@example.test</d:href></c:calendar-user-address-set><c:schedule-inbox-URL><d:href>/inbox/</d:href></c:schedule-inbox-URL><c:schedule-outbox-URL><d:href>/outbox/</d:href></c:schedule-outbox-URL>`
			}
			serveXML(w, multi(prop("/.well-known/caldav", p)))
		case "/home/":
			serveXML(w, multi(prop("/home/cal/", `<d:resourcetype><c:calendar/></d:resourcetype><d:current-user-privilege-set><d:privilege><d:write/></d:privilege></d:current-user-privilege-set>`)))
		case "/inbox/":
			serveXML(w, multi(prop("/inbox/", `<d:resourcetype><c:schedule-inbox/></d:resourcetype>`)))
		case "/outbox/":
			p := `<d:resourcetype><c:schedule-outbox/></d:resourcetype>`
			if privilege {
				p += `<d:current-user-privilege-set><d:privilege><c:schedule-send-reply/></d:privilege></d:current-user-privilege-set>`
			}
			serveXML(w, multi(prop("/outbox/", p)))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	})
	cols, e := c.Collections(context.Background())
	if e != nil || len(cols) != 1 {
		t.Fatalf("%+v %v", cols, e)
	}
	cols[0].ProviderID = s.URL + "/home/cal/"
	return c, cols[0], calls
}
func TestSchedulingRequiresAdvertisementPropertiesAndPrivileges(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		ad, props, priv, want bool
	}{{"options alone", true, false, false, false}, {"missing privilege", true, true, false, false}, {"missing advertisement", false, true, true, false}, {"server scheduling", true, true, true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			c, col, calls := schedulingFixture(t, tc.ad, tc.props, tc.priv, 204)
			if col.Scheduling != tc.want {
				t.Fatalf("scheduling=%v", col.Scheduling)
			}
			r := calendar.Resource{ProviderID: "event.ics", Revision: `"old"`, ScheduleTag: `"schedule"`, Data: []byte(eventData)}
			got, err := c.Respond(context.Background(), col, r, "alice@example.test", "accepted")
			if tc.want {
				if err != nil || got.Revision != `"updated"` || *calls != 1 {
					t.Fatalf("%+v %v calls %d", got, err, *calls)
				}
			} else if !errors.Is(err, ErrSchedulingUnavailable) || *calls != 0 {
				t.Fatalf("%v calls %d", err, *calls)
			}
		})
	}
}
func TestSchedulingAttemptNeverReplaysOrFallsBack(t *testing.T) {
	c, col, calls := schedulingFixture(t, true, true, true, 503)
	_, err := c.Respond(context.Background(), col, calendar.Resource{ProviderID: "event.ics", Revision: `"old"`, ScheduleTag: `"schedule"`, Data: []byte(eventData)}, "alice@example.test", "accepted")
	var attempt *calendar.DeliveryError
	if !errors.As(err, &attempt) || !attempt.Attempted || attempt.Owner != "caldav_server" || *calls != 1 {
		t.Fatalf("%v calls %d", err, *calls)
	}
}

func TestLegacyScheduleAdvertisementDoesNotAuthorizeImplicitPUT(t *testing.T) {
	if advertisesScheduling("1, calendar-access, calendar-schedule") {
		t.Fatal("legacy scheduling is insufficient for implicit scheduling PUT")
	}
}
func TestAttendeeCopyRequiresServerDeliveryAgent(t *testing.T) {
	doc, err := calendarical.Decode([]byte(strings.ReplaceAll(eventData, "ORGANIZER:", "ORGANIZER;SCHEDULE-AGENT=CLIENT:")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := calendarical.AttendeeCopy(doc, "alice@example.test", "accepted"); err == nil {
		t.Fatal("client-owned delivery silently treated as server scheduling")
	}
}

func TestDirectSchedulingPutRetainsDeliveryOwnership(t *testing.T) {
	calls := 0
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(503) })
	_, err := c.Put(context.Background(), calendar.Collection{ProviderID: s.URL + "/cal/", Writable: true, Scheduling: true}, calendar.Resource{ProviderID: "event.ics", Data: []byte(eventData)}, `"old"`)
	var delivery *calendar.DeliveryError
	if !errors.As(err, &delivery) || !delivery.Attempted || delivery.Owner != "caldav_server" || calls != 1 {
		t.Fatalf("%v calls %d", err, calls)
	}
}

func TestPutRejectsUnsafePreconditionsAndResourceURLs(t *testing.T) {
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("invalid write reached server") })
	col := calendar.Collection{ProviderID: s.URL + "/cal/", Writable: true}
	for _, tag := range []string{"*", `W/"weak"`, "\"a\"\r\nX: secret", `"a", "b"`} {
		if _, err := c.Put(context.Background(), col, calendar.Resource{ProviderID: "a.ics", Data: []byte(eventData)}, tag); err == nil {
			t.Errorf("accepted precondition %q", tag)
		}
	}
	for _, href := range []string{"../a.ics", "/other/a.ics", "https://other.example.test/a.ics", "https://user:secret@example.test/a.ics"} {
		if _, err := c.Put(context.Background(), col, calendar.Resource{ProviderID: href, Data: []byte(eventData)}, `"old"`); err == nil {
			t.Errorf("accepted resource %s", href)
		}
	}
}

func TestSuccessfulWriteWithoutETagReadsServerOnce(t *testing.T) {
	puts, gets := 0, 0
	c, s := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			puts++
			w.WriteHeader(204)
			return
		}
		gets++
		w.Header().Set("ETag", `"server"`)
		io.WriteString(w, eventData)
	})
	r, err := c.Put(context.Background(), calendar.Collection{ProviderID: s.URL + "/cal/", Writable: true}, calendar.Resource{ProviderID: "a.ics", Data: []byte(eventData)}, `"old"`)
	if err != nil || r.Revision != `"server"` || puts != 1 || gets != 1 {
		t.Fatalf("%+v %v puts %d gets %d", r, err, puts, gets)
	}
}

func TestProviderNeutralErrorClassification(t *testing.T) {
	if !errors.Is(ErrConflict, calendar.ErrConflict) || !errors.Is(ErrNotFound, calendar.ErrNotFound) || !errors.Is(ErrSchedulingUnavailable, calendar.ErrSchedulingUnavailable) {
		t.Fatal("adapter errors cannot be classified by parent")
	}
	var retry calendar.RetryableError
	err := &calendar.DeliveryError{Owner: "caldav_server", Attempted: true, Err: &BackoffError{Status: 503, RetryAfter: time.Minute}}
	if !errors.As(err, &retry) || retry.RetryDelay() != time.Minute {
		t.Fatal("backoff unavailable without adapter dependency")
	}
}

func TestCalendarAddressSetAcceptsPrincipalURIAndSelectsUsableMailto(t *testing.T) {
	for _, tc := range []struct {
		mail      bool
		principal string
	}{
		{true, `https://calendar.example.test/principals/alice/`},
		{false, `https://calendar.example.test/principals/alice/`},
		// sabre/dav (Baikal) and Radicale emit the principal as a path-absolute
		// href, which RFC 4918 permits; it must not abort discovery.
		{true, `/dav.php/principals/alice/`},
		{false, `/alice/`},
	} {
		mail := tc.mail
		t.Run(fmt.Sprint(mail, tc.principal), func(t *testing.T) {
			c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("DAV", "calendar-auto-schedule")
				switch r.URL.Path {
				case "/.well-known/caldav":
					addresses := `<d:href>` + tc.principal + `</d:href>`
					if mail {
						addresses += `<d:href>mailto:alice@example.test</d:href>`
					}
					serveXML(w, multi(prop(r.URL.Path, `<c:calendar-home-set><d:href>/home/</d:href></c:calendar-home-set><c:calendar-user-address-set>`+addresses+`</c:calendar-user-address-set><c:schedule-inbox-URL><d:href>/inbox/</d:href></c:schedule-inbox-URL><c:schedule-outbox-URL><d:href>/outbox/</d:href></c:schedule-outbox-URL>`)))
				case "/home/":
					serveXML(w, multi(prop("/home/cal/", `<d:resourcetype><c:calendar/></d:resourcetype><d:current-user-privilege-set><d:privilege><d:write/></d:privilege></d:current-user-privilege-set>`)))
				case "/inbox/":
					serveXML(w, multi(prop(r.URL.Path, `<d:resourcetype><c:schedule-inbox/></d:resourcetype>`)))
				case "/outbox/":
					serveXML(w, multi(prop(r.URL.Path, `<d:resourcetype><c:schedule-outbox/></d:resourcetype><d:current-user-privilege-set><d:privilege><c:schedule-send-reply/></d:privilege></d:current-user-privilege-set>`)))
				default:
					t.Errorf("unexpected %s", r.URL.Path)
					w.WriteHeader(404)
				}
			})
			cols, err := c.Collections(context.Background())
			if err != nil || len(cols) != 1 || cols[0].Scheduling != mail {
				t.Fatalf("valid mixed URI addresses blocked/overclaimed scheduling %+v %v", cols, err)
			}
			c.mu.Lock()
			addresses := append([]string(nil), c.scheduling[cols[0].ProviderID]...)
			c.mu.Unlock()
			if mail && (len(addresses) != 1 || addresses[0] != "mailto:alice@example.test") {
				t.Fatalf("unsupported attendee identity selected %v", addresses)
			}
		})
	}
}

func TestSchedulingRespondPreparedWritesFrozenCopyWithPreconditions(t *testing.T) {
	c, col, calls := schedulingFixture(t, true, true, true, 204)
	doc, err := calendarical.Decode([]byte(eventData))
	if err != nil {
		t.Fatal(err)
	}
	data, err := calendarical.AttendeeCopy(doc, "alice@example.test", "accepted")
	if err != nil {
		t.Fatal(err)
	}
	source := calendar.Resource{ProviderID: "event.ics", Revision: `"old"`, ScheduleTag: `"schedule"`, Data: []byte(eventData)}
	prepared := source
	prepared.Data = data
	got, err := c.RespondPrepared(context.Background(), col, source, prepared, "alice@example.test", "accepted")
	if err != nil || got.Revision != `"updated"` || *calls != 1 {
		t.Fatalf("%+v %v calls %d", got, err, *calls)
	}
	var undispatched *calendar.NotDispatchedError
	basic := col
	basic.Scheduling = false
	fenced := calendar.WithDispatchFence(context.Background(), func(context.Context) error { return calendar.ErrTrustChanged })
	for name, attempt := range map[string]func() error{
		"unrecognized attendee": func() error {
			_, e := c.RespondPrepared(context.Background(), col, source, prepared, "mallory@example.test", "accepted")
			return e
		},
		"basic collection": func() error {
			_, e := c.RespondPrepared(context.Background(), basic, source, prepared, "alice@example.test", "accepted")
			return e
		},
		"fence": func() error {
			_, e := c.RespondPrepared(fenced, col, source, prepared, "alice@example.test", "accepted")
			return e
		},
	} {
		if err := attempt(); !errors.As(err, &undispatched) || *calls != 1 {
			t.Fatal(name, "must be rejected before the scheduling PUT", err, *calls)
		}
	}
}
