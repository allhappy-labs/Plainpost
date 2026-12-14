package nodetest

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The wire the fake Node speaks. The server's truth is internal/node/clientapi (and
// internal/node/sessionauth for the signed request), which no core package may import, tests included
// (internal/boundary/core_test.go, forbiddenForCore). So the minimum is copied here, field for field and
// in the same declaration order, so the bytes match the Node's canonicalJSON. P6-w moves the mail-mode
// codec to core/nodeclient/wire/mailmode and the request transcript to protocol/nodesession; this file
// then imports those instead of its copies. Each copy names its source.

// canonicalJSON is clientapi/model.go's canonicalJSON: declaration order, no HTML escaping, no newline.
func canonicalJSON(value any) []byte {
	var result bytes.Buffer
	encoder := json.NewEncoder(&result)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		panic(fmt.Sprintf("nodetest: encode %T: %v", value, err))
	}
	return bytes.TrimSuffix(result.Bytes(), []byte{'\n'})
}

// Address, Body, Attachment and Message are clientapi/model.go's (node-sync-v1 message family).
type Address struct {
	DisplayName string `json:"displayName"`
	Mailbox     string `json:"mailbox"`
}

const (
	BodyComplete         = "complete"
	BodyAbsent           = "absent"
	BodyOmittedOversized = "omitted_oversized"
)

type Body struct {
	State string  `json:"state"`
	Value *string `json:"value"`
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
	Attachments         []Attachment `json:"attachments"`
	BCC                 []Address    `json:"bcc"`
	CC                  []Address    `json:"cc"`
	ConversationKey     string       `json:"conversationKey"`
	Flags               []string     `json:"flags"`
	From                []Address    `json:"from"`
	HTMLBody            Body         `json:"htmlBody"`
	ID                  string       `json:"id"`
	InReplyTo           []string     `json:"inReplyTo"`
	Labels              []string     `json:"labels"`
	ListUnsubscribe     *string      `json:"listUnsubscribe"`
	ListUnsubscribePost *string      `json:"listUnsubscribePost"`
	ReceivedAt          string       `json:"receivedAt"`
	References          []string     `json:"references"`
	ReplyTo             []Address    `json:"replyTo"`
	SentAt              *string      `json:"sentAt"`
	Subject             string       `json:"subject"`
	TextBody            Body         `json:"textBody"`
	ThreadID            string       `json:"threadID"`
	To                  []Address    `json:"to"`
}

// Problem categories (clientapi/model.go NodeSyncProblem).
const (
	ProblemInvalidRequest = "invalid_request"
	ProblemUnauthorized   = "unauthorized"
	ProblemConflict       = "conflict"
	ProblemStaleCursor    = "stale_cursor"
	ProblemUnavailable    = "unavailable"
)

// problemWire is clientapi/model.go's.
type problemWire struct {
	Category string `json:"category"`
	Kind     string `json:"kind"`
	Reason   string `json:"reason,omitempty"`
}

// ProblemStatus is the HTTP status the Node answers a category with (clientapi/http.go
// writeHTTPServiceError; a handler's own refusals use the same).
func ProblemStatus(category string) int {
	switch category {
	case ProblemInvalidRequest:
		return 400
	case ProblemUnauthorized:
		return 403
	case ProblemConflict, ProblemStaleCursor:
		return 409
	default:
		return 503
	}
}

func encodeProblem(category, reason string) []byte {
	return canonicalJSON(problemWire{Category: category, Kind: "node-sync.problem.v1", Reason: reason})
}

// sessionProblem is sessionauth/middleware.go's writeProblem document.
func sessionProblem(category string, status int) []byte {
	return []byte(`{"type":"urn:plainpost:` + category + `","status":` + strconv.Itoa(status) + `}`)
}

// changeWire is clientapi/model.go's.
type changeWire struct {
	FlagsOnly        bool    `json:"flagsOnly,omitempty"`
	HasCalendarPart  bool    `json:"hasCalendarPart,omitempty"`
	Kind             string  `json:"kind"`
	LogicalMailboxID string  `json:"logicalMailboxID"`
	MessageID        *string `json:"messageID"`
	ThreadID         *string `json:"threadID"`
}

