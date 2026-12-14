package switcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Direct Send Later and follow-ups across a switch (core-account-registry design §3.1, CR-11), the snoozes'
// pattern (snooze.go) for the device jobs a platform that declared deviceJobs runs:
//
//   - Joining a Node (handOffDeviceJobs, right after the source write and on every pass after): each pending
//     directSendLater has its draft saved to the Node (DeviceJobs.SaveForNode: the router's save, which names the
//     revision and digest the send pins), then a scheduled_send under the job's own ID (key sendlater-handoff.<jobID>)
//     takes over and the local job ends. A Node that refuses the save or the schedule fails the local job with
//     notHandedOff: not sent, the draft kept, the user told (the account is the Node's now, so this device can't send
//     it either). A Node that can't be reached leaves the job for the next pass; one due meanwhile is claimed here and
//     its fence stops it: handed over when the Node holds a scheduled_send under its ID (SendLaterHold, which the
//     runner asks; the Node sends it once), else sourceChanged, the draft kept. A key already bound, or a lost answer, is settled by the Node's
//     scheduled_send list as the snoozes' are.
//   - A directFollowUp goes with its send: once no send on this device holds its draft and its message hasn't gone
//     out, a follow_up (sent false) under its ID (key followup-handoff.<jobID>) waits on the Node's send. One whose
//     message already went out stays here: the Node has no draft of a message this device sent, and the follow-up
//     keeps watching the mirrored mail. A Node that won't take one keeps it here too, and its hand-offs stop (the
//     snoozes' keptKey).
//   - Leaving a Node (pullBackDeviceJobs, before the release's source write): each scheduled Node scheduled_send
//     whose draft is stored here, and each pending follow_up, is adopted under pulledBackDeviceJobID(the Node's job
//     ID), the Send Later fenced on the release's generation, then cancelled on the Node (keys sendlater-pullback. and
//     followup-pullback.<jobID>). A cancel the Node refused or that never reached it removes the adoption, so the job
//     stays on the Node (a lost answer is settled by the Node's list; unreadable, a Send Later stays there, since a
//     message sent twice is worse, and a follow-up comes here); one already due, an Undo Send handed over, a parked due follow-up and a draft this device
//     doesn't hold stay on the Node too.

const (
	scheduledSendJobKind = "scheduled_send"
	followUpJobKind      = "follow_up"

	sendLaterHandOffKeyPrefix  = "sendlater-handoff."
	followUpHandOffKeyPrefix   = "followup-handoff."
	sendLaterPullBackKeyPrefix = "sendlater-pullback."
	followUpPullBackKeyPrefix  = "followup-pullback."
)

// nodeSendPayload is the Node's scheduled_send payload (internal/node/scheduledmail sendPayload).
type nodeSendPayload struct {
	DraftID       string   `json:"draft_id"`
	To            []string `json:"to"`
	Subject       string   `json:"subject"`
	UndoSend      bool     `json:"undo_send,omitempty"`
	DraftDigest   string   `json:"draft_digest,omitempty"`
	DraftRevision string   `json:"draft_revision,omitempty"`
}

// nodeFollowUpPayload is the Node's follow_up payload (internal/node/scheduledmail followUpPayload).
type nodeFollowUpPayload struct {
	FollowUpID string   `json:"follow_up_id"`
	DraftID    string   `json:"draft_id"`
	Alerts     bool     `json:"alerts"`
	Sent       bool     `json:"sent"`
	To         []string `json:"to,omitempty"`
	Subject    string   `json:"subject,omitempty"`
	Due        bool     `json:"due"`
}

// nodeJobsOf reads the mailbox's jobs of kind.
func nodeJobsOf(ctx context.Context, session nodeclient.Session, logical identity.LogicalMailboxID, kind string) ([]wire.ScheduledJob, error) {
	body, err := wire.EncodeScheduledJobsRead(logical, kind)
	if err != nil {
		return nil, err
	}
	raw, err := get(ctx, session, "POST", "/v1/scheduled-jobs/read", body)
	if err != nil {
		return nil, err
	}
	return wire.DecodeScheduledJobs(raw)
}

// nodeJobState is jobID's state among the Node's jobs of kind ("" when unlisted; ok false when unreadable).
func nodeJobState(ctx context.Context, session nodeclient.Session, logical identity.LogicalMailboxID, kind, jobID string) (string, bool) {
	jobs, err := nodeJobsOf(ctx, session, logical, kind)
	if err != nil {
		return "", false
	}
	for _, job := range jobs {
		if job.ID == jobID {
			return job.State, true
		}
	}
	return "", true
}

