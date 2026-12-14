package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/policy/features"
	"github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Routed scheduling (core-account-registry design §3 and §3.1, CR-7; issue #30): the router decides which mode runs
// a snooze, a Remind Me, a Send Later or a follow-up, so no shell branches on the account's mode. One routing table,
// ScheduleRoute, over core/policy/features' answer for the same inputs that FeatureAvailability reads:
//
//	account                         snooze, remind         sendLater, followUp
//	Direct, kind in deviceJobs      device job             device job (directSendLater, directFollowUp)
//	Direct, kind not in deviceJobs  device job             needsSync (nothing written)
//	Node-backed, node mode          Node schedule_job      Node schedule_job (scheduled_send, follow_up)
//	  … Node lacks the feature      nodeLacksFeature       nodeLacksFeature
//	  … no reachable client         nodeUnreachable        nodeUnreachable
//	Node-backed, fallback           nodeUnreachable        nodeUnreachable
//
// Snooze and Remind Me are directSnooze and directRemind jobs on every platform (phase 6 decision 19); a Node's
// capabilities not read yet (connecting) don't stop a Node schedule, the Node answers it. A device job goes to the
// DeviceScheduler port (the writer's job runner), fenced by the account's current source generation. A Node job is
// built here from the target (the Node's payload bytes, wire's builders) and goes through the same signed path as
// the app's own scheduler operations (submitJobOperation: the lane's 120 s window re-sends the bytes signed first),
// under an idempotency key derived from the operation (wire.ScheduledJobKey): a retry after a lost answer is the same
// request, so the Node replays its first result.

// ScheduleKind is what a scheduled mail job does (core-api-v1 mailScheduleKind).
type ScheduleKind string

const (
	ScheduleSnooze    ScheduleKind = "snooze"
	ScheduleRemind    ScheduleKind = "remind"
	ScheduleSendLater ScheduleKind = "sendLater"
	ScheduleFollowUp  ScheduleKind = "followUp"
)

func (k ScheduleKind) feature() features.Feature { return features.Feature(k) }

// nodeJobKind is the Node's job kind for k.
func (k ScheduleKind) nodeJobKind() string {
	switch k {
	case ScheduleSendLater:
		return wire.ScheduledSendJobKind
	case ScheduleFollowUp:
		return wire.FollowUpJobKind
	}
	return wire.SnoozeReturnJobKind
}

// deviceJobKind is the device job kind for k.
func (k ScheduleKind) deviceJobKind() string {
	switch k {
	case ScheduleSnooze:
		return sqlite.JobKindDirectSnooze
	case ScheduleRemind:
		return sqlite.JobKindDirectRemind
	case ScheduleSendLater:
		return sqlite.JobKindDirectSendLater
	case ScheduleFollowUp:
		return sqlite.JobKindDirectFollowUp
	}
	return ""
}

// ScheduleOutcome is what a routed scheduling call answers (core-api-v1 mailScheduleOutcome).
type ScheduleOutcome string

const (
	ScheduleApplied             ScheduleOutcome = "applied"
	ScheduleNeedsSync           ScheduleOutcome = "needsSync"
	ScheduleNodeUnreachable     ScheduleOutcome = "nodeUnreachable"
	ScheduleNodeLacksFeature    ScheduleOutcome = "nodeLacksFeature"
	ScheduleRejected            ScheduleOutcome = "rejected"
	ScheduleRefused             ScheduleOutcome = "refused"
	ScheduleSendingLimitReached ScheduleOutcome = "sendingLimitReached"
	ScheduleHostedPaused        ScheduleOutcome = "hostedPaused"
	ScheduleHostedSuspended     ScheduleOutcome = "hostedSuspended"
)

// ScheduleRouteKind is where a job is.
type ScheduleRouteKind string

const (
	ScheduleOnDevice ScheduleRouteKind = "device"
	ScheduleOnNode   ScheduleRouteKind = "node"
)

// SnoozeTarget is a snooze's or Remind Me's conversation (the snooze_return payload's fields).
type SnoozeTarget struct {
	MessageID, Subject, Sender string
	// Mode is standard (or "") for a snooze, if_no_reply or regardless for a Remind Me.
	Mode            string
	ConversationKey *string
	// OwnAddresses are the account's own addresses (a reply from one wakes nothing); device jobs only.
	OwnAddresses []string
	// Manual is the Node payload's Unsnooze mark (UpdateScheduledMail only: due now, no push); ScheduleMail refuses
	// it, a device job doesn't read it. Read back from a Node job's payload.
	Manual bool
}

