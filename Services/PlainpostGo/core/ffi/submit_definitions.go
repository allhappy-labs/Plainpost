package ffi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The definition writes (phase 6 plan, decision 14; P6-u2): DefinitionWrite (the rules, splits, overrides, reminder
// returns and notification policies the apps' Swift wrote into the app DB) and ImportUserRecords (a Direct device's
// one-time copy of them). Local writes: call or submit, writer only. The apps don't send them yet (P6-u3 switches
// them over); the sync (P6-u1) writes the same tables.

func init() {
	registerSubmit(submitSpec{Kind: api.DefinitionWriteKind, Has: func(r api.Request) bool { return r.DefinitionWrite != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.withDefinitionStore(ctx, api.DefinitionWriteKind, func(ctx context.Context, db *sqlite.DB) api.ResponseEnvelope {
				response := definitionWrite(ctx, db, *request.DefinitionWrite)
				if result := response.Result; result != nil && result.DefinitionWriteResult != nil && result.DefinitionWriteResult.Seq > 0 {
					c.userRecordEngine().RequestSync() // a changed definition waits for the Node (P6-u1)
				}
				return response
			})
		},
	})
	registerSubmit(submitSpec{Kind: api.ImportUserRecordsKind, Has: func(r api.Request) bool { return r.ImportUserRecords != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.withDefinitionStore(ctx, api.ImportUserRecordsKind, func(ctx context.Context, db *sqlite.DB) api.ResponseEnvelope {
				return importUserRecords(ctx, db, *request.ImportUserRecords)
			})
		},
	})
}

// withDefinitionStore answers with the writer's store held.
func (c *core) withDefinitionStore(ctx context.Context, kind string, answer func(context.Context, *sqlite.DB) api.ResponseEnvelope) api.ResponseEnvelope {
	if ctx == nil {
		ctx = c.ctx
	}
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, kind+" needs the writer core")
	}
	defer c.useStore()()
	if c.sync.store == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, kind+": the core's store isn't open")
	}
	return answer(ctx, c.sync.store)
}

func definitionWrite(ctx context.Context, db *sqlite.DB, w api.DefinitionWrite) api.ResponseEnvelope {
	ops := make([]sqlite.DefinitionOp, len(w.Ops))
	for i, op := range w.Ops {
		converted, err := definitionOp(op)
		if err != nil {
			return errorResponse(api.CoreErrorCodeInvalidRequest, fmt.Sprintf("ops[%d]: %v", i, err))
		}
		ops[i] = converted
	}
	changed, seq, err := db.ApplyDefinitionOps(ctx, ops)
	if err != nil {
		return definitionError(err)
	}
	return okResponse(api.Result{DefinitionWriteResult: &api.DefinitionWriteResult{Changed: changed, Seq: seq}})
}