// discoveredMailboxWire is clientapi/model.go's, with its sorted-map MarshalJSON.
type discoveredMailboxWire struct {
	DisplayName      string
	LogicalMailboxID *string
	MailboxHandle    string
	Role             string
	AuthorityEpoch   string
}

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

// statusResultWire is clientapi/model.go's (its declaration order, as the Node emits it).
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
	Hosted           *HostedStatus           `json:"hosted,omitempty"`
}

// HostedStatus is clientapi/model.go's hostedStatusWire: status's hosted member (nil: self-hosted).
type HostedStatus struct {
	EraseScheduleReason string `json:"eraseScheduleReason,omitempty"`
	EraseScheduledAt    string `json:"eraseScheduledAt,omitempty"`
	ErasesAt            string `json:"erasesAt,omitempty"`
	PausesAt            string `json:"pausesAt,omitempty"`
	State               string `json:"state"`
}

// capabilitiesWire is clientapi/capabilities.go's.
type capabilitiesWire struct {
	Features []string `json:"features"`
	Kind     string   `json:"kind"`
}

// Feature names the fake lists (protocol constants on the Node).
const (
	FeatureMailDeltasWait     = "mail_deltas_wait.v1"
	FeatureMailDeltasCalendar = "mail_deltas_calendar.v1"
	FeatureMailUnreadCounts   = "mail_unread_counts.v1"
	// FeatureMailUnreadConversations: GET /v1/mail/unread-counts/conversations.
	FeatureMailUnreadConversations = "mail_unread_conversations.v1"
)

// mailCapabilitiesWire, mailAccountWire, mailAccountsResultWire, mailDeltaPageWire,
// accountSnapshotRequestWire, mirrorCoordinatesRequestWire, mirrorMembershipWire, mirrorCoordinateWire and
// mirrorCoordinatesResultWire are clientapi/mail_mode_codec.go's.
type mailCapabilitiesWire struct {
	GoogleImport      bool   `json:"googleImport"`
	IMAPImport        bool   `json:"imapImport"`
	Kind              string `json:"kind"`
	MailboxLimit      int    `json:"mailboxLimit,omitempty"`
	MirrorCoordinates bool   `json:"mirrorCoordinates"`
	MultiAccount      bool   `json:"multiAccount"`
	Version           string `json:"version"`
}

type mailAccountWire struct {
	Assignments      []discoveredMailboxWire `json:"assignments"`
	LogicalMailboxID string                  `json:"logicalMailboxID"`
	Primary          bool                    `json:"primary"`
	ProviderIdentity string                  `json:"providerIdentity"`
	ProviderKind     string                  `json:"providerKind"`
	Reason           string                  `json:"reason,omitempty"`
	State            string                  `json:"state"`
}

type mailAccountsResultWire struct {
	Accounts     []mailAccountWire `json:"accounts"`
	Kind         string            `json:"kind"`
	PrimaryState string            `json:"primaryState"`
	Removed      []string          `json:"removed,omitempty"`
	Unavailable  []string          `json:"unavailable,omitempty"`
}

type mailDeltaPageWire struct {
	Changes          []changeWire `json:"changes"`
	Kind             string       `json:"kind"`
	NextCursor       string       `json:"nextCursor"`
	ResetAccounts    []string     `json:"resetAccounts,omitempty"`
	Revision         string       `json:"revision"`
	TrustHeadChanged bool         `json:"trustHeadChanged,omitempty"`
	WaitingAccounts  []string     `json:"waitingAccounts"`
}

type accountSnapshotRequestWire struct {
	After            string `json:"after"`
	Kind             string `json:"kind"`
	Limit            uint16 `json:"limit"`
	LogicalMailboxID string `json:"logicalMailboxID"`
}

