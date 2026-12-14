package storerules

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
)

// ResourceIdentities derives index rows from stored provider bytes.
// A resource whose identities cannot be derived returns the UIDs a bounded raw
// scan can still read, so the index records them as present but unidentifiable.
func ResourceIdentities(r calendar.Resource) ([]calendar.ResourceIdentity, []string) {
	if r.Deleted || len(r.Data) == 0 {
		return nil, nil
	}
	var rows []calendar.ResourceIdentity
	var err error
	switch r.Kind {
	case "caldav":
		rows, err = ical.ResourceIdentities(r.Data)
	case "google":
		rows, err = google.ResourceIdentities(r.Data)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, RawUIDs(r)
	}
	return rows, nil
}

// Bounds of the raw UID scan of an unidentifiable resource.
const (
	MaxRawUIDs      = 64
	MaxRawUIDLength = 512
)

// RawUIDs reads UID values without decoding the resource: unfolded
// iCalendar content lines named UID, or Google's iCalUID member. It works on
// bytes the full decoder rejects (size and line limits, malformed identities).
func RawUIDs(r calendar.Resource) []string {
	seen := map[string]bool{}
	var out []string
	add := func(uid string) bool {
		uid = strings.TrimSpace(uid)
		if uid == "" || len(uid) > MaxRawUIDLength || !utf8.ValidString(uid) || strings.ContainsRune(uid, 0) || seen[uid] {
			return len(out) < MaxRawUIDs
		}
		seen[uid] = true
		out = append(out, uid)
		return len(out) < MaxRawUIDs
	}
	if r.Kind == "google" {
		var fields struct {
			ICalUID string `json:"iCalUID"`
		}
		if json.Unmarshal(r.Data, &fields) == nil {
			add(fields.ICalUID)
		}
		return out
	}
	// Stream logical (unfolded) content lines without buffering them: only the
	// property name and a UID value up to the cap are kept, so long parameter
	// sections and folded values are read, and an over-cap value is skipped.
	const (
		inName = iota
		inParams
		inValue
		ignore
	)
	state, name, value, quoted, overflow := inName, make([]byte, 0, 8), make([]byte, 0, MaxRawUIDLength+1), false, false
	finish := func() bool {
		keep := true
		if state == inValue && !overflow {
			keep = add(string(value))
		}
		state, name, value, quoted, overflow = inName, name[:0], value[:0], false, false
		return keep
	}
	feed := func(b byte) {
		switch state {
		case inName:
			switch {
			case b == ':' || b == ';':
				if !strings.EqualFold(string(name), "UID") {
					state = ignore
				} else if b == ':' {
					state = inValue
				} else {
					state = inParams
				}
			case len(name) >= 3:
				state = ignore
			default:
				name = append(name, b)
			}
		case inParams:
			if b == '"' {
				quoted = !quoted
			} else if b == ':' && !quoted {
				state = inValue
			}
		case inValue:
			if len(value) > MaxRawUIDLength {
				overflow = true
				return
			}
			value = append(value, b)
			if len(value) > MaxRawUIDLength {
				overflow = true
			}
		}
	}
	data := r.Data
	first := true
	for len(data) > 0 {
		end := bytes.IndexByte(data, '\n')
		var raw []byte
		if end < 0 {
			raw, data = data, nil
		} else {
			raw, data = data[:end], data[end+1:]
		}
		raw = bytes.TrimSuffix(raw, []byte("\r"))
		if len(raw) > 0 && (raw[0] == ' ' || raw[0] == '\t') && !first {
			raw = raw[1:]
		} else if !first {
			if !finish() {
				return out
			}
		}
		first = false
		if state == ignore {
			continue
		}
		for _, b := range raw {
			feed(b)
			if state == ignore {
				break
			}
		}
	}
	finish()
	return out
}

// OccurrenceNativeID is the provider's own recurrence identity for a
// generated occurrence of a stored master.
func OccurrenceNativeID(resource calendar.Resource, uid, key string) (string, error) {
	if resource.Kind == "google" {
		return google.NativeRecurrenceID(key)
	}
	return ical.OccurrenceRecurrenceID(resource.Data, uid, key)
}

// IndexRow is one UID index row joined with its stored, untombstoned resource on an enabled connection.
type IndexRow struct {
	Calendar       calendar.CalendarID
	ProviderID     string
	Kind           calendar.ProviderKind
	Revision       string
	Identity       calendar.ResourceIdentity // UID is the invitation's
	Unidentifiable bool
}

// MaxIndexRows bounds ResolveInvitation's read of one UID's index rows; a store reads at most MaxIndexRows+1.
const MaxIndexRows = 2048

// NormalizedOrganizer is an organizer address as the UID index keeps it.
func NormalizedOrganizer(organizer string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(organizer), "mailto:"))
}

// ResolveIndexRows picks the single stored resource for an invitation on one connection from its UID's index rows
// (ordered by calendar, provider and recurrence key) by organizer and original recurrence identity. An empty
// recurrence identity resolves to the series master; an occurrence resolves to its exception, or to its recurring
// master when none exists.
func ResolveIndexRows(connection calendar.ConnectionID, v calendar.Invitation, rows []IndexRow) (calendar.InvitationMatch, error) {
	organizer := NormalizedOrganizer(v.Organizer)
	var candidates []IndexRow
	for _, row := range rows {
		if row.Unidentifiable {
			// The UID is stored but cannot be identified: never absent, never matched.
			return calendar.InvitationMatch{}, calendar.ErrConflict
		}
		row.Identity.UID = v.UID
		if row.Identity.Organizer == organizer {
			candidates = append(candidates, row)
		}
		if len(candidates) > MaxIndexRows {
			return calendar.InvitationMatch{}, calendar.ErrConflict
		}
	}
	if len(rows) == 0 {
		return calendar.InvitationMatch{}, calendar.ErrNotFound
	}
	key := calendar.RecurrenceKey(v.RecurrenceID)
	unique := func(filter func(IndexRow) bool) (IndexRow, int) {
		var found IndexRow
		resources := map[string]bool{}
		for _, row := range candidates {
			if filter(row) {
				id := string(row.Calendar) + "\x00" + row.ProviderID
				if !resources[id] {
					resources[id] = true
					found = row
				}
			}
		}
		return found, len(resources)
	}
	match := calendar.InvitationMatch{Connection: connection, RecurrenceKey: key}
	if row, count := unique(func(row IndexRow) bool { return row.Identity.RecurrenceKey == key }); count == 1 {
		match.Calendar, match.ProviderID, match.Kind, match.Revision, match.Identity = row.Calendar, row.ProviderID, row.Kind, row.Revision, row.Identity
		return match, nil
	} else if count > 1 {
		return calendar.InvitationMatch{}, calendar.ErrConflict
	}
	if key != "" {
		if row, count := unique(func(row IndexRow) bool { return row.Identity.RecurrenceKey == "" && row.Identity.Recurring }); count == 1 {
			match.Calendar, match.ProviderID, match.Kind, match.Revision, match.Identity, match.Occurrence = row.Calendar, row.ProviderID, row.Kind, row.Revision, row.Identity, true
			return match, nil
		}
	}
	// The UID exists on this connection but no single identity matches: a response must never write a second copy
	// beside it.
	return calendar.InvitationMatch{}, calendar.ErrConflict
}
