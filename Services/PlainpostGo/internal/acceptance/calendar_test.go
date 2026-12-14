package acceptance

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/mail"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

// Each server's capabilities are recorded from the Node's own discovery through
// native setup, never asserted from configuration.
func TestCalendarAcceptanceServerMatrixNegotiatesCapabilities(t *testing.T) {
	config := loadCalendarE2EConfig(t)
	want := map[string]struct{ sync, scheduling bool }{
		"basic":      {sync: false, scheduling: false},
		"scheduling": {sync: true, scheduling: true},
		"sync":       {sync: true, scheduling: false},
	}
	type negotiated struct {
		Server         string   `json:"server"`
		Implementation string   `json:"implementation"`
		Version        string   `json:"version"`
		Image          string   `json:"image"`
		Mode           string   `json:"mode"`
		DAVHeaders     []string `json:"davHeaders"`
		Calendars      int      `json:"calendars"`
		Writable       bool     `json:"writable"`
		SyncCollection bool     `json:"syncCollection"`
		Scheduling     bool     `json:"scheduling"`
		FetchMode      string   `json:"fetchMode"`
		Delivery       string   `json:"connectionDelivery"`
		Requests       []string `json:"discoveryRequests"`
	}
	evidence := []negotiated{}
	modes := map[string]bool{}
	for _, profile := range config.Servers {
		expected, known := want[profile.Mode]
		if !known {
			t.Fatalf("unknown server mode %q", profile.Mode)
		}
		modes[profile.Mode] = true
		t.Run(profile.ID, func(t *testing.T) {
			pki := newCalendarTestPKI(t)
			proxy := newDAVProxy(t, profile, pki)
			node := newCalendarAcceptanceNode(t, newSMTPSink(t, pki), calendarNodeOptions{caldav: proxy.network()})
			user := profile.Users[0]
			connection := node.connectCalDAV(proxy, user, "matrix-setup")
			stored, err := node.repo.Collections(context.Background(), node.principal.AccountID, nil)
			if err != nil {
				t.Fatal(err)
			}
			var own []calendar.Collection
			for _, col := range stored {
				if string(col.Connection) == connection.ID && strings.TrimRight(col.ProviderID, "/") == strings.TrimRight(proxy.endpoint(), "/")+strings.TrimRight(user.Calendar, "/") {
					own = append(own, col)
				}
			}
			if len(own) != 1 {
				t.Fatalf("%s: discovered %d matching default calendars from %d", profile.ID, len(own), len(stored))
			}
			col := own[0]
			if !col.Writable || col.SyncCollection != expected.sync || col.Scheduling != expected.scheduling {
				t.Fatalf("%s negotiated writable=%v sync=%v scheduling=%v, want sync=%v scheduling=%v", profile.ID, col.Writable, col.SyncCollection, col.Scheduling, expected.sync, expected.scheduling)
			}
			// A window read proves the negotiated fetch path against the server.
			before := proxy.count("REPORT", user.Calendar)
			node.window(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), 7, "UTC")
			reports := []string{}
			for _, call := range proxy.snapshotCalls() {
				if call.Method == "REPORT" && strings.Contains(call.Path, user.Calendar) {
					kind := "calendar-query"
					switch {
					case strings.Contains(string(call.Body), "sync-collection"):
						kind = "sync-collection"
					case strings.Contains(string(call.Body), "calendar-multiget"):
						kind = "calendar-multiget"
					}
					reports = append(reports, kind)
				}
			}
			if proxy.count("REPORT", user.Calendar) == before || len(reports) == 0 {
				t.Fatalf("%s: window refresh issued no collection report", profile.ID)
			}
			fetch := reports[0]
			if expected.sync && fetch != "sync-collection" || !expected.sync && fetch != "calendar-query" {
				t.Fatalf("%s: fetch used %s, want sync=%v", profile.ID, fetch, expected.sync)
			}
			requests := []string{}
			seen := map[string]bool{}
			for _, call := range proxy.snapshotCalls() {
				key := call.Method + " " + call.Path
				if !seen[key] {
					seen[key] = true
					requests = append(requests, key)
				}
			}
			sort.Strings(requests)
			evidence = append(evidence, negotiated{Server: profile.ID, Implementation: profile.Implementation, Version: profile.Version, Image: profile.Image, Mode: profile.Mode, DAVHeaders: proxy.observedDAV(), Calendars: len(stored), Writable: col.Writable, SyncCollection: col.SyncCollection, Scheduling: col.Scheduling, FetchMode: fetch, Delivery: string(connection.Delivery), Requests: requests})
			if writes := proxy.writes(); len(writes) != 0 {
				t.Fatalf("%s: discovery and sync issued %d provider writes", profile.ID, len(writes))
			}
		})
	}
	for mode := range want {
		if !modes[mode] {
			t.Fatalf("server matrix has no %s server", mode)
		}
	}
	writeCalendarEvidence(t, "server-matrix-negotiation", evidence)
}

const genericSingleICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost Acceptance//Independent Client//EN\r\nBEGIN:VEVENT\r\nUID:generic-edit-single-%[1]s@acceptance.test\r\nDTSTAMP:20260901T080000Z\r\nDTSTART:20260915T090000Z\r\nDTEND:20260915T100000Z\r\nSUMMARY:Original single %[1]s\r\nLOCATION:Room 1\r\nDESCRIPTION:Original notes\r\nCATEGORIES:acceptance,keep\r\nCLASS:PRIVATE\r\nTRANSP:TRANSPARENT\r\nURL;VALUE=URI:https://example.test/agenda\r\nX-VENDOR-FIELD;X-VENDOR-PARAM=keep:vendor value\r\nSEQUENCE:2\r\nBEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:Reminder\r\nTRIGGER:-PT15M\r\nEND:VALARM\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

const genericSeriesICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost Acceptance//Independent Client//EN\r\nBEGIN:VEVENT\r\nUID:generic-edit-series-%[1]s@acceptance.test\r\nDTSTAMP:20260901T080000Z\r\nDTSTART:20260914T120000Z\r\nDTEND:20260914T130000Z\r\nRRULE:FREQ=DAILY;COUNT=5\r\nEXDATE:20260917T120000Z\r\nSUMMARY:Original series %[1]s\r\nX-SERIES-FIELD:keep-series\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:generic-edit-series-%[1]s@acceptance.test\r\nRECURRENCE-ID:20260916T120000Z\r\nDTSTAMP:20260901T080000Z\r\nDTSTART:20260916T150000Z\r\nDTEND:20260916T160000Z\r\nSUMMARY:Moved exception %[1]s\r\nX-EXCEPTION-FIELD:keep-exception\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func requireLines(t *testing.T, label, doc string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !containsLine(doc, line) {
			t.Fatalf("%s: independent readback lost %q:\n%s", label, line, doc)
		}
	}
}

func containsLine(doc, want string) bool {
	for _, line := range strings.Split(doc, "\n") {
		if strings.EqualFold(strings.TrimSpace(line), want) {
			return true
		}
	}
	return false
}

func oneEvent(t *testing.T, result clientapi.CalendarWindowResult, title string) clientapi.CalendarEvent {
	t.Helper()
	events := eventsWithTitle(result, title)
	if len(events) != 1 {
		t.Fatalf("window has %d events titled %q (of %d)", len(events), title, len(result.Events))
	}
	return events[0]
}

