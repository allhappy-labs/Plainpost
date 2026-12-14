package snooze

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Go readers of Protocol/snooze-v1: the deciders, the payload reader and the return record
// of the mail core's snooze policy. Their Swift twin is
// Tests/PlainpostCoreTests/SnoozeVectorTests.swift (payload-v1 and return-record-v1).

const snoozeFamily = "snooze-v1"

type vectorPayload struct {
	MessageID       string  `json:"messageID"`
	Subject         string  `json:"subject"`
	Sender          string  `json:"sender"`
	Manual          bool    `json:"manual"`
	Mode            string  `json:"mode"`
	ConversationKey *string `json:"conversationKey"`
}

// nodeFields is what the Node reads of a payload: everything but conversation_key, which it
// keeps only in the signed bytes.
func (p vectorPayload) nodeFields() ReturnPayload {
	return ReturnPayload{MessageID: p.MessageID, Subject: p.Subject, Sender: p.Sender, Manual: p.Manual, Mode: p.Mode}
}

func TestVectorSnoozePayload(t *testing.T) {
	result := contracttest.Run(t, snoozeFamily, "payload-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Op      string         `json:"op"`
			Payload *vectorPayload `json:"payload"`
			JSON    string         `json:"json"`
		}
		c.DecodeInput(t, &in)
		switch in.Op {
		case "encode":
			var want struct {
				JSON string `json:"json"`
			}
			c.DecodeExpect(t, &want)
			// The Node never encodes a payload; it must read a device's canonical bytes back as
			// the fields they were made from.
			got, err := DecodeReturnPayload([]byte(want.JSON))
			if err != nil {
				t.Fatalf("[%s] the Node refuses the canonical bytes %s: %v", c.ID, want.JSON, err)
			}
			if got != in.Payload.nodeFields() {
				t.Fatalf("[%s] decoded %+v, want %+v", c.ID, got, in.Payload.nodeFields())
			}
			// A device-local job (P6-d1g) writes the canonical bytes itself.
			encoded, err := EncodeReturnPayload(in.Payload.nodeFields(), in.Payload.ConversationKey)
			if err != nil || string(encoded) != want.JSON {
				t.Fatalf("[%s] encoded %s (%v), want %s", c.ID, encoded, err, want.JSON)
			}
		case "decode":
			var want struct {
				Payload *vectorPayload `json:"payload"`
			}
			c.DecodeExpect(t, &want)
			got, err := DecodeReturnPayload([]byte(in.JSON))
			switch {
			case want.Payload == nil && err == nil:
				t.Fatalf("[%s] accepted as %+v, want refused", c.ID, got)
			case want.Payload == nil:
				if !errors.Is(err, ErrUnsnoozable) {
					t.Fatalf("[%s] refused with %v, want ErrUnsnoozable", c.ID, err)
				}
			case err != nil:
				t.Fatalf("[%s] refused (%v), want %+v", c.ID, err, *want.Payload)
			case got != want.Payload.nodeFields():
				t.Fatalf("[%s] decoded %+v, want %+v", c.ID, got, want.Payload.nodeFields())
			}
		default:
			t.Fatalf("[%s] unknown op %q", c.ID, in.Op)
		}
	})
	if result.Ran != 39 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 39 run, none skipped", result)
	}
}

type vectorRef struct {
	MessageID    string `json:"messageID"`
	RFCMessageID string `json:"rfcMessageID"`
}

func snoozeRefs(refs []vectorRef) []SnoozeRef {
	out := make([]SnoozeRef, 0, len(refs))
	for _, ref := range refs {
		out = append(out, SnoozeRef{MessageID: ref.MessageID, RFCMessageID: ref.RFCMessageID})
	}
	return out
}

type vectorRecordSnooze struct {
	JobID     string      `json:"jobID"`
	MailboxID string      `json:"mailboxID"`
	ThreadID  string      `json:"threadID"`
	Subject   string      `json:"subject"`
	Sender    string      `json:"sender"`
	Refs      []vectorRef `json:"refs"`
}

func (s vectorRecordSnooze) snooze(t *testing.T) Snooze {
	t.Helper()
	return Snooze{JobID: s.JobID, LogicalMailbox: parseMailbox(t, s.MailboxID), ThreadID: s.ThreadID,
		Subject: s.Subject, Sender: s.Sender, Refs: snoozeRefs(s.Refs)}
}

func parseMailbox(t *testing.T, value string) identity.LogicalMailboxID {
	t.Helper()
	id, err := identity.ParseLogicalMailboxID(value)
	if err != nil {
		t.Fatalf("mailbox %q: %v", value, err)
	}
	return id
}

func parseTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		t.Fatalf("time %q: %v", value, err)
	}
	return parsed
}

