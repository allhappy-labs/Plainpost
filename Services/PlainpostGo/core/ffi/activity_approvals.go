package ffi

import (
	"context"
	"encoding/json"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
)

// The approval queue in the activity log (agent-actions #71 with TF-14, #24). AnswerActionApproval is a mutation
// whose actor is the person who answered (answeredBy). Its entries: one approval.approve or approval.deny per
// account the held change targets, as the person's, on target kind approval (the approval ID); and, when the
// approval ran the change now, the run's per-message entries as the proposer's (the agent, under its grant), the
// same entries its PerformAction would have written. A repeated answer (the record answered before it) writes
// nothing, so a retry logs no second approval and no second run; an expired approval writes nothing.

func recordAnswerActionApproval(ctx context.Context, db *sqlite.DB, request api.Request) activityFinish {
	answer := request.AnswerActionApproval
	before, err := db.ActionApproval(ctx, answer.ApprovalID)
	if err != nil || before == nil || before.State != sqlite.ApprovalWaiting || before.Result != nil {
		return nil
	}
	var proposer api.ActionActor
	if json.Unmarshal([]byte(before.Actor), &proposer) != nil {
		return nil
	}
	var held struct {
		MessageIDs []string `json:"messageIDs"`
	}
	_ = json.Unmarshal([]byte(before.Action), &held)
	owners := activityMessageOwners(ctx, db, held.MessageIDs...)
	accounts := append([]string(nil), before.AccountIDs...)
	return func(response api.ResponseEnvelope) []activityItem {
		if !response.Ok || response.Result == nil || response.Result.ActionApprovalAnswerResult == nil {
			return nil
		}
		approval := response.Result.ActionApprovalAnswerResult.Approval
		action, result := "", activity.ResultApplied
		switch approval.State {
		case api.ActionApprovalStateApproved:
			action = "approval.approve"
		case api.ActionApprovalStateRefused:
			// Approved, then refused when decided again (its targets gone, a source moved on, the grant revoked).
			action, result = "approval.approve", activity.ResultRejected
		case api.ActionApprovalStateDenied:
			action = "approval.deny"
		default:
			return nil
		}
		var items []activityItem
		for _, account := range accounts {
			items = append(items, activityItem{action: action, targetKind: "approval", targetID: approval.ApprovalID,
				accountID: account, result: result})
		}
		if ran := approval.Result; ran != nil && approval.State == api.ActionApprovalStateApproved {
			for _, item := range actionResultItems(ran, held.MessageIDs, owners) {
				item.actor = &proposer
				items = append(items, item)
			}
		}
		return items
	}
}