// SendTarget is a Send Later's draft.
type SendTarget struct {
	DraftID string
	// To, Subject, UndoSend and the pin (DraftDigest with DraftRevision) are the Node payload's.
	To                         []string
	Subject                    string
	UndoSend                   bool
	DraftDigest, DraftRevision string
	// ExpectedHash ("": the stored draft's) and SentMailbox are a device job's.
	ExpectedHash, SentMailbox string
}

// FollowUpTarget is a follow-up's draft and display.
type FollowUpTarget struct {
	DraftID string
	// FollowUpID ("": the job ID) and Sent are the Node payload's; From and OwnAddresses a device job's.
	FollowUpID   string
	Alerts, Sent bool
	To           []string
	Subject      string
	From         string
	OwnAddresses []string
	// Due is read back from a Node job's payload (the Node parked it at its time); a request's is ignored.
	Due bool
}

// ScheduleTarget is what a job acts on: exactly the member of its kind is set.
type ScheduleTarget struct {
	Snooze   *SnoozeTarget
	Send     *SendTarget
	FollowUp *FollowUpTarget
}

// ScheduleRequest is ScheduleMail's.
type ScheduleRequest struct {
	Account string
	Kind    ScheduleKind
	JobID   string
	DueAt   time.Time
	Target  ScheduleTarget
}

// ScheduleUpdate is UpdateScheduledMail's: a new due time, a new target, or both.
type ScheduleUpdate struct {
	Account string
	Kind    ScheduleKind
	JobID   string
	DueAt   *time.Time
	Target  *ScheduleTarget
}

// ScheduleAnswer is a routed scheduling call's answer.
type ScheduleAnswer struct {
	Outcome ScheduleOutcome
	// Route is "" when nothing was routed (needsSync, a fallback's nodeUnreachable).
	Route ScheduleRouteKind
	// Job is a device job's (nil for a cancel); Created is set by ScheduleMail only: a new job, or false for a
	// replay of the same schedule.
	Job     *sqlite.Job
	Created *bool
	// IdempotencyKey is a Node operation's.
	IdempotencyKey string
	// Message is a refusal's copy.
	Message string
}

// ScheduledJob is one job of a ScheduledMail read.
type ScheduledJob struct {
	JobID         string
	Kind          ScheduleKind
	Route         ScheduleRouteKind
	DueAt         time.Time
	State         string
	LateBySeconds *int64
	LastError     string
	Target        ScheduleTarget
}

// DeviceSchedule is a device job the router asks the DeviceScheduler for.
type DeviceSchedule struct {
	JobID, Account string
	// Kind is the core_jobs kind (directSnooze, directRemind, directSendLater, directFollowUp).
	Kind  string
	DueAt time.Time
	// Generation is the account's source generation the job is fenced on (nil: the account has no source row yet,
	// so nothing to fence on).
	Generation *int64
	Snooze     *SnoozeTarget
	UndoSend   *sqlite.UndoSendPayload
	FollowUp   *sqlite.FollowUpPayload
}

// DeviceScheduler is the router's port to this device's job runner (core/engine/jobs, through core/ffi). Its
// refusals are *Refusal (the copy) and ErrNeedsSync; other errors pass through to the caller.
type DeviceScheduler interface {
	Schedule(ctx context.Context, job DeviceSchedule) (sqlite.Job, bool, error)
	Reschedule(ctx context.Context, account, jobID string, due time.Time) (job sqlite.Job, changed bool, err error)
	Cancel(ctx context.Context, account, jobID string) (cancelled bool, state string, err error)
	// Jobs are account's jobs of kind that haven't ended.
	Jobs(ctx context.Context, account, kind string) ([]sqlite.Job, error)
}

// Refusal is a schedule the policy refuses; Message is the user's copy.
type Refusal struct{ Message string }

func (r *Refusal) Error() string { return r.Message }

