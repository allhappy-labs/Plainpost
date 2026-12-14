// Package schedule is the mail core's schedule policy: the pure deciders of the Sync Node's
// scheduled jobs. decide.go decides Send Later (scheduled_send) and follow-up reminders
// (follow_up), bulk.go a bulk_mail job's runs; JobChangeable decides whether a device's
// update or cancel may still change any job. Protocol/scheduled-mail-v1 pins them
// (decision-v1.json in decision_vector_test.go, bulk-decision-v1.json in bulk_vector_test.go).
//
// The Node's internal/node/scheduledmail and internal/node/bulkmail run the handlers and call
// these; internal/node/scheduler aliases the job kinds, operations and LateThreshold, and
// internal/node/postgres the follow-up states.
package schedule

import (
	"strings"
	"time"
)

// Job kinds the deciders tell apart (scheduler job kinds).
const (
	KindScheduledSend = "scheduled_send"
	KindFollowUp      = "follow_up"
)

// The client-signed operations on a scheduled job.
const (
	OperationSchedule = "schedule_job"
	OperationUpdate   = "update_scheduled_job"
	OperationCancel   = "cancel_scheduled_job"
)

// LateThreshold is how far past its due time a job may begin before it counts as late.
const LateThreshold = 2 * time.Minute

// JobChangeable says whether a client's update_scheduled_job or cancel_scheduled_job may still change a job in
// state (one of scheduled, running, done, failed, cancelled): only a job the worker hasn't claimed. A running,
// done, failed or cancelled job is left as it is and the operation is not applied. Pinned by
// Protocol/scheduled-mail-v1/fixtures/decision-v1.json ("job-change").
func JobChangeable(state string) bool { return state == "scheduled" }

// Follow-up states (node_follow_ups.state).
const (
	FollowUpStatePending   = "pending"
	FollowUpStateSatisfied = "satisfied"
	FollowUpStateDue       = "due"
	FollowUpStateDismissed = "dismissed"
)

// Refusals the deciders give. Each is user copy: the refused operation's or failed job's
// reason, shown verbatim.
const (
	// PastTimeReason refuses a send or reminder time that is not in the future.
	PastTimeReason = "That time has passed. Pick another."
	// BeforeReminderReason refuses a send time at or after a reminder waiting for that send:
	// the reminder would come due before the message went out. The send is refused rather
	// than the reminder moved, so the device that changes the time says so and the user picks.
	BeforeReminderReason = "Pick a send time before its reminder."
	// AfterSendReminder refuses a reminder time at or before the scheduled send holding its
	// draft.
	AfterSendReminder = "Pick a reminder time after the send time."
	// UnchangeableReminder refuses a change to a reminder that has ended, or through a job
	// that no longer stands for it.
	UnchangeableReminder = "That reminder can't be changed."
)

// MaxFilingDeferral is how long past its due time a send whose draft is still being saved
// (the Node filing it in Drafts: a large save's APPEND takes minutes) waits without spending an
// attempt (SavingWaitDefers); after that the ordinary retries with backoff take over and,
// spent, fail it as still being saved. The bound outlasts a large filing with a restart and
// its reconciliation.
const MaxFilingDeferral = 30 * time.Minute

// NormalizedAddress is an address as ReplyFacts.OwnAddresses keys it, and as ReplyTransition
// compares senders: trimmed and lower-cased.
func NormalizedAddress(address string) string { return strings.ToLower(strings.TrimSpace(address)) }
