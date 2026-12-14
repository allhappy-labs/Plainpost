// Package jobs is the core's local job runner (phase 6 plan, decision 10; P6-j): the jobs a device runs itself, from
// core_jobs, at their due times. It runs on the core's wake loops (core/engine/wake, P7-x1): while the Mac service
// runs (always on), and on the iPhone in the foreground and in RunFor windows (a BGTask, a push wake). A job whose
// due time passed while the device was off runs at the next window, however late (no cap), and is reported late
// (Late, per schedule.LateThreshold) rather than dropped.
//
// The kinds: undoSend (decision 13: a Direct account's Undo Send, sent through the device outbox at the end of its
// window) in this package's undo_send.go; directSnooze and directRemind (decision 19, P6-d1g: a Direct account's
// snooze and Remind Me on the device) in snooze.go and remind.go; directSendLater and directFollowUp
// (core-account-registry design §3.1, CR-11: a Direct account's Send Later and follow-up on a device that declares
// it keeps jobs alive, Config.DeviceJobs) in send_later.go and follow_up.go; approvedDelivery and denySend
// (core-account-registry design §2.2, CR-4: a send request's approval decision) in delivery.go; each registers its
// handler from its own file. A directSendLater is the exception to "however late": schedule.MissedSendAfter late or more, it is missed.
// The runner decides with the same pure policy the Sync Node uses (core/policy/schedule, core/policy/snooze;
// decide.go), so snooze-v1 and scheduled-mail-v1 have readers here.
//
// Time is the injected clock's (Config.Now) everywhere a decision reads it.
package jobs

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// SafetyGap is the longest the runner's loop waits between passes with nothing due: a backstop for a job written
// by something that didn't nudge the loop (a carry-over, a crash's leftover). A due job is never waited for longer
// than its due time: a pass asks for the next one then.
const SafetyGap = 15 * time.Minute

// MaxAttempts is how many claims a job gets before a send that keeps failing before it reaches the server fails
// the job (sendFailed).
const MaxAttempts = 5

// AccountWait is how long a send job waits, unclaimed, when its account isn't registered in the core yet (the host
// registers its accounts after Open, while the writer's loop runs from Open: a Send Later due while the Mac was off,
// or one a crash interrupted, comes up at the first pass). AccountRegistered brings it forward at once; the wait is
// the backstop. It ends schedule.MissedSendAfter past the due time, when the claim decides.
const AccountWait = 5 * time.Minute

// CredentialWait is how long a send job waits when the host can't read its account's credentials right now (a locked
// Mac keychain), before it claims again. The wait counts no attempt and keeps the due time, so the 24-hour rule
// (schedule.DeviceCredentialsWait) still reads the original time.
const CredentialWait = 5 * time.Minute

// SourceMovedWait is how long a Send Later whose source moved waits to ask the Node again about its copy (a Node that
// couldn't be asked; schedule.HandOffSettleWait bounds it).
const SourceMovedWait = 30 * time.Second

// FinishedRetention is how long a done or failed job stays readable (Jobs) before a pass trims it.
const FinishedRetention = 7 * 24 * time.Hour

// batch is how many runnable jobs a pass reads at a time.
const batch = 32

// Outbox is the device outbox's send (device.Engine.SendDraft).
type Outbox interface {
	SendDraft(ctx context.Context, request device.SendRequest) (device.SendResult, error)
}

// Late is a job that began more than schedule.LateThreshold after its due time (the JobLate event).
type Late struct {
	JobID     string
	Kind      string
	AccountID string
	DueAt     time.Time
	BeganAt   time.Time
	By        time.Duration
}

// Done is an approval decision's job that finished without failing (the JobDone event).
type Done struct {
	JobID      string
	Kind       string
	AccountID  string
	FinishedAt time.Time
}

// Failed is a job that failed (the JobFailed event). Reason is a sqlite.JobFailed* constant.
type Failed struct {
	JobID     string
	Kind      string
	AccountID string
	Reason    string
	Message   string
}

// Events are the runner's reports to the host. Each may be nil.
type Events struct {
	Late   func(Late)
	Failed func(Failed)
	// Due: a local snooze or Remind Me ended (snooze.go): the host shows its reminder now (Notify) or removes the
	// notification it scheduled for it.
	Due func(Due)
	// Done: an approval decision (approvedDelivery, denySend) finished without failing (CR-4): the host waiting on
	// it reads the send request now.
	Done func(Done)
	// Changed: the runner logged a change of account's mail (core_changes up to seq): a snooze hid or showed it.
	Changed func(accountID string, seq int64)
	Log     func(string)
}

