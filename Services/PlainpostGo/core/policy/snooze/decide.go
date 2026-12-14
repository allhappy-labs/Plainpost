package snooze

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The snooze decisions, as pure functions of plain data: no store, no transaction, no wall
// clock (time is always an explicit now). The Node's handlers read the facts, call these and
// act on the answer; Protocol/snooze-v1 pins them (vector_test.go). Spec E, E5.

// LiveSnoozeStates are the states of a snooze that hasn't ended. Erase, pause, cancel and the
// rescue end a snooze from any of them (a compare-and-swap from these states).
var LiveSnoozeStates = []string{SnoozeAwaitingFolder, SnoozeActive, SnoozeReturning}

// IsLiveSnoozeState reports whether a snooze in state hasn't ended: a pause ends it and returns
// its mail to the Inbox.
func IsLiveSnoozeState(state string) bool {
	for _, live := range LiveSnoozeStates {
		if state == live {
			return true
		}
	}
	return false
}

// DecodeReturnPayload reads the client-signed snooze_return payload as the Node does: JSON
// whose message_id is a valid Node message ID, and a mode that is empty or missing (standard),
// standard, if_no_reply or regardless. Every other field is optional (its zero value), and
// fields the Node doesn't read are ignored. Anything else is ErrUnsnoozable.
func DecodeReturnPayload(raw []byte) (ReturnPayload, error) {
	var payload ReturnPayload
	if err := json.Unmarshal(raw, &payload); err != nil || mail.MessageID(payload.MessageID).Validate() != nil {
		return ReturnPayload{}, ErrUnsnoozable
	}
	switch payload.Mode {
	case "":
		payload.Mode = SnoozeModeStandard
	case SnoozeModeStandard, SnoozeModeIfNoReply, SnoozeModeRegardless:
	default:
		return ReturnPayload{}, ErrUnsnoozable
	}
	return payload, nil
}

// ScheduleAllowed reports whether a snooze due at dueAt may be set now: its time must be in the
// future.
func ScheduleAllowed(dueAt, now time.Time) bool { return dueAt.After(now) }

// ChangeTimeAllowed reports whether a job update (Change Time, or Unsnooze when manual) is
// accepted for snooze s. Unsnooze always is. Change Time is refused once the conversation is
// coming back: a reply woke it, a block rule silenced its return, or the return began.
func ChangeTimeAllowed(s Snooze, manual bool) bool {
	if manual {
		return true
	}
	return !s.EarlyWake && (s.State == SnoozeAwaitingFolder || s.State == SnoozeActive)
}

// ReturnWaitDefers reports whether a due return waiting on one of its own steps looks again
// next tick without spending an attempt (true), or retries with backoff (false): it defers for
// MaxReturnDeferral past its due time.
func ReturnWaitDefers(dueAt, now time.Time) bool { return now.Sub(dueAt) < MaxReturnDeferral }

// WakesOnReply reports whether a reply can wake a snooze of this mode. Standard and if-no-reply
// do; regardless never does (the reply shows in the Inbox, the snoozed messages return at
// their time).
func WakesOnReply(mode string) bool { return mode != SnoozeModeRegardless }

// ReplyWake is what the wake hook knows about one new message and one snooze it matched by
// thread or by In-Reply-To/References (the store's WakeableSnoozes, which also lists only
// active snoozes).
type ReplyWake struct {
	Snooze Snooze
	// Message is the new message; Mailbox is its parsed mailbox.
	Message ReplyMessage
	Mailbox identity.LogicalMailboxID
	// AlreadyWoken is true when this snooze was woken earlier on the same page.
	AlreadyWoken bool
	// Own is the mailbox's own addresses (OwnAddressSet): a message from one is the user's own.
	Own map[string]bool
	// SenderSilenced is true when a mail rule silences or junks the message (Block Sender).
	SenderSilenced bool
}

// ReplyCandidate is the part of DecideReplyWake that needs no sender facts: the wake hook reads
// the mailbox's own addresses and rules only once some snooze is a candidate.
func ReplyCandidate(w ReplyWake) bool {
	m, s := w.Message, w.Snooze
	if !m.InInbox || m.InSent || m.AutoSubmitted {
		return false
	}
	if s.State != SnoozeActive || s.LogicalMailbox != w.Mailbox || s.EarlyWake || w.AlreadyWoken || ownMessageOf(s, m) {
		return false
	}
	return WakesOnReply(s.Mode)
}

// DecideReplyWake reports whether the new message wakes the snooze (D4). It does when it is a
// new Inbox message (not in Sent) of the snooze's mailbox that is not one of the snooze's own
// messages (by Node ID or Message-ID), not the user's own, not auto-submitted (an
// out-of-office reply or a bounce), and not from a sender a rule silences, while the snooze is active, its mode wakes on a reply, and it hasn't been woken (or
// silenced) already.
func DecideReplyWake(w ReplyWake) bool {
	return ReplyCandidate(w) && !w.Own[NormalizedAddress(w.Message.From)] && !w.SenderSilenced
}

