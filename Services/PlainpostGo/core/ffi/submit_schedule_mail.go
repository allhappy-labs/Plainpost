package ffi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/jobs"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/mirror"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/policy/features"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Routed scheduling and feature availability (core-account-registry design §3 and §3.1, CR-7; issue #30):
// ScheduleMail, UpdateScheduledMail, CancelScheduledMail and ScheduledMail go through the router's routing table
// (core/nodeclient/router schedule_route.go) to this device's job runner or the account's Sync Node; the shells no
// longer pick the mode or encode a payload. FeatureAvailability answers core/policy/features over the same inputs,
// on a reader too. Config.deviceJobs is read once at Open into jobsDeps.deviceJobs (the runner's and the switcher's
// device jobs, CR-11) and the router's routing table. The Node's feature list comes from the capability reads the
// mirror's clients make (keepNodeFeatures), kept in the store so the Mac app's reader core reads the same.

func init() {
	for _, spec := range []struct {
		kind   string
		has    func(api.Request) bool
		answer func(c *core, ctx context.Context, r *router.Router, request api.Request) api.ResponseEnvelope
	}{
		{api.ScheduleMailKind, func(r api.Request) bool { return r.ScheduleMail != nil }, scheduleMail},
		{api.UpdateScheduledMailKind, func(r api.Request) bool { return r.UpdateScheduledMail != nil }, updateScheduledMail},
		{api.CancelScheduledMailKind, func(r api.Request) bool { return r.CancelScheduledMail != nil }, cancelScheduledMail},
		{api.ScheduledMailKind, func(r api.Request) bool { return r.ScheduledMail != nil }, scheduledMail},
	} {
		answer := spec.answer
		registerSubmit(submitSpec{Kind: spec.kind, Has: spec.has,
			Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
				// It may reach the Node: submit only, writer only (the Node lane's rule).
				if refused := c.nodeLaneGate(submitted); refused != nil {
					return *refused
				}
				if ctx == nil {
					ctx = c.ctx
				}
				defer c.useStore()()
				r := c.sync.router
				if r == nil {
					return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
				}
				return answer(c, ctx, r, request)
			},
		})
	}
	registerRead(readSpec{Kind: api.FeatureAvailabilityKind, Has: func(r api.Request) bool { return r.FeatureAvailability != nil },
		Uncancelled: always, // reads_uncancelled_test.go: bounded by its 200 accounts
		// AnswerFiles for the core at hand: the answer reads the open config's deviceJobs.
		AnswerFiles: func(c *core, ctx context.Context, db *sqlite.DB, request api.Request) (api.Result, error) {
			return featureAvailability(ctx, db, c.jobs.deviceJobs, *request.FeatureAvailability)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugSeedNodeFeaturesKind, Has: func(r api.Request) bool { return r.DebugSeedNodeFeatures != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			if ctx == nil {
				ctx = c.ctx
			}
			defer c.useStore()()
			db, refusal := c.agentGrantWriter(api.DebugSeedNodeFeaturesKind)
			if refusal != nil {
				return *refusal
			}
			seed := request.DebugSeedNodeFeatures
			if _, err := db.SetNodeFeatures(ctx, seed.NodeID, seed.Features); err != nil {
				return mailErrorResponse(err)
			}
			return okResponse(api.Result{Accepted: &api.Accepted{}})
		},
	})
	registerBounds("debugSeedNodeFeatures", func(r api.Request, b *bounds) {
		f := r.DebugSeedNodeFeatures
		if f == nil {
			return
		}
		b.text("nodeID", f.NodeID, api.DebugSeedNodeFeaturesNodeIDMinLength, api.DebugSeedNodeFeaturesNodeIDMaxLength)
		b.items("features", len(f.Features), 0, api.DebugSeedNodeFeaturesFeaturesMaxItems)
		for _, feature := range f.Features {
			b.text("features[]", feature, api.DebugSeedNodeFeaturesFeaturesItemMinLength, api.DebugSeedNodeFeaturesFeaturesItemMaxLength)
		}
	})
	registerBounds("scheduleMail", func(r api.Request, b *bounds) {
		s := r.ScheduleMail
		if s == nil {
			return
		}
		b.text("accountID", s.AccountID, api.ScheduleMailAccountIDMinLength, api.ScheduleMailAccountIDMaxLength)
		b.text("jobID", s.JobID, api.ScheduleMailJobIDMinLength, api.ScheduleMailJobIDMaxLength)
		dueAtBounds(b, "dueAt", s.DueAt)
		mailScheduleTargetBounds(b, &s.Target)
	})
	registerBounds("updateScheduledMail", func(r api.Request, b *bounds) {
		u := r.UpdateScheduledMail
		if u == nil {
			return
		}
		b.text("accountID", u.AccountID, api.UpdateScheduledMailAccountIDMinLength, api.UpdateScheduledMailAccountIDMaxLength)
		b.text("jobID", u.JobID, api.UpdateScheduledMailJobIDMinLength, api.UpdateScheduledMailJobIDMaxLength)
		if u.DueAt != nil {
			dueAtBounds(b, "dueAt", *u.DueAt)
		}
		mailScheduleTargetBounds(b, u.Target)
	})
	registerBounds("cancelScheduledMail", func(r api.Request, b *bounds) {
		if c := r.CancelScheduledMail; c != nil {
			b.text("accountID", c.AccountID, api.CancelScheduledMailAccountIDMinLength, api.CancelScheduledMailAccountIDMaxLength)
			b.text("jobID", c.JobID, api.CancelScheduledMailJobIDMinLength, api.CancelScheduledMailJobIDMaxLength)
		}
	})
	registerBounds("scheduledMail", func(r api.Request, b *bounds) {
		if s := r.ScheduledMail; s != nil {
			b.text("accountID", s.AccountID, api.ScheduledMailAccountIDMinLength, api.ScheduledMailAccountIDMaxLength)
		}
	})
	registerBounds("featureAvailability", func(r api.Request, b *bounds) {
		f := r.FeatureAvailability
		if f == nil {
			return
		}
		b.items("accountIDs", len(f.AccountIDs), api.FeatureAvailabilityAccountIDsMinItems, api.FeatureAvailabilityAccountIDsMaxItems)
		for _, id := range f.AccountIDs {
			b.text("accountIDs[]", id, api.FeatureAvailabilityAccountIDsItemMinLength, api.FeatureAvailabilityAccountIDsItemMaxLength)
		}
		b.items("features", len(f.Features), api.FeatureAvailabilityFeaturesMinItems, api.FeatureAvailabilityFeaturesMaxItems)
	})
}

