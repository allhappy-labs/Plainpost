package calendarical

import (
	"testing"
	"time"
)

func TestProjectionRetainsFoldCrossingInstants(t *testing.T) {
	raw := resource(vevent("UID:fold\r\nDTSTART;TZID=Europe/Zurich:20261025T013000\r\nDURATION:PT2H\r\n"))
	events := project(t, raw, "2026-10-24T22:00:00Z", "2026-10-25T23:00:00Z", "Europe/Zurich")
	if len(events) != 1 {
		t.Fatal(events)
	}
	a, err := time.Parse(time.RFC3339, events[0].Start.Value)
	if err != nil {
		t.Fatal("missing fold offset", err)
	}
	b, err := time.Parse(time.RFC3339, events[0].End.Value)
	if err != nil || b.Sub(a) != 2*time.Hour {
		t.Fatal("fold instant lost", events, err)
	}
	if !wireInstant(events[0].Start).Equal(a) {
		t.Fatal("wire sorting lost instant")
	}
}
