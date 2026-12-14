package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// P4-f1b: label and rule writes into the moved tables (MailLabelWrite, RecordRuleActions, MailRuleRunWrite). Local
// writes with no network: call or submit; writer only (dispatchMail).

func (c *core) mailLabelWrite(ctx context.Context, db *sqlite.DB, r api.MailLabelWrite) api.ResponseEnvelope {
	ops := make([]sqlite.LabelOp, 0, len(r.Ops))
	for _, op := range r.Ops {
		switch {
		case op.UpsertMailLabel != nil:
			l := op.UpsertMailLabel.Label
			ops = append(ops, sqlite.LabelOp{Upsert: &sqlite.LabelRow{ID: l.ID, Title: l.Title, NormalizedTitle: l.NormalizedTitle,
				Description: l.Description, SmartInboxEnabled: l.SmartInboxEnabled, AutoDone: l.AutoDone, ScopeAccountID: deref(l.ScopeAccountID),
				CreatedAt: l.CreatedAt, UpdatedAt: l.UpdatedAt}})
		case op.DeleteMailLabel != nil:
			ops = append(ops, sqlite.LabelOp{DeleteID: op.DeleteMailLabel.LabelID})
		case op.MergeMailLabel != nil:
			ops = append(ops, sqlite.LabelOp{Merge: &[2]string{op.MergeMailLabel.FromLabelID, op.MergeMailLabel.IntoLabelID}})
		case op.DropRuleLabels != nil:
			ops = append(ops, sqlite.LabelOp{DropRule: &sqlite.RuleLabelDrop{RuleID: op.DropRuleLabels.RuleID,
				LabelIDs: op.DropRuleLabels.LabelIDs, AllLabels: op.DropRuleLabels.LabelIDs == nil}})
		case op.ReplaceRuleLabels != nil:
			o := op.ReplaceRuleLabels
			ops = append(ops, sqlite.LabelOp{ReplaceRule: &sqlite.RuleLabelReplace{RuleID: o.RuleID, MessageID: o.MessageID, LabelIDs: o.LabelIDs}})
		default:
			return errorResponse(api.CoreErrorCodeInvalidRequest, "a MailLabelWrite op names no kind this core handles")
		}
	}
	result, err := db.ApplyLabelOpsFenced(ctx, ops, expectedSourceFence(r.ExpectedSource))
	if err != nil {
		return mailErrorResponse(err)
	}
	for _, account := range result.AccountIDs {
		c.emitMailboxChanged(account, "", result.Seq)
	}
	for _, op := range ops {
		if op.Upsert != nil && op.Upsert.AutoDone {
			c.nudgeAutoDone() // Auto Done turned on (or kept on): the label's mail since is looked at now
			break
		}
	}
	return okResponse(api.Result{Accepted: &api.Accepted{}})
}

// expectedSourceFence is a request's expectedSource as the store's fence (P6-e; nil: none).
func expectedSourceFence(expected *api.ExpectedMailSource) *sqlite.SourceFence {
	if expected == nil {
		return nil
	}
	return &sqlite.SourceFence{AccountID: expected.AccountID, Generation: expected.Generation}
}

// generationFence is a request's expectedSourceGeneration over its own account (P6-e; nil: none).
func generationFence(accountID string, generation *int64) *sqlite.SourceFence {
	if generation == nil {
		return nil
	}
	return &sqlite.SourceFence{AccountID: accountID, Generation: *generation}
}

func (c *core) recordRuleActions(ctx context.Context, engine *device.Engine, db *sqlite.DB, r api.RecordRuleActions) api.ResponseEnvelope {
	request := sqlite.RuleActionsRequest{MessageID: r.MessageID, AccountID: r.AccountID, SourceRuleIDs: r.SourceRuleIDs,
		JunkAvailable: r.JunkAvailable, Fence: generationFence(r.AccountID, r.ExpectedSourceGeneration)}
	if r.AvailableAt != nil {
		request.AvailableAt = *r.AvailableAt
	}
	for _, action := range r.Actions {
		request.Actions = append(request.Actions, string(action))
	}
	records, junkMissing, seq, err := db.RecordRuleActions(ctx, request)
	if err != nil {
		return mailErrorResponse(err)
	}
	// The jobs it queued run now (or at their availableAt): the journal's runner, not a sync pass.
	engine.KickJournal()
	if seq > 0 {
		c.emitMailboxChanged(r.AccountID, "", seq)
	}
	out := api.RuleActionsRecorded{Records: []api.RecordedRuleAction{}, JunkMissing: junkMissing}
	for _, record := range records {
		out.Records = append(out.Records, api.RecordedRuleAction{Action: api.MailRuleAction(record.Action), JobIDs: record.JobIDs})
	}
	return okResponse(api.Result{RuleActionsRecorded: &out})
}

func (c *core) mailRuleRunWrite(ctx context.Context, db *sqlite.DB, r api.MailRuleRunWrite) api.ResponseEnvelope {
	ops := make([]sqlite.RuleRunOp, 0, len(r.Ops))
	actions := func(values []api.MailRuleAction) []string {
		out := make([]string, 0, len(values))
		for _, v := range values {
			out = append(out, string(v))
		}
		return out
	}
	for _, op := range r.Ops {
		switch {
		case op.InsertRuleRunItems != nil:
			insert := &sqlite.RuleRunInsert{RunID: op.InsertRuleRunItems.RunID}
			for _, item := range op.InsertRuleRunItems.Items {
				insert.Items = append(insert.Items, sqlite.RuleRunItem{Ordinal: item.Ordinal, MessageID: item.MessageID,
					AccountID: item.AccountID, Actions: actions(item.Actions), State: string(item.State)})
			}
			ops = append(ops, sqlite.RuleRunOp{Insert: insert})
		case op.FinishRuleRunItem != nil:
			f := op.FinishRuleRunItem
			ops = append(ops, sqlite.RuleRunOp{Finish: &sqlite.RuleRunFinish{RunID: f.RunID, MessageID: f.MessageID, State: string(f.State),
				JobIDs: f.JobIDs, ErrorMessage: f.ErrorMessage}})
		case op.CancelNodeRuleRunItems != nil:
			ops = append(ops, sqlite.RuleRunOp{CancelNode: op.CancelNodeRuleRunItems.RunID})
		case op.CancelRuleRunItem != nil:
			o := op.CancelRuleRunItem
			ops = append(ops, sqlite.RuleRunOp{Cancel: &sqlite.RuleRunCancel{RunID: o.RunID, MessageID: o.MessageID,
				Actions: actions(o.Actions), JobIDs: o.JobIDs, Now: o.Now}})
		default:
			return errorResponse(api.CoreErrorCodeInvalidRequest, "a MailRuleRunWrite op names no kind this core handles")
		}
	}
	changed, accounts, seq, err := db.ApplyRuleRunOps(ctx, ops)
	if err != nil {
		return mailErrorResponse(err)
	}
	for _, account := range accounts {
		c.emitMailboxChanged(account, "", seq)
	}
	return okResponse(api.Result{MailRuleRunWritten: &api.MailRuleRunWritten{Changed: changed}})
}
