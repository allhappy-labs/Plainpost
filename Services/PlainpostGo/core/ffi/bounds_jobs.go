package ffi

import (
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The job requests' schema bounds (P6-j): ScheduleJob, CancelJob and Jobs.

func init() {
	registerBounds("scheduleJob", func(r api.Request, b *bounds) {
		s := r.ScheduleJob
		if s == nil {
			return
		}
		b.text("jobID", s.JobID, api.ScheduleJobJobIDMinLength, api.ScheduleJobJobIDMaxLength)
		b.text("accountID", s.AccountID, api.ScheduleJobAccountIDMinLength, api.ScheduleJobAccountIDMaxLength)
		if !(s.DueAt >= api.ScheduleJobDueAtMinimum && s.DueAt <= api.ScheduleJobDueAtMaximum) { // NaN fails too
			b.problems = append(b.problems, fmt.Errorf("dueAt %v is outside %d…%d", s.DueAt, int64(api.ScheduleJobDueAtMinimum), int64(api.ScheduleJobDueAtMaximum)))
		}
		if s.ExpectedSourceGeneration != nil {
			b.number("expectedSourceGeneration", *s.ExpectedSourceGeneration, api.ScheduleJobExpectedSourceGenerationMinimum, unboundedNumber)
		}
		if u := s.UndoSend; u != nil {
			b.text("undoSend.draftID", u.DraftID, api.UndoSendJobDraftIDMinLength, api.UndoSendJobDraftIDMaxLength)
			b.text("undoSend.expectedHash", u.ExpectedHash, api.UndoSendJobExpectedHashMinLength, api.UndoSendJobExpectedHashMaxLength)
			b.optionalText("undoSend.sentMailbox", u.SentMailbox, api.UndoSendJobSentMailboxMinLength, api.UndoSendJobSentMailboxMaxLength)
		}
		snoozeJobBounds(s.Snooze, b)     // reads_snooze.go (P6-d1g)
		followUpJobBounds(s.FollowUp, b) // submit_schedule_mail.go (CR-7)
		// CR-4: the approval decisions' payloads.
		if a := s.ApprovedDelivery; a != nil {
			b.text("approvedDelivery.requestID", a.RequestID, api.ApprovedDeliveryJobRequestIDMinLength, api.ApprovedDeliveryJobRequestIDMaxLength)
			b.text("approvedDelivery.actorID", a.ActorID, api.ApprovedDeliveryJobActorIDMinLength, api.ApprovedDeliveryJobActorIDMaxLength)
			b.optionalText("approvedDelivery.idempotencyKey", a.IdempotencyKey, api.ApprovedDeliveryJobIdempotencyKeyMinLength,
				api.ApprovedDeliveryJobIdempotencyKeyMaxLength)
			b.optionalText("approvedDelivery.sentMailbox", a.SentMailbox, api.ApprovedDeliveryJobSentMailboxMinLength,
				api.ApprovedDeliveryJobSentMailboxMaxLength)
		}
		if d := s.DenySend; d != nil {
			b.text("denySend.requestID", d.RequestID, api.DenySendJobRequestIDMinLength, api.DenySendJobRequestIDMaxLength)
			b.text("denySend.actorID", d.ActorID, api.DenySendJobActorIDMinLength, api.DenySendJobActorIDMaxLength)
		}
	})
	registerBounds("cancelJob", func(r api.Request, b *bounds) {
		if c := r.CancelJob; c != nil {
			b.text("jobID", c.JobID, api.CancelJobJobIDMinLength, api.CancelJobJobIDMaxLength)
		}
	})
	registerBounds("jobs", func(r api.Request, b *bounds) {
		j := r.Jobs
		if j == nil {
			return
		}
		b.optionalText("accountID", j.AccountID, api.JobsAccountIDMinLength, api.JobsAccountIDMaxLength)
		if j.States != nil {
			b.items("states", len(j.States), api.JobsStatesMinItems, api.JobsStatesMaxItems)
		}
		if j.Limit != nil {
			b.number("limit", *j.Limit, api.JobsLimitMinimum, api.JobsLimitMaximum)
		}
	})
}