// The routed scheduling's errors.
var (
	// ErrNeedsSync: the device scheduler doesn't keep the kind (the platform didn't declare it).
	ErrNeedsSync = errors.New("router: this device doesn't keep that kind of job; it needs Plainpost Sync")
	// ErrInvalidSchedule: the request misses what its kind needs (the target's member, a Node job ID).
	ErrInvalidSchedule = errors.New("router: the schedule misses what its kind needs")
	// ErrNoDeviceScheduler: the writer has no job runner (its store isn't open).
	ErrNoDeviceScheduler = errors.New("router: no device job runner")
)

// ScheduledJobWindowed is a Node client that hands out its lane's scheduled-job retry window (the production lane
// session does); a client without one uses a window the router keeps per Node.
type ScheduledJobWindowed interface {
	ScheduledJobWindow() JobWindow
}

// ScheduleDecision is the routing table's answer for one account and kind.
type ScheduleDecision struct {
	// Route is where the job goes; "" when Outcome answers instead.
	Route ScheduleRouteKind
	// Outcome is needsSync, nodeUnreachable (fallback) or nodeLacksFeature when nothing is routed.
	Outcome ScheduleOutcome
}

// ScheduleRoute is the routing table: features.Resolve over the account's source, its Node's read capabilities
// (nil: not read) and the platform's deviceJobs, read as a route. An unread capability list (connecting) still goes
// to the Node.
func ScheduleRoute(kind ScheduleKind, source sqlite.AccountMailSource, nodeFeatures []string, deviceJobs []string) ScheduleDecision {
	answer := features.Resolve(kind.feature(), featureInputs(source, nodeFeatures, deviceJobs))
	switch {
	case answer.State == features.AvailableOnDevice:
		return ScheduleDecision{Route: ScheduleOnDevice}
	case answer.Reason == features.ReasonNodeLacksFeature:
		return ScheduleDecision{Outcome: ScheduleNodeLacksFeature}
	case source.IsNodeBacked() && !source.IsNodeMode():
		// Fallback (unavailable, or connecting with no capability read yet): the Node can't take it now, and a
		// Node account's job never falls back to the device.
		return ScheduleDecision{Outcome: ScheduleNodeUnreachable}
	case answer.State == features.Available, answer.Reason == features.ReasonConnecting:
		return ScheduleDecision{Route: ScheduleOnNode}
	}
	// A Direct account's time feature the platform keeps no job for (needsSync or accountNotOnSync: either way the
	// feature needs Plainpost Sync for this account).
	return ScheduleDecision{Outcome: ScheduleNeedsSync}
}

// featureInputs is features.Inputs for source (membership doesn't change a route: only the copy).
func featureInputs(source sqlite.AccountMailSource, nodeFeatures []string, deviceJobs []string) features.Inputs {
	return sqlite.FeatureInputsOf(source, nodeFeatures, deviceJobs)
}

// FeatureInputs is features.Inputs for account as the router reads it (FeatureAvailability's inputs): its source and
// its Node's last read capabilities; membership as given.
func FeatureInputs(ctx context.Context, store *sqlite.DB, account string, deviceJobs []string, membership features.Membership) features.Inputs {
	in, _ := store.FeatureInputs(ctx, account, deviceJobs, membership)
	return in
}

// scheduleState is the router's scheduling memory: its instance (the keys' process part), how often each operation
// was answered, and the fallback retry windows.
type scheduleState struct {
	instance string
	answered map[string]int
	windows  map[string]*session.JobWindow
}

func newScheduleState() scheduleState {
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	return scheduleState{instance: hex.EncodeToString(nonce[:]), answered: map[string]int{}, windows: map[string]*session.JobWindow{}}
}

// routed is an account's route with what the Node path needs.
type routed struct {
	decision ScheduleDecision
	source   sqlite.AccountMailSource
}

func (r *Router) route(ctx context.Context, account string, kind ScheduleKind) (routed, error) {
	source, err := r.cfg.Store.AccountMailSourceOf(ctx, account)
	if err != nil {
		return routed{}, err
	}
	var nodeFeatures []string
	if source.IsNodeBacked() && source.NodeID != nil {
		if listed, ok, err := r.cfg.Store.NodeFeatures(ctx, *source.NodeID); err == nil && ok {
			nodeFeatures = listed
		}
	}
	return routed{decision: ScheduleRoute(kind, source, nodeFeatures, r.cfg.DeviceJobs), source: source}, nil
}