// Purelymail documents basic RFC 4791 only; the generic adapter must round-trip
// an edit on every independent implementation while preserving source data.
func TestCalendarAcceptanceGenericCalDAVEditPreservesSource(t *testing.T) {
	config := loadCalendarE2EConfig(t)
	type editEvidence struct {
		Server          string            `json:"server"`
		SingleReceipt   calendar.Receipt  `json:"singleReceipt"`
		SeriesReceipt   calendar.Receipt  `json:"seriesReceipt"`
		ConflictReceipt calendar.Receipt  `json:"conflictReceipt"`
		ProviderWrites  map[string]int    `json:"providerWrites"`
		Preserved       []string          `json:"preserved"`
		Readback        map[string]string `json:"readbackSummary"`
	}
	evidence := []editEvidence{}
	for _, profile := range config.Servers {
		t.Run(profile.ID, func(t *testing.T) {
			pki := newCalendarTestPKI(t)
			proxy := newDAVProxy(t, profile, pki)
			sink := newSMTPSink(t, pki)
			node := newCalendarAcceptanceNode(t, sink, calendarNodeOptions{caldav: proxy.network()})
			user := profile.user(t, "u2")
			direct := profile.direct(t, user)
			tag := calendarRunTag(profile.ID)
			single, series := "generic-single-"+tag+".ics", "generic-series-"+tag+".ics"
			direct.put(single, fmt.Sprintf(genericSingleICS, tag))
			direct.put(series, fmt.Sprintf(genericSeriesICS, tag))
			connection := node.connectCalDAV(proxy, user, "generic-setup")
			week := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
			result := node.window(week, 7, "Europe/Zurich")
			original := oneEvent(t, result, "Original single "+tag)
			if !original.CanEditSeries || original.Start.Value != "2026-09-15T11:00:00+02:00" && original.Start.Value != "2026-09-15T09:00:00Z" {
				t.Fatalf("projected source event = %+v", original)
			}
			occurrences := eventsWithTitle(result, "Original series "+tag)
			exceptions := eventsWithTitle(result, "Moved exception "+tag)
			if len(occurrences) != 3 || len(exceptions) != 1 {
				t.Fatalf("recurring source projected %d occurrences and %d exceptions, want 3 and 1", len(occurrences), len(exceptions))
			}
			writesBefore := len(proxy.writes())

			// 1. Single event: title, location, notes and time.
			edit := calendar.Edit{Title: "Edited single " + tag, Location: "Room 2", Notes: "Edited notes", Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T13:30:00", Timezone: "Europe/Zurich"}, End: calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T14:15:00", Timezone: "Europe/Zurich"}}
			q := calendar.Command{OperationID: "generic-edit-single", Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Event: calendar.EventID(original.ID), Revision: original.Revision, Scope: "series", Edit: &edit}
			singleReceipt, err := node.submit(q)
			// A scheduling collection owns delivery for its writes; a basic
			// collection names Plainpost email, which a guest-less edit never uses.
			owner := calendar.DeliveryOwner("email")
			if profile.Mode == "scheduling" {
				owner = "caldav_server"
			}
			if err != nil || singleReceipt.Calendar != "confirmed" || singleReceipt.Owner != owner || singleReceipt.Delivery != "not_needed" {
				t.Fatalf("single edit receipt = %+v, %v", singleReceipt, err)
			}
			if puts := proxy.count("PUT", single); puts != 1 || len(proxy.writes()) != writesBefore+1 {
				t.Fatalf("single edit issued %d PUTs and %d writes, want exactly one", puts, len(proxy.writes())-writesBefore)
			}
			doc, etag := direct.get(single)
			if singleReceipt.Revision != etag {
				t.Fatalf("receipt revision %s does not match independent ETag %s", singleReceipt.Revision, etag)
			}
			requireLines(t, profile.ID, doc, "SUMMARY:Edited single "+tag, "LOCATION:Room 2", "DESCRIPTION:Edited notes", "SEQUENCE:3", "CATEGORIES:acceptance,keep", "CLASS:PRIVATE", "TRANSP:TRANSPARENT", "URL;VALUE=URI:https://example.test/agenda", "X-VENDOR-FIELD;X-VENDOR-PARAM=keep:vendor value", "ACTION:DISPLAY", "TRIGGER:-PT15M", "UID:generic-edit-single-"+tag+"@acceptance.test")
			if !containsLine(doc, "DTSTART;TZID=Europe/Zurich:20260915T133000") || !containsLine(doc, "DTEND;TZID=Europe/Zurich:20260915T141500") {
				t.Fatalf("%s: edited time not written in its zone:\n%s", profile.ID, doc)
			}
			refreshed := node.window(week, 7, "Europe/Zurich")
			moved := oneEvent(t, refreshed, "Edited single "+tag)
			if moved.Start.Value != "2026-09-15T13:30:00+02:00" || moved.End.Value != "2026-09-15T14:15:00+02:00" || moved.Location != "Room 2" || moved.Revision != etag {
				t.Fatalf("refreshed projection = %+v", moved)
			}

			// 2. Series: safe fields only; exceptions, EXDATE and RRULE survive.
			seriesEvent := occurrences[0]
			seriesEdit := calendar.Edit{Title: "Renamed series " + tag, Location: seriesEvent.Location, Notes: seriesEvent.Notes}
			q2 := calendar.Command{OperationID: "generic-edit-series", Connection: q.Connection, Generation: q.Generation, Event: calendar.EventID(seriesEvent.ID), Revision: seriesEvent.Revision, Scope: "series", Edit: &seriesEdit}
			seriesReceipt, err := node.submit(q2)
			if err != nil || seriesReceipt.Calendar != "confirmed" {
				t.Fatalf("series edit receipt = %+v, %v", seriesReceipt, err)
			}
			if puts := proxy.count("PUT", series); puts != 1 {
				t.Fatalf("series edit issued %d PUTs", puts)
			}
			seriesDoc, _ := direct.get(series)
			requireLines(t, profile.ID, seriesDoc, "SUMMARY:Renamed series "+tag, "RRULE:FREQ=DAILY;COUNT=5", "EXDATE:20260917T120000Z", "X-SERIES-FIELD:keep-series", "RECURRENCE-ID:20260916T120000Z", "SUMMARY:Moved exception "+tag, "X-EXCEPTION-FIELD:keep-exception", "DTSTART:20260916T150000Z")
			after := node.window(week, 7, "Europe/Zurich")
			if len(eventsWithTitle(after, "Renamed series "+tag)) != 3 || len(eventsWithTitle(after, "Moved exception "+tag)) != 1 {
				t.Fatalf("series projection after edit lost occurrences or exception")
			}
			// Series timing with an exception is refused before any write.
			timing := calendar.Edit{Title: "Renamed series " + tag, Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-09-14T15:00:00Z", Timezone: "UTC"}, End: calendar.CalendarTime{Kind: "date_time", Value: "2026-09-14T16:00:00Z", Timezone: "UTC"}}
			current := eventsWithTitle(after, "Renamed series "+tag)[0]
			if _, err := node.submit(calendar.Command{OperationID: "generic-edit-series-time", Connection: q.Connection, Generation: q.Generation, Event: calendar.EventID(current.ID), Revision: current.Revision, Scope: "series", Edit: &timing}); problemCategory(err) != clientapi.ProblemConflict {
				t.Fatalf("series timing edit with exceptions = %v, want conflict", err)
			}
			if puts := proxy.count("PUT", series); puts != 1 {
				t.Fatalf("refused series timing edit reached the server (%d PUTs)", puts)
			}

			// 3. ETag conflict at the server: an independent client wins the race
			// between the Node's re-read and its conditional PUT.
			latest := oneEvent(t, node.window(week, 7, "Europe/Zurich"), "Edited single "+tag)
			entered, release := make(chan struct{}, 1), make(chan struct{})
			proxy.inject("PUT", single, davFault{Entered: entered, Hold: release})
			raced := calendar.Edit{Title: "Node loses race " + tag, Location: "Room 3", Notes: "x"}
			done := make(chan struct {
				r calendar.Receipt
				e error
			}, 1)
			go func() {
				r, e := node.submit(calendar.Command{OperationID: "generic-edit-conflict", Connection: q.Connection, Generation: q.Generation, Event: calendar.EventID(latest.ID), Revision: latest.Revision, Scope: "series", Edit: &raced})
				done <- struct {
					r calendar.Receipt
					e error
				}{r, e}
			}()
			select {
			case <-entered:
			case <-time.After(20 * time.Second):
				t.Fatal("conditional PUT never reached the server")
			}
			independentDoc, independentTag := direct.get(single)
			independentDoc = strings.ReplaceAll(independentDoc, "\n", "\r\n")
			direct.replace(single, strings.Replace(independentDoc, "SUMMARY:Edited single "+tag, "SUMMARY:Independent winner "+tag, 1), independentTag)
			close(release)
			outcome := <-done
			if problemCategory(outcome.e) != clientapi.ProblemConflict || outcome.r.Calendar != "failed" || outcome.r.Code != "conflict" {
				t.Fatalf("lost ETag race = %+v, %v; want failed conflict", outcome.r, outcome.e)
			}
			var conflictStatus int
			for _, call := range proxy.snapshotCalls() {
				if call.Method == "PUT" && strings.Contains(call.Path, single) {
					conflictStatus = call.Status
					if call.IfMatch == "" {
						t.Fatal("edit PUT was not conditional")
					}
				}
			}
			if conflictStatus != 412 || proxy.count("PUT", single) != 2 {
				t.Fatalf("conflicting PUT status=%d count=%d, want one 412", conflictStatus, proxy.count("PUT", single))
			}
			winner, _ := direct.get(single)
			requireLines(t, profile.ID, winner, "SUMMARY:Independent winner "+tag, "X-VENDOR-FIELD;X-VENDOR-PARAM=keep:vendor value")
			if len(oneEvent(t, node.window(week, 7, "Europe/Zurich"), "Independent winner "+tag).ID) == 0 {
				t.Fatal("independent change not visible after refresh")
			}
			conflictReceipt, _ := node.receipt("generic-edit-conflict")
			if accepted, data, _ := sink.snapshot(); len(accepted) != 0 || data != 0 {
				t.Fatalf("edits without guests submitted %d SMTP messages", data)
			}
			writes := map[string]int{}
			for _, call := range proxy.writes() {
				writes[call.Method+" "+call.Path[strings.LastIndex(call.Path, "/")+1:]]++
			}
			evidence = append(evidence, editEvidence{Server: profile.ID, SingleReceipt: singleReceipt, SeriesReceipt: seriesReceipt, ConflictReceipt: conflictReceipt, ProviderWrites: writes, Preserved: []string{"CATEGORIES", "CLASS", "TRANSP", "URL;VALUE=URI", "X-VENDOR-FIELD;X-VENDOR-PARAM", "VALARM", "RRULE", "EXDATE", "RECURRENCE-ID exception with X-EXCEPTION-FIELD"}, Readback: map[string]string{"single": "SUMMARY/LOCATION/DESCRIPTION/DTSTART/DTEND edited, SEQUENCE 2->3", "series": "master SUMMARY edited, exception untouched", "conflict": "412; independent value retained"}})
		})
	}
	writeCalendarEvidence(t, "purelymail-compatible-edit", evidence)
}

const organizerRequestICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost Acceptance//Organizer//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:%[1]s@organizer.calendar.test\r\nDTSTAMP:20260902T080000Z\r\nDTSTART:%[2]s\r\nDTEND:%[3]s\r\nSUMMARY:%[4]s\r\nLOCATION:Organizer room\r\nSEQUENCE:4\r\nORGANIZER;CN=Organizer:mailto:%[5]s\r\nATTENDEE;PARTSTAT=ACCEPTED;ROLE=CHAIR:mailto:%[5]s\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:%[6]s\r\nATTENDEE;PARTSTAT=TENTATIVE:mailto:guest@external.calendar.test\r\nX-ORGANIZER-FIELD:keep-organizer\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func withoutMethod(ics string) string { return strings.Replace(ics, "METHOD:REQUEST\r\n", "", 1) }

type parsedReply struct {
	from, to, method string
	doc              string
}

func parseReplyMIME(t *testing.T, raw []byte) parsedReply {
	t.Helper()
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("submitted message is not RFC 5322: %v", err)
	}
	media, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || media != "text/calendar" {
		t.Fatalf("submitted content type %q", msg.Header.Get("Content-Type"))
	}
	body, _ := io.ReadAll(msg.Body)
	if strings.EqualFold(msg.Header.Get("Content-Transfer-Encoding"), "base64") {
		body, err = base64.StdEncoding.DecodeString(strings.NewReplacer("\r", "", "\n", "").Replace(string(body)))
		if err != nil {
			t.Fatal(err)
		}
	}
	if msg.Header.Get("Message-ID") == "" {
		t.Fatal("submitted REPLY has no Message-ID")
	}
	return parsedReply{from: msg.Header.Get("From"), to: msg.Header.Get("To"), method: params["method"], doc: unfoldICS(string(body))}
}

func countLines(doc, prefix string) int {
	n := 0
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), strings.ToUpper(prefix)) {
			n++
		}
	}
	return n
}

// Basic CalDAV (Purelymail profile): the attendee copy is written through
// CalDAV and exactly one iTIP REPLY is submitted through the mapped mailbox.
func TestCalendarAcceptanceBasicRSVPEachResponse(t *testing.T) {
	config := loadCalendarE2EConfig(t)
	type rsvpEvidence struct {
		Server   string             `json:"server"`
		Case     string             `json:"case"`
		Path     string             `json:"path"`
		Receipt  calendar.Receipt   `json:"receipt"`
		PUTs     int                `json:"providerPUTs"`
		Precond  string             `json:"precondition"`
		SMTP     int                `json:"smtpSubmissions"`
		Reply    map[string]string  `json:"reply"`
		Readback map[string]string  `json:"attendeeCopy"`
		Phases   []calendar.Receipt `json:"phases"`
	}
	evidence := []rsvpEvidence{}
	for _, profile := range config.Servers {
		if profile.Mode == "scheduling" {
			continue
		}
		t.Run(profile.ID, func(t *testing.T) {
			pki := newCalendarTestPKI(t)
			proxy := newDAVProxy(t, profile, pki)
			sink := newSMTPSink(t, pki)
			user := profile.user(t, "u3")
			node := newCalendarAcceptanceNode(t, sink, calendarNodeOptions{caldav: proxy.network(), identity: user.Email})
			direct := profile.direct(t, user)
			organizer := "organizer@external.calendar.test"
			tag := calendarRunTag(profile.ID)
			type rsvpCase struct {
				name, response, partstat, start, end string
				existing                             bool
			}
			cases := []rsvpCase{
				{name: "accept-existing-copy", response: "accepted", partstat: "ACCEPTED", start: "20260915T080000Z", end: "20260915T090000Z", existing: true},
				{name: "maybe-new-copy", response: "tentative", partstat: "TENTATIVE", start: "20260916T080000Z", end: "20260916T090000Z"},
				{name: "decline-new-copy", response: "declined", partstat: "DECLINED", start: "20260917T080000Z", end: "20260917T090000Z"},
			}
			for _, c := range cases {
				if c.existing {
					// The organizer's server-side invitation already reached this calendar.
					direct.put("rsvp-"+tag+".ics", withoutMethod(fmt.Sprintf(organizerRequestICS, "rsvp-"+c.name+"-"+tag, c.start, c.end, "RSVP "+c.name+" "+tag, organizer, user.Email)))
				}
			}
			connection := node.connectCalDAV(proxy, user, "rsvp-setup")
			node.window(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), 7, "UTC")
			smtpTotal := 0
			for _, c := range cases {
				uid := "rsvp-" + c.name + "-" + tag
				title := "RSVP " + c.name + " " + tag
				invitations := node.deliverInvitation("msg-"+uid, organizer, user.Email, fmt.Sprintf(organizerRequestICS, uid, c.start, c.end, title, organizer, user.Email))
				if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].Title != title || !strings.EqualFold(invitations[0].AttendeeAddress, user.Email) {
					t.Fatalf("%s invitation read = %+v", c.name, invitations)
				}
				inv := invitations[0]
				if c.existing != (inv.CalendarEventID != nil) {
					t.Fatalf("%s resolved calendar event = %v, want existing=%v", c.name, inv.CalendarEventID, c.existing)
				}
				putsBefore := len(proxy.writes())
				q := calendar.Command{OperationID: "rsvp-" + c.name, Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: participation(c.response)}
				admitted, err := node.submit(q)
				if err != nil || admitted.Owner != "email" || admitted.Calendar != "pending" || admitted.Delivery != "pending" {
					t.Fatalf("%s admission = %+v, %v", c.name, admitted, err)
				}
				phases := []calendar.Receipt{admitted}
				// A repeated click is the same durable intent, never a second effect.
				click := q
				click.OperationID = q.OperationID + "-again"
				if again, err := node.submit(click); err != nil || again != admitted {
					t.Fatalf("%s repeated click = %+v, %v", c.name, again, err)
				}
				if len(proxy.writes()) != putsBefore {
					t.Fatalf("%s admission performed a provider write", c.name)
				}
				if err := node.runWorker(time.Now()); err != nil {
					t.Fatalf("%s worker: %v", c.name, err)
				}
				final, ok := node.receipt(q.OperationID)
				phases = append(phases, final)
				if !ok || final.Calendar != "confirmed" || final.Delivery != "confirmed" || final.Code != "submission_accepted" {
					t.Fatalf("%s final receipt = %+v", c.name, final)
				}
				// Later process lifetimes find nothing to do.
				for i := 1; i <= 2; i++ {
					if err := node.runWorker(time.Now().Add(time.Duration(i) * time.Hour)); err != nil {
						t.Fatal(err)
					}
				}
				writes := proxy.writes()[putsBefore:]
				if len(writes) != 1 || writes[0].Method != "PUT" {
					t.Fatalf("%s provider writes = %d, want one PUT", c.name, len(writes))
				}
				precondition := "If-Match " + writes[0].IfMatch
				if c.existing {
					if writes[0].IfMatch == "" || writes[0].IfNoneMatch != "" {
						t.Fatalf("%s existing copy write was not conditioned on its ETag", c.name)
					}
				} else if writes[0].IfNoneMatch != "*" || writes[0].IfMatch != "" {
					t.Fatalf("%s new attendee copy was not create-if-absent", c.name)
				} else {
					precondition = "If-None-Match *"
				}
				accepted, dataSeen, _ := sink.snapshot()
				smtpTotal++
				if len(accepted) != smtpTotal || dataSeen != smtpTotal {
					t.Fatalf("%s SMTP submissions = %d (DATA %d), want %d", c.name, len(accepted), dataSeen, smtpTotal)
				}
				sent := accepted[smtpTotal-1]
				if !strings.EqualFold(sent.From, user.Email) || len(sent.To) != 1 || sent.To[0] != organizer {
					t.Fatalf("%s envelope from=%s to=%v", c.name, sent.From, sent.To)
				}
				reply := parseReplyMIME(t, sent.Data)
				requireLines(t, c.name+" REPLY", reply.doc, "METHOD:REPLY", "UID:"+uid+"@organizer.calendar.test", "SEQUENCE:4", "DTSTART:"+c.start)
				if reply.method != "REPLY" || countLines(reply.doc, "BEGIN:VEVENT") != 1 || countLines(reply.doc, "ATTENDEE") != 1 || countLines(reply.doc, "ORGANIZER") != 1 {
					t.Fatalf("%s REPLY is not a single-attendee iTIP reply:\n%s", c.name, reply.doc)
				}
				attendeeLine := ""
				for _, line := range strings.Split(reply.doc, "\n") {
					if strings.HasPrefix(line, "ATTENDEE") {
						attendeeLine = line
					}
				}
				if !strings.Contains(attendeeLine, "PARTSTAT="+c.partstat) || !strings.HasSuffix(strings.ToLower(strings.TrimSpace(attendeeLine)), "mailto:"+strings.ToLower(user.Email)) {
					t.Fatalf("%s REPLY attendee = %q", c.name, attendeeLine)
				}
				name := writes[0].Path[strings.LastIndex(writes[0].Path, "/")+1:]
				copyDoc, _ := direct.get(name)
				requireLines(t, c.name+" attendee copy", copyDoc, "SUMMARY:"+title, "SEQUENCE:4", "X-ORGANIZER-FIELD:keep-organizer", "ORGANIZER;CN=Organizer:mailto:"+organizer, "ATTENDEE;PARTSTAT=TENTATIVE:mailto:guest@external.calendar.test", "LOCATION:Organizer room")
				if !strings.Contains(copyDoc, "PARTSTAT="+c.partstat) || countLines(copyDoc, "METHOD") != 0 {
					t.Fatalf("%s attendee copy status:\n%s", c.name, copyDoc)
				}
				for _, line := range strings.Split(copyDoc, "\n") {
					if strings.HasPrefix(line, "ATTENDEE") && strings.Contains(strings.ToLower(line), strings.ToLower(user.Email)) && !strings.Contains(line, "PARTSTAT="+c.partstat) {
						t.Fatalf("%s attendee copy has stale self status %q", c.name, line)
					}
				}
				evidence = append(evidence, rsvpEvidence{Server: profile.ID, Case: c.name, Path: name, Receipt: final, PUTs: len(writes), Precond: precondition, SMTP: 1, Phases: phases,
					Reply:    map[string]string{"method": reply.method, "attendee": c.partstat, "sequence": "4", "vevents": "1", "attendees": "1"},
					Readback: map[string]string{"partstat": c.partstat, "sequence": "4", "organizerFields": "unchanged"}})
			}
			if accepted, data, _ := sink.snapshot(); len(accepted) != len(cases) || data != len(cases) {
				t.Fatalf("total SMTP submissions = %d, want %d", data, len(cases))
			}
		})
	}
	writeCalendarEvidence(t, "basic-rsvp-accept-maybe-decline", evidence)
}

