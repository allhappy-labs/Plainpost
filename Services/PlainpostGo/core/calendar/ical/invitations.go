package calendarical

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/emersion/go-ical"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

func ParseInvitations(raw []byte) ([]calendar.Invitation, error) {
	doc, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	out := []calendar.Invitation{}
	method := strings.ToUpper(textProp(doc.Calendar.Component, "METHOD"))
	for _, event := range doc.Calendar.Events() {
		c := event.Component
		v := calendar.Invitation{UID: textProp(c, "UID"), Organizer: strings.TrimPrefix(strings.ToLower(textProp(c, "ORGANIZER")), "mailto:"), Method: method, Payload: append([]byte(nil), raw...)}
		if v.UID == "" || len(v.UID) > 512 || len(v.Organizer) > 512 || len(method) > 32 {
			return nil, calendar.ErrInvalid
		}
		stamp, err := time.Parse("20060102T150405Z", textProp(c, "DTSTAMP"))
		if err != nil {
			return nil, calendar.ErrInvalid
		}
		v.Stamp = stamp.UTC().Format(time.RFC3339)
		seq := textProp(c, "SEQUENCE")
		if seq != "" {
			v.Sequence, err = strconv.ParseUint(seq, 10, 53)
			if err != nil {
				return nil, calendar.ErrInvalid
			}
		}
		if p := c.Props.Get("RECURRENCE-ID"); p != nil {
			if p.Params.Get("RANGE") != "" {
				return nil, calendar.ErrInvalid
			}
			resolver := newResolver(doc, "UTC", stamp.Year(), &expansion{ctx: context.Background()})
			value, e := resolver.parse(p)
			if e != nil {
				return nil, calendar.ErrInvalid
			}
			if isDate(p) {
				v.RecurrenceID = value.Format("20060102")
			} else if p.Params.Get("TZID") == "" && !strings.HasSuffix(p.Value, "Z") {
				v.RecurrenceID = value.Format("20060102T150405")
			} else {
				v.RecurrenceID = value.UTC().Format(time.RFC3339)
			}
		}
		for _, p := range c.Props["ATTENDEE"] {
			a := strings.TrimPrefix(strings.ToLower(p.Value), "mailto:")
			if len(a) > 512 {
				return nil, calendar.ErrInvalid
			}
			v.Attendees = append(v.Attendees, a)
		}
		canonical := semanticComponent(c)
		for _, component := range doc.Calendar.Children {
			if component.Name == "VTIMEZONE" {
				zone, _ := json.Marshal(semanticComponent(component))
				canonical = append(canonical, string(zone))
			}
		}
		sort.Strings(canonical)
		bytes, _ := json.Marshal(struct {
			Method  string
			Content []string
		}{method, canonical})
		v.Revision = fmt.Sprintf("%x", sha256.Sum256(bytes))
		out = append(out, v)
		// Bounded by the decoder's component limit; callers group and bound reads.
		if len(out) > 2000 {
			return nil, calendar.ErrInvalid
		}
	}
	if len(out) == 0 {
		return nil, calendar.ErrInvalid
	}
	return out, nil
}
func semanticComponent(c *ical.Component) []string {
	out := []string{c.Name}
	for name, props := range c.Props {
		for _, p := range props {
			params := []string{}
			for k, vs := range p.Params {
				values := append([]string(nil), vs...)
				sort.Strings(values)
				params = append(params, k+"="+strings.Join(values, ","))
			}
			sort.Strings(params)
			out = append(out, name+";"+strings.Join(params, ";")+":"+p.Value)
		}
	}
	for _, child := range c.Children {
		b, _ := json.Marshal(semanticComponent(child))
		out = append(out, string(b))
	}
	sort.Strings(out)
	return out
}

