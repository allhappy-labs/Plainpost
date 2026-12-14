package switcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Snoozes across a switch (decision 19; owner 2026-11-11). The Node has no snooze route: a snooze or Remind Me is
// a snooze_return schedule_job mutation and /v1/scheduled-jobs/read reads them back.
//
//   - Joining a Node (handOff): each pending local directSnooze/directRemind job is scheduled on the Node under its
//     own job ID (idempotency key snooze-handoff.<jobID>) once the Node lists snooze.v1, then the local job and its
//     notification go. A Node that refuses it, or lacks the capability, has the message come back to the Inbox at
//     the switch with its reminder fired locally now, so nothing is dropped silently. A Node that can't be reached
//     (or whose answer was lost) leaves the local job in place: every pass hands a joined account's local jobs over
//     again (the other device's local snoozes go the same way when it runs the switch). A retry whose key is bound
//     (or whose answer was lost) is settled by the Node's list: scheduled, running or done, the local job goes; a
//     job the Node cancelled or failed can't be taken again under its ID, so the local job stays and returns here
//     on time, and its hand-offs stop (core_store_meta keptKey, per Node, account and job; pruned once the job is
//     no longer pending here); not listed, it is tried again.
//   - Leaving a Node (pullBack, before the release's source write): each scheduled Node snooze_return job is
//     adopted as a local job under pulledBackID(the Node's job ID) (idempotent), then cancelled on the Node (key
//     snooze-pullback.<jobID>). A cancel the Node refused or that never reached it undoes the adoption, so the job
//     stays on the Node and returns at its due time as today; one whose answer was lost is settled by reading the
//     jobs again. A job already due is cancelled first and then returned locally now. A Node that won't list the
//     jobs keeps them all.

const (
	handOffKeyPrefix  = "snooze-handoff."
	pullBackKeyPrefix = "snooze-pullback."
)

func encodeLogicalID(logical identity.LogicalMailboxID) string {
	return identity.EncodeLogicalMailboxID(logical)
}

// mutationOutcome is how one signed scheduled-job mutation ended.
type mutationOutcome uint8

const (
	// mutationAccepted: the Node recorded or applied it.
	mutationAccepted mutationOutcome = iota
	// mutationRefused: the Node answered and won't take it (rejected, or a 4xx other than a key conflict).
	mutationRefused
	// mutationKeyBound: the key is already bound to other bytes (409): an earlier attempt reached the Node.
	mutationKeyBound
	// mutationNotSent: nothing reached the Node, or it answered unavailable or conflicted: try again later.
	mutationNotSent
	// mutationUncertain: it was sent and the answer lost.
	mutationUncertain
)

func mutate(ctx context.Context, session nodeclient.Session, logical identity.LogicalMailboxID, key string, variant []byte) mutationOutcome {
	signed, err := session.SignMutation(ctx, logical, key, variant, activity.OperationActor{})
	if err != nil {
		return mutationNotSent
	}
	response, err := session.Send(ctx, nodeclient.Request{Method: http.MethodPost, Path: "/v1/mutations", Body: wire.MutationRequestBody(signed)})
	if err != nil {
		if errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) || errors.Is(err, nodeclient.ErrApplicationResultUncertain) {
			return mutationUncertain
		}
		return mutationNotSent
	}
	if response.Status < 200 || response.Status > 299 {
		switch status := response.Status; {
		case status == http.StatusConflict:
			return mutationKeyBound
		case status >= 400 && status < 500 && status != http.StatusUnauthorized && status != http.StatusForbidden &&
			status != http.StatusTooManyRequests:
			return mutationRefused
		}
		return mutationNotSent
	}
	answer := wire.ClassifyMutationResponse(response)
	switch state := answer.Result.State; {
	case answer.Kind != wire.AnswerResult, state == "delivery_uncertain":
		return mutationUncertain
	case state == "applied", state == "recorded", state == "pending":
		return mutationAccepted
	case state == "conflicted":
		return mutationNotSent
	}
	return mutationRefused
}

// nodeSnoozes reads the mailbox's snooze_return jobs.
func nodeSnoozes(ctx context.Context, session nodeclient.Session, logical identity.LogicalMailboxID) ([]wire.ScheduledJob, error) {
	body, err := wire.EncodeScheduledJobsRead(logical, wire.SnoozeReturnJobKind)
	if err != nil {
		return nil, err
	}
	raw, err := get(ctx, session, http.MethodPost, "/v1/scheduled-jobs/read", body)
	if err != nil {
		return nil, err
	}
	return wire.DecodeScheduledJobs(raw)
}

