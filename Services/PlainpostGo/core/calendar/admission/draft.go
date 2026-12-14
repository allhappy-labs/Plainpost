package admission

import (
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// Draft is the event editor's draft (core-api-v1 `calendarDraft`): the times the
// editor holds as Unix milliseconds, the zone they are written in, and the
// calendar the draft would be saved to as the apps see it.
type Draft struct {
	Title        string           `json:"title"`
	Guests       []string         `json:"guests"`
	Location     string           `json:"location"`
	Notes        string           `json:"notes"`
	StartInstant int64            `json:"startInstant"`
	EndInstant   int64            `json:"endInstant"`
	AllDay       bool             `json:"allDay"`
	TimeZone     string           `json:"timeZone"`
	Repeat       string           `json:"repeat"`
	Meeting      string           `json:"meeting"` // none, google_meet, zoom (the person's own meeting link, whatever its service)
	CalendarID   string           `json:"calendarID"`
	Calendar     *DraftCollection `json:"calendar,omitempty"`
	ZoomLink     *string          `json:"zoomLink,omitempty"` // the personal meeting link (the wire keeps its first name)
}

// DraftCollection is the calendar a draft names (core-api-v1 `calendarWireCollection`).
type DraftCollection struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Color      string `json:"color"`
	Timezone   string `json:"timezone"`
	Writable   bool   `json:"writable"`
	Scheduling bool   `json:"scheduling"`
	Meet       bool   `json:"meet"`
}

// DraftProblem is the first thing in the way of saving a draft
// (core-api-v1 `calendarDraftProblem`): Field names the text for tooLong and
// invalidCharacters, Guest the guest as typed for invalidGuest.
type DraftProblem struct {
	Code  string `json:"code"`
	Field string `json:"field,omitempty"`
	Guest string `json:"guest,omitempty"`
}

func (p *DraftProblem) Error() string { return "calendar draft: " + p.Code }

// The editor's limits: the Node's create admission (calendar.ValidateCreate),
// except the guest cap, which counts the organizer (the draft doesn't know who
// that is; CreateService drops them before its own cap).
const (
	draftMaxTitle    = 1024
	draftMaxLocation = 4096
	draftMaxNotes    = 16000
	draftMaxGuests   = 50
	draftMaxGuest    = 320 // UTF-8 bytes
	draftMinYear     = 1970
	draftMaxYear     = 2100
)

// ValidateDraft is phase 7 decision 11's ValidateCalendarDraft: the wire create
// a draft is saved as, or its first problem in the editor's order (the text,
// the calendar's presence, the zone, the interval, the range, the guests, then
// the chosen calendar and the meeting link). Every create it returns passes
// calendar.ValidateCreate. Pinned by calendar-draft-v1.
func ValidateDraft(d Draft) (calendar.Create, *DraftProblem) {
	if problem := d.validation(); problem != nil {
		return calendar.Create{}, problem
	}
	chosen := d.Calendar
	if chosen == nil || chosen.ID != d.CalendarID || !chosen.Writable {
		return calendar.Create{}, &DraftProblem{Code: "noCalendar"}
	}
	location := trimDraftSpace(d.Location)
	notes := d.Notes
	conference := "none"
	switch d.Meeting {
	case "google_meet":
		if !chosen.Meet {
			return calendar.Create{}, &DraftProblem{Code: "meetUnavailable"}
		}
		conference = "google_meet"
	case "zoom":
		// The person's own meeting link (Zoom, Meet, Teams or any other room): the wire names it zoom, as it did when
		// only Zoom links were taken.
		link, ok := "", false
		if d.ZoomLink != nil {
			link, ok = personalMeetingLink(*d.ZoomLink)
		}
		if !ok {
			return calendar.Create{}, &DraftProblem{Code: "noZoomLink"}
		}
		if location == "" {
			location = link
		}
		line := "Join meeting: " + link
		if notes != "" {
			line += "\n" + notes
		}
		notes = line
		if utf8.RuneCountInString(notes) > draftMaxNotes {
			return calendar.Create{}, &DraftProblem{Code: "tooLong", Field: "notes"}
		}
		if utf8.RuneCountInString(location) > draftMaxLocation {
			return calendar.Create{}, &DraftProblem{Code: "tooLong", Field: "location"}
		}
	}
	zone, _ := draftZone(d.TimeZone) // validation checked it
	start, end := d.wireRange(zone)
	return calendar.Create{
		Calendar:   calendar.CalendarID(d.CalendarID),
		Title:      trimDraftSpace(d.Title),
		Location:   location,
		Notes:      notes,
		Start:      d.wireTime(start, zone),
		End:        d.wireTime(end, zone),
		Repeat:     d.Repeat,
		Guests:     normalizedGuests(d.Guests),
		Conference: conference,
	}, nil
}