// A CalDAV scheduling server owns delivery: the Node writes the attendee copy
// with scheduling preconditions and never opens SMTP.
func TestCalendarAcceptanceSchedulingRSVPZeroSMTP(t *testing.T) {
	profile := calendarServer(t, "scheduling")
	pki := newCalendarTestPKI(t)
	proxy := newDAVProxy(t, profile, pki)
	sink := newSMTPSink(t, pki)
	attendee := profile.user(t, "u4")
	organizer := profile.user(t, "organizer")
	node := newCalendarAcceptanceNode(t, sink, calendarNodeOptions{caldav: proxy.network(), identity: attendee.Email})
	organizerClient := profile.direct(t, organizer)
	attendeeClient := profile.direct(t, attendee)
	tag := calendarRunTag("sched")
	uid := "scheduling-" + tag
	title := "Scheduling RSVP " + tag
	request := fmt.Sprintf(organizerRequestICS, uid, "20260918T100000Z", "20260918T110000Z", title, organizer.Email, attendee.Email)
	organizerObject := "organizer-" + tag + ".ics"
	// The organizer schedules through the server; the server delivers the
	// invitation into the attendee's calendar (RFC 6638 implicit scheduling).
	organizerClient.put(organizerObject, withoutMethod(request))
	delivered := ""
	for _, href := range attendeeClient.list() {
		doc, _ := attendeeClient.get(href[strings.LastIndex(href, "/")+1:])
		if strings.Contains(doc, "UID:"+uid+"@organizer.calendar.test") {
			delivered = href[strings.LastIndex(href, "/")+1:]
		}
	}
	if delivered == "" {
		t.Fatal("scheduling server did not deliver the invitation to the attendee calendar")
	}
	deliveredDoc, deliveredETag := attendeeClient.get(delivered)
	// RFC 6638 Schedule-Tag is optional in practice: record what the server
	// exposes; the Node must mirror it exactly and always condition on the ETag.
	scheduleTag := attendeeClient.header(delivered, "Schedule-Tag")
	connection := node.connectCalDAV(proxy, attendee, "scheduling-setup")
	node.window(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), 7, "UTC")
	invitations := node.deliverInvitation("msg-"+uid, organizer.Email, attendee.Email, request)
	if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].CalendarEventID == nil {
		t.Fatalf("scheduling invitation read = %+v", invitations)
	}
	inv := invitations[0]
	writesBefore := len(proxy.writes())
	q := calendar.Command{OperationID: "scheduling-accept", Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: participation("accepted")}
	admitted, err := node.submit(q)
	if err != nil || admitted.Owner != "caldav_server" || admitted.Calendar != "pending" || admitted.Delivery != "not_needed" {
		t.Fatalf("scheduling admission = %+v, %v", admitted, err)
	}
	for i := 0; i < 3; i++ {
		if err := node.runWorker(time.Now().Add(time.Duration(i) * time.Hour)); err != nil {
			t.Fatalf("worker lifetime %d: %v", i, err)
		}
	}
	final, _ := node.receipt(q.OperationID)
	if final.Calendar != "confirmed" || final.Delivery != "not_needed" || final.Owner != "caldav_server" {
		t.Fatalf("scheduling receipt = %+v", final)
	}
	writes := proxy.writes()[writesBefore:]
	if len(writes) != 1 || writes[0].Method != "PUT" || !strings.HasSuffix(writes[0].Path, "/"+delivered) || writes[0].IfMatch != deliveredETag || writes[0].IfScheduleTagMatch != scheduleTag {
		t.Fatalf("scheduling write = %+v (delivered %s etag %s)", writes, delivered, deliveredETag)
	}
	if strings.Contains(string(writes[0].Body), "METHOD:") {
		t.Fatal("scheduling write carried an iTIP method instead of the attendee copy")
	}
	accepted, dataSeen, sessions := sink.snapshot()
	if len(accepted) != 0 || dataSeen != 0 || sessions != 0 {
		t.Fatalf("Plainpost SMTP used for server-scheduled response: accepted=%d data=%d sessions=%d", len(accepted), dataSeen, sessions)
	}
	// Server scheduling result observed by the organizer, independently.
	organizerDoc, _ := organizerClient.get(organizerObject)
	attendeeStatus := ""
	for _, line := range strings.Split(organizerDoc, "\n") {
		if strings.HasPrefix(line, "ATTENDEE") && strings.Contains(strings.ToLower(line), "mailto:"+strings.ToLower(attendee.Email)) {
			attendeeStatus = line
		}
	}
	if !strings.Contains(attendeeStatus, "PARTSTAT=ACCEPTED") {
		t.Fatalf("organizer copy does not show the server-delivered reply: %q\n%s", attendeeStatus, organizerDoc)
	}
	attendeeDoc, _ := attendeeClient.get(delivered)
	requireLines(t, "attendee copy", attendeeDoc, "SUMMARY:"+title, "SEQUENCE:4", "X-ORGANIZER-FIELD:keep-organizer", "ATTENDEE;PARTSTAT=TENTATIVE:mailto:guest@external.calendar.test")
	if !strings.Contains(attendeeDoc, "PARTSTAT=ACCEPTED") {
		t.Fatalf("attendee copy status:\n%s", attendeeDoc)
	}
	writeCalendarEvidence(t, "scheduling-rsvp-zero-smtp", map[string]any{
		"server": profile.ID, "implementation": profile.Implementation, "version": profile.Version, "image": profile.Image,
		"admitted": admitted, "final": final, "providerPUTs": len(writes), "ifMatchETag": writes[0].IfMatch != "", "serverScheduleTag": scheduleTag != "", "ifScheduleTagMatch": writes[0].IfScheduleTagMatch != "",
		"smtp":                      map[string]int{"sessions": sessions, "data": dataSeen, "accepted": len(accepted)},
		"organizerObservedPartstat": "ACCEPTED", "deliveredBeforeResponse": strings.Contains(deliveredDoc, "PARTSTAT=NEEDS-ACTION"),
	})
}

type basicInvitationFixture struct {
	profile    calendarServerProfile
	node       *calendarAcceptanceNode
	proxy      *davProxy
	sink       *smtpSink
	direct     davDirect
	user       calendarServerUser
	connection clientapi.CalendarConnection
	organizer  string
	tag        string
}

func newBasicInvitationFixture(t *testing.T, userName string) *basicInvitationFixture {
	t.Helper()
	profile := calendarServer(t, "basic")
	pki := newCalendarTestPKI(t)
	proxy := newDAVProxy(t, profile, pki)
	sink := newSMTPSink(t, pki)
	user := profile.user(t, userName)
	node := newCalendarAcceptanceNode(t, sink, calendarNodeOptions{caldav: proxy.network(), identity: user.Email})
	f := &basicInvitationFixture{profile: profile, node: node, proxy: proxy, sink: sink, direct: profile.direct(t, user), user: user, organizer: "organizer@external.calendar.test", tag: calendarRunTag(userName)}
	f.connection = node.connectCalDAV(proxy, user, "basic-setup-"+userName)
	node.window(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), 7, "UTC")
	return f
}

// invite delivers a fresh organizer REQUEST and returns the thread command for response.
func (f *basicInvitationFixture) invite(t *testing.T, name, response, start, end string) calendar.Command {
	t.Helper()
	uid := name + "-" + f.tag
	invitations := f.node.deliverInvitation("msg-"+uid, f.organizer, f.user.Email, fmt.Sprintf(organizerRequestICS, uid, start, end, "Invite "+uid, f.organizer, f.user.Email))
	if len(invitations) != 1 || invitations[0].State != "actionable" {
		t.Fatalf("%s invitation = %+v", name, invitations)
	}
	inv := invitations[0]
	return calendar.Command{OperationID: name + "-op", Connection: calendar.ConnectionID(f.connection.ID), Generation: f.connection.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: participation(response)}
}

func (f *basicInvitationFixture) putsFor(q calendar.Command) int {
	n := 0
	for _, call := range f.proxy.writes() {
		if call.Method == "PUT" && strings.Contains(unfoldICS(string(call.Body)), "UID:"+strings.TrimSuffix(q.OperationID, "-op")+"-"+f.tag+"@") {
			n++
		}
	}
	return n
}

