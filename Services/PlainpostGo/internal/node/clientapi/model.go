// Package clientapi defines the closed node-sync-v1 wire vocabulary.
package clientapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/policy/convkey"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	calendarwire "github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	MaxPageSize              uint16 = nodesyncv1.SyncPageLimitMaximum
	maxCursorBytes                  = nodesyncv1.SyncCursorMaxUTF8Bytes
	maxIdentifierBytes              = nodesyncv1.SyncIdentifierMaxUTF8Bytes
	maxSearchQueryBytes             = nodesyncv1.SyncSearchQueryMaxUTF8Bytes
	maxMessageReferenceBytes        = nodesyncv1.SyncMessageReferenceMaxUTF8Bytes
	maxTextBytes                    = nodesyncv1.SyncTextMaxUTF8Bytes
	maxCanonicalFamilyBytes         = nodesyncv1.SyncMaxCanonicalBytes
	// This is mutation.Service's accepted canonical-operation ceiling. Keeping
	// the signed body below it leaves the outer raw-base64url JSON body well
	// below sessionauth's 1 MiB HTTP limit.
	maxCanonicalOperationBytes = nodesyncv1.SyncMutationRequestCanonicalOperationBytesMaximum
	// maxRFC5322Bytes is the inline draft cap: a save_draft carrying its RFC 5322 bytes
	// (and Markdown source) inside the signed operation keeps both together within it.
	maxRFC5322Bytes = nodesyncv1.SyncSaveDraftOperationOption0Rfc5322BytesMaximum
	// maxDraftBytes is a draft's whole RFC 5322 size (mail.MaxDraftRFC5322Bytes). A draft
	// above the inline cap travels as a chunked draft upload; the signed save_draft then
	// carries only rfc5322Digest and rfc5322Bytes, so large bytes never sit inside a
	// signed operation.
	maxDraftBytes = nodesyncv1.SyncSaveDraftOperationRfc5322BytesMaximum
	// draftUploadChunkBytes is the one chunk size of draft uploads and held-draft chunk
	// reads: every chunk but a content's last is exactly this long and starts at a
	// multiple of it. Its raw-base64url JSON stays well below sessionauth's 1 MiB body.
	draftUploadChunkBytes = nodesyncv1.PlatformDraftChunkBytesMaximum
	// maxReferencedDraftMarkdownBytes bounds the Markdown source a referenced save_draft
	// carries inline beside its digest.
	maxReferencedDraftMarkdownBytes = nodesyncv1.SyncSaveDraftOperationOption1BodyMarkdownBytesMaximum
)

// ErrInvalidWire is the calendar codec's value, so a calendar and a node-sync refusal
// are one error (core/calendar/wire, P7-w1).
var ErrInvalidWire = calendarwire.ErrInvalidWire

type NodeSyncProblem string

const (
	ProblemInvalidRequest NodeSyncProblem = "invalid_request"
	ProblemUnauthorized   NodeSyncProblem = "unauthorized"
	ProblemConflict       NodeSyncProblem = "conflict"
	ProblemStaleCursor    NodeSyncProblem = "stale_cursor"
	ProblemUnavailable    NodeSyncProblem = "unavailable"
)

// ProblemReason is the closed vocabulary that says why a provider-caused
// failure happened. It never carries a host name, address or credential.
type ProblemReason string

const (
	// ReasonProviderDNS: the mail server's name did not resolve.
	ReasonProviderDNS ProblemReason = "provider_dns"
	// ReasonProviderUnreachable: the connection was refused or had no route.
	ReasonProviderUnreachable ProblemReason = "provider_unreachable"
	// ReasonProviderTimeout: the mail server did not answer in time.
	ReasonProviderTimeout ProblemReason = "provider_timeout"
	// ReasonProviderTLS: the TLS handshake or the server certificate failed.
	ReasonProviderTLS ProblemReason = "provider_tls"
	// ReasonProviderProtocol: the server answered something the Node cannot use.
	ReasonProviderProtocol ProblemReason = "provider_protocol"
	// ReasonProviderAuthentication: the provider refused the credential.
	ReasonProviderAuthentication ProblemReason = "provider_authentication"
	// ReasonProviderRateLimited: the provider asked the Node to slow down.
	ReasonProviderRateLimited ProblemReason = "provider_rate_limited"
	// ReasonProviderUnavailable: the server failed or closed the connection.
	ReasonProviderUnavailable ProblemReason = "provider_unavailable"
	// ReasonNodeMisconfigured: the Node lacks the configuration this needs.
	ReasonNodeMisconfigured ProblemReason = "node_misconfigured"
	// ReasonCredentialSubjectLeft: the person who imported the mailbox's
	// credential left the team tenant; the account is authentication_required
	// until someone signs it in again (team-foundations design §2.6).
	ReasonCredentialSubjectLeft ProblemReason = "credential_subject_left"

	// The draft upload conflicts (409 conflict), so a client can tell a bound it cannot
	// get past from bytes it can send again:
	// ReasonDraftUploadQuota: the account's unexpired uploads would exceed their bound;
	// the same upload cannot succeed until earlier ones are used or expire.
	ReasonDraftUploadQuota ProblemReason = "draft_upload_quota"
	// ReasonDraftUploadDigestMismatch: the completed chunks do not hash to the upload's
	// digest; the upload is gone and may be sent again from the start.
	ReasonDraftUploadDigestMismatch ProblemReason = "draft_upload_digest_mismatch"
	// ReasonDraftUploadChunkConflict: a chunk differs from the one already stored at its
	// offset.
	ReasonDraftUploadChunkConflict ProblemReason = "draft_upload_chunk_conflict"

	// A hosted Node's refusals, so the app can say what a person can't do yet:
	// ReasonProviderMethodUnavailable: this Node doesn't offer the provider method asked
	// for (invalid_request), for example Gmail OAuth on a hosted Node without it.
	ReasonProviderMethodUnavailable ProblemReason = "provider_method_unavailable"
	// ReasonHostedPaused: the hosted service is paused (unavailable).
	ReasonHostedPaused ProblemReason = "hosted_paused"
	// ReasonHostedSuspended: the hosted service is suspended (unavailable); the apps
	// treat it like a pause.
	ReasonHostedSuspended ProblemReason = "hosted_suspended"
	// ReasonProviderSignInMismatch: the Gmail account is already on this Node with the
	// other sign-in, Google OAuth or an app password (conflict). The app offers to remove
	// that account and add it again. An Outlook account answers the same when it is on
	// this Node with a password, or when the Microsoft sign-in was for another address.
	ReasonProviderSignInMismatch ProblemReason = "provider_sign_in_mismatch"
	// ReasonSendingLimitReached: a hosted per-tenant sending cap stopped the request
	// (conflict): the day's scheduled sends are used up, or the message has too many
	// recipients.
	ReasonSendingLimitReached ProblemReason = "sending_limit_reached"
	// ReasonDataExportTooLarge: the account's data would not fit the data export document
	// (conflict).
	ReasonDataExportTooLarge ProblemReason = "data_export_too_large"
	// ReasonEraseUnderway: the account's scheduled erase has begun, so it can no longer be
	// cancelled (conflict; erase_schedule.v1).
	ReasonEraseUnderway ProblemReason = "erase_underway"
	// ReasonMailboxLimitReached: the tenant already holds as many provider accounts as the
	// Node allows (PLAINPOST_NODE_MAILBOXES_PER_TENANT); adding another is refused (conflict).
	ReasonMailboxLimitReached ProblemReason = "mailbox_limit_reached"
	// ReasonClientUpdateRequired: the client's protocol level is below the lowest this Node serves it, or it sent
	// no Plainpost-Client header at all (invalid_request, HTTP 426, with Problem.MinimumProtocol). The app tells the
	// person to update it; asking again as the same client gets the same answer (handshake.Admit).
	ReasonClientUpdateRequired ProblemReason = "client_update_required"
)

// valid is the problem vocabulary: the account reasons, the draft upload conflicts and the
// hosted refusals.
func (reason ProblemReason) valid() bool {
	return slices.Contains(nodesyncv1.SyncProblemReasonValues(), string(reason))
}

// validForAccount is the provider-caused vocabulary /v1/mail/accounts reports per account.
func (reason ProblemReason) validForAccount() bool {
	return slices.Contains(nodesyncv1.MailModeMailAccountReasonValues(), string(reason))
}

type Problem struct {
	Category NodeSyncProblem `json:"category"`
	// Reason is optional; provider-caused failures and draft upload conflicts carry one.
	Reason ProblemReason `json:"reason,omitempty"`
	// MinimumProtocol goes with ReasonClientUpdateRequired: the lowest protocol level the Node serves this client.
	MinimumProtocol uint16 `json:"minimumProtocol,omitempty"`
}

type SnapshotRequest struct {
	After string
	Limit uint16
}

type DeltaRequest struct {
	After string
	Limit uint16
	// WaitMilliseconds (0...MaxDeltaWaitMilliseconds) lets POST /v1/mail/deltas
	// hold an empty page until a projection change commits. Zero, the
	// default, is omitted on the wire and answers at once.
	WaitMilliseconds uint32
	// CalendarFlags asks POST /v1/mail/deltas to mark each upsert whose message
	// has a calendar part (Change.HasCalendarPart). Only a Node listing
	// mail_deltas_calendar.v1 accepts it; false, the default, is omitted.
	CalendarFlags bool
}

// MaxDeltaWaitMilliseconds is the longest a mail delta request may hold.
const MaxDeltaWaitMilliseconds = nodesyncv1.SyncDeltaRequestWaitMillisecondsMaximum

type SearchRequest struct {
	After             string
	Limit             uint16
	LogicalMailboxIDs []identity.LogicalMailboxID
	Query             string
}

type MessageRequest struct {
	MessageID string
}

type AttachmentRequest struct {
	AttachmentID string
}

type MutationRequest struct {
	CanonicalOperation []byte
	// AcceptsRecorded: the app understands the "recorded" answer (its Plainpost-Features
	// names handshake.MutationRecorded). Not part of the body; an app without it is
	// answered "pending" instead, which it replays.
	AcceptsRecorded bool
}

type GoogleProvisionRequest struct {
	AuthorizationCode string
	ClientID          string
	CodeVerifier      string
	RedirectURI       string
}

type MailboxAssignmentsRequest struct {
	Assignments []MailboxAssignment
}

type StatusRequest struct{}

// ProviderSyncRequest is an authenticated, account-scoped wake for the
// already-running provider workers. It carries no provider identifiers and
// cannot start a second runtime generation.
type ProviderSyncRequest struct{}

type NotificationPolicyMode string

const (
	NotificationPolicyRichPreview   NotificationPolicyMode = "rich_preview"
	NotificationPolicySenderSubject NotificationPolicyMode = "sender_subject"
	NotificationPolicyGeneric       NotificationPolicyMode = "generic"
	NotificationPolicyOff           NotificationPolicyMode = "off"
)

type NotificationPolicyReadRequest struct {
	LogicalMailboxID *identity.LogicalMailboxID
}

type NotificationPolicyUpdateRequest struct {
	LogicalMailboxID *identity.LogicalMailboxID
	Mode             NotificationPolicyMode
	Clear            bool
	ExpectedVersion  uint64
	IdempotencyKey   string
}

type NotificationPolicyResult struct {
	LogicalMailboxID *identity.LogicalMailboxID
	Mode             NotificationPolicyMode
	Version          uint64
	ScopeVersion     uint64
	Override         bool
}

// BackupRequest and EraseRequest are authenticated operation envelopes. The
// server derives the account from the session principal; callers cannot
// select another account or a filesystem destination.
type BackupRequest struct{}

type EraseRequest struct{ Confirmation string }

const EraseConfirmation = "ERASE SYNC NODE"

type OperationResult struct {
	State         OperationResultState
	Backup        OperationResultBackupState
	CompletedAt   string
	UpgradeStatus OperationResultUpgradeStatus
}

// OperationResultState, OperationResultBackupState, and
// OperationResultUpgradeStatus are the closed semantic projection shared by
// the route-specific wire decoders. Keeping these typed prevents a generic
// operation result from silently becoming a new readiness state.
type OperationResultState string

const (
	OperationResultVerified             OperationResultState = "verified"
	OperationResultUncertain            OperationResultState = "uncertain"
	OperationResultErased               OperationResultState = "erased"
	OperationResultRecoveryRequired     OperationResultState = "recovery_required"
	OperationResultOperatorActionNeeded OperationResultState = "operator_action_required"
)

func (state OperationResultState) valid() bool {
	return state == OperationResultVerified || state == OperationResultUncertain || state == OperationResultErased || state == OperationResultRecoveryRequired || state == OperationResultOperatorActionNeeded
}

type OperationResultBackupState string

const (
	OperationResultBackupVerified  OperationResultBackupState = "verified"
	OperationResultBackupUncertain OperationResultBackupState = "uncertain"
	OperationResultBackupUnchanged OperationResultBackupState = "unchanged"
)

func (state OperationResultBackupState) valid() bool {
	return state == OperationResultBackupVerified || state == OperationResultBackupUncertain || state == OperationResultBackupUnchanged
}

type OperationResultUpgradeStatus string

const (
	OperationResultUpgradeReady   OperationResultUpgradeStatus = "ready"
	OperationResultUpgradeBlocked OperationResultUpgradeStatus = "blocked"
)

func (status OperationResultUpgradeStatus) valid() bool {
	return status == OperationResultUpgradeReady || status == OperationResultUpgradeBlocked
}

type Address struct {
	DisplayName string `json:"displayName"`
	Mailbox     string `json:"mailbox"`
}

type BodyState string

