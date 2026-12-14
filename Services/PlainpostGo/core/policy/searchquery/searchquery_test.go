package searchquery

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// utf16Range is the UTF-16 range of the first occurrence of part in text, as NSString's range(of:) gives it.
func utf16Range(t *testing.T, text, part string) TextRange {
	t.Helper()
	index := strings.Index(text, part)
	if index < 0 {
		t.Fatalf("%q not in %q", part, text)
	}
	return TextRange{Location: utf16Len(text[:index]), Length: utf16Len(part)}
}

// Ported from Tests/PlainpostCoreTests/MailSearchParserTests.swift (the suggestion context has no vectors; the
// search-results-v1 suggestions exercise it end to end in P5-S1).
func TestSuggestionContextUsesRawLexerRangesForCaretSelectionAndEmptyValues(t *testing.T) {
	cases := []struct {
		query, active string
		selectsText   bool
		field         string
	}{
		{"project from:al next", "al", false, "from"},
		{`  from:"Alex Ri" project`, "Alex Ri", false, "from"},
		{`subject:"Quarterly Rev`, "Quarterly Rev", false, "subject"},
		{"project selected next", "selected", true, ""},
		{"😀 from:é next", "é", false, "from"},
	}
	for _, c := range cases {
		active := utf16Range(t, c.query, c.active)
		selection := TextRange{Location: active.Location + 1}
		if c.selectsText {
			selection = active
		}
		context, ok := SuggestionContextFor(c.query, selection)
		if !ok {
			t.Fatalf("%q: no context", c.query)
		}
		if context.ReplacementRange != active || context.CanonicalField != c.field {
			t.Errorf("%q: got %+v, want %+v in %q", c.query, context, active, c.field)
		}
	}

	empty, ok := SuggestionContextFor("  from:", TextRange{Location: 7})
	if !ok || empty.ReplacementRange != (TextRange{Location: 7}) || empty.CanonicalField != "from" {
		t.Errorf("empty value: %+v %v", empty, ok)
	}

	quoted := `from:"Alex Ri" next`
	quotedRange := utf16Range(t, quoted, `"Alex Ri"`)
	context, ok := SuggestionContextFor(quoted, quotedRange)
	want := TextRange{Location: quotedRange.Location + 1, Length: quotedRange.Length - 2}
	if !ok || context.ReplacementRange != want || context.CanonicalField != "from" {
		t.Errorf("selected phrase: %+v %v, want %+v", context, ok, want)
	}
}

func TestSuggestionContextRetainsEnclosingFieldAcrossGroupsAndWhitespaceEmptyValues(t *testing.T) {
	grouped := "from:(alice OR bob) subject:budget"
	for _, selected := range []string{"alice", "bob"} {
		r := utf16Range(t, grouped, selected)
		context, ok := SuggestionContextFor(grouped, TextRange{Location: r.end()})
		if !ok || context.ReplacementRange != r || context.CanonicalField != "from" {
			t.Errorf("%s: %+v %v", selected, context, ok)
		}
	}
	for _, query := range []string{"from:   ", "from:(al OR bob)"} {
		location := utf16Len(query)
		if r := strings.Index(query, "al"); r >= 0 {
			location = utf16Len(query[:r+2])
		}
		context, ok := SuggestionContextFor(query, TextRange{Location: location})
		if !ok || context.CanonicalField != "from" {
			t.Errorf("%q: %+v %v", query, context, ok)
		}
	}
	// PlainpostViewSmokeTests' insertion cases: the replacement keeps the quotes and the group's delimiters.
	for _, c := range []struct{ query, selected string }{{`from:"al" project`, "al"}, {"from:(alice OR bo)", "bo"}} {
		r := utf16Range(t, c.query, c.selected)
		context, ok := SuggestionContextFor(c.query, TextRange{Location: r.end()})
		if !ok || context.ReplacementRange != r || context.CanonicalField != "from" {
			t.Errorf("%q: %+v %v, want %+v", c.query, context, ok, r)
		}
	}
}