// pulledBackDeviceJobID is the local job ID a pulled-back Node Send Later or follow-up gets (pulledBackID's
// reasoning: the Node keeps a job ID for good, so each join→leave cycle derives the next one).
func pulledBackDeviceJobID(nodeJobID string) string {
	sum := sha256.Sum256([]byte("plainpost.device-job-pullback.v1\x00" + nodeJobID))
	return "pbj-" + hex.EncodeToString(sum[:16])
}

// handOffDeviceJobs hands account's pending device jobs to its Node's mailbox (signing at the copy's epoch).
func (s *Switcher) handOffDeviceJobs(ctx context.Context, side Side, account string, copy wire.MailAccount, nodeID string) {
	sessions := side.Sessions
	if s.cfg.DeviceJobs == nil || sessions == nil {
		return
	}
	pending, err := s.cfg.DeviceJobs.Pending(ctx, account)
	if err != nil {
		return
	}
	pending = s.unkeptDeviceJobs(ctx, nodeID, account, pending)
	if len(pending) == 0 {
		return
	}
	_, session, err := sessions.Session(ctx, account)
	if err != nil {
		s.logf("device job hand-off %s: %s", account, Code(err))
		return
	}
	if epoch := copy.AuthorityEpoch(); epoch > 0 {
		session.SetAuthorityEpoch(copy.Logical, epoch)
	}
	now := s.now()
	// handed: the drafts whose send went to the Node in this pass (Pending lists Send Laters first), so their
	// follow-ups go with them.
	handed := map[string]bool{}
	for _, job := range pending {
		switch {
		case job.Kind == DirectSendLater && !job.DueAt.After(now):
			// Due already: this device's runner claims it, and its fence stops it (handed over when the Node holds
			// it, else sourceChanged, the draft kept).
		case job.Kind == DirectSendLater && !wire.ValidJobID(job.JobID):
			s.notHandedOff(ctx, account, job, "")
		case job.Kind == DirectSendLater:
			if s.handOffSendLater(ctx, account, copy.Logical, session, job) {
				handed[job.DraftID] = true
			}
		case job.Kind == DirectFollowUp && job.Parked:
			if err := s.cfg.DeviceJobs.HandedOff(ctx, account, job.JobID); err != nil {
				s.logf("follow-up hand-off %s: end a parked one: %v", account, err)
			}
		case job.Sent, job.HeldLocally && !handed[job.DraftID], !job.DueAt.After(now):
			// Its message went out from here (it stays), its send is still here (it goes with it), or it is due
			// now: this pass leaves it.
		case !wire.ValidJobID(job.JobID):
			s.keepDeviceJob(ctx, nodeID, account, job.JobID)
		default:
			s.handOffFollowUp(ctx, account, nodeID, copy.Logical, session, job)
		}
	}
}

// handOffSendLater hands one Send Later over; true when the Node holds it now.
func (s *Switcher) handOffSendLater(ctx context.Context, account string, logical identity.LogicalMailboxID, session nodeclient.Session, job DeviceJob) bool {
	saved, err := s.cfg.DeviceJobs.SaveForNode(ctx, account, job)
	switch {
	case err != nil:
		s.logf("send later hand-off %s: save: %v", account, err)
		return false
	case saved.Refused:
		s.notHandedOff(ctx, account, job, saved.Message)
		return false
	case !saved.Saved:
		return false // not filed yet: the next pass saves again (a save of the same content is idempotent)
	}
	payload, err := json.Marshal(nodeSendPayload{DraftID: job.DraftID, To: nonNilStrings(job.To), Subject: job.Subject,
		DraftDigest: saved.Digest, DraftRevision: saved.Revision})
	if err != nil {
		return false
	}
	variant, err := wire.ScheduleJobVariant(job.JobID, scheduledSendJobKind, job.DueAt, payload)
	if err != nil {
		s.notHandedOff(ctx, account, job, "")
		return false
	}
	switch mutate(ctx, session, logical, sendLaterHandOffKeyPrefix+job.JobID, variant) {
	case mutationAccepted:
		return s.handedOff(ctx, account, job.JobID)
	case mutationRefused:
		s.notHandedOff(ctx, account, job, "")
	case mutationKeyBound, mutationUncertain:
		state, ok := nodeJobState(ctx, session, logical, scheduledSendJobKind, job.JobID)
		switch {
		case !ok, state == "":
			// Try again on the next pass.
		case state == wire.JobScheduled, state == "running", state == "done":
			return s.handedOff(ctx, account, job.JobID)
		default:
			// The Node holds the job ID for a job it cancelled or failed: it will never send this one.
			s.notHandedOff(ctx, account, job, "")
		}
	case mutationNotSent:
	}
	return false
}

