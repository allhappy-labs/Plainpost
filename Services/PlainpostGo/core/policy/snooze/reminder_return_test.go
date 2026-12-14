package snooze

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

var recordNow = time.Date(2026, 10, 19, 6, 0, 0, 0, time.UTC)

// 500 refs of 998-byte Message-IDs don't fit a record: the newest ones stay, any of which finds
// the conversation.
func TestRecordKeepsTheNewestMessageIDsThatFit(t *testing.T) {
	var refs []SnoozeRef
	for index := range MaxSnoozeRefs {
		refs = append(refs, SnoozeRef{MessageID: "m", RFCMessageID: "<" + strings.Repeat("x", 980) + string(rune('a'+index%26)) + "-" + strconv.Itoa(index) + "@x>"})
	}
	payload, ok := ReminderReturnPayload(Snooze{JobID: "j", Refs: refs, Subject: strings.Repeat("s", 998), Sender: "Ada"}, recordNow)
	if !ok || len(payload) > MaxReminderReturnBytes {
		t.Fatalf("ok = %t, %d bytes", ok, len(payload))
	}
	var decoded struct {
		RFCMessageIDs []string `json:"rfcMessageIDs"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.RFCMessageIDs) < 50 || decoded.RFCMessageIDs[len(decoded.RFCMessageIDs)-1] != refs[len(refs)-1].RFCMessageID {
		t.Fatalf("kept %d, last %q", len(decoded.RFCMessageIDs), decoded.RFCMessageIDs[len(decoded.RFCMessageIDs)-1])
	}
}

// The mirror keeps Message-IDs in angle brackets; one stored without gets them, and the same
// message's copies count once.
func TestRecordSendsMessageIDsInTheMirrorsForm(t *testing.T) {
	payload, ok := ReminderReturnPayload(Snooze{JobID: "j", Refs: []SnoozeRef{{RFCMessageID: "bare@x"}, {RFCMessageID: "<bare@x>"}, {RFCMessageID: "<b@x>"}, {}}}, recordNow)
	if !ok || !strings.Contains(string(payload), `"rfcMessageIDs":["<bare@x>","<b@x>"]`) {
		t.Fatalf("%t %s", ok, payload)
	}
}