func dueAtBounds(b *bounds, name string, due float64) {
	if !(due >= api.ScheduleMailDueAtMinimum && due <= api.ScheduleMailDueAtMaximum) { // NaN fails too
		b.problems = append(b.problems, fmt.Errorf("%s %v is outside %d…%d", name, due, int64(api.ScheduleMailDueAtMinimum), int64(api.ScheduleMailDueAtMaximum)))
	}
}

func addressesBounds(b *bounds, name string, values []string, maxItems, minLength, maxLength int) {
	if values == nil {
		return
	}
	b.items(name, len(values), 0, maxItems)
	for _, value := range values {
		b.text(name+"[]", value, minLength, maxLength)
	}
}

func mailScheduleTargetBounds(b *bounds, t *api.MailScheduleTarget) {
	if t == nil {
		return
	}
	snoozeJobBounds(t.Snooze, b) // reads_snooze.go
	if s := t.Send; s != nil {
		b.text("target.send.draftID", s.DraftID, api.MailScheduleSendDraftIDMinLength, api.MailScheduleSendDraftIDMaxLength)
		addressesBounds(b, "target.send.to", s.To, api.MailScheduleSendToMaxItems, api.MailScheduleSendToItemMinLength, api.MailScheduleSendToItemMaxLength)
		b.optionalText("target.send.subject", s.Subject, 0, api.MailScheduleSendSubjectMaxLength)
		b.optionalText("target.send.draftDigest", s.DraftDigest, api.MailScheduleSendDraftDigestMinLength, api.MailScheduleSendDraftDigestMaxLength)
		b.optionalText("target.send.draftRevision", s.DraftRevision, api.MailScheduleSendDraftRevisionMinLength, api.MailScheduleSendDraftRevisionMaxLength)
		b.optionalText("target.send.expectedHash", s.ExpectedHash, api.MailScheduleSendExpectedHashMinLength, api.MailScheduleSendExpectedHashMaxLength)
		b.optionalText("target.send.sentMailbox", s.SentMailbox, api.MailScheduleSendSentMailboxMinLength, api.MailScheduleSendSentMailboxMaxLength)
	}
	if f := t.FollowUp; f != nil {
		b.text("target.followUp.draftID", f.DraftID, api.MailScheduleFollowUpDraftIDMinLength, api.MailScheduleFollowUpDraftIDMaxLength)
		b.optionalText("target.followUp.followUpID", f.FollowUpID, api.MailScheduleFollowUpFollowUpIDMinLength, api.MailScheduleFollowUpFollowUpIDMaxLength)
		addressesBounds(b, "target.followUp.to", f.To, api.MailScheduleFollowUpToMaxItems, api.MailScheduleFollowUpToItemMinLength,
			api.MailScheduleFollowUpToItemMaxLength)
		b.optionalText("target.followUp.subject", f.Subject, 0, api.MailScheduleFollowUpSubjectMaxLength)
		b.optionalText("target.followUp.from", f.From, api.MailScheduleFollowUpFromMinLength, api.MailScheduleFollowUpFromMaxLength)
		addressesBounds(b, "target.followUp.ownAddresses", f.OwnAddresses, api.MailScheduleFollowUpOwnAddressesMaxItems,
			api.MailScheduleFollowUpOwnAddressesItemMinLength, api.MailScheduleFollowUpOwnAddressesItemMaxLength)
	}
}

