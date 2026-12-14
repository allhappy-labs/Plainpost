package ffi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Issue #82 (core-account-registry design CR-9, CR-10): Apply to Existing and Block's existing mail run in the core.
// ApplyRuleToExisting starts (or finds) a rule revision's run and runs its device items; a Node account's matches go
// to its Node as one mail_rule_apply.v1 request through the core's user-record outbox, held for the Undo window;
// CancelRuleRun is Undo; MailRuleRunStatus reads a run; ImportMailRuleRuns takes the app DB's runs over once. A run
// the process left part done is finished at the writer's open (startRuleRuns). Protocol/mail-rules-v1 apply-v1 pins
// the behaviour on the store (core/engine/device); calls-rules.json the messages.
func init() {
	registerSubmit(submitSpec{Kind: api.ApplyRuleToExistingKind, Has: func(r api.Request) bool { return r.ApplyRuleToExisting != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.applyRuleToExisting(c.requestContext(ctx), *request.ApplyRuleToExisting)
		},
	})
	registerBounds("applyRuleToExisting", func(r api.Request, b *bounds) {
		if a := r.ApplyRuleToExisting; a != nil && a.AvailableAt != nil && !(*a.AvailableAt >= 0) {
			b.problems = append(b.problems, fmt.Errorf("availableAt %v is below 0", *a.AvailableAt))
		}
	})
	registerSubmit(submitSpec{Kind: api.CancelRuleRunKind, Has: func(r api.Request) bool { return r.CancelRuleRun != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.cancelRuleRun(c.requestContext(ctx), *request.CancelRuleRun)
		},
	})
	registerBounds("cancelRuleRun", func(r api.Request, b *bounds) {
		if a := r.CancelRuleRun; a != nil {
			b.text("runID", a.RunID, api.CancelRuleRunRunIDMinLength, api.CancelRuleRunRunIDMaxLength)
			if a.Now != nil && !(*a.Now >= 0) {
				b.problems = append(b.problems, fmt.Errorf("now %v is below 0", *a.Now))
			}
		}
	})
	registerRead(readSpec{Kind: api.MailRuleRunStatusKind, Has: func(r api.Request) bool { return r.MailRuleRunStatus != nil },
		Uncancelled: always, // one run's items
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			state, err := ruleRunState(ctx, db, r.MailRuleRunStatus.RunID)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{MailRuleRunStatusResult: &api.MailRuleRunStatusResult{Run: state}}, nil
		},
	})
	registerBounds("mailRuleRunStatus", func(r api.Request, b *bounds) {
		if a := r.MailRuleRunStatus; a != nil {
			b.text("runID", a.RunID, api.MailRuleRunStatusRunIDMinLength, api.MailRuleRunStatusRunIDMaxLength)
		}
	})
	registerSubmit(submitSpec{Kind: api.ImportMailRuleRunsKind, Has: func(r api.Request) bool { return r.ImportMailRuleRuns != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			defer c.useStore()()
			return c.importMailRuleRuns(c.requestContext(ctx), *request.ImportMailRuleRuns)
		},
	})
	registerBounds("importMailRuleRuns", func(r api.Request, b *bounds) {
		a := r.ImportMailRuleRuns
		if a == nil {
			return
		}
		b.items("runs", len(a.Runs), 0, api.ImportMailRuleRunsRunsMaxItems)
		for _, run := range a.Runs {
			b.text("runs[].runID", run.RunID, api.MailRuleRunImportRunIDMinLength, api.MailRuleRunImportRunIDMaxLength)
			b.text("runs[].ruleID", run.RuleID, api.MailRuleRunImportRuleIDMinLength, api.MailRuleRunImportRuleIDMaxLength)
			b.number("runs[].totalItems", run.TotalItems, api.MailRuleRunImportTotalItemsMinimum, unboundedNumber)
			b.number("runs[].enqueuedItems", run.EnqueuedItems, api.MailRuleRunImportEnqueuedItemsMinimum, unboundedNumber)
			b.optionalText("runs[].nodeID", run.NodeID, api.MailRuleRunImportNodeIDMinLength, api.MailRuleRunImportNodeIDMaxLength)
			b.optionalText("runs[].requestJSON", run.RequestJSON, api.MailRuleRunImportRequestJSONMinLength, api.MailRuleRunImportRequestJSONMaxLength)
			b.optionalText("runs[].operationID", run.OperationID, api.MailRuleRunImportOperationIDMinLength, api.MailRuleRunImportOperationIDMaxLength)
			if !(run.CreatedAt >= 0) || (run.AvailableAt != nil && !(*run.AvailableAt >= 0)) {
				b.problems = append(b.problems, errors.New("runs[]: a time below 0"))
			}
		}
	})
}

