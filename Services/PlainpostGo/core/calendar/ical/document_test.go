package calendarical

import (
	"bytes"
	"context"
	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"reflect"
	"strings"
	"testing"
	"time"
)

const literal = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost//Test//EN\r\nBEGIN:VEVENT\r\nUID:u1\r\nDTSTAMP:20260913T080000Z\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nSUMMARY:Old\r\nX-VENDOR-TOKEN:keep\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestEditPreservesUnknownProperties(t *testing.T) {
	doc, err := Decode([]byte(literal))
	if err != nil {
		t.Fatal(err)
	}
	edited, err := ApplyEdit(doc, "", "series", calendar.Edit{Title: "New", Start: calendar.CalendarTime{Kind: "zoned", Value: "2026-09-14T09:00:00Z", Timezone: "UTC"}, End: calendar.CalendarTime{Kind: "zoned", Value: "2026-09-14T10:00:00Z", Timezone: "UTC"}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := Decode(edited)
	if err != nil || UID(result) != "u1" || !reflect.DeepEqual(Values(result, "X-VENDOR-TOKEN"), []string{"keep"}) {
		t.Fatal("edit lost event identity or vendor data")
	}
	if !bytes.Equal(doc.Raw, []byte(literal)) || !reflect.DeepEqual(Values(doc, "SUMMARY"), []string{"Old"}) {
		t.Fatal("edit mutated source")
	}
}
func TestDecodeLimits(t *testing.T) {
	for name, raw := range map[string]string{"empty": "", "payload": strings.Repeat("x", (2<<20)+1), "line": strings.Replace(literal, "SUMMARY:Old", "SUMMARY:"+strings.Repeat("x", 65536), 1), "folded": strings.Replace(literal, "SUMMARY:Old", "SUMMARY:"+strings.Repeat("x\r\n ", 65536), 1), "depth": strings.Repeat("BEGIN:X\r\n", 65) + strings.Repeat("END:X\r\n", 65), "components": "BEGIN:VCALENDAR\r\n" + strings.Repeat("BEGIN:X\r\nEND:X\r\n", 2000) + "END:VCALENDAR\r\n", "invalid": "not a calendar"} {
		t.Run(name, func(t *testing.T) {
			if _, err := Decode([]byte(raw)); err == nil {
				t.Fatal("accepted invalid or excessive input")
			}
		})
	}
}
func TestFoldedUTF8AndParameters(t *testing.T) {
	raw := strings.Replace(literal, "SUMMARY:Old", "SUMMARY:Grü\r\n ezi\\, Zürich\r\nATTENDEE;CN=\"Doe, Jane^'s^nTeam\":mailto:jane@example.test\r\nBEGIN:VALARM\r\nACTION:DISPLAY\r\nX-ALARM:keep\r\nEND:VALARM", 1)
	doc, err := Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	edited, err := ApplyEdit(doc, "", "series", calendar.Edit{Title: "new, title; ü\nline"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := Decode(edited)
	if err != nil {
		t.Fatal(err)
	}
	if got := Values(result, "X-ALARM"); !reflect.DeepEqual(got, []string{"keep"}) {
		t.Fatal(got)
	}
	if got := result.Calendar.Children[0].Props.Get("ATTENDEE").Params.Get("CN"); got != "Doe, Jane\"s\nTeam" {
		t.Fatalf("parameter = %q", got)
	}
	if got := Values(result, "SUMMARY"); !reflect.DeepEqual(got, []string{"new, title; ü\nline"}) {
		t.Fatal(got)
	}
}

// fuzzPanicSeeds are the inputs that panicked inside rrule-go (CAL-1): an event RRULE and an embedded VTIMEZONE
// observance with BYDAY ordinals past the month's bounds, either sign.
func fuzzPanicSeeds() []string {
	event := func(rule string) string {
		return strings.Replace(literal, "SUMMARY:Old", "RRULE:"+rule, 1)
	}
	zone := func(rule string) string {
		tz := "BEGIN:VTIMEZONE\r\nTZID:Evil\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0100\r\nRRULE:" + rule + "\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"
		raw := strings.Replace(literal, "BEGIN:VEVENT", tz+"BEGIN:VEVENT", 1)
		return strings.Replace(raw, "SUMMARY:Old", "RECURRENCE-ID;TZID=Evil:20260914T090000", 1)
	}
	return []string{
		event("FREQ=MONTHLY;BYDAY=10FR"), event("FREQ=MONTHLY;BYDAY=-10FR"), event("FREQ=YEARLY;BYMONTH=3;BYDAY=9SU"),
		zone("FREQ=MONTHLY;BYDAY=10FR"), zone("FREQ=MONTHLY;BYDAY=-10FR"),
	}
}

func FuzzDecode(f *testing.F) {
	f.Add([]byte(literal))
	for _, seed := range fuzzPanicSeeds() {
		f.Add([]byte(seed))
	}
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	window := calendar.Window{Start: start, End: start.AddDate(0, 0, 30), Timezone: "Europe/Berlin"}
	f.Fuzz(func(t *testing.T, raw []byte) {
		doc, err := Decode(raw)
		if err == nil {
			if !bytes.Equal(doc.Raw, raw) {
				t.Fatal("raw changed")
			}
			_ = UID(doc)
			_ = Values(doc, "SUMMARY")
			// A decoded resource reaches projection and invitation parsing on the calendar loop, where a panic
			// ends the app; none may escape.
			_, _ = Project(context.Background(), doc, calendar.EventKey{ProviderID: "fuzz"}, window)
			_, _ = ParseInvitations(raw)
			_, _, _, _ = ResourceSpan(raw)
		}
	})
}

func TestPanicSeedsAreRefused(t *testing.T) {
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	window := calendar.Window{Start: start, End: start.AddDate(0, 0, 30), Timezone: "Europe/Berlin"}
	for _, seed := range fuzzPanicSeeds() {
		doc, err := Decode([]byte(seed))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Project(context.Background(), doc, calendar.EventKey{ProviderID: "seed"}, window); err == nil || err.Error() != "invalid_recurrence" {
			t.Fatalf("Project(%q) = %v, want invalid_recurrence", seed, err)
		}
	}
}

func TestEditPreservesVendorComponents(t *testing.T) {
	raw := strings.Replace(literal, "END:VEVENT", "BEGIN:X-VENDOR-COMPONENT\r\nX-DATA:preserve\r\nEND:X-VENDOR-COMPONENT\r\nEND:VEVENT", 1)
	doc, err := Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	out, err := ApplyEdit(doc, "", "series", calendar.Edit{Title: "New"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := Decode(out)
	if err != nil || !reflect.DeepEqual(Values(result, "X-DATA"), []string{"preserve"}) {
		t.Fatal("vendor component lost", err)
	}
}
func TestDecodeMalformedParametersAndTrailingResource(t *testing.T) {
	for _, s := range []string{strings.Replace(literal, "SUMMARY:Old", "ATTENDEE;CN=", 1), literal + literal} {
		if _, err := Decode([]byte(s)); err == nil {
			t.Fatal("accepted malformed or multiple resources")
		}
	}
}

// These delimiter forms are accepted by the pinned library and must be caught
// by our preflight before it allocates any component tree.
func TestParameterizedDelimitersCannotBypassContentLimits(t *testing.T) {
	for name, body := range map[string]string{
		"single":            "BEGIN;X=1:X-COMPONENT\r\nEND;X=1:X-COMPONENT\r\n",
		"component count":   strings.Repeat("BEGIN;X=1:X-COMPONENT\r\nEND;X=1:X-COMPONENT\r\n", 2001),
		"nesting depth":     strings.Repeat("BEGIN;X=1:X-COMPONENT\r\n", 65) + strings.Repeat("END;X=1:X-COMPONENT\r\n", 65),
		"folded mixed case": "bEgIn;\r\n X=1:X-COMPONENT\r\neNd;X=1:X-COMPONENT\r\n",
		"parameterized end": "BEGIN:X-COMPONENT\r\nEND;X=1:X-COMPONENT\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(resource(body))
			if err := validateContentLimits(raw); err == nil {
				t.Error("preflight accepted parameterized delimiter")
			}
			if _, err := Decode(raw); err == nil {
				t.Error("Decode accepted parameterized delimiter")
			}
		})
	}
}