// The calendar write succeeds while SMTP fails. The saved calendar step is
// never repeated; only a provably undispatched (retry-safe) mail phase retries.
func TestCalendarAcceptancePartialResponseRetriesOnlySafePhase(t *testing.T) {
	f := newBasicInvitationFixture(t, "u5")
	now := time.Now()

	// A. SMTP unavailable before any DATA: calendar saved, response pending.
	f.sink.setDown(true)
	transient := f.invite(t, "partial-transient", "accepted", "20260915T070000Z", "20260915T080000Z")
	admitted, err := f.node.submit(transient)
	if err != nil || admitted.Calendar != "pending" || admitted.Delivery != "pending" {
		t.Fatalf("admission = %+v, %v", admitted, err)
	}
	phases := []calendar.Receipt{admitted}
	_ = f.node.runWorker(now)
	saved, _ := f.node.receipt(transient.OperationID)
	phases = append(phases, saved)
	if saved.Calendar != "confirmed" || saved.Delivery != "pending" || saved.Code != "delivery_retry" || f.putsFor(transient) != 1 {
		t.Fatalf("calendar saved/response pending receipt = %+v puts=%d", saved, f.putsFor(transient))
	}
	_, data, sessions := f.sink.snapshot()
	if data != 0 || sessions == 0 {
		t.Fatalf("unavailable SMTP peer: data=%d sessions=%d", data, sessions)
	}
	// Restart while still down: the mail phase retries, the calendar step does not.
	_ = f.node.runWorker(now.Add(2 * time.Hour))
	still, _ := f.node.receipt(transient.OperationID)
	phases = append(phases, still)
	_, data, retriedSessions := f.sink.snapshot()
	if still.Calendar != "confirmed" || still.Delivery != "pending" || f.putsFor(transient) != 1 || data != 0 || retriedSessions <= sessions {
		t.Fatalf("restart while down = %+v puts=%d data=%d sessions=%d->%d", still, f.putsFor(transient), data, sessions, retriedSessions)
	}
	f.sink.setDown(false)
	if err := f.node.runWorker(now.Add(4 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	delivered, _ := f.node.receipt(transient.OperationID)
	phases = append(phases, delivered)
	accepted, data, _ := f.sink.snapshot()
	if delivered.Calendar != "confirmed" || delivered.Delivery != "confirmed" || f.putsFor(transient) != 1 || data != 1 || len(accepted) != 1 {
		t.Fatalf("recovered delivery = %+v puts=%d data=%d", delivered, f.putsFor(transient), data)
	}
	if reply := parseReplyMIME(t, accepted[0].Data); !strings.Contains(reply.doc, "PARTSTAT=ACCEPTED") {
		t.Fatal("recovered REPLY lost its participation")
	}

	// B. SMTP definitively rejects DATA: calendar saved, response failed, no retry.
	f.sink.setMode(smtpReject)
	rejected := f.invite(t, "partial-rejected", "declined", "20260916T070000Z", "20260916T080000Z")
	if _, err := f.node.submit(rejected); err != nil {
		t.Fatal(err)
	}
	_ = f.node.runWorker(now.Add(5 * time.Hour))
	failed, _ := f.node.receipt(rejected.OperationID)
	_, rejectedData, _ := f.sink.snapshot()
	if failed.Calendar != "confirmed" || failed.Delivery != "failed" || failed.Code != "delivery_rejected" || f.putsFor(rejected) != 1 || rejectedData != 2 {
		t.Fatalf("rejected delivery = %+v puts=%d data=%d", failed, f.putsFor(rejected), rejectedData)
	}
	f.sink.setMode(smtpAccept)
	for i := 1; i <= 3; i++ {
		_ = f.node.runWorker(now.Add(time.Duration(5+i*24) * time.Hour))
	}
	after, _ := f.node.receipt(rejected.OperationID)
	accepted, finalData, _ := f.sink.snapshot()
	if after != failed || f.putsFor(rejected) != 1 || finalData != 2 || len(accepted) != 1 {
		t.Fatalf("failed delivery was retried: %+v puts=%d data=%d", after, f.putsFor(rejected), finalData)
	}
	doc, _ := f.direct.get(f.proxy.lastPutName(t, "partial-rejected-"+f.tag))
	if !strings.Contains(doc, "PARTSTAT=DECLINED") {
		t.Fatal("saved calendar step was not retained after SMTP rejection")
	}
	writeCalendarEvidence(t, "partial-response", map[string]any{"server": f.profile.ID, "transientPhases": phases, "rejectedFinal": after, "providerPUTs": map[string]int{"transient": f.putsFor(transient), "rejected": f.putsFor(rejected)}, "smtpDATA": finalData, "smtpAccepted": len(accepted)})
}

// SMTP acceptance that cannot be proven is uncertain forever: restarts never
// resend, whether the acknowledgement was severed or the process died after it.
func TestCalendarAcceptanceLostSMTPAcknowledgementNeverResends(t *testing.T) {
	f := newBasicInvitationFixture(t, "u6")
	now := time.Now()

	// A. The peer received the full message and severed the connection.
	f.sink.setMode(smtpDropAfterData)
	severed := f.invite(t, "lost-ack-severed", "accepted", "20260915T063000Z", "20260915T073000Z")
	admitted, err := f.node.submit(severed)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.node.runWorker(now)
	uncertain, _ := f.node.receipt(severed.OperationID)
	if uncertain.Calendar != "confirmed" || uncertain.Delivery != "uncertain" || uncertain.Code != "acceptance_unknown" {
		t.Fatalf("severed acknowledgement receipt = %+v", uncertain)
	}
	f.sink.setMode(smtpAccept)
	for i := 1; i <= 4; i++ {
		_ = f.node.runWorker(now.Add(time.Duration(i) * 24 * time.Hour))
	}
	after, _ := f.node.receipt(severed.OperationID)
	_, data, sessions := f.sink.snapshot()
	if after != uncertain || data != 1 || sessions != 1 || f.putsFor(severed) != 1 {
		t.Fatalf("uncertain delivery resent: %+v data=%d sessions=%d puts=%d", after, data, sessions, f.putsFor(severed))
	}
	// An exact retry and a repeated click read the durable receipt only.
	if replay, err := f.node.submit(severed); err != nil || replay != after {
		t.Fatalf("exact replay = %+v, %v", replay, err)
	}
	click := severed
	click.OperationID = "lost-ack-severed-click"
	if again, err := f.node.submit(click); err != nil || again.OperationID != admitted.OperationID || again.Delivery != "uncertain" {
		t.Fatalf("repeated click = %+v, %v", again, err)
	}
	_ = f.node.runWorker(now.Add(10 * 24 * time.Hour))
	if _, data, sessions = f.sink.snapshot(); data != 1 || sessions != 1 {
		t.Fatalf("repeated click caused a send: data=%d sessions=%d", data, sessions)
	}

	// B. The peer accepted (250) but the process stopped before recording it.
	crashed := f.invite(t, "lost-ack-crash", "tentative", "20260916T063000Z", "20260916T073000Z")
	if _, err := f.node.submit(crashed); err != nil {
		t.Fatal(err)
	}
	worker := *f.node.runtime.Worker
	worker.Now = func() time.Time { return now.Add(11 * 24 * time.Hour) }
	worker.Checkpoint = func(at string) error {
		if at == "after_mail" {
			return fmt.Errorf("injected process loss after SMTP acceptance")
		}
		return nil
	}
	if err := worker.RunOnce(context.Background()); err == nil {
		t.Fatal("process loss was not injected")
	}
	inFlight, _ := f.node.receipt(crashed.OperationID)
	accepted, dataB, _ := f.sink.snapshot()
	if inFlight.Delivery != "in_flight" || dataB != 2 || len(accepted) != 1 {
		t.Fatalf("crash boundary = %+v data=%d accepted=%d", inFlight, dataB, len(accepted))
	}
	for i := 1; i <= 3; i++ {
		_ = f.node.runWorker(now.Add(time.Duration(12+i) * 24 * time.Hour))
	}
	recovered, _ := f.node.receipt(crashed.OperationID)
	accepted, dataB, _ = f.sink.snapshot()
	if recovered.Calendar != "confirmed" || recovered.Delivery != "uncertain" || recovered.Code != "acceptance_unknown" || dataB != 2 || len(accepted) != 1 || f.putsFor(crashed) != 1 {
		t.Fatalf("restart after unrecorded acceptance = %+v data=%d accepted=%d puts=%d", recovered, dataB, len(accepted), f.putsFor(crashed))
	}
	writeCalendarEvidence(t, "lost-smtp-ack", map[string]any{"server": f.profile.ID, "severed": after, "crashAfterAcceptance": map[string]any{"atCrash": inFlight, "afterRestarts": recovered}, "smtpDATA": dataB, "smtpSessions": sessions, "providerPUTs": map[string]int{"severed": f.putsFor(severed), "crash": f.putsFor(crashed)}})
}

// A CalDAV write whose acknowledgement is lost is reconciled by read-back and
// never written twice; mail follows exactly once.
func TestCalendarAcceptanceLostCalDAVAcknowledgementReconciles(t *testing.T) {
	f := newBasicInvitationFixture(t, "u7")
	now := time.Now()

	// A. The server applied the PUT; the proxy severed the response.
	dropped := f.invite(t, "lost-dav-drop", "accepted", "20260915T060000Z", "20260915T061500Z")
	if _, err := f.node.submit(dropped); err != nil {
		t.Fatal(err)
	}
	f.proxy.inject("PUT", "", davFault{DropResponse: true})
	_ = f.node.runWorker(now)
	first, _ := f.node.receipt(dropped.OperationID)
	for i := 1; i <= 3; i++ {
		_ = f.node.runWorker(now.Add(time.Duration(i) * time.Hour))
	}
	final, _ := f.node.receipt(dropped.OperationID)
	_, data, _ := f.sink.snapshot()
	droppedCalls := 0
	for _, call := range f.proxy.writes() {
		if call.Dropped {
			droppedCalls++
		}
	}
	if droppedCalls != 1 || f.putsFor(dropped) != 1 || final.Calendar != "confirmed" || final.Delivery != "confirmed" || data != 1 {
		t.Fatalf("lost CalDAV acknowledgement: first=%+v final=%+v dropped=%d puts=%d data=%d", first, final, droppedCalls, f.putsFor(dropped), data)
	}

	// B. The process stopped after the provider write, before recording it.
	crashed := f.invite(t, "lost-dav-crash", "declined", "20260916T060000Z", "20260916T061500Z")
	if _, err := f.node.submit(crashed); err != nil {
		t.Fatal(err)
	}
	worker := *f.node.runtime.Worker
	worker.Now = func() time.Time { return now.Add(5 * time.Hour) }
	worker.Checkpoint = func(at string) error {
		if at == "after_provider" {
			return fmt.Errorf("injected process loss after provider write")
		}
		return nil
	}
	if err := worker.RunOnce(context.Background()); err == nil {
		t.Fatal("process loss was not injected")
	}
	mid, _ := f.node.receipt(crashed.OperationID)
	if mid.Calendar != "in_flight" || f.putsFor(crashed) != 1 {
		t.Fatalf("crash boundary = %+v puts=%d", mid, f.putsFor(crashed))
	}
	// Before the lease expires nothing is claimed; afterwards only read-back.
	_ = f.node.runWorker(now.Add(5*time.Hour + time.Second))
	for i := 1; i <= 3; i++ {
		_ = f.node.runWorker(now.Add(time.Duration(6+i) * time.Hour))
	}
	recovered, _ := f.node.receipt(crashed.OperationID)
	accepted, data, _ := f.sink.snapshot()
	if recovered.Calendar != "confirmed" || recovered.Delivery != "confirmed" || f.putsFor(crashed) != 1 || data != 2 || len(accepted) != 2 {
		t.Fatalf("restart after unrecorded write = %+v puts=%d data=%d", recovered, f.putsFor(crashed), data)
	}
	writeCalendarEvidence(t, "lost-caldav-ack", map[string]any{"server": f.profile.ID, "droppedAck": map[string]any{"afterFirstLifetime": first, "final": final, "puts": 1, "droppedResponses": droppedCalls}, "crashAfterWrite": map[string]any{"atCrash": mid, "final": recovered, "puts": f.putsFor(crashed)}, "smtpDATA": data})
}

const berlinTimezone = "BEGIN:VTIMEZONE\r\nTZID:Europe/Berlin\r\nBEGIN:DAYLIGHT\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0200\r\nTZNAME:CEST\r\nDTSTART:19700329T020000\r\nRRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU\r\nEND:DAYLIGHT\r\nBEGIN:STANDARD\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nTZNAME:CET\r\nDTSTART:19701025T030000\r\nRRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"

const dstSeriesICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost Acceptance//Independent Client//EN\r\n" + berlinTimezone + "BEGIN:VEVENT\r\nUID:dst-%[1]s@acceptance.test\r\nDTSTAMP:20260901T080000Z\r\nDTSTART;TZID=Europe/Berlin:20261014T090000\r\nDTEND;TZID=Europe/Berlin:20261014T100000\r\nRRULE:FREQ=WEEKLY;COUNT=6\r\nSUMMARY:DST series %[1]s\r\nX-SERIES-FIELD:keep-series\r\nSEQUENCE:1\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:dst-%[1]s@acceptance.test\r\nRECURRENCE-ID;TZID=Europe/Berlin:20261021T090000\r\nDTSTAMP:20260901T080000Z\r\nDTSTART;TZID=Europe/Berlin:20261021T100000\r\nDTEND;TZID=Europe/Berlin:20261021T110000\r\nSUMMARY:DST existing exception %[1]s\r\nX-EXCEPTION-FIELD:keep-exception\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// Recurrence identity survives an occurrence edit after a DST transition, and a
// series edit changes only safe fields while retaining every exception.
func TestCalendarAcceptanceRecurrenceAcrossDST(t *testing.T) {
	profile := calendarServer(t, "basic")
	pki := newCalendarTestPKI(t)
	proxy := newDAVProxy(t, profile, pki)
	node := newCalendarAcceptanceNode(t, newSMTPSink(t, pki), calendarNodeOptions{caldav: proxy.network()})
	user := profile.user(t, "u8")
	direct := profile.direct(t, user)
	tag := calendarRunTag("dst")
	name := "dst-" + tag + ".ics"
	direct.put(name, fmt.Sprintf(dstSeriesICS, tag))
	connection := node.connectCalDAV(proxy, user, "dst-setup")
	berlin, _ := time.LoadLocation("Europe/Berlin")
	span := time.Date(2026, 10, 19, 0, 0, 0, 0, berlin)
	window := node.window(span, 14, "Europe/Berlin")
	series := eventsWithTitle(window, "DST series "+tag)
	exception := oneEvent(t, window, "DST existing exception "+tag)
	if len(series) != 1 || exception.Start.Value != "2026-10-21T10:00:00+02:00" {
		t.Fatalf("before edit: series=%+v exception=%+v", series, exception)
	}
	afterDST := series[0]
	// 09:00 wall time is preserved across the 25 October transition (+02:00 -> +01:00).
	if afterDST.Start.Value != "2026-10-28T09:00:00+01:00" || afterDST.End.Value != "2026-10-28T10:00:00+01:00" || afterDST.RecurrenceID == "" || !afterDST.CanEditOccurrence {
		t.Fatalf("occurrence after DST = %+v", afterDST)
	}
	originalRecurrence := afterDST.RecurrenceID

	// 1. Occurrence edit after DST: new time, original recurrence identity.
	moveEdit := calendar.Edit{Title: "DST occurrence moved " + tag, Location: "Room DST", Notes: afterDST.Notes, Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-28T11:00:00", Timezone: "Europe/Berlin"}, End: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-28T12:30:00", Timezone: "Europe/Berlin"}}
	q := calendar.Command{OperationID: "dst-occurrence", Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Event: calendar.EventID(afterDST.ID), Revision: afterDST.Revision, Scope: "occurrence", Edit: &moveEdit}
	moved, err := node.submit(q)
	if err != nil || moved.Calendar != "confirmed" || proxy.count("PUT", name) != 1 {
		t.Fatalf("occurrence edit = %+v, %v, puts=%d", moved, err, proxy.count("PUT", name))
	}
	doc, _ := direct.get(name)
	requireLines(t, "occurrence edit", doc,
		"RRULE:FREQ=WEEKLY;COUNT=6", "DTSTART;TZID=Europe/Berlin:20261014T090000", "X-SERIES-FIELD:keep-series", "SUMMARY:DST series "+tag,
		"RECURRENCE-ID;TZID=Europe/Berlin:20261021T090000", "X-EXCEPTION-FIELD:keep-exception", "SUMMARY:DST existing exception "+tag,
		"RECURRENCE-ID;TZID=Europe/Berlin:20261028T090000", "DTSTART;TZID=Europe/Berlin:20261028T110000", "DTEND;TZID=Europe/Berlin:20261028T123000", "SUMMARY:DST occurrence moved "+tag, "TZID:Europe/Berlin")
	if countLines(doc, "BEGIN:VEVENT") != 3 || countLines(doc, "RRULE:FREQ=WEEKLY") != 1 {
		t.Fatalf("occurrence edit changed component structure:\n%s", doc)
	}
	refreshed := node.window(span, 14, "Europe/Berlin")
	movedEvent := oneEvent(t, refreshed, "DST occurrence moved "+tag)
	if movedEvent.RecurrenceID != originalRecurrence || movedEvent.Start.Value != "2026-10-28T11:00:00+01:00" || movedEvent.End.Value != "2026-10-28T12:30:00+01:00" {
		t.Fatalf("moved occurrence = %+v (original recurrence %s)", movedEvent, originalRecurrence)
	}
	if kept := oneEvent(t, refreshed, "DST existing exception "+tag); kept.Start.Value != "2026-10-21T10:00:00+02:00" {
		t.Fatalf("existing exception moved: %+v", kept)
	}
	later := node.window(time.Date(2026, 11, 2, 0, 0, 0, 0, berlin), 14, "Europe/Berlin")
	if unaffected := eventsWithTitle(later, "DST series "+tag); len(unaffected) != 2 || unaffected[0].Start.Value[11:19] != "09:00:00" {
		t.Fatalf("later occurrences = %+v", unaffected)
	}

	// 2. Series edit of safe fields keeps both exceptions untouched.
	current := eventsWithTitle(later, "DST series "+tag)[0]
	rename := calendar.Edit{Title: "DST series renamed " + tag, Location: "Series room", Notes: "Series notes"}
	q2 := calendar.Command{OperationID: "dst-series", Connection: q.Connection, Generation: q.Generation, Event: calendar.EventID(current.ID), Revision: current.Revision, Scope: "series", Edit: &rename}
	renamed, err := node.submit(q2)
	if err != nil || renamed.Calendar != "confirmed" || proxy.count("PUT", name) != 2 {
		t.Fatalf("series edit = %+v, %v, puts=%d", renamed, err, proxy.count("PUT", name))
	}
	doc, _ = direct.get(name)
	requireLines(t, "series edit", doc, "SUMMARY:DST series renamed "+tag, "LOCATION:Series room", "RRULE:FREQ=WEEKLY;COUNT=6", "DTSTART;TZID=Europe/Berlin:20261014T090000",
		"SUMMARY:DST existing exception "+tag, "X-EXCEPTION-FIELD:keep-exception", "SUMMARY:DST occurrence moved "+tag, "DTSTART;TZID=Europe/Berlin:20261028T110000", "RECURRENCE-ID;TZID=Europe/Berlin:20261028T090000")
	final := node.window(span, 14, "Europe/Berlin")
	if len(eventsWithTitle(final, "DST occurrence moved "+tag)) != 1 || len(eventsWithTitle(final, "DST existing exception "+tag)) != 1 {
		t.Fatal("series edit lost an exception from the projection")
	}

	// 3. Series timing with exceptions is refused before any write.
	timing := calendar.Edit{Title: rename.Title, Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-14T08:00:00", Timezone: "Europe/Berlin"}, End: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-14T09:00:00", Timezone: "Europe/Berlin"}}
	latest := eventsWithTitle(node.window(time.Date(2026, 11, 2, 0, 0, 0, 0, berlin), 14, "Europe/Berlin"), "DST series renamed "+tag)
	if len(latest) == 0 {
		t.Fatal("renamed series not projected")
	}
	if _, err := node.submit(calendar.Command{OperationID: "dst-series-time", Connection: q.Connection, Generation: q.Generation, Event: calendar.EventID(latest[0].ID), Revision: latest[0].Revision, Scope: "series", Edit: &timing}); problemCategory(err) != clientapi.ProblemConflict || proxy.count("PUT", name) != 2 {
		t.Fatalf("unsafe series timing edit = %v puts=%d", err, proxy.count("PUT", name))
	}
	writeCalendarEvidence(t, "recurrence-dst", map[string]any{"server": profile.ID, "originalRecurrenceID": originalRecurrence, "occurrenceReceipt": moved, "seriesReceipt": renamed, "movedStart": movedEvent.Start, "providerPUTs": proxy.count("PUT", name), "unsafeSeriesTiming": "conflict before write"})
}