// definitionOp is an op for the store; a record or split the store can't keep is refused here.
func definitionOp(op api.DefinitionOp) (sqlite.DefinitionOp, error) {
	switch {
	case op.PutMailRule != nil:
		rule, err := ruleFromRecord(op.PutMailRule.Rule)
		if err != nil {
			return sqlite.DefinitionOp{}, errors.New("the rule isn't a readable mail_rule.v1 record")
		}
		return sqlite.DefinitionOp{PutRule: &rule}, nil
	case op.DeleteMailRule != nil:
		return sqlite.DefinitionOp{DeleteRule: op.DeleteMailRule.RuleID}, nil
	case op.PutMailRuleStatus != nil:
		s := op.PutMailRuleStatus
		return sqlite.DefinitionOp{PutRuleStatus: &sqlite.RuleStatus{RuleID: s.RuleID, Revision: s.Revision, PayloadJSON: s.PayloadJSON}}, nil
	case op.PutInboxSplit != nil:
		split := triageSplit(op.PutInboxSplit.Split)
		return sqlite.DefinitionOp{PutSplit: &sqlite.StoredSplit{Split: split, UpdatedAt: op.PutInboxSplit.UpdatedAt}}, nil
	case op.DeleteInboxSplit != nil:
		return sqlite.DefinitionOp{DeleteSplit: op.DeleteInboxSplit.SplitID}, nil
	case op.MoveInboxSplit != nil:
		m := op.MoveInboxSplit
		return sqlite.DefinitionOp{MoveSplit: &sqlite.SplitMove{SplitID: m.SplitID, ToIndex: int(m.ToIndex), Now: m.Now}}, nil
	case op.SetSenderSplitOverride != nil:
		o := op.SetSenderSplitOverride
		return sqlite.DefinitionOp{SetOverride: &sqlite.StoredOverride{Address: o.Address, Target: o.Target, UpdatedAt: o.UpdatedAt}}, nil
	case op.ClearSenderSplitOverride != nil:
		return sqlite.DefinitionOp{ClearOverride: op.ClearSenderSplitOverride.Address}, nil
	case op.PutReminderReturn != nil:
		r := op.PutReminderReturn
		return sqlite.DefinitionOp{PutReturn: &sqlite.StoredReminderReturn{JobID: r.JobID, AccountID: r.AccountID,
			RFCMessageIDs: r.RfcMessageIDs, Subject: r.Subject, Sender: r.Sender, ReturnedAt: r.ReturnedAt}}, nil
	case op.MarkReminderReturnSeen != nil:
		s := op.MarkReminderReturnSeen
		return sqlite.DefinitionOp{MarkSeen: &sqlite.ReturnSeen{JobID: s.JobID, SeenAt: s.SeenAt}}, nil
	case op.SettleReminderAlerts != nil:
		return sqlite.DefinitionOp{SettleAlerts: op.SettleReminderAlerts.JobIDs}, nil
	case op.SetNotificationPolicy != nil:
		p := op.SetNotificationPolicy
		policy := ""
		if p.Policy != nil {
			policy = string(*p.Policy)
		}
		return sqlite.DefinitionOp{SetPolicy: &sqlite.NotificationPolicy{AccountID: p.AccountID, Policy: policy}}, nil
	}
	return sqlite.DefinitionOp{}, errors.New("an op names no kind this core handles")
}

func importUserRecords(ctx context.Context, db *sqlite.DB, i api.ImportUserRecords) api.ResponseEnvelope {
	records := make([]sqlite.UserRecord, len(i.Records))
	for n, r := range i.Records {
		records[n] = sqlite.UserRecord{Kind: r.RecordKind, RecordID: r.RecordID, Payload: []byte(r.PayloadJSON), AccountID: deref(r.AccountID)}
	}
	policies := make([]sqlite.NotificationPolicy, len(i.NotificationPolicies))
	for n, p := range i.NotificationPolicies {
		policies[n] = sqlite.NotificationPolicy{AccountID: p.AccountID, Policy: string(p.Policy)}
	}
	now := float64(time.Now().Unix())
	if i.Now != nil {
		now = *i.Now
	}
	var pending []sqlite.PendingUserRecordChange
	if i.PendingChanges != nil {
		pending = make([]sqlite.PendingUserRecordChange, len(i.PendingChanges))
		for n, c := range i.PendingChanges {
			pending[n] = sqlite.PendingUserRecordChange{Kind: c.RecordKind, RecordID: c.RecordID, OperationID: c.OperationID}
			if c.PayloadJSON != nil {
				pending[n].Payload = []byte(*c.PayloadJSON)
			}
		}
	}
	result, err := db.ImportUserRecordsWithPending(ctx, records, policies, pending, i.MarkImported != nil && *i.MarkImported, now)
	if err != nil {
		return definitionError(err)
	}
	out := &api.ImportUserRecordsResult{Outcomes: make([]api.ImportUserRecordsResultOutcomesItem, len(result.Outcomes)),
		Seq: result.Seq, ImportedAt: result.ImportedAt}
	for n, outcome := range result.Outcomes {
		out.Outcomes[n] = api.ImportUserRecordsResultOutcomesItem(outcome)
	}
	if result.PendingOutcomes != nil {
		out.PendingOutcomes = make([]api.ImportUserRecordsResultPendingOutcomesItem, len(result.PendingOutcomes))
		for n, outcome := range result.PendingOutcomes {
			out.PendingOutcomes[n] = api.ImportUserRecordsResultPendingOutcomesItem(outcome)
		}
	}
	return okResponse(api.Result{ImportUserRecordsResult: out})
}

func definitionError(err error) api.ResponseEnvelope {
	if errors.Is(err, sqlite.ErrInvalidDefinition) || errors.Is(err, rules.ErrInvalidRecord) {
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	return errorResponse(api.CoreErrorCodeInternal, err.Error())
}
