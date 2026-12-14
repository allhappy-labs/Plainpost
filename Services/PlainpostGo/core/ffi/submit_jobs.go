package ffi

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/jobs"
	"github.com/allhappy-labs/plainpost/services/core/engine/wake"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The local job runner (phase 6 plan, decisions 10 and 13; P6-j): ScheduleJob and CancelJob (call or submit, writer
// only), the runner's loop on the core's wake group, its lifecycle hook and RunFor participant, and its events
// (JobLate, JobFailed). One runner runs per writer store: startEngine makes it with the device engine as its outbox,
// and ResetStore, CarryOverHeld and Close close it with the engine. The loop is the core's one "jobs" loop on
// c.loops (core/engine/wake.Group): it runs while the writer is open (the Mac service: always), stops at suspend,
// starts again in the foreground, and runs for each RunFor window (an iPhone BGTask, a push wake). Its pass takes
// the current runner (jobsRunner) without the store's lock: a ResetStore closes the old runner, which waits for a
// running pass, before it takes the lock.

// jobsNow is the runner's clock (tests replace it before Open; never the wall clock in a runner test).
var jobsNow = time.Now

// jobsTestAnchors are a test SMTP fixture's roots the runner's sends trust; tests set them before Open, and they
// apply only with Config.allowTestAnchors.
var jobsTestAnchors [][]byte

// jobsDeps is the writer's job runner and its loop.
type jobsDeps struct {
	// loops is the core's lifecycle-owned wake group (phase 7 decision 2); the jobs loop is its first member.
	loops wake.Group
	// nudge wakes the jobs loop at once: a job was scheduled, or a new runner took over a store.
	nudge wake.Signal
	// added: the jobs loop is in loops and the foreground holds them (the first startEngine).
	added bool
	// runner is the current store's runner (nil before the writer's store opens); the loop's pass reads it.
	runner atomic.Pointer[jobs.Runner]
	// deviceJobs are the device job kinds the platform declared (Config.deviceJobs, CR-11; submit_device_jobs.go),
	// set at Open (CR-7). Empty (the iPhone): the runner refuses the kinds and the switcher has no port.
	deviceJobs []string
}

func init() {
	registerSubmit(submitSpec{Kind: api.ScheduleJobKind, Has: func(r api.Request) bool { return r.ScheduleJob != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.withJobs(ctx, api.ScheduleJobKind, func(ctx context.Context, runner *jobs.Runner) api.ResponseEnvelope {
				response := scheduleJob(ctx, runner, *request.ScheduleJob)
				if response.Ok && remindsKind(string(request.ScheduleJob.JobKind)) {
					c.remindersChanged(false, request.ScheduleJob.AccountID)
				}
				return response
			})
		},
	})
	registerSubmit(submitSpec{Kind: api.CancelJobKind, Has: func(r api.Request) bool { return r.CancelJob != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.withJobs(ctx, api.CancelJobKind, func(ctx context.Context, runner *jobs.Runner) api.ResponseEnvelope {
				cancelled, state, err := runner.Cancel(ctx, request.CancelJob.JobID)
				if err != nil {
					return jobErrorResponse(err)
				}
				if cancelled {
					c.remindersChanged(false)                         // a reminder kind's job may have left the lists
					c.cancelSendAndDone(ctx, request.CancelJob.JobID) // Undo Send takes its Done back (send_and_done.go)
				}
				result := api.CancelJobResult{Cancelled: cancelled}
				if state != "" {
					s := api.CoreJobState(state)
					result.State = &s
				}
				return okResponse(api.Result{CancelJobResult: &result})
			})
		},
	})
	registerLifecycleHook(lifecycleHook{Name: "jobs", Notify: (*core).lifecycleJobs})
	registerRunForParticipant(runForParticipant{Name: "jobs", Run: (*core).runJobsFor, Concurrent: true})
}

// withJobs answers with the writer's store held and its runner.
func (c *core) withJobs(ctx context.Context, kind string, answer func(context.Context, *jobs.Runner) api.ResponseEnvelope) api.ResponseEnvelope {
	if ctx == nil {
		ctx = c.ctx
	}
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, kind+" needs the writer core")
	}
	defer c.useStore()()
	if c.sync.jobs == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, kind+": the core's store isn't open")
	}
	return answer(ctx, c.sync.jobs)
}