func TestSuggestionContextRefusals(t *testing.T) {
	for _, c := range []struct {
		query     string
		selection TextRange
	}{
		{"abc", TextRange{Location: 4}},
		{"abc", TextRange{Location: -1}},
		{"abc", TextRange{Location: 1, Length: 3}},
		{`"a\x" b`, TextRange{Location: 0}},
		{strings.Repeat("a", MaxQueryCharacters+1), TextRange{}},
	} {
		if context, ok := SuggestionContextFor(c.query, c.selection); ok {
			t.Errorf("%q %+v: got %+v, want none", c.query, c.selection, context)
		}
	}
	// A caret inside a cluster selects the cluster; a range is widened to whole clusters.
	query := "a 👍🏽 b"
	thumb := utf16Range(t, query, "👍🏽")
	if context, _ := SuggestionContextFor(query, TextRange{Location: thumb.Location + 1}); context.ReplacementRange != thumb {
		t.Errorf("caret inside a cluster: %+v, want %+v", context.ReplacementRange, thumb)
	}
	if context, _ := SuggestionContextFor(query, TextRange{Location: thumb.Location + 1, Length: 1}); context.ReplacementRange != thumb {
		t.Errorf("range inside a cluster: %+v, want %+v", context.ReplacementRange, thumb)
	}
}

// since: keeps the wall clock and, on a repeated hour, now's own offset (Foundation's date(byAdding:), checked on
// macOS 26): a week back from 01:30 EST is 01:30 EST, a week back from 01:30 EDT is 01:30 EDT.
func TestRelativeBoundaryOnRepeatedHourKeepsNowsOffset(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ now, query, want string }{
		{"2026-11-08T06:30:00Z", "since:7d", "date:[2026-11-01T06:30:00.000Z..*)"},
		{"2026-11-08T06:30:00Z", "since:1w", "date:[2026-11-01T06:30:00.000Z..*)"},
		{"2026-12-01T06:30:00Z", "since:1m", "date:[2026-11-01T06:30:00.000Z..*)"},
		{"2027-11-01T05:30:00Z", "since:1y", "date:[2026-11-01T05:30:00.000Z..*)"},
	} {
		now, _ := time.Parse(time.RFC3339, c.now)
		parsed, err := Parse(c.query, now, newYork)
		if err != nil || parsed.CanonicalQuery != c.want {
			t.Errorf("%s at %s: %q %v, want %q", c.query, c.now, parsed.CanonicalQuery, err, c.want)
		}
	}
}

func TestErrorsAreSearchErrors(t *testing.T) {
	_, err := Parse("is:starred", time.Unix(0, 0), time.UTC)
	var searchErr *Error
	if !errors.As(err, &searchErr) || searchErr.Code != CodeUnsupportedValue || searchErr.Field != "is" {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "starred") {
		t.Errorf("the error echoes the rejected value: %v", err)
	}
}

func TestFieldsMatchTheRegistry(t *testing.T) {
	for _, field := range Fields() {
		if canonical, ok := CanonicalField(strings.ToUpper(field.Name)); !ok || canonical != field.Name {
			t.Errorf("%s: %q %v", field.Name, canonical, ok)
		}
		for _, alias := range field.Aliases {
			if canonical, ok := CanonicalField(alias); !ok || canonical != field.Name {
				t.Errorf("%s alias %s: %q %v", field.Name, alias, canonical, ok)
			}
		}
	}
	if _, ok := CanonicalField("label"); ok {
		t.Error("label is not a field")
	}
}

// Swift's strict formatter refused a day whose midnight the zone skips; a repeated midnight is its first occurrence.
func TestISODayWithSkippedOrRepeatedMidnight(t *testing.T) {
	saoPaulo, _ := time.LoadLocation("America/Sao_Paulo")
	havana, _ := time.LoadLocation("America/Havana")
	now, _ := time.Parse(time.RFC3339, "2026-11-07T10:00:00Z")
	if _, err := Parse("since:2018-11-04", now, saoPaulo); err == nil {
		t.Error("since:2018-11-04 in Sao Paulo parsed; its midnight doesn't exist")
	}
	if parsed, err := Parse("on:2024-11-03", now, havana); err != nil ||
		parsed.CanonicalQuery != "date:[2024-11-03T04:00:00.000Z..2024-11-04T05:00:00.000Z)" {
		t.Errorf("on:2024-11-03 in Havana: %q %v", parsed.CanonicalQuery, err)
	}
}
