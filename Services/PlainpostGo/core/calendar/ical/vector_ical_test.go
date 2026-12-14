package calendarical

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// calendar-ical-v1 (P7-v2) pins the iCalendar and iTIP identity and edit paths of this package: Decode and the
// preserving encoder (decode-v1.json), the invitation projection and its display details (invitations-v1.json),
// ReconcileInvitation for iMIP REQUEST/CANCEL/REPLY/REFRESH (reconcile-v1.json), identity derivation
// (identity-v1.json) and the reply, attendee-copy, edit and create documents (documents-v1.json). The delivery
// package's file (delivery-v1.json, calendar MIME) has its reader there. The cases are the lists below; their expect
// is captured from this package with PLAINPOST_VECTOR_CAPTURE=1 (TestCaptureCalendarICal) unless a case is pending on
// Go, whose expect is the intended answer written here. Go only: Swift parses and writes no iCalendar.

const icalFamily = "calendar-ical-v1"

// A wall-clock DTSTAMP (Reply, ApplyEdit) is written as this placeholder in an expect.
const icalNowStamp = "DTSTAMP:(now)"

// An emitted calendar of more than this many lines is pinned by its line count, head and SHA-256.
const icalTextLimit = 160

const (
	icalZoneLimit = 24
	icalZoneHead  = 14
)

var icalErrorCodePattern = regexp.MustCompile(`^[a-z0-9]+(_[a-z0-9]+)*$`)