func scheduleJob(ctx context.Context, runner *jobs.Runner, s api.ScheduleJob) api.ResponseEnvelope {
	request := jobs.ScheduleRequest{ID: s.JobID, Kind: string(s.JobKind), AccountID: s.AccountID, DueAt: secondsToTime(s.DueAt),
		ExpectedSourceGeneration: s.ExpectedSourceGeneration}
	if s.UndoSend != nil {
		request.UndoSend = &sqlite.UndoSendPayload{DraftID: s.UndoSend.DraftID, ExpectedHash: s.UndoSend.ExpectedHash, SentMailbox: deref(s.UndoSend.SentMailbox)}
	}
	request.Snooze = snoozeRequest(s.Snooze) // submit_snooze.go
	if a := s.ApprovedDelivery; a != nil {
		request.ApprovedDelivery = &sqlite.ApprovedDeliveryPayload{RequestID: a.RequestID, ActorID: a.ActorID,
			IdempotencyKey: deref(a.IdempotencyKey), SentMailbox: deref(a.SentMailbox)}
	}
	if d := s.DenySend; d != nil {
		request.DenySend = &sqlite.DenySendPayload{RequestID: d.RequestID, ActorID: d.ActorID}
	}
	if f := s.FollowUp; f != nil {
		request.FollowUp = &sqlite.FollowUpPayload{DraftID: f.DraftID, From: deref(f.From), OwnAddresses: f.OwnAddresses, To: f.To,
			Subject: deref(f.Subject), Alerts: f.Alerts}
	}
	job, created, err := runner.Schedule(ctx, request)
	if err != nil {
		return jobErrorResponse(err)
	}
	return okResponse(api.Result{ScheduleJobResult: &api.ScheduleJobResult{Job: coreJob(job), Created: created}})
}

// jobErrorResponse maps the runner's and the store's errors: a policy refusal is mail_refused (its copy), a request
// missing what its kind needs or reusing a job ID is invalid_request, a kind this build doesn't schedule is
// unsupported_request; the draft and fence errors as SendDraft's.
func jobErrorResponse(err error) api.ResponseEnvelope {
	var refusal *jobs.Refusal
	switch {
	case errors.As(err, &refusal):
		return errorResponse(api.CoreErrorCodeMailRefused, refusal.Message)
	case errors.Is(err, jobs.ErrInvalidJob), errors.Is(err, sqlite.ErrJobConflict):
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	case errors.Is(err, jobs.ErrUnsupportedKind):
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, err.Error())
	case errors.Is(err, jobs.ErrNeedsSync):
		// A directSendLater or directFollowUp on a platform whose config doesn't list it (ScheduleMail answers needsSync).
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, "This device doesn't keep that kind of job: it needs Plainpost Sync.")
	case errors.Is(err, sqlite.ErrSnoozeMessageNotFound):
		return errorResponse(api.CoreErrorCodeNotFound, "The snoozed message isn't stored for the account.")
	case errors.Is(err, jobs.ErrSendRequestNotFound):
		return errorResponse(api.CoreErrorCodeNotFound, "No send request has this ID.")
	}
	return mailErrorResponse(err)
}

func secondsToTime(seconds float64) time.Time {
	return time.UnixMicro(int64(seconds*1e6 + 0.5)).UTC()
}

func coreJob(j sqlite.Job) api.CoreJob {
	out := api.CoreJob{JobID: j.ID, JobKind: api.CoreJobKind(j.Kind), AccountID: j.AccountID, DueAt: sqlite.TimeSeconds(j.DueAt),
		RunAt: sqlite.TimeSeconds(j.RunAt), State: api.CoreJobState(j.State), Attempts: int64(j.Attempts),
		ExpectedSourceGeneration: j.ExpectedSourceGeneration, CreatedAt: sqlite.TimeSeconds(j.CreatedAt)}
	if j.ClaimedAt != nil {
		at := sqlite.TimeSeconds(*j.ClaimedAt)
		out.ClaimedAt = &at
	}
	if j.FinishedAt != nil {
		at := sqlite.TimeSeconds(*j.FinishedAt)
		out.FinishedAt = &at
	}
	if j.FailureReason != "" {
		failure := api.CoreJobFailure(j.FailureReason)
		out.Failure = &failure
	}
	if j.FailureMessage != "" {
		message := j.FailureMessage
		out.FailureMessage = &message
	}
	out.Snooze = coreSnoozeJob(j) // submit_snooze.go
	coreDeliveryJob(j, &out)
	if j.Kind == sqlite.JobKindDirectFollowUp {
		if p, err := sqlite.DecodeFollowUpPayload(j.Payload); err == nil {
			out.FollowUp = &api.FollowUpJob{DraftID: p.DraftID, From: optionalString(p.From), OwnAddresses: p.OwnAddresses, To: p.To,
				Subject: optionalString(p.Subject), Alerts: p.Alerts}
			if p.Due {
				due := true
				out.FollowUp.Due = &due
			}
		}
	}
	if sqlite.IsDirectSendKind(j.Kind) {
		var p sqlite.UndoSendPayload
		if json.Unmarshal(j.Payload, &p) == nil {
			out.UndoSend = &api.UndoSendJob{DraftID: p.DraftID, ExpectedHash: p.ExpectedHash}
			if p.SentMailbox != "" {
				mailbox := p.SentMailbox
				out.UndoSend.SentMailbox = &mailbox
			}
		}
	}
	return out
}

