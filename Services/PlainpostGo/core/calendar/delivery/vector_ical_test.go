package delivery

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// calendar-ical-v1 (P7-v2), delivery-v1.json: the calendar mail this package freezes. PrepareInvite (a new event's
// METHOD:REQUEST to its guests), PrepareReply (the attendee copy and the iTIP REPLY), PrepareUpdate (an organizer
// update's REQUEST to the verified guests) and InspectResponse (a provider copy still answering an invitation),
// through calendarMIME: one RFC 6047 text/calendar entity with a folded To: and Subject:. The cases are the list
// below; their expect is captured with PLAINPOST_VECTOR_CAPTURE=1 (TestCaptureCalendarICalDelivery) unless a case is
// pending on Go, whose expect is the intended answer written here. The ical package's files have their readers in
// core/calendar/ical. Go only: Swift writes no calendar mail.

const deliveryFamily = "calendar-ical-v1"

// The Date header and a wall-clock DTSTAMP are written as these placeholders in an expect.
const (
	deliveryNowDate  = "Date: (now)"
	deliveryNowStamp = "DTSTAMP:(now)"
)

var deliveryErrorCode = regexp.MustCompile(`^[a-z0-9]+(_[a-z0-9]+)*$`)

func deliveryError(err error) string {
	switch {
	case errors.Is(err, calendar.ErrInvalid):
		return "invalid"
	case errors.Is(err, calendar.ErrConflict):
		return "conflict"
	case errors.Is(err, calendar.ErrNotFound):
		return "not_found"
	}
	return err.Error()
}

func deliveryBytes(lines []string) []byte { return []byte(strings.Join(lines, "\r\n") + "\r\n") }

// deliveryResource is a provider resource: CalDAV content lines, or Google's event JSON as text.
type deliveryResource struct {
	Kind     string   `json:"kind"`
	Calendar []string `json:"calendar,omitzero"`
	JSON     string   `json:"json,omitempty"`
	Deleted  bool     `json:"deleted,omitempty"`
}

func (r deliveryResource) resource() calendar.Resource {
	out := calendar.Resource{Kind: calendar.ProviderKind(r.Kind), Deleted: r.Deleted}
	if r.JSON != "" {
		out.Data = []byte(r.JSON)
	} else {
		out.Data = deliveryBytes(r.Calendar)
	}
	return out
}

// deliveryInvitation is the stored invitation a response answers.
type deliveryInvitation struct {
	UID          string `json:"uid"`
	Organizer    string `json:"organizer"`
	Attendee     string `json:"attendee"`
	RecurrenceID string `json:"recurrenceID"`
	Sequence     uint64 `json:"sequence"`
	// Payload is the invitation's iMIP calendar, when the reply should answer its revision.
	Payload []string `json:"payload,omitzero"`
}

func (v deliveryInvitation) invitation() calendar.Invitation {
	out := calendar.Invitation{UID: v.UID, Organizer: v.Organizer, AttendeeAddress: v.Attendee, RecurrenceID: v.RecurrenceID, Sequence: v.Sequence}
	if len(v.Payload) > 0 {
		out.Payload = deliveryBytes(v.Payload)
	}
	return out
}

type deliveryInput struct {
	// Op: "invite" (PrepareInvite of resource), "reply" (PrepareReply of resource to invitation with participation),
	// "update" (PrepareUpdate from resource to next) or "inspectResponse" (InspectResponse of resource and invitation).
	Op            string              `json:"op"`
	Resource      deliveryResource    `json:"resource"`
	Next          *deliveryResource   `json:"next,omitempty"`
	Invitation    *deliveryInvitation `json:"invitation,omitempty"`
	Participation string              `json:"participation,omitempty"`
}

// deliveryMIME is the frozen entity: header lines as written (folding kept, Date replaced), the transfer encoding,
// the body's base64 line lengths when it is base64, and the decoded body's lines (DTSTAMPs the inputs don't carry
// replaced).
type deliveryMIME struct {
	Headers      []string `json:"headers"`
	Encoding     string   `json:"encoding"`
	Base64Widths []int    `json:"base64Widths,omitzero"`
	Body         []string `json:"body"`
}

type deliveryExpect struct {
	Error string        `json:"error,omitempty"`
	OK    bool          `json:"ok,omitempty"`
	From  string        `json:"from,omitempty"`
	To    []string      `json:"to,omitzero"`
	MIME  *deliveryMIME `json:"mime,omitempty"`
	// Data is the prepared provider write: CalDAV content lines, or Google's JSON as text.
	Data     []string `json:"data,omitzero"`
	DataJSON string   `json:"dataJSON,omitempty"`
}

