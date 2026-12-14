package wire

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The app's scheduled-job operation (NodeSyncPlatformCodec's plainpost.app.scheduled-job-operation.v1 and
// NodeMailMutationEncoder.scheduledJobOperation; P6-r2's SubmitScheduledJobOperation): the app asks the core to sign
// and submit one scheduler operation for a logical mailbox (Send Later, snooze and Remind Me jobs on the Node); the
// device key stays with custody. Only the three scheduler variants decode: a mail write can't come this way.
//
// The variants are built by switch.go's builders (ScheduleJobVariant, CancelScheduledJobVariant) and this file's
// UpdateScheduledJobVariant: one builder per variant.

// AppScheduledJobOperationKind is the app request's kind.
const AppScheduledJobOperationKind = "plainpost.app.scheduled-job-operation.v1"

// The scheduler operation names (node-sync-v1's scheduleJob/updateScheduledJob/cancelScheduledJob operations).
const (
	ScheduleJob        = "schedule_job"
	UpdateScheduledJob = "update_scheduled_job"
	CancelScheduledJob = "cancel_scheduled_job"
)

// ErrInvalidScheduledJobOperation: the body isn't a scheduler operation the app may submit.
var ErrInvalidScheduledJobOperation = errors.New("wire: not a scheduled-job operation")

// AppScheduledJobOperation is a decoded app request: the key, the mailbox and the variant's canonical bytes.
type AppScheduledJobOperation struct {
	IdempotencyKey string
	Logical        identity.LogicalMailboxID
	// Mailbox is the logical mailbox ID as the app sent it (the retry window's key part).
	Mailbox string
	// Operation is the variant's kind (ScheduleJob, UpdateScheduledJob or CancelScheduledJob).
	Operation string
	// Variant is the operation variant's canonical JSON.
	Variant []byte
}

var (
	recordIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	jobPayloadPattern       = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	timestampPattern        = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)
)

// validRecordIdentifier is NodeSyncPlatformCodec.validRecordIdentifier (the idempotency key and the job ID).
func validRecordIdentifier(value string) bool {
	return value != "." && value != ".." && len(value) >= 1 && len(value) <= 128 && recordIdentifierPattern.MatchString(value)
}

func validTimestamp(value string) bool {
	if !timestampPattern.MatchString(value) {
		return false
	}
	_, err := time.Parse(time.RFC3339, value)
	return err == nil
}