// ReconcileInvitation changes only a matching attendee copy. Original recurrence
// identity selects exceptions; other components and attendee replies survive.
func ReconcileInvitation(resource calendar.Resource, v calendar.Invitation) ([]byte, error) {
	old, err := Decode(resource.Data)
	if err != nil {
		return nil, err
	}
	incoming, err := Decode(v.Payload)
	if err != nil {
		return nil, err
	}
	oldRows, err := ParseInvitations(resource.Data)
	if err != nil {
		return nil, err
	}
	newRows, err := ParseInvitations(v.Payload)
	if err != nil {
		return nil, err
	}
	var next *ical.Component
	for i, e := range newRows {
		if e.UID == v.UID && e.Organizer == v.Organizer && e.RecurrenceID == v.RecurrenceID {
			if next != nil {
				return nil, calendar.ErrConflict
			}
			next = cloneComponent(incoming.Calendar.Events()[i].Component)
		}
	}
	if next == nil {
		return nil, calendar.ErrInvalid
	}
	index := -1
	for i, e := range oldRows {
		if e.UID == v.UID && e.Organizer == v.Organizer && e.RecurrenceID == v.RecurrenceID {
			if index != -1 {
				return nil, calendar.ErrConflict
			}
			index = i
		}
	}
	if index < 0 && v.RecurrenceID != "" && (v.Method == "REQUEST" || v.Method == "CANCEL") {
		target, e := materializeInvitationOccurrence(old, incoming, next, v)
		if e != nil {
			return nil, e
		}
		oldRows, e = parseInvitationsFromDocument(old)
		if e != nil {
			return nil, e
		}
		for i, event := range old.Calendar.Events() {
			if event.Component == target {
				index = i
			}
		}
	}
	if index < 0 {
		return nil, calendar.ErrNotFound
	}
	previous := oldRows[index]
	if calendar.NewerInvitation(previous, v) {
		return nil, calendar.ErrConflict
	}
	target := old.Calendar.Events()[index].Component
	var attendee *ical.Prop
	for i := range target.Props["ATTENDEE"] {
		p := &target.Props["ATTENDEE"][i]
		if strings.EqualFold(strings.TrimPrefix(p.Value, "mailto:"), v.AttendeeAddress) {
			attendee = p
		}
	}
	if attendee == nil || v.AttendeeAddress == "" {
		return nil, calendar.ErrInvalid
	}
	if v.Method == "REPLY" {
		if previous.Sequence != v.Sequence {
			return nil, calendar.ErrConflict
		}
		var participation string
		for _, p := range next.Props["ATTENDEE"] {
			if strings.EqualFold(strings.TrimPrefix(p.Value, "mailto:"), v.AttendeeAddress) {
				participation = p.Params.Get("PARTSTAT")
			}
		}
		if participation != "ACCEPTED" && participation != "DECLINED" && participation != "TENTATIVE" {
			return nil, calendar.ErrInvalid
		}
		attendee.Params.Set("PARTSTAT", participation)
	} else if v.Method == "CANCEL" {
		for i, e := range oldRows {
			if e.UID == v.UID && e.Organizer == v.Organizer && (v.RecurrenceID == "" || e.RecurrenceID == v.RecurrenceID) {
				c := old.Calendar.Events()[i].Component
				// Raw values: SetText would mark the INTEGER SEQUENCE and the
				// DATE-TIME DTSTAMP as VALUE=TEXT.
				c.Props.SetText("STATUS", "CANCELLED")
				c.Props.Set(&ical.Prop{Name: "SEQUENCE", Value: strconv.FormatUint(v.Sequence, 10), Params: ical.Params{}})
				c.Props.Set(&ical.Prop{Name: "DTSTAMP", Value: strings.ReplaceAll(strings.ReplaceAll(v.Stamp, "-", ""), ":", ""), Params: ical.Params{}})
			}
		}
	} else if v.Method == "REQUEST" {
		if textProp(target, "STATUS") == "CANCELLED" {
			return nil, calendar.ErrConflict
		}
		found := false
		for i := range next.Props["ATTENDEE"] {
			p := &next.Props["ATTENDEE"][i]
			if strings.EqualFold(strings.TrimPrefix(p.Value, "mailto:"), v.AttendeeAddress) {
				found = true
				if !strings.EqualFold(p.Params.Get("RSVP"), "TRUE") {
					p.Params.Set("PARTSTAT", attendee.Params.Get("PARTSTAT"))
				}
			}
		}
		if !found {
			return nil, calendar.ErrInvalid
		}
		if err := reconcileInvitationZones(old, incoming, target, next); err != nil {
			return nil, err
		}
		for i, child := range old.Calendar.Children {
			if child == target {
				old.Calendar.Children[i] = next
			}
		}
	} else {
		return nil, calendar.ErrInvalid
	}
	delete(old.Calendar.Props, "METHOD")
	return encode(old.Calendar)
}

func parseInvitationsFromDocument(doc Document) ([]calendar.Invitation, error) {
	raw, err := encode(doc.Calendar)
	if err != nil {
		return nil, err
	}
	return ParseInvitations(raw)
}

