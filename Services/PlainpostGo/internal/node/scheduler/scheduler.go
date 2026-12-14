// Package scheduler runs Node jobs at a time chosen on a device (spec
// 2026-10-16 sync-node-platform §4.4). Jobs are created and changed only by
// client-signed operations; handlers belong to the features.
package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	schedulepolicy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Tx is the repository's transaction (a pgx.Tx), shared with package ingest.
type Tx = pgx.Tx

// The job kinds, operations and LateThreshold the schedule deciders read are the mail core's
// (core/policy/schedule).
const (
	KindScheduledSend = schedulepolicy.KindScheduledSend
	KindFollowUp      = schedulepolicy.KindFollowUp
	KindSnoozeReturn  = "snooze_return"

	LeaseDuration   = 2 * time.Minute
	TickInterval    = 5 * time.Second
	MaxAttempts     = 6
	LateThreshold   = schedulepolicy.LateThreshold
	MaxPayloadBytes = 16 << 10

	// KindBulkMail is the bulk_mail job kind (bulkmail.Kind), the one kind whose payload may hold
	// MaxBulkPayloadBytes: a core bulk intent's message IDs (#46, bulk_mail_intents.v1).
	KindBulkMail        = "bulk_mail"
	MaxBulkPayloadBytes = schedulepolicy.BulkMaxPayloadBytes

	// KeyRetryDelay is how long a job waits when the tenant's key provider is
	// unreachable (tenantkeys.ErrUnavailable). The wait spends no attempt: a key
	// outage makes a job late, never failed (spec §7.2).
	KeyRetryDelay = time.Minute

	OperationSchedule = schedulepolicy.OperationSchedule
	OperationUpdate   = schedulepolicy.OperationUpdate
	OperationCancel   = schedulepolicy.OperationCancel

	ResultApplied  = "applied"
	ResultRejected = "rejected"
)

var (
	ErrLeaseLost = errors.New("scheduled job lease was lost")
	ErrConflict  = errors.New("scheduled job operation conflicts")
)

var (
	jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	kindPattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

// ValidJobID accepts the job ID spelling shared with the devices. "." and ".."
// match the character class but are path components, so they are refused.
func ValidJobID(value string) bool {
	return value != "." && value != ".." && jobIDPattern.MatchString(value)
}
func ValidKind(value string) bool { return kindPattern.MatchString(value) }

// JobChangeable says whether a client's update_scheduled_job or cancel_scheduled_job may still change a job in
// state: only a job the worker hasn't claimed. The core decides (core/policy/schedule.JobChangeable, pinned by
// Protocol/scheduled-mail-v1/fixtures/decision-v1.json, "job-change").
func JobChangeable(state string) bool { return schedulepolicy.JobChangeable(state) }

// ValidPayload accepts one JSON object of at most 16 KiB, in valid UTF-8 and with no NUL
// (raw or as \u0000) anywhere in its keys or strings. PostgreSQL refuses both when a feature
// reads the payload as jsonb, and one such row must never be able to break a query.
func ValidPayload(value []byte) bool { return validPayloadWithin(value, MaxPayloadBytes) }

// MaxPayloadBytesFor is kind's payload cap: MaxBulkPayloadBytes for bulk_mail, MaxPayloadBytes for every other
// kind (migration 0126 holds the same bounds).
func MaxPayloadBytesFor(kind string) int {
	if kind == KindBulkMail {
		return MaxBulkPayloadBytes
	}
	return MaxPayloadBytes
}

// ValidPayloadFor is ValidPayload with kind's cap (MaxPayloadBytesFor).
func ValidPayloadFor(kind string, value []byte) bool {
	return validPayloadWithin(value, MaxPayloadBytesFor(kind))
}

// ValidAnyKindPayload is ValidPayload with the largest kind's cap, for an update_scheduled_job decoded before its
// job (and so its kind) is read; applying the update checks the job's own kind (ValidPayloadFor).
func ValidAnyKindPayload(value []byte) bool { return validPayloadWithin(value, MaxBulkPayloadBytes) }

func validPayloadWithin(value []byte, limit int) bool {
	trimmed := bytes.TrimSpace(value)
	if len(value) > limit || len(trimmed) < 2 || trimmed[0] != '{' || !utf8.Valid(value) || !json.Valid(value) {
		return false
	}
	var decoded any
	if json.Unmarshal(value, &decoded) != nil {
		return false
	}
	return !containsNUL(decoded)
}

func containsNUL(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case []any:
		for _, item := range v {
			if containsNUL(item) {
				return true
			}
		}
	case map[string]any:
		for key, item := range v {
			if strings.ContainsRune(key, 0) || containsNUL(item) {
				return true
			}
		}
	}
	return false
}

type Job struct {
	ID        string
	AccountID string // the Plainpost account (node tables' account_id)
	Kind      string
	DueAt     time.Time
	Payload   json.RawMessage
	Attempts  int
	// MailboxID is the job's logical mailbox (identity.EncodeLogicalMailboxID spelling).
	MailboxID string
}

type Outcome struct {
	LateBy time.Duration // > 0 when run more than 2 minutes after DueAt
}

type Handler interface {
	Kind() string
	Run(ctx context.Context, job Job, outcome Outcome) error // a RetryableError retries with backoff
}

// ScheduleObserver lets a feature act in the operation's own transaction
// (snooze moves the thread when the job is created). An error rejects the
// operation and rolls back the job change.
type ScheduleObserver interface {
	OnScheduled(ctx context.Context, tx Tx, job Job) error
	OnUpdated(ctx context.Context, tx Tx, job Job) error
	OnCancelled(ctx context.Context, tx Tx, job Job) error
}

