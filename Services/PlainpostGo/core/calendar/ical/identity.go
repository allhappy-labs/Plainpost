package calendarical

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/emersion/go-ical"
)

// ResourceIdentities lists the scheduling identities of one complete CalDAV
// resource for the UID index. A recurrence identity is compared as an instant
// using its own TZID or embedded VTIMEZONE, as a date for all-day values, or as
// a local time when floating. Any component that cannot be identified makes the
// whole resource unindexed, so it can never be chosen by partial evidence.
func ResourceIdentities(raw []byte) ([]calendar.ResourceIdentity, error) {
	doc, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	out := []calendar.ResourceIdentity{}
	seen := map[string]bool{}
	for _, event := range doc.Calendar.Events() {
		c := event.Component
		uid := textProp(c, "UID")
		if uid == "" || len(uid) > 512 {
			return nil, calendar.ErrInvalid
		}
		organizer := strings.ToLower(address(rawProp(c, "ORGANIZER")))
		if len(organizer) > 512 {
			return nil, calendar.ErrInvalid
		}
		row := calendar.ResourceIdentity{UID: uid, Organizer: organizer, Cancelled: strings.EqualFold(rawProp(c, "STATUS"), "CANCELLED")}
		if p := c.Props.Get("RECURRENCE-ID"); p != nil {
			key, err := recurrenceIdentityKey(doc, p)
			if err != nil {
				return nil, err
			}
			row.RecurrenceKey, row.NativeRecurrenceID = key, p.Value
		} else {
			row.Recurring = c.Props.Get("RRULE") != nil || c.Props.Get("RDATE") != nil
		}
		if len(row.NativeRecurrenceID) > 512 {
			return nil, calendar.ErrInvalid
		}
		identity := row.UID + "\x00" + row.Organizer + "\x00" + row.RecurrenceKey
		if seen[identity] {
			return nil, calendar.ErrConflict
		}
		seen[identity] = true
		out = append(out, row)
	}
	return out, nil
}

func recurrenceIdentityKey(doc Document, p *ical.Prop) (string, error) {
	if p.Params.Get("RANGE") != "" || len(p.Value) < 8 {
		return "", calendar.ErrInvalid
	}
	if isDate(p) {
		if _, err := time.Parse("20060102", p.Value); err != nil {
			return "", calendar.ErrInvalid
		}
		return "D:" + p.Value, nil
	}
	if p.Params.Get("TZID") == "" && !strings.HasSuffix(p.Value, "Z") {
		if _, err := time.Parse("20060102T150405", p.Value); err != nil {
			return "", calendar.ErrInvalid
		}
		return "F:" + p.Value, nil
	}
	year, _ := strconv.Atoi(p.Value[:4])
	resolver := newResolver(doc, "UTC", year+2, &expansion{ctx: context.Background()})
	instant, err := resolver.parse(p)
	if err != nil {
		return "", err
	}
	return "T:" + instant.UTC().Format(time.RFC3339), nil
}

// OccurrenceRecurrenceID translates a canonical recurrence key into the native
// RECURRENCE-ID value of a generated occurrence of the resource's series
// master, in the master's own DTSTART basis. It never selects a component; the
// codecs still verify recurrence-set membership before any write.
func OccurrenceRecurrenceID(raw []byte, uid, key string) (string, error) {
	doc, err := Decode(raw)
	if err != nil {
		return "", err
	}
	var master *ical.Component
	for _, event := range doc.Calendar.Events() {
		c := event.Component
		if textProp(c, "UID") == uid && c.Props.Get("RECURRENCE-ID") == nil {
			if master != nil {
				return "", calendar.ErrConflict
			}
			master = c
		}
	}
	if master == nil {
		return "", calendar.ErrNotFound
	}
	start := master.Props.Get("DTSTART")
	if start == nil || len(key) < 3 {
		return "", calendar.ErrInvalid
	}
	value := key[2:]
	switch key[:2] {
	case "D:":
		if !isDate(start) {
			return "", calendar.ErrConflict
		}
		return value, nil
	case "F:":
		if isDate(start) || start.Params.Get("TZID") != "" || strings.HasSuffix(start.Value, "Z") {
			return "", calendar.ErrConflict
		}
		return value, nil
	case "T:":
		if isDate(start) || start.Params.Get("TZID") == "" && !strings.HasSuffix(start.Value, "Z") {
			return "", calendar.ErrConflict
		}
		instant, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return "", calendar.ErrInvalid
		}
		resolver := newResolver(doc, "UTC", instant.Year()+2, &expansion{ctx: context.Background()})
		begin, err := resolver.parse(start)
		if err != nil {
			return "", err
		}
		return identityTime(instant.In(begin.Location()), start), nil
	}
	return "", errors.New("invalid_recurrence_key")
}