// requestContext is a request's context: a call has none (nil), so it runs under the core's, as dispatchMail's.
func (c *core) requestContext(ctx context.Context) context.Context {
	if ctx == nil {
		return c.ctx
	}
	return ctx
}

// writerStore is the writer's store, or a forbidden answer on a reader core.
func (c *core) writerStore(kind string) (*device.Engine, *sqlite.DB, *api.ResponseEnvelope) {
	if c.sync.engine == nil || c.sync.store == nil {
		response := errorResponse(api.CoreErrorCodeForbidden, kind+" needs a writer core")
		return nil, nil, &response
	}
	return c.sync.engine, c.sync.store, nil
}

func (c *core) applyRuleToExisting(ctx context.Context, r api.ApplyRuleToExisting) api.ResponseEnvelope {
	engine, db, refused := c.writerStore(api.ApplyRuleToExistingKind)
	if refused != nil {
		return *refused
	}
	rule, err := ruleFromRecord(r.Rule)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "the rule isn't a mail_rule.v1 record this version reads")
	}
	request := device.ApplyRequest{Rule: rule, NodeAccounts: r.NodeAccounts, Now: time.Now()}
	if r.AvailableAt != nil && *r.AvailableAt > 0 {
		request.AvailableAt = secondsTime(*r.AvailableAt)
	}
	outcome, err := device.ApplyRule(ctx, db, request)
	refusal := func(kind api.MailRuleRunResultRefusal) api.ResponseEnvelope {
		return okResponse(api.Result{MailRuleRunResult: &api.MailRuleRunResult{Refusal: &kind, Skipped: []api.MailRuleSkippedAccount{}}})
	}
	switch {
	case errors.Is(err, device.ErrRuleChanged):
		return refusal(api.MailRuleRunResultRefusalRuleChanged)
	case errors.Is(err, device.ErrDifferentNodes):
		return refusal(api.MailRuleRunResultRefusalDifferentNodes)
	case errors.Is(err, device.ErrNodeUnnamed):
		return refusal(api.MailRuleRunResultRefusalNodeUnnamed)
	case err != nil && outcome.RunID == "":
		return mailErrorResponse(err)
	case err != nil:
		// The run is written; what didn't run is finished at the next open.
		c.log(api.LogEventLevelWarning, "apply rule to existing: "+err.Error(), "")
	}
	c.afterRuleRun(engine, outcome.RunResult)
	if outcome.NodeRequest {
		c.requestUserRecordPassAt(request.AvailableAt)
	}
	state, err := ruleRunState(ctx, db, outcome.RunID)
	if err != nil {
		return mailErrorResponse(err)
	}
	result := &api.MailRuleRunResult{Run: &state, Existing: outcome.Existing, Skipped: []api.MailRuleSkippedAccount{}}
	for _, s := range outcome.Skipped {
		result.Skipped = append(result.Skipped, api.MailRuleSkippedAccount{AccountID: s.AccountID, Reason: api.FeatureReason(s.Reason)})
	}
	return okResponse(api.Result{MailRuleRunResult: result})
}