// ScheduleMail schedules request on the device or the account's Node (ScheduleRoute).
func (r *Router) ScheduleMail(ctx context.Context, request ScheduleRequest) (ScheduleAnswer, error) {
	if err := checkTarget(request.Kind, request.Target); err != nil || request.JobID == "" {
		return ScheduleAnswer{}, ErrInvalidSchedule
	}
	if request.Target.Snooze != nil && request.Target.Snooze.Manual {
		// Unsnooze moves a job that exists (UpdateScheduledMail); a new job is never manual.
		return ScheduleAnswer{}, ErrInvalidSchedule
	}
	at, err := r.route(ctx, request.Account, request.Kind)
	if err != nil {
		return ScheduleAnswer{}, err
	}
	switch at.decision.Route {
	case ScheduleOnDevice:
		return r.scheduleOnDevice(ctx, request, at.source)
	case ScheduleOnNode:
		payload, err := nodePayload(request.Kind, request.JobID, request.Target)
		if err != nil {
			return ScheduleAnswer{}, err
		}
		variant, err := wire.ScheduleJobVariant(request.JobID, request.Kind.nodeJobKind(), request.DueAt, payload)
		if err != nil {
			return ScheduleAnswer{}, ErrInvalidSchedule
		}
		due := request.DueAt
		return r.onNode(ctx, at.source, request.Account, wire.ScheduleJob, request.JobID, request.Kind.nodeJobKind(), &due, payload, variant)
	}
	return ScheduleAnswer{Outcome: at.decision.Outcome}, nil
}

// UpdateScheduledMail changes a job's time or target (a device job: its time only).
func (r *Router) UpdateScheduledMail(ctx context.Context, update ScheduleUpdate) (ScheduleAnswer, error) {
	if update.JobID == "" || (update.DueAt == nil && update.Target == nil) {
		return ScheduleAnswer{}, ErrInvalidSchedule
	}
	if update.Target != nil {
		if err := checkTarget(update.Kind, *update.Target); err != nil {
			return ScheduleAnswer{}, err
		}
	}
	at, err := r.route(ctx, update.Account, update.Kind)
	if err != nil {
		return ScheduleAnswer{}, err
	}
	switch at.decision.Route {
	case ScheduleOnDevice:
		if update.Target != nil || update.DueAt == nil {
			// A device job's payload stays: cancel it and schedule again.
			return ScheduleAnswer{}, ErrInvalidSchedule
		}
		scheduler, err := r.scheduler()
		if err != nil {
			return ScheduleAnswer{}, err
		}
		job, changed, err := scheduler.Reschedule(ctx, update.Account, update.JobID, *update.DueAt)
		if answer, handled := deviceRefusal(err); handled {
			return answer, nil
		}
		if err != nil {
			return ScheduleAnswer{}, err
		}
		if !changed {
			return ScheduleAnswer{Outcome: ScheduleRejected, Route: ScheduleOnDevice, Job: &job}, nil
		}
		return ScheduleAnswer{Outcome: ScheduleApplied, Route: ScheduleOnDevice, Job: &job}, nil
	case ScheduleOnNode:
		var payload []byte
		if update.Target != nil {
			if payload, err = nodePayload(update.Kind, update.JobID, *update.Target); err != nil {
				return ScheduleAnswer{}, err
			}
		}
		variant, err := wire.UpdateScheduledJobVariant(update.JobID, update.DueAt, payload)
		if err != nil {
			return ScheduleAnswer{}, ErrInvalidSchedule
		}
		return r.onNode(ctx, at.source, update.Account, wire.UpdateScheduledJob, update.JobID, update.Kind.nodeJobKind(), update.DueAt, payload, variant)
	}
	return ScheduleAnswer{Outcome: at.decision.Outcome}, nil
}

// CancelScheduledMail cancels a job.
func (r *Router) CancelScheduledMail(ctx context.Context, account string, kind ScheduleKind, jobID string) (ScheduleAnswer, error) {
	if jobID == "" || kind.deviceJobKind() == "" {
		return ScheduleAnswer{}, ErrInvalidSchedule
	}
	at, err := r.route(ctx, account, kind)
	if err != nil {
		return ScheduleAnswer{}, err
	}
	switch at.decision.Route {
	case ScheduleOnDevice:
		scheduler, err := r.scheduler()
		if err != nil {
			return ScheduleAnswer{}, err
		}
		cancelled, state, err := scheduler.Cancel(ctx, account, jobID)
		if err != nil {
			return ScheduleAnswer{}, err
		}
		if !cancelled && state != "" {
			return ScheduleAnswer{Outcome: ScheduleRejected, Route: ScheduleOnDevice}, nil
		}
		return ScheduleAnswer{Outcome: ScheduleApplied, Route: ScheduleOnDevice}, nil
	case ScheduleOnNode:
		variant, err := wire.CancelScheduledJobVariant(jobID)
		if err != nil {
			return ScheduleAnswer{}, ErrInvalidSchedule
		}
		return r.onNode(ctx, at.source, account, wire.CancelScheduledJob, jobID, kind.nodeJobKind(), nil, nil, variant)
	}
	return ScheduleAnswer{Outcome: at.decision.Outcome}, nil
}