// Config is a Runner's dependencies.
type Config struct {
	Store  *sqlite.DB
	Outbox Outbox
	// Now is the clock every decision reads (default time.Now).
	Now    func() time.Time
	Events Events
	// Nudge, when set, asks the runner's loop for a pass at once (a job was scheduled).
	Nudge func()
	// TrustAnchorsDER: a test SMTP server's roots, passed to every send (tests only).
	TrustAnchorsDER [][]byte
	// Delivery runs the approval decisions (delivery.go: device.Engine); nil fails them refused.
	Delivery Delivery
	// Router routes a Sync Node account's approved send (router.Router); nil fails it refused.
	Router ApprovedRouter
	// DeviceJobs are the device job kinds the platform declared at core open (Config.deviceJobs:
	// schedule.DeviceJobSendLater, schedule.DeviceJobFollowUp; the Mac both, the iPhone none). A directSendLater
	// or directFollowUp of an undeclared kind is refused with ErrNeedsSync. Unknown entries are ignored.
	DeviceJobs []string
	// AccountReady, when set, says whether account is registered in the core (its servers and secret refs known). A
	// send job of an account that isn't waits AccountWait, unclaimed (no attempt counted, its due time kept, so the
	// 24-hour missed rule still reads the original time), instead of failing refused for want of credentials.
	AccountReady func(accountID string) bool
	// NodeHold, when set, says what this device knows of account's Node's copy of a Send Later (a scheduled_send under
	// jobID, which the switcher's hand-off created) when the source fence stopped the local send: held means the Node
	// sends it, so the job is handed over, never failed. Unset: absent (nothing hands jobs to a Node here).
	NodeHold func(ctx context.Context, accountID, jobID string) schedule.NodeHold
}

// Runner runs core_jobs. Its passes must not overlap (the wake loop's guarantee); Schedule and Cancel may run
// alongside a pass.
type Runner struct {
	cfg Config

	mu       sync.Mutex
	closed   bool
	passes   sync.WaitGroup
	lastTrim time.Time
	// waiting are the send jobs a pass left for want of their account (job ID → account); registered are the
	// accounts AccountRegistered named since, whose waiting jobs the next pass brings forward.
	waiting    map[string]string
	registered map[string]bool
}

// New makes a runner over cfg.
func New(cfg Config) *Runner {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Runner{cfg: cfg}
}

// Close stops the runner: no new pass starts, and Close returns once a running pass ended. The caller ends the
// outbox's sends first (device.Engine.Close), so a pass in a send returns promptly.
func (r *Runner) Close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.passes.Wait()
}

func (r *Runner) enter() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.passes.Add(1)
	return true
}

func (r *Runner) log(message string) {
	if r.cfg.Events.Log != nil {
		r.cfg.Events.Log("jobs: " + message)
	}
}

// ErrUnsupportedKind is a job kind this build doesn't run.
var ErrUnsupportedKind = errors.New("jobs: this build doesn't run that kind of job")

// ErrNeedsSync is a directSendLater or directFollowUp on a platform that didn't declare the kind (Config.DeviceJobs):
// the feature needs Plainpost Sync there, as the router answers (needsSync).
var ErrNeedsSync = errors.New("jobs: this device doesn't keep that kind of job; it needs Plainpost Sync")

// ErrInvalidJob is a schedule that misses what its kind needs.
var ErrInvalidJob = errors.New("jobs: the job misses what its kind needs")

// Refusal is a schedule the policy refuses; Message is the user's copy.
type Refusal struct{ Message string }

func (r *Refusal) Error() string { return r.Message }

// ScheduleRequest is Schedule's input.
type ScheduleRequest struct {
	ID                       string
	Kind                     string
	AccountID                string
	DueAt                    time.Time
	ExpectedSourceGeneration *int64
	UndoSend                 *sqlite.UndoSendPayload
	// Snooze is a directSnooze's or directRemind's (snooze.go).
	Snooze *SnoozeRequest
	// FollowUp is a directFollowUp's (follow_up.go); a directSendLater carries UndoSend, its draft at the hash.
	FollowUp *sqlite.FollowUpPayload
	// ApprovedDelivery and DenySend are the approval decisions' (delivery.go, CR-4).
	ApprovedDelivery *sqlite.ApprovedDeliveryPayload
	DenySend         *sqlite.DenySendPayload
}