// OwnAddressSet is the set DecideReplyWake matches a sender against.
func OwnAddressSet(addresses []string) map[string]bool {
	own := make(map[string]bool, len(addresses))
	for _, address := range addresses {
		own[NormalizedAddress(address)] = true
	}
	return own
}

// ownMessageOf reports whether the message is one of the snooze's own, by Node ID or by
// Message-ID.
func ownMessageOf(snooze Snooze, message ReplyMessage) bool {
	for _, ref := range snooze.Refs {
		if ref.MessageID == message.MessageID || (message.RFCMessageID != "" && ref.RFCMessageID == message.RFCMessageID) {
			return true
		}
	}
	return false
}

// NormalizedAddress is an address as OwnAddressSet keys it: trimmed and lower-cased.
func NormalizedAddress(address string) string { return strings.ToLower(strings.TrimSpace(address)) }

// ReturnPushes reports whether snooze s's return sends a push: never for an early wake (a
// reply's own notification is the alert, or a block rule silenced it) or a manual Unsnooze.
// A return that does push still asks the block rules first.
func ReturnPushes(s Snooze, manual bool) bool { return !s.EarlyWake && !manual }

// WritesReturnRecord reports whether a finished return writes its reminder_return.v1: only a
// return at its time, never a reply's wake, a manual Unsnooze or a return with a failed move.
// A block rule's silenced return does write it.
func WritesReturnRecord(s Snooze, manual, failed bool) bool {
	return !manual && !failed && s.WakeReason != SnoozeWakeReply
}

// RescueFacts is what a rescue (a pause, a cancel, a failed return, the folder worker's sweep)
// knows about one ended snooze's mail.
type RescueFacts struct {
	// FolderPath is the snooze's folder; empty when nothing was ever moved.
	FolderPath string
	// Present is the snooze's copies the projection shows in the folder, oldest first.
	Present []SnoozeRef
	// Gone is the folder copies (by Node ID) a move back or an earlier rescue already moved or
	// is moving now.
	Gone map[string]bool
	// Held is the Node IDs and Message-IDs a live snooze holds (the conversation snoozed again).
	Held map[string]bool
	// Failures and LastFailed are each copy's failed rescues and when the last one ended.
	Failures   map[string]int
	LastFailed map[string]time.Time
}

// SelectRescues is the copies a rescue queues back to the Inbox now, oldest first. It leaves a
// copy that is gone, held by a live snooze, or whose earlier rescues failed and wait out their
// spacing (RescueAllowed).
func SelectRescues(f RescueFacts, now time.Time) []SnoozeRef {
	if f.FolderPath == "" {
		return nil
	}
	var queued []SnoozeRef
	for _, ref := range f.Present {
		if f.Gone[ref.MessageID] || f.Held[ref.MessageID] || (ref.RFCMessageID != "" && f.Held[ref.RFCMessageID]) {
			continue
		}
		if !RescueAllowed(f.Failures[ref.MessageID], f.LastFailed[ref.MessageID], now) {
			continue
		}
		queued = append(queued, ref)
	}
	return queued
}

// RescueAllowed reports whether a copy whose rescue failed `failures` times, the last one at
// lastFailed, may be queued back again now: 30 min after the first failure, doubling after
// each one, and never after MaxRescueFailures.
func RescueAllowed(failures int, lastFailed, now time.Time) bool {
	switch {
	case failures <= 0:
		return true
	case failures >= MaxRescueFailures:
		return false
	}
	return !now.Before(lastFailed.Add(rescueRetryBase << (failures - 1)))
}

// FirstSnoozeStep is what the folder worker does with a first snooze, given the folder
// ensurer's answer for its mailbox.
type FirstSnoozeStep string

const (
	// FirstSnoozeStart makes the snooze active in its folder and queues the moves.
	FirstSnoozeStart FirstSnoozeStep = "start"
	// FirstSnoozeRefuse fails the snooze and its job with the refusal as the reason.
	FirstSnoozeRefuse FirstSnoozeStep = "refuse"
	// FirstSnoozeWait leaves it for the next pass: the folder is still syncing, or trouble
	// worth retrying.
	FirstSnoozeWait FirstSnoozeStep = "wait"
)

// DecideFirstSnooze maps the folder ensurer's answer to the folder worker's step.
func DecideFirstSnooze(ensureErr error) FirstSnoozeStep {
	switch {
	case ensureErr == nil:
		return FirstSnoozeStart
	case errors.Is(ensureErr, ErrFolderRefused), errors.Is(ensureErr, ErrFolderNotSynced):
		return FirstSnoozeRefuse
	default:
		return FirstSnoozeWait
	}
}
