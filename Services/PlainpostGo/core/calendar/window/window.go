// Package window is the read side of a calendar window as a client sees it:
// the bounded failure codes, the display fitting that keeps provider metadata
// within node-calendar-v1's closed schema, and cursor pagination over one
// authorized event snapshot. It holds no wire types; a host maps its own
// result shapes through it.
package window

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// FailureCode is a connection's bounded, provider-free window failure: it
// either failed to refresh or had individual resources skipped while the rest
// stayed visible.
func FailureCode(failure string) string {
	if failure == calendar.ProjectionIssueFailure {
		return "events_skipped"
	}
	return "unavailable"
}

// FittedConferenceURL omits a link the closed schema could not carry.
func FittedConferenceURL(link string) string {
	if utf8.RuneCountInString(link) > nodecalendarv1.NativeEventConferenceURLMaxLength || strings.ContainsRune(link, 0) {
		return ""
	}
	return link
}

// FittedCollectionColor omits a colour longer than 64 code points.
func FittedCollectionColor(color string) string {
	if utf8.RuneCountInString(color) > nodecalendarv1.NativeCollectionColorMaxLength || strings.ContainsRune(color, 0) {
		color = ""
	}
	return color
}

// FittedCollectionName drops NULs and truncates to 512 code points.
func FittedCollectionName(name string) string {
	return TruncateText(strings.ReplaceAll(name, "\x00", ""), nodecalendarv1.NativeCollectionNameMaxLength)
}

// TruncateText keeps the first limit code points of value.
func TruncateText(value string, limit int) string {
	count := 0
	for index := range value {
		if count == limit {
			return value[:index]
		}
		count++
	}
	return value
}

// CollectionZone is a collection's timezone as a syntactically valid
// IANA-style name (a CalDAV VTIMEZONE contributes its TZID), or "".
func CollectionZone(value string) string {
	if strings.Contains(value, "BEGIN:VTIMEZONE") {
		zone := ""
		for _, line := range strings.Split(strings.ReplaceAll(value, "\r\n", "\n"), "\n") {
			if name, ok := strings.CutPrefix(line, "TZID:"); ok {
				if zone != "" {
					return ""
				}
				zone = strings.TrimSpace(name)
			}
		}
		value = zone
	}
	if utf8.RuneCountInString(value) > nodecalendarv1.TimezoneMaxLength || !zoneNamePattern(value) {
		return ""
	}
	return value
}

// zoneNamePattern is the schema's timezone pattern, ^[A-Za-z0-9_+/-]+$.
func zoneNamePattern(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '+' || r == '/' || r == '-') {
			return false
		}
	}
	return true
}

var (
	// ErrInvalidCursor is a cursor this snapshot never issued.
	ErrInvalidCursor = errors.New("calendar_invalid_cursor")
	// ErrSnapshotChanged refines a conflict: the window's events changed
	// between pages, and the client restarts from the first page.
	ErrSnapshotChanged = errors.New("calendar_snapshot_changed")
	// ErrPageUnavailable is a page that cannot be encoded within the bounds.
	ErrPageUnavailable = errors.New("calendar_page_unavailable")
)

// SnapshotDigest names the authorized event snapshot of a window: coverage,
// refresh time and failures may legitimately differ between pages.
func SnapshotDigest(account identity.AccountID, trustEpoch uint64, window, events any) string {
	h := sha256.New()
	_, _ = fmt.Fprint(h, account.String(), trustEpoch)
	_ = json.NewEncoder(h).Encode(window)
	_ = json.NewEncoder(h).Encode(events)
	return hex.EncodeToString(h.Sum(nil))
}

// SortByID orders a snapshot's events by ID, the order every page shares.
func SortByID[E any](events []E, id func(E) string) {
	sort.Slice(events, func(i, j int) bool { return id(events[i]) < id(events[j]) })
}

// Page is the page of the sorted events a cursor names, and the cursor of the
// next page ("" at the end). metadata is the encoded size of the result
// without events or cursor; it is read only once the cursor is accepted. Each
// event's encoded size, plus a separator, counts against maxBytes along with
// 256 bytes left for the cursor; a page holds at most the schema's
// WindowResultEventsMaxItems events and at least one.
func Page[E any](events []E, digest, cursor string, metadata func() (int, error), encode func(E) ([]byte, error), maxBytes int) ([]E, string, error) {
	start := 0
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		parts := strings.Split(string(raw), ":")
		if err != nil || len(parts) != 2 {
			return nil, "", ErrInvalidCursor
		}
		if parts[0] != digest {
			return nil, "", ErrSnapshotChanged
		}
		start, err = strconv.Atoi(parts[1])
		if err != nil || start <= 0 || start >= len(events) {
			return nil, "", ErrInvalidCursor
		}
	}
	// Leave bounded space for metadata and the continuation cursor.
	size, err := metadata()
	if err != nil {
		return nil, "", ErrPageUnavailable
	}
	size += 256
	end := start
	for end < len(events) && end-start < nodecalendarv1.WindowResultEventsMaxItems {
		raw, err := encode(events[end])
		if err != nil {
			return nil, "", ErrPageUnavailable
		}
		if size+len(raw)+1 > maxBytes {
			break
		}
		size += len(raw) + 1
		end++
	}
	if end == start && start < len(events) {
		return nil, "", ErrPageUnavailable
	}
	next := ""
	if end < len(events) {
		next = base64.RawURLEncoding.EncodeToString([]byte(digest + ":" + strconv.Itoa(end)))
	}
	return events[start:end], next, nil
}