// Reuse the bounded recurrence-membership path used by occurrence edits. The
// incoming identity is translated into the linked master's original time basis.
func materializeInvitationOccurrence(old, incoming Document, next *ical.Component, v calendar.Invitation) (*ical.Component, error) {
	var master *ical.Component
	for _, event := range old.Calendar.Events() {
		c := event.Component
		if textProp(c, "UID") == v.UID && address(rawProp(c, "ORGANIZER")) == v.Organizer && c.Props.Get("RECURRENCE-ID") == nil {
			if master != nil {
				return nil, calendar.ErrConflict
			}
			master = c
		}
	}
	if master == nil || (master.Props.Get("RRULE") == nil && master.Props.Get("RDATE") == nil) {
		return nil, calendar.ErrNotFound
	}
	p := next.Props.Get("RECURRENCE-ID")
	if p == nil || len(p.Value) < 4 || isDate(p) != isDate(master.Props.Get("DTSTART")) {
		return nil, calendar.ErrInvalid
	}
	year, _ := strconv.Atoi(p.Value[:4])
	incomingResolver := newResolver(incoming, "UTC", year+2, &expansion{ctx: context.Background()})
	slot, err := incomingResolver.parse(p)
	if err != nil {
		return nil, err
	}
	resolver := newResolver(old, "UTC", year+2, &expansion{ctx: context.Background()})
	start, err := resolver.parse(master.Props.Get("DTSTART"))
	if err != nil {
		return nil, err
	}
	rid := identityTime(slot.In(start.Location()), master.Props.Get("DTSTART"))
	return editTarget(old.Calendar, resolver, rid, "occurrence")
}

// VTIMEZONE definitions are part of a REQUEST's meaning. Replace a changed
// definition only when it cannot change retained components; collisions need
// review instead of changing another occurrence's effective instant.
func reconcileInvitationZones(old, incoming Document, target, next *ical.Component) error {
	index := func(doc Document) (map[string]*ical.Component, error) {
		out := map[string]*ical.Component{}
		for _, c := range doc.Calendar.Children {
			if c.Name != "VTIMEZONE" {
				continue
			}
			id := textProp(c, "TZID")
			if id == "" || out[id] != nil {
				return nil, calendar.ErrConflict
			}
			out[id] = c
		}
		return out, nil
	}
	existing, err := index(old)
	if err != nil {
		return err
	}
	provided, err := index(incoming)
	if err != nil {
		return err
	}
	referenced := func(c *ical.Component) map[string]bool {
		out := map[string]bool{}
		walk(c, func(c *ical.Component) {
			for _, props := range c.Props {
				for _, p := range props {
					if id := p.Params.Get("TZID"); id != "" {
						out[id] = true
					}
				}
			}
		})
		return out
	}
	for id := range referenced(next) {
		replacement := provided[id]
		previous := existing[id]
		if replacement == nil {
			if previous == nil {
				if _, err := time.LoadLocation(id); err != nil {
					return calendar.ErrInvalid
				}
			}
			continue
		}
		if previous != nil {
			left, _ := json.Marshal(semanticComponent(previous))
			right, _ := json.Marshal(semanticComponent(replacement))
			if string(left) == string(right) {
				continue
			}
			for _, c := range old.Calendar.Children {
				if c != target && c.Name != "VTIMEZONE" && referenced(c)[id] {
					return calendar.ErrConflict
				}
			}
			for i, c := range old.Calendar.Children {
				if c == previous {
					old.Calendar.Children[i] = cloneComponent(replacement)
				}
			}
		} else {
			old.Calendar.Children = append(old.Calendar.Children, cloneComponent(replacement))
		}
	}
	// A required custom zone must resolve in the resulting calendar before bytes
	// are eligible for a provider write.
	year := time.Now().Year()
	if p := next.Props.Get("DTSTART"); p != nil && len(p.Value) >= 4 {
		if y, e := strconv.Atoi(p.Value[:4]); e == nil {
			year = y
		}
	}
	resolver := newResolver(old, "UTC", year+2, &expansion{ctx: context.Background()})
	if err := resolver.check(next); err != nil {
		return err
	}
	_, _, err = resolver.interval(next)
	return err
}

// Invitation display bounds from node-calendar-v1 nativeInvitation. They keep a
// full 200-invitation read within the 1 MiB response ceiling.
const (
	maxInvitationText       = 512
	maxInvitationMeetingURL = 1024
)

// InvitationDetails reads display values for exactly the invitation's own
// component (UID, organizer and original recurrence identity) from its payload.
func InvitationDetails(v calendar.Invitation) (calendar.InvitationDetails, error) {
	key := detailsKey{payload: string(v.Payload), uid: v.UID, organizer: v.Organizer, recurrenceID: v.RecurrenceID, year: time.Now().UTC().Year()}
	if d, err, ok := detailsMemo.get(key); ok {
		return d, err
	}
	d, err := invitationDetails(v)
	detailsMemo.put(key, d, err)
	return d, err
}

