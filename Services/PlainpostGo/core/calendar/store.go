package calendar

import (
	"context"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var (
	ErrRemapRequired   = errors.New("calendar_sending_mailbox_remap_required")
	ErrInvalid         = errors.New("invalid calendar input")
	ErrConflict        = errors.New("calendar state conflicts")
	ErrNotFound        = errors.New("calendar state not found")
	ErrStaleGeneration = errors.New("stale calendar connection generation")
	ErrIncompleteBatch = errors.New("incomplete calendar batch")
	// ErrCalendarLimit rejects a catalog the closed wire could not carry.
	ErrCalendarLimit = errors.New("calendar_limit")
	// ErrTargetCalendarRequired rejects a response that would create a new
	// attendee copy while more than one eligible writable calendar exists.
	ErrTargetCalendarRequired = errors.New("target_calendar_required")
	// ErrIndexPending refuses an invitation resolution while a readable calendar
	// of the connection has not completed its first full UID index build: the
	// event's existence is not yet known.
	ErrIndexPending = errors.New("calendar_index_pending")
)

// InvitationIndexPending is the placeholder revision of an invitation read
// while its connection's UID index is still being built.
const InvitationIndexPending = "calendar_index_pending"

// CollectionSyncFailureStore durably records that a calendar cannot be
// synchronized for a permanent reason, so it no longer holds its connection's
// UID index pending. A later complete synchronization clears the mark.
type CollectionSyncFailureStore interface {
	MarkCollectionUnsyncable(ctx context.Context, conn Connection, id CalendarID, code string) error
}

// PermanentSyncFailure classifies a collection synchronization failure that
// retrying cannot fix (permission denied, unsupported, enumeration limits,
// missing ETags). Transient failures (timeouts, 5xx, rate limits) are not.
func PermanentSyncFailure(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	switch code := err.Error(); code {
	case "google_calendar_permission_denied", "google_calendar_insufficient_scope", "google_calendar_api_disabled", "google_calendar_enumeration_limit", "google_calendar_etag_required",
		"caldav_http_401", "caldav_http_403", "caldav_http_405", "caldav_http_501",
		"caldav_enumeration_limit", "caldav_page_limit", "caldav_missing_etag", "caldav_xml_size_limit":
		return code, true
	}
	return "", false
}

// Closed node-calendar-v1 catalog bounds. Storage never admits more calendars
// per connection, and connection creation stops at the catalog bound.
const (
	MaxConnectionCalendars = 200
	MaxCatalogConnections  = 200
)

// OperationRecord.RequestBody is json.Marshal(Command); Digest is its SHA-256.
// OperationRecord contains non-secret command data only. Credentials belong to
// the connection-scoped encrypted SecretStore.
type OperationRecord struct {
	Frozen   *FrozenOperation
	Attempts uint64
	// ReconcileAttempts counts read-backs of an uncertain write, separately
	// from pending dispatch retries.
	ReconcileAttempts uint64
	LeaseUntil        time.Time

	// ResolvedEvent retains only identity, original revision and refresh timing.
	// It is internal journal state, independent of bounded window projections.
	// Nil denotes an older operation whose identity could not be backfilled.
	ResolvedEvent *Event
	Account       identity.AccountID
	Command       Command
	Digest        [32]byte
	Receipt       Receipt
	Generation    uint64
	RequestBody   []byte
	// InvitationAllowance is admission's daily limit for BeginOperation to apply.
	InvitationAllowance int
	CreatedAt           time.Time
}

type Store interface {
	EventResource(context.Context, identity.AccountID, EventID) (Event, Resource, error)
	// PutConnection uses expected current generation; zero creates generation one.
	PutConnection(context.Context, Connection, uint64) error
	Connections(context.Context, identity.AccountID) ([]Connection, error)
	PutCollections(context.Context, identity.AccountID, ConnectionID, uint64, []Collection) error
	CommitBatch(context.Context, identity.AccountID, ConnectionID, uint64, CalendarID, Batch) error
	// PublishProjection fences projection publication against the completed checkpoint.
	// A nonnil complete batch atomically replaces the collection mappings; nil only adds
	// mappings to an existing generation and never discards other window mappings.
	// A nonnil batch requires a nonzero completion time; nil leaves that time unchanged.
	PublishProjection(context.Context, identity.AccountID, ConnectionID, uint64, CalendarID, string, *Batch, time.Time, []Event) error
	Collections(context.Context, identity.AccountID, []CalendarID) ([]Collection, error)
	Checkpoint(context.Context, identity.AccountID, CalendarID) (string, error)
	RefreshedAt(context.Context, identity.AccountID, CalendarID) (time.Time, error)
	Resources(context.Context, identity.AccountID, []CalendarID) ([]Resource, error)
	ClaimPending(context.Context, string, time.Time) ([]OperationRecord, error)
	SavePrepared(context.Context, identity.AccountID, string, Resource, MailSubmission) error
	BeginOperation(context.Context, OperationRecord) (OperationRecord, error)
	Operation(context.Context, identity.AccountID, string) (OperationRecord, error)
	AdvanceOperation(context.Context, identity.AccountID, string, Receipt, Receipt) error
	Disconnect(context.Context, identity.AccountID, ConnectionID, uint64) error
}

// SetupRecord is non-secret admission metadata. The setup request and exchanged
// credential are separately envelope encrypted in the connection secret scope.
type SetupRecord struct {
	Account             identity.AccountID
	OperationID         string
	Connection          ConnectionID
	ExpectedGeneration  uint64
	Generation          uint64
	TrustEpoch          uint64
	AuthorizationDigest [32]byte
	Digest              [32]byte
	State               StepState
	// Result is the canonical redacted terminal wire result; never setup input or credentials.
	Result string
}

type SetupStore interface {
	BeginCalendarSetup(context.Context, SetupRecord, Connection) (SetupRecord, error)
	CalendarSetup(context.Context, identity.AccountID, string) (SetupRecord, error)
	AdvanceCalendarSetup(context.Context, SetupRecord, StepState, StepState) error
	CompleteCalendarSetup(context.Context, SetupRecord, Connection, []Collection) error
	CalendarEvent(context.Context, identity.AccountID, EventID) (Event, error)
	DisconnectCalendar(context.Context, SetupRecord) (Connection, error)
}