// followUpJobBounds are ScheduleJob's followUp's (a directFollowUp's payload).
func followUpJobBounds(f *api.FollowUpJob, b *bounds) {
	if f == nil {
		return
	}
	b.text("followUp.draftID", f.DraftID, api.FollowUpJobDraftIDMinLength, api.FollowUpJobDraftIDMaxLength)
	b.optionalText("followUp.from", f.From, api.FollowUpJobFromMinLength, api.FollowUpJobFromMaxLength)
	addressesBounds(b, "followUp.ownAddresses", f.OwnAddresses, api.FollowUpJobOwnAddressesMaxItems, api.FollowUpJobOwnAddressesItemMinLength,
		api.FollowUpJobOwnAddressesItemMaxLength)
	addressesBounds(b, "followUp.to", f.To, api.FollowUpJobToMaxItems, api.FollowUpJobToItemMinLength, api.FollowUpJobToItemMaxLength)
	b.optionalText("followUp.subject", f.Subject, 0, api.FollowUpJobSubjectMaxLength)
}

// configDeviceJobs is Config.deviceJobs as the runner and the router read it (unknown kinds are ignored there).
func configDeviceJobs(config api.Config) []string {
	out := make([]string, 0, len(config.DeviceJobs))
	for _, kind := range config.DeviceJobs {
		out = append(out, string(kind))
	}
	return out
}

func scheduleMail(c *core, ctx context.Context, r *router.Router, request api.Request) api.ResponseEnvelope {
	s := request.ScheduleMail
	answer, err := r.ScheduleMail(ctx, router.ScheduleRequest{Account: s.AccountID, Kind: router.ScheduleKind(s.ScheduleKind), JobID: s.JobID,
		DueAt: secondsToTime(s.DueAt), Target: routerTarget(s.Target)})
	if err == nil {
		c.remindersChanged(false, s.AccountID)
	}
	return scheduleMailResponse(answer, err)
}

func updateScheduledMail(c *core, ctx context.Context, r *router.Router, request api.Request) api.ResponseEnvelope {
	u := request.UpdateScheduledMail
	update := router.ScheduleUpdate{Account: u.AccountID, Kind: router.ScheduleKind(u.ScheduleKind), JobID: u.JobID}
	if u.DueAt != nil {
		due := secondsToTime(*u.DueAt)
		update.DueAt = &due
	}
	if u.Target != nil {
		target := routerTarget(*u.Target)
		update.Target = &target
	}
	answer, err := r.UpdateScheduledMail(ctx, update)
	if err == nil {
		c.remindersChanged(false, u.AccountID)
	}
	return scheduleMailResponse(answer, err)
}

