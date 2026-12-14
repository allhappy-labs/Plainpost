package schedule

import (
	"fmt"
	"time"
)

// The pure deciders of Send Later and follow-up reminders (Spec E, E5): plain data in, a
// decision out, no store and no clock (time is always an explicit now). The Node's handlers and
// reply hook (internal/node/scheduledmail) gather the facts and call these; Protocol/scheduled-mail-v1/fixtures/decision-v1.json
// pins them (decision_vector_test.go). A decider's answer is the handler's: change one only
// together with the vectors.

// ScheduleTimeRefusal is the time check of a schedule or update: a new scheduled_send, and a
// new or changed follow_up, must be due after now. A scheduled_send update is never refused
// for its time: a job waiting to retry is already past due. "" accepts.
func ScheduleTimeRefusal(kind, operation string, due, now time.Time) string {
	if kind == KindScheduledSend && operation != OperationSchedule {
		return ""
	}
	if !due.After(now) {
		return PastTimeReason
	}
	return ""
}

// SendBeforeReminderRefusal refuses a send time at or after the earliest unsent reminder
// waiting for that send (waiting): the reminder would come due before the message went out.
func SendBeforeReminderRefusal(sendDue, reminderDue time.Time, waiting bool) string {
	if waiting && !sendDue.Before(reminderDue) {
		return BeforeReminderReason
	}
	return ""
}

// ReminderAfterSendRefusal refuses a reminder due at or before the scheduled send that holds
// its draft (held): it would end before its message went out.
func ReminderAfterSendRefusal(reminderDue, sendDue time.Time, held bool) string {
	if held && !sendDue.Before(reminderDue) {
		return AfterSendReminder
	}
	return ""
}

// SentLateness says whether a sent message went out late: it began (the journal's begin time,
// not when a later run was claimed) more than LateThreshold after its due time. A
// zero began is unknown and never late.
func SentLateness(due, began time.Time) (late bool, by time.Duration) {
	if by := began.Sub(due); !began.IsZero() && by > LateThreshold {
		return true, by
	}
	return false, 0
}

// SentPushes says whether a sent message's push goes out: an Undo Send job's on-time "sent"
// does not (the person just tapped Send, and the app shows it); its late send still does.
func SentPushes(undoSend, late bool) bool { return !undoSend || late }

// SavingWaitDefers says whether a send whose draft is still being saved (the Node filing it,
// or this device's save still on its way) waits without spending an attempt: up to
// MaxFilingDeferral past its due time. After that the ordinary retries take over.
func SavingWaitDefers(due, now time.Time) bool { return now.Sub(due) < MaxFilingDeferral }

// RecipientLimitRefusal is the hosted recipients-per-message cap on a scheduled message's To,
// Cc and Bcc. A limit of zero (or less) is off.
func RecipientLimitRefusal(limit, to, cc, bcc int) string {
	if limit > 0 && to+cc+bcc > limit {
		return fmt.Sprintf("This message has more than %d recipients.", limit)
	}
	return ""
}

// DailySendCapWindow is how far back the daily scheduled-send cap counts (spec §12.5).
const DailySendCapWindow = 24 * time.Hour

// DailySendCapApplies says whether the daily cap looks at an operation at all: only a
// schedule_job of a scheduled_send, with the cap on. An update, a cancel and other kinds are
// never refused.
func DailySendCapApplies(limit int, operation, jobKind string) bool {
	return limit > 0 && operation == OperationSchedule && jobKind == KindScheduledSend
}

// DailySendCapRefuses says whether a schedule the cap applies to is refused: the job does not
// exist yet (a replay of an applied schedule is never refused) and the account has created
// limit or more scheduled sends since DailySendCapWindowStart(now).
func DailySendCapRefuses(limit int, jobExists bool, createdInWindow int) bool {
	return !jobExists && createdInWindow >= limit
}

// DailySendCapWindowStart is the earliest creation time the daily cap counts.
func DailySendCapWindowStart(now time.Time) time.Time { return now.Add(-DailySendCapWindow) }

// FollowUpClockStart is when a new reminder's clock starts (its follow-up's sent_at), or nil
// while its message has not gone out (a scheduled send still holds the draft).
//
// A reminder for a message already sent (sent) starts when the message went out, not when the
// reminder reached the Node: the earliest of now, draftSentAt (when the send deleted the draft;
// nil unless the draft is delete_pending or deleted) and sentCopyAt (its Sent copy, when
// ingested). Otherwise an ingested Sent copy shows it went out. Otherwise it waits.
func FollowUpClockStart(sent bool, now time.Time, draftSentAt, sentCopyAt *time.Time) *time.Time {
	switch {
	case sent:
		at := now
		if draftSentAt != nil && draftSentAt.Before(at) {
			at = draftSentAt.UTC()
		}
		if sentCopyAt != nil && sentCopyAt.Before(at) {
			at = *sentCopyAt
		}
		return &at
	case sentCopyAt != nil:
		at := *sentCopyAt
		return &at
	default:
		return nil
	}
}

// FollowUpRunFacts is what a follow_up run knows about its reminder.
type FollowUpRunFacts struct {
	// Standing: the run's job is the one the follow-up points at (not superseded).
	Standing bool
	// State is the follow-up's state (FollowUpStatePending, …).
	State string
	// Sent: its message went out (the follow-up has a sent_at).
	Sent bool
	// HeldBySend: a scheduled send still holds the draft. Read only when not Sent.
	HeldBySend bool
	// Answered: a reply is already in the projection. Read only when Sent.
	Answered bool
}