const (
	BodyComplete         BodyState = "complete"
	BodyAbsent           BodyState = "absent"
	BodyMalformed        BodyState = "malformed"
	BodyOmittedOversized BodyState = "omitted_oversized"
)

type Body struct {
	State BodyState `json:"state"`
	Value *string   `json:"value"`
}

type Attachment struct {
	ContentDigest *string `json:"contentDigest"`
	ContentID     *string `json:"contentID"`
	Disposition   string  `json:"disposition"`
	Filename      string  `json:"filename"`
	ID            string  `json:"id"`
	MIME          string  `json:"mime"`
	Size          string  `json:"size"`
}

type Message struct {
	Attachments []Attachment `json:"attachments"`
	BCC         []Address    `json:"bcc"`
	CC          []Address    `json:"cc"`
	// ConversationKey is the message's conversation key (conversation-key-v1: cv1_, cv1s_ or cvl_), as the Node
	// computed it at ingest from the message's own stored headers (node_messages.conversation_key). The device's
	// mirror stores this value rather than its own (the conversation-state design, D7).
	ConversationKey string    `json:"conversationKey"`
	Flags           []string  `json:"flags"`
	From            []Address `json:"from"`
	HTMLBody        Body      `json:"htmlBody"`
	ID              string    `json:"id"`
	InReplyTo       []string  `json:"inReplyTo"`
	Labels          []string  `json:"labels"`
	// ListUnsubscribe and ListUnsubscribePost are the message's
	// List-Unsubscribe (RFC 2369) and List-Unsubscribe-Post (RFC 8058)
	// header values, unfolded, as the Node stored them; nil when absent.
	ListUnsubscribe     *string   `json:"listUnsubscribe"`
	ListUnsubscribePost *string   `json:"listUnsubscribePost"`
	ReceivedAt          string    `json:"receivedAt"`
	References          []string  `json:"references"`
	ReplyTo             []Address `json:"replyTo"`
	SentAt              *string   `json:"sentAt"`
	Subject             string    `json:"subject"`
	TextBody            Body      `json:"textBody"`
	ThreadID            string    `json:"threadID"`
	To                  []Address `json:"to"`
}

type SnapshotPage struct {
	Messages   []Message
	NextCursor string
	Revision   string
}

type Change struct {
	// HasCalendarPart marks an upsert whose message has a calendar part: a
	// text/calendar leaf, inline or attached, outside an inline forward. Only
	// node-sync.mail-delta-page.v1 carries it, and only for a request with
	// CalendarFlags; it is omitted when false.
	HasCalendarPart bool `json:"hasCalendarPart,omitempty"`
	// FlagsOnly marks an upsert that changed nothing but the message's flags or labels, so a device reads its
	// coordinates and not the message (issue #55). Only node-sync.mail-delta-page.v1 carries it; omitted when false.
	FlagsOnly        bool                      `json:"flagsOnly,omitempty"`
	Kind             string                    `json:"kind"`
	LogicalMailboxID identity.LogicalMailboxID `json:"logicalMailboxID"`
	MessageID        *string                   `json:"messageID"`
	ThreadID         *string                   `json:"threadID"`
}

type DeltaPage struct {
	Changes    []Change
	NextCursor string
	Revision   string
}

type SearchPage struct {
	Messages   []Message
	NextCursor string
	// Owners[i] is the logical mailbox Messages[i] belongs to
	// (node-sync.search-page.v2 owners).
	Owners   []identity.LogicalMailboxID
	Revision string
}

type MessageResult struct {
	Message Message
}

type AttachmentResult struct {
	Attachment Attachment
}

type MutationResult struct {
	IdempotencyKey string
	State          string
}

// DraftState is the authenticated, draft-local CAS state. It intentionally
// omits message content: callers need only the durable revision and lifecycle
// state to resume an existing draft after authority recreation.
type DraftState struct {
	DraftID  string
	Revision string
	State    string
}

type MailboxAssignment struct {
	LogicalMailboxID identity.LogicalMailboxID `json:"logicalMailboxID"`
	MailboxHandle    string                    `json:"mailboxHandle"`
}

// DiscoveredMailbox contains only safe discovery facts. MailboxHandle is an
// opaque authenticated handle, never a provider raw mailbox ID.
type DiscoveredMailbox struct {
	DisplayName      string                     `json:"displayName"`
	LogicalMailboxID *identity.LogicalMailboxID `json:"logicalMailboxID"`
	MailboxHandle    string                     `json:"mailboxHandle"`
	Role             string                     `json:"role"`
	AuthorityEpoch   string                     `json:"authorityEpoch,omitempty"`
}

type GoogleProvisionResult struct {
	DiscoveredMailboxes []DiscoveredMailbox
	ProviderIdentity    string
}

type MailboxAssignmentsResult struct {
	Assignments []DiscoveredMailbox
}

type StatusResult struct {
	Revision         string
	State            string
	Version          string
	Reachability     string
	SyncLag          string
	Storage          string
	ProviderIdentity string
	Assignments      []DiscoveredMailbox
	Backup           string
	Endpoint         string
	UpdateStatus     string
	// TrustHead is the Node's trust head, present once the client API has
	// its trust store (every activated Node orders its own trust).
	TrustHead *TrustHeadCheckpoint
	// CentralLink is the Node's Central link and the entitlements Central
	// granted it (linkwire.StatusObject, Batch 7), present only while the
	// Node has a link. Apps only display it.
	CentralLink json.RawMessage
	// Hosted is a hosted tenant's state (hosted.v1): nil in single mode, so a
	// self-hosted Node's status is unchanged. Apps only display it.
	Hosted *HostedStatus
}

// TrustHeadCheckpoint is a trust-chain position: decimal epoch and revision
// and the base64url commit digest, as in the trust routes.
type TrustHeadCheckpoint struct {
	Epoch, Revision, CommitDigest string
}

type trustHeadWire struct {
	CommitDigest string `json:"commitDigest"`
	Epoch        string `json:"epoch"`
	Revision     string `json:"revision"`
}

func (value TrustHeadCheckpoint) validate() error {
	digest, err := base64.RawURLEncoding.Strict().DecodeString(value.CommitDigest)
	if !validDecimal(value.Epoch, false) || !validDecimal(value.Revision, false) || err != nil || len(digest) != 32 || base64.RawURLEncoding.EncodeToString(digest) != value.CommitDigest {
		return invalid("trust head")
	}
	return nil
}

// UnsignedOperation is the source-neutral semantic mutation before a client
// attaches its P-256 signature. Its canonical bytes are the signature
// preimage; it deliberately has no signature-shaped placeholder field.
type UnsignedOperation struct {
	AccountID, ClientID, NodeID string
	// Actor is who the change is for (team-foundations design §2.7). Its origin is
	// checked against the verified principal (activity.Permits), never trusted alone.
	Actor                      activity.OperationActor
	TrustEpoch, AuthorityEpoch string
	LogicalMailboxID           identity.LogicalMailboxID
	IdempotencyKey             string
	IssuedAt                   string
	Variant                    OperationVariant
}

// Operation is the signed envelope passed byte-for-byte through
// MutationRequest to mutation.Service. Crypto/key resolution remains Task 3.
type Operation struct {
	Unsigned  UnsignedOperation
	Signature []byte
}

type OperationVariant struct {
	Kind             string
	DraftID          string
	ExpectedRevision string
	RFC5322          []byte
	RFC5322Bytes     uint32
	// RFC5322Digest is set only by a referenced save_draft: the SHA-256 of the draft's
	// exact RFC 5322 bytes (RFC5322Bytes long), which the Node reads from a completed
	// draft upload when it resolves the save. RFC5322 is then nil; never both.
	RFC5322Digest []byte
	BCC           []string
	// BodyMarkdown is the draft's Markdown source (save_draft only). It is optional: older
	// clients omit it. Inline, it counts toward maxRFC5322Bytes together with RFC5322;
	// beside a digest it is at most maxReferencedDraftMarkdownBytes on its own.
	BodyMarkdown   []byte
	MessageIDs     []string
	AddLabelIDs    []string
	RemoveLabelIDs []string
	Read           *bool
	Flagged        *bool
	// DestinationMailboxPath names a move's destination by the mailbox path
	// the Node publishes in mirror coordinates. The Node resolves it against
	// its own active catalog for the logical mailbox; it is never passed on.
	DestinationMailboxPath string
	// Scheduled-job operations (schedule_job, update_scheduled_job,
	// cancel_scheduled_job). DueAt "" and JobPayload nil mean "unchanged" in
	// an update.
	JobID      string
	JobKind    string
	DueAt      string
	JobPayload []byte
}

type snapshotRequestWire struct {
	After string `json:"after"`
	Kind  string `json:"kind"`
	Limit uint16 `json:"limit"`
}

type snapshotPageWire struct {
	Kind       string    `json:"kind"`
	Messages   []Message `json:"messages"`
	NextCursor string    `json:"nextCursor"`
	Revision   string    `json:"revision"`
}

type mutationRequestWire struct {
	CanonicalOperation      string `json:"canonicalOperation"`
	CanonicalOperationBytes uint32 `json:"canonicalOperationBytes"`
	Kind                    string `json:"kind"`
}

// Each wire struct is intentionally private. Public values are validated
// semantic models; these structs merely pin the closed JSON family and its
// lexicographic field order for the common canonical codec below.
type deltaRequestWire struct {
	After            string `json:"after"`
	CalendarFlags    bool   `json:"calendarFlags,omitempty"`
	Kind             string `json:"kind"`
	Limit            uint16 `json:"limit"`
	WaitMilliseconds uint32 `json:"waitMilliseconds,omitempty"`
}
type searchRequestWire struct {
	After             string   `json:"after"`
	Kind              string   `json:"kind"`
	Limit             uint16   `json:"limit"`
	LogicalMailboxIDs []string `json:"logicalMailboxIDs"`
	Query             string   `json:"query"`
}
type messageRequestWire struct {
	Kind      string `json:"kind"`
	MessageID string `json:"messageID"`
}
type attachmentRequestWire struct {
	AttachmentID string `json:"attachmentID"`
	Kind         string `json:"kind"`
}
type googleProvisionRequestWire struct {
	AuthorizationCode string `json:"authorizationCode"`
	ClientID          string `json:"clientID"`
	CodeVerifier      string `json:"codeVerifier"`
	Kind              string `json:"kind"`
	RedirectURI       string `json:"redirectURI"`
}
type mailboxAssignmentsRequestWire struct {
	Assignments []mailboxAssignmentWire `json:"assignments"`
	Kind        string                  `json:"kind"`
}
type statusRequestWire struct {
	Kind string `json:"kind"`
}
type providerSyncRequestWire struct {
	Kind string `json:"kind"`
}
type notificationPolicyReadRequestWire struct {
	Kind             string  `json:"kind"`
	LogicalMailboxID *string `json:"logicalMailboxID,omitempty"`
}
type notificationPolicyUpdateRequestWire struct {
	Clear            bool    `json:"clear"`
	ExpectedVersion  string  `json:"expectedVersion"`
	IdempotencyKey   string  `json:"idempotencyKey"`
	Kind             string  `json:"kind"`
	LogicalMailboxID *string `json:"logicalMailboxID,omitempty"`
	Mode             string  `json:"mode"`
}
type notificationPolicyResultWire struct {
	Kind             string  `json:"kind"`
	LogicalMailboxID *string `json:"logicalMailboxID,omitempty"`
	Mode             string  `json:"mode"`
	Override         bool    `json:"override"`
	ScopeVersion     string  `json:"scopeVersion"`
	Version          string  `json:"version"`
}
type backupRequestWire struct {
	Kind string `json:"kind"`
}
type eraseRequestWire struct {
	Confirmation string `json:"confirmation"`
	Kind         string `json:"kind"`
}
type deltaPageWire struct {
	Changes    []changeWire `json:"changes"`
	Kind       string       `json:"kind"`
	NextCursor string       `json:"nextCursor"`
	Revision   string       `json:"revision"`
}
type messageResultWire struct {
	Kind    string  `json:"kind"`
	Message Message `json:"message"`
}
type attachmentResultWire struct {
	Attachment Attachment `json:"attachment"`
	Kind       string     `json:"kind"`
}
type mutationResultWire struct {
	IdempotencyKey string `json:"idempotencyKey"`
	Kind           string `json:"kind"`
	State          string `json:"state"`
}
type draftStateWire struct {
	DraftID  string `json:"draftID"`
	Kind     string `json:"kind"`
	Revision string `json:"revision"`
	State    string `json:"state"`
}
type googleProvisionResultWire struct {
	DiscoveredMailboxes []discoveredMailboxWire `json:"discoveredMailboxes"`
	Kind                string                  `json:"kind"`
	ProviderIdentity    string                  `json:"providerIdentity"`
}
type mailboxAssignmentsResultWire struct {
	Assignments []discoveredMailboxWire `json:"assignments"`
	Kind        string                  `json:"kind"`
}
type statusResultWire struct {
	Kind             string                  `json:"kind"`
	Revision         string                  `json:"revision"`
	State            string                  `json:"state"`
	Version          string                  `json:"version"`
	Reachability     string                  `json:"reachability"`
	SyncLag          string                  `json:"syncLag"`
	Storage          string                  `json:"storage"`
	ProviderIdentity string                  `json:"providerIdentity,omitempty"`
	Assignments      []discoveredMailboxWire `json:"assignments"`
	Backup           string                  `json:"backup"`
	Endpoint         string                  `json:"endpoint"`
	UpdateStatus     string                  `json:"updateStatus"`
	TrustHead        *trustHeadWire          `json:"trustHead,omitempty"`
	CentralLink      json.RawMessage         `json:"centralLink,omitempty"`
	Hosted           *hostedStatusWire       `json:"hosted,omitempty"`
}