// afterRuleRun: the jobs the items queued run now (or at their window's end), and the views hear of the changes.
func (c *core) afterRuleRun(engine *device.Engine, result device.RunResult) {
	engine.KickJournal()
	if result.Seq > 0 {
		for _, account := range result.AccountIDs {
			c.emitMailboxChanged(account, "", result.Seq)
		}
	}
}

func (c *core) cancelRuleRun(ctx context.Context, r api.CancelRuleRun) api.ResponseEnvelope {
	_, db, refused := c.writerStore(api.CancelRuleRunKind)
	if refused != nil {
		return *refused
	}
	now := float64(time.Now().UnixNano()) / 1e9
	if r.Now != nil {
		now = *r.Now
	}
	cancelled, err := db.CancelRuleRun(ctx, r.RunID, now)
	if errors.Is(err, sqlite.ErrRuleRunNotFound) {
		return errorResponse(api.CoreErrorCodeNotFound, "No mail rule run has this ID.")
	}
	if err != nil {
		return mailErrorResponse(err)
	}
	if cancelled.Seq > 0 {
		for _, account := range cancelled.AccountIDs {
			c.emitMailboxChanged(account, "", cancelled.Seq)
		}
	}
	if cancelled.NodeDelete {
		c.requestUserRecordPass() // a request already on its way: its delete goes now
	}
	return okResponse(api.Result{MailRuleRunCancelled: &api.MailRuleRunCancelled{Restored: int64(cancelled.Restored),
		AlreadyMoved: int64(cancelled.AlreadyMoved), MayHaveMoved: int64(cancelled.MayHaveMoved)}})
}

func (c *core) importMailRuleRuns(ctx context.Context, r api.ImportMailRuleRuns) api.ResponseEnvelope {
	_, db, refused := c.writerStore(api.ImportMailRuleRunsKind)
	if refused != nil {
		return *refused
	}
	runs := make([]sqlite.RuleRunImport, 0, len(r.Runs))
	for _, run := range r.Runs {
		in := sqlite.RuleRunImport{RunID: run.RunID, RuleID: run.RuleID, CreatedAt: run.CreatedAt, Total: run.TotalItems,
			Enqueued: run.EnqueuedItems, NodeID: deref(run.NodeID), OperationID: deref(run.OperationID),
			Delete: run.Deleted != nil && *run.Deleted}
		if run.RequestJSON != nil {
			in.Request = []byte(*run.RequestJSON)
		}
		if run.AvailableAt != nil {
			in.AvailableAt = *run.AvailableAt
		}
		runs = append(runs, in)
	}
	imported, err := db.ImportRuleRuns(ctx, runs)
	if err != nil {
		return mailErrorResponse(err)
	}
	c.requestUserRecordPass()
	c.scheduleHeldUserRecordPass(ctx, db)
	return okResponse(api.Result{ImportMailRuleRunsResult: &api.ImportMailRuleRunsResult{Imported: imported}})
}

// ruleRunState is a run as MailRuleRunState answers it.
func ruleRunState(ctx context.Context, db *sqlite.DB, runID string) (api.MailRuleRunState, error) {
	status, err := db.ReadRuleRunStatus(ctx, runID)
	if errors.Is(err, sqlite.ErrRuleRunNotFound) {
		return api.MailRuleRunState{}, notFound("No mail rule run has this ID.")
	}
	if err != nil {
		return api.MailRuleRunState{}, err
	}
	run := status.Run
	out := api.MailRuleRunState{RunID: run.ID, RuleID: run.RuleID, State: api.MailRuleRunStateState(run.State),
		MessageIDs: make([]string, 0, len(status.Items)), TotalItems: run.Total, EnqueuedItems: run.Enqueued,
		CompletedItems: int64(status.Completed), FailedItems: int64(status.Failed)}
	for _, item := range status.Items {
		out.MessageIDs = append(out.MessageIDs, item.MessageID)
	}
	if run.AvailableAt > 0 {
		available := run.AvailableAt
		out.AvailableAt = &available
	}
	if run.NodeID != "" {
		node := run.NodeID
		out.NodeID = &node
	}
	return out, nil
}

