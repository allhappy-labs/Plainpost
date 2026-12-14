package clientapi

import (
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

func TestRedactedCollectionCarriesMeet(t *testing.T) {
	if !redactCalendarCollection(calendar.Collection{ID: "cal", Meet: true}).Meet {
		t.Fatal("Meet availability dropped")
	}
	if redactCalendarCollection(calendar.Collection{ID: "cal"}).Meet {
		t.Fatal("Meet availability invented")
	}
}

func TestRedactedEventCarriesConferenceURL(t *testing.T) {
	link := "https://meet.google.com/abc-defg-hij"
	if got := redactCalendarEvent(calendar.Event{ConferenceURL: link}).ConferenceURL; got != link {
		t.Fatalf("conference link = %q", got)
	}
	if got := redactCalendarEvent(calendar.Event{ConferenceURL: "https://x.test/" + strings.Repeat("a", 2048)}).ConferenceURL; got != "" {
		t.Fatal("over-long link crossed the closed wire")
	}
}
