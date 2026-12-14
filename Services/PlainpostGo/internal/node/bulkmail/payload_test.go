package bulkmail

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParsePayloadAcceptsTargets(t *testing.T) {
	sweep, err := ParsePayload([]byte(`{"action":"archive","sweep":{"cutoff":"2026-11-03T10:00:00Z","keep_unread":true,"keep_starred":false}}`))
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if sweep.Action != ActionArchive || sweep.Sweep == nil || !sweep.Sweep.Cutoff.Equal(time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)) || !sweep.Sweep.KeepUnread || sweep.Sweep.KeepStarred {
		t.Fatalf("sweep = %+v", sweep)
	}
	for _, raw := range []string{
		`{"action":"archive","message_ids":["a","b"]}`,
		`{"action":"delete","message_ids":["a"]}`,
		`{"action":"move","destination_path":"Junk","message_ids":["a"]}`,
	} {
		payload, err := ParsePayload([]byte(raw))
		if err != nil || payload.Sweep != nil || len(payload.MessageIDs) == 0 {
			t.Fatalf("%s: %+v %v", raw, payload, err)
		}
	}
}

func TestParsePayloadRefusesInvalid(t *testing.T) {
	for _, raw := range []string{
		`{"action":"delete","sweep":{"cutoff":"2026-11-03T10:00:00Z","keep_unread":true,"keep_starred":true}}`,
		`{"action":"move","message_ids":["a"]}`,
		`{"action":"archive","destination_path":"Archive","message_ids":["a"]}`,
		`{"action":"archive"}`,
		`{"action":"archive","message_ids":["a"],"sweep":{"cutoff":"2026-11-03T10:00:00Z","keep_unread":true,"keep_starred":true}}`,
		`{"action":"archive","message_ids":[]}`,
		`{"action":"archive","message_ids":["a","a"]}`,
		`{"action":"archive","message_ids":[""]}`,
		`{"action":"archive","sweep":{"cutoff":"yesterday","keep_unread":true,"keep_starred":true}}`,
		`{"action":"archive","sweep":{"cutoff":"2026-11-03T10:00:00.5Z","keep_unread":true,"keep_starred":true}}`,
		`{"action":"flag","message_ids":["a"]}`,
		`{"action":"archive","message_ids":["a"],"extra":1}`,
		`not json`,
	} {
		if _, err := ParsePayload([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

// #46: mark read and mark unread name messages only: no sweep, no destination.
func TestParsePayloadReadStateActions(t *testing.T) {
	for _, action := range []string{ActionMarkRead, ActionMarkUnread} {
		payload, err := ParsePayload([]byte(`{"action":"` + action + `","message_ids":["b","a"]}`))
		if err != nil || payload.Action != action || payload.DestinationPath != "" || payload.Sweep != nil || len(payload.MessageIDs) != 2 || payload.MessageIDs[0] != "b" {
			t.Fatalf("%s: %+v %v", action, payload, err)
		}
		for _, raw := range []string{
			`{"action":"` + action + `","sweep":{"cutoff":"2026-11-03T10:00:00Z","keep_unread":true,"keep_starred":true}}`,
			`{"action":"` + action + `","destination_path":"INBOX","message_ids":["a"]}`,
			`{"action":"` + action + `","message_ids":[]}`,
			`{"action":"` + action + `","message_ids":["a","a"]}`,
		} {
			if _, err := ParsePayload([]byte(raw)); err == nil {
				t.Fatalf("accepted %s", raw)
			}
		}
	}
}

func TestParsePayloadBoundsTheMessageIDs(t *testing.T) {
	ids := func(n int) string {
		quoted := make([]string, n)
		for i := range quoted {
			quoted[i] = `"m` + strconv.Itoa(i) + `"`
		}
		return `{"action":"archive","message_ids":[` + strings.Join(quoted, ",") + `]}`
	}
	if payload, err := ParsePayload([]byte(ids(MaxMessages))); err != nil || len(payload.MessageIDs) != MaxMessages {
		t.Fatalf("%d IDs: %v", MaxMessages, err)
	}
	if _, err := ParsePayload([]byte(ids(MaxMessages + 1))); err == nil {
		t.Fatalf("accepted %d IDs", MaxMessages+1)
	}
}