// FollowUpRunAction is what a follow_up run does.
type FollowUpRunAction string

const (
	// FollowUpSkip: superseded, answered or dismissed already; nothing to do.
	FollowUpSkip FollowUpRunAction = "skip"
	// FollowUpWait: its message hasn't gone out and a scheduled send still holds the draft;
	// retry later (the send's attempts run ahead of this job's).
	FollowUpWait FollowUpRunAction = "wait"
	// FollowUpDismiss: never sent (its scheduled send failed or was cancelled); end quietly.
	FollowUpDismiss FollowUpRunAction = "dismiss"
	// FollowUpSatisfy: a reply is already in the projection; nothing to remind of.
	FollowUpSatisfy FollowUpRunAction = "satisfy"
	// FollowUpComeDue: still no reply at the due time. The follow-up becomes due, a parked job
	// lists it in Follow-ups and, with Alert Me, a push says so.
	FollowUpComeDue FollowUpRunAction = "due"
)

// DecideFollowUpRun is the follow_up run's decision, "no reply yet" included. Facts the
// decision doesn't reach may be left zero: HeldBySend only matters when not Sent, Answered
// only when Sent.
func DecideFollowUpRun(facts FollowUpRunFacts) FollowUpRunAction {
	switch {
	case !facts.Standing || facts.State != FollowUpStatePending:
		return FollowUpSkip
	case !facts.Sent && facts.HeldBySend:
		return FollowUpWait
	case !facts.Sent:
		return FollowUpDismiss
	case facts.Answered:
		return FollowUpSatisfy
	default:
		return FollowUpComeDue
	}
}

// FollowUpDuePreview is a due follow-up's push text.
func FollowUpDuePreview(recipient string) string { return "No reply from " + recipient + " yet" }

// ReplyFacts is one ingested message the reply hook matched to a follow-up.
type ReplyFacts struct {
	// State and SentAt are the follow-up's; FollowUpFrom is the address its message went from.
	State        string
	SentAt       *time.Time
	FollowUpFrom string
	// ReceivedAt, InSent and From are the message's.
	ReceivedAt time.Time
	InSent     bool
	From       string
	// OwnAddresses are the addresses the mailbox sends as, NormalizedAddress'd.
	OwnAddresses map[string]bool
	// AutoSubmitted is the message's: an auto-reply, bounce or other machine mail
	// (classify.AutoSubmitted), which answers nothing.
	AutoSubmitted bool
}

// ReplyTransition is the state a matched message moves a follow-up to, or "" for none:
//   - its message has not gone out yet, or the message is older than the send (a snoozed
//     message moved back): none;
//   - an auto-submitted message (an out-of-office reply, a bounce): none, so "remind me if
//     no reply" still reminds while the recipient is away;
//   - the user's own message (in Sent, from the follow-up's From or another address the
//     mailbox sends as): none while waiting, dismissed once due (you replied to it);
//   - anyone else's: satisfied.
//
// The hook moves only from pending or due, so a follow-up moves at most once.
func ReplyTransition(facts ReplyFacts) string {
	if facts.SentAt == nil || !facts.ReceivedAt.After(*facts.SentAt) || facts.AutoSubmitted {
		return ""
	}
	from := NormalizedAddress(facts.From)
	if facts.InSent || facts.OwnAddresses[from] || from == NormalizedAddress(facts.FollowUpFrom) {
		if facts.State != FollowUpStateDue {
			return ""
		}
		return FollowUpStateDismissed
	}
	return FollowUpStateSatisfied
}

// FollowUpChangeable says whether a device's update (Remind Again, a new time) or cancel
// (Dismiss) changes a follow-up: only through the job that stands for it, and only while it is
// still open (pending or due).
func FollowUpChangeable(standing bool, state string) bool {
	return standing && (state == FollowUpStatePending || state == FollowUpStateDue)
}

// FollowUpUpdateFacts is what a follow_up update is checked against.
type FollowUpUpdateFacts struct {
	// PayloadDue: the new payload says due:true, which only the Node writes (parked jobs).
	PayloadDue bool
	Due, Now   time.Time
	// Standing and State are the follow-up's, as for FollowUpChangeable.
	Standing bool
	State    string
	// Sent: its message went out. SendHeld and SendDue: the scheduled send holding its draft.
	Sent     bool
	SendHeld bool
	SendDue  time.Time
}

// FollowUpUpdateRefusal is a follow_up update's check, in the handler's order: a Node-only
// payload, the time, the standing job, a time not after the send it waits for, an ended
// follow-up. "" accepts. The handler reads the follow-up and the hold between the steps;
// the store's transition repeats the last one atomically.
func FollowUpUpdateRefusal(facts FollowUpUpdateFacts) string {
	if facts.PayloadDue {
		return UnchangeableReminder
	}
	if reason := ScheduleTimeRefusal(KindFollowUp, OperationUpdate, facts.Due, facts.Now); reason != "" {
		return reason
	}
	if !facts.Standing {
		return UnchangeableReminder
	}
	if !facts.Sent {
		if reason := ReminderAfterSendRefusal(facts.Due, facts.SendDue, facts.SendHeld); reason != "" {
			return reason
		}
	}
	if !FollowUpChangeable(facts.Standing, facts.State) {
		return UnchangeableReminder
	}
	return ""
}
