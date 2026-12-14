package admission

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// Edges calendar-draft-v1 doesn't hold; the vectors are the main pin.

func TestDraftGuestsLowercaseWithFullMappings(t *testing.T) {
	for raw, want := range map[string]string{
		"İLKER@Example.com": "i̇lker@example.com",
		// Swift's String.lowercased() maps each scalar on its own
		// (Unicode.Scalar.Properties.lowercaseMapping): no final-sigma context.
		"Ann <ΟΔΟΣ@Example.gr>": "οδοσ@example.gr",
		"ΣΑΣ.Σ@ΣΑΣ.gr":          "σασ.σ@σασ.gr",
		"  Bob@Example.COM​":    "bob@example.com",
	} {
		if got := normalizedAddress(raw); got != want {
			t.Errorf("normalizedAddress(%q) = %q, want %q", raw, got, want)
		}
	}
	d := Draft{
		Title: "Review", Guests: []string{"İLKER@Example.com", "ΟΔΟΣ@Example.gr"},
		StartInstant: 1773129600000, EndInstant: 1773133200000, TimeZone: "Europe/Berlin",
		Repeat: "none", Meeting: "none", CalendarID: "c",
		Calendar: &DraftCollection{ID: "c", Writable: true},
	}
	create, problem := ValidateDraft(d)
	if problem != nil {
		t.Fatalf("problem %+v", *problem)
	}
	if err := calendar.ValidateCreate(create); err != nil {
		t.Fatalf("the Node refuses %+v: %v", create.Guests, err)
	}
}

// The personal meeting link is any service's room (Zoom, Meet, Teams, Webex, Whereby, Jitsi…): http or https and a
// host of letters, digits, hyphens and dots, without a user or a port.
func TestDraftPersonalMeetingLink(t *testing.T) {
	for _, link := range []string{
		"https://zoom.us:443/j/1", "https://user@zoom.us/j/1", "https:zoom.us/j/1", "https://zo%6Fm.us/j/1",
		"ftp://zoom.us/j/1", "zoom.us/j/1", "mailto:me@example.com", "https:///j/1", "https://zoom_us/j/1",
		"https://[::1]/room", "javascript:alert(1)",
	} {
		if got, ok := personalMeetingLink(link); ok {
			t.Errorf("personalMeetingLink(%q) = %q, want refused", link, got)
		}
	}
	// URLComponents(string:) (swift-foundation) encodes what RFC 3986 doesn't
	// allow in a path, query or fragment rather than refusing the link, and the
	// link sent is the encoded one; Go's url.Parse is no guide to either.
	for link, want := range map[string]string{
		"https://zoom.us/j/1 2":                         "https://zoom.us/j/1%202",
		"https://zoom.us/j/ü?q=é#é":                     "https://zoom.us/j/%C3%BC?q=%C3%A9#%C3%A9",
		"https://zoom.us/j/1?pwd=a|b":                   "https://zoom.us/j/1?pwd=a%7Cb",
		"https://zoom.us/j/1%zz?q=%2#%":                 "https://zoom.us/j/1%25zz?q=%252#%25",
		"https://zoom.us/j/%7c%7C":                      "https://zoom.us/j/%7c%7C",
		"https://zoom.us/j/1#a#b?/":                     "https://zoom.us/j/1#a%23b?/",
		"https://zoom.us/j/[1]?a=[b]#[c]":               "https://zoom.us/j/%5B1%5D?a=%5Bb%5D#%5Bc%5D",
		"https://zoom.us/j/\\\"<>^`{}\t\x7f":            "https://zoom.us/j/%5C%22%3C%3E%5E%60%7B%7D%09%7F",
		"https://zoom.us/j/1?pwd=a%20b&x=1;y=(2)*!$'+,": "https://zoom.us/j/1?pwd=a%20b&x=1;y=(2)*!$'+,",
		"https://zoom.us/j/~a_b.c-d/@:":                 "https://zoom.us/j/~a_b.c-d/@:",
		"https://zoom.us:/j/1":                          "https://zoom.us:/j/1",
		"HTTPS://Zoom.US/j/1?":                          "HTTPS://Zoom.US/j/1?",
		"https://zoom.us/e%CC%81":                       "https://zoom.us/e%CC%81",
		"https://zoom.us/🇩🇪":                            "https://zoom.us/%F0%9F%87%A9%F0%9F%87%AA",
		"https://meet.google.com/abc-defg-hij":          "https://meet.google.com/abc-defg-hij",
		"https://teams.microsoft.com/l/meetup-join/19%3ameeting_x%40thread.v2/0?context=%7b%7d": "https://teams.microsoft.com/l/meetup-join/19%3ameeting_x%40thread.v2/0?context=%7b%7d",
		"https://example.webex.com/meet/me":                                                     "https://example.webex.com/meet/me",
		"https://whereby.com/plainpost":                                                         "https://whereby.com/plainpost",
		"http://meet.jit.si/PlainpostTeam":                                                      "http://meet.jit.si/PlainpostTeam",
		"https://meet.example.com":                                                              "https://meet.example.com",
		"https://zoom.us/":                                                                      "https://zoom.us/",
		"https://zoom.us?x=/j":                                                                  "https://zoom.us?x=/j",
		"https://zoom.us/%CC%81":                                                                "https://zoom.us/%CC%81",
	} {
		if got, ok := personalMeetingLink(link); !ok || got != want {
			t.Errorf("personalMeetingLink(%q) = %q, %v; want %q", link, got, ok, want)
		}
	}
	// An escape that decodes to broken UTF-8 is no path. An empty user is a user; a port of digits is a port, other
	// text no URL; a host is lowercased in ASCII only (the Kelvin sign isn't k).
	for _, link := range []string{
		"https://zoom.us/j/%F0%9F%98", "https://zoom.us/%FF",
		"https://@zoom.us/j/1", "https://zoom.us:0/j/1", "https://zoom.us:abc/j/1", "https://zoom.us::/j/1",
		"https://zo om.us/j/1", "https://\u212Aoom.us/j/1",
	} {
		if got, ok := personalMeetingLink(link); ok {
			t.Errorf("personalMeetingLink(%q) = %q, want refused", link, got)
		}
	}
	for _, link := range []string{"https://zoom.us/\u0600", "https://zoom.us/%0D%0A", "https://zoom.us/%2F", "https://zoom.us/j/1#frag/?:@",
		"https://ZOOM.us/j/1", "HTTPS://us02web.zoom.us/j/1?pwd=x", "https://zoomgov.com/j/1#x", "https://zoom.us.example.com/j/1"} {
		if _, ok := personalMeetingLink(link); !ok {
			t.Errorf("personalMeetingLink(%q) refused", link)
		}
	}
}

func TestDraftTimedRangeFloorsNegativeMilliseconds(t *testing.T) {
	d := Draft{StartInstant: -1500, EndInstant: -400}
	start, end := d.wireRange(mustZone(t, "UTC"))
	if start.Unix() != -2 || end.Unix() != -1 {
		t.Fatalf("got %d..%d, want -2..-1", start.Unix(), end.Unix())
	}
}

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	zone, ok := draftZone(name)
	if !ok {
		t.Fatalf("zone %q", name)
	}
	return zone
}