func cancelScheduledMail(c *core, ctx context.Context, r *router.Router, request api.Request) api.ResponseEnvelope {
	x := request.CancelScheduledMail
	answer, err := r.CancelScheduledMail(ctx, x.AccountID, router.ScheduleKind(x.ScheduleKind), x.JobID)
	if err == nil && answer.Outcome == router.ScheduleApplied {
		c.remindersChanged(false, x.AccountID)
		c.cancelSendAndDone(ctx, x.JobID) // Undo Send of a Node-handed send takes its Done back (send_and_done.go)
	}
	return scheduleMailResponse(answer, err)
}

func scheduledMail(c *core, ctx context.Context, r *router.Router, request api.Request) api.ResponseEnvelope {
	s := request.ScheduledMail
	outcome, route, listed, err := r.ScheduledMail(ctx, s.AccountID, router.ScheduleKind(s.ScheduleKind))
	if err != nil {
		return scheduleErrorResponse(err)
	}
	result := api.ScheduledMailResult{Outcome: api.MailScheduleOutcome(outcome), Jobs: make([]api.ScheduledMailJob, 0, len(listed)), Route: apiRoute(route)}
	if outcome == router.ScheduleApplied && route == router.ScheduleOnNode {
		var dues []time.Time
		for _, job := range listed {
			if job.State == "scheduled" {
				dues = append(dues, job.DueAt)
			}
		}
		c.remindersNodeListed(s.AccountID, string(s.ScheduleKind), dues) // a Node-held reminder's time: the lists change
	}
	for _, job := range listed {
		out := api.ScheduledMailJob{JobID: job.JobID, ScheduleKind: api.MailScheduleKind(job.Kind), Route: api.MailScheduleRoute(job.Route),
			DueAt: sqlite.TimeSeconds(job.DueAt), State: job.State, LateBySeconds: job.LateBySeconds, Target: apiTarget(job.Target)}
		if job.LastError != "" {
			message := job.LastError
			out.LastError = &message
		}
		result.Jobs = append(result.Jobs, out)
	}
	return okResponse(api.Result{ScheduledMailResult: &result})
}

func scheduleMailResponse(answer router.ScheduleAnswer, err error) api.ResponseEnvelope {
	if err != nil {
		return scheduleErrorResponse(err)
	}
	result := api.ScheduleMailResult{Outcome: api.MailScheduleOutcome(answer.Outcome), Route: apiRoute(answer.Route)}
	if answer.Job != nil {
		job := coreJob(*answer.Job)
		result.Job = &job
	}
	result.Created = answer.Created
	if answer.IdempotencyKey != "" {
		key := answer.IdempotencyKey
		result.IdempotencyKey = &key
	}
	if answer.Message != "" {
		message := truncate(answer.Message, api.ScheduleMailResultMessageMaxLength)
		result.Message = &message
	}
	return okResponse(api.Result{ScheduleMailResult: &result})
}

// scheduleErrorResponse maps the routed scheduling's errors: a request missing what its kind needs is
// invalid_request, no job runner store_unavailable, a Node-side encoding refusal invalid_request with its copy, no
// such device job not_found; the rest as the runner's (jobErrorResponse).
func scheduleErrorResponse(err error) api.ResponseEnvelope {
	var encode *wire.EncodeError
	switch {
	case errors.Is(err, router.ErrInvalidSchedule):
		return errorResponse(api.CoreErrorCodeInvalidRequest, "the schedule misses what its kind needs: one target member of its kind, a job ID the Node takes")
	case errors.Is(err, router.ErrNoDeviceScheduler):
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core's job runner isn't running")
	case errors.As(err, &encode):
		return errorResponse(api.CoreErrorCodeInvalidRequest, encode.Message)
	case errors.Is(err, sqlite.ErrJobNotFound):
		return errorResponse(api.CoreErrorCodeNotFound, "No such scheduled job for the account.")
	}
	return jobErrorResponse(err)
}