func (s *Switcher) handOffFollowUp(ctx context.Context, account, nodeID string, logical identity.LogicalMailboxID, session nodeclient.Session, job DeviceJob) {
	payload, err := json.Marshal(nodeFollowUpPayload{FollowUpID: job.JobID, DraftID: job.DraftID, Alerts: job.Alerts,
		To: job.To, Subject: job.Subject})
	if err != nil {
		return
	}
	variant, err := wire.ScheduleJobVariant(job.JobID, followUpJobKind, job.DueAt, payload)
	if err != nil {
		s.keepDeviceJob(ctx, nodeID, account, job.JobID)
		return
	}
	switch mutate(ctx, session, logical, followUpHandOffKeyPrefix+job.JobID, variant) {
	case mutationAccepted:
		s.handedOff(ctx, account, job.JobID)
	case mutationRefused:
		s.keepDeviceJob(ctx, nodeID, account, job.JobID)
	case mutationKeyBound, mutationUncertain:
		state, ok := nodeJobState(ctx, session, logical, followUpJobKind, job.JobID)
		switch {
		case !ok, state == "":
		case state == wire.JobScheduled, state == "running", state == "done":
			s.handedOff(ctx, account, job.JobID)
		default:
			s.keepDeviceJob(ctx, nodeID, account, job.JobID)
		}
	case mutationNotSent:
	}
}

func (s *Switcher) handedOff(ctx context.Context, account, jobID string) bool {
	if err := s.cfg.DeviceJobs.HandedOff(ctx, account, jobID); err != nil {
		s.logf("device job hand-off %s: %v", account, err)
		return false
	}
	return true
}

func (s *Switcher) notHandedOff(ctx context.Context, account string, job DeviceJob, message string) {
	s.logf("send later hand-off %s: the Node won't take the job; it is not sent and its draft is kept", account)
	if err := s.cfg.DeviceJobs.NotHandedOff(ctx, account, job.JobID, message); err != nil {
		s.logf("device job hand-off %s: %v", account, err)
	}
}

// keepDeviceJob stops the hand-offs of a follow-up the Node won't take (it stays here), per Node as the snoozes'.
func (s *Switcher) keepDeviceJob(ctx context.Context, nodeID, account, jobID string) {
	s.logf("follow-up hand-off %s: the Node won't take job; it stays here", account)
	kept := s.keptJobs(ctx)
	kept[keptEntry(nodeID, account, jobID)] = true
	s.saveKept(ctx, kept)
}

func (s *Switcher) unkeptDeviceJobs(ctx context.Context, nodeID, account string, pending []DeviceJob) []DeviceJob {
	kept := s.keptJobs(ctx)
	if len(kept) == 0 {
		return pending
	}
	var out []DeviceJob
	for _, job := range pending {
		if !kept[keptEntry(nodeID, account, job.JobID)] {
			out = append(out, job)
		}
	}
	return out
}

// pendingDeviceJobs is account's pending device jobs for a pass's retry (nil without the port; ok false when they
// couldn't be read).
func (s *Switcher) pendingDeviceJobs(ctx context.Context, account string) ([]DeviceJob, bool) {
	if s.cfg.DeviceJobs == nil {
		return nil, true
	}
	pending, err := s.cfg.DeviceJobs.Pending(ctx, account)
	return pending, err == nil
}

// pullBackDeviceJobs brings source's Node Send Laters and follow-ups back to this device before it leaves the Node;
// session is signing at the mailbox's epoch.
func (s *Switcher) pullBackDeviceJobs(ctx context.Context, source store.MailSource, logical identity.LogicalMailboxID, session nodeclient.Session) {
	if s.cfg.DeviceJobs == nil {
		return
	}
	now := s.now()
	for _, kind := range []string{scheduledSendJobKind, followUpJobKind} {
		jobs, err := nodeJobsOf(ctx, session, logical, kind)
		if err != nil {
			continue
		}
		for _, job := range jobs {
			if job.State != wire.JobScheduled || !wire.ValidJobID(job.ID) || !job.DueAt.After(now) {
				continue // running, finished, or due now: the Node finishes it
			}
			adopted, ok := adoptedOf(kind, job, source.Generation+1)
			if !ok {
				continue
			}
			if err := s.cfg.DeviceJobs.Adopt(ctx, source.AccountID, adopted); err != nil {
				continue // this device can't take it (its draft isn't here): it stays on the Node
			}
			prefix := sendLaterPullBackKeyPrefix
			if kind == followUpJobKind {
				prefix = followUpPullBackKeyPrefix
			}
			variant, err := wire.CancelScheduledJobVariant(job.ID)
			if err == nil && cancelledOn(ctx, session, logical, kind, job.ID, mutate(ctx, session, logical, prefix+job.ID, variant)) {
				continue
			}
			// It stays on the Node: no second copy here.
			if err := s.cfg.DeviceJobs.Remove(ctx, source.AccountID, adopted.JobID); err != nil {
				s.logf("device job pull-back %s: %v", source.AccountID, err)
			}
		}
	}
}

