package router_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/jobs"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// router-v1's routed scheduling cases (core-account-registry design §3 and §3.1, CR-7): ScheduleMail, its update,
// cancel and read on the router over the world's store, a real job runner for the device route (declaring
// setup.deviceJobs) and the scripted Node. The ops (the fixture's description lists them):
//
//	schedule {ref?, account?, kind, job, dueSeconds, target} -> result
//	updateSchedule {account?, kind, job, dueSeconds?, target?} -> result
//	cancelSchedule {account?, kind, job} -> result
//	scheduledMail {account?, kind} -> {outcome, route, jobs: [{job, state, dueSeconds}]}
//	nodeFeatures {features} (the core read the Node's capabilities: these features)
//	nodeJobs -> {jobs: [{job, kind, state, dueAt, payload}]} (what the scripted Node holds)
//
// A result is {outcome, route?, key?, job?: {kind, state, dueSeconds}, created?, message?} or {error}. key names the
// operation's idempotency key by its order of first appearance in the case (k1, k2, …): the key itself carries the
// router's random instance, so a case pins which steps share one, not its bytes. A target is snooze {message
// (a seeded message's ref), subject, sender, mode?}, send {draft (a made draft's ref), to?, subject?, undoSend?,
// draftDigest?, draftRevision?} or followUp {draft, alerts, sent?, to?, subject?}.

var scheduleOps = map[string][]string{
	"schedule": {"ref", "account", "kind", "job", "dueSeconds", "target"}, "updateSchedule": {"account", "kind", "job", "dueSeconds", "target"},
	"cancelSchedule": {"account", "kind", "job"}, "scheduledMail": {"account", "kind"}, "nodeFeatures": {"features"}, "nodeJobs": {},
}

type scheduleStepArgs struct {
	Ref        string          `json:"ref"`
	Account    *int            `json:"account"`
	Kind       string          `json:"kind"`
	Job        string          `json:"job"`
	DueSeconds *int64          `json:"dueSeconds"`
	Target     json.RawMessage `json:"target"`
	Features   []string        `json:"features"`
}

type vectorTarget struct {
	Snooze *struct {
		Message string  `json:"message"`
		Subject string  `json:"subject"`
		Sender  string  `json:"sender"`
		Mode    string  `json:"mode"`
		Key     *string `json:"conversationKey"`
	} `json:"snooze"`
	Send *struct {
		Draft         string   `json:"draft"`
		To            []string `json:"to"`
		Subject       string   `json:"subject"`
		UndoSend      bool     `json:"undoSend"`
		DraftDigest   string   `json:"draftDigest"`
		DraftRevision string   `json:"draftRevision"`
	} `json:"send"`
	FollowUp *struct {
		Draft   string   `json:"draft"`
		Alerts  bool     `json:"alerts"`
		Sent    bool     `json:"sent"`
		To      []string `json:"to"`
		Subject string   `json:"subject"`
	} `json:"followUp"`
}

