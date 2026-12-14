package mailmode

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/policy/convkey"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// MaxPageSize is the most items any node-sync-v1 page, list or request carries.
	MaxPageSize uint16 = nodesyncv1.SyncPageLimitMaximum

	maxCursorBytes           = nodesyncv1.SyncCursorMaxUTF8Bytes
	maxIdentifierBytes       = nodesyncv1.SyncIdentifierMaxUTF8Bytes
	maxMessageReferenceBytes = nodesyncv1.SyncMessageReferenceMaxUTF8Bytes
	maxTextBytes             = nodesyncv1.SyncTextMaxUTF8Bytes
	maxCanonicalFamilyBytes  = nodesyncv1.SyncMaxCanonicalBytes

	// maxListUnsubscribeBytes mirrors the Node's maxListUnsubscribeBytes.
	maxListUnsubscribeBytes = 4096
)

// MaxDeltaWaitMilliseconds is the longest a mail delta request may hold.
const MaxDeltaWaitMilliseconds = nodesyncv1.SyncDeltaRequestWaitMillisecondsMaximum

var ErrInvalidWire = errors.New("node-sync-v1 wire is invalid")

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
	// ReasonClientUpdateRequired: this client's protocol level is below the lowest the Node serves it, or it sent
	// no Plainpost-Client header (invalid_request, HTTP 426, with Problem.MinimumProtocol): update Plainpost.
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
	// MinimumProtocol goes with the reason client_update_required: the lowest protocol level the Node serves this
	// client (the version handshake).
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

type MessageRequest struct {
	MessageID string
}

type AttachmentRequest struct {
	AttachmentID string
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
	// ConversationKey is the message's conversation key (conversation-key-v1: cv1_, cv1s_ or cvl_) as the Node
	// computed it at ingest from its own stored headers; the mirror stores it (the conversation-state design, D7).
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

type MessageResult struct {
	Message Message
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

type messageRequestWire struct {
	Kind      string `json:"kind"`
	MessageID string `json:"messageID"`
}

type attachmentRequestWire struct {
	AttachmentID string `json:"attachmentID"`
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

func (value Problem) validate() error {
	if value.Reason != "" && !value.Reason.valid() {
		return invalid("problem reason")
	}
	// The minimum level goes with the one reason that needs it, and with no other.
	if (value.MinimumProtocol != 0) != (value.Reason == ReasonClientUpdateRequired) || value.MinimumProtocol > nodesyncv1.PlatformProtocolLevelMaximum {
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

func (value MessageResult) validate() error { return value.Message.validate() }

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

func validCursor(value string) bool {
	return len(value) <= maxCursorBytes && validOptionalText(value, maxCursorBytes)
}

func validIdentifier(value string) bool { return validIdentifierBound(value, maxIdentifierBytes) }

func validIdentifierBound(value string, maximum int) bool {
	return value != "" && validOptionalText(value, maximum)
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

// validListUnsubscribeHeader is a List-Unsubscribe header value the message
// family carries: absent, or 1 to maxListUnsubscribeBytes bytes of UTF-8
// without NUL.
func validListUnsubscribeHeader(value *string) bool {
	return value == nil || (*value != "" && validOptionalText(*value, maxListUnsubscribeBytes))
}