// validation is what is wrong with the draft on its own.
func (d Draft) validation() *DraftProblem {
	title, location := trimDraftSpace(d.Title), trimDraftSpace(d.Location)
	switch {
	case title == "":
		return &DraftProblem{Code: "missingTitle"}
	case utf8.RuneCountInString(title) > draftMaxTitle:
		return &DraftProblem{Code: "tooLong", Field: "title"}
	case utf8.RuneCountInString(location) > draftMaxLocation:
		return &DraftProblem{Code: "tooLong", Field: "location"}
	case utf8.RuneCountInString(d.Notes) > draftMaxNotes:
		return &DraftProblem{Code: "tooLong", Field: "notes"}
	case strings.ContainsFunc(title, unicode.IsControl):
		return &DraftProblem{Code: "invalidCharacters", Field: "title"}
	case strings.ContainsFunc(location, unicode.IsControl):
		return &DraftProblem{Code: "invalidCharacters", Field: "location"}
	case strings.ContainsFunc(d.Notes, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' }):
		return &DraftProblem{Code: "invalidCharacters", Field: "notes"}
	case d.CalendarID == "":
		return &DraftProblem{Code: "noCalendar"}
	}
	zone, ok := draftZone(d.TimeZone)
	if !ok {
		return &DraftProblem{Code: "invalidTimeZone"}
	}
	start, end := d.wireRange(zone)
	if !end.After(start) {
		return &DraftProblem{Code: "endBeforeStart"}
	}
	if year := start.Year(); year < draftMinYear || year > draftMaxYear || end.After(start.AddDate(1, 0, 0)) {
		return &DraftProblem{Code: "dateOutOfRange"}
	}
	for _, guest := range d.Guests {
		if !validDraftGuest(guest) {
			return &DraftProblem{Code: "invalidGuest", Guest: guest}
		}
	}
	if len(normalizedGuests(d.Guests)) > draftMaxGuests {
		return &DraftProblem{Code: "tooManyGuests"}
	}
	return nil
}

func draftZone(name string) (*time.Location, bool) {
	if !calendar.CanonicalTimeZone(name) {
		return nil, false
	}
	zone, err := time.LoadLocation(name)
	return zone, err == nil
}

// wireRange is what the create covers, in zone: a timed draft's whole seconds
// (the wire's), an all-day draft's whole days with an exclusive end wherever its
// times fell (a time during a day takes that day in; an empty range is its one
// day; a backwards one stays backwards for validation to refuse).
func (d Draft) wireRange(zone *time.Location) (time.Time, time.Time) {
	if !d.AllDay {
		second := func(ms int64) time.Time {
			s := ms / 1000
			if ms%1000 < 0 {
				s--
			}
			return time.Unix(s, 0).In(zone)
		}
		return second(d.StartInstant), second(d.EndInstant)
	}
	end := time.UnixMilli(d.EndInstant).In(zone)
	first, endDay := startOfDay(time.UnixMilli(d.StartInstant), zone), startOfDay(end, zone)
	switch {
	case endDay.Before(first):
		return first, endDay
	case endDay.Equal(end):
		if endDay.Equal(first) {
			return first, nextDay(first, zone)
		}
		return first, endDay
	default:
		return first, nextDay(endDay, zone)
	}
}

func startOfDay(t time.Time, zone *time.Location) time.Time {
	y, m, d := t.In(zone).Date()
	return calendar.WallDay(y, m, d, zone)
}

func nextDay(day time.Time, zone *time.Location) time.Time {
	y, m, d := day.In(zone).Date()
	return calendar.WallDay(y, m, d+1, zone)
}

// wireTime names a timed value's instant with the zone's offset (it reads as the
// wall time and stays the right instant in a fold) and an all-day value's date.
func (d Draft) wireTime(t time.Time, zone *time.Location) calendar.CalendarTime {
	if d.AllDay {
		return calendar.CalendarTime{Kind: "date", Value: t.In(zone).Format("2006-01-02"), Timezone: d.TimeZone}
	}
	return calendar.CalendarTime{Kind: "date_time", Value: t.In(zone).Format(time.RFC3339), Timezone: d.TimeZone}
}

// trimDraftSpace trims what the editor trims: Unicode white space and line
// breaks, and U+200B, which Foundation's whitespacesAndNewlines includes.
func trimDraftSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == '​' })
}

// normalizedAddress is an address as Plainpost compares them: trimmed, the
// address inside any "Name <...>", lowercased as Swift's lowercased() does: each
// scalar's full mapping on its own (Unicode.Scalar.Properties.lowercaseMapping;
// İ is i and a combining dot), with no context, so Σ is σ even word-finally.
// strings.ToLower's one-rune mappings would make İ a bare i.
func normalizedAddress(value string) string {
	trimmed := trimDraftSpace(value)
	if open := strings.LastIndexByte(trimmed, '<'); open >= 0 {
		if close := strings.IndexByte(trimmed[open+1:], '>'); close >= 0 {
			trimmed = trimDraftSpace(trimmed[open+1 : open+1+close])
		}
	}
	return swiftLower.String(trimmed)
}

