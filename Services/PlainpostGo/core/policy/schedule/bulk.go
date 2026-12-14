package schedule

import (
	"bytes"
	"encoding/json"
	"errors"
)

// The pure deciders of a bulk_mail job (Spec E, E5): plain data in, a decision out. The Node's
// handler (internal/node/bulkmail) reads the job's move states and calls these;
// Protocol/scheduled-mail-v1/fixtures/bulk-decision-v1.json pins them (bulk_vector_test.go).

// A bulk_mail payload's actions. Mark read and mark unread came with the core's bulk intent (#46,
// bulk_mail_intents.v1): the Node queues a read-state change per message instead of a move.
const (
	BulkActionArchive    = "archive"
	BulkActionDelete     = "delete"
	BulkActionMove       = "move"
	BulkActionMarkRead   = "mark_read"
	BulkActionMarkUnread = "mark_unread"
)

// The bulk_mail payload's bounds (#46). A bulk_mail payload may hold BulkMaxPayloadBytes (every other job kind
// keeps the scheduler's 16 KiB), so a core bulk intent's message IDs go as one job: 160 KiB, base64url in the
// signed schedule_job, stays within the mutation request's 262144 canonical bytes with room for the envelope; BulkMaxMessages bounds the IDs
// one payload names, which is also how many outcomes one bulk-mail-job read lists.
const (
	BulkMaxPayloadBytes = 160 << 10
	BulkMaxMessages     = 5000
)

// BulkMailIntentsCapability is the feature a Node lists when it takes the core's bulk intents: a bulk_mail payload
// of up to BulkMaxPayloadBytes, the read-state actions, and POST /v1/bulk-mail-jobs/read's per-message outcomes.
const BulkMailIntentsCapability = "bulk_mail_intents.v1"

// BulkMarksSeen says whether action is a read-state change (and which way), not a move.
func BulkMarksSeen(action string) (seen, ok bool) {
	switch action {
	case BulkActionMarkRead:
		return true, true
	case BulkActionMarkUnread:
		return false, true
	}
	return false, false
}

// EncodeBulkMessagesPayload is a bulk_mail payload over messageIDs, as the core signs it: sorted keys, no escaped
// HTML characters, the IDs in the given order; destinationPath only for a move. It refuses what the Node would
// (an unknown action, a destination on anything but a move, no or duplicate IDs, more than BulkMaxMessages IDs,
// more than BulkMaxPayloadBytes).
func EncodeBulkMessagesPayload(action, destinationPath string, messageIDs []string) ([]byte, error) {
	switch action {
	case BulkActionArchive, BulkActionDelete, BulkActionMarkRead, BulkActionMarkUnread:
		if destinationPath != "" {
			return nil, errBulkPayload
		}
	case BulkActionMove:
		if destinationPath == "" {
			return nil, errBulkPayload
		}
	default:
		return nil, errBulkPayload
	}
	if len(messageIDs) == 0 || len(messageIDs) > BulkMaxMessages {
		return nil, errBulkPayload
	}
	seen := make(map[string]bool, len(messageIDs))
	for _, id := range messageIDs {
		if id == "" || seen[id] {
			return nil, errBulkPayload
		}
		seen[id] = true
	}
	payload := struct {
		Action          string   `json:"action"`
		DestinationPath string   `json:"destination_path,omitempty"`
		MessageIDs      []string `json:"message_ids"`
	}{action, destinationPath, messageIDs}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return nil, err
	}
	raw := bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
	if len(raw) > BulkMaxPayloadBytes {
		return nil, errBulkPayload
	}
	return raw, nil
}

var errBulkPayload = errors.New("schedule: not a bulk_mail payload the Node takes")

// BulkStep is what a bulk_mail run does next.
type BulkStep string

const (
	// BulkStepQueue: no move is queued yet (the first run): select the messages and queue a move each.
	BulkStepQueue BulkStep = "queue"
	// BulkStepWait: some move hasn't ended; look again in a tick, spending no attempt.
	BulkStepWait BulkStep = "wait"
	// BulkStepDone: every move landed (or there was nothing to move); sync the provider and finish.
	BulkStepDone BulkStep = "done"
	// BulkStepFailed: every move ended and some failed; sync the provider and fail with
	// bulkmail.FailureReason.
	BulkStepFailed BulkStep = "failed"
)

// DecideBulkRun is a run's step from the states of the moves the job queued (ingest action states:
// "done", "failed", anything else still running).
func DecideBulkRun(moveStates []string) BulkStep {
	if len(moveStates) == 0 {
		return BulkStepQueue
	}
	failed := false
	for _, state := range moveStates {
		switch state {
		case "done":
		case "failed":
			failed = true
		default:
			return BulkStepWait
		}
	}
	if failed {
		return BulkStepFailed
	}
	return BulkStepDone
}

// BulkAfterQueue is the step once the first run queued its moves: done at once when the
// selection was empty, otherwise wait for them.
func BulkAfterQueue(queued int) BulkStep {
	if queued == 0 {
		return BulkStepDone
	}
	return BulkStepWait
}

// BulkMoveDestination is where a queued move takes each message: Done to the Archive role,
// Trash to the Trash role, a move (Spam and Not Spam among them) to the payload's path.
// A read-state action has no destination ("", "").
func BulkMoveDestination(action, destinationPath string) (role, path string) {
	switch action {
	case BulkActionArchive:
		return "archive", ""
	case BulkActionDelete:
		return "trash", ""
	case BulkActionMarkRead, BulkActionMarkUnread:
		return "", ""
	default:
		return "", destinationPath
	}
}