// jobState is jobID's state on the Node ("" when it doesn't list it; ok false when the jobs couldn't be read).
func jobState(ctx context.Context, session nodeclient.Session, logical identity.LogicalMailboxID, jobID string) (state string, ok bool) {
	jobs, err := nodeSnoozes(ctx, session, logical)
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

// scheduled answers whether the Node will still return jobID: scheduled, or running now (ok false when the jobs
// couldn't be read).
func scheduled(ctx context.Context, session nodeclient.Session, logical identity.LogicalMailboxID, jobID string) (held, ok bool) {
	jobs, err := nodeSnoozes(ctx, session, logical)
	if err != nil {
		return false, false
	}
	for _, job := range jobs {
		if job.ID == jobID && (job.State == wire.JobScheduled || job.State == "running") {
			return true, true
		}
	}
	return false, true
}

// pulledBackID is the local job ID a pulled-back Node job gets. The Node keeps a job ID for good (a cancelled
// job's ID can't be scheduled again) and the hand-off key is per job ID, so a snooze pulled back under its Node ID
// could never be handed to the Node again on a later join. A fresh ID derived from the Node's keeps the adoption
// idempotent across retries, and each join→leave cycle derives the next one.
func pulledBackID(nodeJobID string) string {
	sum := sha256.Sum256([]byte("plainpost.snooze-pullback.v1\x00" + nodeJobID))
	return "pb-" + hex.EncodeToString(sum[:16])
}

// snoozeCapable answers whether the Node lists snooze.v1 (ok false when it couldn't be read; a 404 is a Node
// without the feature list, so without the capability).
func snoozeCapable(ctx context.Context, session nodeclient.Session) (capable, ok bool) {
	raw, err := get(ctx, session, http.MethodGet, "/v1/capabilities", nil)
	if err != nil {
		var problem *wire.ResponseError
		if errors.As(err, &problem) && problem.Status == http.StatusNotFound {
			return false, true
		}
		return false, false
	}
	capabilities, err := mailmode.ReadNodeCapabilitiesV1(raw)
	if err != nil {
		return false, false
	}
	return slices.Contains(capabilities.Features, wire.SnoozeCapability), true
}

// handOff hands account's pending local snoozes, Send Laters and follow-ups (device_jobs.go) to its Node's mailbox
// logical, signing at epoch.
func (s *Switcher) handOff(ctx context.Context, side Side, account string, copy wire.MailAccount, nodeID string) {
	s.handOffSnoozes(ctx, side, account, copy, nodeID)
	s.handOffDeviceJobs(ctx, side, account, copy, nodeID)
}

func (s *Switcher) handOffSnoozes(ctx context.Context, side Side, account string, copy wire.MailAccount, nodeID string) {
	sessions := side.Sessions
	if s.cfg.Snoozes == nil || sessions == nil {
		return
	}
	local, err := s.cfg.Snoozes.Pending(ctx, account)
	if err != nil {
		return
	}
	if local = s.unkept(ctx, nodeID, account, local); len(local) == 0 {
		return
	}
	_, session, err := sessions.Session(ctx, account)
	if err != nil {
		s.logf("snooze hand-off %s: %s", account, Code(err))
		return
	}
	if epoch := copy.AuthorityEpoch(); epoch > 0 {
		session.SetAuthorityEpoch(copy.Logical, epoch)
	}
	capable, ok := snoozeCapable(ctx, session)
	if !ok {
		return
	}
	now := s.now()
	for _, job := range local {
		if !capable || !wire.ValidJobID(job.JobID) || !job.DueAt.After(now) {
			s.returnNow(ctx, account, job)
			continue
		}
		variant, err := wire.ScheduleJobVariant(job.JobID, wire.SnoozeReturnJobKind, job.DueAt, job.Payload)
		if err != nil {
			s.returnNow(ctx, account, job)
			continue
		}
		switch mutate(ctx, session, copy.Logical, handOffKeyPrefix+job.JobID, variant) {
		case mutationAccepted:
			s.removeLocal(ctx, account, job.JobID)
		case mutationRefused:
			s.returnNow(ctx, account, job)
		case mutationKeyBound, mutationUncertain:
			// An earlier attempt reached the Node: its list settles it.
			state, ok := jobState(ctx, session, copy.Logical, job.JobID)
			switch {
			case !ok, state == "":
				// Unreadable, or not listed yet: try again on the next pass.
			case state == wire.JobScheduled, state == "running", state == "done":
				// The Node returns it (or already has): no second return here.
				s.removeLocal(ctx, account, job.JobID)
			default:
				// cancelled or failed: the Node holds the job ID for good and won't return it, so it can never take
				// this job. The local job stays and returns here on time; hand-offs of it stop.
				s.keepLocal(ctx, nodeID, account, job.JobID)
			}
		case mutationNotSent:
			// Kept; the next pass tries again.
		}
	}
}

// keptKey is the core_store_meta key of the local jobs a Node can't take (their job ID is bound on it to a job it
// cancelled or failed): "<node>/<account>/<jobID>" entries, so another Node still gets them.
const keptKey = "client.snooze-handoff-kept.v1"

func keptEntry(nodeID, account, jobID string) string { return nodeID + "/" + account + "/" + jobID }

func (s *Switcher) keptJobs(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	raw, ok, err := s.cfg.Store.ClientMetaValue(ctx, keptKey)
	if err != nil || !ok || raw == "" {
		return out
	}
	var list []string
	if json.Unmarshal([]byte(raw), &list) == nil {
		for _, entry := range list {
			out[entry] = true
		}
	}
	return out
}

func (s *Switcher) saveKept(ctx context.Context, kept map[string]bool) {
	list := make([]string, 0, len(kept))
	for entry := range kept {
		list = append(list, entry)
	}
	sort.Strings(list)
	raw := ""
	if len(list) > 0 {
		encoded, _ := json.Marshal(list)
		raw = string(encoded)
	}
	if err := s.cfg.Store.SetClientMetaValue(ctx, keptKey, raw); err != nil {
		s.logf("snooze hand-off: kept: %v", err)
	}
}

func (s *Switcher) keepLocal(ctx context.Context, nodeID, account, jobID string) {
	s.logf("snooze hand-off %s: the Node won't take job; it returns here", account)
	kept := s.keptJobs(ctx)
	kept[keptEntry(nodeID, account, jobID)] = true
	s.saveKept(ctx, kept)
}

// unkept is local without the jobs the Node can't take.
func (s *Switcher) unkept(ctx context.Context, nodeID, account string, local []LocalSnooze) []LocalSnooze {
	kept := s.keptJobs(ctx)
	if len(kept) == 0 {
		return local
	}
	var out []LocalSnooze
	for _, job := range local {
		if !kept[keptEntry(nodeID, account, job.JobID)] {
			out = append(out, job)
		}
	}
	return out
}

// pruneKept forgets the kept entries whose job is no longer pending here on that Node (it returned, or the
// account left the Node).
func (s *Switcher) pruneKept(ctx context.Context, live map[string]bool) {
	kept := s.keptJobs(ctx)
	changed := false
	for entry := range kept {
		if !live[entry] {
			delete(kept, entry)
			changed = true
		}
	}
	if changed {
		s.saveKept(ctx, kept)
	}
}

func (s *Switcher) returnNow(ctx context.Context, account string, job LocalSnooze) {
	if err := s.cfg.Snoozes.ReturnNow(ctx, account, job); err != nil {
		s.logf("snooze return %s: %v", account, err)
	}
}

func (s *Switcher) removeLocal(ctx context.Context, account, jobID string) {
	if err := s.cfg.Snoozes.Remove(ctx, account, jobID); err != nil {
		s.logf("snooze remove %s: %v", account, err)
	}
}

// retryHandOffs hands over the local snoozes and device jobs still held by accounts on their Node (a hand-off that
// couldn't reach the Node, or the other device's snoozes), each through the side serving the account's Node.
func (s *Switcher) retryHandOffs(ctx context.Context) {
	if (s.cfg.Snoozes == nil && s.cfg.DeviceJobs == nil) || s.Sides() == 0 {
		return
	}
	sources, err := s.cfg.Store.MailSources(ctx)
	if err != nil {
		return
	}
	type sideCatalog struct {
		nodeID   string
		accounts []wire.MailAccount
		err      error
	}
	catalogs := map[string]*sideCatalog{}
	live := map[string]bool{}
	complete := true
	defer func() {
		if complete {
			s.pruneKept(ctx, live)
		}
	}()
	for _, source := range sources {
		if source.Kind != "node_backed" || source.Mode == nil || *source.Mode != "node" || source.LogicalMailboxID == nil {
			continue
		}
		var local []LocalSnooze
		if s.cfg.Snoozes != nil {
			var err error
			if local, err = s.cfg.Snoozes.Pending(ctx, source.AccountID); err != nil {
				complete = false
				continue
			}
		}
		devices, ok := s.pendingDeviceJobs(ctx, source.AccountID)
		if !ok {
			complete = false
			continue
		}
		if source.NodeID != nil {
			for _, job := range local {
				live[keptEntry(*source.NodeID, source.AccountID, job.JobID)] = true
			}
			for _, job := range devices {
				live[keptEntry(*source.NodeID, source.AccountID, job.JobID)] = true
			}
		}
		if len(local) == 0 && len(devices) == 0 {
			continue
		}
		if source.NodeID == nil {
			continue
		}
		side, ok := s.sideFor(*source.NodeID)
		if !ok {
			continue
		}
		loaded := catalogs[side.Key]
		if loaded == nil {
			loaded = &sideCatalog{}
			loaded.nodeID, _, loaded.accounts, loaded.err = s.catalogSession(ctx, side)
			catalogs[side.Key] = loaded
		}
		if loaded.err != nil {
			// This Node's accounts' jobs weren't handed over: keep every kept entry.
			complete = false
			continue
		}
		if *source.NodeID != loaded.nodeID {
			continue
		}
		for _, copy := range loaded.accounts {
			if encodeLogicalID(copy.Logical) == *source.LogicalMailboxID {
				s.handOff(ctx, side, source.AccountID, copy, loaded.nodeID)
			}
		}
	}
}

// localKind is the local job kind for a Node snooze_return payload: a standard snooze is a snooze, a reply-aware
// one (if_no_reply, regardless) a Remind Me. An unreadable payload reads as a snooze.
func localKind(payload []byte) SnoozeKind {
	decoded, err := snooze.DecodeReturnPayload(payload)
	if err == nil && decoded.Mode != snooze.SnoozeModeStandard {
		return DirectRemind
	}
	return DirectSnooze
}

// pullBack brings source's Node snoozes, Send Laters and follow-ups (device_jobs.go) back to this device before it
// leaves the Node.
//
// The side serving the account's Node pulls them back; with none (its membership's client stopped) nothing is
// pulled back and the Node keeps them.
func (s *Switcher) pullBack(ctx context.Context, source store.MailSource) {
	if (s.cfg.Snoozes == nil && s.cfg.DeviceJobs == nil) || source.LogicalMailboxID == nil || source.NodeID == nil {
		return
	}
	side, ok := s.sideFor(*source.NodeID)
	if !ok {
		return
	}
	sessions := side.Sessions
	logical, err := identity.ParseLogicalMailboxID(*source.LogicalMailboxID)
	if err != nil {
		return
	}
	_, session, err := sessions.Session(ctx, source.AccountID)
	if err != nil {
		return
	}
	// The cancels are signed at the mailbox's authority epoch, which the catalog carries.
	listed, err := catalog(ctx, session)
	if err != nil {
		return
	}
	for _, copy := range listed.Accounts {
		if copy.Logical == logical && copy.AuthorityEpoch() > 0 {
			session.SetAuthorityEpoch(logical, copy.AuthorityEpoch())
		}
	}
	s.pullBackDeviceJobs(ctx, source, logical, session)
	if s.cfg.Snoozes == nil {
		return
	}
	jobs, err := nodeSnoozes(ctx, session, logical)
	if err != nil {
		return
	}
	now := s.now()
	for _, job := range jobs {
		if job.State != wire.JobScheduled || !wire.ValidJobID(job.ID) {
			continue
		}
		local := LocalSnooze{JobID: pulledBackID(job.ID), Kind: localKind(job.Payload), DueAt: job.DueAt, Payload: job.Payload}
		variant, err := wire.CancelScheduledJobVariant(job.ID)
		if err != nil {
			continue
		}
		key := pullBackKeyPrefix + job.ID
		if !job.DueAt.After(now) {
			// Due already: it returns here now, once the Node won't return it too.
			if cancelled(ctx, session, logical, job.ID, mutate(ctx, session, logical, key, variant)) {
				s.returnNow(ctx, source.AccountID, local)
			}
			continue
		}
		if err := s.cfg.Snoozes.Adopt(ctx, source.AccountID, local); err != nil {
			s.logf("snooze pull-back %s: %v", source.AccountID, err)
			continue
		}
		if !cancelled(ctx, session, logical, job.ID, mutate(ctx, session, logical, key, variant)) {
			// It stays on the Node: no second copy here.
			s.removeLocal(ctx, source.AccountID, local.JobID)
		}
	}
}

// cancelled settles a cancel's outcome: true when the Node no longer holds the job scheduled. A lost answer or a
// key already bound is settled by reading the jobs again; if they can't be read, the job counts as cancelled
// (a duplicate return is better than a lost one).
func cancelled(ctx context.Context, session nodeclient.Session, logical identity.LogicalMailboxID, jobID string, outcome mutationOutcome) bool {
	switch outcome {
	case mutationAccepted:
		return true
	case mutationKeyBound, mutationUncertain:
		held, ok := scheduled(ctx, session, logical, jobID)
		return !ok || !held
	}
	return false
}