// A Google invitation whose event is absent from the API stays unresolved:
// no imported duplicate, no provider mutation, no mail and no success receipt.
func TestCalendarAcceptanceGoogleMissingInviteUnresolved(t *testing.T) {
	primary := "attendee@google.calendar.test"
	present := `{"id":"present-event","etag":"\"p1\"","iCalUID":"present@google.calendar.test","status":"confirmed","summary":"Present Google event","organizer":{"email":"attendee@google.calendar.test","self":true},"start":{"dateTime":"2026-09-15T10:00:00Z","timeZone":"UTC"},"end":{"dateTime":"2026-09-15T11:00:00Z","timeZone":"UTC"},"sequence":0,"updated":"2026-09-01T00:00:00Z"}`
	google := newGoogleFixture(t, primary, map[string]string{"present-event": present})
	pki := newCalendarTestPKI(t)
	sink := newSMTPSink(t, pki)
	node := newCalendarAcceptanceNode(t, sink, calendarNodeOptions{google: google.client(), identity: primary})
	ctx := context.Background()
	setup, err := node.service.ConfigureCalendar(ctx, node.principal, clientapi.CalendarConnectionCommand{OperationID: "google-setup", Kind: "google", Configuration: clientapi.CalendarConfiguration{Google: &clientapi.CalendarGoogleConfiguration{AuthorizationCode: "fixture-authorization-code", CodeVerifier: strings.Repeat("v", 64), ClientID: calendarFixtureOAuthID, RedirectURI: calendarFixtureRedirect}}})
	if _, exchanges := google.snapshot(); err != nil || setup.State != "confirmed" || setup.Connection.Delivery != "google" || !strings.EqualFold(setup.Connection.AttendeeAddress, primary) || exchanges != 1 {
		t.Fatalf("Google setup = %+v, %v (exchanges %d)", setup, err, exchanges)
	}
	week := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	before := node.window(week, 7, "UTC")
	if len(before.Events) != 1 || before.Events[0].Title != "Present Google event" {
		t.Fatalf("Google window = %+v", before.Events)
	}
	uid := "missing-" + calendarRunTag("google")
	title := "Missing Google invitation"
	request := fmt.Sprintf(organizerRequestICS, uid, "20260916T090000Z", "20260916T100000Z", title, "organizer@external.calendar.test", primary)
	invitations := node.deliverInvitation("msg-"+uid, "organizer@external.calendar.test", primary, request)
	if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].Title != title || invitations[0].CalendarEventID != nil {
		t.Fatalf("missing invitation read = %+v", invitations)
	}
	inv := invitations[0]
	callsBefore, _ := google.snapshot()
	q := calendar.Command{OperationID: "google-missing-accept", Connection: calendar.ConnectionID(setup.Connection.ID), Generation: setup.Connection.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: participation("accepted")}
	receipt, err := node.submit(q)
	if problemCategory(err) != clientapi.ProblemConflict || receipt != (calendar.Receipt{}) {
		t.Fatalf("response to absent Google event = %+v, %v; want conflict without receipt", receipt, err)
	}
	callsAfterSubmit, _ := google.snapshot()
	responseCalls := callsAfterSubmit[len(callsBefore):]
	for i := 0; i < 2; i++ {
		if err := node.runWorker(time.Now().Add(time.Duration(i) * time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	read, err := node.service.CalendarReceipts(ctx, node.principal, clientapi.CalendarOperationReadRequest{OperationIDs: []string{q.OperationID}})
	if err != nil || len(read.Receipts) != 0 || len(read.UnknownOperationIDs) != 1 || node.operationRows() != 0 {
		t.Fatalf("fabricated durable response: %+v, %v, rows=%d", read, err, node.operationRows())
	}
	after := node.window(week, 7, "UTC")
	if len(after.Events) != 1 || len(eventsWithTitle(after, title)) != 0 {
		t.Fatalf("absent invitation imported into the calendar: %+v", after.Events)
	}
	again := node.readInvitations("msg-" + uid)
	if len(again) != 1 || again[0].CalendarEventID != nil || again[0].State != inv.State {
		t.Fatalf("invitation state changed after refused response: %+v", again)
	}
	if len(responseCalls) != 0 {
		t.Fatalf("refused response still contacted Google: %v", responseCalls)
	}
	calls, exchanges := google.snapshot()
	mutations := 0
	for _, call := range calls {
		if !strings.HasPrefix(call, "GET ") && !strings.HasPrefix(call, "POST oauth2.googleapis.com/token") {
			mutations++
		}
	}
	_, data, sessions := sink.snapshot()
	if mutations != 0 || exchanges != 1 || data != 0 || sessions != 0 {
		t.Fatalf("missing invite side effects: provider mutations=%d exchanges=%d smtp data=%d sessions=%d", mutations, exchanges, data, sessions)
	}
	writeCalendarEvidence(t, "google-missing-invite", map[string]any{"invitationState": inv.State, "calendarEventID": nil, "responseProblem": "conflict", "operationRows": 0, "unknownOperationIDs": read.UnknownOperationIDs, "providerMutations": mutations, "providerCallsDuringResponse": responseCalls, "smtpSessions": sessions, "windowEvents": len(after.Events)})
}

const sharedUIDICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost Acceptance//Independent Client//EN\r\nBEGIN:VEVENT\r\nUID:shared-%[1]s@acceptance.test\r\nDTSTAMP:20260901T080000Z\r\nDTSTART:20260917T140000Z\r\nDTEND:20260917T150000Z\r\nSUMMARY:%[2]s\r\nORGANIZER:mailto:organizer@external.calendar.test\r\nX-OWNER:%[3]s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// The same iCalendar UID in two connections (and a second Plainpost account)
// never crosses reads, writes or identities, including while a load is in flight.
func TestCalendarAcceptanceEqualUIDAcrossConnectionsAndSwitch(t *testing.T) {
	profile := calendarServer(t, "basic")
	pki := newCalendarTestPKI(t)
	proxy := newDAVProxy(t, profile, pki)
	userA, userB := profile.user(t, "u9"), profile.user(t, "u10")
	directA, directB := profile.direct(t, userA), profile.direct(t, userB)
	tag := calendarRunTag("uid")
	name := "shared-" + tag + ".ics"
	titleA, titleB := "Connection A copy "+tag, "Connection B copy "+tag
	directA.put(name, fmt.Sprintf(sharedUIDICS, tag, titleA, "a"))
	directB.put(name, fmt.Sprintf(sharedUIDICS, tag, titleB, "b"))
	node := newCalendarAcceptanceNode(t, newSMTPSink(t, pki), calendarNodeOptions{caldav: proxy.network(), identity: userA.Email})
	connA := node.connectCalDAV(proxy, userA, "uid-setup-a")
	connB := node.connectCalDAV(proxy, userB, "uid-setup-b")
	week := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	result := node.window(week, 7, "UTC")
	eventA, eventB := oneEvent(t, result, titleA), oneEvent(t, result, titleB)
	if eventA.ID == eventB.ID || eventA.ConnectionID != connA.ID || eventB.ConnectionID != connB.ID || eventA.CalendarID == eventB.CalendarID {
		t.Fatalf("equal UID identities collided: A=%+v B=%+v", eventA, eventB)
	}
	ctx := context.Background()
	for _, want := range []clientapi.CalendarEvent{eventA, eventB} {
		got, err := node.service.CalendarEvent(ctx, node.principal, clientapi.CalendarEventRequest{EventID: want.ID})
		if err != nil || got.Event.Title != want.Title || got.Event.ConnectionID != want.ConnectionID {
			t.Fatalf("event read %s = %+v, %v", want.ID, got.Event, err)
		}
	}
	// A command pairing A's event with B's connection is refused before any write.
	cross := calendar.Edit{Title: "cross write", Location: "", Notes: ""}
	if _, err := node.submit(calendar.Command{OperationID: "uid-cross", Connection: calendar.ConnectionID(connB.ID), Generation: connB.Generation, Event: calendar.EventID(eventA.ID), Revision: eventA.Revision, Scope: "series", Edit: &cross}); problemCategory(err) != clientapi.ProblemConflict {
		t.Fatalf("cross-connection command = %v, want conflict", err)
	}
	if len(proxy.writes()) != 0 {
		t.Fatalf("cross-connection command reached the server: %d writes", len(proxy.writes()))
	}
	// An edit through A changes only A's provider object.
	editA := calendar.Edit{Title: "Connection A edited " + tag, Location: "A room", Notes: ""}
	if r, err := node.submit(calendar.Command{OperationID: "uid-edit-a", Connection: calendar.ConnectionID(connA.ID), Generation: connA.Generation, Event: calendar.EventID(eventA.ID), Revision: eventA.Revision, Scope: "series", Edit: &editA}); err != nil || r.Calendar != "confirmed" {
		t.Fatalf("edit A = %+v, %v", r, err)
	}
	writes := proxy.writes()
	if len(writes) != 1 || !strings.Contains(writes[0].Path, userA.Calendar) {
		t.Fatalf("edit A writes = %+v", writes)
	}
	docB, _ := directB.get(name)
	requireLines(t, "connection B object", docB, "SUMMARY:"+titleB, "X-OWNER:b")
	// An invitation for the shared UID addressed to A's identity resolves to A only.
	request := fmt.Sprintf(organizerRequestICS, "shared-"+tag, "20260917T140000Z", "20260917T150000Z", "Shared invitation", "organizer@external.calendar.test", userA.Email)
	request = strings.Replace(request, "UID:shared-"+tag+"@organizer.calendar.test", "UID:shared-"+tag+"@acceptance.test", 1)
	invitations := node.deliverInvitation("msg-shared-"+tag, "organizer@external.calendar.test", userA.Email, request)
	if len(invitations) != 1 || invitations[0].CalendarEventID == nil || *invitations[0].CalendarEventID != calendar.EventID(eventA.ID) {
		t.Fatalf("shared UID invitation did not resolve to connection A only: %+v (A=%s B=%s)", invitations, eventA.ID, eventB.ID)
	}

	// A second Plainpost account against the SAME repository and service. The
	// Node schema admits exactly one enrolled account (node_account_singleton),
	// so another account can only reach this Node as a foreign principal.
	foreign := node.principal
	foreign.AccountID, _ = identity.ParseAccountID(uuid.NewString())
	if _, err := node.service.CalendarEvent(ctx, foreign, clientapi.CalendarEventRequest{EventID: eventA.ID}); problemCategory(err) != clientapi.ProblemConflict {
		t.Fatalf("foreign account reading A's event = %v, want conflict (not found)", err)
	}
	if _, err := node.repo.CalendarEvent(ctx, foreign.AccountID, calendar.EventID(eventA.ID)); !errors.Is(err, calendar.ErrNotFound) {
		t.Fatalf("store read of A's event for the foreign account = %v, want ErrNotFound", err)
	}
	if got, err := node.service.CalendarEvent(ctx, node.principal, clientapi.CalendarEventRequest{EventID: eventA.ID}); err != nil || got.Event.ConnectionID != connA.ID {
		t.Fatalf("account A lost its own event: %+v, %v", got.Event, err)
	}
	foreignWindow, err := node.service.CalendarWindow(ctx, foreign, clientapi.CalendarWindowRequest{Window: calendar.Window{Start: week, End: week.AddDate(0, 0, 7), Timezone: "UTC"}})
	if err != nil || len(foreignWindow.Events) != 0 {
		t.Fatalf("foreign account window = %d events, %v; want an empty window", len(foreignWindow.Events), err)
	}
	if connections, err := node.service.CalendarConnections(ctx, foreign); err != nil || len(connections.Connections) != 0 {
		t.Fatalf("foreign account connections = %+v, %v", connections, err)
	}
	writesBefore := len(proxy.writes())
	stolen := calendar.Edit{Title: "foreign write", Location: "", Notes: ""}
	if _, err := node.service.SubmitCalendar(ctx, foreign, clientapi.CalendarCommandRequest{Command: calendar.Command{OperationID: "uid-foreign-write", Connection: calendar.ConnectionID(connA.ID), Generation: connA.Generation, Event: calendar.EventID(eventA.ID), Revision: eventA.Revision, Scope: "series", Edit: &stolen}}); problemCategory(err) != clientapi.ProblemConflict || len(proxy.writes()) != writesBefore {
		t.Fatalf("foreign command on A's connection = %v writes=%d", err, len(proxy.writes())-writesBefore)
	}
	if receipts, err := node.service.CalendarReceipts(ctx, foreign, clientapi.CalendarOperationReadRequest{OperationIDs: []string{"uid-edit-a"}}); err != nil || len(receipts.Receipts) != 0 || len(receipts.UnknownOperationIDs) != 1 {
		t.Fatalf("foreign account read A's receipt: %+v, %v", receipts, err)
	}
	if mine, _ := node.receipt("uid-edit-a"); mine.Calendar != "confirmed" {
		t.Fatalf("account A lost its receipt: %+v", mine)
	}
	// An account on its own Node (the switch target) connects the same server account.
	other := newCalendarAcceptanceNode(t, newSMTPSink(t, pki), calendarNodeOptions{caldav: proxy.network()})
	otherConn := other.connectCalDAV(proxy, userB, "uid-other-account")

	// Switch while loading. A's sync runs on a second runtime lifetime over the
	// same repository, so the disconnecting service's Coordinator.Stop cannot
	// cancel it: only the storage generation fence can stop its publication.
	loader := node.secondRuntimeService(t)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	proxy.inject("REPORT", userA.Calendar, davFault{Entered: entered, Hold: release})
	loading := make(chan clientapi.CalendarWindowResult, 1)
	go func() {
		result, _ := loader.CalendarWindow(ctx, node.principal, clientapi.CalendarWindowRequest{Window: calendar.Window{Start: week, End: week.AddDate(0, 0, 7), Timezone: "UTC"}, Refresh: true})
		loading <- result
	}()
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("connection A load never reached the server")
	}
	switched := other.window(week, 7, "UTC")
	if tagged := eventsTagged(switched, tag); len(tagged) != 1 || tagged[0].ConnectionID != otherConn.ID {
		t.Fatalf("switched account read during A's load = %+v", tagged)
	}
	before := node.connectionRows(connA.ID)
	if before["node_calendar_resources"] == 0 || before["node_calendar_events"] == 0 || before["node_calendar_sync_generations"] == 0 {
		t.Fatalf("connection A had no published rows before disconnect: %v", before)
	}
	if _, err := node.service.DisconnectCalendar(ctx, node.principal, clientapi.CalendarDisconnectCommand{OperationID: "uid-disconnect-a", ConnectionID: connA.ID, ExpectedGeneration: connA.Generation}); err != nil {
		t.Fatalf("disconnect during load: %v", err)
	}
	close(release)
	var late clientapi.CalendarWindowResult
	select {
	case late = <-loading:
	case <-time.After(30 * time.Second):
		t.Fatal("held load never finished")
	}
	heldStatus := 0
	for _, call := range proxy.snapshotCalls() {
		if call.Method == "REPORT" && strings.Contains(call.Path, userA.Calendar) {
			heldStatus = call.Status
		}
	}
	if heldStatus != 207 {
		t.Fatalf("held provider read did not complete after release (status %d)", heldStatus)
	}
	// Nothing for connection A was published after the generation bump.
	after := node.connectionRows(connA.ID)
	for table, count := range after {
		if count != 0 {
			t.Fatalf("late load published %d %s rows for disconnected connection A (all rows: %v)", count, table, after)
		}
	}
	if generation, enabled := node.connectionState(connA.ID); generation != connA.Generation+1 || enabled {
		t.Fatalf("connection A fence = generation %d enabled %v", generation, enabled)
	}
	if rowsB := node.connectionRows(connB.ID); rowsB["node_calendar_resources"] == 0 {
		t.Fatalf("row query is not meaningful: connection B has no resources %v", rowsB)
	}

	// Generation bump that keeps the calendar: a fresh connection C (never
	// synced) is reconfigured while its first, generation-1 load is suspended.
	// Its collection row is recreated under generation 2 and the completed
	// checkpoint is still empty, so the storage generation fence is the only
	// barrier against the late load's publication.
	connC := node.connectCalDAV(proxy, userA, "uid-setup-c")
	cRowsBefore := node.connectionRows(connC.ID)
	enteredC, releaseC := make(chan struct{}, 1), make(chan struct{})
	proxy.inject("REPORT", userA.Calendar, davFault{Entered: enteredC, Hold: releaseC})
	lateC := make(chan clientapi.CalendarWindowResult, 1)
	go func() {
		result, _ := loader.CalendarWindow(ctx, node.principal, clientapi.CalendarWindowRequest{Window: calendar.Window{Start: week, End: week.AddDate(0, 0, 7), Timezone: "UTC"}, Refresh: true})
		lateC <- result
	}()
	select {
	case <-enteredC:
	case <-time.After(20 * time.Second):
		t.Fatal("connection C load never reached the server")
	}
	email, box := userA.Email, node.mailboxID()
	reconfigured, err := node.service.ConfigureCalendar(ctx, node.principal, clientapi.CalendarConnectionCommand{OperationID: "uid-reconfigure-c", ConnectionID: &connC.ID, ExpectedGeneration: connC.Generation, Kind: "caldav",
		Configuration: clientapi.CalendarConfiguration{CalDAV: &clientapi.CalendarCalDAVConfiguration{Endpoint: proxy.endpoint(), Username: userA.Username, Password: userA.Password, ApprovedRedirectOrigins: []string{}}}, AttendeeAddress: &email, SendingMailboxID: &box})
	if err != nil || reconfigured.State != "confirmed" || reconfigured.Connection.Generation != connC.Generation+1 {
		t.Fatalf("reconfigure C during load = %+v, %v", reconfigured, err)
	}
	close(releaseC)
	select {
	case <-lateC:
	case <-time.After(30 * time.Second):
		t.Fatal("held connection C load never finished")
	}
	cStatus := 0
	for _, call := range proxy.snapshotCalls() {
		if call.Method == "REPORT" && strings.Contains(call.Path, userA.Calendar) {
			cStatus = call.Status
		}
	}
	cRowsAfter := node.connectionRows(connC.ID)
	if cStatus != 207 || cRowsAfter["node_calendar_collections"] != 1 {
		t.Fatalf("late generation-1 load for C: provider status %d, rows %v", cStatus, cRowsAfter)
	}
	for _, table := range []string{"node_calendar_resources", "node_calendar_events", "node_calendar_sync_generations", "node_calendar_sync_staging"} {
		if cRowsAfter[table] != 0 {
			t.Fatalf("late generation-1 load published %d %s rows into reconfigured connection C (before %v, after %v)", cRowsAfter[table], table, cRowsBefore, cRowsAfter)
		}
	}
	final := node.window(week, 7, "UTC")
	tagged := eventsTagged(final, tag)
	byConnection := map[string]int{}
	for _, e := range tagged {
		byConnection[e.ConnectionID]++
	}
	if len(tagged) != 2 || byConnection[connB.ID] != 1 || byConnection[connC.ID] != 1 || byConnection[connA.ID] != 0 {
		t.Fatalf("current-generation refresh after disconnect and reconfiguration = %+v", tagged)
	}
	if len(proxy.writes()) != 1 {
		t.Fatalf("switch/disconnect produced provider writes: %d", len(proxy.writes()))
	}
	docA, _ := directA.get(name)
	requireLines(t, "connection A object", docA, "SUMMARY:Connection A edited "+tag, "X-OWNER:a")
	writeCalendarEvidence(t, "accounts-equal-uid-switch", map[string]any{"server": profile.ID, "distinctEventIDs": eventA.ID != eventB.ID, "crossConnectionCommand": "conflict before write", "foreignPrincipalSameRepository": map[string]string{"eventRead": "conflict (store ErrNotFound)", "window": "0 events", "connections": "0", "command": "conflict, 0 writes", "receipt": "unknown"}, "providerWrites": len(proxy.writes()), "connectionARowsBeforeDisconnect": before, "connectionARowsAfterLateLoad": after, "heldProviderReadStatus": heldStatus, "lateLoadFailures": late.Failures, "reconfiguredConnectionCRows": map[string]any{"beforeLateLoad": cRowsBefore, "afterLateGeneration1Load": cRowsAfter, "heldProviderReadStatus": cStatus}})
}

func snapshotIDs(t *testing.T, page clientapi.SnapshotPage) []string {
	t.Helper()
	ids := []string{}
	for _, m := range page.Messages {
		ids = append(ids, fmt.Sprintf("%v", m.ID))
	}
	sort.Strings(ids)
	return ids
}

// Old Node (no calendar owner), new Node whose calendar runtime is not fully
// assembled, and new Node with calendar assembled but its provider down all
// serve ordinary mail identically; only the calendar capability differs.
func TestCalendarAcceptanceNodeCompatibility(t *testing.T) {
	ctx := context.Background()
	primary := "attendee@google.calendar.test"
	google := newGoogleFixture(t, primary, map[string]string{})
	pki := newCalendarTestPKI(t)
	sink := newSMTPSink(t, pki)
	enabled := newCalendarAcceptanceNode(t, sink, calendarNodeOptions{google: google.client()})
	enabled.commitMessage("compat-mail-1", "sender@mail.test", primary, "Ordinary mail")
	enabled.commitMessage("compat-mail-2", "sender@mail.test", primary, "Ordinary mail 2")
	unassembled := newCalendarAcceptanceNode(t, sink, calendarNodeOptions{google: google.client(), unassembled: true, schema: enabled.schema, account: enabled.principal.AccountID})
	oldNode, err := clientapi.NewRuntimeService(clientapi.RuntimeServiceDependencies{Repository: enabled.repo, SecretStore: enabled.secrets, Attachments: calendarNoAttachments{}, CurrentAuthority: currentauthorityFixture(), StrictReady: calendarAcceptanceReady{}})
	if err != nil {
		t.Fatal(err)
	}

	// Calendar capability probe per Node generation.
	if _, err := oldNode.CalendarCapabilities(ctx, enabled.principal); problemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("old Node calendar probe = %v, want unavailable (client shows update required)", err)
	}
	off, err := unassembled.service.CalendarCapabilities(ctx, unassembled.principal)
	if err != nil || off.Enabled || off.Version != 1 {
		t.Fatalf("unassembled capabilities = %+v, %v", off, err)
	}
	on, err := enabled.service.CalendarCapabilities(ctx, enabled.principal)
	if err != nil || !on.Enabled || on.Version != 1 {
		t.Fatalf("enabled capabilities = %+v, %v", on, err)
	}
	googleSetup := clientapi.CalendarConnectionCommand{OperationID: "compat-google", Kind: "google", Configuration: clientapi.CalendarConfiguration{Google: &clientapi.CalendarGoogleConfiguration{AuthorizationCode: "compat-code", CodeVerifier: strings.Repeat("c", 50), ClientID: calendarFixtureOAuthID, RedirectURI: calendarFixtureRedirect}}}
	if _, err := unassembled.service.ConfigureCalendar(ctx, unassembled.principal, googleSetup); problemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("unassembled Node admitted setup: %v", err)
	}
	if _, exchanges := google.snapshot(); exchanges != 0 {
		t.Fatal("unassembled Node exchanged a Google authorization code")
	}
	setup, err := enabled.service.ConfigureCalendar(ctx, enabled.principal, googleSetup)
	if err != nil || setup.State != "confirmed" {
		t.Fatalf("enabled setup = %+v, %v", setup, err)
	}

	// Calendar provider outage on the enabled Node.
	google.server.Close()
	week := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	window, err := enabled.service.CalendarWindow(ctx, enabled.principal, clientapi.CalendarWindowRequest{Window: calendar.Window{Start: week, End: week.AddDate(0, 0, 7), Timezone: "UTC"}, Refresh: true})
	if err != nil || window.Failures[setup.Connection.ID] == "" {
		t.Fatalf("provider outage window = %+v, %v; want a per-connection failure", window, err)
	}

	// Ordinary mail is identical across all three Node shapes.
	want := []string{"compat-mail-1", "compat-mail-2"}
	for name, service := range map[string]*clientapi.Service{"old": oldNode, "unassembled": unassembled.service, "enabled-provider-down": enabled.service} {
		page, err := service.Snapshot(ctx, enabled.principal, clientapi.SnapshotRequest{Limit: 50})
		if err != nil || strings.Join(snapshotIDs(t, page), ",") != strings.Join(want, ",") {
			t.Fatalf("%s Node mail snapshot = %v, %v", name, snapshotIDs(t, page), err)
		}
	}
	if _, data, sessions := sink.snapshot(); data != 0 || sessions != 0 {
		t.Fatal("compatibility probes submitted mail")
	}
	writeCalendarEvidence(t, "compatibility-old-new-node", map[string]any{"oldNodeCalendarProbe": "unavailable (update required)", "unassembledCapabilities": off, "enabledCapabilities": on, "unassembledSetup": "unavailable, zero code exchanges", "providerDownWindowFailure": window.Failures[setup.Connection.ID], "mailSnapshot": map[string]any{"old": want, "unassembled": want, "enabledProviderDown": want}})
}