// hostedStatusWire is status's "hosted" member, in key order. The erase
// schedule's two members (erase_schedule.v1) are both present or both
// absent; erasesAt is the lifecycle's unrelated erase date.
type hostedStatusWire struct {
	EraseScheduleReason string `json:"eraseScheduleReason,omitempty"`
	EraseScheduledAt    string `json:"eraseScheduledAt,omitempty"`
	ErasesAt            string `json:"erasesAt,omitempty"`
	PausesAt            string `json:"pausesAt,omitempty"`
	State               string `json:"state"`
}

const hostedTimeLayout = "2006-01-02T15:04:05Z"

func encodeHostedStatus(value HostedStatus) *hostedStatusWire {
	wire := &hostedStatusWire{State: string(value.State)}
	if value.PausesAt != nil {
		wire.PausesAt = value.PausesAt.UTC().Format(hostedTimeLayout)
	}
	if value.ErasesAt != nil {
		wire.ErasesAt = value.ErasesAt.UTC().Format(hostedTimeLayout)
	}
	if value.EraseSchedule != nil {
		wire.EraseScheduleReason, wire.EraseScheduledAt = value.EraseSchedule.Reason, value.EraseSchedule.At.UTC().Format(hostedTimeLayout)
	}
	return wire
}

func decodeHostedStatus(wire hostedStatusWire) (HostedStatus, error) {
	value := HostedStatus{State: tenant.Lifecycle(wire.State)}
	for _, field := range []struct {
		text   string
		target **time.Time
	}{{wire.PausesAt, &value.PausesAt}, {wire.ErasesAt, &value.ErasesAt}} {
		if field.text == "" {
			continue
		}
		parsed, err := time.Parse(hostedTimeLayout, field.text)
		if err != nil || parsed.Format(hostedTimeLayout) != field.text {
			return HostedStatus{}, invalid("status hosted")
		}
		*field.target = &parsed
	}
	if (wire.EraseScheduledAt == "") != (wire.EraseScheduleReason == "") {
		return HostedStatus{}, invalid("status hosted erase schedule")
	}
	if wire.EraseScheduledAt != "" {
		parsed, err := time.Parse(hostedTimeLayout, wire.EraseScheduledAt)
		if err != nil || parsed.Format(hostedTimeLayout) != wire.EraseScheduledAt {
			return HostedStatus{}, invalid("status hosted erase schedule")
		}
		value.EraseSchedule = &EraseSchedule{At: parsed, Reason: wire.EraseScheduleReason}
	}
	return value, value.validate()
}

// validate accepts the states a device is told (never erasing) and dates a
// UTC second can carry. Unknown says nothing else.
func (value HostedStatus) validate() error {
	switch value.State {
	case tenant.Active, tenant.Paused, tenant.Suspended:
	case hostedStateUnknown:
		if value.PausesAt != nil || value.ErasesAt != nil || value.EraseSchedule != nil {
			return invalid("status hosted unknown")
		}
	default:
		return invalid("status hosted state")
	}
	for _, date := range []*time.Time{value.PausesAt, value.ErasesAt} {
		if date != nil && (date.IsZero() || date.Nanosecond() != 0 || date.UTC().Year() > 9999) {
			return invalid("status hosted date")
		}
	}
	if schedule := value.EraseSchedule; schedule != nil {
		if schedule.Reason != EraseScheduleReasonStartOver || schedule.At.IsZero() || schedule.At.Nanosecond() != 0 || schedule.At.UTC().Year() > 9999 {
			return invalid("status hosted erase schedule")
		}
	}
	return nil
}

type operationResultWire struct {
	Backup        string `json:"backup"`
	CompletedAt   string `json:"completedAt,omitempty"`
	Kind          string `json:"kind"`
	State         string `json:"state"`
	UpgradeStatus string `json:"upgradeStatus"`
}

// MarshalJSON uses the protocol's sorted-key canonical representation rather
// than Go declaration order. Other runtimes use sorted JSON keys as well.
func (w statusResultWire) MarshalJSON() ([]byte, error) {
	value := map[string]any{
		"assignments":  w.Assignments,
		"backup":       w.Backup,
		"endpoint":     w.Endpoint,
		"kind":         w.Kind,
		"reachability": w.Reachability,
		"revision":     w.Revision,
		"state":        w.State,
		"storage":      w.Storage,
		"syncLag":      w.SyncLag,
		"updateStatus": w.UpdateStatus,
		"version":      w.Version,
	}
	if w.ProviderIdentity != "" {
		value["providerIdentity"] = w.ProviderIdentity
	}
	if w.TrustHead != nil {
		value["trustHead"] = w.TrustHead
	}
	if len(w.CentralLink) > 0 {
		value["centralLink"] = w.CentralLink
	}
	if w.Hosted != nil {
		value["hosted"] = w.Hosted
	}
	return json.Marshal(value)
}

type statusResultLegacyWire struct {
	Kind     string `json:"kind"`
	Revision string `json:"revision"`
	State    string `json:"state"`
}
type problemWire struct {
	Category        NodeSyncProblem `json:"category"`
	Kind            string          `json:"kind"`
	MinimumProtocol uint16          `json:"minimumProtocol,omitempty"`
	Reason          ProblemReason   `json:"reason,omitempty"`
}
type changeWire struct {
	FlagsOnly        bool    `json:"flagsOnly,omitempty"`
	HasCalendarPart  bool    `json:"hasCalendarPart,omitempty"`
	Kind             string  `json:"kind"`
	LogicalMailboxID string  `json:"logicalMailboxID"`
	MessageID        *string `json:"messageID"`
	ThreadID         *string `json:"threadID"`
}
type mailboxAssignmentWire struct {
	LogicalMailboxID string `json:"logicalMailboxID"`
	MailboxHandle    string `json:"mailboxHandle"`
}
type discoveredMailboxWire struct {
	DisplayName      string  `json:"displayName"`
	LogicalMailboxID *string `json:"logicalMailboxID"`
	MailboxHandle    string  `json:"mailboxHandle"`
	Role             string  `json:"role"`
	AuthorityEpoch   string  `json:"authorityEpoch,omitempty"`
}

// MarshalJSON keeps the nested assignment object in the same recursively
// sorted-key form as the Swift canonical codec. The top-level status/result
// envelopes already use the same map-based encoder; without this method a
// newly added authorityEpoch is emitted in declaration order and is rejected
// by strict peer decoders.
func (w discoveredMailboxWire) MarshalJSON() ([]byte, error) {
	value := map[string]any{
		"displayName":      w.DisplayName,
		"logicalMailboxID": w.LogicalMailboxID,
		"mailboxHandle":    w.MailboxHandle,
		"role":             w.Role,
	}
	if w.AuthorityEpoch != "" {
		value["authorityEpoch"] = w.AuthorityEpoch
	}
	return json.Marshal(value)
}

type operationEnvelopeWire struct {
	AccountID        string             `json:"accountID"`
	Actor            operationActorWire `json:"actor"`
	AuthorityEpoch   string             `json:"authorityEpoch"`
	ClientID         string             `json:"clientID"`
	IdempotencyKey   string             `json:"idempotencyKey"`
	IssuedAt         string             `json:"issuedAt"`
	Kind             string             `json:"kind"`
	LogicalMailboxID string             `json:"logicalMailboxID"`
	NodeID           string             `json:"nodeID"`
	Operation        json.RawMessage    `json:"operation"`
	Signature        string             `json:"signature"`
	TrustEpoch       string             `json:"trustEpoch"`
}

type unsignedOperationWire struct {
	AccountID        string             `json:"accountID"`
	Actor            operationActorWire `json:"actor"`
	AuthorityEpoch   string             `json:"authorityEpoch"`
	ClientID         string             `json:"clientID"`
	IdempotencyKey   string             `json:"idempotencyKey"`
	IssuedAt         string             `json:"issuedAt"`
	Kind             string             `json:"kind"`
	LogicalMailboxID string             `json:"logicalMailboxID"`
	NodeID           string             `json:"nodeID"`
	Operation        json.RawMessage    `json:"operation"`
	TrustEpoch       string             `json:"trustEpoch"`
}

// operationActorWire is the signed actor; declaration order is the canonical order.
type operationActorWire struct {
	Origin  string `json:"origin"`
	RunID   string `json:"runID,omitempty"`
	Surface string `json:"surface,omitempty"`
}

func actorWire(actor activity.OperationActor) operationActorWire {
	return operationActorWire{Origin: string(actor.Origin), RunID: actor.RunID, Surface: actor.Surface}
}

type saveDraftVariantWire struct {
	BCC               *[]string `json:"bcc,omitempty"`
	BodyMarkdown      string    `json:"bodyMarkdown,omitempty"`
	BodyMarkdownBytes uint32    `json:"bodyMarkdownBytes,omitempty"`
	DraftID           string    `json:"draftID"`
	ExpectedRevision  string    `json:"expectedRevision"`
	Kind              string    `json:"kind"`
	RFC5322           string    `json:"rfc5322,omitempty"`
	RFC5322Bytes      uint32    `json:"rfc5322Bytes"`
	RFC5322Digest     string    `json:"rfc5322Digest,omitempty"`
}

// saveDraftWire emits the inline form (rfc5322 + rfc5322Bytes) or, for a referenced
// save, the digest form (rfc5322Bytes + rfc5322Digest). validate() admits exactly one.
func saveDraftWire(v OperationVariant) saveDraftVariantWire {
	wire := saveDraftVariantWire{BCC: optionalBccWire(v.BCC), DraftID: v.DraftID, ExpectedRevision: v.ExpectedRevision, Kind: v.Kind}
	if v.RFC5322Digest != nil {
		wire.RFC5322Bytes = v.RFC5322Bytes
		wire.RFC5322Digest = base64.RawURLEncoding.EncodeToString(v.RFC5322Digest)
	} else {
		wire.RFC5322 = base64.RawURLEncoding.EncodeToString(v.RFC5322)
		wire.RFC5322Bytes = uint32(len(v.RFC5322))
	}
	if len(v.BodyMarkdown) > 0 {
		wire.BodyMarkdown = base64.RawURLEncoding.EncodeToString(v.BodyMarkdown)
		wire.BodyMarkdownBytes = uint32(len(v.BodyMarkdown))
	}
	return wire
}

func optionalBccWire(values []string) *[]string {
	if len(values) == 0 {
		return nil
	}
	copyValues := append([]string(nil), values...)
	return &copyValues
}

type draftRevisionVariantWire struct {
	DraftID          string `json:"draftID"`
	ExpectedRevision string `json:"expectedRevision"`
	Kind             string `json:"kind"`
}
type setLabelsVariantWire struct {
	AddLabelIDs    []string `json:"addLabelIDs"`
	Kind           string   `json:"kind"`
	MessageIDs     []string `json:"messageIDs"`
	RemoveLabelIDs []string `json:"removeLabelIDs"`
}
type setReadVariantWire struct {
	Kind       string   `json:"kind"`
	MessageIDs []string `json:"messageIDs"`
	Read       bool     `json:"read"`
}
type messageIDsVariantWire struct {
	Kind       string   `json:"kind"`
	MessageIDs []string `json:"messageIDs"`
}
type setFlaggedVariantWire struct {
	Flagged    bool     `json:"flagged"`
	Kind       string   `json:"kind"`
	MessageIDs []string `json:"messageIDs"`
}
type moveVariantWire struct {
	DestinationMailboxPath string   `json:"destinationMailboxPath"`
	Kind                   string   `json:"kind"`
	MessageIDs             []string `json:"messageIDs"`
}
type scheduleJobVariantWire struct {
	DueAt   string `json:"dueAt"`
	JobID   string `json:"jobID"`
	JobKind string `json:"jobKind"`
	Kind    string `json:"kind"`
	Payload string `json:"payload"`
}
type updateScheduledJobVariantWire struct {
	DueAt   *string `json:"dueAt,omitempty"`
	JobID   string  `json:"jobID"`
	Kind    string  `json:"kind"`
	Payload *string `json:"payload,omitempty"`
}
type cancelScheduledJobVariantWire struct {
	JobID string `json:"jobID"`
	Kind  string `json:"kind"`
}

// DecodeLogicalMailboxIDV1 decodes the only wire spelling of an account-local
// mailbox identity: unpadded raw-base64url for exactly 32 nonzero bytes.
func DecodeLogicalMailboxIDV1(value string) (identity.LogicalMailboxID, error) {
	raw, err := decodeBase64URL(value)
	if err != nil || len(raw) != 32 || bytes.Equal(raw, make([]byte, 32)) {
		return identity.LogicalMailboxID{}, invalid("logical mailbox ID")
	}
	return identity.NewLogicalMailboxID(raw)
}

func encodeLogicalMailboxIDV1(value identity.LogicalMailboxID) (string, error) {
	if value == (identity.LogicalMailboxID{}) {
		return "", invalid("logical mailbox ID")
	}
	return base64.RawURLEncoding.EncodeToString(value.Bytes()), nil
}

func decodeLogicalMailboxIDsV1(values []string) ([]identity.LogicalMailboxID, error) {
	result := make([]identity.LogicalMailboxID, len(values))
	for index, value := range values {
		decoded, err := DecodeLogicalMailboxIDV1(value)
		if err != nil {
			return nil, err
		}
		result[index] = decoded
	}
	return result, nil
}