// coreDeliveryJob reads an approval decision's payload back (CR-4).
func coreDeliveryJob(j sqlite.Job, out *api.CoreJob) {
	switch j.Kind {
	case sqlite.JobKindApprovedDelivery:
		var p sqlite.ApprovedDeliveryPayload
		if json.Unmarshal(j.Payload, &p) == nil {
			out.ApprovedDelivery = &api.ApprovedDeliveryJob{RequestID: p.RequestID, ActorID: p.ActorID,
				IdempotencyKey: nonEmpty(p.IdempotencyKey), SentMailbox: nonEmpty(p.SentMailbox)}
		}
	case sqlite.JobKindDenySend:
		var p sqlite.DenySendPayload
		if json.Unmarshal(j.Payload, &p) == nil {
			out.DenySend = &api.DenySendJob{RequestID: p.RequestID, ActorID: p.ActorID}
		}
	}
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// startJobs makes the runner over the writer's (new) store and engine, under swap or at Open, and on the first one
// adds the jobs loop to the core's wake group and holds it for the foreground: the writer runs its jobs from the
// start (the Mac service never suspends; the iPhone's lifecycle stops and starts them).
func (c *core) startJobs() {
	var anchors [][]byte
	if c.config.AllowTestAnchors != nil && *c.config.AllowTestAnchors {
		anchors = jobsTestAnchors
	}
	config := jobs.Config{TrustAnchorsDER: anchors, Store: c.sync.store, Outbox: c.sync.engine, Now: func() time.Time { return jobsNow() },
		DeviceJobs: c.jobs.deviceJobs, Delivery: c.sync.engine, // CR-4: the approval decisions
		// The writer's accounts load from its store at Open (CR-3); a send due before its account is served (the
		// host's RegisterAccount, AddAccount, or UpdateAccount's sign-in) waits for it, and each tells the runner, as
		// loadAccounts does for a pass that ran before the registry loaded.
		AccountReady: func(id string) bool { _, ok := c.accounts.Account(id); return ok },
		// A Send Later the source fence stopped is handed over when the Node holds its copy (submit_device_jobs.go).
		NodeHold: c.sendLaterNodeHold,
		Nudge:    c.jobs.nudge.Notify, Events: jobs.Events{Late: c.emitJobLate, Failed: c.emitJobFailed, Due: c.emitJobDue, Done: c.emitJobDone,
			Changed: func(accountID string, seq int64) { c.emitMailboxChanged(accountID, "INBOX", seq) },
			Log:     func(message string) { c.log(api.LogEventLevelInfo, message, "") }}}
	if c.sync.router != nil { // startRouter ran first (startEngine): the store's router
		config.Router = c.sync.router
	}
	runner := jobs.New(config)
	c.sync.jobs = runner
	c.jobs.runner.Store(runner)
	if !c.jobs.added {
		c.jobs.added = true
		c.jobs.loops.SetFault(c.backgroundFault) // FFI-1, CAL-1: a loop's pass that panics ends alone, as a CoreFault
		c.jobs.loops.Add("jobs", wake.Loop{Nudge: &c.jobs.nudge, Gap: jobs.SafetyGap}, c.jobsPass)
		c.addAutoDoneMember()    // Auto Done in the core: every device's writer runs it
		c.addRemindersMember()   // RemindersChanged: the Reminders lists' refresh
		c.addSendAndDoneMember() // Send & Done: the Done once its send went out
		c.jobs.loops.Start()
		return
	}
	c.jobs.nudge.Notify() // a new store's carried-over jobs run without waiting for the safety gap
	c.resetAutoDone()
	c.nudgeSendAndDone() // a carried-over arm goes on in the new store
}

// closeJobs closes a store's runner (it waits for a running pass); the caller closed the engine first, so a pass
// in a send ends promptly.
func closeJobs(runner *jobs.Runner) {
	if runner != nil {
		runner.Close()
	}
}

// jobsPass is the jobs loop's pass: the current runner's.
func (c *core) jobsPass(ctx context.Context) time.Duration {
	runner := c.jobs.runner.Load()
	if runner == nil {
		return 0
	}
	return runner.Pass(ctx)
}

// stopLoops ends the wake group's loops at Close: no new pass starts. done is closed once the running passes ended.
func (c *core) stopLoops() <-chan struct{} {
	return c.jobs.loops.Stop()
}

// lifecycleJobs is the jobs loop's side of pp_core_lifecycle: suspending and terminating stop the loops (the wait
// logs a pass that outlived the 1 s budget); foreground starts them again.
func (c *core) lifecycleJobs(state int32) (wait func()) {
	if c.config.Role != api.CoreRoleWriter {
		return nil
	}
	switch state {
	case LifecycleSuspending, LifecycleTerminating:
		done := c.jobs.loops.Stop()
		return func() {
			if waitStop(done, wake.StopBudget) != nil {
				c.log(api.LogEventLevelWarning, "lifecycle: a job pass didn't stop within a second", "")
			}
		}
	case LifecycleForeground:
		c.jobs.loops.Start()
	}
	return nil
}

// runJobsFor holds the wake group for a RunFor window, alongside sync (a Concurrent participant: an overdue Undo
// Send doesn't wait for the window's sync): it returns once every loop had a pass in the window that
// wants nothing before the deadline (the jobs due by then ran), or at the deadline. A pass that outlived the stop
// budget is logged, not an error of the window.
func (c *core) runJobsFor(ctx context.Context, deadline time.Time) error {
	if c.config.Role != api.CoreRoleWriter {
		return nil
	}
	err := c.jobs.loops.RunFor(ctx, deadline)
	if errors.Is(err, wake.ErrStopBudget) {
		c.log(api.LogEventLevelWarning, "RunFor: a job pass didn't stop within a second", "")
		return nil
	}
	return err
}

func waitStop(done <-chan struct{}, budget time.Duration) error {
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return wake.ErrStopBudget
	}
}

