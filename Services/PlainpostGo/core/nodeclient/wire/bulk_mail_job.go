package wire

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The bulk mail job read (#46; node-sync-v1 bulkMailJobReadRequest / bulkMailJobResult, POST /v1/bulk-mail-jobs/read):
// a core bulk intent's job on the Node and how each of its messages ended. The Node lists it once it takes core bulk
// intents (BulkMailIntentsCapability, core/policy/schedule).

const (
	BulkMailJobReadRequestKind = "node-sync.bulk-mail-job-read-request.v1"
	BulkMailJobResultKind      = "node-sync.bulk-mail-job-result.v1"
	// BulkMailJobReadPath is the read's route.
	BulkMailJobReadPath = "/v1/bulk-mail-jobs/read"
	// BulkMailJobKind is the Node's job kind of a bulk change.
	BulkMailJobKind = "bulk_mail"
)

// A message's outcome in a bulk mail job.
const (
	BulkMessageQueued  = "queued"
	BulkMessageDone    = "done"
	BulkMessageFailed  = "failed"
	BulkMessageSkipped = "skipped"
)

// BulkMailJob is a bulk mail job as the Node reads it: its scheduler state (scheduled, running, done, failed,
// cancelled) and, once its first run queued them, each payload message's outcome by Node message ID.
type BulkMailJob struct {
	JobID    string
	State    string
	Outcomes map[string]string
}

// EncodeBulkMailJobRead is the read's body.
func EncodeBulkMailJobRead(logical identity.LogicalMailboxID, jobID string) ([]byte, error) {
	if !validRecordIdentifier(jobID) {
		return nil, invalid("bulk mail job ID")
	}
	return canonicalJSON(struct {
		JobID            string `json:"jobID"`
		Kind             string `json:"kind"`
		LogicalMailboxID string `json:"logicalMailboxID"`
	}{jobID, BulkMailJobReadRequestKind, identity.EncodeLogicalMailboxID(logical)})
}

type bulkMailJobResultWire struct {
	JobID    string `json:"jobID"`
	Kind     string `json:"kind"`
	Messages []struct {
		MessageID string `json:"messageID"`
		Outcome   string `json:"outcome"`
	} `json:"messages"`
	State string `json:"state"`
}

// DecodeBulkMailJob reads the read's answer strictly: the schema's members only, a known state and outcome, each
// message once, at most PlatformBulkMailJobResultMessagesMaxItems.
func DecodeBulkMailJob(raw []byte) (BulkMailJob, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var w bulkMailJobResultWire
	if err := decoder.Decode(&w); err != nil || decoder.More() || w.Kind != BulkMailJobResultKind || !validRecordIdentifier(w.JobID) ||
		w.Messages == nil || len(w.Messages) > nodesyncv1.PlatformBulkMailJobResultMessagesMaxItems {
		return BulkMailJob{}, invalid("bulk mail job result")
	}
	known := false
	for _, state := range nodesyncv1.PlatformBulkMailJobResultStateValues() {
		known = known || state == w.State
	}
	if !known {
		return BulkMailJob{}, invalid("bulk mail job state")
	}
	job := BulkMailJob{JobID: w.JobID, State: w.State, Outcomes: make(map[string]string, len(w.Messages))}
	for _, message := range w.Messages {
		switch message.Outcome {
		case BulkMessageQueued, BulkMessageDone, BulkMessageFailed, BulkMessageSkipped:
		default:
			return BulkMailJob{}, invalid("bulk mail message outcome")
		}
		if message.MessageID == "" || len(message.MessageID) > 512 || !utf8.ValidString(message.MessageID) ||
			bytes.IndexByte([]byte(message.MessageID), 0) >= 0 {
			return BulkMailJob{}, invalid("bulk mail message ID")
		}
		if _, twice := job.Outcomes[message.MessageID]; twice {
			return BulkMailJob{}, invalid("bulk mail message listed twice")
		}
		job.Outcomes[message.MessageID] = message.Outcome
	}
	return job, nil
}
