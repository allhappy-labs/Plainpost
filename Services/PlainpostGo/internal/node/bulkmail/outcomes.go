package bulkmail

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A payload message's outcome in a bulk-mail-job read (#46, node-sync.bulk-mail-job-result.v1).
const (
	// OutcomeQueued: the message's action hasn't ended.
	OutcomeQueued = "queued"
	// OutcomeDone: the action landed (or the message was gone by then: nothing was left to change).
	OutcomeDone = "done"
	// OutcomeFailed: the provider refused it or its attempts ran out.
	OutcomeFailed = "failed"
	// OutcomeSkipped: the first run queued nothing for it: the job's mailbox doesn't hold it.
	OutcomeSkipped = "skipped"
)

// MessageOutcome is one payload message and how its change ended.
type MessageOutcome struct {
	MessageID string
	Outcome   string
}

// JobRead is a bulk_mail job's state and, once its first run queued them, its messages' outcomes.
type JobRead struct {
	State    string
	Messages []MessageOutcome
}

// ReadJob is what a bulk-mail-job read answers for row (postgres BulkMailJob). Messages is empty until the first
// run queued its actions; after that it lists every payload message once, in payload order: queued while its
// action hasn't ended, done, failed, or skipped when no action was queued for it. A job done without queueing
// anything (no payload message is in its mailbox) lists them all skipped; one that failed before it could queue
// (its attempts ran out) lists them all failed. A cancelled job never ran: it lists none. A sweep names no
// messages, so its read lists none either: the job's state is its outcome.
func ReadJob(row postgres.BulkMailJobRow) (JobRead, error) {
	payload, err := ParsePayload(row.Payload)
	if err != nil {
		return JobRead{}, errUnreadable
	}
	read := JobRead{State: row.State, Messages: []MessageOutcome{}}
	if payload.Sweep != nil || !firstRunEnded(row) {
		return read, nil
	}
	byMessage := make(map[string]string, len(row.Actions))
	for _, action := range row.Actions {
		// One action per message; a later row (none today) would be the current one.
		byMessage[action.MessageID] = actionOutcome(action.State)
	}
	read.Messages = make([]MessageOutcome, len(payload.MessageIDs))
	unqueued := OutcomeSkipped
	if len(row.Actions) == 0 && row.State == "failed" {
		unqueued = OutcomeFailed
	}
	for index, id := range payload.MessageIDs {
		outcome, queued := byMessage[id]
		if !queued {
			outcome = unqueued
		}
		read.Messages[index] = MessageOutcome{MessageID: id, Outcome: outcome}
	}
	return read, nil
}

// firstRunEnded says whether the job's first run queued its actions: some were queued, or the job finished (a
// run that queued nothing finishes it at once).
func firstRunEnded(row postgres.BulkMailJobRow) bool {
	if len(row.Actions) > 0 {
		return true
	}
	return row.State == "done" || row.State == "failed"
}

func actionOutcome(state string) string {
	switch state {
	case "done":
		return OutcomeDone
	case "failed":
		return OutcomeFailed
	default:
		return OutcomeQueued
	}
}

// JobStore is (*postgres.Repository).BulkMailJob.
type JobStore interface {
	BulkMailJob(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, jobID string) (postgres.BulkMailJobRow, error)
}

var _ JobStore = (*postgres.Repository)(nil)