// validPayload is node-sync-v1's scheduledJobPayload: unpadded base64url of 3–SyncScheduledJobPayloadMaxLength characters that decodes.
func validPayload(value string) bool {
	if len(value) < 3 || len(value) > nodesyncv1.SyncScheduledJobPayloadMaxLength || !jobPayloadPattern.MatchString(value) {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil
}

// DecodeAppScheduledJobOperation reads the app's request strictly; anything else is
// ErrInvalidScheduledJobOperation.
func DecodeAppScheduledJobOperation(body []byte) (AppScheduledJobOperation, error) {
	var w struct {
		DueAt            *string `json:"dueAt"`
		IdempotencyKey   string  `json:"idempotencyKey"`
		JobID            string  `json:"jobID"`
		JobKind          *string `json:"jobKind"`
		Kind             string  `json:"kind"`
		LogicalMailboxID string  `json:"logicalMailboxID"`
		Operation        string  `json:"operation"`
		Payload          *string `json:"payload"`
	}
	if err := decodeStrict(body, &w); err != nil || w.Kind != AppScheduledJobOperationKind {
		return AppScheduledJobOperation{}, ErrInvalidScheduledJobOperation
	}
	logical, err := identity.ParseLogicalMailboxID(w.LogicalMailboxID)
	if err != nil || !validRecordIdentifier(w.IdempotencyKey) || !validRecordIdentifier(w.JobID) {
		return AppScheduledJobOperation{}, ErrInvalidScheduledJobOperation
	}
	if (w.DueAt != nil && !validTimestamp(*w.DueAt)) || (w.Payload != nil && !validPayload(*w.Payload)) {
		return AppScheduledJobOperation{}, ErrInvalidScheduledJobOperation
	}
	var due *time.Time
	if w.DueAt != nil {
		parsed, _ := time.Parse(time.RFC3339, *w.DueAt)
		due = &parsed
	}
	var payload []byte
	if w.Payload != nil {
		payload, _ = base64.RawURLEncoding.DecodeString(*w.Payload)
	}
	var raw []byte
	switch w.Operation {
	case ScheduleJob:
		if w.JobKind == nil || due == nil || payload == nil {
			return AppScheduledJobOperation{}, ErrInvalidScheduledJobOperation
		}
		raw, err = ScheduleJobVariant(w.JobID, *w.JobKind, *due, payload)
	case UpdateScheduledJob:
		// Like the Swift codec, an update ignores a jobKind; it must change something.
		raw, err = UpdateScheduledJobVariant(w.JobID, due, payload)
	case CancelScheduledJob:
		// Like the Swift codec, a cancel ignores everything but its job.
		raw, err = CancelScheduledJobVariant(w.JobID)
	default:
		return AppScheduledJobOperation{}, ErrInvalidScheduledJobOperation
	}
	if err != nil {
		return AppScheduledJobOperation{}, ErrInvalidScheduledJobOperation
	}
	return AppScheduledJobOperation{IdempotencyKey: w.IdempotencyKey, Logical: logical, Mailbox: w.LogicalMailboxID, Operation: w.Operation,
		Variant: raw}, nil
}

// UpdateScheduledJobVariant is an update_scheduled_job operation variant's canonical JSON: a new due time, a new
// payload, or both (node-sync-v1 updateScheduledJobOperation's minProperties).
func UpdateScheduledJobVariant(jobID string, dueAt *time.Time, payload []byte) ([]byte, error) {
	var due, encoded *string
	if dueAt != nil {
		formatted := dueAt.UTC().Truncate(time.Second).Format(time.RFC3339)
		due = &formatted
	}
	if payload != nil {
		text := base64.RawURLEncoding.EncodeToString(payload)
		if len(text) < 3 || len(text) > nodesyncv1.SyncScheduledJobPayloadMaxLength {
			return nil, invalid("update_scheduled_job")
		}
		encoded = &text
	}
	if !ValidJobID(jobID) || (due == nil && encoded == nil) {
		return nil, invalid("update_scheduled_job")
	}
	return canonicalJSON(struct {
		DueAt   *string `json:"dueAt,omitempty"`
		JobID   string  `json:"jobID"`
		Kind    string  `json:"kind"`
		Payload *string `json:"payload,omitempty"`
	}{due, jobID, UpdateScheduledJob, encoded})
}

// ScheduledJobOperation signs operation for its mailbox: the session must own the mailbox (no role needed), as
// NodeMailMutationEncoder.scheduledJobOperation checks. Its variant is already canonical.
func (e *Encoder) ScheduledJobOperation(ctx context.Context, operation AppScheduledJobOperation) ([]byte, error) {
	if !json.Valid(operation.Variant) {
		return nil, ErrInvalidScheduledJobOperation
	}
	if err := e.resolve(ctx, operation.Logical, ""); err != nil {
		return nil, err
	}
	signed, err := e.session.SignMutation(ctx, operation.Logical, operation.IdempotencyKey, operation.Variant, activity.OperationActor{})
	if err != nil {
		return nil, err
	}
	if len(signed) > MaxCanonicalOperationBytes {
		return nil, &EncodeError{Kind: ErrorDraftRefusal, Message: e.wording.UnencodableChangeMessage()}
	}
	return signed, nil
}

// The routed scheduling's Node side (core-account-registry design §3, CR-7): the core builds a scheduler operation
// from a ScheduleMail's target instead of decoding one the app encoded. NewScheduledJobOperation is the same
// AppScheduledJobOperation the app's request decodes to, so both go through Encoder.ScheduledJobOperation and the
// lane's retry window alike. The payloads are the Node's (internal/node/scheduledmail; scheduled-mail-v1
// payload-v1's encode cases pin their bytes), and the idempotency key is derived from the operation as Swift's
// BrokeredNodeSchedulingClient derived it.

// The Node job kinds a scheduled mail job is.
const (
	ScheduledSendJobKind = "scheduled_send"
	FollowUpJobKind      = "follow_up"
)

// NewScheduledJobOperation is the operation for logical under key with variant (operation names its kind).
func NewScheduledJobOperation(key string, logical identity.LogicalMailboxID, operation string, variant []byte) (AppScheduledJobOperation, error) {
	if !validRecordIdentifier(key) || !json.Valid(variant) {
		return AppScheduledJobOperation{}, ErrInvalidScheduledJobOperation
	}
	switch operation {
	case ScheduleJob, UpdateScheduledJob, CancelScheduledJob:
	default:
		return AppScheduledJobOperation{}, ErrInvalidScheduledJobOperation
	}
	return AppScheduledJobOperation{IdempotencyKey: key, Logical: logical, Mailbox: identity.EncodeLogicalMailboxID(logical),
		Operation: operation, Variant: variant}, nil
}

// ScheduledSendPayload is a scheduled_send job's payload (the Node's sendPayload): the draft, its recipients and
// subject as the scheduled list shows them, undo_send for an Undo Send handed to the Node, and the saved revision's
// pin (draft_digest with draft_revision).
type ScheduledSendPayload struct {
	DraftID       string   `json:"draft_id"`
	Subject       string   `json:"subject"`
	To            []string `json:"to"`
	UndoSend      bool     `json:"undo_send,omitempty"`
	DraftDigest   string   `json:"draft_digest,omitempty"`
	DraftRevision string   `json:"draft_revision,omitempty"`
}

// FollowUpJobPayload is a follow_up job's payload as a device writes it (the Node's followUpPayload; due is the
// Node's own, false from a device).
type FollowUpJobPayload struct {
	Alerts     bool     `json:"alerts"`
	DraftID    string   `json:"draft_id"`
	Due        bool     `json:"due"`
	FollowUpID string   `json:"follow_up_id"`
	Sent       bool     `json:"sent"`
	Subject    string   `json:"subject"`
	To         []string `json:"to"`
}

// EncodeScheduledSendPayload is p's canonical bytes (sorted keys, no HTML or slash escaping). A digest without a
// revision, or the reverse, is invalid: the Node sends only a pinned revision.
func EncodeScheduledSendPayload(p ScheduledSendPayload) ([]byte, error) {
	if p.DraftID == "" || (p.DraftDigest == "") != (p.DraftRevision == "") {
		return nil, invalid("scheduled_send payload")
	}
	if p.To == nil {
		p.To = []string{}
	}
	return canonicalJSON(struct {
		DraftDigest   string   `json:"draft_digest,omitempty"`
		DraftID       string   `json:"draft_id"`
		DraftRevision string   `json:"draft_revision,omitempty"`
		Subject       string   `json:"subject"`
		To            []string `json:"to"`
		UndoSend      bool     `json:"undo_send,omitempty"`
	}{p.DraftDigest, p.DraftID, p.DraftRevision, p.Subject, p.To, p.UndoSend})
}

// EncodeFollowUpJobPayload is p's canonical bytes.
func EncodeFollowUpJobPayload(p FollowUpJobPayload) ([]byte, error) {
	if p.DraftID == "" || p.FollowUpID == "" {
		return nil, invalid("follow_up payload")
	}
	if p.To == nil {
		p.To = []string{}
	}
	return canonicalJSON(p)
}

// DecodeScheduledSendPayload reads a scheduled_send payload (a payload naming no draft is refused).
func DecodeScheduledSendPayload(raw []byte) (ScheduledSendPayload, error) {
	var p ScheduledSendPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.DraftID == "" {
		return ScheduledSendPayload{}, invalid("scheduled_send payload")
	}
	return p, nil
}

// DecodeFollowUpJobPayload reads a follow_up payload (the Node's parked form too: to and subject may be missing).
func DecodeFollowUpJobPayload(raw []byte) (FollowUpJobPayload, error) {
	var p FollowUpJobPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.DraftID == "" || p.FollowUpID == "" {
		return FollowUpJobPayload{}, invalid("follow_up payload")
	}
	return p, nil
}

// FormatJobTime is a due time as the scheduler's operations carry it: RFC 3339 UTC, whole seconds rounded down.
func FormatJobTime(t time.Time) string { return t.UTC().Truncate(time.Second).Format(time.RFC3339) }

// ScheduledJobKey is the idempotency key of one scheduler operation (BrokeredNodeSchedulingClient.submit): derived
// from the operation, not minted per call, so a retry after a lost answer is the same request and the Node replays
// its first result instead of applying it twice. answered counts how often the same operation was answered before
// (cancel, then cancel again; update to A, B, A): each answer makes the next identical operation a new request.
// instance tells one process's keys from an earlier one's that used the same job; it is left out for a bulk_mail
// job, whose ID is minted once and kept with the job, so a retry after a relaunch is the same request.
//
// The fingerprint is "<instance>|<account>|<operation>|<job>|…": schedule_job adds its kind, due time and the
// payload's SHA-256 (hex); update_scheduled_job its due time and payload digest, "-" for one it doesn't change. The
// key is "sj-" and the SHA-256 (hex) of "<fingerprint>|<answered>".
func ScheduledJobKey(instance, account, operation, jobID, jobKind string, dueAt *time.Time, payload []byte, answered int) string {
	digest := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	parts := []string{operation, jobID}
	switch operation {
	case ScheduleJob:
		due := ""
		if dueAt != nil {
			due = FormatJobTime(*dueAt)
		}
		parts = append(parts, jobKind, due, digest(payload))
	case UpdateScheduledJob:
		due, data := "-", "-"
		if dueAt != nil {
			due = FormatJobTime(*dueAt)
		}
		if payload != nil {
			data = digest(payload)
		}
		parts = append(parts, due, data)
	}
	prefix := []string{instance, account}
	if operation == ScheduleJob && jobKind == "bulk_mail" {
		prefix = []string{account}
	}
	fingerprint := strings.Join(append(prefix, parts...), "|")
	return "sj-" + digest([]byte(fingerprint+"|"+strconv.Itoa(answered)))
}