type mirrorCoordinatesRequestWire struct {
	Kind       string   `json:"kind"`
	MessageIDs []string `json:"messageIDs"`
}

type mirrorMembershipWire struct {
	Flags            []string `json:"flags"`
	LogicalMailboxID string   `json:"logicalMailboxID"`
	MailboxPath      string   `json:"mailboxPath"`
	UID              string   `json:"uid"`
	UIDValidity      string   `json:"uidValidity"`
}

type mirrorCoordinateWire struct {
	Memberships  []mirrorMembershipWire `json:"memberships"`
	MessageID    string                 `json:"messageID"`
	RFCMessageID *string                `json:"rfcMessageID"`
}

type mirrorCoordinatesResultWire struct {
	Kind    string                 `json:"kind"`
	Records []mirrorCoordinateWire `json:"records"`
}

// deltaRequestWire, snapshotPageWire, messageResultWire, mutationRequestWire, mutationResultWire and
// draftStateWire are clientapi/model.go's.
type deltaRequestWire struct {
	After            string `json:"after"`
	CalendarFlags    bool   `json:"calendarFlags,omitempty"`
	Kind             string `json:"kind"`
	Limit            uint16 `json:"limit"`
	WaitMilliseconds uint32 `json:"waitMilliseconds,omitempty"`
}

type snapshotPageWire struct {
	Kind       string    `json:"kind"`
	Messages   []Message `json:"messages"`
	NextCursor string    `json:"nextCursor"`
	Revision   string    `json:"revision"`
}

type messageResultWire struct {
	Kind    string  `json:"kind"`
	Message Message `json:"message"`
}