func (w *world) scheduleTarget(raw json.RawMessage) (router.ScheduleTarget, error) {
	var t vectorTarget
	if len(raw) == 0 {
		return router.ScheduleTarget{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&t); err != nil {
		return router.ScheduleTarget{}, err
	}
	var out router.ScheduleTarget
	if s := t.Snooze; s != nil {
		id, err := w.message(s.Message)
		if err != nil {
			return out, err
		}
		out.Snooze = &router.SnoozeTarget{MessageID: id, Subject: s.Subject, Sender: s.Sender, Mode: s.Mode, ConversationKey: s.Key}
	}
	if s := t.Send; s != nil {
		id, err := w.draft(s.Draft)
		if err != nil {
			return out, err
		}
		out.Send = &router.SendTarget{DraftID: id, To: s.To, Subject: s.Subject, UndoSend: s.UndoSend, DraftDigest: s.DraftDigest, DraftRevision: s.DraftRevision}
	}
	if f := t.FollowUp; f != nil {
		id, err := w.draft(f.Draft)
		if err != nil {
			return out, err
		}
		out.FollowUp = &router.FollowUpTarget{DraftID: id, Alerts: f.Alerts, Sent: f.Sent, To: f.To, Subject: f.Subject}
	}
	return out, nil
}

func (w *world) scheduleStep(op string, raw json.RawMessage) (any, error) {
	var s scheduleStepArgs
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	account := ""
	if op != "nodeFeatures" && op != "nodeJobs" {
		account = w.accounts[w.accountIndex(s.Account)]
	}
	kind := router.ScheduleKind(s.Kind)
	at := func() *time.Time {
		if s.DueSeconds == nil {
			return nil
		}
		due := origin.Add(time.Duration(*s.DueSeconds) * time.Second)
		return &due
	}
	switch op {
	case "schedule":
		target, err := w.scheduleTarget(s.Target)
		if err != nil {
			return nil, err
		}
		due := at()
		if due == nil {
			return nil, errors.New("schedule needs dueSeconds")
		}
		answer, err := w.router.ScheduleMail(w.ctx, router.ScheduleRequest{Account: account, Kind: kind, JobID: s.Job, DueAt: *due, Target: target})
		return w.scheduleJSON(answer, err), nil
	case "updateSchedule":
		update := router.ScheduleUpdate{Account: account, Kind: kind, JobID: s.Job, DueAt: at()}
		if len(s.Target) > 0 {
			target, err := w.scheduleTarget(s.Target)
			if err != nil {
				return nil, err
			}
			update.Target = &target
		}
		answer, err := w.router.UpdateScheduledMail(w.ctx, update)
		return w.scheduleJSON(answer, err), nil
	case "cancelSchedule":
		answer, err := w.router.CancelScheduledMail(w.ctx, account, kind, s.Job)
		return w.scheduleJSON(answer, err), nil
	case "scheduledMail":
		outcome, route, listed, err := w.router.ScheduledMail(w.ctx, account, kind)
		if err != nil {
			return scheduleErrorJSON(err), nil
		}
		out := map[string]any{"outcome": string(outcome), "route": nil}
		if route != "" {
			out["route"] = string(route)
		}
		items := []any{}
		for _, job := range listed {
			items = append(items, map[string]any{"job": job.JobID, "state": job.State, "dueSeconds": int64(job.DueAt.Sub(origin) / time.Second)})
		}
		out["jobs"] = items
		return out, nil
	case "nodeFeatures":
		if s.Features == nil {
			s.Features = []string{}
		}
		_, err := w.db.SetNodeFeatures(w.ctx, nodeID, s.Features)
		return nil, err
	case "nodeJobs":
		items := []any{}
		for _, job := range w.node.ScheduledJobs() {
			id := job.ID
			if name, bulk := strings.CutPrefix(id, "bk-"); bulk && !w.bulkRef(name) {
				// A bulk job the router made itself (an Undo's inverse) has a fresh ID.
				id = "bk-inverse"
			}
			items = append(items, map[string]any{"job": id, "kind": job.Kind, "state": job.State, "dueAt": job.DueAt, "payload": decodePayload(job.Payload)})
		}
		return map[string]any{"jobs": items}, nil
	}
	return nil, fmt.Errorf("unknown schedule op %q", op)
}

// decodePayload is a Node job's payload (unpadded base64url of JSON) as text.
func decodePayload(encoded string) string {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(raw)
}

func (w *world) scheduleJSON(answer router.ScheduleAnswer, err error) map[string]any {
	if err != nil {
		return scheduleErrorJSON(err)
	}
	out := map[string]any{"outcome": string(answer.Outcome), "route": nil}
	if answer.Route != "" {
		out["route"] = string(answer.Route)
	}
	if answer.IdempotencyKey != "" {
		out["key"] = w.keyName(answer.IdempotencyKey)
	}
	if answer.Job != nil {
		out["job"] = map[string]any{"kind": answer.Job.Kind, "state": answer.Job.State, "dueSeconds": int64(answer.Job.DueAt.Sub(origin) / time.Second)}
	}
	if answer.Created != nil {
		out["created"] = *answer.Created
	}
	if answer.Message != "" {
		out["message"] = answer.Message
	}
	return out
}

func scheduleErrorJSON(err error) map[string]any {
	switch {
	case errors.Is(err, router.ErrInvalidSchedule):
		return map[string]any{"error": "invalidSchedule"}
	case errors.Is(err, sqlite.ErrJobNotFound):
		return map[string]any{"error": "jobNotFound"}
	case errors.Is(err, sqlite.ErrDraftNotFound):
		return map[string]any{"error": "draftNotFound"}
	case errors.Is(err, sqlite.ErrSourceChanged):
		return map[string]any{"error": "sourceChanged"}
	}
	return map[string]any{"error": err.Error()}
}

// keyName names an idempotency key by its order of first appearance in the case.
func (w *world) keyName(key string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.keys == nil {
		w.keys = map[string]string{}
	}
	if name, ok := w.keys[key]; ok {
		return name
	}
	name := fmt.Sprintf("k%d", len(w.keys)+1)
	w.keys[key] = name
	return name
}

// seedDirectSource gives a Direct account its stored source, Direct at generation 1, as account setup writes it
// (CacheAccountSetup's directSource, AdoptImplicitDirectSources): a device job is fenced on it.
func (w *world) seedDirectSource(index int) {
	if err := w.db.ExecForTest(w.ctx, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES (?, 'direct', 1, 0)`,
		w.accounts[index]); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) draft(ref string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	id, ok := w.drafts[ref]
	if !ok {
		return "", fmt.Errorf("no draft %s", ref)
	}
	return id, nil
}

// vectorScheduler is router.DeviceScheduler over a real job runner on the world's store (core/ffi's deviceScheduler
// in production): the runner's refusals read as the router's.
type vectorScheduler struct{ runner *jobs.Runner }

func newVectorScheduler(w *world) vectorScheduler {
	return vectorScheduler{runner: jobs.New(jobs.Config{Store: w.db, Now: w.clock.Now, DeviceJobs: w.setup.DeviceJobs})}
}

func vectorSchedulerError(err error) error {
	var refusal *jobs.Refusal
	switch {
	case errors.As(err, &refusal):
		return &router.Refusal{Message: refusal.Message}
	case errors.Is(err, jobs.ErrNeedsSync):
		return router.ErrNeedsSync
	}
	return err
}

func (v vectorScheduler) Schedule(ctx context.Context, job router.DeviceSchedule) (sqlite.Job, bool, error) {
	request := jobs.ScheduleRequest{ID: job.JobID, Kind: job.Kind, AccountID: job.Account, DueAt: job.DueAt, ExpectedSourceGeneration: job.Generation,
		UndoSend: job.UndoSend, FollowUp: job.FollowUp}
	if s := job.Snooze; s != nil {
		request.Snooze = &jobs.SnoozeRequest{MessageID: s.MessageID, Subject: s.Subject, Sender: s.Sender, Mode: s.Mode, ConversationKey: s.ConversationKey,
			OwnAddresses: s.OwnAddresses}
	}
	stored, created, err := v.runner.Schedule(ctx, request)
	return stored, created, vectorSchedulerError(err)
}

func (v vectorScheduler) Reschedule(ctx context.Context, account, jobID string, due time.Time) (sqlite.Job, bool, error) {
	job, changed, err := v.runner.Reschedule(ctx, account, jobID, due)
	return job, changed, vectorSchedulerError(err)
}

func (v vectorScheduler) Cancel(ctx context.Context, account, jobID string) (bool, string, error) {
	return v.runner.Cancel(ctx, jobID)
}

func (v vectorScheduler) Jobs(ctx context.Context, account, kind string) ([]sqlite.Job, error) {
	listed, err := v.runner.DeviceJobsOf(ctx, account, kind)
	sort.SliceStable(listed, func(i, j int) bool { return listed[i].DueAt.Before(listed[j].DueAt) })
	return listed, err
}