func splitLines(b []byte) []string {
	return strings.Split(strings.TrimSuffix(string(b), "\r\n"), "\r\n")
}

func stampLines(lines []string, known map[string]bool) []string {
	for i, line := range lines {
		if strings.HasPrefix(line, "DTSTAMP:") && !known[line] {
			lines[i] = deliveryNowStamp
		}
	}
	return lines
}

func parseDeliveryMIME(t testing.TB, raw []byte, known map[string]bool) *deliveryMIME {
	t.Helper()
	header, body, ok := bytes.Cut(raw, []byte("\r\n\r\n"))
	if !ok {
		t.Fatalf("no header end: %q", raw)
	}
	m := &deliveryMIME{Headers: splitLines(header), Encoding: "7bit"}
	for i, line := range m.Headers {
		if strings.HasPrefix(line, "Date: ") {
			m.Headers[i] = deliveryNowDate
		}
		if line == "Content-Transfer-Encoding: base64" {
			m.Encoding = "base64"
		}
	}
	if m.Encoding == "base64" {
		for _, line := range splitLines(body) {
			m.Base64Widths = append(m.Base64Widths, len(line))
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(body), "\r\n", ""))
		if err != nil {
			t.Fatal(err)
		}
		body = decoded
	}
	m.Body = stampLines(splitLines(body), known)
	return m
}

func runDelivery(t testing.TB, in deliveryInput) deliveryExpect {
	t.Helper()
	known := map[string]bool{}
	for _, lines := range [][]string{in.Resource.Calendar} {
		for _, l := range lines {
			known[l] = true
		}
	}
	if in.Next != nil {
		for _, l := range in.Next.Calendar {
			known[l] = true
		}
	}
	if in.Invitation != nil {
		for _, l := range in.Invitation.Payload {
			known[l] = true
		}
	}
	submission := func(m calendar.MailSubmission) deliveryExpect {
		return deliveryExpect{From: m.From, To: m.To, MIME: parseDeliveryMIME(t, m.MIME, known)}
	}
	switch in.Op {
	case "invite":
		m, err := PrepareInvite(in.Resource.resource())
		if err != nil {
			return deliveryExpect{Error: deliveryError(err)}
		}
		return submission(m)
	case "update":
		m, err := PrepareUpdate(in.Resource.resource(), in.Next.resource())
		if err != nil {
			return deliveryExpect{Error: deliveryError(err)}
		}
		return submission(m)
	case "reply":
		r, m, err := PrepareReply(in.Resource.resource(), in.Invitation.invitation(), calendar.Participation(in.Participation))
		if err != nil {
			return deliveryExpect{Error: deliveryError(err)}
		}
		var e deliveryExpect
		if len(m.MIME) > 0 {
			e = submission(m)
		}
		if r.Kind == "google" {
			e.DataJSON = string(r.Data)
		} else {
			e.Data = stampLines(splitLines(r.Data), known)
		}
		return e
	case "inspectResponse":
		if err := InspectResponse(in.Resource.resource(), in.Invitation.invitation()); err != nil {
			return deliveryExpect{Error: deliveryError(err)}
		}
		return deliveryExpect{OK: true}
	}
	t.Fatalf("unknown op %q", in.Op)
	return deliveryExpect{}
}

