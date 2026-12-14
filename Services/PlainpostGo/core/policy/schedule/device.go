package schedule

import (
	"slices"
	"time"
)

// Direct Send Later and follow-ups on a device (core-account-registry design §3.1 and §6, Q4 b; CR-11): a Direct
// account's Send Later and follow-up reminders run on a device that declares it can keep a job alive (the core's
// open config, deviceJobs: the Mac's service yes, the iPhone no). Elsewhere they answer needsSync, as before. The
// deciders below are pure and pinned by Protocol/scheduled-mail-v1/fixtures/device-v1.json (device_vector_test.go
// here; the job runner reads the same cases on a real store in core/engine/jobs).

// Device job kinds, as Config.deviceJobs lists them.
const (
	DeviceJobSendLater = "sendLater"
	DeviceJobFollowUp  = "followUp"
)

// MissedSendAfter is how late a Send Later on a device may begin and still send: one that comes due while the
// device is asleep or off sends at the next wake if it is less than this late; otherwise it is missed, the draft
// kept and the user told, so a message never goes out a day late unnoticed (owner decision 2026-11-19).
const MissedSendAfter = 24 * time.Hour

// DeviceRoute is where a Direct account's Send Later or follow-up runs.
type DeviceRoute string

const (
	// DeviceRouteDevice: a job on this device (directSendLater, directFollowUp).
	DeviceRouteDevice DeviceRoute = "device"
	// DeviceRouteNeedsSync: the platform keeps no job alive; the feature needs Plainpost Sync (as before Q4 b).
	DeviceRouteNeedsSync DeviceRoute = "needsSync"
	// DeviceRouteRefused: the schedule is refused; the refusal is the user's copy.
	DeviceRouteRefused DeviceRoute = "refused"
)

// DeviceDeclares says whether deviceJobs (Config.deviceJobs, forward-compatible: unknown entries are ignored)
// declares kind.
func DeviceDeclares(deviceJobs []string, kind string) bool {
	return (kind == DeviceJobSendLater || kind == DeviceJobFollowUp) && slices.Contains(deviceJobs, kind)
}

// DeviceScheduleRoute decides a new Send Later or follow-up for a Direct account: the capability first (an
// undeclared kind is needsSync whatever its time), then the Node's own time check (ScheduleTimeRefusal of a
// scheduled_send or follow_up).
func DeviceScheduleRoute(kind string, deviceJobs []string, due, now time.Time) (DeviceRoute, string) {
	if !DeviceDeclares(deviceJobs, kind) {
		return DeviceRouteNeedsSync, ""
	}
	nodeKind := KindScheduledSend
	if kind == DeviceJobFollowUp {
		nodeKind = KindFollowUp
	}
	if reason := ScheduleTimeRefusal(nodeKind, OperationSchedule, due, now); reason != "" {
		return DeviceRouteRefused, reason
	}
	return DeviceRouteDevice, ""
}

// DeviceSendDue decides a device Send Later claimed at now: send (late when past LateThreshold, as SentLateness)
// while it is less than MissedSendAfter late, else missed. by is how late it is when late (zero otherwise, as
// SentLateness answers).
func DeviceSendDue(due, now time.Time) (send, late bool, by time.Duration) {
	late, by = SentLateness(due, now)
	return now.Sub(due) < MissedSendAfter, late, by
}

// DeviceCredentialsWait says whether a device send job whose account's credentials the host can't read right now (a
// locked Mac keychain: the secret vault answered an error, not "absent") waits for them: it does, unclaimed in effect
// (no attempt counted, its due time kept), until MissedSendAfter past its due time, when the claim decides as
// before (a Send Later is missed, the draft kept). A credential the vault says is absent is not this: it needs a new
// sign-in.
func DeviceCredentialsWait(due, now time.Time) bool {
	return now.Sub(due) < MissedSendAfter
}

// NodeHold is what a device knows of a Send Later's copy on the account's Node (a scheduled_send under the job's
// ID).
type NodeHold string

const (
	// NodeHoldHeld: the Node lists the job as scheduled, running or done: it sends the message (or did).
	NodeHoldHeld NodeHold = "held"
	// NodeHoldAbsent: the Node lists no such job, or one it cancelled or failed: it will never send this one.
	NodeHoldAbsent NodeHold = "absent"
	// NodeHoldUnknown: the Node couldn't be asked.
	NodeHoldUnknown NodeHold = "unknown"
)

// HandOffSettleWait is how long past its due time a Send Later whose source moved waits for the Node's answer about
// its copy (NodeHoldUnknown) before it fails as one the Node never took.
const HandOffSettleWait = 10 * time.Minute

// SourceMovedOutcome is what a device Send Later does when its source fence stops the local send.
type SourceMovedOutcome string

const (
	// SourceMovedHandedOver: the Node holds the job, so it is sent once, by the Node: the local job ends done, with
	// no failure and no send here.
	SourceMovedHandedOver SourceMovedOutcome = "handedOver"
	// SourceMovedFailed: the Node holds no copy: not sent, the draft kept, the job fails sourceChanged.
	SourceMovedFailed SourceMovedOutcome = "failed"
	// SourceMovedWait: the Node couldn't be asked yet; the job waits and asks again.
	SourceMovedWait SourceMovedOutcome = "wait"
)

// DeviceSourceMoved decides a Send Later at now whose source generation moved under it (the account joined a Node
// and its hand-off raced the due time). It is never reported failed while the Node holds it; a Node that can't be
// asked is waited for HandOffSettleWait past the due time.
func DeviceSourceMoved(due, now time.Time, hold NodeHold) SourceMovedOutcome {
	switch {
	case hold == NodeHoldHeld:
		return SourceMovedHandedOver
	case hold == NodeHoldUnknown && now.Sub(due) < HandOffSettleWait:
		return SourceMovedWait
	}
	return SourceMovedFailed
}

// DeviceFollowUpCompletes says whether a stored message of a device follow-up's conversation completes it: the
// Node's ReplyTransition of a pending follow-up (a reply from anyone but the user, after the send, not
// auto-submitted). A device follow-up ends at its due time, so the Node's later due → dismissed move has no
// device twin.
func DeviceFollowUpCompletes(facts ReplyFacts) bool {
	facts.State = FollowUpStatePending
	return ReplyTransition(facts) == FollowUpStateSatisfied
}

// DeviceFollowUpDue decides a device follow-up at its due time (DecideFollowUpRun of the standing, pending job the
// device holds): notify says the alert fires now (it comes due with Alert Me on), preview is its text.
func DeviceFollowUpDue(sent, heldBySend, answered, alerts bool, recipient string) (action FollowUpRunAction, notify bool, preview string) {
	action = DecideFollowUpRun(FollowUpRunFacts{Standing: true, State: FollowUpStatePending, Sent: sent, HeldBySend: heldBySend, Answered: answered})
	if action != FollowUpComeDue {
		return action, false, ""
	}
	return action, alerts, FollowUpDuePreview(recipient)
}