func encodeLogicalMailboxIDsV1(values []identity.LogicalMailboxID) ([]string, error) {
	result := make([]string, len(values))
	for index, value := range values {
		encoded, err := encodeLogicalMailboxIDV1(value)
		if err != nil {
			return nil, err
		}
		result[index] = encoded
	}
	return result, nil
}

func decodeChangesV1(values []changeWire) ([]Change, error) {
	result := make([]Change, len(values))
	for index, value := range values {
		logical, err := DecodeLogicalMailboxIDV1(value.LogicalMailboxID)
		if err != nil {
			return nil, err
		}
		result[index] = Change{HasCalendarPart: value.HasCalendarPart, FlagsOnly: value.FlagsOnly, Kind: value.Kind, LogicalMailboxID: logical, MessageID: value.MessageID, ThreadID: value.ThreadID}
	}
	return result, nil
}

func encodeChangesV1(values []Change) ([]changeWire, error) {
	result := make([]changeWire, len(values))
	for index, value := range values {
		logical, err := encodeLogicalMailboxIDV1(value.LogicalMailboxID)
		if err != nil {
			return nil, err
		}
		result[index] = changeWire{FlagsOnly: value.FlagsOnly, HasCalendarPart: value.HasCalendarPart, Kind: value.Kind, LogicalMailboxID: logical, MessageID: value.MessageID, ThreadID: value.ThreadID}
	}
	return result, nil
}

func decodeMailboxAssignmentsV1(values []mailboxAssignmentWire) ([]MailboxAssignment, error) {
	result := make([]MailboxAssignment, len(values))
	for index, value := range values {
		logical, err := DecodeLogicalMailboxIDV1(value.LogicalMailboxID)
		if err != nil {
			return nil, err
		}
		result[index] = MailboxAssignment{LogicalMailboxID: logical, MailboxHandle: value.MailboxHandle}
	}
	return result, nil
}

func encodeMailboxAssignmentsV1(values []MailboxAssignment) ([]mailboxAssignmentWire, error) {
	result := make([]mailboxAssignmentWire, len(values))
	for index, value := range values {
		logical, err := encodeLogicalMailboxIDV1(value.LogicalMailboxID)
		if err != nil {
			return nil, err
		}
		result[index] = mailboxAssignmentWire{LogicalMailboxID: logical, MailboxHandle: value.MailboxHandle}
	}
	return result, nil
}

func decodeDiscoveredMailboxesV1(values []discoveredMailboxWire) ([]DiscoveredMailbox, error) {
	result := make([]DiscoveredMailbox, len(values))
	for index, value := range values {
		var logical *identity.LogicalMailboxID
		if value.LogicalMailboxID != nil {
			decoded, err := DecodeLogicalMailboxIDV1(*value.LogicalMailboxID)
			if err != nil {
				return nil, err
			}
			logical = &decoded
		}
		result[index] = DiscoveredMailbox{DisplayName: value.DisplayName, LogicalMailboxID: logical, MailboxHandle: value.MailboxHandle, Role: value.Role, AuthorityEpoch: value.AuthorityEpoch}
	}
	return result, nil
}

func encodeDiscoveredMailboxesV1(values []DiscoveredMailbox) ([]discoveredMailboxWire, error) {
	result := make([]discoveredMailboxWire, len(values))
	for index, value := range values {
		var logical *string
		if value.LogicalMailboxID != nil {
			encoded, err := encodeLogicalMailboxIDV1(*value.LogicalMailboxID)
			if err != nil {
				return nil, err
			}
			logical = &encoded
		}
		result[index] = discoveredMailboxWire{DisplayName: value.DisplayName, LogicalMailboxID: logical, MailboxHandle: value.MailboxHandle, Role: value.Role, AuthorityEpoch: value.AuthorityEpoch}
	}
	return result, nil
}

// NewUnsignedOperationV2 constructs the signature preimage without exposing a
// fake signature. It is the only valid input to canonical/transcript helpers.
func NewUnsignedOperationV2(value UnsignedOperation) (UnsignedOperation, error) {
	if err := value.validate(); err != nil {
		return UnsignedOperation{}, err
	}
	return value, nil
}

// NewSignedOperationV2 attaches the fixed-width P-256 signature to a validated
// unsigned operation. It intentionally does not perform crypto verification.
func NewSignedOperationV2(unsigned UnsignedOperation, signature []byte) (Operation, error) {
	if err := unsigned.validate(); err != nil || len(signature) != 64 {
		return Operation{}, invalid("operation")
	}
	value := Operation{Unsigned: unsigned, Signature: append([]byte(nil), signature...)}
	if err := value.validate(); err != nil {
		return Operation{}, err
	}
	return value, nil
}

// DecodeOperationV2 rejects noncanonical signed envelopes before any future
// key lookup or signature verification can run.
func DecodeOperationV2(raw []byte) (Operation, error) {
	if len(raw) == 0 || len(raw) > maxCanonicalOperationBytes {
		return Operation{}, invalid("operation size")
	}
	var w operationEnvelopeWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.operation.v2" {
		return Operation{}, invalid("operation")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return Operation{}, err
	}
	variant, err := decodeOperationVariantV1(w.Operation)
	if err != nil {
		return Operation{}, err
	}
	signature, err := decodeBase64URL(w.Signature)
	if err != nil || len(signature) != 64 {
		return Operation{}, invalid("operation signature")
	}
	unsigned, err := NewUnsignedOperationV2(UnsignedOperation{AccountID: w.AccountID, Actor: activity.OperationActor{Origin: activity.Origin(w.Actor.Origin), RunID: w.Actor.RunID, Surface: w.Actor.Surface}, AuthorityEpoch: w.AuthorityEpoch, ClientID: w.ClientID, IdempotencyKey: w.IdempotencyKey, IssuedAt: w.IssuedAt, LogicalMailboxID: logical, NodeID: w.NodeID, TrustEpoch: w.TrustEpoch, Variant: variant})
	if err != nil {
		return Operation{}, err
	}
	return NewSignedOperationV2(unsigned, signature)
}

func EncodeOperationV2(value Operation) ([]byte, error) {
	if err := value.validate(); err != nil {
		return nil, err
	}
	return encodeOperationV2Unchecked(value)
}

func encodeOperationV2Unchecked(value Operation) ([]byte, error) {
	variant, err := encodeOperationVariantV1(value.Unsigned.Variant)
	if err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(value.Unsigned.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	raw, err := canonicalJSON(operationEnvelopeWire{AccountID: value.Unsigned.AccountID, Actor: actorWire(value.Unsigned.Actor), AuthorityEpoch: value.Unsigned.AuthorityEpoch, ClientID: value.Unsigned.ClientID, IdempotencyKey: value.Unsigned.IdempotencyKey, IssuedAt: value.Unsigned.IssuedAt, Kind: "node-sync.operation.v2", LogicalMailboxID: logical, NodeID: value.Unsigned.NodeID, Operation: variant, Signature: base64.RawURLEncoding.EncodeToString(value.Signature), TrustEpoch: value.Unsigned.TrustEpoch})
	if err != nil || len(raw) > maxCanonicalOperationBytes {
		return nil, invalid("operation size")
	}
	return raw, nil
}

func CanonicalUnsignedOperationV2(value UnsignedOperation) ([]byte, error) {
	if err := value.validate(); err != nil {
		return nil, err
	}
	return canonicalUnsignedUnchecked(value)
}

// OperationTranscriptV2 is exactly u32be(len(domain)) || domain ||
// u32be(len(version)) || u16be(1) || u32be(len(unsigned)) || unsigned,
// where unsigned is CanonicalUnsignedOperationV2(value). Signature is omitted.
func OperationTranscriptV2(value UnsignedOperation) ([]byte, error) {
	unsigned, err := CanonicalUnsignedOperationV2(value)
	if err != nil {
		return nil, err
	}
	return lengthPrefixed([]byte("Plainpost.NodeSyncOperation.v2"), u16(1), unsigned), nil
}

func decodeOperationVariantV1(raw []byte) (OperationVariant, error) {
	var head struct {
		Kind string `json:"kind"`
	}
	if len(raw) == 0 || !utf8.Valid(raw) || json.Unmarshal(raw, &head) != nil {
		return OperationVariant{}, invalid("operation variant")
	}
	switch head.Kind {
	case "save_draft":
		var w saveDraftVariantWire
		if err := decodeCanonical(raw, &w); err != nil {
			return OperationVariant{}, err
		}
		var b, digest []byte
		var err error
		switch {
		case w.RFC5322 != "" && w.RFC5322Digest == "":
			b, err = decodeBase64URL(w.RFC5322)
			if err != nil || uint64(len(b)) != uint64(w.RFC5322Bytes) {
				return OperationVariant{}, invalid("save draft bytes")
			}
		case w.RFC5322 == "" && w.RFC5322Digest != "":
			digest, err = decodeBase64URL(w.RFC5322Digest)
			if err != nil || len(digest) != sha256.Size {
				return OperationVariant{}, invalid("save draft digest")
			}
		default:
			return OperationVariant{}, invalid("save draft content")
		}
		if w.BCC != nil && len(*w.BCC) == 0 {
			return OperationVariant{}, invalid("save draft bcc")
		}
		bcc := []string(nil)
		if w.BCC != nil {
			bcc = append([]string(nil), (*w.BCC)...)
		}
		var markdown []byte
		if w.BodyMarkdown != "" || w.BodyMarkdownBytes != 0 {
			markdown, err = decodeBase64URL(w.BodyMarkdown)
			if err != nil || len(markdown) == 0 || uint64(len(markdown)) != uint64(w.BodyMarkdownBytes) {
				return OperationVariant{}, invalid("save draft markdown")
			}
		}
		v := OperationVariant{Kind: w.Kind, DraftID: w.DraftID, ExpectedRevision: w.ExpectedRevision, RFC5322: b, RFC5322Bytes: w.RFC5322Bytes, RFC5322Digest: digest, BCC: bcc, BodyMarkdown: markdown}
		return v, v.validate()
	case "delete_draft", "send":
		var w draftRevisionVariantWire
		if err := decodeCanonical(raw, &w); err != nil {
			return OperationVariant{}, err
		}
		v := OperationVariant{Kind: w.Kind, DraftID: w.DraftID, ExpectedRevision: w.ExpectedRevision}
		return v, v.validate()
	case "set_labels":
		var w setLabelsVariantWire
		if err := decodeCanonical(raw, &w); err != nil {
			return OperationVariant{}, err
		}
		v := OperationVariant{Kind: w.Kind, MessageIDs: w.MessageIDs, AddLabelIDs: w.AddLabelIDs, RemoveLabelIDs: w.RemoveLabelIDs}
		return v, v.validate()
	case "set_read":
		var w setReadVariantWire
		if err := decodeCanonical(raw, &w); err != nil {
			return OperationVariant{}, err
		}
		r := w.Read
		v := OperationVariant{Kind: w.Kind, MessageIDs: w.MessageIDs, Read: &r}
		return v, v.validate()
	case "archive", "delete":
		var w messageIDsVariantWire
		if err := decodeCanonical(raw, &w); err != nil {
			return OperationVariant{}, err
		}
		v := OperationVariant{Kind: w.Kind, MessageIDs: w.MessageIDs}
		return v, v.validate()
	case "set_flagged":
		var w setFlaggedVariantWire
		if err := decodeCanonical(raw, &w); err != nil {
			return OperationVariant{}, err
		}
		f := w.Flagged
		v := OperationVariant{Kind: w.Kind, MessageIDs: w.MessageIDs, Flagged: &f}
		return v, v.validate()
	case "move":
		var w moveVariantWire
		if err := decodeCanonical(raw, &w); err != nil {
			return OperationVariant{}, err
		}
		v := OperationVariant{Kind: w.Kind, MessageIDs: w.MessageIDs, DestinationMailboxPath: w.DestinationMailboxPath}
		return v, v.validate()
	case "schedule_job":
		var w scheduleJobVariantWire
		if err := decodeCanonical(raw, &w); err != nil {
			return OperationVariant{}, err
		}
		payload, err := decodeBase64URL(w.Payload)
		if err != nil {
			return OperationVariant{}, invalid("schedule job payload")
		}
		v := OperationVariant{Kind: w.Kind, JobID: w.JobID, JobKind: w.JobKind, DueAt: w.DueAt, JobPayload: payload}
		return v, v.validate()
	case "update_scheduled_job":
		var w updateScheduledJobVariantWire
		if err := decodeCanonical(raw, &w); err != nil {
			return OperationVariant{}, err
		}
		v := OperationVariant{Kind: w.Kind, JobID: w.JobID}
		if w.DueAt != nil {
			if *w.DueAt == "" {
				return OperationVariant{}, invalid("update scheduled job due")
			}
			v.DueAt = *w.DueAt
		}
		if w.Payload != nil {
			payload, err := decodeBase64URL(*w.Payload)
			if err != nil {
				return OperationVariant{}, invalid("update scheduled job payload")
			}
			v.JobPayload = payload
		}
		return v, v.validate()
	case "cancel_scheduled_job":
		var w cancelScheduledJobVariantWire
		if err := decodeCanonical(raw, &w); err != nil {
			return OperationVariant{}, err
		}
		v := OperationVariant{Kind: w.Kind, JobID: w.JobID}
		return v, v.validate()
	default:
		return OperationVariant{}, invalid("operation variant kind")
	}
}
func encodeOperationVariantV1(v OperationVariant) (json.RawMessage, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	var wire any
	switch v.Kind {
	case "save_draft":
		wire = saveDraftWire(v)
	case "delete_draft", "send":
		wire = draftRevisionVariantWire{DraftID: v.DraftID, ExpectedRevision: v.ExpectedRevision, Kind: v.Kind}
	case "set_labels":
		wire = setLabelsVariantWire{AddLabelIDs: v.AddLabelIDs, Kind: v.Kind, MessageIDs: v.MessageIDs, RemoveLabelIDs: v.RemoveLabelIDs}
	case "set_read":
		wire = setReadVariantWire{Kind: v.Kind, MessageIDs: v.MessageIDs, Read: *v.Read}
	case "archive", "delete":
		wire = messageIDsVariantWire{Kind: v.Kind, MessageIDs: v.MessageIDs}
	case "set_flagged":
		wire = setFlaggedVariantWire{Flagged: *v.Flagged, Kind: v.Kind, MessageIDs: v.MessageIDs}
	case "move":
		wire = moveVariantWire{DestinationMailboxPath: v.DestinationMailboxPath, Kind: v.Kind, MessageIDs: v.MessageIDs}
	case "schedule_job", "update_scheduled_job", "cancel_scheduled_job":
		wire = scheduledJobVariantWire(v)
	}
	raw, err := canonicalJSON(wire)
	return json.RawMessage(raw), err
}

func DecodeDeltaRequestV1(raw []byte) (DeltaRequest, error) {
	var w deltaRequestWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.delta-request.v1" {
		return DeltaRequest{}, invalid("delta request")
	}
	v := DeltaRequest{After: w.After, Limit: w.Limit, WaitMilliseconds: w.WaitMilliseconds, CalendarFlags: w.CalendarFlags}
	return v, v.validate()
}
func EncodeDeltaRequestV1(v DeltaRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(deltaRequestWire{After: v.After, CalendarFlags: v.CalendarFlags, Kind: "node-sync.delta-request.v1", Limit: v.Limit, WaitMilliseconds: v.WaitMilliseconds})
}
func DecodeMessageRequestV1(raw []byte) (MessageRequest, error) {
	var w messageRequestWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.message-request.v1" {
		return MessageRequest{}, invalid("message request")
	}
	v := MessageRequest{MessageID: w.MessageID}
	return v, v.validate()
}
func EncodeMessageRequestV1(v MessageRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(messageRequestWire{Kind: "node-sync.message-request.v1", MessageID: v.MessageID})
}
func DecodeAttachmentRequestV1(raw []byte) (AttachmentRequest, error) {
	var w attachmentRequestWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.attachment-request.v1" {
		return AttachmentRequest{}, invalid("attachment request")
	}
	v := AttachmentRequest{AttachmentID: w.AttachmentID}
	return v, v.validate()
}
func EncodeAttachmentRequestV1(v AttachmentRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(attachmentRequestWire{AttachmentID: v.AttachmentID, Kind: "node-sync.attachment-request.v1"})
}
func DecodeGoogleProvisionRequestV1(raw []byte) (GoogleProvisionRequest, error) {
	var w googleProvisionRequestWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.google-provision-request.v1" {
		return GoogleProvisionRequest{}, invalid("google provision request")
	}
	v := GoogleProvisionRequest{AuthorizationCode: w.AuthorizationCode, ClientID: w.ClientID, CodeVerifier: w.CodeVerifier, RedirectURI: w.RedirectURI}
	return v, v.validate()
}
func EncodeGoogleProvisionRequestV1(v GoogleProvisionRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(googleProvisionRequestWire{AuthorizationCode: v.AuthorizationCode, ClientID: v.ClientID, CodeVerifier: v.CodeVerifier, Kind: "node-sync.google-provision-request.v1", RedirectURI: v.RedirectURI})
}
func DecodeMailboxAssignmentsRequestV1(raw []byte) (MailboxAssignmentsRequest, error) {
	var w mailboxAssignmentsRequestWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.mailbox-assignments-request.v1" {
		return MailboxAssignmentsRequest{}, invalid("mailbox assignments request")
	}
	assignments, err := decodeMailboxAssignmentsV1(w.Assignments)
	if err != nil {
		return MailboxAssignmentsRequest{}, err
	}
	v := MailboxAssignmentsRequest{Assignments: assignments}
	return v, v.validate()
}
func EncodeMailboxAssignmentsRequestV1(v MailboxAssignmentsRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	assignments, err := encodeMailboxAssignmentsV1(v.Assignments)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(mailboxAssignmentsRequestWire{Assignments: assignments, Kind: "node-sync.mailbox-assignments-request.v1"})
}
func DecodeStatusRequestV1(raw []byte) (StatusRequest, error) {
	var w statusRequestWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.status-request.v1" {
		return StatusRequest{}, invalid("status request")
	}
	return StatusRequest{}, nil
}
func EncodeStatusRequestV1(v StatusRequest) ([]byte, error) {
	return canonicalJSON(statusRequestWire{Kind: "node-sync.status-request.v1"})
}