func invitationDetails(v calendar.Invitation) (calendar.InvitationDetails, error) {
	doc, err := Decode(v.Payload)
	if err != nil {
		return calendar.InvitationDetails{}, err
	}
	rows, err := ParseInvitations(v.Payload)
	if err != nil {
		return calendar.InvitationDetails{}, err
	}
	events := doc.Calendar.Events()
	var match *ical.Component
	for i, row := range rows {
		if i < len(events) && row.UID == v.UID && row.Organizer == v.Organizer && row.RecurrenceID == v.RecurrenceID {
			if match != nil {
				return calendar.InvitationDetails{}, calendar.ErrConflict
			}
			match = events[i].Component
		}
	}
	if match == nil {
		return calendar.InvitationDetails{}, calendar.ErrNotFound
	}
	d := calendar.InvitationDetails{Title: displayText(textProp(match, "SUMMARY")), Location: displayText(textProp(match, "LOCATION"))}
	resolver := newResolver(doc, "UTC", time.Now().UTC().Year()+2, &expansion{ctx: context.Background()})
	if s, e, err := resolver.interval(match); err == nil {
		startProp := match.Props.Get("DTSTART")
		endProp := match.Props.Get("DTEND")
		if endProp == nil {
			endProp = startProp
		}
		start, end := resolver.wire(s, startProp), resolver.wire(e, endProp)
		d.Start, d.End = &start, &end
	}
	for _, candidate := range []string{rawProp(match, "X-GOOGLE-CONFERENCE"), rawProp(match, "URL"), d.Location} {
		if link := meetingURL(candidate); link != "" {
			d.MeetingURL = &link
			break
		}
	}
	return d, nil
}

// detailsMemo keeps InvitationDetails' answers (G5: an invitation read of 200 IDs decoded each payload twice on every
// read). The answer is a function of the key alone: the payload, the identity it selects, and the year that bounds the
// zone resolver. At most maxMemoDetails answers or maxMemoDetailBytes of payload are kept; past either it starts over.
var detailsMemo invitationDetailsMemo

const (
	maxMemoDetails     = 2048
	maxMemoDetailBytes = 16 << 20
)

type detailsKey struct {
	payload, uid, organizer, recurrenceID string
	year                                  int
}

type detailsEntry struct {
	details calendar.InvitationDetails
	err     error
}

type invitationDetailsMemo struct {
	mu      sync.Mutex
	entries map[detailsKey]detailsEntry
	bytes   int
}

func (m *invitationDetailsMemo) get(key detailsKey) (calendar.InvitationDetails, error, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[key]
	return copyDetails(e.details), e.err, ok
}

func (m *invitationDetailsMemo) put(key detailsKey, d calendar.InvitationDetails, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(key.payload) > maxMemoDetailBytes {
		return
	}
	if m.entries == nil || len(m.entries) >= maxMemoDetails || m.bytes+len(key.payload) > maxMemoDetailBytes {
		m.entries, m.bytes = map[detailsKey]detailsEntry{}, 0
	}
	if _, ok := m.entries[key]; !ok {
		m.bytes += len(key.payload)
	}
	m.entries[key] = detailsEntry{copyDetails(d), err}
}

// copyDetails copies the answer's pointed-to values, so no caller shares them with the memo.
func copyDetails(d calendar.InvitationDetails) calendar.InvitationDetails {
	if d.Start != nil {
		start := *d.Start
		d.Start = &start
	}
	if d.End != nil {
		end := *d.End
		d.End = &end
	}
	if d.MeetingURL != nil {
		link := *d.MeetingURL
		d.MeetingURL = &link
	}
	return d
}

// displayText bounds untrusted text to the nativeInvitation wire limit
// (code points) without splitting UTF-8 and removes NUL, which the closed
// calendar codec rejects.
func displayText(s string) string {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "")
	if utf8.RuneCountInString(s) <= maxInvitationText {
		return s
	}
	count := 0
	for index := range s {
		if count == maxInvitationText {
			return s[:index]
		}
		count++
	}
	return s
}

// meetingURL returns the first https URL token with a host and no userinfo.
// Clients apply their own stricter link policy before offering it.
func meetingURL(text string) string {
	for _, token := range strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("<>\"'(),;", r) }) {
		if utf8.RuneCountInString(token) > maxInvitationMeetingURL || !strings.HasPrefix(strings.ToLower(token), "https://") {
			continue
		}
		u, err := url.Parse(token)
		if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.User != nil || strings.ContainsFunc(token, unicode.IsControl) {
			continue
		}
		return token
	}
	return ""
}
