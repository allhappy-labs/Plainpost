package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
)

// Routed scheduling in the activity log (CR-7 with TF-14, #24). ScheduleMail, UpdateScheduledMail and
// CancelScheduledMail are mutations through the envelope's actor; whichever route the core took (a device job or the
// account's Node), an applied answer is one entry, a rejected or refused one a rejected entry, and an answer that
// changed nothing anywhere (needsSync, nodeUnreachable, nodeLacksFeature, the hosted limits) none. A snooze or Remind
// Me on its message reads as ScheduleJob's (mail.snooze, mail.remind); Send Later and follow-ups, and every update and
// cancel, as the job (job.schedule, job.update, job.cancel) on target kind job (device) or scheduled_job (Node), as
// SubmitScheduledJobOperation's do.

func recordScheduleMail(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	s := request.ScheduleMail
	var message *activityItem
	if s.Target.Snooze != nil && (s.ScheduleKind == api.MailScheduleKindSnooze || s.ScheduleKind == api.MailScheduleKindRemind) {
		action := "mail.snooze"
		if s.ScheduleKind == api.MailScheduleKindRemind {
			action = "mail.remind"
		}
		id := s.Target.Snooze.MessageID
		item := messageItem(action, id, activityMessageOwners(ctx, db, id)[id], activity.ResultApplied, s.JobID)
		message = &item
	}
	return scheduleMailFinish(s.AccountID, s.JobID, "job.schedule", message)
}

func recordUpdateScheduledMail(_ context.Context, _ *sqlite.DB, request api.Request) activityFinish {
	u := request.UpdateScheduledMail
	return scheduleMailFinish(u.AccountID, u.JobID, "job.update", nil)
}

func recordCancelScheduledMail(_ context.Context, _ *sqlite.DB, request api.Request) activityFinish {
	c := request.CancelScheduledMail
	return scheduleMailFinish(c.AccountID, c.JobID, "job.cancel", nil)
}

// scheduleMailFinish reads a ScheduleMailResult: message, when set, is the entry in place of the job's.
func scheduleMailFinish(accountID, jobID, action string, message *activityItem) activityFinish {
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.ScheduleMailResult == nil {
			return nil
		}
		answer := response.Result.ScheduleMailResult
		result := activity.ResultApplied
		switch answer.Outcome {
		case api.MailScheduleOutcomeApplied:
			if answer.Created != nil && !*answer.Created {
				return nil // the same job again: scheduled before, logged then
			}
		case api.MailScheduleOutcomeRejected, api.MailScheduleOutcomeRefused:
			result = activity.ResultRejected
		default:
			return nil
		}
		onNode := answer.Route != nil && *answer.Route == api.MailScheduleRouteNode
		operationID := jobID
		if onNode && answer.IdempotencyKey != nil {
			operationID = *answer.IdempotencyKey
		}
		if message != nil {
			item := *message
			item.result, item.operationID = result, operationID
			if item.accountID == "" {
				item.accountID = accountID
			}
			return []activityItem{item}
		}
		kind := "job"
		if onNode {
			kind = "scheduled_job"
		}
		item := activityItem{action: action, targetKind: kind, targetID: jobID, accountID: accountID, result: result,
			operationID: operationID}
		if action == "job.cancel" {
			item.undoOf = jobID
		}
		return []activityItem{item}
	}
}