func DecodeProviderSyncRequestV1(raw []byte) (ProviderSyncRequest, error) {
	var w providerSyncRequestWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.provider-sync-request.v1" {
		return ProviderSyncRequest{}, invalid("provider sync request")
	}
	return ProviderSyncRequest{}, nil
}

func EncodeProviderSyncRequestV1(ProviderSyncRequest) ([]byte, error) {
	return canonicalJSON(providerSyncRequestWire{Kind: "node-sync.provider-sync-request.v1"})
}
func DecodeBackupRequestV1(raw []byte) (BackupRequest, error) {
	var w backupRequestWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.backup-request.v1" {
		return BackupRequest{}, invalid("backup request")
	}
	return BackupRequest{}, nil
}
func EncodeBackupRequestV1(v BackupRequest) ([]byte, error) {
	return canonicalJSON(backupRequestWire{Kind: "node-sync.backup-request.v1"})
}
func DecodeEraseRequestV1(raw []byte) (EraseRequest, error) {
	var w eraseRequestWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.erase-request.v1" {
		return EraseRequest{}, invalid("erase request")
	}
	v := EraseRequest{Confirmation: w.Confirmation}
	return v, v.validate()
}
func EncodeEraseRequestV1(v EraseRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(eraseRequestWire{Confirmation: v.Confirmation, Kind: "node-sync.erase-request.v1"})
}
func DecodeOperationResultV1(raw []byte) (OperationResult, error) {
	var w operationResultWire
	if err := decodeCanonical(raw, &w); err != nil || (w.Kind != "node-sync.operation-result.v1" && w.Kind != "node-sync.backup-result.v1" && w.Kind != "node-sync.erase-result.v1") {
		return OperationResult{}, invalid("operation result")
	}
	// The operation envelopes have closed, route-specific state machines. Do
	// not let the generic result decoder turn an unknown state into readiness.
	switch w.Kind {
	case "node-sync.backup-result.v1":
		state := BackupOperationState(w.State)
		if !state.valid() || (state == BackupOperationVerified && (w.Backup != "verified" || w.UpgradeStatus != "ready")) || (state == BackupOperationUncertain && (w.Backup != "uncertain" || w.UpgradeStatus != "blocked")) {
			return OperationResult{}, invalid("backup operation result")
		}
	case "node-sync.erase-result.v1":
		if !EraseOperationState(w.State).valid() || w.Backup != "unchanged" || w.UpgradeStatus != "blocked" {
			return OperationResult{}, invalid("erase operation result")
		}
	}
	v := OperationResult{State: OperationResultState(w.State), Backup: OperationResultBackupState(w.Backup), CompletedAt: w.CompletedAt, UpgradeStatus: OperationResultUpgradeStatus(w.UpgradeStatus)}
	return v, v.validate()
}
func EncodeOperationResultV1(v OperationResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(operationResultWire{Backup: string(v.Backup), CompletedAt: v.CompletedAt, Kind: "node-sync.operation-result.v1", State: string(v.State), UpgradeStatus: string(v.UpgradeStatus)})
}
func EncodeBackupOperationResultV1(v BackupOperationResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	backupState, upgradeStatus := "verified", "ready"
	if v.State == "uncertain" {
		backupState, upgradeStatus = "uncertain", "blocked"
	}
	return canonicalJSON(operationResultWire{Backup: backupState, CompletedAt: v.CompletedAt, Kind: "node-sync.backup-result.v1", State: string(v.State), UpgradeStatus: upgradeStatus})
}
func EncodeEraseOperationResultV1(v EraseOperationResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(operationResultWire{Backup: "unchanged", Kind: "node-sync.erase-result.v1", State: string(v.State), UpgradeStatus: "blocked"})
}
func DecodeDeltaPageV1(raw []byte) (DeltaPage, error) {
	var w deltaPageWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.delta-page.v1" {
		return DeltaPage{}, invalid("delta page")
	}
	changes, err := decodeChangesV1(w.Changes)
	if err != nil {
		return DeltaPage{}, err
	}
	v := DeltaPage{Changes: changes, NextCursor: w.NextCursor, Revision: w.Revision}
	return v, v.validate()
}
func EncodeDeltaPageV1(v DeltaPage) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	changes, err := encodeChangesV1(v.Changes)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(deltaPageWire{Changes: changes, Kind: "node-sync.delta-page.v1", NextCursor: v.NextCursor, Revision: v.Revision})
}
func DecodeMessageResultV1(raw []byte) (MessageResult, error) {
	var w messageResultWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.message-result.v1" {
		return MessageResult{}, invalid("message result")
	}
	v := MessageResult{Message: w.Message}
	return v, v.validate()
}
func EncodeMessageResultV1(v MessageResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(messageResultWire{Kind: "node-sync.message-result.v1", Message: v.Message})
}
func DecodeAttachmentResultV1(raw []byte) (AttachmentResult, error) {
	var w attachmentResultWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.attachment-result.v1" {
		return AttachmentResult{}, invalid("attachment result")
	}
	v := AttachmentResult{Attachment: w.Attachment}
	return v, v.validate()
}
func EncodeAttachmentResultV1(v AttachmentResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(attachmentResultWire{Attachment: v.Attachment, Kind: "node-sync.attachment-result.v1"})
}
func DecodeMutationResultV1(raw []byte) (MutationResult, error) {
	var w mutationResultWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.mutation-result.v1" {
		return MutationResult{}, invalid("mutation result")
	}
	v := MutationResult{IdempotencyKey: w.IdempotencyKey, State: w.State}
	return v, v.validate()
}
func EncodeMutationResultV1(v MutationResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(mutationResultWire{IdempotencyKey: v.IdempotencyKey, Kind: "node-sync.mutation-result.v1", State: v.State})
}
func DecodeDraftStateV1(raw []byte) (DraftState, error) {
	var w draftStateWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.draft-state.v1" {
		return DraftState{}, invalid("draft state")
	}
	v := DraftState{DraftID: w.DraftID, Revision: w.Revision, State: w.State}
	return v, v.validate()
}
func EncodeDraftStateV1(v DraftState) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(draftStateWire{DraftID: v.DraftID, Kind: "node-sync.draft-state.v1", Revision: v.Revision, State: v.State})
}
func DecodeGoogleProvisionResultV1(raw []byte) (GoogleProvisionResult, error) {
	var w googleProvisionResultWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.google-provision-result.v1" {
		return GoogleProvisionResult{}, invalid("google provision result")
	}
	discovered, err := decodeDiscoveredMailboxesV1(w.DiscoveredMailboxes)
	if err != nil {
		return GoogleProvisionResult{}, err
	}
	v := GoogleProvisionResult{DiscoveredMailboxes: discovered, ProviderIdentity: w.ProviderIdentity}
	return v, v.validate()
}
func EncodeGoogleProvisionResultV1(v GoogleProvisionResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	discovered, err := encodeDiscoveredMailboxesV1(v.DiscoveredMailboxes)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(googleProvisionResultWire{DiscoveredMailboxes: discovered, Kind: "node-sync.google-provision-result.v1", ProviderIdentity: v.ProviderIdentity})
}
func DecodeMailboxAssignmentsResultV1(raw []byte) (MailboxAssignmentsResult, error) {
	var w mailboxAssignmentsResultWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.mailbox-assignments-result.v1" {
		return MailboxAssignmentsResult{}, invalid("mailbox assignments result")
	}
	assignments, err := decodeDiscoveredMailboxesV1(w.Assignments)
	if err != nil {
		return MailboxAssignmentsResult{}, err
	}
	v := MailboxAssignmentsResult{Assignments: assignments}
	return v, v.validate()
}
func EncodeMailboxAssignmentsResultV1(v MailboxAssignmentsResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	assignments, err := encodeDiscoveredMailboxesV1(v.Assignments)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(mailboxAssignmentsResultWire{Assignments: assignments, Kind: "node-sync.mailbox-assignments-result.v1"})
}
func DecodeStatusResultV1(raw []byte) (StatusResult, error) {
	// v1 status originally contained only kind/revision/state. Keep decoding
	// that canonical shape so a rolling upgrade does not strand existing
	// clients while richer diagnostics are introduced as optional fields.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err == nil {
		if _, hasAssignments := fields["assignments"]; !hasAssignments {
			var legacy statusResultLegacyWire
			if err := decodeCanonical(raw, &legacy); err != nil || legacy.Kind != "node-sync.status-result.v1" {
				return StatusResult{}, invalid("status result")
			}
			value := StatusResult{Revision: legacy.Revision, State: legacy.State, Version: "unknown", Reachability: "unknown", SyncLag: "unknown", Storage: "unknown", Assignments: []DiscoveredMailbox{}, Backup: "unknown", Endpoint: "unknown", UpdateStatus: "unknown"}
			return value, value.validate()
		}
	}
	var w statusResultWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.status-result.v1" {
		return StatusResult{}, invalid("status result")
	}
	optional := 0
	if _, ok := fields["providerIdentity"]; ok {
		optional++
	}
	if _, ok := fields["trustHead"]; ok {
		optional++
	}
	if _, ok := fields["centralLink"]; ok {
		optional++
	}
	if _, ok := fields["hosted"]; ok {
		optional++
	}
	if len(fields) != 11+optional { // the rich variant has eight diagnostics plus kind/revision/state, and the optional providerIdentity, trustHead, centralLink and hosted
		return StatusResult{}, invalid("partial status result")
	}
	for _, key := range []string{"assignments", "backup", "endpoint", "reachability", "storage", "syncLag", "updateStatus", "version"} {
		if _, ok := fields[key]; !ok {
			return StatusResult{}, invalid("partial status result")
		}
	}
	assignments, err := decodeDiscoveredMailboxesV1(w.Assignments)
	if err != nil {
		return StatusResult{}, err
	}
	v := StatusResult{Revision: w.Revision, State: w.State, Version: w.Version, Reachability: w.Reachability, SyncLag: w.SyncLag, Storage: w.Storage, ProviderIdentity: w.ProviderIdentity, Assignments: assignments, Backup: w.Backup, Endpoint: w.Endpoint, UpdateStatus: w.UpdateStatus}
	if w.TrustHead != nil {
		v.TrustHead = &TrustHeadCheckpoint{Epoch: w.TrustHead.Epoch, Revision: w.TrustHead.Revision, CommitDigest: w.TrustHead.CommitDigest}
	}
	if len(w.CentralLink) > 0 {
		v.CentralLink = append(json.RawMessage(nil), w.CentralLink...)
	}
	if w.Hosted != nil {
		hosted, err := decodeHostedStatus(*w.Hosted)
		if err != nil {
			return StatusResult{}, err
		}
		v.Hosted = &hosted
	}
	return v, v.validate()
}
func EncodeStatusResultV1(v StatusResult) ([]byte, error) {
	if v.Assignments == nil {
		v.Assignments = []DiscoveredMailbox{}
	}
	if err := v.validate(); err != nil {
		return nil, err
	}
	if v.Version == "" {
		v.Version = "unknown"
	}
	if v.Reachability == "" {
		v.Reachability = "unknown"
	}
	if v.SyncLag == "" {
		v.SyncLag = "unknown"
	}
	if v.Storage == "" {
		v.Storage = "unknown"
	}
	if v.Backup == "" {
		v.Backup = "unknown"
	}
	if v.Endpoint == "" {
		v.Endpoint = "unknown"
	}
	if v.UpdateStatus == "" {
		v.UpdateStatus = "unknown"
	}
	assignments, err := encodeDiscoveredMailboxesV1(v.Assignments)
	if err != nil {
		return nil, err
	}
	wire := statusResultWire{Kind: "node-sync.status-result.v1", Revision: v.Revision, State: v.State, Version: v.Version, Reachability: v.Reachability, SyncLag: v.SyncLag, Storage: v.Storage, ProviderIdentity: v.ProviderIdentity, Assignments: assignments, Backup: v.Backup, Endpoint: v.Endpoint, UpdateStatus: v.UpdateStatus}
	wire.CentralLink = v.CentralLink
	if v.Hosted != nil {
		wire.Hosted = encodeHostedStatus(*v.Hosted)
	}
	if v.TrustHead != nil {
		wire.TrustHead = &trustHeadWire{CommitDigest: v.TrustHead.CommitDigest, Epoch: v.TrustHead.Epoch, Revision: v.TrustHead.Revision}
	}
	return canonicalJSON(wire)
}
func DecodeProblemV1(raw []byte) (Problem, error) {
	var w problemWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != "node-sync.problem.v1" {
		return Problem{}, invalid("problem")
	}
	v := Problem{Category: w.Category, Reason: w.Reason, MinimumProtocol: w.MinimumProtocol}
	return v, v.validate()
}
func EncodeProblemV1(v Problem) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(problemWire{Category: v.Category, Kind: "node-sync.problem.v1", MinimumProtocol: v.MinimumProtocol, Reason: v.Reason})
}