// Schedule writes a job, idempotently by its ID: a replay of the same schedule answers the stored row (created
// false) whatever its state now, without the checks below (its draft may be sent and gone). A new job is checked by
// its kind's handler (an undoSend: a source generation, its draft at the hash), then by the due-time policy
// (decide.go), then written with its source fence checked in the write's transaction (sqlite.ErrSourceChanged). A
// new job nudges the loop.
func (r *Runner) Schedule(ctx context.Context, request ScheduleRequest) (sqlite.Job, bool, error) {
	h, ok := handlers[request.Kind]
	if !ok {
		return sqlite.Job{}, false, ErrUnsupportedKind
	}
	if (request.ApprovedDelivery != nil && request.Kind != sqlite.JobKindApprovedDelivery) ||
		(request.DenySend != nil && request.Kind != sqlite.JobKindDenySend) {
		return sqlite.Job{}, false, ErrInvalidJob // an approval decision's payload on another kind
	}
	job, err := h.build(request)
	if err != nil {
		return sqlite.Job{}, false, err
	}
	_, found, err := r.cfg.Store.LoadJob(ctx, request.ID)
	if err != nil {
		return sqlite.Job{}, false, err
	}
	if !found {
		if err := h.check(ctx, r, request); err != nil {
			return sqlite.Job{}, false, err
		}
		if message := ScheduleRefusal(request.Kind, request.DueAt, r.cfg.Now()); message != "" {
			return sqlite.Job{}, false, &Refusal{Message: message}
		}
	}
	write := func(ctx context.Context, r *Runner, job sqlite.Job, _ ScheduleRequest) (sqlite.Job, bool, error) {
		return r.cfg.Store.ScheduleJob(ctx, job, r.cfg.Now())
	}
	if h.schedule != nil {
		write = h.schedule
	}
	stored, created, err := write(ctx, r, job, request)
	if err != nil {
		return sqlite.Job{}, false, err
	}
	if created && r.cfg.Nudge != nil {
		r.cfg.Nudge()
	}
	return stored, created, nil
}

// Cancel deletes a job no claim has taken yet: cancelled true, or else the job's state ("" when there is none).
func (r *Runner) Cancel(ctx context.Context, id string) (cancelled bool, state string, err error) {
	job, found, err := r.cfg.Store.LoadJob(ctx, id)
	if err != nil || !found {
		return false, "", err
	}
	if h, ok := handlers[job.Kind]; ok && h.cancel != nil {
		return h.cancel(ctx, r, job)
	}
	return r.cfg.Store.CancelJob(ctx, id)
}

// Pass runs every job whose run time has come (and every claim a crash or a stop interrupted), oldest first, then
// answers how soon the next one is due (zero: nothing waits; the loop's SafetyGap applies). It returns early, with
// no wish, when ctx ends: an interrupted job stays running and the next pass claims it again.
func (r *Runner) Pass(ctx context.Context) time.Duration {
	if !r.enter() {
		return 0
	}
	defer r.passes.Done()
	now := r.cfg.Now()
	if now.Sub(r.lastTrim) >= time.Hour {
		if err := r.cfg.Store.TrimFinishedJobs(ctx, now.Add(-FinishedRetention)); err != nil {
			if ctx.Err() != nil {
				return 0
			}
			r.log("trim: " + err.Error())
		} else {
			r.lastTrim = now
		}
	}
	r.releaseWaiting(ctx, now)
	for _, hook := range passHooks {
		hook(ctx, r)
		if ctx.Err() != nil {
			return 0
		}
	}
	seen := map[string]bool{}
	for {
		jobs, err := r.cfg.Store.RunnableJobs(ctx, now, batch)
		if ctx.Err() != nil {
			return 0
		}
		if err != nil {
			r.log("runnable jobs: " + err.Error())
			return time.Minute
		}
		ran := 0
		for _, job := range jobs {
			if seen[job.ID] {
				continue // a job this pass already ran and left runnable: the next pass takes it
			}
			seen[job.ID] = true
			ran++
			if o := r.run(ctx, job); o.interrupted || ctx.Err() != nil {
				// Stopped, or the outbox closed (a reset, the core's close): the rest waits for the next pass,
				// unclaimed.
				return 0
			}
		}
		if len(jobs) < batch || ran == 0 {
			break
		}
		now = r.cfg.Now()
	}
	return r.untilNext(ctx)
}

// AccountRegistered is the host's RegisterAccount of account: its send jobs waiting for it run at the next pass,
// which it asks for. It writes nothing itself (the call path stays off the store). A pass that found the account
// missing just before the registration still sees it: the mark lasts until the pass after.
func (r *Runner) AccountRegistered(account string) {
	r.mu.Lock()
	if r.registered == nil {
		r.registered = map[string]bool{}
	}
	r.registered[account] = true
	r.mu.Unlock()
	if r.cfg.Nudge != nil {
		r.cfg.Nudge()
	}
}