func calendarPasswordSecret(t *testing.T, node *calendarAcceptanceNode, connection clientapi.CalendarConnection) error {
	t.Helper()
	ref, err := secrets.NewCalendarGenerationSecretRef(node.principal.AccountID, uuid.MustParse(connection.ID), connection.Generation, secrets.SecretKindCalendarPassword)
	if err != nil {
		t.Fatal(err)
	}
	_, err = node.secrets.Get(context.Background(), ref)
	return err
}

func dockerExec(t *testing.T, container string, stdin []byte, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("docker", append([]string{"exec", "-i", container}, args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker exec %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out
}

// Disconnect, erase, backup and restore act on durable pending and in-flight
// work: generation fences stop late effects, secrets follow lifecycle policy,
// and a restored Node reconciles instead of re-dispatching.
func TestCalendarAcceptanceLifecyclePendingWork(t *testing.T) {
	container := os.Getenv(calendarE2EPGContainer)
	if container == "" {
		if os.Getenv(calendarE2ERequireEnv) == "1" {
			t.Fatalf("%s is required for backup/restore with pending work", calendarE2EPGContainer)
		}
		t.Skip("task-owned PostgreSQL container is not configured")
	}
	ctx := context.Background()
	now := time.Now()
	evidence := map[string]any{}

	t.Run("disconnect-pending", func(t *testing.T) {
		f := newBasicInvitationFixture(t, "u4")
		q := f.invite(t, "life-pending", "accepted", "20260915T050000Z", "20260915T053000Z")
		admitted, err := f.node.submit(q)
		if err != nil || admitted.Calendar != "pending" {
			t.Fatalf("admission = %+v, %v", admitted, err)
		}
		if err := calendarPasswordSecret(t, f.node, f.connection); err != nil {
			t.Fatalf("credential missing before disconnect: %v", err)
		}
		writes := len(f.proxy.writes())
		if _, err := f.node.service.DisconnectCalendar(ctx, f.node.principal, clientapi.CalendarDisconnectCommand{OperationID: "life-disconnect", ConnectionID: f.connection.ID, ExpectedGeneration: f.connection.Generation}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			_ = f.node.runWorker(now.Add(time.Duration(i) * time.Hour))
		}
		_, known := f.node.receipt(q.OperationID)
		_, data, sessions := f.sink.snapshot()
		if len(f.proxy.writes()) != writes || data != 0 || sessions != 0 || known || f.node.operationRows() != 0 {
			t.Fatalf("disconnect let pending work escape: writes=%d data=%d sessions=%d receiptKnown=%v rows=%d", len(f.proxy.writes())-writes, data, sessions, known, f.node.operationRows())
		}
		if err := calendarPasswordSecret(t, f.node, f.connection); !errors.Is(err, secrets.ErrNotFound) {
			t.Fatalf("credential retained after disconnect: %v", err)
		}
		connections, err := f.node.service.CalendarConnections(ctx, f.node.principal)
		if err != nil || len(connections.Connections) != 0 {
			t.Fatalf("disconnected connection still listed: %+v, %v", connections, err)
		}
		// A late replay of the admitted command cannot re-admit work.
		if _, err := f.node.submit(q); err == nil {
			t.Fatal("replay after disconnect admitted work")
		}
		evidence["disconnectPending"] = map[string]any{"providerWrites": 0, "smtpSessions": 0, "operationRows": 0, "credential": "deleted", "replay": "refused"}
	})

	t.Run("disconnect-in-flight", func(t *testing.T) {
		f := newBasicInvitationFixture(t, "u5")
		q := f.invite(t, "life-inflight", "tentative", "20260916T050000Z", "20260916T053000Z")
		if _, err := f.node.submit(q); err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}, 1), make(chan struct{})
		f.proxy.inject("PUT", "", davFault{Entered: entered, Hold: release})
		done := make(chan error, 1)
		go func() { done <- f.node.runWorker(now) }()
		select {
		case <-entered:
		case <-time.After(20 * time.Second):
			t.Fatal("provider write never started")
		}
		inFlight, _ := f.node.receipt(q.OperationID)
		if inFlight.Calendar != "in_flight" {
			t.Fatalf("receipt during held write = %+v", inFlight)
		}
		if _, err := f.node.service.DisconnectCalendar(ctx, f.node.principal, clientapi.CalendarDisconnectCommand{OperationID: "life-disconnect-inflight", ConnectionID: f.connection.ID, ExpectedGeneration: f.connection.Generation}); err != nil {
			t.Fatal(err)
		}
		close(release)
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("worker never returned")
		}
		for i := 1; i <= 3; i++ {
			_ = f.node.runWorker(now.Add(time.Duration(i) * time.Hour))
		}
		_, data, sessions := f.sink.snapshot()
		// The write dispatched before the disconnect may have applied, so its
		// operation survives as a scrubbed receipt and dedupe identity (never
		// claimable again); nothing further reaches the provider or SMTP.
		if f.putsFor(q) != 1 || data != 0 || sessions != 0 || f.node.operationRows() != 1 || f.node.scrubbedOperationRows() != 1 {
			t.Fatalf("late effects after disconnect: puts=%d smtp data=%d sessions=%d rows=%d scrubbed=%d", f.putsFor(q), data, sessions, f.node.operationRows(), f.node.scrubbedOperationRows())
		}
		if _, err := f.node.submit(q); err == nil && f.putsFor(q) != 1 {
			t.Fatal("replay after disconnect dispatched again")
		}
		for i := 4; i <= 5; i++ {
			_ = f.node.runWorker(now.Add(time.Duration(i) * time.Hour))
		}
		if f.putsFor(q) != 1 {
			t.Fatalf("retained operation was dispatched again: puts=%d", f.putsFor(q))
		}
		evidence["disconnectInFlight"] = map[string]any{"heldReceipt": inFlight, "providerPUTs": 1, "smtpAfterFence": sessions, "operationRows": 1, "retained": "scrubbed receipt"}
	})

	t.Run("erase-pending", func(t *testing.T) {
		f := newBasicInvitationFixture(t, "u6")
		q := f.invite(t, "life-erase", "declined", "20260917T050000Z", "20260917T053000Z")
		if _, err := f.node.submit(q); err != nil {
			t.Fatal(err)
		}
		writes := len(f.proxy.writes())
		if _, err := f.node.repo.PurgeAccount(ctx, f.node.principal.AccountID); err != nil {
			t.Fatal(err)
		}
		if err := f.node.repo.PurgeSecretsAndRoot(ctx, f.node.principal.AccountID); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			_ = f.node.runWorker(now.Add(time.Duration(i) * time.Hour))
		}
		_, data, sessions := f.sink.snapshot()
		if len(f.proxy.writes()) != writes || data != 0 || sessions != 0 || f.node.operationRows() != 0 {
			t.Fatalf("erased account work escaped: writes=%d data=%d sessions=%d rows=%d", len(f.proxy.writes())-writes, data, sessions, f.node.operationRows())
		}
		if err := calendarPasswordSecret(t, f.node, f.connection); !errors.Is(err, secrets.ErrNotFound) {
			t.Fatalf("credential survived erase: %v", err)
		}
		evidence["erasePending"] = map[string]any{"providerWrites": 0, "smtpSessions": 0, "operationRows": 0, "credential": "deleted"}
	})

	t.Run("backup-restore", func(t *testing.T) {
		f := newBasicInvitationFixture(t, "u7")
		ambiguous := f.invite(t, "life-restore-inflight", "accepted", "20260918T050000Z", "20260918T053000Z")
		pending := f.invite(t, "life-restore-pending", "tentative", "20260918T060000Z", "20260918T063000Z")
		if _, err := f.node.submit(ambiguous); err != nil {
			t.Fatal(err)
		}
		// The source process stops right after the first provider write.
		worker := *f.node.runtime.Worker
		worker.Now = func() time.Time { return now }
		worker.Checkpoint = func(at string) error {
			if at == "after_provider" {
				return fmt.Errorf("injected process stop before backup")
			}
			return nil
		}
		if err := worker.RunOnce(ctx); err == nil {
			t.Fatal("process stop was not injected")
		}
		// A second command is admitted but never dispatched before the backup.
		if _, err := f.node.submit(pending); err != nil {
			t.Fatal(err)
		}
		sourceAmbiguous, _ := f.node.receipt(ambiguous.OperationID)
		sourcePending, _ := f.node.receipt(pending.OperationID)
		if sourceAmbiguous.Calendar != "in_flight" || f.putsFor(ambiguous) != 1 || sourcePending.Calendar != "pending" || f.putsFor(pending) != 0 {
			t.Fatalf("backup source state: %+v puts=%d / %+v puts=%d", sourceAmbiguous, f.putsFor(ambiguous), sourcePending, f.putsFor(pending))
		}
		database := fmt.Sprintf("calendar_restore_%d", time.Now().UnixNano())
		dump := dockerExec(t, container, nil, "pg_dump", "-U", "postgres", "-d", "calendar_e2e", "--format=custom", "--no-owner", "--schema="+f.node.schema)
		dockerExec(t, container, nil, "createdb", "-U", "postgres", database)
		t.Cleanup(func() {
			_ = exec.Command("docker", "exec", container, "dropdb", "-U", "postgres", "--force", "--if-exists", database).Run()
		})
		dockerExec(t, container, dump, "pg_restore", "-U", "postgres", "-d", database, "--no-owner", "--exit-on-error")
		restoredURL, err := url.Parse(f.node.databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		restoredURL.Path = "/" + database
		restored := newCalendarAcceptanceNode(t, f.sink, calendarNodeOptions{caldav: f.proxy.network(), identity: f.user.Email, schema: f.node.schema, account: f.node.principal.AccountID, dbURL: restoredURL.String()})
		// Receipts and credentials survive exactly; the source is retired.
		for _, pair := range [][2]calendar.Receipt{{sourceAmbiguous, mustReceipt(t, restored, ambiguous.OperationID)}, {sourcePending, mustReceipt(t, restored, pending.OperationID)}} {
			if pair[0] != pair[1] {
				t.Fatalf("restored receipt %+v differs from source %+v", pair[1], pair[0])
			}
		}
		if err := calendarPasswordSecret(t, restored, f.connection); err != nil {
			t.Fatalf("restored credential unreadable: %v", err)
		}
		for i := 0; i < 4; i++ {
			if err := restored.runWorker(now.Add(time.Duration(i+1) * time.Hour)); err != nil {
				t.Logf("restored worker lifetime %d: %v", i, err)
			}
		}
		finalAmbiguous := mustReceipt(t, restored, ambiguous.OperationID)
		finalPending := mustReceipt(t, restored, pending.OperationID)
		accepted, data, _ := f.sink.snapshot()
		if finalAmbiguous.Calendar != "confirmed" || finalAmbiguous.Delivery != "confirmed" || finalPending.Calendar != "confirmed" || finalPending.Delivery != "confirmed" {
			t.Fatalf("restored work = %+v / %+v", finalAmbiguous, finalPending)
		}
		if f.putsFor(ambiguous) != 1 || f.putsFor(pending) != 1 || data != 2 || len(accepted) != 2 {
			t.Fatalf("restore re-dispatched: puts in-flight=%d pending=%d smtp data=%d", f.putsFor(ambiguous), f.putsFor(pending), data)
		}
		evidence["backupRestore"] = map[string]any{"source": map[string]any{"inFlight": sourceAmbiguous, "pending": sourcePending}, "restoredFinal": map[string]any{"inFlight": finalAmbiguous, "pending": finalPending}, "providerPUTs": map[string]int{"inFlight": 1, "pending": 1}, "smtpDATA": data, "credential": "decrypted after restore"}
	})
	writeCalendarEvidence(t, "lifecycle-pending-work", evidence)
}