func DecodeSnapshotRequestV1(raw []byte) (SnapshotRequest, error) {
	var wire snapshotRequestWire
	if err := decodeCanonical(raw, &wire); err != nil {
		return SnapshotRequest{}, err
	}
	if wire.Kind != "node-sync.snapshot-request.v1" {
		return SnapshotRequest{}, invalid("snapshot request kind")
	}
	value := SnapshotRequest{After: wire.After, Limit: wire.Limit}
	if err := value.validate(); err != nil {
		return SnapshotRequest{}, err
	}
	return value, nil
}

func EncodeSnapshotRequestV1(value SnapshotRequest) ([]byte, error) {
	if err := value.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(snapshotRequestWire{After: value.After, Kind: "node-sync.snapshot-request.v1", Limit: value.Limit})
}

func DecodeSnapshotPageV1(raw []byte) (SnapshotPage, error) {
	var wire snapshotPageWire
	if err := decodeCanonical(raw, &wire); err != nil {
		return SnapshotPage{}, err
	}
	if wire.Kind != "node-sync.snapshot-page.v1" {
		return SnapshotPage{}, invalid("snapshot page kind")
	}
	value := SnapshotPage{Messages: wire.Messages, NextCursor: wire.NextCursor, Revision: wire.Revision}
	if err := value.validate(); err != nil {
		return SnapshotPage{}, err
	}
	return value, nil
}

func EncodeSnapshotPageV1(value SnapshotPage) ([]byte, error) {
	if err := value.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(snapshotPageWire{Kind: "node-sync.snapshot-page.v1", Messages: value.Messages, NextCursor: value.NextCursor, Revision: value.Revision})
}

func DecodeMutationRequestV1(raw []byte) (MutationRequest, error) {
	var wire mutationRequestWire
	if err := decodeCanonical(raw, &wire); err != nil {
		return MutationRequest{}, err
	}
	if wire.Kind != "node-sync.mutation-request.v1" {
		return MutationRequest{}, invalid("mutation request kind")
	}
	operation, err := decodeBase64URL(wire.CanonicalOperation)
	if err != nil || uint64(len(operation)) != uint64(wire.CanonicalOperationBytes) {
		return MutationRequest{}, invalid("mutation operation")
	}
	value := MutationRequest{CanonicalOperation: operation}
	if err := value.validate(); err != nil {
		return MutationRequest{}, err
	}
	return value, nil
}

func EncodeMutationRequestV1(value MutationRequest) ([]byte, error) {
	if err := value.validate(); err != nil {
		return nil, err
	}
	return canonicalJSON(mutationRequestWire{CanonicalOperation: base64.RawURLEncoding.EncodeToString(value.CanonicalOperation), CanonicalOperationBytes: uint32(len(value.CanonicalOperation)), Kind: "node-sync.mutation-request.v1"})
}