// ScheduledMail reads account's jobs of kind where they run.
func (r *Router) ScheduledMail(ctx context.Context, account string, kind ScheduleKind) (ScheduleOutcome, ScheduleRouteKind, []ScheduledJob, error) {
	if kind.deviceJobKind() == "" {
		return "", "", nil, ErrInvalidSchedule
	}
	at, err := r.route(ctx, account, kind)
	if err != nil {
		return "", "", nil, err
	}
	switch at.decision.Route {
	case ScheduleOnDevice:
		scheduler, err := r.scheduler()
		if err != nil {
			return "", "", nil, err
		}
		stored, err := scheduler.Jobs(ctx, account, kind.deviceJobKind())
		if err != nil {
			return "", "", nil, err
		}
		jobs := []ScheduledJob{}
		for _, job := range stored {
			target, ok := deviceTarget(kind, job)
			if !ok {
				continue
			}
			if f := target.FollowUp; f != nil {
				// Whether its message went out: the Reminders list shows a follow-up on sent mail (#96).
				facts, err := r.cfg.Store.DirectFollowUpFacts(ctx, account, sqlite.FollowUpPayload{DraftID: f.DraftID, From: f.From,
					OwnAddresses: f.OwnAddresses}, r.now())
				if err != nil {
					return "", "", nil, err
				}
				f.Sent = facts.Sent || f.Due
			}
			jobs = append(jobs, ScheduledJob{JobID: job.ID, Kind: kind, Route: ScheduleOnDevice, DueAt: job.DueAt, State: job.State, Target: target})
		}
		return ScheduleApplied, ScheduleOnDevice, jobs, nil
	case ScheduleOnNode:
		client, logical, ok := r.nodeClient(ctx, at.source, account)
		if !ok {
			return ScheduleNodeUnreachable, ScheduleOnNode, []ScheduledJob{}, nil
		}
		body, err := wire.EncodeScheduledJobsRead(logical, kind.nodeJobKind())
		if err != nil {
			return "", "", nil, err
		}
		response, err := client.Send(ctx, nodeclient.Request{Method: http.MethodPost, Path: "/v1/scheduled-jobs/read", Body: body})
		if err != nil || response.Status != http.StatusOK {
			return ScheduleNodeUnreachable, ScheduleOnNode, []ScheduledJob{}, nil
		}
		listed, err := wire.DecodeScheduledJobs(response.Body)
		if err != nil {
			return ScheduleNodeUnreachable, ScheduleOnNode, []ScheduledJob{}, nil
		}
		jobs := []ScheduledJob{}
		for _, job := range listed {
			if target, ok := nodeTarget(kind, job.Payload); ok {
				jobs = append(jobs, ScheduledJob{JobID: job.ID, Kind: kind, Route: ScheduleOnNode, DueAt: job.DueAt, State: job.State,
					LateBySeconds: job.LateBySeconds, LastError: job.LastError, Target: target})
			}
		}
		return ScheduleApplied, ScheduleOnNode, jobs, nil
	}
	return at.decision.Outcome, "", []ScheduledJob{}, nil
}

func (r *Router) scheduler() (DeviceScheduler, error) {
	if r.cfg.Scheduler == nil {
		return nil, ErrNoDeviceScheduler
	}
	return r.cfg.Scheduler, nil
}