func apiRoute(route router.ScheduleRouteKind) *api.MailScheduleRoute {
	if route == "" {
		return nil
	}
	out := api.MailScheduleRoute(route)
	return &out
}

func routerTarget(t api.MailScheduleTarget) router.ScheduleTarget {
	var out router.ScheduleTarget
	if s := t.Snooze; s != nil {
		snooze := &router.SnoozeTarget{MessageID: s.MessageID, Subject: s.Subject, Sender: s.Sender, ConversationKey: s.ConversationKey,
			OwnAddresses: s.OwnAddresses, Manual: s.Manual != nil && *s.Manual}
		if s.Mode != nil {
			snooze.Mode = string(*s.Mode)
		}
		out.Snooze = snooze
	}
	if s := t.Send; s != nil {
		out.Send = &router.SendTarget{DraftID: s.DraftID, To: s.To, Subject: deref(s.Subject), UndoSend: s.UndoSend != nil && *s.UndoSend,
			DraftDigest: deref(s.DraftDigest), DraftRevision: deref(s.DraftRevision), ExpectedHash: deref(s.ExpectedHash), SentMailbox: deref(s.SentMailbox)}
	}
	if f := t.FollowUp; f != nil {
		out.FollowUp = &router.FollowUpTarget{DraftID: f.DraftID, FollowUpID: deref(f.FollowUpID), Alerts: f.Alerts, Sent: f.Sent != nil && *f.Sent,
			To: f.To, Subject: deref(f.Subject), From: deref(f.From), OwnAddresses: f.OwnAddresses}
	}
	return out
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func apiTarget(t router.ScheduleTarget) api.MailScheduleTarget {
	var out api.MailScheduleTarget
	if s := t.Snooze; s != nil {
		mode := api.CoreReminderMode(s.Mode)
		out.Snooze = &api.SnoozeJob{MessageID: s.MessageID, Subject: s.Subject, Sender: s.Sender, Mode: &mode, ConversationKey: s.ConversationKey}
		if s.Manual {
			manual := true
			out.Snooze.Manual = &manual
		}
	}
	if s := t.Send; s != nil {
		send := &api.MailScheduleSend{DraftID: s.DraftID, To: s.To, DraftDigest: optionalString(s.DraftDigest),
			DraftRevision: optionalString(s.DraftRevision), ExpectedHash: optionalString(s.ExpectedHash), SentMailbox: optionalString(s.SentMailbox)}
		if s.ExpectedHash == "" {
			// A Node job's display: its subject (even empty) and whether it is an Undo Send.
			subject, undo := s.Subject, s.UndoSend
			send.Subject, send.UndoSend = &subject, &undo
		}
		out.Send = send
	}
	if f := t.FollowUp; f != nil {
		subject := f.Subject
		followUp := &api.MailScheduleFollowUp{DraftID: f.DraftID, FollowUpID: optionalString(f.FollowUpID), Alerts: f.Alerts, To: f.To,
			Subject: &subject, From: optionalString(f.From), OwnAddresses: f.OwnAddresses}
		if f.FollowUpID != "" || f.Sent {
			// A Node job's sent, or a device job's when its message went out.
			sent := f.Sent
			followUp.Sent = &sent
		}
		if f.Due {
			due := true
			followUp.Due = &due
		}
		out.FollowUp = followUp
	}
	return out
}

// featureAvailability is core/policy/features' answer for each account and feature, over the router's inputs
// (router.FeatureInputs). membership absent: member when any account is Node-backed, else none.
func featureAvailability(ctx context.Context, db *sqlite.DB, deviceJobs []string, request api.FeatureAvailability) (api.Result, error) {
	membership := features.MembershipUnknown
	if request.Membership != nil {
		membership = features.Membership(*request.Membership)
	} else if sources, err := db.MailSources(ctx); err == nil {
		membership = features.MembershipNone
		for _, source := range sources {
			if source.Kind == "node_backed" {
				membership = features.MembershipMember
				break
			}
		}
	}
	answers := make([]api.FeatureAnswer, 0, len(request.AccountIDs)*len(request.Features))
	for _, account := range request.AccountIDs {
		in := router.FeatureInputs(ctx, db, account, deviceJobs, membership)
		for _, feature := range request.Features {
			got := features.Resolve(features.Feature(feature), in)
			answer := api.FeatureAnswer{AccountID: account, Feature: feature, State: api.FeatureState(got.State)}
			if got.Reason != "" {
				reason := api.FeatureReason(got.Reason)
				answer.Reason = &reason
			}
			if got.State == features.Hidden {
				definite := got.Definite
				answer.Definite = &definite
			}
			answers = append(answers, answer)
		}
	}
	if err := ctx.Err(); err != nil {
		return api.Result{}, err
	}
	return api.Result{FeatureAvailabilityResult: &api.FeatureAvailabilityResult{Answers: answers}}, nil
}

// keepNodeFeatures has client's capability reads stored as nodeID's feature list (FeatureAvailability's and the
// router's input), on db: a write that fails (the store closing or swapped) is dropped; the next read writes again.
func (c *core) keepNodeFeatures(db *sqlite.DB, nodeID string, client *mirror.Client) {
	if db == nil || nodeID == "" || client == nil {
		return
	}
	client.OnFeatures(func(listed []string) {
		_, _ = db.SetNodeFeatures(context.WithoutCancel(c.ctx), nodeID, listed)
	})
}

// deviceScheduler is router.DeviceScheduler over the writer's current job runner. The router's caller holds the
// store (useStore), so it reads the runner directly.
type deviceScheduler struct{ c *core }

func (d deviceScheduler) runner() (*jobs.Runner, error) {
	if runner := d.c.jobs.runner.Load(); runner != nil {
		return runner, nil
	}
	return nil, router.ErrNoDeviceScheduler
}

// schedulerError reads the runner's refusals as the router's.
func schedulerError(err error) error {
	var refusal *jobs.Refusal
	switch {
	case errors.As(err, &refusal):
		return &router.Refusal{Message: refusal.Message}
	case errors.Is(err, jobs.ErrNeedsSync):
		return router.ErrNeedsSync
	}
	return err
}

func (d deviceScheduler) Schedule(ctx context.Context, job router.DeviceSchedule) (sqlite.Job, bool, error) {
	runner, err := d.runner()
	if err != nil {
		return sqlite.Job{}, false, err
	}
	request := jobs.ScheduleRequest{ID: job.JobID, Kind: job.Kind, AccountID: job.Account, DueAt: job.DueAt, ExpectedSourceGeneration: job.Generation,
		UndoSend: job.UndoSend, FollowUp: job.FollowUp}
	if s := job.Snooze; s != nil {
		request.Snooze = &jobs.SnoozeRequest{MessageID: s.MessageID, Subject: s.Subject, Sender: s.Sender, Mode: s.Mode, ConversationKey: s.ConversationKey,
			OwnAddresses: s.OwnAddresses}
	}
	stored, created, err := runner.Schedule(ctx, request)
	return stored, created, schedulerError(err)
}

func (d deviceScheduler) Reschedule(ctx context.Context, account, jobID string, due time.Time) (sqlite.Job, bool, error) {
	runner, err := d.runner()
	if err != nil {
		return sqlite.Job{}, false, err
	}
	job, changed, err := runner.Reschedule(ctx, account, jobID, due)
	return job, changed, schedulerError(err)
}

func (d deviceScheduler) Cancel(ctx context.Context, account, jobID string) (bool, string, error) {
	runner, err := d.runner()
	if err != nil {
		return false, "", err
	}
	// Only the account's own job: another account's under the ID is no such job.
	if job, found, err := d.c.sync.store.LoadJob(ctx, jobID); err != nil || !found || job.AccountID != account {
		return false, "", err
	}
	return runner.Cancel(ctx, jobID)
}

func (d deviceScheduler) Jobs(ctx context.Context, account, kind string) ([]sqlite.Job, error) {
	runner, err := d.runner()
	if err != nil {
		return nil, err
	}
	return runner.DeviceJobsOf(ctx, account, kind)
}