func TestVectorSnoozeReturnRecord(t *testing.T) {
	result := contracttest.Run(t, snoozeFamily, "return-record-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Snooze     vectorRecordSnooze `json:"snooze"`
			ReturnedAt string             `json:"returnedAt"`
		}
		c.DecodeInput(t, &in)
		var want struct {
			JSON   string          `json:"json"`
			Record json.RawMessage `json:"record"`
		}
		c.DecodeExpect(t, &want)
		got, ok := ReminderReturnPayload(in.Snooze.snooze(t), parseTime(t, in.ReturnedAt))
		if !ok {
			t.Fatalf("[%s] no record, want %s", c.ID, want.JSON)
		}
		if string(got) != want.JSON {
			t.Fatalf("[%s] record\n got %s\nwant %s", c.ID, got, want.JSON)
		}
		// The expected record is the same bytes, read back: the Swift reader checks its fields.
		var record, expected map[string]any
		if err := json.Unmarshal(got, &record); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(want.Record, &expected); err != nil {
			t.Fatal(err)
		}
		expected["kind"] = "reminder_return.v1"
		if !reflect.DeepEqual(record, expected) {
			t.Fatalf("[%s] record fields %v, want %v", c.ID, record, expected)
		}
	})
	if result.Ran != 9 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 9 run, none skipped", result)
	}
}

type decisionInput struct {
	Op string `json:"op"`
	// reply-wake
	Message *struct {
		MailboxID    string `json:"mailboxID"`
		InInbox      bool   `json:"inInbox"`
		InSent       bool   `json:"inSent"`
		MessageID    string `json:"messageID"`
		RFCMessageID string `json:"rfcMessageID"`
		From         string `json:"from"`
		// AutoSubmitted is absent (false) in most cases.
		AutoSubmitted bool `json:"autoSubmitted"`
	} `json:"message"`
	OwnAddresses   []string `json:"ownAddresses"`
	SenderSilenced bool     `json:"senderSilenced"`
	AlreadyWoken   bool     `json:"alreadyWoken"`
	// schedule, return-wait, pause
	DueAt string `json:"dueAt"`
	Now   string `json:"now"`
	// change-time, return-outcome, pause
	State      string `json:"state"`
	EarlyWake  bool   `json:"earlyWake"`
	WakeReason string `json:"wakeReason"`
	Manual     bool   `json:"manual"`
	Failed     bool   `json:"failed"`
	// reminder-record (and reply-wake's snooze, decoded per op)
	RawSnooze  json.RawMessage `json:"snooze"`
	ReturnedAt string          `json:"returnedAt"`
	// pause
	FolderPath    string      `json:"folderPath"`
	Present       []vectorRef `json:"present"`
	Gone          []string    `json:"gone"`
	Held          []string    `json:"held"`
	RescueHistory []struct {
		MessageID  string `json:"messageID"`
		Failures   int    `json:"failures"`
		LastFailed string `json:"lastFailed"`
	} `json:"rescueHistory"`
	// first-snooze
	Ensure string `json:"ensure"`
	// local-end
	End      string `json:"end"`
	Silenced bool   `json:"silenced"`
}

type decisionExpect struct {
	Wakes   *bool            `json:"wakes"`
	Allowed *bool            `json:"allowed"`
	Defers  *bool            `json:"defers"`
	Push    *bool            `json:"push"`
	Record  *bool            `json:"record"`
	JSON    *json.RawMessage `json:"json"` // reminder-record: always null (no record)
	Ends    *bool            `json:"ends"`
	Rescue  []string         `json:"rescue"`
	Step    *string          `json:"step"`
	Unhide  *bool            `json:"unhide"`
	Notify  *bool            `json:"notify"`
	// MarkUnread: the end marks the conversation's newest Inbox message unread (local-end).
	MarkUnread *bool `json:"markUnread"`
}

func set(keys []string) map[string]bool {
	out := map[string]bool{}
	for _, key := range keys {
		out[key] = true
	}
	return out
}

func wantBool(t *testing.T, id, what string, got bool, want *bool) {
	t.Helper()
	if want == nil {
		t.Fatalf("[%s] expect has no %s", id, what)
	}
	if got != *want {
		t.Fatalf("[%s] %s = %t, want %t", id, what, got, *want)
	}
}

// ensureAnswers are the folder ensurer's answers a first-snooze case names.
var ensureAnswers = map[string]error{
	"ready":      nil,
	"refused":    ErrFolderRefused,
	"not-synced": ErrFolderNotSynced,
	"not-ready":  ErrFolderNotReady,
	"transient":  errors.New("imap: connection reset"),
}

