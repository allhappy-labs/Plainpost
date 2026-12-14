package window

import (
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type event struct{ ID, Body string }

func encode(e event) ([]byte, error) { return []byte(e.Body), nil }

func noMetadata() (int, error) { return 0, nil }

// Pages cover the sorted snapshot exactly once, each within the byte bound.
func TestPagesWalkTheSnapshotWithinTheBound(t *testing.T) {
	events := make([]event, 0, 40)
	for i := 39; i >= 0; i-- {
		events = append(events, event{ID: "e" + strconv.Itoa(1000+i), Body: strings.Repeat("x", 100)})
	}
	SortByID(events, func(e event) string { return e.ID })
	digest := SnapshotDigest(identity.AccountID{}, 3, calendar.Window{}, events)
	var seen []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 40 {
			t.Fatal("pagination did not end")
		}
		page, next, err := Page(events, digest, cursor, noMetadata, encode, 256+5*101)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 || len(page) > 5 {
			t.Fatalf("page of %d", len(page))
		}
		for _, e := range page {
			seen = append(seen, e.ID)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 40 || seen[0] != "e1000" || seen[39] != "e1039" {
		t.Fatalf("%d events, %v…", len(seen), seen[:3])
	}
}

func TestPageRefusesForeignAndStaleCursors(t *testing.T) {
	events := []event{{ID: "a", Body: "1"}, {ID: "b", Body: "2"}}
	digest := SnapshotDigest(identity.AccountID{}, 1, calendar.Window{}, events)
	cursor := base64.RawURLEncoding.EncodeToString([]byte(digest + ":1"))
	if page, next, err := Page(events, digest, cursor, noMetadata, encode, 1<<20); err != nil || len(page) != 1 || page[0].ID != "b" || next != "" {
		t.Fatalf("%v %q %v", page, next, err)
	}
	other := SnapshotDigest(identity.AccountID{}, 2, calendar.Window{}, events)
	if other == digest {
		t.Fatal("the trust epoch is not in the digest")
	}
	if _, _, err := Page(events, other, cursor, noMetadata, encode, 1<<20); !errors.Is(err, ErrSnapshotChanged) {
		t.Fatal(err)
	}
	read := false
	for _, bad := range []string{"%%", base64.RawURLEncoding.EncodeToString([]byte(digest)), base64.RawURLEncoding.EncodeToString([]byte(digest + ":0")), base64.RawURLEncoding.EncodeToString([]byte(digest + ":2"))} {
		if _, _, err := Page(events, digest, bad, func() (int, error) { read = true; return 0, nil }, encode, 1<<20); !errors.Is(err, ErrInvalidCursor) {
			t.Fatal(bad, err)
		}
	}
	if read {
		t.Fatal("metadata was encoded for a refused cursor")
	}
}

func TestPageThatCannotHoldOneEventIsUnavailable(t *testing.T) {
	events := []event{{ID: "a", Body: strings.Repeat("x", 1000)}}
	if _, _, err := Page(events, "d", "", noMetadata, encode, 1000); !errors.Is(err, ErrPageUnavailable) {
		t.Fatal(err)
	}
	if _, _, err := Page(events, "d", "", func() (int, error) { return 0, errors.New("encode") }, encode, 1<<20); !errors.Is(err, ErrPageUnavailable) {
		t.Fatal(err)
	}
	if page, next, err := Page([]event{}, "d", "", noMetadata, encode, 1000); err != nil || page == nil || len(page) != 0 || next != "" {
		t.Fatalf("an empty window: %v %q %v", page, next, err)
	}
}

func TestPageHoldsAtMostTheSchemaItemBound(t *testing.T) {
	events := make([]event, nodecalendarv1.WindowResultEventsMaxItems+1)
	for i := range events {
		events[i] = event{ID: strconv.Itoa(100000 + i), Body: "1"}
	}
	page, next, err := Page(events, "d", "", noMetadata, encode, 1<<30)
	if err != nil || len(page) != nodecalendarv1.WindowResultEventsMaxItems || next == "" {
		t.Fatalf("%d %q %v", len(page), next, err)
	}
}

func TestDisplayFittingKeepsTheClosedSchema(t *testing.T) {
	if FailureCode(calendar.ProjectionIssueFailure) != "events_skipped" || FailureCode("caldav_http_500") != "unavailable" {
		t.Fatal("failure codes")
	}
	long := strings.Repeat("é", nodecalendarv1.NativeEventConferenceURLMaxLength+1)
	if FittedConferenceURL(long) != "" || FittedConferenceURL("https://meet.example/a\x00") != "" || FittedConferenceURL("https://meet.example/a") != "https://meet.example/a" {
		t.Fatal("conference URL")
	}
	if FittedCollectionColor(strings.Repeat("a", nodecalendarv1.NativeCollectionColorMaxLength+1)) != "" || FittedCollectionColor("#123456") != "#123456" {
		t.Fatal("colour")
	}
	if got := FittedCollectionName("Wo\x00rk" + strings.Repeat("é", nodecalendarv1.NativeCollectionNameMaxLength)); len([]rune(got)) != nodecalendarv1.NativeCollectionNameMaxLength || !strings.HasPrefix(got, "Work") {
		t.Fatalf("name %d", len([]rune(got)))
	}
	for value, want := range map[string]string{
		"Europe/Zurich": "Europe/Zurich",
		"BEGIN:VCALENDAR\r\nBEGIN:VTIMEZONE\r\nTZID: America/New_York\r\nEND:VTIMEZONE\r\nEND:VCALENDAR": "America/New_York",
		"BEGIN:VTIMEZONE\nTZID:A/B\nEND:VTIMEZONE\nBEGIN:VTIMEZONE\nTZID:C/D\nEND:VTIMEZONE":             "",
		"Not a zone": "",
		"":           "",
	} {
		if got := CollectionZone(value); got != want {
			t.Errorf("%q: %q, want %q", value, got, want)
		}
	}
}