func (c *core) emitJobLate(late jobs.Late) {
	c.emit(api.CoreEvent{JobLate: &api.JobLate{JobID: late.JobID, JobKind: api.CoreJobKind(late.Kind), AccountID: late.AccountID,
		DueAt: sqlite.TimeSeconds(late.DueAt), BeganAt: sqlite.TimeSeconds(late.BeganAt), LateSeconds: int64(late.By / time.Second)}})
}

func (c *core) emitJobDone(done jobs.Done) {
	c.emit(api.CoreEvent{JobDone: &api.JobDone{JobID: done.JobID, JobKind: api.CoreJobKind(done.Kind), AccountID: done.AccountID,
		FinishedAt: sqlite.TimeSeconds(done.FinishedAt)}})
	c.jobEnded(done.Kind, done.AccountID)
}

// jobEnded is a job's end (done or failed) for the members that follow jobs: a send's Send & Done looks now, and
// a reminder kind's end (a Send Later sent, a follow-up answered) changes the Reminders lists.
func (c *core) jobEnded(kind, account string) {
	if sqlite.IsDirectSendKind(kind) {
		c.nudgeSendAndDone()
	}
	if remindsKind(kind) {
		c.remindersChanged(false, account)
	}
}

func (c *core) emitJobFailed(failed jobs.Failed) {
	event := api.JobFailed{JobID: failed.JobID, JobKind: api.CoreJobKind(failed.Kind), AccountID: failed.AccountID,
		Failure: api.CoreJobFailure(failed.Reason)}
	if failed.Message != "" {
		message := truncate(failed.Message, api.JobFailedMessageMaxLength)
		event.Message = &message
	}
	c.emit(api.CoreEvent{JobFailed: &event})
	c.jobEnded(failed.Kind, failed.AccountID)
}