// releaseWaiting makes the waiting jobs of the accounts registered since the last pass runnable now.
func (r *Runner) releaseWaiting(ctx context.Context, now time.Time) {
	r.mu.Lock()
	var due []string
	for id, account := range r.waiting {
		if r.registered[account] {
			due = append(due, id)
			delete(r.waiting, id)
		}
	}
	r.registered = nil
	r.mu.Unlock()
	for _, id := range due {
		if err := r.cfg.Store.RetryJob(context.WithoutCancel(ctx), id, now); err != nil {
			r.log("release " + id + ": " + err.Error())
		}
	}
}

// accountReady is AccountReady's answer (true without one).
func (r *Runner) accountReady(account string) bool {
	return r.cfg.AccountReady == nil || r.cfg.AccountReady(account)
}

// StuckRetry is the shortest wait for a job left running after a pass: its outcome wasn't recorded (the
// store kept failing), so it is runnable at once, and waiting by its run time would spin the loop.
const StuckRetry = time.Minute

// untilNext answers the time to the next run (zero: none waits). A job still running after a pass waits at least
// StuckRetry; a scheduled one due sooner still runs at its time.
func (r *Runner) untilNext(ctx context.Context) time.Duration {
	next, ok, running, err := r.cfg.Store.NextJobRun(ctx)
	if ctx.Err() != nil {
		return 0
	}
	if err != nil {
		r.log("next run: " + err.Error())
		return time.Minute
	}
	wait := time.Duration(0)
	if ok {
		wait = max(next.Sub(r.cfg.Now()), time.Millisecond)
	}
	if running && (wait == 0 || wait > StuckRetry) {
		wait = StuckRetry
	}
	return wait
}

// outcome is what a handler's run decided.
type outcome struct {
	// done: the job did its work; began is when (its first claim), for lateness.
	done  bool
	began time.Time
	// failReason fails the job; failWritten: the handler's claim already wrote it.
	failReason  string
	failMessage string
	failWritten bool
	// retry: a failure a later attempt may get past (the send never reached the server).
	retry        bool
	retryMessage string
	// claimFailed: the retry is the claim's own failure (its transaction rolled back, no attempt counted).
	claimFailed bool
	// interrupted: ctx ended mid-run; the job stays running for the next pass.
	interrupted bool
	// skip: the job wasn't runnable any more (cancelled, finished meanwhile).
	skip bool
	// waitAccount: the job's account isn't registered yet; it waits AccountWait, unclaimed.
	waitAccount bool
	// handedOver: the Node holds the job (a Send Later the fence stopped); it ends done here, with no event.
	handedOver bool
	// reopen: the claim is given back, uncounted, to run again after this wait (credentials the host can't read, a
	// Node that couldn't be asked).
	reopen time.Duration
	// parked: the job did its work and its run parked it, still scheduled (a follow-up come due, #96); began is
	// when, for lateness, as done's.
	parked bool
}

// handler is one kind's behaviour: build makes the row a schedule writes (ErrInvalidJob when the request misses
// what the kind needs), check refuses a new job the device can't run (its draft gone), run runs a due one. schedule
// and cancel, when set, replace the store's plain ScheduleJob and CancelJob (a kind with state of its own).
type handler struct {
	build    func(request ScheduleRequest) (sqlite.Job, error)
	check    func(ctx context.Context, r *Runner, request ScheduleRequest) error
	run      func(ctx context.Context, r *Runner, job sqlite.Job) outcome
	schedule func(ctx context.Context, r *Runner, job sqlite.Job, request ScheduleRequest) (sqlite.Job, bool, error)
	cancel   func(ctx context.Context, r *Runner, job sqlite.Job) (cancelled bool, state string, err error)
}

// passHooks run at the start of every pass, before the due jobs (a kind's look at its own state: snooze.go's binds
// and reply wakes), registered from each kind's file.
var passHooks []func(ctx context.Context, r *Runner)

// handlers are the kinds this build runs, registered from each kind's file.
var handlers = map[string]handler{}

func register(kind string, h handler) {
	if _, dup := handlers[kind]; dup {
		panic("jobs: kind " + kind + " registered twice")
	}
	handlers[kind] = h
}

