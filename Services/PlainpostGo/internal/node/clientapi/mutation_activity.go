package clientapi

import (
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	wire "github.com/allhappy-labs/plainpost/services/protocol/activity"
)

// PlanActivity names, for the activity log, each object a verified signed operation
// changes and what it does to it. It reads bytes Preflight already accepted; it checks
// no signature.
func (verifier *mutationVerifier) PlanActivity(canonical []byte) ([]mutation.ActivityItem, error) {
	operation, err := decodeCanonicalMutationOperation(canonical)
	if err != nil {
		return nil, err
	}
	return operationActivity(operation.Unsigned)
}

var _ mutation.ActivityPlanner = (*mutationVerifier)(nil)

// operationActivity is the activity of an operation: one item per message for the
// message operations (two actions for a set_labels that adds and removes), one for a
// draft or a scheduled job. Action names follow the action contract (agent-actions
// design §2.4) where it has one; delete is the node-sync variant's own name, and the
// scheduled-job operations are job.schedule, job.update and job.cancel.
func operationActivity(unsigned UnsignedOperation) ([]mutation.ActivityItem, error) {
	variant := unsigned.Variant
	logical := unsigned.LogicalMailboxID
	messages := func(action string) []mutation.ActivityItem {
		items := make([]mutation.ActivityItem, len(variant.MessageIDs))
		for index, id := range variant.MessageIDs {
			items[index] = mutation.ActivityItem{Action: action, Target: wire.Target{Kind: "message", ID: id, LogicalMailboxID: logical}}
		}
		return items
	}
	one := func(action, kind, id string) []mutation.ActivityItem {
		return []mutation.ActivityItem{{Action: action, Target: wire.Target{Kind: kind, ID: id, LogicalMailboxID: logical}}}
	}
	switch variant.Kind {
	case "set_read":
		if variant.Read != nil && *variant.Read {
			return messages("mail.mark_read"), nil
		}
		return messages("mail.mark_unread"), nil
	case "set_flagged":
		if variant.Flagged != nil && *variant.Flagged {
			return messages("mail.flag"), nil
		}
		return messages("mail.unflag"), nil
	case "archive":
		return messages("mail.archive"), nil
	case "delete":
		return messages("mail.delete"), nil
	case "move":
		return messages("mail.move"), nil
	case "set_labels":
		var items []mutation.ActivityItem
		if len(variant.AddLabelIDs) > 0 {
			items = append(items, messages("mail.label_add")...)
		}
		if len(variant.RemoveLabelIDs) > 0 {
			items = append(items, messages("mail.label_remove")...)
		}
		return items, nil
	case "save_draft":
		if variant.ExpectedRevision == "0" {
			return one("draft.create", "draft", variant.DraftID), nil
		}
		return one("draft.update", "draft", variant.DraftID), nil
	case "delete_draft":
		return one("draft.delete", "draft", variant.DraftID), nil
	case "send":
		return one("draft.send", "draft", variant.DraftID), nil
	case "schedule_job":
		return one("job.schedule", "scheduled_job", variant.JobID), nil
	case "update_scheduled_job":
		return one("job.update", "scheduled_job", variant.JobID), nil
	case "cancel_scheduled_job":
		return one("job.cancel", "scheduled_job", variant.JobID), nil
	default:
		return nil, mutation.ErrInvalidRequest
	}
}