var swiftLower = cases.Lower(language.Und, cases.HandleFinalSigma(false))

// normalizedGuests are the guests normalized, the first of each address kept.
func normalizedGuests(guests []string) []string {
	out := make([]string, 0, len(guests))
	seen := make(map[string]bool, len(guests))
	for _, guest := range guests {
		address := normalizedAddress(guest)
		if !seen[address] {
			seen[address] = true
			out = append(out, address)
		}
	}
	return out
}

// validDraftGuest is an address that can be invited, normalized: at most 320
// UTF-8 bytes, a dot-atom on each side of the @ (non-ASCII taken as is) and a
// dotted domain.
func validDraftGuest(value string) bool {
	address := normalizedAddress(value)
	parts := strings.Split(address, "@")
	if len(address) > draftMaxGuest || len(parts) != 2 || !strings.Contains(parts[1], ".") {
		return false
	}
	return dotAtom(parts[0]) && dotAtom(parts[1])
}

func dotAtom(text string) bool {
	for _, atom := range strings.Split(text, ".") {
		if atom == "" {
			return false
		}
		for _, r := range atom {
			if r < utf8.RuneSelf && !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.ContainsRune("!#$%&'*+-/=?^_`{|}~", r)) {
				return false
			}
		}
	}
	return true
}

var meetingHostPattern = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)*$`)

// personalMeetingLink is the saved personal meeting link (any service's: Zoom, Google Meet, Teams, Webex, Whereby,
// Jitsi…) when it is http or https with a host of letters, digits, hyphens and dots; a percent-encoded host, a port
// and a link carrying a user are refused, and so is a path that doesn't decode to UTF-8. It reads the link as
// Swift's URLComponents(string:) does (swift-foundation's parser, which encodes invalid characters): a character
// outside RFC 3986 in the path, query or fragment, a % that starts no escape and a second # are percent-encoded,
// not refused, and the link sent is that encoded string (URL.absoluteString). An empty port (`host:`) is no port.
// Swift's twin is PersonalMeetingLink.validated. Captured in calendar-draft-v1 (`zoom-…`, `meeting-link-…`).
func personalMeetingLink(raw string) (string, bool) {
	trimmed := trimDraftSpace(raw)
	prefix := ""
	for _, scheme := range []string{"https://", "http://"} {
		if len(trimmed) >= len(scheme) && strings.EqualFold(trimmed[:len(scheme)], scheme) {
			prefix = trimmed[:len(scheme)]
			break
		}
	}
	if prefix == "" {
		return "", false
	}
	rest := trimmed[len(prefix):]
	authorityEnd := strings.IndexAny(rest, "/?#")
	if authorityEnd < 0 {
		authorityEnd = len(rest)
	}
	authority, rest := rest[:authorityEnd], rest[authorityEnd:]
	if strings.Contains(authority, "@") {
		return "", false // a user, even an empty one
	}
	host, port, hasPort := strings.Cut(authority, ":")
	if hasPort && port != "" {
		return "", false // a port, or no URL at all
	}
	if !meetingHostPattern.MatchString(asciiLower(host)) {
		return "", false
	}
	rest, fragment, hasFragment := strings.Cut(rest, "#") // a later # is the fragment's, encoded
	path, query, hasQuery := strings.Cut(rest, "?")
	path = percentEncodeURLPart(path, urlPathCharacters)
	if decoded, ok := percentDecode(path); !ok || !utf8.ValidString(decoded) {
		return "", false
	}
	link := prefix + authority + path
	if hasQuery {
		link += "?" + percentEncodeURLPart(query, urlQueryCharacters)
	}
	if hasFragment {
		link += "#" + percentEncodeURLPart(fragment, urlQueryCharacters)
	}
	return link, true
}

// RFC 3986's characters for a path (pchar and /) and for a query or fragment
// (pchar, / and ?).
const (
	urlPathCharacters  = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~!$&'()*+,;=:@/"
	urlQueryCharacters = urlPathCharacters + "?"
)

// percentEncodeURLPart encodes every byte outside allowed as %XX (upper-case
// hex), keeping escapes already there (their case too); a % that starts no
// escape of two hex digits is %25.
func percentEncodeURLPart(s, allowed string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			b.WriteString(s[i : i+3])
			i += 2
		case c != '%' && strings.IndexByte(allowed, c) >= 0:
			b.WriteByte(c)
		default:
			const hex = "0123456789ABCDEF"
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// percentDecode decodes an encoded part (every % starts an escape).
func percentDecode(s string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2]) {
			return "", false
		}
		b.WriteByte(unhex(s[i+1])<<4 | unhex(s[i+2]))
		i += 2
	}
	return b.String(), true
}

func isHex(c byte) bool { return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F' }

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c <= 'F':
		return c - 'A' + 10
	default:
		return c - 'a' + 10
	}
}

// asciiLower lowercases ASCII letters only: Swift lowercases the
// percent-encoded host, so a non-ASCII letter (the Kelvin sign) never becomes k.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