type mutationRequestWire struct {
	CanonicalOperation      string `json:"canonicalOperation"`
	CanonicalOperationBytes uint32 `json:"canonicalOperationBytes"`
	Kind                    string `json:"kind"`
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

// operationEnvelopeWire and unsignedOperationWire are clientapi/model.go's.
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

// operationActorWire is the signed operation's actor (node-sync.operation.v2).
type operationActorWire struct {
	Origin  string `json:"origin"`
	RunID   string `json:"runID,omitempty"`
	Surface string `json:"surface,omitempty"`
}

// operationVariantWire reads the variant members the fake decides on; the fake never re-encodes it.
type operationVariantWire struct {
	DraftID          string   `json:"draftID"`
	ExpectedRevision string   `json:"expectedRevision"`
	JobID            string   `json:"jobID"`
	JobKind          string   `json:"jobKind"`
	DueAt            *string  `json:"dueAt"`
	Payload          *string  `json:"payload"`
	Kind             string   `json:"kind"`
	MessageIDs       []string `json:"messageIDs"`
	Read             *bool    `json:"read"`
	Flagged          *bool    `json:"flagged"`
	RFC5322Digest    *string  `json:"rfc5322Digest"`
	RFC5322Bytes     int      `json:"rfc5322Bytes"`
}

// messageIDsVariantWire is clientapi/model.go's (archive, delete, …).
type messageIDsVariantWire struct {
	Kind       string   `json:"kind"`
	MessageIDs []string `json:"messageIDs"`
}

// mailboxUnreadCountWire, accountUnreadCountsWire and mailUnreadCountsWire are
// clientapi/mail_unread_counts.go's.
type mailboxUnreadCountWire struct {
	Inbox               bool    `json:"inbox"`
	MailboxPath         string  `json:"mailboxPath"`
	Unread              string  `json:"unread"`
	UnreadConversations *string `json:"unreadConversations,omitempty"`
}

type accountUnreadCountsWire struct {
	LogicalMailboxID string                   `json:"logicalMailboxID"`
	Mailboxes        []mailboxUnreadCountWire `json:"mailboxes"`
}

type mailUnreadCountsWire struct {
	Accounts []accountUnreadCountsWire `json:"accounts"`
	Kind     string                    `json:"kind"`
}

// searchRequestWire is clientapi/model.go's; searchPageV2Wire is clientapi/search_v2.go's.
type searchRequestWire struct {
	After             string   `json:"after"`
	Kind              string   `json:"kind"`
	Limit             uint16   `json:"limit"`
	LogicalMailboxIDs []string `json:"logicalMailboxIDs"`
	Query             string   `json:"query"`
}

type searchPageV2Wire struct {
	BodySearched bool      `json:"bodySearched"`
	Kind         string    `json:"kind"`
	Messages     []Message `json:"messages"`
	NextCursor   string    `json:"nextCursor"`
	Owners       []string  `json:"owners"`
	Revision     string    `json:"revision"`
}

// userRecordChangesRequestWire … userRecordResultWire are clientapi/user_records.go's.
type userRecordChangesRequestWire struct {
	Kind  string `json:"kind"`
	Limit uint16 `json:"limit"`
	Scope string `json:"scope,omitempty"`
	Since string `json:"since"`
}

type userRecordWire struct {
	Deleted    bool    `json:"deleted"`
	Payload    *string `json:"payload,omitempty"`
	RecordID   string  `json:"recordID"`
	RecordKind string  `json:"recordKind"`
	Revision   string  `json:"revision"`
}

type userRecordChangesResultWire struct {
	Kind     string           `json:"kind"`
	More     bool             `json:"more"`
	Records  []userRecordWire `json:"records"`
	Revision string           `json:"revision"`
}

type userRecordPutRequestWire struct {
	ExpectedRevision *string `json:"expectedRevision,omitempty"`
	Kind             string  `json:"kind"`
	OperationID      string  `json:"operationID"`
	Payload          string  `json:"payload"`
	Scope            string  `json:"scope,omitempty"`
}

type userRecordDeleteRequestWire struct {
	ExpectedRevision *string `json:"expectedRevision,omitempty"`
	Kind             string  `json:"kind"`
	OperationID      string  `json:"operationID"`
	Scope            string  `json:"scope,omitempty"`
}

type userRecordConflictWire struct {
	Kind       string          `json:"kind"`
	UserRecord *userRecordWire `json:"userRecord,omitempty"`
}

type userRecordResultWire struct {
	Deleted    bool   `json:"deleted"`
	Kind       string `json:"kind"`
	RecordID   string `json:"recordID"`
	RecordKind string `json:"recordKind"`
	Revision   string `json:"revision"`
}

// scheduledJobsReadRequestWire, scheduledJobWire and scheduledJobsResultWire are
// clientapi/scheduled_jobs_wire.go's (the snooze-return and send-later jobs' read).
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
	Payload       string  `json:"payload"`
	State         string  `json:"state"`
}

type scheduledJobsResultWire struct {
	Jobs []scheduledJobWire `json:"jobs"`
	Kind string             `json:"kind"`
}

// decodeStrict reads one JSON object into v, refusing unknown members and trailing data (the Node's
// decodeCanonical also compares bytes; the fake only needs to refuse what the Node refuses outright).
func decodeStrict(raw []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if decoder.More() {
		return fmt.Errorf("trailing data")
	}
	return nil
}

// The signed request (sessionauth/model.go and verifier.go, moving to protocol/nodesession in P6-w).
const (
	// SignedRequestHeader carries the signed request.
	SignedRequestHeader = "Plainpost-Signed-Request"
	// LastSequenceHeader is node-sequence-rejected's last accepted sequence.
	LastSequenceHeader = "Plainpost-Node-Last-Sequence"
)

// SignedRequest is sessionauth.SignedRequestV1 with string IDs.
type SignedRequest struct {
	AccountID, ClientID, NodeID string
	TrustEpoch                  uint64
	Audience                    string
	Sequence                    uint64
	Method, Path                string
	BodySHA256                  [32]byte
	IssuedAt                    time.Time
	Signature                   []byte
}