func validNotificationPolicyMode(mode NotificationPolicyMode) bool {
	switch mode {
	case NotificationPolicyRichPreview, NotificationPolicySenderSubject, NotificationPolicyGeneric, NotificationPolicyOff:
		return true
	}
	return false
}
func encodeOptionalLogicalMailbox(value *identity.LogicalMailboxID) (*string, error) {
	if value == nil {
		return nil, nil
	}
	encoded := base64.RawURLEncoding.EncodeToString(value.Bytes())
	if *value == (identity.LogicalMailboxID{}) {
		return nil, invalid("notification policy mailbox")
	}
	return &encoded, nil
}
func decodeOptionalLogicalMailbox(value *string) (*identity.LogicalMailboxID, error) {
	if value == nil {
		return nil, nil
	}
	decoded, err := decodeBase64URL(*value)
	if err != nil || len(decoded) != 32 || bytes.Equal(decoded, make([]byte, 32)) {
		return nil, invalid("notification policy mailbox")
	}
	parsed, err := identity.NewLogicalMailboxID(decoded)
	if err != nil {
		return nil, invalid("notification policy mailbox")
	}
	mailbox := parsed
	return &mailbox, nil
}
func DecodeNotificationPolicyReadRequestV1(raw []byte) (NotificationPolicyReadRequest, error) {
	var wire notificationPolicyReadRequestWire
	if err := decodeCanonical(raw, &wire); err != nil || wire.Kind != "node-sync.notification-policy-read-request.v1" {
		return NotificationPolicyReadRequest{}, invalid("notification policy read request")
	}
	mailbox, err := decodeOptionalLogicalMailbox(wire.LogicalMailboxID)
	if err != nil {
		return NotificationPolicyReadRequest{}, err
	}
	return NotificationPolicyReadRequest{LogicalMailboxID: mailbox}, nil
}
func EncodeNotificationPolicyReadRequestV1(value NotificationPolicyReadRequest) ([]byte, error) {
	mailbox, err := encodeOptionalLogicalMailbox(value.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(notificationPolicyReadRequestWire{Kind: "node-sync.notification-policy-read-request.v1", LogicalMailboxID: mailbox})
}
func DecodeNotificationPolicyUpdateRequestV1(raw []byte) (NotificationPolicyUpdateRequest, error) {
	var wire notificationPolicyUpdateRequestWire
	if err := decodeCanonical(raw, &wire); err != nil || wire.Kind != "node-sync.notification-policy-update-request.v1" {
		return NotificationPolicyUpdateRequest{}, invalid("notification policy update request")
	}
	mailbox, err := decodeOptionalLogicalMailbox(wire.LogicalMailboxID)
	if err != nil {
		return NotificationPolicyUpdateRequest{}, err
	}
	expected, err := strconv.ParseUint(wire.ExpectedVersion, 10, 64)
	if err != nil || expected == 0 || expected > 65535 || strconv.FormatUint(expected, 10) != wire.ExpectedVersion {
		return NotificationPolicyUpdateRequest{}, invalid("notification policy expected version")
	}
	value := NotificationPolicyUpdateRequest{LogicalMailboxID: mailbox, Mode: NotificationPolicyMode(wire.Mode), Clear: wire.Clear, ExpectedVersion: expected, IdempotencyKey: wire.IdempotencyKey}
	if err := validateNotificationPolicyUpdateRequest(value); err != nil {
		return NotificationPolicyUpdateRequest{}, err
	}
	return value, nil
}
func EncodeNotificationPolicyUpdateRequestV1(value NotificationPolicyUpdateRequest) ([]byte, error) {
	if err := validateNotificationPolicyUpdateRequest(value); err != nil {
		return nil, err
	}
	mailbox, err := encodeOptionalLogicalMailbox(value.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(notificationPolicyUpdateRequestWire{Clear: value.Clear, ExpectedVersion: strconv.FormatUint(value.ExpectedVersion, 10), IdempotencyKey: value.IdempotencyKey, Kind: "node-sync.notification-policy-update-request.v1", LogicalMailboxID: mailbox, Mode: string(value.Mode)})
}
func DecodeNotificationPolicyResultV1(raw []byte) (NotificationPolicyResult, error) {
	var wire notificationPolicyResultWire
	if err := decodeCanonical(raw, &wire); err != nil || wire.Kind != "node-sync.notification-policy-result.v1" {
		return NotificationPolicyResult{}, invalid("notification policy result")
	}
	mailbox, err := decodeOptionalLogicalMailbox(wire.LogicalMailboxID)
	if err != nil {
		return NotificationPolicyResult{}, err
	}
	version, err := strconv.ParseUint(wire.Version, 10, 64)
	if err != nil || version == 0 || version > 65535 || strconv.FormatUint(version, 10) != wire.Version {
		return NotificationPolicyResult{}, invalid("notification policy version")
	}
	scope, err := strconv.ParseUint(wire.ScopeVersion, 10, 64)
	if err != nil || scope == 0 || scope > 65535 || strconv.FormatUint(scope, 10) != wire.ScopeVersion {
		return NotificationPolicyResult{}, invalid("notification policy scope version")
	}
	value := NotificationPolicyResult{LogicalMailboxID: mailbox, Mode: NotificationPolicyMode(wire.Mode), Version: version, ScopeVersion: scope, Override: wire.Override}
	if !validNotificationPolicyMode(value.Mode) {
		return NotificationPolicyResult{}, invalid("notification policy mode")
	}
	return value, nil
}
func EncodeNotificationPolicyResultV1(value NotificationPolicyResult) ([]byte, error) {
	if !validNotificationPolicyMode(value.Mode) || value.Version == 0 || value.Version > 65535 || value.ScopeVersion == 0 || value.ScopeVersion > 65535 {
		return nil, invalid("notification policy result")
	}
	mailbox, err := encodeOptionalLogicalMailbox(value.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(notificationPolicyResultWire{Kind: "node-sync.notification-policy-result.v1", LogicalMailboxID: mailbox, Mode: string(value.Mode), Override: value.Override, ScopeVersion: strconv.FormatUint(value.ScopeVersion, 10), Version: strconv.FormatUint(value.Version, 10)})
}
func validateNotificationPolicyUpdateRequest(value NotificationPolicyUpdateRequest) error {
	if value.ExpectedVersion == 0 || value.ExpectedVersion > 65535 || value.IdempotencyKey == "" || len(value.IdempotencyKey) > 256 || !validOptionalText(value.IdempotencyKey, 256) {
		return invalid("notification policy update request")
	}
	if value.Clear {
		if value.LogicalMailboxID == nil || value.Mode != "" {
			return invalid("notification policy clear")
		}
		return nil
	}
	if value.LogicalMailboxID == nil && value.Mode == "" {
		return invalid("notification policy update")
	}
	if !validNotificationPolicyMode(value.Mode) {
		return invalid("notification policy mode")
	}
	return nil
}

func (value Problem) validate() error {
	if value.Reason != "" && !value.Reason.valid() {
		return invalid("problem reason")
	}
	// The minimum level goes with the one reason that needs it, and with no other.
	if (value.MinimumProtocol != 0) != (value.Reason == ReasonClientUpdateRequired) || value.MinimumProtocol > handshake.MaxLevel {
		return invalid("problem minimum protocol")
	}
	if slices.Contains(nodesyncv1.SyncProblemCategoryValues(), string(value.Category)) {
		return nil
	}
	return invalid("problem category")
}

func (value DeltaRequest) validate() error {
	if value.WaitMilliseconds > MaxDeltaWaitMilliseconds {
		return invalid("delta request wait")
	}
	return (SnapshotRequest{After: value.After, Limit: value.Limit}).validate()
}
func (value SearchRequest) validate() error {
	if err := (SnapshotRequest{After: value.After, Limit: value.Limit}).validate(); err != nil || value.LogicalMailboxIDs == nil || !validSearchQuery(value.Query) {
		return invalid("search request")
	}
	return validateSortedLogicalMailboxIDs(value.LogicalMailboxIDs)
}
func (value MessageRequest) validate() error {
	if !validIdentifier(value.MessageID) {
		return invalid("message request")
	}
	return nil
}
func (value AttachmentRequest) validate() error {
	if !validIdentifier(value.AttachmentID) {
		return invalid("attachment request")
	}
	return nil
}
func (value GoogleProvisionRequest) validate() error {
	if !validIdentifierBound(value.AuthorizationCode, nodesyncv1.SyncGoogleProvisionRequestAuthorizationCodeMaxUTF8Bytes) || !validIdentifier(value.ClientID) || !validPKCECodeVerifier(value.CodeVerifier) || !validIdentifierBound(value.RedirectURI, nodesyncv1.SyncGoogleProvisionRequestRedirectURIMaxUTF8Bytes) || !validHTTPSRedirectURI(value.RedirectURI) {
		return invalid("google provision request")
	}
	return nil
}

func validHTTPSRedirectURI(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.Scheme == "https" && parsed.Host != "" && parsed.User == nil && len(parsed.RawQuery) == 0 && parsed.Fragment == "" && parsed.String() == value
}
func (value MailboxAssignmentsRequest) validate() error {
	if value.Assignments == nil || len(value.Assignments) > int(MaxPageSize) {
		return invalid("mailbox assignments request")
	}
	for _, v := range value.Assignments {
		if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validIdentifier(v.MailboxHandle) {
			return invalid("mailbox assignment")
		}
	}
	return nil
}
func (value BackupRequest) validate() error { return nil }
func (value EraseRequest) validate() error {
	if value.Confirmation != EraseConfirmation {
		return invalid("erase confirmation")
	}
	return nil
}
func (value OperationResult) validate() error {
	if !value.State.valid() || !value.Backup.valid() || !value.UpgradeStatus.valid() {
		return invalid("operation result")
	}
	if (value.State == OperationResultVerified && (value.Backup != OperationResultBackupVerified || value.UpgradeStatus != OperationResultUpgradeReady)) ||
		(value.State == OperationResultUncertain && (value.Backup != OperationResultBackupUncertain || value.UpgradeStatus != OperationResultUpgradeBlocked)) ||
		((value.State == OperationResultErased || value.State == OperationResultRecoveryRequired || value.State == OperationResultOperatorActionNeeded) && (value.Backup != OperationResultBackupUnchanged || value.UpgradeStatus != OperationResultUpgradeBlocked)) {
		return invalid("operation result state combination")
	}
	if value.CompletedAt != "" && !validTimestamp(value.CompletedAt) {
		return invalid("operation result timestamp")
	}
	return nil
}
func (value DeltaPage) validate() error { return value.validateChanges(false) }

// validateChanges: only the mail delta page (calendarFlags) carries HasCalendarPart, and only on an upsert.
func (value DeltaPage) validateChanges(calendarFlags bool) error {
	if value.Changes == nil || len(value.Changes) > int(MaxPageSize) || !validCursor(value.NextCursor) || !validRevision(value.Revision) {
		return invalid("delta page")
	}
	for _, change := range value.Changes {
		if err := change.validate(); err != nil {
			return err
		}
		if change.HasCalendarPart && (!calendarFlags || change.Kind != "upsert") {
			return invalid("calendar flag")
		}
		// The same page alone says that an upsert changed only flags, and names the message of a removal.
		if change.FlagsOnly && (!calendarFlags || change.Kind != "upsert") {
			return invalid("flags-only change")
		}
		if !calendarFlags && change.Kind == "membership_removed" && change.MessageID != nil {
			return invalid("named removal")
		}
	}
	return nil
}
func (value SearchPage) validate() error {
	return SnapshotPage{Messages: value.Messages, NextCursor: value.NextCursor, Revision: value.Revision}.validate()
}
func (value MessageResult) validate() error    { return value.Message.validate() }
func (value AttachmentResult) validate() error { return value.Attachment.validate() }
func (value MutationResult) validate() error {
	if !validIdentifier(value.IdempotencyKey) {
		return invalid("mutation result")
	}
	if slices.Contains(nodesyncv1.SyncMutationResultStateValues(), string(value.State)) {
		return nil
	}
	return invalid("mutation result state")
}
func (value DraftState) validate() error {
	if !validIdentifier(value.DraftID) || !validDecimal(value.Revision, true) {
		return invalid("draft state")
	}
	switch value.State {
	case "local", "append_pending", "appended", "delete_pending", "deleted", "reconciling", "send_pending", "send_uncertain", "send_scheduled":
		return nil
	default:
		return invalid("draft state lifecycle")
	}
}
func (value GoogleProvisionResult) validate() error {
	if !validIdentifier(value.ProviderIdentity) || value.DiscoveredMailboxes == nil || len(value.DiscoveredMailboxes) > int(MaxPageSize) {
		return invalid("google provision result")
	}
	return validateDiscoveredMailboxes(value.DiscoveredMailboxes)
}
func (value MailboxAssignmentsResult) validate() error {
	if value.Assignments == nil || len(value.Assignments) > int(MaxPageSize) {
		return invalid("mailbox assignments result")
	}
	return validateDiscoveredMailboxes(value.Assignments)
}
func (value StatusResult) validate() error {
	if !validDecimal(value.Revision, true) || (value.Version != "" && !validIdentifierBound(value.Version, 128)) || (value.Reachability != "" && !validIdentifierBound(value.Reachability, 128)) || (value.SyncLag != "" && !validIdentifierBound(value.SyncLag, 128)) || (value.Storage != "" && !validIdentifierBound(value.Storage, 128)) || (value.Backup != "" && !validIdentifierBound(value.Backup, 128)) || (value.Endpoint != "" && !validIdentifierBound(value.Endpoint, nodesyncv1.SyncStatusResultOption1EndpointMaxUTF8Bytes)) || (value.UpdateStatus != "" && !validIdentifierBound(value.UpdateStatus, 128)) || (value.ProviderIdentity != "" && !validIdentifier(value.ProviderIdentity)) || value.Assignments == nil {
		return invalid("status revision")
	}
	if value.TrustHead != nil {
		if err := value.TrustHead.validate(); err != nil {
			return err
		}
	}
	if len(value.CentralLink) > 0 {
		if _, err := linkwire.DecodeStatusObject(value.CentralLink); err != nil {
			return invalid("status central link")
		}
	}
	if value.Hosted != nil {
		if err := value.Hosted.validate(); err != nil {
			return err
		}
	}
	if slices.Contains(nodesyncv1.SyncStatusResultOption1StateValues(), string(value.State)) {
		return validateDiscoveredMailboxes(value.Assignments)
	}
	return invalid("status state")
}
func (value Change) validate() error {
	if value.LogicalMailboxID == (identity.LogicalMailboxID{}) {
		return invalid("delta mailbox")
	}
	switch value.Kind {
	case "upsert":
		if value.MessageID == nil || value.ThreadID == nil || !validIdentifier(*value.MessageID) || !validIdentifier(*value.ThreadID) {
			return invalid("message delta")
		}
	case "membership_removed":
		// A removal names the message that left the mailbox, or none when the Node could not name it.
		if value.ThreadID != nil || value.MessageID != nil && !validIdentifier(*value.MessageID) {
			return invalid("membership delta")
		}
	case "tombstoned":
		if value.MessageID == nil || !validIdentifier(*value.MessageID) || value.ThreadID != nil {
			return invalid("tombstone delta")
		}
	case "epoch_reset", "baseline_complete":
		if value.MessageID != nil || value.ThreadID != nil {
			return invalid("mailbox delta")
		}
	default:
		return invalid("delta kind")
	}
	return nil
}
func validateDiscoveredMailboxes(values []DiscoveredMailbox) error {
	for _, v := range values {
		if !validOptionalText(v.DisplayName, nodesyncv1.SyncDiscoveredMailboxDisplayNameMaxUTF8Bytes) || !validIdentifier(v.MailboxHandle) || (v.AuthorityEpoch != "" && !validDecimal(v.AuthorityEpoch, false)) {
			return invalid("discovered mailbox")
		}
		if v.LogicalMailboxID != nil && *v.LogicalMailboxID == (identity.LogicalMailboxID{}) {
			return invalid("discovered mailbox assignment")
		}
		if !slices.Contains(nodesyncv1.SyncDiscoveredMailboxRoleValues(), v.Role) {
			return invalid("discovered mailbox role")
		}
	}
	return nil
}

func (value SnapshotRequest) validate() error {
	if value.Limit == 0 || value.Limit > MaxPageSize || !validCursor(value.After) {
		return invalid("snapshot request")
	}
	return nil
}

func (value SnapshotPage) validate() error {
	if value.Messages == nil || len(value.Messages) > int(MaxPageSize) || !validRevision(value.Revision) || !validCursor(value.NextCursor) {
		return invalid("snapshot page")
	}
	for _, message := range value.Messages {
		if err := message.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (value MutationRequest) validate() error {
	if len(value.CanonicalOperation) == 0 || len(value.CanonicalOperation) > maxCanonicalOperationBytes {
		return invalid("mutation request")
	}
	_, err := DecodeOperationV2(value.CanonicalOperation)
	return err
}

func (value UnsignedOperation) validate() error {
	if !validCanonicalUUID(value.AccountID) || !validCanonicalUUID(value.ClientID) || !validCanonicalUUID(value.NodeID) || !validDecimal(value.TrustEpoch, false) || !validDecimal(value.AuthorityEpoch, false) || value.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validIdentifier(value.IdempotencyKey) || !validTimestamp(value.IssuedAt) || value.Actor.Validate() != nil {
		return invalid("operation")
	}
	if err := value.Variant.validate(); err != nil {
		return err
	}
	return nil
}
func (value Operation) validate() error {
	if err := value.Unsigned.validate(); err != nil || len(value.Signature) != 64 {
		return invalid("operation")
	}
	// Measure the final signed envelope, not merely an unsigned precursor.
	_, err := encodeOperationV2Unchecked(value)
	return err
}
func canonicalUnsignedUnchecked(v UnsignedOperation) ([]byte, error) {
	variant, err := encodeOperationVariantUnchecked(v.Variant)
	if err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(unsignedOperationWire{AccountID: v.AccountID, Actor: actorWire(v.Actor), AuthorityEpoch: v.AuthorityEpoch, ClientID: v.ClientID, IdempotencyKey: v.IdempotencyKey, IssuedAt: v.IssuedAt, Kind: "node-sync.operation.v2", LogicalMailboxID: logical, NodeID: v.NodeID, Operation: variant, TrustEpoch: v.TrustEpoch})
}
func (value OperationVariant) validate() error {
	if value.Kind != "save_draft" && (len(value.BodyMarkdown) != 0 || value.RFC5322Digest != nil) {
		return invalid("operation variant")
	}
	switch value.Kind {
	case "save_draft":
		if !validIdentifier(value.DraftID) || !validDecimal(value.ExpectedRevision, true) || !validSaveDraftContent(value.RFC5322, value.RFC5322Bytes, value.RFC5322Digest, value.BodyMarkdown) {
			return invalid("save draft")
		}
		if err := validateDraftEnvelopeValues(value.BCC); err != nil {
			return err
		}
	case "delete_draft", "send":
		if !validIdentifier(value.DraftID) || !validDecimal(value.ExpectedRevision, false) {
			return invalid("draft revision")
		}
	case "set_labels":
		if err := validateNonemptySortedIdentifiers(value.MessageIDs); err != nil || len(value.AddLabelIDs) == 0 && len(value.RemoveLabelIDs) == 0 {
			return invalid("set labels")
		}
		if err := validateSortedIdentifiers(value.AddLabelIDs); err != nil {
			return err
		}
		if err := validateSortedIdentifiers(value.RemoveLabelIDs); err != nil {
			return err
		}
		if !disjoint(value.AddLabelIDs, value.RemoveLabelIDs) {
			return invalid("set labels overlap")
		}
	case "set_read":
		if value.Read == nil {
			return invalid("set read")
		}
		return validateNonemptySortedIdentifiers(value.MessageIDs)
	case "archive", "delete":
		return validateNonemptySortedIdentifiers(value.MessageIDs)
	case "set_flagged":
		if value.Flagged == nil {
			return invalid("set flagged")
		}
		return validateNonemptySortedIdentifiers(value.MessageIDs)
	case "move":
		if !validIdentifier(value.DestinationMailboxPath) {
			return invalid("move destination")
		}
		return validateNonemptySortedIdentifiers(value.MessageIDs)
	case "schedule_job":
		if !scheduler.ValidJobID(value.JobID) || !scheduler.ValidKind(value.JobKind) || !validTimestamp(value.DueAt) || !scheduler.ValidPayloadFor(value.JobKind, value.JobPayload) {
			return invalid("schedule job")
		}
	case "update_scheduled_job":
		if !scheduler.ValidJobID(value.JobID) || (value.DueAt == "" && value.JobPayload == nil) || (value.DueAt != "" && !validTimestamp(value.DueAt)) || (value.JobPayload != nil && !scheduler.ValidAnyKindPayload(value.JobPayload)) {
			return invalid("update scheduled job")
		}
	case "cancel_scheduled_job":
		if !scheduler.ValidJobID(value.JobID) {
			return invalid("cancel scheduled job")
		}
	default:
		return invalid("operation variant")
	}
	return nil
}

// validSaveDraftContent is save_draft's content rule. Inline: 1..maxRFC5322Bytes exact
// bytes, Markdown source counted with them toward the same cap. Referenced: no bytes, a
// 32-byte SHA-256, a declared 1..maxDraftBytes size, and Markdown source of at most
// maxReferencedDraftMarkdownBytes. The source is UTF-8 either way.
func validSaveDraftContent(rfc5322 []byte, rfc5322Bytes uint32, digest, markdown []byte) bool {
	if !utf8.Valid(markdown) {
		return false
	}
	if digest != nil {
		return rfc5322 == nil && len(digest) == sha256.Size && rfc5322Bytes > 0 && rfc5322Bytes <= maxDraftBytes && len(markdown) <= maxReferencedDraftMarkdownBytes
	}
	return len(rfc5322) > 0 && len(rfc5322) <= maxRFC5322Bytes && uint64(len(rfc5322)) == uint64(rfc5322Bytes) && len(rfc5322)+len(markdown) <= maxRFC5322Bytes
}

func encodeOperationVariantUnchecked(v OperationVariant) (json.RawMessage, error) {
	var wire any
	switch v.Kind {
	case "save_draft":
		wire = saveDraftWire(v)
	case "delete_draft", "send":
		wire = draftRevisionVariantWire{DraftID: v.DraftID, ExpectedRevision: v.ExpectedRevision, Kind: v.Kind}
	case "set_labels":
		wire = setLabelsVariantWire{AddLabelIDs: v.AddLabelIDs, Kind: v.Kind, MessageIDs: v.MessageIDs, RemoveLabelIDs: v.RemoveLabelIDs}
	case "set_read":
		wire = setReadVariantWire{Kind: v.Kind, MessageIDs: v.MessageIDs, Read: *v.Read}
	case "archive", "delete":
		wire = messageIDsVariantWire{Kind: v.Kind, MessageIDs: v.MessageIDs}
	case "set_flagged":
		wire = setFlaggedVariantWire{Flagged: *v.Flagged, Kind: v.Kind, MessageIDs: v.MessageIDs}
	case "move":
		wire = moveVariantWire{DestinationMailboxPath: v.DestinationMailboxPath, Kind: v.Kind, MessageIDs: v.MessageIDs}
	case "schedule_job", "update_scheduled_job", "cancel_scheduled_job":
		wire = scheduledJobVariantWire(v)
	}
	raw, err := canonicalJSON(wire)
	return json.RawMessage(raw), err
}
func disjoint(first, second []string) bool {
	for _, a := range first {
		for _, b := range second {
			if a == b {
				return false
			}
		}
	}
	return true
}

func (value Message) validate() error {
	if value.Attachments == nil || value.BCC == nil || value.CC == nil || value.Flags == nil || value.From == nil || value.InReplyTo == nil || value.Labels == nil || value.References == nil || value.ReplyTo == nil || value.To == nil || !validIdentifier(value.ID) || !validIdentifier(value.ThreadID) || !validOptionalText(value.Subject, maxTextBytes) || !validTimestamp(value.ReceivedAt) {
		return invalid("message")
	}
	if value.SentAt != nil && !validTimestamp(*value.SentAt) {
		return invalid("message sent time")
	}
	if !convkey.ValidMessageKey(value.ConversationKey) {
		return invalid("message conversation key")
	}
	if !validListUnsubscribeHeader(value.ListUnsubscribe) || !validListUnsubscribeHeader(value.ListUnsubscribePost) {
		return invalid("message list unsubscribe")
	}
	if err := value.TextBody.validate(); err != nil {
		return err
	}
	if err := value.HTMLBody.validate(); err != nil {
		return err
	}
	if err := validateAddresses(value.BCC); err != nil {
		return err
	}
	if err := validateAddresses(value.CC); err != nil {
		return err
	}
	if err := validateAddresses(value.From); err != nil {
		return err
	}
	if err := validateAddresses(value.ReplyTo); err != nil {
		return err
	}
	if err := validateAddresses(value.To); err != nil {
		return err
	}
	if err := validateMessageReferences(value.InReplyTo); err != nil {
		return err
	}
	if err := validateMessageReferences(value.References); err != nil {
		return err
	}
	if err := validateSortedFlags(value.Flags); err != nil {
		return err
	}
	if err := validateSortedIdentifiers(value.Labels); err != nil {
		return err
	}
	if len(value.Attachments) > int(MaxPageSize) {
		return invalid("too many attachments")
	}
	for _, attachment := range value.Attachments {
		if err := attachment.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (value Body) validate() error {
	switch value.State {
	case BodyComplete:
		if value.Value == nil || !validOptionalText(*value.Value, maxTextBytes) {
			return invalid("complete body")
		}
	case BodyAbsent, BodyMalformed, BodyOmittedOversized:
		if value.Value != nil {
			return invalid("non-complete body")
		}
	default:
		return invalid("body state")
	}
	return nil
}

func (value Attachment) validate() error {
	if !validIdentifier(value.ID) || !validIdentifier(value.Filename) || !validIdentifierBound(value.MIME, nodesyncv1.SyncAttachmentMimeMaxUTF8Bytes) || !validDecimal(value.Size, true) {
		return invalid("attachment")
	}
	if value.ContentID != nil && !validOptionalText(*value.ContentID, nodesyncv1.SyncAttachmentContentIDMaxUTF8Bytes) {
		return invalid("attachment content ID")
	}
	if value.ContentDigest != nil {
		digest, err := decodeBase64URL(*value.ContentDigest)
		if err != nil || len(digest) != 32 {
			return invalid("attachment digest")
		}
	}
	switch value.Disposition {
	case "none", "inline", "attachment":
		return nil
	default:
		return invalid("attachment disposition")
	}
}

func validateAddresses(values []Address) error {
	if len(values) > int(MaxPageSize) {
		return invalid("too many addresses")
	}
	for _, value := range values {
		if !validOptionalText(value.DisplayName, nodesyncv1.SyncAddressDisplayNameMaxUTF8Bytes) || !validIdentifierBound(value.Mailbox, nodesyncv1.SyncAddressMailboxMaxUTF8Bytes) {
			return invalid("address")
		}
	}
	return nil
}

func validateIdentifiers(values []string) error {
	if len(values) > int(MaxPageSize) {
		return invalid("too many identifiers")
	}
	for _, value := range values {
		if !validIdentifier(value) {
			return invalid("identifier")
		}
	}
	return nil
}

func validateMessageReferences(values []string) error {
	if len(values) > int(MaxPageSize) {
		return invalid("too many message references")
	}
	for _, value := range values {
		if !validMessageReference(value) {
			return invalid("message reference")
		}
	}
	return nil
}

func validateSortedFlags(values []string) error {
	if len(values) > int(MaxPageSize) {
		return invalid("too many flags")
	}
	for index, value := range values {
		if value != "answered" && value != "deleted" && value != "draft" && value != "flagged" && value != "seen" {
			return invalid("message flag")
		}
		if index > 0 && values[index-1] >= value {
			return invalid("message flags are not sorted")
		}
	}
	return nil
}

func validateSortedIdentifiers(values []string) error {
	if err := validateIdentifiers(values); err != nil {
		return err
	}
	for index, value := range values {
		if index > 0 && values[index-1] >= value {
			return invalid("identifiers are not sorted")
		}
	}
	return nil
}

func validateNonemptySortedIdentifiers(values []string) error {
	if len(values) == 0 {
		return invalid("identifiers are empty")
	}
	return validateSortedIdentifiers(values)
}

func validateSortedLogicalMailboxIDs(values []identity.LogicalMailboxID) error {
	if len(values) > int(MaxPageSize) {
		return invalid("too many logical mailbox IDs")
	}
	for index, value := range values {
		if value == (identity.LogicalMailboxID{}) || index > 0 && bytes.Compare(values[index-1].Bytes(), value.Bytes()) >= 0 {
			return invalid("logical mailbox IDs are not sorted")
		}
	}
	return nil
}

func validCursor(value string) bool {
	return len(value) <= maxCursorBytes && validOptionalText(value, maxCursorBytes)
}

func validIdentifier(value string) bool { return validIdentifierBound(value, maxIdentifierBytes) }

func validIdentifierBound(value string, maximum int) bool {
	return value != "" && validOptionalText(value, maximum)
}

func validSearchQuery(value string) bool {
	if value == "" || !validOptionalText(value, maxSearchQueryBytes) {
		return false
	}
	return !strings.ContainsFunc(value, unicode.IsControl)
}

func validMessageReference(value string) bool {
	return validIdentifierBound(value, maxMessageReferenceBytes)
}

func validPKCECodeVerifier(value string) bool {
	if len(value) < nodesyncv1.SyncGoogleProvisionRequestCodeVerifierMinLength || len(value) > nodesyncv1.SyncGoogleProvisionRequestCodeVerifierMaxLength {
		return false
	}
	for index := range len(value) {
		character := value[index]
		if !((character >= 'A' && character <= 'Z') || (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '-' || character == '.' || character == '_' || character == '~') {
			return false
		}
	}
	return true
}

func validOptionalText(value string, maximum int) bool {
	return len(value) <= maximum && utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

func validRevision(value string) bool { return validDecimal(value, false) }

func validDecimal(value string, allowZero bool) bool {
	parsed, err := strconv.ParseUint(value, 10, 64)
	return err == nil && (allowZero || parsed != 0) && strconv.FormatUint(parsed, 10) == value
}

func validTimestamp(value string) bool {
	if len(value) != len("0001-01-01T00:00:00Z") || value[:4] == "0000" {
		return false
	}
	parsed, err := time.Parse(time.RFC3339, value)
	return err == nil && parsed.Nanosecond() == 0 && parsed.UTC().Format(time.RFC3339) == value
}

func validCanonicalUUID(value string) bool {
	if len(value) != 36 || !(value[19] == '8' || value[19] == '9' || value[19] == 'a' || value[19] == 'b') {
		return false
	}
	nonzero := false
	for index := range len(value) {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			if value[index] != '-' {
				return false
			}
			continue
		}
		byte := value[index]
		if !(byte >= '0' && byte <= '9' || byte >= 'a' && byte <= 'f') {
			return false
		}
		nonzero = nonzero || byte != '0'
	}
	return nonzero
}

func lengthPrefixed(parts ...[]byte) []byte {
	var result []byte
	for _, part := range parts {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(part)))
		result = append(result, length[:]...)
		result = append(result, part...)
	}
	return result
}
func u16(value uint16) []byte {
	var result [2]byte
	binary.BigEndian.PutUint16(result[:], value)
	return result[:]
}

func decodeBase64URL(value string) ([]byte, error) {
	if value == "" || strings.Contains(value, "=") {
		return nil, invalid("base64url")
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || base64.RawURLEncoding.EncodeToString(decoded) != value {
		return nil, invalid("base64url")
	}
	return decoded, nil
}

func decodeCanonical(raw []byte, value any) error {
	if len(raw) == 0 || len(raw) > maxCanonicalFamilyBytes || !utf8.Valid(raw) {
		return invalid("json encoding")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := inspectJSON(decoder); err != nil {
		return invalid("json structure")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return invalid("trailing json")
	}
	if err := json.Unmarshal(raw, value); err != nil {
		return invalid("json value")
	}
	canonical, err := canonicalJSON(value)
	if err != nil || !bytes.Equal(canonical, raw) {
		return invalid("noncanonical json")
	}
	return nil
}

func inspectJSON(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch value := token.(type) {
	case string:
		if !validOptionalText(value, maxTextBytes) {
			return errors.New("invalid string")
		}
	case json.Delim:
		switch value {
		case '{':
			seen := map[string]struct{}{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || !validOptionalText(name, maxTextBytes) {
					return errors.New("invalid object key")
				}
				if _, exists := seen[name]; exists {
					return errors.New("duplicate object key")
				}
				seen[name] = struct{}{}
				if err := inspectJSON(decoder); err != nil {
					return err
				}
			}
			end, err := decoder.Token()
			if err != nil || end != json.Delim('}') {
				return errors.New("unterminated object")
			}
		case '[':
			for decoder.More() {
				if err := inspectJSON(decoder); err != nil {
					return err
				}
			}
			end, err := decoder.Token()
			if err != nil || end != json.Delim(']') {
				return errors.New("unterminated array")
			}
		default:
			return errors.New("unexpected delimiter")
		}
	}
	return nil
}

func canonicalJSON(value any) ([]byte, error) {
	var result bytes.Buffer
	encoder := json.NewEncoder(&result)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	canonical := bytes.TrimSuffix(result.Bytes(), []byte{'\n'})
	if len(canonical) > maxCanonicalFamilyBytes {
		return nil, invalid("canonical family size")
	}
	return canonical, nil
}

func invalid(value string) error { return fmt.Errorf("%w: %s", ErrInvalidWire, value) }