// scheduleOnDevice writes the device job of request, fenced by the source's generation.
func (r *Router) scheduleOnDevice(ctx context.Context, request ScheduleRequest, source sqlite.AccountMailSource) (ScheduleAnswer, error) {
	scheduler, err := r.scheduler()
	if err != nil {
		return ScheduleAnswer{}, err
	}
	job := DeviceSchedule{JobID: request.JobID, Account: request.Account, Kind: request.Kind.deviceJobKind(), DueAt: request.DueAt,
		Snooze: request.Target.Snooze}
	if source.Recorded {
		generation := source.Generation
		job.Generation = &generation
	}
	switch request.Kind {
	case ScheduleSendLater:
		send := request.Target.Send
		if send.UndoSend {
			return ScheduleAnswer{}, ErrInvalidSchedule
		}
		hash := send.ExpectedHash
		if hash == "" {
			draft, found, err := r.cfg.Store.LoadDraft(ctx, send.DraftID)
			switch {
			case err != nil:
				return ScheduleAnswer{}, err
			case !found:
				return ScheduleAnswer{}, sqlite.ErrDraftNotFound
			}
			hash = draft.ContentHash()
		}
		job.UndoSend = &sqlite.UndoSendPayload{DraftID: send.DraftID, ExpectedHash: hash, SentMailbox: send.SentMailbox}
	case ScheduleFollowUp:
		f := request.Target.FollowUp
		job.FollowUp = &sqlite.FollowUpPayload{DraftID: f.DraftID, From: f.From, OwnAddresses: f.OwnAddresses, To: f.To, Subject: f.Subject, Alerts: f.Alerts}
	}
	stored, created, err := scheduler.Schedule(ctx, job)
	if answer, handled := deviceRefusal(err); handled {
		return answer, nil
	}
	if err != nil {
		return ScheduleAnswer{}, err
	}
	return ScheduleAnswer{Outcome: ScheduleApplied, Route: ScheduleOnDevice, Job: &stored, Created: &created}, nil
}

// deviceRefusal reads the device scheduler's refusals as answers.
func deviceRefusal(err error) (ScheduleAnswer, bool) {
	var refusal *Refusal
	switch {
	case errors.As(err, &refusal):
		return ScheduleAnswer{Outcome: ScheduleRefused, Route: ScheduleOnDevice, Message: refusal.Message}, true
	case errors.Is(err, ErrNeedsSync):
		return ScheduleAnswer{Outcome: ScheduleNeedsSync}, true
	}
	return ScheduleAnswer{}, false
}

// nodeClient is account's Node client and logical mailbox; ok false when the Node has no reachable client.
func (r *Router) nodeClient(ctx context.Context, source sqlite.AccountMailSource, account string) (NodeClient, identity.LogicalMailboxID, bool) {
	if source.NodeID == nil || source.LogicalMailboxID == nil {
		return nil, identity.LogicalMailboxID{}, false
	}
	logical, err := identity.ParseLogicalMailboxID(*source.LogicalMailboxID)
	if err != nil {
		return nil, identity.LogicalMailboxID{}, false
	}
	client, ok := r.client(ctx, account, *source.NodeID)
	return client, logical, ok
}

// onNode signs and submits one scheduler operation for account's Node and reads the answer.
func (r *Router) onNode(ctx context.Context, source sqlite.AccountMailSource, account, operation, jobID, jobKind string, dueAt *time.Time,
	payload, variant []byte) (ScheduleAnswer, error) {
	client, logical, ok := r.nodeClient(ctx, source, account)
	if !ok {
		return ScheduleAnswer{Outcome: ScheduleNodeUnreachable, Route: ScheduleOnNode}, nil
	}
	fingerprint := wire.ScheduledJobKey(r.schedule.instance, account, operation, jobID, jobKind, dueAt, payload, 0)
	r.mu.Lock()
	key := wire.ScheduledJobKey(r.schedule.instance, account, operation, jobID, jobKind, dueAt, payload, r.schedule.answered[fingerprint])
	r.mu.Unlock()
	request, err := wire.NewScheduledJobOperation(key, logical, operation, variant)
	if err != nil {
		return ScheduleAnswer{}, ErrInvalidSchedule
	}
	answer, err := submitJobOperation(ctx, client, r.jobWindow(client, *source.NodeID), r.cfg.Clock, r.cfg.Wording, request)
	if err != nil {
		var encode *wire.EncodeError
		if errors.As(err, &encode) || errors.Is(err, wire.ErrInvalidScheduledJobOperation) {
			return ScheduleAnswer{}, err
		}
		// No usable answer: the signed bytes stay in the window, and a retry is the same request under the same key.
		return ScheduleAnswer{Outcome: ScheduleNodeUnreachable, Route: ScheduleOnNode, IdempotencyKey: key}, nil
	}
	out := ScheduleAnswer{Route: ScheduleOnNode, IdempotencyKey: key}
	switch answer.kind {
	case jobAnswerResult:
		switch answer.state {
		case "applied":
			out.Outcome = ScheduleApplied
		case "rejected", "conflicted":
			out.Outcome = ScheduleRejected
		default:
			// Admitted but not finished: no answer yet; the same request again replays it.
			out.Outcome = ScheduleNodeUnreachable
			return out, nil
		}
	case jobAnswerConflict:
		out.Outcome = ScheduleRejected
	case jobAnswerRefused:
		out.Outcome = ScheduleRejected
		if answer.reason == wire.ReasonSendingLimitReached {
			out.Outcome = ScheduleSendingLimitReached
		}
	case jobAnswerPaused:
		out.Outcome = ScheduleHostedPaused
		if answer.reason == reasonHostedSuspended {
			out.Outcome = ScheduleHostedSuspended
		}
	}
	r.mu.Lock()
	r.schedule.answered[fingerprint]++
	r.mu.Unlock()
	return out, nil
}

