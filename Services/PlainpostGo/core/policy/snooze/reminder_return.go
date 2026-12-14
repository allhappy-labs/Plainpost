package snooze

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// ReminderReturnKind is the user record kind of a return record. It is the Node's
	// userrecord.KindReminderReturn (internal/node/snooze pins the two together).
	ReminderReturnKind = "reminder_return.v1"
	// MaxReminderReturnBytes is the most a return record's payload may be: the Node's
	// MaxReminderReturnBytes (pinned the same way).
	MaxReminderReturnBytes = 64 << 10
)

// reminderReturnRecord is reminder_return.v1, its fields in sorted order: encoded as is, it is
// canonical JSON. Devices match its rfcMessageIDs against their mirror, which keeps Message-IDs
// in angle brackets.
type reminderReturnRecord struct {
	JobID         string   `json:"jobID"`
	Kind          string   `json:"kind"`
	MailboxID     string   `json:"mailboxID"`
	ReturnedAt    string   `json:"returnedAt"`
	RFCMessageIDs []string `json:"rfcMessageIDs"`
	Sender        string   `json:"sender"`
	Subject       string   `json:"subject"`
	ThreadID      string   `json:"threadID"`
}

// ReminderReturnPayload is the snooze's return record; false when no record can be made. A
// conversation without any Message-ID (Gmail allows it) gives a device nothing to match. Refs run
// oldest first, and any one finds the conversation, so past the record's size the oldest go.
func ReminderReturnPayload(snooze Snooze, returnedAt time.Time) ([]byte, bool) {
	ids := mirrorMessageIDs(snooze.Refs)
	record := reminderReturnRecord{
		JobID: snooze.JobID, Kind: ReminderReturnKind, MailboxID: identity.EncodeLogicalMailboxID(snooze.LogicalMailbox),
		ReturnedAt: returnedAt.UTC().Truncate(time.Second).Format(time.RFC3339),
		Sender:     snooze.Sender, Subject: snooze.Subject, ThreadID: snooze.ThreadID,
	}
	for len(ids) > 0 {
		record.RFCMessageIDs = ids
		var payload bytes.Buffer
		encoder := json.NewEncoder(&payload)
		encoder.SetEscapeHTML(false) // "<id@host>" as the mirror has it
		if err := encoder.Encode(record); err != nil {
			return nil, false
		}
		encoded := bytes.TrimRight(payload.Bytes(), "\n")
		if len(encoded) <= MaxReminderReturnBytes {
			return encoded, true
		}
		ids = ids[1:]
	}
	return nil, false
}

func mirrorMessageIDs(refs []SnoozeRef) []string {
	seen := map[string]bool{}
	var ids []string
	for _, ref := range refs {
		id := strings.TrimSpace(ref.RFCMessageID)
		if id == "" {
			continue
		}
		if !strings.HasPrefix(id, "<") {
			id = "<" + id + ">"
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}