// requestUserRecordPass asks every Node's user-record sync to run at its next chance, and wakes the Node clients'
// loop so that chance is now.
func (c *core) requestUserRecordPass() {
	c.userRecordEngine().RequestSync()
	if n := c.existingNodeClients(); n != nil {
		n.nudge.Notify()
	}
}

// requestUserRecordPassAt is requestUserRecordPass once at has passed (a held change's window end), or now.
func (c *core) requestUserRecordPassAt(at time.Time) {
	wait := time.Until(at)
	if at.IsZero() || wait <= 0 {
		c.requestUserRecordPass()
		return
	}
	time.AfterFunc(wait+50*time.Millisecond, func() {
		if c.ctx.Err() == nil {
			c.requestUserRecordPass()
		}
	})
}

// scheduleHeldUserRecordPass asks for a pass when the earliest held change's window ends.
func (c *core) scheduleHeldUserRecordPass(ctx context.Context, db *sqlite.DB) {
	end, ok, err := db.HeldUserRecordChangeEnd(ctx, float64(time.Now().UnixNano())/1e9)
	if err != nil || !ok {
		return
	}
	c.requestUserRecordPassAt(secondsTime(end))
}

// startRuleRuns finishes, in the background, the runs a crash left with device items to run, and asks for a pass
// when a held Node request's window ends (the writer's open).
func (c *core) startRuleRuns(db *sqlite.DB) {
	c.inflight.Add(1)
	go func() {
		defer c.inflight.Done()
		defer func() {
			if r := recover(); r != nil {
				c.fault("rule runs", r, "")
			}
		}()
		release := c.useStore()
		defer release()
		if c.sync.store != db || c.sync.engine == nil {
			return
		}
		engine := c.sync.engine
		c.scheduleHeldUserRecordPass(c.ctx, db)
		unfinished, err := db.UnfinishedRuleRuns(c.ctx)
		if err != nil {
			if c.ctx.Err() == nil {
				c.log(api.LogEventLevelWarning, "rule runs: "+err.Error(), "")
			}
			return
		}
		for _, runID := range unfinished {
			if c.ctx.Err() != nil {
				return
			}
			result, err := device.ResumeRuleRun(c.ctx, db, runID)
			if err != nil {
				if c.ctx.Err() == nil {
					c.log(api.LogEventLevelWarning, "rule runs: "+runID+": "+err.Error(), "")
				}
				continue
			}
			c.afterRuleRun(engine, result)
		}
	}()
}

// acknowledgeRuleApplyRequests is the Node's acknowledgement of mail_rule_apply.v1 changes: its puts' runs are out
// of Undo's reach, so their Junk moves show here now (device.ShowNodeRuleRuns), as an ordinary Node move does.
func acknowledgeRuleApplyRequests(ctx context.Context, c *core, db *sqlite.DB, node sqlite.UserRecordNode, operationIDs []string) error {
	runs, err := db.RuleApplyRequestsOf(ctx, operationIDs)
	if err != nil {
		return err
	}
	if err := db.AcknowledgeUserRecordChanges(ctx, node, rules.ApplyRecordKind, operationIDs); err != nil {
		return err
	}
	if len(runs) == 0 {
		return nil
	}
	shown, err := device.ShowNodeRuleRuns(ctx, db, runs, time.Now())
	if err != nil {
		// The runs are acknowledged; their mail shows moved once the Node's moves arrive.
		c.log(api.LogEventLevelWarning, "rule runs: show the Node's moves: "+err.Error(), "")
		return nil
	}
	for _, account := range shown.AccountIDs {
		c.emitMailboxChanged(account, "", shown.Seq)
	}
	return nil
}

// secondsTime is a host's seconds as a time.
func secondsTime(seconds float64) time.Time {
	whole, frac := math.Modf(seconds)
	return time.Unix(int64(whole), int64(frac*1e9))
}