func deliveryJSON(t testing.TB, v any) string {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestVectorCalendarICalDelivery(t *testing.T) {
	contracttest.Run(t, deliveryFamily, "delivery-v1.json", func(t *testing.T, c contracttest.Case) {
		var in deliveryInput
		c.DecodeInput(t, &in)
		var want deliveryExpect
		c.DecodeExpect(t, &want)
		if got := runDelivery(t, in); deliveryJSON(t, got) != deliveryJSON(t, want) {
			t.Fatalf("%s\ngot  %s\nwant %s", c.Doc, deliveryJSON(t, got), deliveryJSON(t, want))
		}
	})
}

type deliveryCase struct {
	id, doc  string
	input    deliveryInput
	pending  map[string]string
	intended *deliveryExpect
}

type deliveryVectorCase struct {
	ID      string            `json:"id"`
	Doc     string            `json:"doc"`
	Input   any               `json:"input"`
	Expect  any               `json:"expect"`
	Pending map[string]string `json:"pending,omitempty"`
}

// TestCaptureCalendarICalDelivery rewrites delivery-v1.json with PLAINPOST_VECTOR_CAPTURE=1.
func TestCaptureCalendarICalDelivery(t *testing.T) {
	if os.Getenv("PLAINPOST_VECTOR_CAPTURE") != "1" {
		t.Skip("set PLAINPOST_VECTOR_CAPTURE=1 to rewrite the fixture")
	}
	var cases []deliveryVectorCase
	for _, c := range deliveryCases() {
		got := runDelivery(t, c.input)
		if got.Error != "" && !deliveryErrorCode.MatchString(got.Error) {
			t.Fatalf("%s: error %q is not a code", c.id, got.Error)
		}
		var expect any = got
		if c.pending == nil && c.intended != nil && deliveryJSON(t, got) != deliveryJSON(t, *c.intended) {
			t.Fatalf("%s: Go no longer gives the expect written in the case list\ngot  %s", c.id, deliveryJSON(t, got))
		}
		if c.pending != nil {
			if c.intended == nil {
				t.Fatalf("%s: a case pending on Go needs its intended expect", c.id)
			}
			expect = *c.intended
		}
		cases = append(cases, deliveryVectorCase{ID: c.id, Doc: c.doc, Input: c.input, Expect: expect, Pending: c.pending})
	}
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	doc := struct {
		Kind          string               `json:"kind"`
		SchemaVersion int                  `json:"schemaVersion"`
		Description   string               `json:"description"`
		Source        string               `json:"source"`
		Cases         []deliveryVectorCase `json:"cases"`
	}{deliveryFamily + ".vectors", 1, "Calendar mail (P7-v2): core/calendar/delivery's PrepareInvite, PrepareReply, PrepareUpdate and InspectResponse, and the RFC 6047 entity calendarMIME freezes (header lines with the Date replaced, the transfer encoding, base64 line widths and the decoded body's lines). expect is {from, to, mime} (with data or dataJSON, the prepared provider write, for a reply), {ok} or {error}. Captured from Go with PLAINPOST_VECTOR_CAPTURE=1 (TestCaptureCalendarICalDelivery, core/calendar/delivery/vector_ical_test.go); reader TestVectorCalendarICalDelivery. Go only: Swift writes no calendar mail. Calendars are content lines joined with CRLF; a wall-clock DTSTAMP is written DTSTAMP:(now).", "go", cases}
	path := filepath.Join(dir, deliveryFamily, "fixtures", "delivery-v1.json")
	if err := os.WriteFile(path, []byte(deliveryJSON(t, doc)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Case ids are unique in this file and against the ical package's files of the family.
func TestVectorCalendarICalDeliveryCaseLists(t *testing.T) {
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, file := range []string{"decode-v1.json", "invitations-v1.json", "reconcile-v1.json", "identity-v1.json", "documents-v1.json"} {
		raw, err := os.ReadFile(filepath.Join(dir, deliveryFamily, "fixtures", file))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Cases []struct {
				ID string `json:"id"`
			} `json:"cases"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		for _, c := range doc.Cases {
			seen[c.ID] = true
		}
	}
	for _, c := range deliveryCases() {
		if seen[c.id] {
			t.Fatalf("duplicate id %s", c.id)
		}
		seen[c.id] = true
	}
}

// ---- builders ----

func dcal(method string, parts ...[]string) []string {
	out := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Plainpost//iCal vectors//EN"}
	if method != "" {
		out = append(out, "METHOD:"+method)
	}
	for _, p := range parts {
		out = append(out, p...)
	}
	return append(out, "END:VCALENDAR")
}

func devent(props ...string) []string {
	return append(append([]string{"BEGIN:VEVENT"}, props...), "END:VEVENT")
}

func dname(line string) string {
	if i := strings.IndexAny(line, ";:"); i >= 0 {
		return line[:i]
	}
	return line
}

// dwith replaces the first line of each given property name, or appends the line.
func dwith(base []string, lines ...string) []string {
	out := append([]string(nil), base...)
	for _, line := range lines {
		replaced := false
		for i := range out {
			if dname(out[i]) == dname(line) {
				out[i], replaced = line, true
				break
			}
		}
		if !replaced {
			out = append(out, line)
		}
	}
	return out
}

func dwithout(base []string, names ...string) []string {
	var out []string
	for _, line := range base {
		keep := true
		for _, n := range names {
			keep = keep && dname(line) != n
		}
		if keep {
			out = append(out, line)
		}
	}
	return out
}

// created is a new event as BuildCreatedEvent stores it (UTC times keep it short): the organizer attends,
// accepted, and two guests need action.
var created = []string{
	"UID:0f1e2d3c4b5a4968@plainpost",
	"DTSTAMP:20260910T080000Z",
	"SEQUENCE:0",
	"STATUS:CONFIRMED",
	"SUMMARY:Planning",
	"DTSTART:20260914T070000Z",
	"DTEND:20260914T080000Z",
	"ORGANIZER:mailto:me@example.test",
	"ATTENDEE;PARTSTAT=ACCEPTED;ROLE=REQ-PARTICIPANT:mailto:me@example.test",
	"ATTENDEE;PARTSTAT=NEEDS-ACTION;ROLE=REQ-PARTICIPANT;RSVP=TRUE:mailto:b@example.test",
	"ATTENDEE;PARTSTAT=NEEDS-ACTION;ROLE=REQ-PARTICIPANT;RSVP=TRUE:mailto:a@example.test",
}

// copyOf is an attendee's stored copy of the host's meeting (SEQUENCE 4).
var copyOf = []string{
	"UID:meeting-1@example.test",
	"DTSTAMP:20260910T080000Z",
	"SEQUENCE:4",
	"DTSTART:20260914T070000Z",
	"DTEND:20260914T080000Z",
	"SUMMARY:Planning",
	"ORGANIZER;CN=Host:mailto:host@example.test",
	"ATTENDEE;CN=Host;PARTSTAT=ACCEPTED:mailto:host@example.test",
	"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:me@example.test",
	"ATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@example.test",
}

var copySeries = dwith(copyOf, "UID:series-1@example.test", "RRULE:FREQ=DAILY;COUNT=5")

func caldav(lines []string) deliveryResource {
	return deliveryResource{Kind: "caldav", Calendar: lines}
}

func meInvited(uid, rid string, sequence uint64) *deliveryInvitation {
	return &deliveryInvitation{UID: uid, Organizer: "host@example.test", Attendee: "me@example.test", RecurrenceID: rid, Sequence: sequence}
}

func deliveryCases() []deliveryCase {
	c := func(id, doc string, in deliveryInput) deliveryCase { return deliveryCase{id: id, doc: doc, input: in} }
	invite := func(lines []string) deliveryInput { return deliveryInput{Op: "invite", Resource: caldav(lines)} }
	update := func(old, next []string) deliveryInput {
		n := caldav(next)
		return deliveryInput{Op: "update", Resource: caldav(old), Next: &n}
	}
	reply := func(r deliveryResource, v *deliveryInvitation, p string) deliveryInput {
		return deliveryInput{Op: "reply", Resource: r, Invitation: v, Participation: p}
	}
	inspect := func(r deliveryResource, v *deliveryInvitation) deliveryInput {
		return deliveryInput{Op: "inspectResponse", Resource: r, Invitation: v}
	}
	manyGuests := dwithout(created, "ATTENDEE")
	manyGuests = append(manyGuests, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:me@example.test")
	for _, g := range []string{"alice.longname", "bob.longername", "carol.evenlongername", "dave", "erin.the.fifth.guest", "frank"} {
		manyGuests = append(manyGuests, "ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:"+g+"@example.test")
	}
	edited := dwith(copyOf, "SEQUENCE:5", "DTSTAMP:20260911T080000Z", "SUMMARY:Planning (moved)")
	occurrence := dwith(dwithout(copySeries, "RRULE"), "RECURRENCE-ID:20260916T070000Z", "DTSTART:20260916T090000Z", "DTEND:20260916T100000Z", "SEQUENCE:5", "DTSTAMP:20260911T080000Z")
	google := func(js string) deliveryResource { return deliveryResource{Kind: "google", JSON: js} }
	return []deliveryCase{
		// A new event's invitation.
		c("invite-request", "A new event's REQUEST goes from its organizer to its guests in order (the organizer left out); the subject names the title and the start; the stored object carries METHOD:REQUEST only in the mail.", invite(dcal("", devent(created...)))),
		c("invite-zoned-subject", "A zoned start is named in its own zone.", invite(dcal("", devent(dwith(created, "DTSTART;TZID=Europe/Berlin:20260914T090000", "DTEND;TZID=Europe/Berlin:20260914T100000")...)))),
		c("invite-all-day-subject", "An all-day start is named by its date.", invite(dcal("", devent(dwith(created, "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915")...)))),
		c("invite-non-ascii", "A non-ASCII title gives an RFC 2047 subject and a base64 body of 76-character lines.", invite(dcal("", devent(dwith(created, "SUMMARY:Réunion d'équipe — été 2026")...)))),
		c("invite-long-subject-folded", "A long ASCII subject is written as RFC 2047 words, one per line.", invite(dcal("", devent(dwith(created, "SUMMARY:Quarterly planning review with the whole product and engineering organisation")...)))),
		c("invite-subject-whitespace", "Runs of whitespace (escaped newlines, tabs) in the title collapse to one space in the subject.", invite(dcal("", devent(dwith(created, "SUMMARY:Plan\\n\\n  review\tnow")...)))),
		c("invite-to-folded", "A long To: list is folded within 78 octets per line.", invite(dcal("", devent(manyGuests...)))),
		c("invite-no-guests", "An event without guests sends no invitation.", invite(dcal("", devent(dwithout(created, "ATTENDEE")...)))),
		c("invite-organizer-only", "An organizer who is the only attendee sends no invitation.", invite(dcal("", devent(append(dwithout(created, "ATTENDEE"), "ATTENDEE:mailto:me@example.test")...)))),
		c("invite-no-organizer", "An event without an organizer sends no invitation.", invite(dcal("", devent(dwithout(created, "ORGANIZER")...)))),
		c("invite-two-events", "A new event is one component.", invite(dcal("", devent(created...), devent(dwith(created, "RECURRENCE-ID:20260915T070000Z")...)))),
		c("invite-vendor-component", "A vendor component in the event goes into the invitation unchanged.", invite(dcal("", devent(append(append([]string(nil), created...), "BEGIN:X-VENDOR-DATA", "X-KEY:value", "END:X-VENDOR-DATA")...)))),
		c("invite-parameter-escapes", "Parameter values with a quote or a newline (RFC 6868 ^' and ^n) are re-encoded in the invitation.", invite(dcal("", devent(dwith(created, "ORGANIZER;CN=Jo^'s^nTeam:mailto:me@example.test")...)))),
		c("invite-long-line-folded", "A content line over 75 octets is folded in the invitation body.", invite(dcal("", devent(dwith(created, "DESCRIPTION:"+strings.Repeat("Agenda item, ", 12))...)))),
		// The response.
		c("reply-caldav-accepted", "A CalDAV response writes the attendee copy (PARTSTAT set, RSVP removed, other attendees kept) and mails the REPLY to the organizer.", reply(caldav(dcal("", devent(copyOf...))), meInvited("meeting-1@example.test", "", 4), "accepted")),
		c("reply-caldav-occurrence", "A response to one occurrence materializes it in the copy and replies for it alone, with a base64 body for a non-ASCII title.", reply(caldav(dcal("", devent(dwith(copySeries, "SUMMARY:Réunion")...))), meInvited("series-1@example.test", "20260916T070000Z", 4), "declined")),
		c("reply-caldav-newer-invitation", "A response to a newer invitation replies with the invitation's SEQUENCE; the copy keeps its own.", reply(caldav(dcal("", devent(copyOf...))), &deliveryInvitation{UID: "meeting-1@example.test", Organizer: "host@example.test", Attendee: "me@example.test", Sequence: 6, Payload: dcal("REQUEST", devent(dwith(copyOf, "SEQUENCE:6", "DTSTAMP:20260912T080000Z")...))}, "tentative")),
		c("reply-caldav-missing-attendee", "A response for an address the copy doesn't list is refused.", reply(caldav(dcal("", devent(copyOf...))), &deliveryInvitation{UID: "meeting-1@example.test", Organizer: "host@example.test", Attendee: "nobody@example.test", Sequence: 4}, "accepted")),
		c("reply-google", "A Google response is a patch of this attendee's responseStatus with attendeesOmitted; no mail.", reply(google(`{"iCalUID":"meeting-1@example.test","status":"confirmed"}`), meInvited("meeting-1@example.test", "", 4), "declined")),
		// An organizer update.
		c("update-request", "A significant update with a higher SEQUENCE mails a REQUEST to the verified guests in their stored order.", update(dcal("", devent(copyOf...)), dcal("", devent(dwith(edited, "ORGANIZER;CN=Host:mailto:host@example.test")...)))),
		c("update-same-sequence", "An update without a SEQUENCE increment sends nothing.", update(dcal("", devent(copyOf...)), dcal("", devent(copyOf...)))),
		c("update-guest-added", "An update that changes the guest list isn't an ordinary update.", update(dcal("", devent(copyOf...)), dcal("", devent(append(append([]string(nil), edited...), "ATTENDEE:mailto:new@example.test")...)))),
		c("update-organizer-changed", "An update that replaces the organizer is refused.", update(dcal("", devent(copyOf...)), dcal("", devent(dwith(edited, "ORGANIZER:mailto:intruder@example.test")...)))),
		c("update-component-removed", "An update that loses a stored component is refused.", update(dcal("", devent(copySeries...), devent(dwith(occurrence, "SEQUENCE:4")...)), dcal("", devent(dwith(copySeries, "SEQUENCE:5")...)))),
		c("update-first-override", "An occurrence edit adding a first override, with the master's guests and a higher SEQUENCE, mails a REQUEST.", update(dcal("", devent(copySeries...)), dcal("", devent(copySeries...), devent(occurrence...)))),
		c("update-first-override-same-sequence", "A first override must bump its master's SEQUENCE.", update(dcal("", devent(copySeries...)), dcal("", devent(copySeries...), devent(dwith(occurrence, "SEQUENCE:4")...)))),
		c("update-quoted-common-name", "An update whose guest's common name holds a quote (^') or a newline (^n) still mails a valid REQUEST.", update(dcal("", devent(dwith(copyOf, "ATTENDEE;CN=Jo^'s^nTeam;PARTSTAT=ACCEPTED:mailto:host@example.test")...)), dcal("", devent(dwith(edited, "ATTENDEE;CN=Jo^'s^nTeam;PARTSTAT=ACCEPTED:mailto:host@example.test")...)))),
		// Does the provider copy still answer the invitation?
		c("inspect-answers", "The copy lists the attendee with the invitation's SEQUENCE.", inspect(caldav(dcal("", devent(copyOf...))), meInvited("meeting-1@example.test", "", 4))),
		c("inspect-newer-invitation", "A newer invitation than the copy may still answer.", inspect(caldav(dcal("", devent(copyOf...))), meInvited("meeting-1@example.test", "", 6))),
		c("inspect-newer-copy", "A copy with a newer SEQUENCE supersedes the invitation.", inspect(caldav(dcal("", devent(copyOf...))), meInvited("meeting-1@example.test", "", 3))),
		c("inspect-occurrence-on-master", "An occurrence without its own component is answered by the series master.", inspect(caldav(dcal("", devent(copySeries...))), meInvited("series-1@example.test", "20260916T070000Z", 4))),
		c("inspect-attendee-missing", "A copy that no longer lists the attendee doesn't answer.", inspect(caldav(dcal("", devent(copyOf...))), &deliveryInvitation{UID: "meeting-1@example.test", Organizer: "host@example.test", Attendee: "nobody@example.test", Sequence: 4})),
		c("inspect-organizer-differs", "Another organizer's event doesn't answer.", inspect(caldav(dcal("", devent(copyOf...))), &deliveryInvitation{UID: "meeting-1@example.test", Organizer: "other@example.test", Attendee: "me@example.test", Sequence: 4})),
		c("inspect-deleted", "A deleted copy doesn't answer.", inspect(deliveryResource{Kind: "caldav", Calendar: dcal("", devent(copyOf...)), Deleted: true}, meInvited("meeting-1@example.test", "", 4))),
		c("inspect-google-self", "A Google event answers when its self attendee is the invitation's attendee.", inspect(google(`{"iCalUID":"meeting-1@example.test","status":"confirmed","organizer":{"email":"Host@Example.Test"},"attendees":[{"email":"me@example.test","self":true}]}`), meInvited("meeting-1@example.test", "", 4))),
		c("inspect-google-cancelled", "A cancelled Google event doesn't answer.", inspect(google(`{"iCalUID":"meeting-1@example.test","status":"cancelled","organizer":{"email":"host@example.test"},"attendees":[{"email":"me@example.test","self":true}]}`), meInvited("meeting-1@example.test", "", 4))),
		c("inspect-google-not-self", "A Google event whose matching attendee isn't self doesn't answer.", inspect(google(`{"iCalUID":"meeting-1@example.test","status":"confirmed","organizer":{"email":"host@example.test"},"attendees":[{"email":"me@example.test"}]}`), meInvited("meeting-1@example.test", "", 4))),
	}
}