// RequestTranscript is sessionauth.RequestTranscript: Plainpost.NodeRequest.v1.
func RequestTranscript(value SignedRequest) []byte {
	account, client, node := uuidBytes(value.AccountID), uuidBytes(value.ClientID), uuidBytes(value.NodeID)
	return lengthPrefixed([]byte("Plainpost.NodeRequest.v1"), u16(1), account, client, node, u64(value.TrustEpoch),
		[]byte(value.Audience), u64(value.Sequence), []byte(value.Method), []byte(value.Path), value.BodySHA256[:],
		[]byte(value.IssuedAt.UTC().Format(time.RFC3339)))
}

// RequestDigest is the Node's request digest: SHA-256 of the transcript.
func RequestDigest(value SignedRequest) [32]byte { return sha256.Sum256(RequestTranscript(value)) }

// EncodeSignedRequestHeader is sessionauth.EncodeSignedRequestHeader.
func EncodeSignedRequestHeader(value SignedRequest) string {
	return fmt.Sprintf(`{"accountID":%q,"audience":%q,"bodySHA256":%q,"clientID":%q,"issuedAt":%q,"kind":"node.signed-request.v1","method":%q,"nodeID":%q,"path":%q,"sequence":%q,"signature":%q,"trustEpoch":%q}`,
		value.AccountID, value.Audience, base64.RawURLEncoding.EncodeToString(value.BodySHA256[:]), value.ClientID,
		value.IssuedAt.UTC().Format(time.RFC3339), value.Method, value.NodeID, value.Path,
		strconv.FormatUint(value.Sequence, 10), base64.RawURLEncoding.EncodeToString(value.Signature),
		strconv.FormatUint(value.TrustEpoch, 10))
}

// DecodeSignedRequestHeader reads the header's twelve string members (sessionauth's decoder also checks
// each value's form; the fake checks what it relies on).
func DecodeSignedRequestHeader(header string) (SignedRequest, error) {
	var fields map[string]string
	if err := decodeStrict([]byte(header), &fields); err != nil || len(fields) != 12 || fields["kind"] != "node.signed-request.v1" {
		return SignedRequest{}, fmt.Errorf("nodetest: malformed signed request header")
	}
	epoch, err1 := strconv.ParseUint(fields["trustEpoch"], 10, 64)
	sequence, err2 := strconv.ParseUint(fields["sequence"], 10, 64)
	body, err3 := base64.RawURLEncoding.Strict().DecodeString(fields["bodySHA256"])
	signature, err4 := base64.RawURLEncoding.Strict().DecodeString(fields["signature"])
	issued, err5 := time.Parse(time.RFC3339, fields["issuedAt"])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || len(body) != 32 || len(signature) != 64 || sequence == 0 {
		return SignedRequest{}, fmt.Errorf("nodetest: malformed signed request header")
	}
	value := SignedRequest{AccountID: fields["accountID"], ClientID: fields["clientID"], NodeID: fields["nodeID"],
		TrustEpoch: epoch, Audience: fields["audience"], Sequence: sequence, Method: fields["method"], Path: fields["path"],
		IssuedAt: issued.UTC(), Signature: signature}
	copy(value.BodySHA256[:], body)
	return value, nil
}

// OperationTranscript is clientapi.OperationTranscriptV2 over canonical unsigned bytes.
func OperationTranscript(unsigned []byte) []byte {
	return lengthPrefixed([]byte("Plainpost.NodeSyncOperation.v2"), u16(1), unsigned)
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

func u64(value uint64) []byte {
	var result [8]byte
	binary.BigEndian.PutUint64(result[:], value)
	return result[:]
}

// uuidBytes is a UUID's 16 bytes (zeros for a malformed one, which then fails the signature).
func uuidBytes(value string) []byte {
	hexed := strings.ReplaceAll(value, "-", "")
	result := make([]byte, 16)
	if len(hexed) != 32 {
		return result
	}
	for index := range 16 {
		parsed, err := strconv.ParseUint(hexed[2*index:2*index+2], 16, 8)
		if err != nil {
			return make([]byte, 16)
		}
		result[index] = byte(parsed)
	}
	return result
}

func b64(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

func sha256B64(raw []byte) string {
	sum := sha256.Sum256(raw)
	return b64(sum[:])
}