// adoptedOf is the local job a Node job becomes (ok false: one that stays on the Node).
func adoptedOf(kind string, job wire.ScheduledJob, generation int64) (AdoptedDeviceJob, bool) {
	adopted := AdoptedDeviceJob{JobID: pulledBackDeviceJobID(job.ID), DueAt: job.DueAt}
	switch kind {
	case scheduledSendJobKind:
		var p nodeSendPayload
		if json.Unmarshal(job.Payload, &p) != nil || p.DraftID == "" || p.UndoSend {
			return AdoptedDeviceJob{}, false
		}
		adopted.Kind, adopted.DraftID, adopted.ExpectedSourceGeneration = DirectSendLater, p.DraftID, generation
		adopted.To, adopted.Subject = p.To, p.Subject
	case followUpJobKind:
		var p nodeFollowUpPayload
		if json.Unmarshal(job.Payload, &p) != nil || p.DraftID == "" || p.Due {
			return AdoptedDeviceJob{}, false
		}
		adopted.Kind, adopted.DraftID, adopted.To, adopted.Subject, adopted.Alerts = DirectFollowUp, p.DraftID, p.To, p.Subject, p.Alerts
	default:
		return AdoptedDeviceJob{}, false
	}
	return adopted, true
}

// cancelledOn is cancelled's settlement over the Node's jobs of kind. When the jobs can't be read a follow-up counts
// as cancelled (two alerts are better than none, as a snooze's return), but a Send Later doesn't: a message sent
// twice is worse than one the Node still sends.
func cancelledOn(ctx context.Context, session nodeclient.Session, logical identity.LogicalMailboxID, kind, jobID string, outcome mutationOutcome) bool {
	switch outcome {
	case mutationAccepted:
		return true
	case mutationKeyBound, mutationUncertain:
		state, ok := nodeJobState(ctx, session, logical, kind, jobID)
		if !ok {
			return kind == followUpJobKind
		}
		return state != wire.JobScheduled && state != "running"
	}
	return false
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// SendLaterHold is what this device knows of a Send Later's copy on the account's Node: the runner asks it when the
// source fence stopped the local send (the account joined a Node), so a job the hand-off already gave the Node (a
// scheduled_send under its ID, which sends it once) is handed over, not reported failed. An account that isn't
// Node-backed holds nothing; a Node that can't be asked is unknown.
func (s *Switcher) SendLaterHold(ctx context.Context, account, jobID string) schedule.NodeHold {
	sources, err := s.sources(ctx)
	if err != nil {
		return schedule.NodeHoldUnknown
	}
	source, ok := sources[account]
	if !ok || source.Kind != "node_backed" || source.LogicalMailboxID == nil {
		return schedule.NodeHoldAbsent
	}
	logical, err := identity.ParseLogicalMailboxID(*source.LogicalMailboxID)
	if err != nil {
		return schedule.NodeHoldAbsent
	}
	// The side serving the account's Node asks it (#76: one side per live membership); with none (its membership's
	// client stopped) the Node can't be asked.
	if source.NodeID == nil {
		return schedule.NodeHoldUnknown
	}
	side, ok := s.sideFor(*source.NodeID)
	if !ok || side.Sessions == nil {
		return schedule.NodeHoldUnknown
	}
	_, session, err := side.Sessions.Session(ctx, account)
	if err != nil {
		return schedule.NodeHoldUnknown
	}
	state, readable := nodeJobState(ctx, session, logical, scheduledSendJobKind, jobID)
	switch {
	case !readable:
		return schedule.NodeHoldUnknown
	case state == wire.JobScheduled, state == "running", state == "done":
		return schedule.NodeHoldHeld
	}
	return schedule.NodeHoldAbsent
}
