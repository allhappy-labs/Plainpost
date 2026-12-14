package clientapi

import (
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	scheduledJobsReadRequestKind = "node-sync.scheduled-jobs-read-request.v1"
	scheduledJobsResultKind      = "node-sync.scheduled-jobs-result.v1"
)

func isScheduledJobOperation(kind string) bool {
	return kind == scheduler.OperationSchedule || kind == scheduler.OperationUpdate || kind == scheduler.OperationCancel
}

func scheduledJobVariantWire(v OperationVariant) any {
	switch v.Kind {
	case "schedule_job":
		return scheduleJobVariantWire{DueAt: v.DueAt, JobID: v.JobID, JobKind: v.JobKind, Kind: v.Kind, Payload: base64.RawURLEncoding.EncodeToString(v.JobPayload)}
	case "update_scheduled_job":
		w := updateScheduledJobVariantWire{JobID: v.JobID, Kind: v.Kind}
		if v.DueAt != "" {
			due := v.DueAt
			w.DueAt = &due
		}
		if v.JobPayload != nil {
			payload := base64.RawURLEncoding.EncodeToString(v.JobPayload)
			w.Payload = &payload
		}
		return w
	default:
		return cancelScheduledJobVariantWire{JobID: v.JobID, Kind: v.Kind}
	}
}

type ScheduledJobsReadRequest struct {
	LogicalMailboxID identity.LogicalMailboxID
	JobKind          string
}

// ScheduledJob is one listed job: its payload, or for a bulk_mail job listed to a client that names
// handshake.BulkMailListingSummary, its summary instead (PayloadDigest set, Payload nil, #46).
type ScheduledJob struct {
	ID            string
	Kind          string
	DueAt         time.Time
	Payload       []byte
	PayloadBytes  int    // with PayloadDigest only: the payload's size
	PayloadDigest []byte // the payload's SHA-256 (a bulk_mail summary); nil when Payload is listed
	State         string
	LateBySeconds *int64
	LastError     string
}
type ScheduledJobsResult struct {
	Jobs []ScheduledJob
}

type scheduledJobsReadRequestWire struct {
	JobKind          string `json:"jobKind"`
	Kind             string `json:"kind"`
	LogicalMailboxID string `json:"logicalMailboxID"`
}
type scheduledJobWire struct {
	DueAt         string  `json:"dueAt"`
	JobID         string  `json:"jobID"`
	JobKind       string  `json:"jobKind"`
	LastError     *string `json:"lastError,omitempty"`
	LateBySeconds *string `json:"lateBySeconds,omitempty"`
	Payload       *string `json:"payload,omitempty"`
	PayloadBytes  *int    `json:"payloadBytes,omitempty"`
	PayloadDigest *string `json:"payloadDigest,omitempty"`
	State         string  `json:"state"`
}
type scheduledJobsResultWire struct {
	Jobs []scheduledJobWire `json:"jobs"`
	Kind string             `json:"kind"`
}

func DecodeScheduledJobsReadRequestV1(raw []byte) (ScheduledJobsReadRequest, error) {
	var w scheduledJobsReadRequestWire
	if err := decodePlatformFamily(raw, scheduledJobsReadRequestKind, &w); err != nil || !scheduler.ValidKind(w.JobKind) {
		return ScheduledJobsReadRequest{}, invalid("scheduled jobs read request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return ScheduledJobsReadRequest{}, err
	}
	return ScheduledJobsReadRequest{LogicalMailboxID: logical, JobKind: w.JobKind}, nil
}

func EncodeScheduledJobsReadRequestV1(v ScheduledJobsReadRequest) ([]byte, error) {
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil || !scheduler.ValidKind(v.JobKind) {
		return nil, invalid("scheduled jobs read request")
	}
	return encodePlatformFamily(scheduledJobsReadRequestKind, scheduledJobsReadRequestWire{JobKind: v.JobKind, Kind: scheduledJobsReadRequestKind, LogicalMailboxID: logical})
}

func DecodeScheduledJobsResultV1(raw []byte) (ScheduledJobsResult, error) {
	var w scheduledJobsResultWire
	if err := decodePlatformFamily(raw, scheduledJobsResultKind, &w); err != nil {
		return ScheduledJobsResult{}, invalid("scheduled jobs result")
	}
	result := ScheduledJobsResult{Jobs: make([]ScheduledJob, 0, len(w.Jobs))}
	for _, item := range w.Jobs {
		due, err := time.Parse(time.RFC3339, item.DueAt)
		if err != nil || !validTimestamp(item.DueAt) {
			return ScheduledJobsResult{}, invalid("scheduled job due")
		}
		job := ScheduledJob{ID: item.JobID, Kind: item.JobKind, DueAt: due.UTC(), State: item.State}
		// The schema holds exactly one of payload and the summary (payloadBytes with payloadDigest), the summary
		// for bulk_mail only.
		switch {
		case item.Payload != nil && item.PayloadBytes == nil && item.PayloadDigest == nil:
			payload, err := decodeBase64URL(*item.Payload)
			if err != nil {
				return ScheduledJobsResult{}, err
			}
			job.Payload = payload
		case item.Payload == nil && item.PayloadBytes != nil && item.PayloadDigest != nil && item.JobKind == scheduler.KindBulkMail:
			digest, err := decodeBase64URL(*item.PayloadDigest)
			if err != nil || len(digest) != sha256.Size {
				return ScheduledJobsResult{}, invalid("scheduled job payload digest")
			}
			job.PayloadBytes, job.PayloadDigest = *item.PayloadBytes, digest
		default:
			return ScheduledJobsResult{}, invalid("scheduled job payload")
		}
		if item.LastError != nil {
			job.LastError = *item.LastError
		}
		if item.LateBySeconds != nil {
			if !validDecimal(*item.LateBySeconds, true) {
				return ScheduledJobsResult{}, invalid("scheduled job lateness")
			}
			late, _ := strconv.ParseInt(*item.LateBySeconds, 10, 64)
			job.LateBySeconds = &late
		}
		result.Jobs = append(result.Jobs, job)
	}
	return result, nil
}

func EncodeScheduledJobsResultV1(v ScheduledJobsResult) ([]byte, error) {
	w := scheduledJobsResultWire{Jobs: make([]scheduledJobWire, 0, len(v.Jobs)), Kind: scheduledJobsResultKind}
	for _, job := range v.Jobs {
		item := scheduledJobWire{DueAt: job.DueAt.UTC().Format(time.RFC3339), JobID: job.ID, JobKind: job.Kind, State: job.State}
		if job.PayloadDigest != nil {
			if job.Kind != scheduler.KindBulkMail || len(job.PayloadDigest) != sha256.Size {
				return nil, invalid("scheduled job payload digest")
			}
			size, digest := job.PayloadBytes, base64.RawURLEncoding.EncodeToString(job.PayloadDigest)
			item.PayloadBytes, item.PayloadDigest = &size, &digest
		} else {
			payload := base64.RawURLEncoding.EncodeToString(job.Payload)
			item.Payload = &payload
		}
		if job.LastError != "" {
			reason := job.LastError
			item.LastError = &reason
		}
		if job.LateBySeconds != nil {
			late := strconv.FormatInt(*job.LateBySeconds, 10)
			item.LateBySeconds = &late
		}
		w.Jobs = append(w.Jobs, item)
	}
	return encodePlatformFamily(scheduledJobsResultKind, w)
}