// ReplyForInvitation builds the iTIP REPLY for a response saved to an existing
// attendee copy. When the invitation is a newer revision than the copy, the
// REPLY carries the invitation's own UID, RECURRENCE-ID and SEQUENCE; the copy
// itself keeps organizer-owned content.
func ReplyForInvitation(doc Document, nativeRecurrenceID string, v calendar.Invitation, participation calendar.Participation) ([]byte, error) {
	reply, err := Reply(doc, nativeRecurrenceID, v.AttendeeAddress, participation)
	if err != nil || len(v.Payload) == 0 {
		return reply, err
	}
	incoming, err := Decode(v.Payload)
	if err != nil {
		return reply, nil
	}
	var source *ical.Component
	for _, event := range incoming.Calendar.Events() {
		c := event.Component
		if textProp(c, "UID") != v.UID || !strings.EqualFold(address(rawProp(c, "ORGANIZER")), v.Organizer) {
			continue
		}
		key := ""
		if p := c.Props.Get("RECURRENCE-ID"); p != nil {
			if key, err = recurrenceIdentityKey(incoming, p); err != nil {
				continue
			}
		}
		if key == calendar.RecurrenceKey(v.RecurrenceID) {
			source = c
		}
	}
	if source == nil {
		return reply, nil
	}
	out, err := Decode(reply)
	if err != nil {
		return nil, err
	}
	var target *ical.Component
	for _, event := range out.Calendar.Events() {
		target = event.Component
	}
	if target == nil {
		return nil, calendar.ErrInvalid
	}
	sequence := uint64(0)
	if value := rawProp(target, "SEQUENCE"); value != "" {
		sequence, _ = strconv.ParseUint(value, 10, 64)
	}
	if v.Sequence < sequence {
		// An older invitation than the copy is superseded, never answered.
		return nil, calendar.ErrConflict
	}
	target.Props.Set(&ical.Prop{Name: "SEQUENCE", Value: strconv.FormatUint(v.Sequence, 10), Params: ical.Params{}})
	if p := source.Props.Get("RECURRENCE-ID"); p != nil {
		identity := *p
		identity.Params = ical.Params{}
		for key, values := range p.Params {
			identity.Params[key] = append([]string(nil), values...)
		}
		target.Props.Set(&identity)
		if zone := p.Params.Get("TZID"); zone != "" {
			if err := copyReferencedZone(out, incoming, zone); err != nil {
				return nil, err
			}
		}
	}
	return encode(out.Calendar)
}

func copyReferencedZone(out, incoming Document, zone string) error {
	for _, c := range out.Calendar.Children {
		if c.Name == "VTIMEZONE" && textProp(c, "TZID") == zone {
			return nil
		}
	}
	for _, c := range incoming.Calendar.Children {
		if c.Name == "VTIMEZONE" && textProp(c, "TZID") == zone {
			out.Calendar.Children = append([]*ical.Component{cloneComponent(c)}, out.Calendar.Children...)
			return nil
		}
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return calendar.ErrInvalid
	}
	return nil
}

// SameWrittenIntent reports whether a provider copy carries everything a frozen
// CalDAV write established, independent of serialization: every component of
// the written resource exists in the current one with the same UID, original
// recurrence identity and SEQUENCE; a response additionally keeps the
// attendee's PARTSTAT, and an organizer update keeps its edited fields.
func SameWrittenIntent(written, current []byte, attendee string, response bool) bool {
	want, err := Decode(written)
	if err != nil {
		return false
	}
	got, err := Decode(current)
	if err != nil {
		return false
	}
	index := map[string]*ical.Component{}
	for _, event := range got.Calendar.Events() {
		key := textProp(event.Component, "UID") + "\x00" + rawProp(event.Component, "RECURRENCE-ID")
		if index[key] != nil {
			return false
		}
		index[key] = event.Component
	}
	events := want.Calendar.Events()
	if len(events) == 0 {
		return false
	}
	participation := func(c *ical.Component) (string, bool) {
		found := ""
		for _, p := range c.Props.Values("ATTENDEE") {
			if strings.EqualFold(address(p.Value), address(attendee)) {
				if found != "" {
					return "", false
				}
				found = strings.ToUpper(p.Params.Get("PARTSTAT"))
				if found == "" {
					found = "NEEDS-ACTION"
				}
			}
		}
		return found, found != ""
	}
	timing := func(c *ical.Component, name string) string {
		p := c.Props.Get(name)
		if p == nil {
			return ""
		}
		return p.Params.Get("TZID") + "|" + p.Params.Get("VALUE") + "|" + p.Value
	}
	for _, event := range events {
		w := event.Component
		c := index[textProp(w, "UID")+"\x00"+rawProp(w, "RECURRENCE-ID")]
		if c == nil || rawProp(c, "SEQUENCE") != rawProp(w, "SEQUENCE") || strings.EqualFold(rawProp(c, "STATUS"), "CANCELLED") != strings.EqualFold(rawProp(w, "STATUS"), "CANCELLED") {
			return false
		}
		if response {
			if attendee == "" {
				return false
			}
			wantStatus, ok := participation(w)
			if !ok {
				continue
			}
			if gotStatus, ok := participation(c); !ok || gotStatus != wantStatus {
				return false
			}
			continue
		}
		for _, name := range []string{"SUMMARY", "LOCATION", "DESCRIPTION"} {
			if textProp(c, name) != textProp(w, name) {
				return false
			}
		}
		for _, name := range []string{"DTSTART", "DTEND", "DURATION"} {
			if timing(c, name) != timing(w, name) {
				return false
			}
		}
	}
	return true
}