// jobWindow is the client's lane window, else the router's own for the Node.
func (r *Router) jobWindow(client NodeClient, nodeID string) JobWindow {
	if windowed, ok := client.(ScheduledJobWindowed); ok {
		if window := windowed.ScheduledJobWindow(); window != nil {
			return window
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := strings.ToLower(nodeID)
	window := r.schedule.windows[key]
	if window == nil {
		window = &session.JobWindow{}
		r.schedule.windows[key] = window
	}
	return window
}

// checkTarget: exactly the target member of kind is set, with what it needs.
func checkTarget(kind ScheduleKind, target ScheduleTarget) error {
	set := 0
	for _, member := range []bool{target.Snooze != nil, target.Send != nil, target.FollowUp != nil} {
		if member {
			set++
		}
	}
	if set != 1 {
		return ErrInvalidSchedule
	}
	switch kind {
	case ScheduleSnooze:
		if target.Snooze == nil || target.Snooze.MessageID == "" || (target.Snooze.Mode != "" && target.Snooze.Mode != snooze.SnoozeModeStandard) {
			return ErrInvalidSchedule
		}
	case ScheduleRemind:
		if target.Snooze == nil || target.Snooze.MessageID == "" ||
			(target.Snooze.Mode != snooze.SnoozeModeIfNoReply && target.Snooze.Mode != snooze.SnoozeModeRegardless) {
			return ErrInvalidSchedule
		}
	case ScheduleSendLater:
		if target.Send == nil || target.Send.DraftID == "" || (target.Send.DraftDigest == "") != (target.Send.DraftRevision == "") {
			return ErrInvalidSchedule
		}
	case ScheduleFollowUp:
		if target.FollowUp == nil || target.FollowUp.DraftID == "" {
			return ErrInvalidSchedule
		}
	default:
		return ErrInvalidSchedule
	}
	return nil
}

// nodePayload is the Node job's payload for target (scheduled-mail-v1 and snooze-v1 payload-v1's bytes).
func nodePayload(kind ScheduleKind, jobID string, target ScheduleTarget) ([]byte, error) {
	var payload []byte
	var err error
	switch kind {
	case ScheduleSnooze, ScheduleRemind:
		s := target.Snooze
		mode := s.Mode
		if mode == "" {
			mode = snooze.SnoozeModeStandard
		}
		payload, err = snooze.EncodeReturnPayload(snooze.ReturnPayload{MessageID: s.MessageID, Subject: s.Subject, Sender: s.Sender, Manual: s.Manual,
			Mode: mode}, s.ConversationKey)
	case ScheduleSendLater:
		s := target.Send
		payload, err = wire.EncodeScheduledSendPayload(wire.ScheduledSendPayload{DraftID: s.DraftID, To: s.To, Subject: s.Subject, UndoSend: s.UndoSend,
			DraftDigest: s.DraftDigest, DraftRevision: s.DraftRevision})
	case ScheduleFollowUp:
		f := target.FollowUp
		id := f.FollowUpID
		if id == "" {
			id = jobID
		}
		payload, err = wire.EncodeFollowUpJobPayload(wire.FollowUpJobPayload{FollowUpID: id, DraftID: f.DraftID, Alerts: f.Alerts, Sent: f.Sent, To: f.To,
			Subject: f.Subject})
	default:
		return nil, ErrInvalidSchedule
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSchedule, err)
	}
	return payload, nil
}

// nodeTarget reads a Node job's payload back as kind's target (false: not this kind's, or unreadable). A
// snooze_return job is a snooze when its mode is standard, else a Remind Me.
func nodeTarget(kind ScheduleKind, payload []byte) (ScheduleTarget, bool) {
	switch kind {
	case ScheduleSnooze, ScheduleRemind:
		p, err := snooze.DecodeReturnPayload(payload)
		if err != nil || (kind == ScheduleSnooze) != (p.Mode == snooze.SnoozeModeStandard) {
			return ScheduleTarget{}, false
		}
		return ScheduleTarget{Snooze: snoozeTarget(p, payload)}, true
	case ScheduleSendLater:
		p, err := wire.DecodeScheduledSendPayload(payload)
		if err != nil {
			return ScheduleTarget{}, false
		}
		return ScheduleTarget{Send: &SendTarget{DraftID: p.DraftID, To: nonNilStrings(p.To), Subject: p.Subject, UndoSend: p.UndoSend,
			DraftDigest: p.DraftDigest, DraftRevision: p.DraftRevision}}, true
	case ScheduleFollowUp:
		p, err := wire.DecodeFollowUpJobPayload(payload)
		if err != nil {
			return ScheduleTarget{}, false
		}
		return ScheduleTarget{FollowUp: &FollowUpTarget{DraftID: p.DraftID, FollowUpID: p.FollowUpID, Alerts: p.Alerts, Sent: p.Sent,
			To: nonNilStrings(p.To), Subject: p.Subject, Due: p.Due}}, true
	}
	return ScheduleTarget{}, false
}

// deviceTarget reads a device job's payload back as kind's target.
func deviceTarget(kind ScheduleKind, job sqlite.Job) (ScheduleTarget, bool) {
	switch kind {
	case ScheduleSnooze, ScheduleRemind:
		p, err := snooze.DecodeReturnPayload(job.Payload)
		if err != nil {
			return ScheduleTarget{}, false
		}
		return ScheduleTarget{Snooze: snoozeTarget(p, job.Payload)}, true
	case ScheduleSendLater:
		var p sqlite.UndoSendPayload
		if err := json.Unmarshal(job.Payload, &p); err != nil || p.DraftID == "" {
			return ScheduleTarget{}, false
		}
		return ScheduleTarget{Send: &SendTarget{DraftID: p.DraftID, ExpectedHash: p.ExpectedHash, SentMailbox: p.SentMailbox}}, true
	case ScheduleFollowUp:
		p, err := sqlite.DecodeFollowUpPayload(job.Payload)
		if err != nil {
			return ScheduleTarget{}, false
		}
		return ScheduleTarget{FollowUp: &FollowUpTarget{DraftID: p.DraftID, Alerts: p.Alerts, To: nonNilStrings(p.To), Subject: p.Subject,
			From: p.From, OwnAddresses: p.OwnAddresses, Due: p.Due}}, true
	}
	return ScheduleTarget{}, false
}

func snoozeTarget(p snooze.ReturnPayload, raw []byte) *SnoozeTarget {
	t := &SnoozeTarget{MessageID: p.MessageID, Subject: p.Subject, Sender: p.Sender, Mode: p.Mode, Manual: p.Manual}
	if key := snooze.ConversationKeyOf(raw); key != "" {
		t.ConversationKey = &key
	}
	return t
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// ScheduleJobOf is what ScheduleMail would schedule for kind's target under jobID: the Node job's kind and payload
// bytes, and the device job's kind. A target that isn't kind's, or misses what it needs, is ErrInvalidSchedule
// (scheduled-mail-v1 and snooze-v1 target-v1 pin it).
func ScheduleJobOf(kind ScheduleKind, jobID string, target ScheduleTarget) (nodeJobKind, deviceJobKind string, payload []byte, err error) {
	if err := checkTarget(kind, target); err != nil {
		return "", "", nil, err
	}
	payload, err = nodePayload(kind, jobID, target)
	if err != nil {
		return "", "", nil, err
	}
	return kind.nodeJobKind(), kind.deviceJobKind(), payload, nil
}