func mustReceipt(t *testing.T, node *calendarAcceptanceNode, id string) calendar.Receipt {
	t.Helper()
	r, ok := node.receipt(id)
	if !ok {
		t.Fatalf("receipt %s unknown", id)
	}
	return r
}

// The production delivery binding requires a mapped sending mailbox with a
// current session owner: without one, responses are refused or held as
// remap_required and SMTP is never opened.
func TestCalendarAcceptanceUnmappedMailboxRequiresRemap(t *testing.T) {
	ctx := context.Background()
	evidence := map[string]any{}

	t.Run("owner-absent-at-admission", func(t *testing.T) {
		f := newBasicInvitationFixture(t, "u1")
		q := f.invite(t, "remap-admission", "accepted", "20260915T040000Z", "20260915T043000Z")
		f.node.ownerOnline.Store(false)
		direct, err := f.node.runtime.Responses.SubmitResponse(calendar.WithTrustEpoch(ctx, calendarAcceptanceEpoch), f.node.principal.AccountID, q)
		if !errors.Is(err, calendar.ErrRemapRequired) || direct != (calendar.Receipt{}) {
			t.Fatalf("runtime admission without a session owner = %+v, %v; want ErrRemapRequired", direct, err)
		}
		if _, err := f.node.submit(q); problemCategory(err) != clientapi.ProblemConflict {
			t.Fatalf("native admission without a session owner = %v, want conflict", err)
		}
		_, data, sessions := f.sink.snapshot()
		if f.node.operationRows() != 0 || len(f.proxy.writes()) != 0 || data != 0 || sessions != 0 {
			t.Fatalf("unmapped admission left effects: rows=%d writes=%d smtp data=%d sessions=%d", f.node.operationRows(), len(f.proxy.writes()), data, sessions)
		}
		evidence["ownerAbsentAtAdmission"] = map[string]any{"runtimeError": "calendar_sending_mailbox_remap_required", "nativeProblem": "conflict", "operationRows": 0, "providerWrites": 0, "smtpSessions": 0}
	})

	t.Run("owner-removed-after-admission", func(t *testing.T) {
		f := newBasicInvitationFixture(t, "u2")
		q := f.invite(t, "remap-pending", "tentative", "20260916T040000Z", "20260916T043000Z")
		admitted, err := f.node.submit(q)
		if err != nil || admitted.Calendar != "pending" || admitted.Delivery != "pending" {
			t.Fatalf("admission = %+v, %v", admitted, err)
		}
		f.node.ownerOnline.Store(false)
		for i := 0; i < 3; i++ {
			_ = f.node.runWorker(time.Now().Add(time.Duration(i) * time.Hour))
		}
		held, _ := f.node.receipt(q.OperationID)
		_, data, sessions := f.sink.snapshot()
		if held.Calendar != "pending" || held.Delivery != "pending" || held.Code != "remap_required" || f.putsFor(q) != 0 || data != 0 || sessions != 0 {
			t.Fatalf("remap-required hold = %+v puts=%d smtp data=%d sessions=%d", held, f.putsFor(q), data, sessions)
		}
		f.node.ownerOnline.Store(true)
		for i := 3; i < 6; i++ {
			_ = f.node.runWorker(time.Now().Add(time.Duration(i) * time.Hour))
		}
		final, _ := f.node.receipt(q.OperationID)
		_, data, _ = f.sink.snapshot()
		if final.Calendar != "confirmed" || final.Delivery != "confirmed" || f.putsFor(q) != 1 || data != 1 {
			t.Fatalf("remapped delivery = %+v puts=%d data=%d", final, f.putsFor(q), data)
		}
		evidence["ownerRemovedAfterAdmission"] = map[string]any{"held": held, "providerPUTsWhileHeld": 0, "smtpSessionsWhileHeld": 0, "afterRemap": final}
	})

	t.Run("no-mailbox-assignment", func(t *testing.T) {
		profile := calendarServer(t, "basic")
		pki := newCalendarTestPKI(t)
		proxy := newDAVProxy(t, profile, pki)
		sink := newSMTPSink(t, pki)
		user := profile.user(t, "u3")
		node := newCalendarAcceptanceNode(t, sink, calendarNodeOptions{caldav: proxy.network()})
		connection := node.connectCalDAV(proxy, user, "unassigned-setup")
		uid := "unassigned-" + calendarRunTag("remap")
		invitations := node.deliverInvitation("msg-"+uid, "organizer@external.calendar.test", user.Email, fmt.Sprintf(organizerRequestICS, uid, "20260917T040000Z", "20260917T043000Z", "Unassigned "+uid, "organizer@external.calendar.test", user.Email))
		if len(invitations) != 1 || invitations[0].State == "actionable" || invitations[0].AttendeeAddress != "" {
			t.Fatalf("invitation without a mapped mailbox identity = %+v", invitations)
		}
		inv := invitations[0]
		q := calendar.Command{OperationID: "unassigned-accept", Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: participation("accepted")}
		if _, err := node.submit(q); problemCategory(err) != clientapi.ProblemConflict {
			t.Fatalf("response without a mailbox assignment = %v, want conflict", err)
		}
		_, data, sessions := sink.snapshot()
		if node.operationRows() != 0 || len(proxy.writes()) != 0 || data != 0 || sessions != 0 {
			t.Fatalf("unassigned response left effects: rows=%d writes=%d smtp sessions=%d", node.operationRows(), len(proxy.writes()), sessions)
		}
		evidence["noMailboxAssignment"] = map[string]any{"invitationState": inv.State, "nativeProblem": "conflict", "operationRows": 0, "smtpSessions": 0}
	})
	writeCalendarEvidence(t, "mailbox-remap-required", evidence)
}
