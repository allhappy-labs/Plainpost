// Package wire holds the Node client's wire types and codecs (phase 6 plan, decision 2).
//
// This file is P6-sw's scheduled-job codecs: the scheduled-job read (/v1/scheduled-jobs/read) and the schedule_job
// and cancel_scheduled_job mutation variants the snooze hand-off signs. They are the Node's clientapi shapes
// (internal/node/clientapi: scheduled_jobs_wire.go), checked against nodetest's fake Node and the node-sync-v1
// schema. The account catalog is accounts.go's (over wire/mailmode's reader), the feature list mailmode's
// ReadNodeCapabilitiesV1, and the mutation envelope and problems mutation.go's.
package wire

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The node-sync kinds this file reads and writes.
const (
	ScheduledJobsReadRequestKind = "node-sync.scheduled-jobs-read-request.v1"
	ScheduledJobsResultKind      = "node-sync.scheduled-jobs-result.v1"

	// SnoozeCapability is the feature the Node lists when its snooze worker runs (Swift SyncNodeFeature.snooze).
	SnoozeCapability = "snooze.v1"
	// SnoozeReturnJobKind is the Node's job kind for a snooze or a Remind Me return (NodeScheduledJobKind).
	SnoozeReturnJobKind = "snooze_return"
)

func invalid(what string) error { return fmt.Errorf("%w: %s", ErrInvalid, what) }

// ScheduledJob is one job of a scheduled-job read.
type ScheduledJob struct {
	ID      string
	Kind    string
	DueAt   time.Time
	Payload []byte
	// PayloadBytes and PayloadDigest (its SHA-256) are a bulk_mail job's summary, listed instead of its payload to a
	// client that names handshake.BulkMailListingSummary (#46; Payload is then nil). A payload's size otherwise.
	PayloadBytes  int
	PayloadDigest []byte
	// State is the Node's job state: scheduled while it waits.
	State string
	// LateBySeconds is how late the Node began it (nil: it didn't say); LastError its last run's error ("": none).
	LateBySeconds *int64
	LastError     string
}

// JobScheduled is the state of a job that hasn't run, been cancelled or failed.
const JobScheduled = "scheduled"

var (
	jobIDPattern   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	jobKindPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

// ValidJobID is node-sync-v1's scheduledJobIdentifier.
func ValidJobID(id string) bool { return jobIDPattern.MatchString(id) }

// EncodeScheduledJobsRead is POST /v1/scheduled-jobs/read's body.
func EncodeScheduledJobsRead(logical identity.LogicalMailboxID, jobKind string) ([]byte, error) {
	if !jobKindPattern.MatchString(jobKind) {
		return nil, invalid("job kind")
	}
	return canonicalJSON(struct {
		JobKind          string `json:"jobKind"`
		Kind             string `json:"kind"`
		LogicalMailboxID string `json:"logicalMailboxID"`
	}{jobKind, ScheduledJobsReadRequestKind, identity.EncodeLogicalMailboxID(logical)})
}

// DecodeScheduledJobs reads the scheduled-job read's answer.
func DecodeScheduledJobs(raw []byte) ([]ScheduledJob, error) {
	var w struct {
		Jobs []struct {
			DueAt         string  `json:"dueAt"`
			JobID         string  `json:"jobID"`
			JobKind       string  `json:"jobKind"`
			LastError     string  `json:"lastError"`
			LateBySeconds string  `json:"lateBySeconds"`
			Payload       *string `json:"payload"`
			PayloadBytes  *int    `json:"payloadBytes"`
			PayloadDigest *string `json:"payloadDigest"`
			State         string  `json:"state"`
		} `json:"jobs"`
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &w); err != nil || w.Kind != ScheduledJobsResultKind {
		return nil, invalid("scheduled jobs result")
	}
	jobs := make([]ScheduledJob, 0, len(w.Jobs))
	for _, item := range w.Jobs {
		due, err := time.Parse(time.RFC3339, item.DueAt)
		if err != nil || !ValidJobID(item.JobID) {
			return nil, invalid("scheduled job")
		}
		job := ScheduledJob{ID: item.JobID, Kind: item.JobKind, DueAt: due.UTC(), State: item.State, LastError: item.LastError}
		// Exactly one of the payload and a bulk_mail job's summary (payloadBytes with payloadDigest).
		switch {
		case item.Payload != nil && item.PayloadBytes == nil && item.PayloadDigest == nil:
			payload, err := base64.RawURLEncoding.Strict().DecodeString(*item.Payload)
			if err != nil {
				return nil, invalid("scheduled job payload")
			}
			job.Payload, job.PayloadBytes = payload, len(payload)
		case item.Payload == nil && item.PayloadBytes != nil && item.PayloadDigest != nil && item.JobKind == BulkMailJobKind:
			digest, err := base64.RawURLEncoding.Strict().DecodeString(*item.PayloadDigest)
			size := *item.PayloadBytes
			if err != nil || len(digest) != sha256.Size || size < nodesyncv1.PlatformScheduledJobPayloadBytesMinimum || size > nodesyncv1.PlatformScheduledJobPayloadBytesMaximum {
				return nil, invalid("scheduled job payload summary")
			}
			job.PayloadBytes, job.PayloadDigest = size, digest
		default:
			return nil, invalid("scheduled job payload")
		}
		// A decimal string (node-sync-v1's decimal); one this client can't read is left out, as Swift's reader does.
		if late, err := strconv.ParseInt(item.LateBySeconds, 10, 64); err == nil && late >= 0 {
			job.LateBySeconds = &late
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

// ScheduleJobVariant is a schedule_job operation variant's canonical JSON (node-sync-v1 scheduleJobOperation).
func ScheduleJobVariant(jobID, jobKind string, dueAt time.Time, payload []byte) ([]byte, error) {
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	if !ValidJobID(jobID) || !jobKindPattern.MatchString(jobKind) || len(encoded) < 3 || len(encoded) > nodesyncv1.SyncScheduledJobPayloadMaxLength {
		return nil, invalid("schedule_job")
	}
	return canonicalJSON(struct {
		DueAt   string `json:"dueAt"`
		JobID   string `json:"jobID"`
		JobKind string `json:"jobKind"`
		Kind    string `json:"kind"`
		Payload string `json:"payload"`
	}{dueAt.UTC().Truncate(time.Second).Format(time.RFC3339), jobID, jobKind, "schedule_job", encoded})
}

// CancelScheduledJobVariant is a cancel_scheduled_job operation variant's canonical JSON.
func CancelScheduledJobVariant(jobID string) ([]byte, error) {
	if !ValidJobID(jobID) {
		return nil, invalid("cancel_scheduled_job")
	}
	return canonicalJSON(struct {
		JobID string `json:"jobID"`
		Kind  string `json:"kind"`
	}{jobID, "cancel_scheduled_job"})
}