func (r *Runner) run(ctx context.Context, job sqlite.Job) outcome {
	h, ok := handlers[job.Kind]
	o := outcome{failReason: sqlite.JobFailedUnsupportedKind, failMessage: "this build doesn't run " + job.Kind + " jobs"}
	if ok {
		o = h.run(ctx, r, job)
	}
	r.finish(ctx, job, o)
	return o
}

// finish records a run's outcome and reports it.
func (r *Runner) finish(ctx context.Context, job sqlite.Job, o outcome) {
	persist := context.WithoutCancel(ctx) // an outcome is recorded even when the pass was stopped
	now := r.cfg.Now()
	switch {
	case o.skip:
	case o.interrupted:
	case o.waitAccount:
		if err := r.cfg.Store.RetryJob(persist, job.ID, now.Add(AccountWait)); err != nil {
			r.log("wait " + job.ID + ": " + err.Error())
			return
		}
		r.mu.Lock()
		if r.waiting == nil {
			r.waiting = map[string]string{}
		}
		r.waiting[job.ID] = job.AccountID
		r.mu.Unlock()
	case o.handedOver:
		if err := r.cfg.Store.FinishJob(persist, job.ID, sqlite.JobDone, "", "", now); err != nil {
			r.log("hand over " + job.ID + ": " + err.Error())
		}
	case o.reopen > 0:
		if err := r.cfg.Store.ReopenJob(persist, job.ID, now.Add(o.reopen)); err != nil {
			r.log("reopen " + job.ID + ": " + err.Error())
		}
	case o.parked:
		r.reportLate(job, o.began, now)
	case o.done:
		if err := r.cfg.Store.FinishJob(persist, job.ID, sqlite.JobDone, "", "", now); err != nil {
			r.log("finish " + job.ID + ": " + err.Error())
			return
		}
		r.reportLate(job, o.began, now)
		if sqlite.IsDeliveryKind(job.Kind) && r.cfg.Events.Done != nil {
			r.cfg.Events.Done(Done{JobID: job.ID, Kind: job.Kind, AccountID: job.AccountID, FinishedAt: now})
		}
	case o.retry && o.claimFailed:
		// The claim rolled back (a store error): no attempt counted; wait as a first retry does.
		r.log("claim " + job.ID + ": " + o.retryMessage)
		if err := r.cfg.Store.RetryJob(persist, job.ID, now.Add(Backoff(1))); err != nil {
			r.log("retry " + job.ID + ": " + err.Error())
		}
	case o.retry:
		attempts := job.Attempts + 1 // the claim counted this run; job is the row before it
		if attempts >= MaxAttempts {
			r.fail(persist, job, sqlite.JobFailedSendFailed, o.retryMessage, false, now)
			return
		}
		if err := r.cfg.Store.RetryJob(persist, job.ID, now.Add(Backoff(attempts))); err != nil {
			r.log("retry " + job.ID + ": " + err.Error())
		}
	case o.failReason != "":
		r.fail(persist, job, o.failReason, o.failMessage, o.failWritten, now)
	default:
		// A handler that decided nothing must not leave the job running (the next pass would take it at once):
		// wait as a retry does.
		r.log("job " + job.ID + ": no outcome; retrying")
		_ = r.cfg.Store.RetryJob(persist, job.ID, now.Add(Backoff(job.Attempts+1)))
	}
}

// reportLate is JobLate for a job that did its work at began (zero: now) past schedule.LateThreshold.
func (r *Runner) reportLate(job sqlite.Job, began, now time.Time) {
	if began.IsZero() {
		began = now
	}
	if late, by := Lateness(job.DueAt, began); late && Reports(job.Kind, late) && r.cfg.Events.Late != nil {
		r.cfg.Events.Late(Late{JobID: job.ID, Kind: job.Kind, AccountID: job.AccountID, DueAt: job.DueAt, BeganAt: began, By: by})
	}
}

func (r *Runner) fail(persist context.Context, job sqlite.Job, reason, message string, written bool, now time.Time) {
	if !written {
		if err := r.cfg.Store.FinishJob(persist, job.ID, sqlite.JobFailed, reason, message, now); err != nil {
			r.log("fail " + job.ID + ": " + err.Error())
			return
		}
	}
	if r.cfg.Events.Failed != nil {
		r.cfg.Events.Failed(Failed{JobID: job.ID, Kind: job.Kind, AccountID: job.AccountID, Reason: reason, Message: message})
	}
}

// Backoff is how long a job waits after its attempts-th failed attempt: a minute, doubling, at most an hour.
func Backoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	d := time.Minute
	for i := 1; i < attempts && d < time.Hour; i++ {
		d *= 2
	}
	return min(d, time.Hour)
}
