package postgres

import (
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// The raw UID scan reads UIDs from bytes the full decoder rejects, including
// folded lines and quoted parameters, and stays bounded.
func TestRawResourceUIDsReadUndecodableResources(t *testing.T) {
	huge := "X-LONG:" + strings.Repeat("a", 70<<10) + "\r\n"
	caldav := calendar.Resource{Kind: "caldav", Data: []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:first-par\r\n t@example.test\r\n" + huge + "RECURRENCE-ID;RANGE=THISANDFUTURE:20260914T090000Z\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nuid;X-P=\"a:b\":second\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:first-part@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}
	if identities, raw := calendarResourceIdentities(caldav); identities != nil || !reflect.DeepEqual(raw, []string{"first-part@example.test", "second"}) {
		t.Fatalf("identities=%v raw=%v", identities, raw)
	}
	google := calendar.Resource{Kind: "google", Data: []byte(`{"id":"g","iCalUID":"g-uid@google.test","start":"not an object"}`)}
	if _, raw := calendarResourceIdentities(google); !reflect.DeepEqual(raw, []string{"g-uid@google.test"}) {
		t.Fatalf("google raw = %v", raw)
	}
	var many strings.Builder
	for i := 0; i < 200; i++ {
		many.WriteString("UID:u" + strings.Repeat("x", i%3) + string(rune('a'+i%26)) + strings.Repeat("y", i) + "\r\n")
	}
	if raw := rawResourceUIDs(calendar.Resource{Kind: "caldav", Data: []byte(many.String())}); len(raw) != maxRawUIDs {
		t.Fatalf("raw scan not bounded: %d", len(raw))
	}
	if _, raw := calendarResourceIdentities(calendar.Resource{Kind: "caldav", Data: []byte("not a calendar")}); len(raw) != 0 {
		t.Fatalf("unreadable UID produced %v", raw)
	}
}

// Long parameter sections and folded values are read up to the UID cap; a UID
// over the cap is skipped, never recorded as a truncated prefix.
func TestRawResourceUIDsHandleLongLinesAndCap(t *testing.T) {
	longParams := "UID;X-LONG=\"" + strings.Repeat("p", 600) + ":still-param\":real-uid@example.test\r\n"
	exact := strings.Repeat("a", 500) + strings.Repeat("b", 12)
	folded := "UID:" + strings.Repeat("a", 500) + "\r\n " + strings.Repeat("b", 12) + "\r\n"
	over := "UID:" + strings.Repeat("c", 520) + "\r\n " + strings.Repeat("d", 40) + "\r\n"
	overUnfolded := "UID:" + strings.Repeat("e", 513) + "\r\n"
	got := rawResourceUIDs(calendar.Resource{Kind: "caldav", Data: []byte(longParams + folded + over + overUnfolded)})
	if !reflect.DeepEqual(got, []string{"real-uid@example.test", exact}) {
		t.Fatalf("raw UIDs = %q", got)
	}
	for _, uid := range got {
		if strings.HasPrefix(uid, "ccc") || strings.HasPrefix(uid, "eee") {
			t.Fatalf("over-cap UID recorded as a prefix: %d bytes", len(uid))
		}
	}
}
