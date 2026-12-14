// Package snooze is the mail core's snooze policy: the snooze model (a node_snoozes row, its
// states, modes and wake reason), the client-signed snooze_return payload, the
// reminder_return.v1 record a return writes, and the pure deciders of the Sync Node's snooze
// feature (decide.go). Protocol/snooze-v1 pins them (vector_test.go); the Swift twin of the
// payload and record readers is Tests/PlainpostCoreTests/SnoozeVectorTests.swift.
//
// The Node's internal/node/snooze runs the handlers, the wake hook and the folder worker and
// calls these; internal/node/postgres stores the model and aliases its types.
package snooze

import (
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Snooze states (node_snoozes.state).
const (
	SnoozeAwaitingFolder = "awaiting_folder"
	SnoozeActive         = "active"
	SnoozeReturning      = "returning"
	SnoozeReturned       = "returned"
	SnoozeCancelled      = "cancelled"
	SnoozeFailed         = "failed"
)

// MaxSnoozeRefs is the most messages one snooze records (node_snoozes.message_refs).
// Snooze moves the whole conversation, so a longer one is refused rather than capped:
// recording fewer refs than it moves would leave mail behind in the hidden folder.
const MaxSnoozeRefs = 500

// A snooze's mode: what a reply does. Standard and if-no-reply wake on a reply; regardless never
// does (the reply shows in the Inbox, the snoozed messages return at their time).
const (
	SnoozeModeStandard   = "standard"
	SnoozeModeIfNoReply  = "if_no_reply"
	SnoozeModeRegardless = "regardless"
)

// SnoozeWakeReply is node_snoozes.wake_reason for a snooze a reply woke.
const SnoozeWakeReply = "reply"

// SnoozeRef names one snoozed message by its Node message ID and its RFC Message-ID.
type SnoozeRef struct {
	MessageID    string `json:"message_id"`
	RFCMessageID string `json:"rfc_message_id"`
}

// Snooze is one node_snoozes row: a conversation snoozed until WakeAt by the scheduler job
// JobID, with the messages the Node moved into FolderPath.
type Snooze struct {
	AccountID      identity.AccountID
	JobID          string
	LogicalMailbox identity.LogicalMailboxID
	ThreadID       string
	FolderPath     string
	WakeAt         time.Time
	Refs           []SnoozeRef
	Subject        string
	Sender         string
	State          string
	EarlyWake      bool
	// Mode says what a reply does (SnoozeMode*); empty on insert is standard.
	Mode string
	// WakeReason is SnoozeWakeReply when a reply woke it. A return silenced by a block rule is
	// EarlyWake with no reason: it really came back at its time.
	WakeReason string
	// UpdatedAt is when the snooze last changed (read only; the store sets it).
	UpdatedAt time.Time
}

const (
	// MaxReturnDeferral bounds how long past its due time a return waits on its own steps
	// (moves into the folder, the unread flag, the moves back) by looking again every
	// scheduler tick without spending an attempt (the Node's scheduler.Deferred). That keeps
	// the mail and its push seconds behind those steps instead of a retry's backoff. Past it
	// the waits are ordinary retries, whose attempts running out fail the job and rescue the
	// mail. It matches the window the retries alone used to give the steps (30 s doubling,
	// 6 tries).
	MaxReturnDeferral = 15 * time.Minute

	// MaxRescueFailures is how many failed rescues of one copy in the folder (each one a move
	// back that used all its attempts) are queued before the Node leaves that copy alone: a
	// move the provider keeps refusing isn't retried for ever. The user can still move it.
	MaxRescueFailures = 6
	// rescueRetryBase spaces the rescues of a copy whose rescue failed: 30 min after the
	// first failure, doubling after each one (30 min, 1 h, 2 h, 4 h, 8 h).
	rescueRetryBase = 30 * time.Minute
)

// UnsnoozableReason refuses or fails a job the Node can't read as a snooze.
const UnsnoozableReason = "A reminder can't be set on this conversation now."

// ErrUnsnoozable is a snooze_return job the Node can't read as a snooze; its text is the job's
// reason.
var ErrUnsnoozable = errors.New(UnsnoozableReason)

// ErrTimePassed refuses a snooze whose time is not in the future. Its text is the job's reason.
var ErrTimePassed = errors.New("That time has passed. Pick another.")

// The folder ensurer's answers DecideFirstSnooze tells apart. ErrFolderRefused and
// ErrFolderNotSynced are refusals a failed snooze job carries as its reason, shown verbatim on
// every device.
var (
	ErrFolderRefused   = errors.New("Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.")
	ErrFolderNotSynced = errors.New("Couldn't set a reminder: your server doesn't sync extra folders for this account.")
	// ErrFolderNotReady is no refusal: the folder exists but hasn't synced yet; try again.
	ErrFolderNotReady = errors.New("Your Sync Node is still setting up the Snoozed folder.")
)

// ReturnPayload is the client-signed snooze_return payload. Subject and Sender are display
// data for the Snoozed mailbox. Manual marks Unsnooze (due_at updated to now), which returns
// without a push. Mode says what a reply does; a job scheduled before modes has none and is
// standard. Only these fields are read: the job keeps the signed bytes, with the fields only
// devices read (conversation_key).
type ReturnPayload struct {
	MessageID string `json:"message_id"`
	Subject   string `json:"subject"`
	Sender    string `json:"sender"`
	Manual    bool   `json:"manual"`
	Mode      string `json:"mode"`
}

// ReplyMessage is what DecideReplyWake reads of a new message: the Node's
// ingest.InboundMessage, as the wake hook converts it.
type ReplyMessage struct {
	// MessageID is its Node message ID; RFCMessageID its Message-ID header ("" when none).
	MessageID    string
	RFCMessageID string
	// From is the bare address of its first From.
	From string
	// InInbox and InSent say whether this membership is in the Inbox and in Sent (the user's
	// own message).
	InInbox bool
	InSent  bool
	// AutoSubmitted is an auto-reply, bounce or other machine mail (classify.AutoSubmitted):
	// it is no reply and wakes nothing.
	AutoSubmitted bool
}