func TestVectorSnoozeDecision(t *testing.T) {
	result := contracttest.Run(t, snoozeFamily, "decision-v1.json", func(t *testing.T, c contracttest.Case) {
		var in decisionInput
		c.DecodeInput(t, &in)
		var want decisionExpect
		c.DecodeExpect(t, &want)
		switch in.Op {
		case "reply-wake":
			var s struct {
				State     string      `json:"state"`
				MailboxID string      `json:"mailboxID"`
				Mode      string      `json:"mode"`
				EarlyWake bool        `json:"earlyWake"`
				Refs      []vectorRef `json:"refs"`
			}
			if err := json.Unmarshal(in.RawSnooze, &s); err != nil {
				t.Fatal(err)
			}
			m := in.Message
			wake := ReplyWake{
				Snooze: Snooze{State: s.State, LogicalMailbox: parseMailbox(t, s.MailboxID), Mode: s.Mode, EarlyWake: s.EarlyWake,
					Refs: snoozeRefs(s.Refs)},
				Message: ReplyMessage{InInbox: m.InInbox, InSent: m.InSent, MessageID: m.MessageID,
					RFCMessageID: m.RFCMessageID, From: m.From, AutoSubmitted: m.AutoSubmitted},
				Mailbox:        parseMailbox(t, m.MailboxID),
				AlreadyWoken:   in.AlreadyWoken,
				Own:            OwnAddressSet(in.OwnAddresses),
				SenderSilenced: in.SenderSilenced,
			}
			wantBool(t, c.ID, "wakes", DecideReplyWake(wake), want.Wakes)
		case "schedule":
			wantBool(t, c.ID, "allowed", ScheduleAllowed(parseTime(t, in.DueAt), parseTime(t, in.Now)), want.Allowed)
		case "return-wait":
			wantBool(t, c.ID, "defers", ReturnWaitDefers(parseTime(t, in.DueAt), parseTime(t, in.Now)), want.Defers)
		case "change-time":
			snooze := Snooze{State: in.State, EarlyWake: in.EarlyWake}
			wantBool(t, c.ID, "allowed", ChangeTimeAllowed(snooze, in.Manual), want.Allowed)
		case "return-outcome":
			snooze := Snooze{State: SnoozeReturning, EarlyWake: in.EarlyWake, WakeReason: in.WakeReason}
			wantBool(t, c.ID, "push", ReturnPushes(snooze, in.Manual), want.Push)
			wantBool(t, c.ID, "record", WritesReturnRecord(snooze, in.Manual, in.Failed), want.Record)
		case "reminder-record":
			var s vectorRecordSnooze
			if err := json.Unmarshal(in.RawSnooze, &s); err != nil {
				t.Fatal(err)
			}
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(c.Expect, &keys); err != nil || string(keys["json"]) != "null" {
				t.Fatalf("[%s] a reminder-record decision case expects no record (json null)", c.ID)
			}
			if record, ok := ReminderReturnPayload(s.snooze(t), parseTime(t, in.ReturnedAt)); ok {
				t.Fatalf("[%s] made a record %s, want none", c.ID, record)
			}
		case "pause":
			now := parseTime(t, in.Now)
			facts := RescueFacts{FolderPath: in.FolderPath, Present: snoozeRefs(in.Present), Gone: set(in.Gone), Held: set(in.Held),
				Failures: map[string]int{}, LastFailed: map[string]time.Time{}}
			for _, entry := range in.RescueHistory {
				facts.Failures[entry.MessageID] = entry.Failures
				facts.LastFailed[entry.MessageID] = parseTime(t, entry.LastFailed)
			}
			// EndForPause: only a live snooze ends (EndForErase's compare-and-swap from
			// LiveSnoozeStates), and only an ended one queues its rescue.
			ends := IsLiveSnoozeState(in.State)
			wantBool(t, c.ID, "ends", ends, want.Ends)
			rescue := []string{}
			if ends {
				for _, ref := range SelectRescues(facts, now) {
					rescue = append(rescue, ref.MessageID)
				}
			}
			if want.Rescue == nil {
				want.Rescue = []string{}
			}
			if !reflect.DeepEqual(rescue, want.Rescue) {
				t.Fatalf("[%s] rescue = %v, want %v", c.ID, rescue, want.Rescue)
			}
		case "first-snooze":
			answer, known := ensureAnswers[in.Ensure]
			if !known {
				t.Fatalf("[%s] unknown ensure answer %q", c.ID, in.Ensure)
			}
			if want.Step == nil || string(DecideFirstSnooze(answer)) != *want.Step {
				t.Fatalf("[%s] step = %s, want %v", c.ID, DecideFirstSnooze(answer), want.Step)
			}
		case "local-end":
			got := DecideLocalEnd(LocalEnd(in.End), Snooze{State: SnoozeActive, EarlyWake: in.EarlyWake, WakeReason: in.WakeReason}, in.Silenced)
			wantBool(t, c.ID, "unhide", true, want.Unhide)
			wantBool(t, c.ID, "record", got.Record, want.Record)
			wantBool(t, c.ID, "notify", got.Notify, want.Notify)
			wantBool(t, c.ID, "markUnread", LocalEndMarksUnread(LocalEnd(in.End)), want.MarkUnread)
		default:
			t.Fatalf("[%s] unknown op %q", c.ID, in.Op)
		}
	})
	if result.Ran != 66 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 66 run, none skipped", result)
	}
}
