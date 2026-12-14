package jobs

import (
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The runner's decisions, on the Sync Node's pure policy (decision 10): the same answers the Node's scheduler and
// snooze worker give, pinned by scheduled-mail-v1 and snooze-v1 (vector_test.go reads them here).

// ScheduleRefusal is a new job's due-time check: "" accepts. An undoSend or directSendLater is a Send Later's
// schedule (schedule.ScheduleTimeRefusal of a scheduled_send), a directFollowUp a follow_up's; a directSnooze or
// directRemind a snooze's (snooze.ScheduleAllowed). Each must be due after now.
func ScheduleRefusal(kind string, due, now time.Time) string {
	switch kind {
	case sqlite.JobKindUndoSend:
		return schedule.ScheduleTimeRefusal(schedule.KindScheduledSend, schedule.OperationSchedule, due, now)
	case sqlite.JobKindDirectSnooze, sqlite.JobKindDirectRemind:
		if !snooze.ScheduleAllowed(due, now) {
			return snooze.ErrTimePassed.Error()
		}
		return ""
	case sqlite.JobKindDirectSendLater:
		return schedule.ScheduleTimeRefusal(schedule.KindScheduledSend, schedule.OperationSchedule, due, now)
	case sqlite.JobKindDirectFollowUp:
		return schedule.ScheduleTimeRefusal(schedule.KindFollowUp, schedule.OperationSchedule, due, now)
	}
	return ""
}

// deviceKind is a device job kind's Config.deviceJobs name ("" for another job kind).
func deviceKind(kind string) string {
	switch kind {
	case sqlite.JobKindDirectSendLater:
		return schedule.DeviceJobSendLater
	case sqlite.JobKindDirectFollowUp:
		return schedule.DeviceJobFollowUp
	}
	return ""
}

// declares says whether the platform declared kind's device job (schedule.DeviceDeclares).
func (r *Runner) declares(kind string) bool {
	return schedule.DeviceDeclares(r.cfg.DeviceJobs, deviceKind(kind))
}

// Lateness says whether a job that began at began ran late: more than schedule.LateThreshold after its due time
// (schedule.SentLateness). There is no cap: a job hours late still runs, and is reported.
func Lateness(due, began time.Time) (late bool, by time.Duration) {
	return schedule.SentLateness(due, began)
}

// Reports says whether a job's run is reported to the user (schedule.SentPushes): an Undo Send's on-time send is
// not (the person just tapped Send); its late send is, by JobLate. An approval decision never is (it runs at once;
// its dueAt is the decision's time, CR-4). Other kinds always are (P6-d1g's JobDue).
func Reports(kind string, late bool) bool {
	if sqlite.IsDeliveryKind(kind) {
		return false
	}
	return schedule.SentPushes(kind == sqlite.JobKindUndoSend, late)
}