// icalErrorCode names a refusal: the calendar sentinels by a short code, everything else by its own snake_case text.
func icalErrorCode(err error) string {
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

func icalBytes(lines []string) []byte {
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

// icalText is an emitted calendar's physical lines (CRLF removed, folding kept), or {count, head, sha256} above
// icalTextLimit lines (the digest is over the lines joined with CRLF and a final CRLF). A VTIMEZONE of more than
// icalZoneLimit lines (one derived from the IANA database spans twelve years of transitions) is written as its
// first icalZoneHead lines, one "(… N more lines, sha256 <hex>)" line over the whole block, and END:VTIMEZONE.
type icalText struct {
	Lines  []string `json:"lines,omitzero"`
	Count  int      `json:"count,omitempty"`
	Head   []string `json:"head,omitzero"`
	SHA256 string   `json:"sha256,omitempty"`
}

// emitted splits output into lines, writing a DTSTAMP the input doesn't carry as icalNowStamp.
func emitted(out []byte, inputs ...[]string) *icalText {
	known := map[string]bool{}
	for _, in := range inputs {
		for _, line := range in {
			known[line] = true
		}
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\r\n"), "\r\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "DTSTAMP:") && !known[line] {
			lines[i] = icalNowStamp
		}
	}
	lines = collapseZones(lines)
	if len(lines) <= icalTextLimit {
		return &icalText{Lines: lines}
	}
	sum := sha256.Sum256(icalBytes(lines))
	return &icalText{Count: len(lines), Head: lines[:12], SHA256: hex.EncodeToString(sum[:])}
}

func collapseZones(lines []string) []string {
	var out []string
	for i := 0; i < len(lines); i++ {
		if lines[i] != "BEGIN:VTIMEZONE" {
			out = append(out, lines[i])
			continue
		}
		end := i
		for end < len(lines) && lines[end] != "END:VTIMEZONE" {
			end++
		}
		if end == len(lines) || end-i+1 <= icalZoneLimit {
			out = append(out, lines[i])
			continue
		}
		block := lines[i : end+1]
		sum := sha256.Sum256(icalBytes(block))
		out = append(out, block[:icalZoneHead]...)
		out = append(out, fmt.Sprintf("(… %d more lines, sha256 %s)", len(block)-icalZoneHead-1, hex.EncodeToString(sum[:])), "END:VTIMEZONE")
		i = end
	}
	return out
}

// ---- decode-v1.json ----

// icalGenerated is content too large to write out: inserted before the input's last line.
type icalGenerated struct {
	// Kind: "line" (one X-PAD line of length bytes), "foldedLine" (the same, folded every 70 bytes), "lines" (count
	// X-PAD lines of length bytes), "nest" (count nested X-NEST components), "components" (count sibling X-C
	// components).
	Kind   string `json:"kind"`
	Count  int    `json:"count"`
	Length int    `json:"length"`
}

func (g icalGenerated) lines() []string {
	pad := func(n int) string { return "X-PAD:" + strings.Repeat("a", n-len("X-PAD:")) }
	var out []string
	switch g.Kind {
	case "line":
		out = append(out, pad(g.Length))
	case "foldedLine":
		line := pad(g.Length)
		out = append(out, line[:70])
		for line = line[70:]; len(line) > 0; {
			n := min(69, len(line))
			out = append(out, " "+line[:n])
			line = line[n:]
		}
	case "lines":
		for range g.Count {
			out = append(out, pad(g.Length))
		}
	case "nest":
		for range g.Count {
			out = append(out, "BEGIN:X-NEST")
		}
		for range g.Count {
			out = append(out, "END:X-NEST")
		}
	case "components":
		for range g.Count {
			out = append(out, "BEGIN:X-C", "X-N:1", "END:X-C")
		}
	default:
		panic("unknown generated kind " + g.Kind)
	}
	return out
}

type decodeInput struct {
	// Calendar is the resource's lines (joined with CRLF and a final CRLF); Raw replaces it with exact text.
	Calendar  []string       `json:"calendar,omitzero"`
	Raw       *string        `json:"raw,omitempty"`
	Generated *icalGenerated `json:"generated,omitempty"`
	// Values names properties whose text values (unescaped, in document order) the expect lists.
	Values []string `json:"values,omitzero"`
}

type decodeExpect struct {
	Error   string              `json:"error,omitempty"`
	UID     *string             `json:"uid,omitempty"`
	Encoded *icalText           `json:"encoded,omitempty"`
	Values  map[string][]string `json:"values,omitzero"`
}

func runDecode(t testing.TB, in decodeInput) decodeExpect {
	t.Helper()
	var raw []byte
	if in.Raw != nil {
		raw = []byte(*in.Raw)
		in.Calendar = strings.Split(strings.ReplaceAll(*in.Raw, "\r", ""), "\n")
	} else {
		lines := in.Calendar
		if in.Generated != nil {
			lines = append(append(append([]string(nil), lines[:len(lines)-1]...), in.Generated.lines()...), lines[len(lines)-1])
		}
		raw = icalBytes(lines)
	}
	doc, err := Decode(raw)
	if err != nil {
		return decodeExpect{Error: icalErrorCode(err)}
	}
	out, err := encode(doc.Calendar)
	if err != nil {
		return decodeExpect{Error: "encode_" + icalErrorCode(err)}
	}
	uid := UID(doc)
	e := decodeExpect{UID: &uid, Encoded: emitted(out, in.Calendar)}
	for _, name := range in.Values {
		if e.Values == nil {
			e.Values = map[string][]string{}
		}
		e.Values[name] = append([]string{}, Values(doc, name)...)
	}
	return e
}

// ---- invitations-v1.json ----

type icalSelector struct {
	UID          string `json:"uid"`
	Organizer    string `json:"organizer"`
	RecurrenceID string `json:"recurrenceID"`
}

type invitationsInput struct {
	// Op: "parse" (ParseInvitations) or "details" (InvitationDetails of the selected invitation).
	Op       string        `json:"op"`
	Calendar []string      `json:"calendar"`
	Select   *icalSelector `json:"select,omitempty"`
}

type invitationRow struct {
	UID          string   `json:"uid"`
	Organizer    string   `json:"organizer"`
	Method       string   `json:"method"`
	Stamp        string   `json:"stamp"`
	Sequence     uint64   `json:"sequence"`
	RecurrenceID string   `json:"recurrenceID"`
	Attendees    []string `json:"attendees"`
	Revision     string   `json:"revision"`
}

type invitationDetailsOut struct {
	Title      string                 `json:"title"`
	Location   string                 `json:"location"`
	Start      *calendar.CalendarTime `json:"start,omitempty"`
	End        *calendar.CalendarTime `json:"end,omitempty"`
	MeetingURL *string                `json:"meetingURL,omitempty"`
}

type invitationsExpect struct {
	Error       string                `json:"error,omitempty"`
	Invitations []invitationRow       `json:"invitations,omitzero"`
	Details     *invitationDetailsOut `json:"details,omitempty"`
}

func runInvitations(t testing.TB, in invitationsInput) invitationsExpect {
	t.Helper()
	raw := icalBytes(in.Calendar)
	switch in.Op {
	case "parse":
		rows, err := ParseInvitations(raw)
		if err != nil {
			return invitationsExpect{Error: icalErrorCode(err)}
		}
		out := []invitationRow{}
		for _, v := range rows {
			out = append(out, invitationRow{UID: v.UID, Organizer: v.Organizer, Method: v.Method, Stamp: v.Stamp, Sequence: v.Sequence, RecurrenceID: v.RecurrenceID, Attendees: append([]string{}, v.Attendees...), Revision: v.Revision})
		}
		return invitationsExpect{Invitations: out}
	case "details":
		d, err := InvitationDetails(calendar.Invitation{UID: in.Select.UID, Organizer: in.Select.Organizer, RecurrenceID: in.Select.RecurrenceID, Payload: raw})
		if err != nil {
			return invitationsExpect{Error: icalErrorCode(err)}
		}
		return invitationsExpect{Details: &invitationDetailsOut{Title: d.Title, Location: d.Location, Start: d.Start, End: d.End, MeetingURL: d.MeetingURL}}
	}
	t.Fatalf("unknown op %q", in.Op)
	return invitationsExpect{}
}

// ---- reconcile-v1.json ----

type reconcileInput struct {
	// Resource is the stored attendee (or organizer) copy; Invitation the iMIP payload, whose selected row (with
	// AttendeeAddress set to Attendee) is the invitation reconciled.
	Resource   []string     `json:"resource"`
	Invitation []string     `json:"invitation"`
	Select     icalSelector `json:"select"`
	Attendee   string       `json:"attendee"`
}

type reconcileExpect struct {
	Error    string    `json:"error,omitempty"`
	Calendar *icalText `json:"calendar,omitempty"`
}

// selectInvitation is the payload's row matching the selector, with AttendeeAddress set.
func selectInvitation(payload []string, s icalSelector, attendee string) (calendar.Invitation, error) {
	rows, err := ParseInvitations(icalBytes(payload))
	if err != nil {
		return calendar.Invitation{}, err
	}
	for _, v := range rows {
		if v.UID == s.UID && v.Organizer == s.Organizer && v.RecurrenceID == s.RecurrenceID {
			v.AttendeeAddress = attendee
			return v, nil
		}
	}
	return calendar.Invitation{}, fmt.Errorf("selector %+v matches no invitation row", s)
}

func runReconcile(t testing.TB, in reconcileInput) reconcileExpect {
	t.Helper()
	v, err := selectInvitation(in.Invitation, in.Select, in.Attendee)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ReconcileInvitation(calendar.Resource{Data: icalBytes(in.Resource)}, v)
	if err != nil {
		return reconcileExpect{Error: icalErrorCode(err)}
	}
	return reconcileExpect{Calendar: emitted(out, in.Resource, in.Invitation)}
}

// ---- identity-v1.json ----

type identityInput struct {
	// Op: "resourceIdentities", "occurrenceRecurrenceID" (calendar, uid, key), "recurrenceKey" (rid),
	// "createIdentity" (account, operationID) or "sameWrittenIntent" (written, current, attendee, response).
	Op          string   `json:"op"`
	Calendar    []string `json:"calendar,omitzero"`
	UID         string   `json:"uid,omitempty"`
	Key         string   `json:"key,omitempty"`
	RID         *string  `json:"rid,omitempty"`
	Account     string   `json:"account,omitempty"`
	OperationID string   `json:"operationID,omitempty"`
	Written     []string `json:"written,omitzero"`
	Current     []string `json:"current,omitzero"`
	Attendee    string   `json:"attendee,omitempty"`
	Response    bool     `json:"response,omitempty"`
}

type identityRow struct {
	UID                string `json:"uid"`
	Organizer          string `json:"organizer"`
	RecurrenceKey      string `json:"recurrenceKey"`
	NativeRecurrenceID string `json:"nativeRecurrenceID"`
	Recurring          bool   `json:"recurring"`
	Cancelled          bool   `json:"cancelled"`
}

type createIdentityOut struct {
	GoogleEventID string `json:"googleEventID"`
	CalDAVUID     string `json:"caldavUID"`
	ResourceName  string `json:"resourceName"`
}

type identityExpect struct {
	Error      string             `json:"error,omitempty"`
	Identities []identityRow      `json:"identities,omitzero"`
	Value      *string            `json:"value,omitempty"`
	Create     *createIdentityOut `json:"create,omitempty"`
	Same       *bool              `json:"same,omitempty"`
}

func runIdentity(t testing.TB, in identityInput) identityExpect {
	t.Helper()
	switch in.Op {
	case "resourceIdentities":
		rows, err := ResourceIdentities(icalBytes(in.Calendar))
		if err != nil {
			return identityExpect{Error: icalErrorCode(err)}
		}
		out := []identityRow{}
		for _, r := range rows {
			out = append(out, identityRow{UID: r.UID, Organizer: r.Organizer, RecurrenceKey: r.RecurrenceKey, NativeRecurrenceID: r.NativeRecurrenceID, Recurring: r.Recurring, Cancelled: r.Cancelled})
		}
		return identityExpect{Identities: out}
	case "occurrenceRecurrenceID":
		v, err := OccurrenceRecurrenceID(icalBytes(in.Calendar), in.UID, in.Key)
		if err != nil {
			return identityExpect{Error: icalErrorCode(err)}
		}
		return identityExpect{Value: &v}
	case "recurrenceKey":
		v := calendar.RecurrenceKey(*in.RID)
		return identityExpect{Value: &v}
	case "createIdentity":
		a, err := identity.ParseAccountID(in.Account)
		if err != nil {
			t.Fatal(err)
		}
		seed := calendar.CreateSeed(a, in.OperationID)
		return identityExpect{Create: &createIdentityOut{GoogleEventID: calendar.GoogleEventID(seed), CalDAVUID: calendar.CalDAVUID(seed), ResourceName: calendar.CalDAVResourceName(seed)}}
	case "sameWrittenIntent":
		same := SameWrittenIntent(icalBytes(in.Written), icalBytes(in.Current), in.Attendee, in.Response)
		return identityExpect{Same: &same}
	}
	t.Fatalf("unknown op %q", in.Op)
	return identityExpect{}
}

// ---- documents-v1.json ----

type createInput struct {
	UID       string                `json:"uid"`
	Organizer string                `json:"organizer"`
	Title     string                `json:"title"`
	Location  string                `json:"location"`
	Notes     string                `json:"notes"`
	Start     calendar.CalendarTime `json:"start"`
	End       calendar.CalendarTime `json:"end"`
	// Repeat is a repeat preset; its RRULE comes from calendar.RepeatRule over Start.
	Repeat string   `json:"repeat"`
	Guests []string `json:"guests"`
	Now    string   `json:"now"`
}

type documentsInput struct {
	// Op: "reply", "attendeeCopy", "attendeeOccurrenceCopy", "replyForInvitation", "edit", "inspectEdit", "create",
	// "createdDetails" or "repeatRule".
	Op            string                 `json:"op"`
	Calendar      []string               `json:"calendar,omitzero"`
	Invitation    []string               `json:"invitation,omitzero"`
	Select        *icalSelector          `json:"select,omitempty"`
	RecurrenceID  string                 `json:"recurrenceID,omitempty"`
	Attendee      string                 `json:"attendee,omitempty"`
	Participation string                 `json:"participation,omitempty"`
	Scope         string                 `json:"scope,omitempty"`
	Edit          *calendar.Edit         `json:"edit,omitempty"`
	Create        *createInput           `json:"create,omitempty"`
	Preset        string                 `json:"preset,omitempty"`
	Start         *calendar.CalendarTime `json:"start,omitempty"`
}

type inspectedEvent struct {
	Title             string                `json:"title"`
	Location          string                `json:"location"`
	Notes             string                `json:"notes"`
	Start             calendar.CalendarTime `json:"start"`
	End               calendar.CalendarTime `json:"end"`
	Cancelled         bool                  `json:"cancelled"`
	CanEditOccurrence bool                  `json:"canEditOccurrence"`
	CanEditSeries     bool                  `json:"canEditSeries"`
	DisabledReason    string                `json:"disabledReason"`
	UID               string                `json:"uid"`
	Organizer         string                `json:"organizer"`
	RecurrenceID      string                `json:"recurrenceID"`
	Attendees         int                   `json:"attendees"`
}

type createdDetailsOut struct {
	Title string `json:"title"`
	Start string `json:"start"`
}

type documentsExpect struct {
	Error    string             `json:"error,omitempty"`
	Calendar *icalText          `json:"calendar,omitempty"`
	Event    *inspectedEvent    `json:"event,omitempty"`
	Details  *createdDetailsOut `json:"details,omitempty"`
	Rule     *string            `json:"rule,omitempty"`
}

func runDocuments(t testing.TB, in documentsInput) documentsExpect {
	t.Helper()
	fail := func(err error) documentsExpect { return documentsExpect{Error: icalErrorCode(err)} }
	written := func(out []byte, err error) documentsExpect {
		if err != nil {
			return fail(err)
		}
		return documentsExpect{Calendar: emitted(out, in.Calendar, in.Invitation)}
	}
	var doc Document
	if len(in.Calendar) > 0 {
		var err error
		if doc, err = Decode(icalBytes(in.Calendar)); err != nil {
			return fail(err)
		}
	}
	participation := calendar.Participation(in.Participation)
	switch in.Op {
	case "reply":
		return written(Reply(doc, in.RecurrenceID, in.Attendee, participation))
	case "attendeeCopy":
		return written(AttendeeCopy(doc, in.Attendee, participation))
	case "attendeeOccurrenceCopy":
		return written(AttendeeOccurrenceCopy(doc, in.RecurrenceID, in.Attendee, participation))
	case "replyForInvitation":
		v, err := selectInvitation(in.Invitation, *in.Select, in.Attendee)
		if err != nil {
			t.Fatal(err)
		}
		return written(ReplyForInvitation(doc, in.RecurrenceID, v, participation))
	case "edit":
		return written(ApplyEdit(doc, in.RecurrenceID, calendar.Scope(in.Scope), *in.Edit))
	case "inspectEdit":
		e, count, err := InspectEdit(doc, in.Attendee, in.RecurrenceID, calendar.Scope(in.Scope))
		if err != nil {
			return fail(err)
		}
		return documentsExpect{Event: &inspectedEvent{Title: e.Title, Location: e.Location, Notes: e.Notes, Start: e.Start, End: e.End, Cancelled: e.Cancelled, CanEditOccurrence: e.CanEditOccurrence, CanEditSeries: e.CanEditSeries, DisabledReason: e.DisabledReason, UID: e.Key.UID, Organizer: e.Key.Organizer, RecurrenceID: e.Key.RecurrenceID, Attendees: count}}
	case "create":
		c := in.Create
		rule := ""
		if c.Repeat != "" {
			var err error
			if rule, err = calendar.RepeatRule(c.Repeat, c.Start); err != nil {
				return fail(err)
			}
		}
		now, err := time.Parse(time.RFC3339, c.Now)
		if err != nil {
			t.Fatal(err)
		}
		out, err := BuildCreatedEvent(calendar.NewEvent{UID: c.UID, Organizer: c.Organizer, Title: c.Title, Location: c.Location, Notes: c.Notes, Start: c.Start, End: c.End, Rule: rule, Guests: c.Guests}, now)
		if err != nil {
			return fail(err)
		}
		return documentsExpect{Calendar: emitted(out, []string{"DTSTAMP:" + now.UTC().Format("20060102T150405Z")})}
	case "createdDetails":
		d, err := ReadCreatedEventDetails(icalBytes(in.Calendar))
		if err != nil {
			return fail(err)
		}
		return documentsExpect{Details: &createdDetailsOut{Title: d.Title, Start: d.Start}}
	case "repeatRule":
		rule, err := calendar.RepeatRule(in.Preset, *in.Start)
		if err != nil {
			return fail(err)
		}
		return documentsExpect{Rule: &rule}
	}
	t.Fatalf("unknown op %q", in.Op)
	return documentsExpect{}
}

// ---- readers ----

func icalReader[I, E any](t *testing.T, file string, run func(testing.TB, I) E) {
	contracttest.Run(t, icalFamily, file, func(t *testing.T, c contracttest.Case) {
		var in I
		c.DecodeInput(t, &in)
		var want E
		c.DecodeExpect(t, &want)
		if got := run(t, in); canonicalJSON(t, got) != canonicalJSON(t, want) {
			t.Fatalf("%s\ngot  %s\nwant %s", c.Doc, canonicalJSON(t, got), canonicalJSON(t, want))
		}
	})
}

func TestVectorCalendarICalDecode(t *testing.T) { icalReader(t, "decode-v1.json", runDecode) }
func TestVectorCalendarICalInvitations(t *testing.T) {
	icalReader(t, "invitations-v1.json", runInvitations)
}
func TestVectorCalendarICalReconcile(t *testing.T) { icalReader(t, "reconcile-v1.json", runReconcile) }
func TestVectorCalendarICalIdentity(t *testing.T)  { icalReader(t, "identity-v1.json", runIdentity) }
func TestVectorCalendarICalDocuments(t *testing.T) { icalReader(t, "documents-v1.json", runDocuments) }

// ---- capture ----

type icalCase[I, E any] struct {
	id, doc  string
	input    I
	pending  map[string]string
	intended *E
}

func captureICal[I, E any](t *testing.T, cases []icalCase[I, E], run func(testing.TB, I) E, check func(E) string) []vectorCase {
	t.Helper()
	var out []vectorCase
	for _, c := range cases {
		got := run(t, c.input)
		if code := check(got); code != "" && !icalErrorCodePattern.MatchString(code) {
			t.Fatalf("%s: error %q is not a code", c.id, code)
		}
		var expect any = got
		if c.pending == nil && c.intended != nil && canonicalJSON(t, got) != canonicalJSON(t, *c.intended) {
			t.Fatalf("%s: Go no longer gives the expect written in the case list\ngot  %s", c.id, canonicalJSON(t, got))
		}
		if c.pending != nil {
			if c.intended == nil {
				t.Fatalf("%s: a case pending on Go needs its intended expect", c.id)
			}
			expect = *c.intended
		}
		out = append(out, vectorCase{ID: c.id, Doc: c.doc, Input: c.input, Expect: expect, Pending: c.pending})
	}
	return out
}

func writeICalFixture(t *testing.T, file, description string, cases []vectorCase) {
	t.Helper()
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, icalFamily, "fixtures", file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	doc := vectorEnvelope{Kind: icalFamily + ".vectors", SchemaVersion: 1, Description: description, Source: "go", Cases: cases}
	if err := os.WriteFile(path, []byte(canonicalJSON(t, doc)), 0o644); err != nil {
		t.Fatal(err)
	}
}

const icalCaptureNote = " Captured from Go with PLAINPOST_VECTOR_CAPTURE=1 (TestCaptureCalendarICal, core/calendar/ical/vector_ical_test.go). Go only: Swift parses and writes no iCalendar. Calendars are content lines joined with CRLF; an emitted calendar is its physical lines (folding kept), or {count, head, sha256} above 160 lines; a wall-clock DTSTAMP is written DTSTAMP:(now)."

// TestCaptureCalendarICal rewrites the package's five fixtures with PLAINPOST_VECTOR_CAPTURE=1.
func TestCaptureCalendarICal(t *testing.T) {
	if os.Getenv("PLAINPOST_VECTOR_CAPTURE") != "1" {
		t.Skip("set PLAINPOST_VECTOR_CAPTURE=1 to rewrite the fixtures")
	}
	writeICalFixture(t, "decode-v1.json", "iCalendar decoding (P7-v2): core/calendar/ical.Decode's limits and refusals, then the preserving encoder over the decoded tree (sorted properties and parameters, RFC 6868 parameter encoding, 75-octet folding at UTF-8 boundaries, vendor properties and components kept), UID and the named properties' text values. expect is {error} or {uid, encoded, values}. Reader TestVectorCalendarICalDecode."+icalCaptureNote,
		captureICal(t, decodeCases(), runDecode, func(e decodeExpect) string { return e.Error }))
	writeICalFixture(t, "invitations-v1.json", "iMIP invitation projection (P7-v2): ParseInvitations (one row per VEVENT: uid, organizer and attendees lowercased without mailto:, the upper-cased METHOD, DTSTAMP, SEQUENCE, the canonical recurrence ID and the semantic revision) and InvitationDetails (title, location, start/end, meeting URL of the selected invitation). Reader TestVectorCalendarICalInvitations."+icalCaptureNote,
		captureICal(t, invitationsCases(), runInvitations, func(e invitationsExpect) string { return e.Error }))
	writeICalFixture(t, "reconcile-v1.json", "iMIP reconciliation (P7-v2): ReconcileInvitation of a stored copy with an incoming REQUEST, CANCEL, REPLY or REFRESH (the payload's selected row, AttendeeAddress = input.attendee). expect is the reconciled calendar or {error}. Reader TestVectorCalendarICalReconcile."+icalCaptureNote,
		captureICal(t, reconcileCases(), runReconcile, func(e reconcileExpect) string { return e.Error }))
	writeICalFixture(t, "identity-v1.json", "Calendar identity derivation (P7-v2): ResourceIdentities (the UID index rows), OccurrenceRecurrenceID (a canonical key in the master's own basis), calendar.RecurrenceKey, the create identity from an account and operation ID (calendar.CreateSeed: Google event id, CalDAV UID and resource name) and SameWrittenIntent (a provider read-back proving a frozen write). Reader TestVectorCalendarICalIdentity."+icalCaptureNote,
		captureICal(t, identityCases(), runIdentity, func(e identityExpect) string { return e.Error }))
	writeICalFixture(t, "documents-v1.json", "Calendar documents (P7-v2): the iTIP REPLY (Reply, ReplyForInvitation), the attendee copies (AttendeeCopy, AttendeeOccurrenceCopy), organizer edits (ApplyEdit, InspectEdit), new events (BuildCreatedEvent with calendar.RepeatRule's presets, ReadCreatedEventDetails). Reader TestVectorCalendarICalDocuments."+icalCaptureNote,
		captureICal(t, documentsCases(), runDocuments, func(e documentsExpect) string { return e.Error }))
}

// Case ids are unique across the package's lists (the family shares one id space with delivery-v1.json, whose
// reader checks its own against these files).
func TestVectorCalendarICalCaseLists(t *testing.T) {
	seen := map[string]bool{}
	add := func(id string) {
		if seen[id] {
			t.Fatalf("duplicate id %s", id)
		}
		seen[id] = true
	}
	for _, c := range decodeCases() {
		add(c.id)
	}
	for _, c := range invitationsCases() {
		add(c.id)
	}
	for _, c := range reconcileCases() {
		add(c.id)
	}
	for _, c := range identityCases() {
		add(c.id)
	}
	for _, c := range documentsCases() {
		add(c.id)
	}
}

// ---- builders ----

// vcalendar is a VCALENDAR with VERSION, PRODID, an optional METHOD and the given component lines.
func vcalendar(method string, parts ...[]string) []string {
	out := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Plainpost//iCal vectors//EN"}
	if method != "" {
		out = append(out, "METHOD:"+method)
	}
	for _, p := range parts {
		out = append(out, p...)
	}
	return append(out, "END:VCALENDAR")
}

func vev(props ...string) []string {
	return append(append([]string{"BEGIN:VEVENT"}, props...), "END:VEVENT")
}

func icalPropName(line string) string {
	if i := strings.IndexAny(line, ";:"); i >= 0 {
		return line[:i]
	}
	return line
}

// with replaces the first line of each given property name, or appends the line when base has none.
func with(base []string, lines ...string) []string {
	out := append([]string(nil), base...)
	for _, line := range lines {
		name := icalPropName(line)
		replaced := false
		for i := range out {
			if icalPropName(out[i]) == name {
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

// without drops every line of the given property names.
func without(base []string, names ...string) []string {
	drop := map[string]bool{}
	for _, n := range names {
		drop[n] = true
	}
	var out []string
	for _, line := range base {
		if !drop[icalPropName(line)] {
			out = append(out, line)
		}
	}
	return out
}

const (
	hostMail  = "mailto:host@example.test"
	meMail    = "mailto:me@example.test"
	guestMail = "mailto:guest@example.test"
)

// meeting is a Berlin 09:00–10:00 meeting on Monday 14 September 2026: the host organizes and attends, me is
// invited with RSVP, guest has accepted.
var meeting = []string{
	"UID:meeting-1@example.test",
	"DTSTAMP:20260910T080000Z",
	"SEQUENCE:0",
	"DTSTART;TZID=Europe/Berlin:20260914T090000",
	"DTEND;TZID=Europe/Berlin:20260914T100000",
	"SUMMARY:Planning",
	"ORGANIZER;CN=Host:" + hostMail,
	"ATTENDEE;CN=Host;PARTSTAT=ACCEPTED:" + hostMail,
	"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:" + meMail,
	"ATTENDEE;PARTSTAT=ACCEPTED:" + guestMail,
}

// series is the meeting repeating daily five times from 14 September.
var series = with(meeting, "UID:series-1@example.test", "RRULE:FREQ=DAILY;COUNT=5")

// override is series' occurrence on the given September day (its original 09:00 Berlin slot), with extra lines.
func override(day string, extra ...string) []string {
	base := with(without(series, "RRULE"), "RECURRENCE-ID;TZID=Europe/Berlin:202609"+day+"T090000", "DTSTART;TZID=Europe/Berlin:202609"+day+"T090000", "DTEND;TZID=Europe/Berlin:202609"+day+"T100000")
	return vev(with(base, extra...)...)
}

type (
	decodeCase      = icalCase[decodeInput, decodeExpect]
	invitationsCase = icalCase[invitationsInput, invitationsExpect]
	reconcileCase   = icalCase[reconcileInput, reconcileExpect]
	identityCase    = icalCase[identityInput, identityExpect]
	documentsCase   = icalCase[documentsInput, documentsExpect]
)

func strp(s string) *string { return &s }

// ---- cases: decode-v1.json ----

func decodeCases() []decodeCase {
	d := func(id, doc string, lines []string, values ...string) decodeCase {
		return decodeCase{id: id, doc: doc, input: decodeInput{Calendar: lines, Values: values}}
	}
	raw := func(id, doc, text string) decodeCase {
		return decodeCase{id: id, doc: doc, input: decodeInput{Raw: strp(text)}}
	}
	gen := func(id, doc string, g icalGenerated) decodeCase {
		return decodeCase{id: id, doc: doc, input: decodeInput{Calendar: vcalendar("", vev("UID:big", "DTSTAMP:20260910T080000Z")), Generated: &g}}
	}
	simple := vev("UID:simple@example.test", "DTSTAMP:20260910T080000Z", "DTSTART:20260914T070000Z", "DTEND:20260914T080000Z", "SUMMARY:Simple")
	return []decodeCase{
		d("decode-minimal-event", "A minimal event round-trips; the encoder writes properties sorted by name.", vcalendar("", simple), "SUMMARY"),
		raw("decode-empty-payload", "An empty payload is refused before decoding.", ""),
		gen("decode-payload-over-two-mib", "A payload over 2 MiB is refused before decoding.", icalGenerated{Kind: "lines", Count: 36, Length: 60000}),
		gen("decode-payload-1-8-mib", "30 lines of 60,000 bytes decode and re-encode folded.", icalGenerated{Kind: "lines", Count: 30, Length: 60000}),
		gen("decode-payload-just-under-two-mib-refolded-over", "34 lines of 60,000 bytes (just under 2 MiB) decode, but folding grows the output past 2 MiB and the encoder refuses its own output: such a resource can be read, not rewritten.", icalGenerated{Kind: "lines", Count: 34, Length: 60000}),
		gen("decode-line-over-64-kib", "A content line of 65,537 bytes is refused.", icalGenerated{Kind: "line", Length: 65537}),
		gen("decode-folded-line-over-64-kib", "The line limit counts the unfolded line: 65,537 bytes over many physical lines is refused.", icalGenerated{Kind: "foldedLine", Length: 65537}),
		gen("decode-line-exactly-64-kib", "A content line of exactly 65,536 bytes is accepted and re-encoded folded.", icalGenerated{Kind: "line", Length: 65536}),
		gen("decode-depth-64", "64 open components (VCALENDAR and 63 nested) are accepted.", icalGenerated{Kind: "nest", Count: 63}),
		gen("decode-depth-65", "65 open components are refused.", icalGenerated{Kind: "nest", Count: 64}),
		gen("decode-components-2000", "2,000 components (VCALENDAR, one VEVENT and 1,998 vendor siblings) are accepted.", icalGenerated{Kind: "components", Count: 1998}),
		gen("decode-components-2001", "2,001 components are refused.", icalGenerated{Kind: "components", Count: 1999}),
		d("decode-begin-with-parameter", "BEGIN with a parameter is refused (the library would accept it uncounted).", vcalendar("", []string{"BEGIN;X-A=1:VEVENT", "UID:x", "DTSTAMP:20260910T080000Z", "END:VEVENT"})),
		d("decode-end-with-parameter", "END with a parameter is refused.", vcalendar("", []string{"BEGIN:VEVENT", "UID:x", "DTSTAMP:20260910T080000Z", "END;X-A=1:VEVENT"})),
		d("decode-mismatched-end", "An END that doesn't close the open component is refused.", vcalendar("", []string{"BEGIN:VEVENT", "UID:x", "END:VTODO"})),
		raw("decode-missing-end-vcalendar", "A calendar that never closes is refused.", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VEVENT\r\nUID:x\r\nDTSTAMP:20260910T080000Z\r\nEND:VEVENT\r\n"),
		raw("decode-second-calendar", "A second VCALENDAR after the first is refused.", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nEND:VCALENDAR\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"),
		raw("decode-property-after-end", "A property after END:VCALENDAR is refused.", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VEVENT\r\nUID:x\r\nDTSTAMP:20260910T080000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\nX-TRAILER:1\r\n"),
		raw("decode-property-before-begin", "A property before BEGIN:VCALENDAR is refused.", "X-LEADER:1\r\nBEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nEND:VCALENDAR\r\n"),
		raw("decode-lf-line-endings", "Bare LF line endings decode; the encoder writes CRLF.", "BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:-//x//EN\nBEGIN:VEVENT\nUID:lf\nDTSTAMP:20260910T080000Z\nSUMMARY:LF only\nEND:VEVENT\nEND:VCALENDAR\n"),
		raw("decode-no-final-line-break", "A calendar without a final line break decodes.", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VEVENT\r\nUID:nofinal\r\nDTSTAMP:20260910T080000Z\r\nEND:VEVENT\r\nEND:VCALENDAR"),
		raw("decode-lowercase-delimiters", "Component delimiters are matched case-insensitively.", "begin:vcalendar\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nbegin:vevent\r\nUID:lower\r\nDTSTAMP:20260910T080000Z\r\nend:vevent\r\nend:vcalendar\r\n"),
		raw("decode-blank-line-inside", "An empty line inside the calendar is skipped by the preflight.", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\n\r\nBEGIN:VEVENT\r\nUID:blank\r\nDTSTAMP:20260910T080000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"),
		raw("decode-unfold-space-and-tab", "A continuation line may start with a space or a tab; both are removed when unfolding.", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VEVENT\r\nUID:fold\r\nDTSTAMP:20260910T080000Z\r\nSUMMARY:Quarterly plan\r\n ning with\r\n\t the team\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"),
		d("decode-fold-utf8-boundary", "A long UTF-8 summary is folded at 75 octets (74 after the first line) without splitting a character.", vcalendar("", vev("UID:utf8", "DTSTAMP:20260910T080000Z", `SUMMARY:Réunion d'équipe — planification trimestrielle: ébauche\, révision\, décision ✓✓✓ 会議`)), "SUMMARY"),
		d("decode-text-escapes", "TEXT escapes (\\\\, \\;, \\,, \\n, \\N) are kept raw in the encoding and unescaped in the value.", vcalendar("", vev("UID:escapes", "DTSTAMP:20260910T080000Z", `SUMMARY:a\\b\;c\,d\ne\Nf`, `LOCATION:Room 1\, Floor 2`)), "SUMMARY", "LOCATION"),
		d("decode-rfc6868-parameters", "RFC 6868 parameter escapes (^n, ^', ^^) decode and re-encode; a value with ; : or , is quoted.", vcalendar("", vev("UID:params", "DTSTAMP:20260910T080000Z", "ORGANIZER;CN=Jo^'s^nTeam ^^1:"+hostMail, `ATTENDEE;CN="Doe, Jane";PARTSTAT=ACCEPTED:`+meMail))),
		d("decode-vendor-properties-kept", "X- properties keep their parameters and values, on the calendar and the event.", vcalendar("", []string{"X-WR-CALNAME:Team", "X-WR-TIMEZONE:Europe/Berlin"}, vev("UID:vendor", "DTSTAMP:20260910T080000Z", "X-MICROSOFT-CDO-BUSYSTATUS:BUSY", "X-APPLE-TRAVEL-ADVISORY-BEHAVIOR;X-FLAG=1:AUTOMATIC", "X-GOOGLE-CONFERENCE:https://meet.google.com/abc-defg-hij")), "X-GOOGLE-CONFERENCE"),
		d("decode-vendor-component-kept", "A vendor component inside a VEVENT and a VALARM survive; the library encoder would refuse the vendor component.", vcalendar("", vev("UID:nested", "DTSTAMP:20260910T080000Z", "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "DESCRIPTION:Soon", "END:VALARM", "BEGIN:X-VENDOR-DATA", "X-KEY:value", "END:X-VENDOR-DATA"))),
		d("decode-repeated-properties-order", "Repeated properties keep their document order (ATTENDEE, CATEGORIES).", vcalendar("", vev("UID:repeat", "DTSTAMP:20260910T080000Z", "ATTENDEE:mailto:b@example.test", "CATEGORIES:Work", "ATTENDEE:mailto:a@example.test", "CATEGORIES:Plans")), "ATTENDEE", "CATEGORIES"),
		d("decode-uid-is-the-master", "UID names the master even when an override comes first.", vcalendar("", vev("UID:override-uid", "DTSTAMP:20260910T080000Z", "RECURRENCE-ID:20260915T070000Z"), vev("UID:master-uid", "DTSTAMP:20260910T080000Z", "RRULE:FREQ=DAILY"))),
		d("decode-uid-overrides-only", "A resource of overrides only has no UID.", vcalendar("", vev("UID:only-override", "DTSTAMP:20260910T080000Z", "RECURRENCE-ID:20260915T070000Z"))),
		raw("decode-unterminated-quoted-parameter", "An unterminated quoted parameter is refused (the library errors or panics; both are invalid_calendar).", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VEVENT\r\nUID:q\r\nDTSTAMP:20260910T080000Z\r\nATTENDEE;CN=\"Doe:mailto:a@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"),
		raw("decode-property-without-colon", "A content line without a colon is refused.", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VEVENT\r\nUID:nocolon\r\nSUMMARY\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"),
	}
}

// ---- cases: invitations-v1.json ----

func invitationsCases() []invitationsCase {
	parse := func(id, doc string, lines []string) invitationsCase {
		return invitationsCase{id: id, doc: doc, input: invitationsInput{Op: "parse", Calendar: lines}}
	}
	details := func(id, doc string, lines []string, uid, rid string) invitationsCase {
		return invitationsCase{id: id, doc: doc, input: invitationsInput{Op: "details", Calendar: lines, Select: &icalSelector{UID: uid, Organizer: "host@example.test", RecurrenceID: rid}}}
	}
	return []invitationsCase{
		parse("parse-request", "A METHOD:REQUEST meeting: one row with the organizer and attendees lowercased without mailto:.", vcalendar("REQUEST", vev(meeting...))),
		parse("parse-request-reordered-same-revision", "The same meeting with its properties in another order has the same revision.", vcalendar("REQUEST", vev(append(append([]string(nil), meeting[5:]...), meeting[:5]...)...))),
		parse("parse-cancel-revision-differs", "The same meeting as METHOD:CANCEL: the method is part of the revision.", vcalendar("CANCEL", vev(meeting...))),
		parse("parse-method-lowercase", "A lowercase METHOD is upper-cased.", vcalendar("request", vev(meeting...))),
		parse("parse-no-method", "A calendar without METHOD (a stored copy) has an empty method.", vcalendar("", vev(meeting...))),
		parse("parse-reply", "A METHOD:REPLY with the one responding attendee.", vcalendar("REPLY", vev("UID:meeting-1@example.test", "DTSTAMP:20260910T080000Z", "SEQUENCE:0", "ORGANIZER:"+hostMail, "ATTENDEE;PARTSTAT=ACCEPTED:"+meMail))),
		parse("parse-refresh", "A METHOD:REFRESH parses like any other method.", vcalendar("REFRESH", vev("UID:meeting-1@example.test", "DTSTAMP:20260910T080000Z", "ORGANIZER:"+hostMail, "ATTENDEE:"+meMail))),
		parse("parse-organizer-uppercase-mailto", "MAILTO: in any case is stripped after lowercasing.", vcalendar("REQUEST", vev(with(meeting, "ORGANIZER:MAILTO:Host@Example.TEST")...))),
		parse("parse-organizer-missing", "A meeting without ORGANIZER parses with an empty organizer.", vcalendar("REQUEST", vev(without(meeting, "ORGANIZER")...))),
		parse("parse-attendee-without-mailto", "An attendee address without mailto: is kept lowercased.", vcalendar("REQUEST", vev(with(without(meeting, "ATTENDEE"), "ATTENDEE:Guest@Example.Test")...))),
		parse("parse-missing-uid", "A VEVENT without UID is refused.", vcalendar("REQUEST", vev(without(meeting, "UID")...))),
		parse("parse-uid-over-512", "A UID over 512 bytes is refused.", vcalendar("REQUEST", vev(with(meeting, "UID:"+strings.Repeat("u", 513))...))),
		parse("parse-uid-512", "A UID of exactly 512 bytes is accepted.", vcalendar("REQUEST", vev(with(meeting, "UID:"+strings.Repeat("u", 512))...))),
		parse("parse-missing-dtstamp", "A VEVENT without DTSTAMP is refused.", vcalendar("REQUEST", vev(without(meeting, "DTSTAMP")...))),
		parse("parse-dtstamp-not-utc", "A DTSTAMP that isn't UTC is refused.", vcalendar("REQUEST", vev(with(meeting, "DTSTAMP:20260910T080000")...))),
		parse("parse-sequence-max", "SEQUENCE 2^53−1 is accepted.", vcalendar("REQUEST", vev(with(meeting, "SEQUENCE:9007199254740991")...))),
		parse("parse-sequence-over-2-53", "SEQUENCE 2^53 is refused (it would not survive a JSON number).", vcalendar("REQUEST", vev(with(meeting, "SEQUENCE:9007199254740992")...))),
		parse("parse-sequence-negative", "A negative SEQUENCE is refused.", vcalendar("REQUEST", vev(with(meeting, "SEQUENCE:-1")...))),
		parse("parse-sequence-missing", "A missing SEQUENCE is 0.", vcalendar("REQUEST", vev(without(meeting, "SEQUENCE")...))),
		parse("parse-recurrence-id-zoned", "A zoned RECURRENCE-ID is the UTC instant in RFC 3339.", vcalendar("REQUEST", override("15"))),
		parse("parse-recurrence-id-utc", "A UTC RECURRENCE-ID is the instant in RFC 3339.", vcalendar("REQUEST", vev(with(meeting, "RECURRENCE-ID:20260915T070000Z")...))),
		parse("parse-recurrence-id-date", "A DATE RECURRENCE-ID is yyyymmdd.", vcalendar("REQUEST", vev(with(meeting, "RECURRENCE-ID;VALUE=DATE:20260915")...))),
		parse("parse-recurrence-id-floating", "A floating RECURRENCE-ID is the local yyyymmddThhmmss.", vcalendar("REQUEST", vev(with(meeting, "RECURRENCE-ID:20260915T090000")...))),
		parse("parse-recurrence-id-range", "A RECURRENCE-ID with RANGE (THISANDFUTURE) is refused.", vcalendar("REQUEST", vev(with(meeting, "RECURRENCE-ID;RANGE=THISANDFUTURE;TZID=Europe/Berlin:20260915T090000")...))),
		parse("parse-recurrence-id-unknown-zone", "A RECURRENCE-ID in an unknown zone without a VTIMEZONE is refused.", vcalendar("REQUEST", vev(with(meeting, "RECURRENCE-ID;TZID=Mars/Olympus:20260915T090000")...))),
		parse("parse-recurrence-id-outlook-1601-zone", "An Outlook update for one occurrence: its RECURRENCE-ID names a Windows TZID whose VTIMEZONE observances start in 1601 (CAL-2), read within the budget.", vcalendar("REQUEST", outlookVTimezone(), vev(with(meeting, "RECURRENCE-ID;TZID=W. Europe Standard Time:20260915T090000", "DTSTART;TZID=W. Europe Standard Time:20260915T110000", "DTEND;TZID=W. Europe Standard Time:20260915T120000")...))),
		parse("parse-recurrence-id-outlook-1601-zone-next-year", "An occurrence a year past the DTSTAMP in the 1601 VTIMEZONE keeps its summer offset (the zone covers every value that names it).", vcalendar("REQUEST", outlookVTimezone(), vev(with(meeting, "RECURRENCE-ID;TZID=W. Europe Standard Time:20270615T090000", "DTSTART;TZID=W. Europe Standard Time:20270615T090000", "DTEND;TZID=W. Europe Standard Time:20270615T100000")...))),
		parse("parse-recurrence-id-hostile-vtimezone", "A RECURRENCE-ID in a VTIMEZONE whose observance RRULE is BYDAY=10FR (CAL-1, which panicked inside rrule-go) is refused.", vcalendar("REQUEST", hostileVTimezone("FREQ=MONTHLY;BYDAY=10FR"), vev(with(meeting, "RECURRENCE-ID;TZID=Evil:20260915T090000")...))),
		parse("parse-recurrence-id-hostile-vtimezone-negative", "The same with BYDAY=-10FR is refused.", vcalendar("REQUEST", hostileVTimezone("FREQ=MONTHLY;BYDAY=-10FR"), vev(with(meeting, "RECURRENCE-ID;TZID=Evil:20260915T090000")...))),
		parse("parse-master-and-override", "A master and an override are two rows in document order.", vcalendar("REQUEST", vev(series...), override("16", "SUMMARY:Moved"))),
		parse("parse-vtimezone-in-revision", "A VTIMEZONE is part of the revision.", vcalendar("REQUEST", []string{"BEGIN:VTIMEZONE", "TZID:Europe/Berlin", "BEGIN:STANDARD", "DTSTART:19701025T030000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100", "RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU", "END:STANDARD", "BEGIN:DAYLIGHT", "DTSTART:19700329T020000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200", "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU", "END:DAYLIGHT", "END:VTIMEZONE"}, vev(meeting...))),
		parse("parse-no-event", "A calendar without a VEVENT is refused.", vcalendar("REQUEST", []string{"BEGIN:VTODO", "UID:todo", "DTSTAMP:20260910T080000Z", "END:VTODO"})),
		parse("parse-invalid-calendar", "A payload Decode refuses is refused with its code.", []string{"BEGIN:VCALENDAR", "VERSION:2.0"}),
		details("details-timed", "Title, location and the zoned start and end.", vcalendar("REQUEST", vev(with(meeting, "LOCATION:Room 4")...)), "meeting-1@example.test", ""),
		details("details-all-day", "An all-day invitation's dates.", vcalendar("REQUEST", vev(with(meeting, "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915")...)), "meeting-1@example.test", ""),
		details("details-meeting-url-google", "X-GOOGLE-CONFERENCE is the first meeting URL candidate.", vcalendar("REQUEST", vev(with(meeting, "X-GOOGLE-CONFERENCE:https://meet.google.com/abc-defg-hij", "URL:https://example.test/event", "LOCATION:https://zoom.us/j/1")...)), "meeting-1@example.test", ""),
		details("details-meeting-url-in-location", "An https token in LOCATION is the meeting URL when nothing else names one.", vcalendar("REQUEST", vev(with(meeting, "LOCATION:Zoom (https://zoom.us/j/123?pwd=x)\\, dial in")...)), "meeting-1@example.test", ""),
		details("details-meeting-url-refused", "http:, userinfo and hostless URLs are no meeting URL.", vcalendar("REQUEST", vev(with(meeting, "X-GOOGLE-CONFERENCE:http://meet.example.test/x", "URL:https://user@example.test/x", "LOCATION:https:///nohost")...)), "meeting-1@example.test", ""),
		details("details-title-bounded", "A title over 512 code points is cut at 512 without splitting UTF-8.", vcalendar("REQUEST", vev(with(meeting, "SUMMARY:"+strings.Repeat("é", 600))...)), "meeting-1@example.test", ""),
		details("details-override-selected", "The override's own component answers for its recurrence ID.", vcalendar("REQUEST", vev(series...), override("16", "SUMMARY:Moved", "DTSTART;TZID=Europe/Berlin:20260916T140000", "DTEND;TZID=Europe/Berlin:20260916T150000")), "series-1@example.test", "2026-09-16T07:00:00Z"),
		details("details-outlook-1601-zone", "An Outlook single invitation in the 1601 VTIMEZONE has its start and end (CAL-2).", vcalendar("REQUEST", outlookVTimezone(), vev(with(meeting, "DTSTART;TZID=W. Europe Standard Time:20260914T090000", "DTEND;TZID=W. Europe Standard Time:20260914T100000")...)), "meeting-1@example.test", ""),
		details("details-not-found", "A selector matching no component is not_found.", vcalendar("REQUEST", vev(meeting...)), "other@example.test", ""),
		details("details-no-start", "An invitation whose interval can't be read has no start or end.", vcalendar("REQUEST", vev(without(meeting, "DTSTART", "DTEND")...)), "meeting-1@example.test", ""),
	}
}

// ---- cases: reconcile-v1.json ----

func reconcileCases() []reconcileCase {
	sel := func(uid, rid string) icalSelector {
		return icalSelector{UID: uid, Organizer: "host@example.test", RecurrenceID: rid}
	}
	r := func(id, doc string, resource, invitation []string, s icalSelector, attendee string) reconcileCase {
		return reconcileCase{id: id, doc: doc, input: reconcileInput{Resource: resource, Invitation: invitation, Select: s, Attendee: attendee}}
	}
	m := sel("meeting-1@example.test", "")
	accepted := append(without(meeting, "ATTENDEE"), "ATTENDEE;CN=Host;PARTSTAT=ACCEPTED:"+hostMail, "ATTENDEE;PARTSTAT=ACCEPTED:"+meMail, "ATTENDEE;PARTSTAT=ACCEPTED:"+guestMail, "X-COPY-NOTE:kept")
	update := func(extra ...string) []string {
		return with(meeting, append([]string{"SEQUENCE:1", "DTSTAMP:20260911T080000Z"}, extra...)...)
	}
	noRSVP := append(without(update("SUMMARY:Planning (moved)"), "ATTENDEE"), "ATTENDEE;CN=Host;PARTSTAT=ACCEPTED:"+hostMail, "ATTENDEE;PARTSTAT=NEEDS-ACTION:"+meMail, "ATTENDEE;PARTSTAT=ACCEPTED:"+guestMail)
	ser := sel("series-1@example.test", "")
	berlinZone := []string{"BEGIN:VTIMEZONE", "TZID:Custom/Office", "BEGIN:STANDARD", "DTSTART:19700101T000000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0100", "END:STANDARD", "END:VTIMEZONE"}
	shiftedZone := []string{"BEGIN:VTIMEZONE", "TZID:Custom/Office", "BEGIN:STANDARD", "DTSTART:19700101T000000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0200", "END:STANDARD", "END:VTIMEZONE"}
	office := func(uid string) []string {
		return with(meeting, "UID:"+uid, "DTSTART;TZID=Custom/Office:20260914T090000", "DTEND;TZID=Custom/Office:20260914T100000")
	}
	return []reconcileCase{
		r("reconcile-request-newer-replaces-component", "A newer REQUEST replaces the copy's component; with RSVP=TRUE the attendee's PARTSTAT is the organizer's (a fresh question); METHOD is removed and the copy's other properties are the organizer's.", vcalendar("", vev(accepted...)), vcalendar("REQUEST", vev(update("SUMMARY:Planning (moved)")...)), m, "me@example.test"),
		r("reconcile-request-keeps-partstat-without-rsvp", "A newer REQUEST without RSVP=TRUE for the attendee keeps the copy's PARTSTAT.", vcalendar("", vev(accepted...)), vcalendar("REQUEST", vev(noRSVP...)), m, "me@example.test"),
		r("reconcile-request-same-sequence-newer-stamp", "Same SEQUENCE and a newer DTSTAMP is still an update.", vcalendar("", vev(meeting...)), vcalendar("REQUEST", vev(with(meeting, "DTSTAMP:20260911T080000Z", "LOCATION:Room 4")...)), m, "me@example.test"),
		r("reconcile-request-older-sequence", "A REQUEST older than the copy (lower SEQUENCE) is a conflict.", vcalendar("", vev(with(meeting, "SEQUENCE:2")...)), vcalendar("REQUEST", vev(update()...)), m, "me@example.test"),
		r("reconcile-request-older-stamp", "Same SEQUENCE and an older DTSTAMP is a conflict.", vcalendar("", vev(with(meeting, "DTSTAMP:20260912T080000Z")...)), vcalendar("REQUEST", vev(meeting...)), m, "me@example.test"),
		r("reconcile-request-cancelled-copy", "A REQUEST for a cancelled copy is a conflict.", vcalendar("", vev(with(meeting, "STATUS:CANCELLED")...)), vcalendar("REQUEST", vev(update()...)), m, "me@example.test"),
		r("reconcile-request-attendee-removed", "A REQUEST that no longer lists the attendee is invalid.", vcalendar("", vev(meeting...)), vcalendar("REQUEST", vev(append(without(update(), "ATTENDEE"), "ATTENDEE;PARTSTAT=ACCEPTED:"+guestMail)...)), m, "me@example.test"),
		r("reconcile-request-attendee-not-in-copy", "An attendee the copy doesn't list is invalid.", vcalendar("", vev(meeting...)), vcalendar("REQUEST", vev(update()...)), m, "other@example.test"),
		r("reconcile-request-unknown-uid", "A REQUEST for an event the copy doesn't hold is not_found.", vcalendar("", vev(with(meeting, "UID:other@example.test")...)), vcalendar("REQUEST", vev(update()...)), m, "me@example.test"),
		r("reconcile-request-materializes-occurrence", "A REQUEST for one occurrence of a stored series adds an override in the master's basis, then replaces it with the invitation's component.", vcalendar("", vev(series...)), vcalendar("REQUEST", override("16", "SEQUENCE:1", "DTSTAMP:20260911T080000Z", "SUMMARY:Moved", "DTSTART;TZID=Europe/Berlin:20260916T140000", "DTEND;TZID=Europe/Berlin:20260916T150000")), sel("series-1@example.test", "2026-09-16T07:00:00Z"), "me@example.test"),
		r("reconcile-request-occurrence-not-in-series", "A REQUEST for a slot the series doesn't generate is refused.", vcalendar("", vev(series...)), vcalendar("REQUEST", override("25", "SEQUENCE:1")), sel("series-1@example.test", "2026-09-25T07:00:00Z"), "me@example.test"),
		r("reconcile-request-utc-occurrence-of-zoned-series", "An occurrence named in UTC is translated into the zoned master's basis.", vcalendar("", vev(series...)), vcalendar("REQUEST", vev(with(without(series, "RRULE"), "RECURRENCE-ID:20260917T070000Z", "DTSTART;TZID=Europe/Berlin:20260917T090000", "DTEND;TZID=Europe/Berlin:20260917T100000", "SEQUENCE:1", "DTSTAMP:20260911T080000Z", "SUMMARY:UTC named")...)), sel("series-1@example.test", "2026-09-17T07:00:00Z"), "me@example.test"),
		r("reconcile-request-adds-vtimezone", "A REQUEST in a custom zone the copy lacks brings its VTIMEZONE.", vcalendar("", vev(meeting...)), vcalendar("REQUEST", berlinZone, vev(with(office("meeting-1@example.test"), "SEQUENCE:1")...)), m, "me@example.test"),
		r("reconcile-request-zone-change-collides", "A changed VTIMEZONE that another stored component still uses is a conflict.", vcalendar("", berlinZone, vev(office("meeting-1@example.test")...), vev(with(office("meeting-1@example.test"), "RECURRENCE-ID;TZID=Custom/Office:20260915T090000")...)), vcalendar("REQUEST", shiftedZone, vev(with(office("meeting-1@example.test"), "SEQUENCE:1")...)), m, "me@example.test"),
		r("reconcile-request-zone-change-replaces", "A changed VTIMEZONE used only by the updated component replaces the stored one.", vcalendar("", berlinZone, vev(office("meeting-1@example.test")...)), vcalendar("REQUEST", shiftedZone, vev(with(office("meeting-1@example.test"), "SEQUENCE:1")...)), m, "me@example.test"),
		r("reconcile-cancel-series", "A CANCEL for the series cancels every component of the UID, with the cancel's SEQUENCE and DTSTAMP.", vcalendar("", vev(series...), override("16", "SUMMARY:Moved")), vcalendar("CANCEL", vev(with(series, "SEQUENCE:1", "DTSTAMP:20260911T080000Z")...)), ser, "me@example.test"),
		r("reconcile-cancel-occurrence", "A CANCEL for one stored override cancels only it.", vcalendar("", vev(series...), override("16", "SUMMARY:Moved")), vcalendar("CANCEL", override("16", "SEQUENCE:1", "DTSTAMP:20260911T080000Z")), sel("series-1@example.test", "2026-09-16T07:00:00Z"), "me@example.test"),
		r("reconcile-cancel-generated-occurrence", "A CANCEL for a generated occurrence materializes it, then cancels it.", vcalendar("", vev(series...)), vcalendar("CANCEL", override("17", "SEQUENCE:1", "DTSTAMP:20260911T080000Z")), sel("series-1@example.test", "2026-09-17T07:00:00Z"), "me@example.test"),
		r("reconcile-reply-sets-partstat", "A REPLY to the organizer's copy sets the guest's PARTSTAT only.", vcalendar("", vev(meeting...)), vcalendar("REPLY", vev("UID:meeting-1@example.test", "DTSTAMP:20260911T080000Z", "SEQUENCE:0", "ORGANIZER:"+hostMail, "ATTENDEE;PARTSTAT=TENTATIVE:"+meMail)), m, "me@example.test"),
		r("reconcile-reply-sequence-mismatch", "A REPLY to another SEQUENCE than the copy's is a conflict.", vcalendar("", vev(with(meeting, "SEQUENCE:1")...)), vcalendar("REPLY", vev("UID:meeting-1@example.test", "DTSTAMP:20260911T080000Z", "SEQUENCE:2", "ORGANIZER:"+hostMail, "ATTENDEE;PARTSTAT=ACCEPTED:"+meMail)), m, "me@example.test"),
		r("reconcile-reply-needs-action", "A REPLY whose PARTSTAT is not ACCEPTED, DECLINED or TENTATIVE is invalid.", vcalendar("", vev(meeting...)), vcalendar("REPLY", vev("UID:meeting-1@example.test", "DTSTAMP:20260911T080000Z", "SEQUENCE:0", "ORGANIZER:"+hostMail, "ATTENDEE;PARTSTAT=NEEDS-ACTION:"+meMail)), m, "me@example.test"),
		r("reconcile-refresh-refused", "REFRESH changes no copy: it is invalid here.", vcalendar("", vev(meeting...)), vcalendar("REFRESH", vev("UID:meeting-1@example.test", "DTSTAMP:20260911T080000Z", "ORGANIZER:"+hostMail, "ATTENDEE:"+meMail)), m, "me@example.test"),
		r("reconcile-method-removed-vendor-kept", "A copy that kept a METHOD loses it; vendor properties on the calendar and other components survive.", vcalendar("REQUEST", []string{"X-WR-CALNAME:Team"}, vev(series...), override("16", "X-KEEP:yes")), vcalendar("REQUEST", vev(with(series, "SEQUENCE:1", "DTSTAMP:20260911T080000Z", "LOCATION:Room 9")...)), ser, "me@example.test"),
	}
}

// ---- cases: identity-v1.json ----

func identityCases() []identityCase {
	ids := func(id, doc string, lines []string) identityCase {
		return identityCase{id: id, doc: doc, input: identityInput{Op: "resourceIdentities", Calendar: lines}}
	}
	occ := func(id, doc string, lines []string, uid, key string) identityCase {
		return identityCase{id: id, doc: doc, input: identityInput{Op: "occurrenceRecurrenceID", Calendar: lines, UID: uid, Key: key}}
	}
	key := func(id, doc, rid string) identityCase {
		return identityCase{id: id, doc: doc, input: identityInput{Op: "recurrenceKey", RID: strp(rid)}}
	}
	create := func(id, doc, account, op string) identityCase {
		return identityCase{id: id, doc: doc, input: identityInput{Op: "createIdentity", Account: account, OperationID: op}}
	}
	same := func(id, doc string, written, current []string, attendee string, response bool) identityCase {
		return identityCase{id: id, doc: doc, input: identityInput{Op: "sameWrittenIntent", Written: written, Current: current, Attendee: attendee, Response: response}}
	}
	allDaySeries := with(series, "UID:days@example.test", "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915")
	floating := with(series, "UID:float@example.test", "DTSTART:20260914T090000", "DTEND:20260914T100000")
	utcSeries := with(series, "UID:utc@example.test", "DTSTART:20260914T070000Z", "DTEND:20260914T080000Z")
	accepted := append(without(meeting, "ATTENDEE"), "ATTENDEE;CN=Host;PARTSTAT=ACCEPTED:"+hostMail, "ATTENDEE;PARTSTAT=ACCEPTED:"+meMail, "ATTENDEE;PARTSTAT=ACCEPTED:"+guestMail)
	return []identityCase{
		ids("identities-single", "A single event: its UID, lowercased organizer, no recurrence key.", vcalendar("", vev(with(meeting, "ORGANIZER:mailto:Host@Example.Test")...))),
		ids("identities-series-and-override", "A series master is recurring; a zoned override's key is its UTC instant and its native ID the raw value.", vcalendar("", vev(series...), override("16"))),
		ids("identities-rdate-recurring", "An RDATE alone makes a master recurring.", vcalendar("", vev(with(meeting, "RDATE;TZID=Europe/Berlin:20260920T090000")...))),
		ids("identities-date-override", "A DATE override's key is D:yyyymmdd.", vcalendar("", vev(allDaySeries...), vev(with(without(allDaySeries, "RRULE"), "RECURRENCE-ID;VALUE=DATE:20260916")...))),
		ids("identities-floating-override", "A floating override's key is F:yyyymmddThhmmss.", vcalendar("", vev(floating...), vev(with(without(floating, "RRULE"), "RECURRENCE-ID:20260916T090000")...))),
		ids("identities-utc-override", "A UTC override's key is T: and the RFC 3339 instant.", vcalendar("", vev(utcSeries...), vev(with(without(utcSeries, "RRULE"), "RECURRENCE-ID:20260916T070000Z")...))),
		ids("identities-cancelled", "STATUS:CANCELLED in any case marks the row cancelled.", vcalendar("", vev(with(meeting, "STATUS:cancelled")...))),
		ids("identities-missing-uid", "A component without UID leaves the whole resource unindexed.", vcalendar("", vev(meeting...), vev(without(override("16")[1:len(override("16"))-1], "UID")...))),
		ids("identities-duplicate", "Two components with the same identity are a conflict.", vcalendar("", vev(series...), override("16"), override("16", "SUMMARY:Again"))),
		ids("identities-duplicate-by-instant", "Overrides naming the same instant in two zones are the same identity.", vcalendar("", vev(series...), override("16"), vev(with(without(series, "RRULE"), "RECURRENCE-ID:20260916T070000Z")...))),
		ids("identities-range-refused", "A RECURRENCE-ID with RANGE leaves the resource unindexed.", vcalendar("", vev(series...), override("16", "RECURRENCE-ID;RANGE=THISANDFUTURE;TZID=Europe/Berlin:20260916T090000"))),
		ids("identities-custom-vtimezone", "A RECURRENCE-ID in a custom VTIMEZONE is resolved with it.", vcalendar("", []string{"BEGIN:VTIMEZONE", "TZID:Custom/Office", "BEGIN:STANDARD", "DTSTART:19700101T000000", "TZOFFSETFROM:+0300", "TZOFFSETTO:+0300", "END:STANDARD", "END:VTIMEZONE"}, vev(with(series, "DTSTART;TZID=Custom/Office:20260914T090000", "DTEND;TZID=Custom/Office:20260914T100000")...), vev(with(without(series, "RRULE"), "RECURRENCE-ID;TZID=Custom/Office:20260916T090000")...))),
		ids("identities-different-organizers", "The same UID and slot under two organizers are two identities.", vcalendar("", vev(meeting...), vev(with(meeting, "ORGANIZER:mailto:other@example.test")...))),
		occ("occurrence-zoned-master", "A T: key is written in the zoned master's local basis.", vcalendar("", vev(series...)), "series-1@example.test", "T:2026-09-16T07:00:00Z"),
		occ("occurrence-utc-master", "A T: key on a UTC master is a UTC value.", vcalendar("", vev(utcSeries...)), "utc@example.test", "T:2026-09-16T07:00:00Z"),
		occ("occurrence-date-master", "A D: key on an all-day master is the date.", vcalendar("", vev(allDaySeries...)), "days@example.test", "D:20260916"),
		occ("occurrence-floating-master", "An F: key on a floating master is the local time.", vcalendar("", vev(floating...)), "float@example.test", "F:20260916T090000"),
		occ("occurrence-kind-mismatch", "A D: key on a timed master is a conflict.", vcalendar("", vev(series...)), "series-1@example.test", "D:20260916"),
		occ("occurrence-t-on-floating", "A T: key on a floating master is a conflict.", vcalendar("", vev(floating...)), "float@example.test", "T:2026-09-16T07:00:00Z"),
		occ("occurrence-unknown-prefix", "A key with an unknown prefix is refused.", vcalendar("", vev(series...)), "series-1@example.test", "X:20260916"),
		occ("occurrence-no-master", "No master for the UID is not_found.", vcalendar("", override("16")), "series-1@example.test", "T:2026-09-16T07:00:00Z"),
		occ("occurrence-two-masters", "Two masters for the UID are a conflict.", vcalendar("", vev(series...), vev(series...)), "series-1@example.test", "T:2026-09-16T07:00:00Z"),
		key("key-empty", "No recurrence ID is the master's empty key.", ""),
		key("key-date", "yyyymmdd is a date key.", "20260916"),
		key("key-dashed-date", "yyyy-mm-dd is the same date key.", "2026-09-16"),
		key("key-floating", "yyyymmddThhmmss is a floating key.", "20260916T090000"),
		key("key-utc-basic", "A basic UTC time is the RFC 3339 instant.", "20260916T070000Z"),
		key("key-rfc3339-offset", "An RFC 3339 time with an offset is the UTC instant.", "2026-09-16T09:00:00+02:00"),
		key("key-other", "Anything else is kept under X:.", "20260916T0900"),
		create("create-identity", "A create's identities derive from the account and operation ID.", "0f1e2d3c-4b5a-4968-8776-655443322110", "op-1"),
		create("create-identity-other-operation", "Another operation ID gives other identities.", "0f1e2d3c-4b5a-4968-8776-655443322110", "op-2"),
		same("same-identical", "The written bytes themselves prove the write.", vcalendar("", vev(accepted...)), vcalendar("", vev(accepted...)), "me@example.test", true),
		same("same-reserialized-response", "A server rewrite that keeps UID, SEQUENCE and the attendee's PARTSTAT proves a response.", vcalendar("", vev(accepted...)), vcalendar("", []string{"X-WR-CALNAME:Server"}, vev(append(with(accepted, "DTSTAMP:20260912T000000Z"), "X-SERVER:1")...)), "me@example.test", true),
		same("same-response-partstat-differs", "A different PARTSTAT for the attendee doesn't prove the response.", vcalendar("", vev(accepted...)), vcalendar("", vev(meeting...)), "me@example.test", true),
		same("same-sequence-differs", "Another SEQUENCE doesn't prove the write.", vcalendar("", vev(accepted...)), vcalendar("", vev(with(accepted, "SEQUENCE:1")...)), "me@example.test", true),
		same("same-update-summary-differs", "An organizer update needs its edited fields back.", vcalendar("", vev(with(meeting, "SUMMARY:Edited")...)), vcalendar("", vev(meeting...)), "", false),
		same("same-update-timing-kept", "An organizer update with the same text and timing is proven.", vcalendar("", vev(with(meeting, "SUMMARY:Edited")...)), vcalendar("", vev(with(meeting, "SUMMARY:Edited", "X-SERVER:1")...)), "", false),
		same("same-cancelled-differs", "A cancelled read-back doesn't prove a live write.", vcalendar("", vev(meeting...)), vcalendar("", vev(with(meeting, "STATUS:CANCELLED")...)), "", false),
		same("same-component-missing", "An override missing from the read-back doesn't prove the write.", vcalendar("", vev(series...), override("16")), vcalendar("", vev(series...)), "", false),
	}
}

// ---- cases: documents-v1.json ----

func documentsCases() []documentsCase {
	doc := func(id, d string, in documentsInput) documentsCase { return documentsCase{id: id, doc: d, input: in} }
	reply := func(lines []string, rid, attendee, p string) documentsInput {
		return documentsInput{Op: "reply", Calendar: lines, RecurrenceID: rid, Attendee: attendee, Participation: p}
	}
	edit := func(lines []string, rid, scope string, e calendar.Edit) documentsInput {
		return documentsInput{Op: "edit", Calendar: lines, RecurrenceID: rid, Scope: scope, Edit: &e}
	}
	zoned := func(v, zone string) calendar.CalendarTime {
		return calendar.CalendarTime{Kind: "date_time", Value: v, Timezone: zone}
	}
	date := func(v string) calendar.CalendarTime { return calendar.CalendarTime{Kind: "date", Value: v} }
	create := func(c createInput) documentsInput {
		if c.UID == "" {
			c.UID = "0f1e2d3c4b5a4968@plainpost"
		}
		if c.Now == "" {
			c.Now = "2026-09-10T08:00:00Z"
		}
		if c.Guests == nil {
			c.Guests = []string{}
		}
		return documentsInput{Op: "create", Create: &c}
	}
	rule := func(preset string, start calendar.CalendarTime) documentsInput {
		return documentsInput{Op: "repeatRule", Preset: preset, Start: &start}
	}
	single := vcalendar("", vev(meeting...))
	seriesCal := vcalendar("", vev(series...), override("16", "SUMMARY:Moved"))
	planning := calendar.Edit{Title: "Planning"}
	vendor := vcalendar("", []string{"X-WR-CALNAME:Team"}, vev(append(with(meeting, "SUMMARY;LANGUAGE=en:Planning", "DESCRIPTION;ALTREP=\"cid:notes\":Agenda"), "X-MICROSOFT-CDO-BUSYSTATUS:BUSY", "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "DESCRIPTION:Soon", "END:VALARM")...))
	return []documentsCase{
		// The iTIP REPLY.
		doc("reply-accepted", "A REPLY names only the responding attendee (PARTSTAT set, RSVP removed), keeps UID, SEQUENCE and the organizer, and stamps DTSTAMP now.", reply(single, "", "me@example.test", "accepted")),
		doc("reply-declined-case-insensitive", "The attendee matches case-insensitively and with or without mailto:.", reply(single, "", "MAILTO:Me@Example.Test", "declined")),
		doc("reply-tentative-keeps-vendor", "A REPLY keeps the calendar's properties and the component's other data (parameters, vendor properties, VALARM).", reply(vendor, "", "me@example.test", "tentative")),
		doc("reply-generated-occurrence", "A REPLY for a generated occurrence is the occurrence materialized from the master (RRULE dropped, RECURRENCE-ID in the master's basis).", reply(seriesCal, "20260917T090000", "me@example.test", "accepted")),
		doc("reply-stored-override", "A REPLY for a stored override is that override alone.", reply(seriesCal, "20260916T090000", "me@example.test", "accepted")),
		doc("reply-series", "A REPLY for the series is the master alone.", reply(seriesCal, "", "me@example.test", "accepted")),
		doc("reply-unknown-occurrence", "A slot the series doesn't generate is refused.", reply(seriesCal, "20260925T090000", "me@example.test", "accepted")),
		doc("reply-missing-attendee", "An address the event doesn't list is refused.", reply(single, "", "nobody@example.test", "accepted")),
		doc("reply-ambiguous-attendee", "An attendee listed twice is refused.", reply(vcalendar("", vev(append(meeting, "ATTENDEE;PARTSTAT=NEEDS-ACTION:"+meMail)...)), "", "me@example.test", "accepted")),
		doc("reply-missing-organizer", "An event without ORGANIZER can't be replied to.", reply(vcalendar("", vev(without(meeting, "ORGANIZER")...)), "", "me@example.test", "accepted")),
		doc("reply-invalid-participation", "A participation outside accepted/tentative/declined/needsAction is refused.", reply(single, "", "me@example.test", "maybe")),
		doc("reply-two-uids", "A resource with two UIDs is ambiguous.", reply(vcalendar("", vev(meeting...), vev(with(meeting, "UID:other@example.test")...)), "", "me@example.test", "accepted")),
		doc("reply-for-invitation-newer", "ReplyForInvitation answers a newer invitation with its SEQUENCE.", documentsInput{Op: "replyForInvitation", Calendar: single, Invitation: vcalendar("REQUEST", vev(with(meeting, "SEQUENCE:3")...)), Select: &icalSelector{UID: "meeting-1@example.test", Organizer: "host@example.test"}, Attendee: "me@example.test", Participation: "accepted"}),
		doc("reply-for-invitation-older", "An invitation older than the copy is superseded, never answered.", documentsInput{Op: "replyForInvitation", Calendar: vcalendar("", vev(with(meeting, "SEQUENCE:4")...)), Invitation: vcalendar("REQUEST", vev(with(meeting, "SEQUENCE:3")...)), Select: &icalSelector{UID: "meeting-1@example.test", Organizer: "host@example.test"}, Attendee: "me@example.test", Participation: "accepted"}),
		doc("reply-for-invitation-occurrence-zone", "An occurrence invitation's RECURRENCE-ID and its custom VTIMEZONE are carried into the REPLY.", documentsInput{Op: "replyForInvitation", Calendar: vcalendar("", vev(series...)), RecurrenceID: "20260916T090000", Invitation: vcalendar("REQUEST", []string{"BEGIN:VTIMEZONE", "TZID:Custom/Office", "BEGIN:STANDARD", "DTSTART:19700101T000000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0200", "END:STANDARD", "END:VTIMEZONE"}, vev(with(without(series, "RRULE"), "RECURRENCE-ID;TZID=Custom/Office:20260916T090000", "SEQUENCE:1")...)), Select: &icalSelector{UID: "series-1@example.test", Organizer: "host@example.test", RecurrenceID: "2026-09-16T07:00:00Z"}, Attendee: "me@example.test", Participation: "declined"}),
		// Attendee copies.
		doc("attendee-copy-all-components", "AttendeeCopy sets the attendee's PARTSTAT on every component, keeps everything else and drops METHOD.", documentsInput{Op: "attendeeCopy", Calendar: vcalendar("REQUEST", vev(series...), override("16", "SUMMARY:Moved")), Attendee: "me@example.test", Participation: "accepted"}),
		doc("attendee-copy-client-agent", "SCHEDULE-AGENT=CLIENT means the server doesn't deliver: refused.", documentsInput{Op: "attendeeCopy", Calendar: vcalendar("", vev(with(meeting, "ORGANIZER;SCHEDULE-AGENT=CLIENT:"+hostMail)...)), Attendee: "me@example.test", Participation: "accepted"}),
		doc("attendee-copy-missing-attendee", "AttendeeCopy for an address no component lists is refused.", documentsInput{Op: "attendeeCopy", Calendar: single, Attendee: "nobody@example.test", Participation: "accepted"}),
		doc("attendee-occurrence-copy-generated", "AttendeeOccurrenceCopy materializes a generated occurrence with the new PARTSTAT; the series is unchanged.", documentsInput{Op: "attendeeOccurrenceCopy", Calendar: vcalendar("", vev(series...)), RecurrenceID: "20260917T090000", Attendee: "me@example.test", Participation: "declined"}),
		doc("attendee-occurrence-copy-series", "AttendeeOccurrenceCopy without a recurrence ID answers the master.", documentsInput{Op: "attendeeOccurrenceCopy", Calendar: seriesCal, Attendee: "me@example.test", Participation: "tentative"}),
		// Organizer edits.
		doc("edit-title", "Changing the title bumps SEQUENCE, stamps DTSTAMP now and keeps the rest.", edit(single, "", "series", calendar.Edit{Title: "Planning v2"})),
		doc("edit-unchanged-keeps-parameters", "An unchanged title and notes keep their LANGUAGE and ALTREP parameters, a new location is added, and vendor data survives.", edit(vendor, "", "series", calendar.Edit{Title: "Planning", Notes: "Agenda", Location: "Room 4"})),
		doc("edit-text-escaped", "Edited text is TEXT-escaped (commas, semicolons, newlines).", edit(single, "", "series", calendar.Edit{Title: "Plan; review, decide", Notes: "Line 1\nLine 2"})),
		doc("edit-time-same-zone", "A new time in the property's own zone keeps its TZID and gains a VTIMEZONE derived from the IANA zone.", edit(single, "", "series", calendar.Edit{Title: "Planning", Start: zoned("2026-09-14T10:00:00+02:00", "Europe/Berlin"), End: zoned("2026-09-14T11:00:00+02:00", "Europe/Berlin")})),
		doc("edit-time-to-all-day", "A timed event made all-day writes DATE values and drops DURATION.", edit(vcalendar("", vev(with(without(meeting, "DTEND"), "DURATION:PT1H")...)), "", "series", calendar.Edit{Title: "Planning", Start: date("2026-09-14"), End: date("2026-09-15")})),
		doc("edit-time-mixed-kinds", "A date start with a timed end is refused.", edit(single, "", "series", calendar.Edit{Title: "Planning", Start: date("2026-09-14"), End: zoned("2026-09-14T11:00:00+02:00", "Europe/Berlin")})),
		doc("edit-time-end-before-start", "An end not after the start is refused.", edit(single, "", "series", calendar.Edit{Title: "Planning", Start: zoned("2026-09-14T10:00:00+02:00", "Europe/Berlin"), End: zoned("2026-09-14T10:00:00+02:00", "Europe/Berlin")})),
		doc("edit-time-wrong-offset", "An RFC 3339 time whose offset isn't the zone's is refused.", edit(single, "", "series", calendar.Edit{Title: "Planning", Start: zoned("2026-09-14T10:00:00+01:00", "Europe/Berlin"), End: zoned("2026-09-14T11:00:00+02:00", "Europe/Berlin")})),
		doc("edit-time-unknown-zone", "An unknown zone is refused.", edit(single, "", "series", calendar.Edit{Title: "Planning", Start: zoned("2026-09-14T10:00:00", "Mars/Olympus"), End: zoned("2026-09-14T11:00:00", "Mars/Olympus")})),
		doc("edit-time-second-fold-in-utc", "The second 02:30 of Berlin's fall-back has no local form: it is written in UTC.", edit(single, "", "series", calendar.Edit{Title: "Planning", Start: zoned("2026-10-25T02:30:00+01:00", "Europe/Berlin"), End: zoned("2026-10-25T03:30:00+01:00", "Europe/Berlin")})),
		doc("edit-occurrence-creates-override", "Editing a generated occurrence adds an override with its own SEQUENCE bump.", edit(vcalendar("", vev(series...)), "20260917T090000", "occurrence", calendar.Edit{Title: "Only Thursday"})),
		doc("edit-stored-override", "Editing a stored override changes only it.", edit(seriesCal, "20260916T090000", "occurrence", calendar.Edit{Title: "Moved again"})),
		doc("edit-series-timing-with-overrides", "Changing series timing while overrides exist is unsupported.", edit(seriesCal, "", "series", calendar.Edit{Title: "Planning", Start: zoned("2026-09-14T10:00:00+02:00", "Europe/Berlin"), End: zoned("2026-09-14T11:00:00+02:00", "Europe/Berlin")})),
		doc("edit-series-with-recurrence-id", "A series edit naming a recurrence ID is unsupported.", edit(seriesCal, "20260916T090000", "series", planning)),
		doc("edit-unknown-scope", "A scope other than series or occurrence is unsupported.", edit(single, "", "following", planning)),
		doc("edit-cancelled", "A cancelled event can't be edited.", edit(vcalendar("", vev(with(meeting, "STATUS:CANCELLED")...)), "", "series", planning)),
		doc("edit-occurrence-of-series-needs-id", "An occurrence edit of a series without a recurrence ID is refused.", edit(vcalendar("", vev(series...)), "", "occurrence", planning)),
		doc("edit-sequence-overflow", "A SEQUENCE that can't be incremented is refused.", edit(vcalendar("", vev(with(meeting, "SEQUENCE:18446744073709551615")...)), "", "series", planning)),
		doc("inspect-edit-organizer", "The organizer may edit; the event reads back with its key.", documentsInput{Op: "inspectEdit", Calendar: single, Attendee: "mailto:Host@Example.Test", Scope: "series"}),
		doc("inspect-edit-attendee", "An attendee may not edit a meeting.", documentsInput{Op: "inspectEdit", Calendar: single, Attendee: "me@example.test", Scope: "series"}),
		doc("inspect-edit-no-attendees", "An event without attendees is anyone's to edit.", documentsInput{Op: "inspectEdit", Calendar: vcalendar("", vev(without(meeting, "ATTENDEE", "ORGANIZER")...)), Attendee: "me@example.test", Scope: "series"}),
		doc("inspect-edit-generated-occurrence", "A generated occurrence inherits the master's organizer and times its own slot.", documentsInput{Op: "inspectEdit", Calendar: vcalendar("", vev(series...)), Attendee: "host@example.test", RecurrenceID: "20260917T090000", Scope: "occurrence"}),
		// New events.
		doc("create-timed-no-guests", "A new event without guests names only its organizer; DTSTAMP is the given now.", create(createInput{Organizer: "me@example.test", Title: "Focus", Start: zoned("2026-09-14T09:00:00+02:00", "Europe/Berlin"), End: zoned("2026-09-14T10:00:00+02:00", "Europe/Berlin")})),
		doc("create-with-guests", "With guests the organizer attends, accepted; guests need action with RSVP, in the order given.", create(createInput{Organizer: "me@example.test", Title: "Planning", Location: "Room 4", Start: zoned("2026-09-14T09:00:00+02:00", "Europe/Berlin"), End: zoned("2026-09-14T10:00:00+02:00", "Europe/Berlin"), Guests: []string{"b@example.test", "a@example.test"}})),
		doc("create-guest-is-organizer", "A guest equal to the organizer (any case) is no guest.", create(createInput{Organizer: "me@example.test", Title: "Solo", Start: zoned("2026-09-14T09:00:00+02:00", "Europe/Berlin"), End: zoned("2026-09-14T10:00:00+02:00", "Europe/Berlin"), Guests: []string{"Me@Example.Test"}})),
		doc("create-utc", "A UTC event is written in UTC without a VTIMEZONE.", create(createInput{Title: "UTC", Start: zoned("2026-09-14T07:00:00Z", "UTC"), End: zoned("2026-09-14T08:00:00Z", "UTC")})),
		doc("create-all-day", "An all-day event writes DATE values; the end is exclusive.", create(createInput{Title: "Holiday", Start: date("2026-09-14"), End: date("2026-09-16")})),
		doc("create-text-lines", "Title, location and notes are TEXT-escaped; CRLF and CR become line feeds.", create(createInput{Title: "Plan; review, decide", Location: "Room 1, Floor 2", Notes: "Line 1\r\nLine 2\rLine 3\\end", Start: zoned("2026-09-14T07:00:00Z", "UTC"), End: zoned("2026-09-14T08:00:00Z", "UTC")})),
		doc("create-weekly-local-time", "A repeating event keeps local time with its zone's VTIMEZONE, and the weekly preset names the start's weekday.", create(createInput{Organizer: "me@example.test", Title: "Weekly", Start: zoned("2026-09-14T09:00:00+02:00", "Europe/Berlin"), End: zoned("2026-09-14T10:00:00+02:00", "Europe/Berlin"), Repeat: "weekly"})),
		doc("create-missing-title", "A new event needs a title.", create(createInput{Start: zoned("2026-09-14T07:00:00Z", "UTC"), End: zoned("2026-09-14T08:00:00Z", "UTC")})),
		doc("created-details-zoned", "The invitation subject's start is the local time with the zone name.", documentsInput{Op: "createdDetails", Calendar: vcalendar("", vev(meeting...))}),
		doc("created-details-utc", "A UTC start is written with UTC.", documentsInput{Op: "createdDetails", Calendar: vcalendar("", vev(with(meeting, "DTSTART:20260914T070000Z")...))}),
		doc("created-details-date", "An all-day start is the date alone.", documentsInput{Op: "createdDetails", Calendar: vcalendar("", vev(with(meeting, "DTSTART;VALUE=DATE:20260914")...))}),
		doc("created-details-two-events", "More than one event is refused.", documentsInput{Op: "createdDetails", Calendar: seriesCal}),
		doc("repeat-none", "The none preset has no rule.", rule("none", zoned("2026-09-14T09:00:00+02:00", "Europe/Berlin"))),
		doc("repeat-daily", "Daily.", rule("daily", zoned("2026-09-14T09:00:00+02:00", "Europe/Berlin"))),
		doc("repeat-weekdays", "Weekdays is Monday to Friday whatever the start.", rule("weekdays", zoned("2026-09-13T09:00:00+02:00", "Europe/Berlin"))),
		doc("repeat-weekly-zone-weekday", "Weekly names the start's weekday in its own zone (Sunday 23:30 in New York is Monday in UTC).", rule("weekly", zoned("2026-09-13T23:30:00-04:00", "America/New_York"))),
		doc("repeat-monthly-31st", "Monthly repeats the start's day of the month.", rule("monthly", zoned("2026-08-31T09:00:00+02:00", "Europe/Berlin"))),
		doc("repeat-yearly-all-day", "Yearly, from an all-day start.", rule("yearly", calendar.CalendarTime{Kind: "date", Value: "2026-09-14", Timezone: "Europe/Berlin"})),
		doc("repeat-date-without-zone", "A start without a zone is refused, a date too.", rule("yearly", date("2026-09-14"))),
		doc("repeat-unknown-preset", "An unknown preset is refused.", rule("fortnightly", zoned("2026-09-14T09:00:00+02:00", "Europe/Berlin"))),
	}
}
