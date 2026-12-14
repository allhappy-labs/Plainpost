package snooze

import (
	"bytes"
	"encoding/json"
	"time"
)

// The local variant (phase 6 plan, decision 19; P6-d1g): a Direct account's snooze or Remind Me runs on the device as
// a directSnooze / directRemind job of the core's job runner (core/engine/jobs). There is no folder: the device
// hides the conversation's messages from its Inbox until the snooze ends, and decides each end with this file's
// LocalEndOutcome, which is the Node's ReturnPushes and WritesReturnRecord over the same Snooze facts. A reply wakes
// a local snooze by DecideReplyWake, as on the Node. Protocol/snooze-v1 decision-v1's local-end cases pin it.

// LocalEnd is how a device-local snooze ends.
type LocalEnd string

const (
	// LocalEndDue: its job ran at (or after) its due time.
	LocalEndDue LocalEnd = "due"
	// LocalEndReply: a reply woke it (DecideReplyWake); its job ran at once.
	LocalEndReply LocalEnd = "reply"
	// LocalEndCancel: the user unsnoozed it or removed the reminder (CancelJob), the Node's manual Unsnooze.
	LocalEndCancel LocalEnd = "cancel"
	// LocalEndHandedOff: a Direct→Node switch handed it to the Node, which returns it from now on.
	LocalEndHandedOff LocalEnd = "handedOff"
	// LocalEndReturnedNow: a switch couldn't hand it over (the Node refused it, lacks snooze.v1, or it was already
	// due), so it comes back now with its reminder (decision 19: nothing is dropped silently).
	LocalEndReturnedNow LocalEnd = "returnedNow"
)

// LocalEndOutcome is what an end does besides showing the messages in the Inbox again (every end does that).
type LocalEndOutcome struct {
	// Record: write the reminder_return.v1 return on this device, as a Node return at its time does.
	Record bool
	// Notify: the reminder alerts now (the host's local notification; JobDue notify).
	Notify bool
}

// DecideLocalEnd decides a local snooze's end, s holding what the device knows of it (EarlyWake and WakeReason set
// when a reply woke it). A due job whose snooze a reply woke ends as LocalEndReply. A hand-off ends nothing here:
// the Node returns it. A return at the switch is the reminder coming back now, as at its time. silenced is a block
// rule on the conversation's newest message (an unreleased suppressNotification or moveToJunk action): the return is
// still recorded but doesn't alert, as the Node records its SnoozeReturnSilenced with MarkEarlyWake ("the return
// sends no push").
func DecideLocalEnd(end LocalEnd, s Snooze, silenced bool) LocalEndOutcome {
	if end == LocalEndDue && s.WakeReason == SnoozeWakeReply {
		end = LocalEndReply
	}
	switch end {
	case LocalEndDue, LocalEndReturnedNow:
		s.EarlyWake, s.WakeReason = silenced, ""
		return LocalEndOutcome{Record: WritesReturnRecord(s, false, false), Notify: ReturnPushes(s, false)}
	case LocalEndReply:
		s.EarlyWake, s.WakeReason = true, SnoozeWakeReply
		return LocalEndOutcome{Record: WritesReturnRecord(s, false, false), Notify: ReturnPushes(s, false)}
	case LocalEndCancel:
		return LocalEndOutcome{Record: WritesReturnRecord(s, true, false), Notify: ReturnPushes(s, true)}
	}
	return LocalEndOutcome{}
}

// LocalEndMarksUnread reports whether an end marks the conversation's newest message unread, as every Node return
// does (markNewestUnread runs for a return at its time, a reply's wake and a manual Unsnooze or Remove Reminder, a
// block rule's silenced return too): every end but a hand-off, whose Node returns it later.
func LocalEndMarksUnread(end LocalEnd) bool {
	switch end {
	case LocalEndDue, LocalEndReply, LocalEndCancel, LocalEndReturnedNow:
		return true
	}
	return false
}

// EncodeReturnPayload writes a snooze_return payload's canonical bytes as a device signs them (payload-v1's encode
// cases; Swift's ScheduledMailPayloadCodec): keys sorted, no HTML or slash escaping, conversation_key only when set.
// A local job keeps these bytes, so a Direct→Node switch hands the Node exactly what a device would have scheduled.
func EncodeReturnPayload(p ReturnPayload, conversationKey *string) ([]byte, error) {
	if p.Mode == "" {
		p.Mode = SnoozeModeStandard
	}
	type canonical struct {
		ConversationKey *string `json:"conversation_key,omitempty"`
		Manual          bool    `json:"manual"`
		MessageID       string  `json:"message_id"`
		Mode            string  `json:"mode"`
		Sender          string  `json:"sender"`
		Subject         string  `json:"subject"`
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(canonical{ConversationKey: conversationKey, Manual: p.Manual, MessageID: p.MessageID, Mode: p.Mode,
		Sender: p.Sender, Subject: p.Subject}); err != nil {
		return nil, err
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}

// ConversationKeyOf reads the client-only conversation_key of a payload ("" when it has none or isn't readable).
func ConversationKeyOf(raw []byte) string {
	var p struct {
		ConversationKey *string `json:"conversation_key"`
	}
	if json.Unmarshal(raw, &p) != nil || p.ConversationKey == nil {
		return ""
	}
	return *p.ConversationKey
}

// ReturnRecordMessageIDs are the Message-IDs a return record of s at returnedAt carries (ReminderReturnPayload's,
// with its size bound); none when no record can be made.
func ReturnRecordMessageIDs(s Snooze, returnedAt time.Time) []string {
	payload, ok := ReminderReturnPayload(s, returnedAt)
	if !ok {
		return nil
	}
	var record reminderReturnRecord
	if json.Unmarshal(payload, &record) != nil {
		return nil
	}
	return record.RFCMessageIDs
}

// LocalKindMode reports whether mode fits a local job of kind: a directSnooze is a standard snooze, a directRemind
// a reply-aware Remind Me (if_no_reply or regardless), as a Node job pulled back is kinded.
func LocalKindMode(kind, mode string) bool {
	switch kind {
	case "directSnooze":
		return mode == SnoozeModeStandard || mode == ""
	case "directRemind":
		return mode == SnoozeModeIfNoReply || mode == SnoozeModeRegardless
	}
	return false
}