// FailureObserver runs in the transaction that marks a job failed, so the
// feature can record the reason and publish its typed notification.
type FailureObserver interface {
	OnFailed(ctx context.Context, tx Tx, job Job, reason string) error
}

// FailureNotice is a job failed outside a worker run (a send a pause held)
// whose FailureObserver still owes its effects.
type FailureNotice struct {
	Job    Job
	Reason string
}

// FailureNoticeStore is the tenant-scoped store of those jobs.
type FailureNoticeStore interface {
	PendingFailureNotices(ctx context.Context, limit int) ([]FailureNotice, error)
	// SettleFailureNotice clears the notice and runs observe in one
	// transaction; an error from observe leaves it pending.
	SettleFailureNotice(ctx context.Context, notice FailureNotice, observe func(context.Context, Tx) error) error
}

const failureNoticeBatch = 50

// SettleFailureNotices runs the FailureObserver of each pending notice in the
// tenant in ctx. One notice's trouble does not hold back the others; it stays
// pending for the next call, and the errors are joined. A kind without an
// observer has nothing owed.
func SettleFailureNotices(ctx context.Context, store FailureNoticeStore, registry *Registry) error {
	notices, err := store.PendingFailureNotices(ctx, failureNoticeBatch)
	if err != nil {
		return err
	}
	var errs []error
	for _, notice := range notices {
		var observe func(context.Context, Tx) error
		if handler, ok := registry.Handler(notice.Job.Kind); ok {
			if observer, ok := handler.(FailureObserver); ok {
				observe = func(ctx context.Context, tx Tx) error { return observer.OnFailed(ctx, tx, notice.Job, notice.Reason) }
			}
		}
		if err := store.SettleFailureNotice(ctx, notice, observe); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type RetryableError struct{ Err error }

func (e *RetryableError) Error() string { return e.Err.Error() }
func (e *RetryableError) Unwrap() error { return e.Err }

// Retryable marks err as transient: the job runs again after Backoff.
func Retryable(err error) error { return &RetryableError{Err: err} }

// DeferredError is a run that found the job not ready yet for a reason that is no
// failure of its own (a scheduled send whose draft the Node is still filing in Drafts): the
// job runs again After from now and the attempt is not counted. The handler bounds how long
// it defers; it must turn a wait that does not end into a Retryable or permanent error.
type DeferredError struct {
	Err   error
	After time.Duration
}

func (e *DeferredError) Error() string { return e.Err.Error() }
func (e *DeferredError) Unwrap() error { return e.Err }

// Deferred marks err as "not ready yet": the job runs again after the given wait (at least
// TickInterval) without spending an attempt.
func Deferred(err error, after time.Duration) error {
	return &DeferredError{Err: err, After: max(after, TickInterval)}
}

// Backoff is 30 s, doubling per attempt, capped at one hour.
func Backoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > 8 {
		return time.Hour
	}
	delay := 30 * time.Second << (attempts - 1)
	if delay > time.Hour {
		return time.Hour
	}
	return delay
}

type Registry struct {
	mu       sync.RWMutex
	handlers map[string]Handler
}

func NewRegistry() *Registry { return &Registry{handlers: map[string]Handler{}} }

// Register adds one handler per job kind; it runs at process start, so a
// misconfiguration panics instead of silently dropping jobs.
func (r *Registry) Register(h Handler) {
	if h == nil || !ValidKind(h.Kind()) {
		panic("scheduler: invalid handler kind")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.handlers[h.Kind()]; exists {
		panic(fmt.Sprintf("scheduler: duplicate handler for %q", h.Kind()))
	}
	r.handlers[h.Kind()] = h
}

func (r *Registry) Handler(kind string) (Handler, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.handlers[kind]
	return h, ok
}

func (r *Registry) Has(kind string) bool { _, ok := r.Handler(kind); return ok }

// SignedOperation is a verified schedule/update/cancel from a device.
type SignedOperation struct {
	IdempotencyKey string
	Digest         [32]byte
	Device         identity.DeviceID
	LogicalMailbox identity.LogicalMailboxID
	AuthorityEpoch uint64
	Operation      string // OperationSchedule | OperationUpdate | OperationCancel
	JobID          string
	JobKind        string     // schedule only
	DueAt          *time.Time // schedule: required; update: optional
	Payload        []byte     // schedule: required; update: optional
}

type OperationResult struct {
	State string // ResultApplied | ResultRejected
}

// JobView is what a device lists. PayloadBytes is the payload's size and PayloadDigest, for a bulk_mail job only,
// its SHA-256: the listing's summary of a bulk job (#46). A bulk_mail job's Payload is nil once it holds more than
// MaxPayloadBytes (ListsPayload), so a listing never carries a core bulk intent's message IDs.
type JobView struct {
	ID            string
	Kind          string
	DueAt         time.Time
	Payload       []byte
	PayloadBytes  int
	PayloadDigest []byte
	State         string
	LateBySeconds *int64
	LastError     string
}

// ListsPayload says whether a listing reads a job's payload of size bytes: every kind's but a bulk_mail payload
// over MaxPayloadBytes (a core bulk intent, #46), which is listed by its size and digest only, and only to a client
// that reads that summary; its messages are read one job at a time (POST /v1/bulk-mail-jobs/read).
func ListsPayload(kind string, size int) bool { return kind != KindBulkMail || size <= MaxPayloadBytes }
