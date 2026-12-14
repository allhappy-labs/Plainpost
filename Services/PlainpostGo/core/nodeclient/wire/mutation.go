package wire

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// OperationKind is the envelope kind of a signed operation.
const OperationKind = "node-sync.operation.v2"

// canonicalJSON is clientapi/model.go's canonicalJSON: declaration order, no HTML escaping, no newline.
func canonicalJSON(value any) ([]byte, error) {
	var result bytes.Buffer
	encoder := json.NewEncoder(&result)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(result.Bytes(), []byte{'\n'}), nil
}

func decodeStrict(raw []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("trailing data")
	}
	return nil
}

func b64(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

// operationEnvelopeWire and unsignedOperationWire are clientapi/model.go's (declaration order is the
// canonical order).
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

// operationActorWire is the signed actor (node-sync.operation.v2); declaration order is the canonical order.
type operationActorWire struct {
	Origin  string `json:"origin"`
	RunID   string `json:"runID,omitempty"`
	Surface string `json:"surface,omitempty"`
}

// Operation is a signed canonical node-sync.operation.v2 as DecodeOperation reads it. Kind is the envelope
// kind (OperationKind); VariantKind the operation member's kind (set_read, save_draft, …); Variant its
// exact bytes.
type Operation struct {
	AccountID      string
	ClientID       string
	NodeID         string
	Actor          activity.OperationActor
	IdempotencyKey string
	IssuedAt       string
	Kind           string
	Logical        identity.LogicalMailboxID
	AuthorityEpoch uint64
	TrustEpoch     string
	Signature      []byte
	Variant        json.RawMessage
	VariantKind    string
}

// DecodeOperation reads a signed canonical operation (NodeSyncCodec.decodeOperation's envelope checks:
// the kind, a 64-byte base64url signature, the logical mailbox, a decimal authority epoch, a variant
// with a kind).
func DecodeOperation(canonical []byte) (Operation, error) {
	var envelope operationEnvelopeWire
	if err := decodeStrict(canonical, &envelope); err != nil {
		return Operation{}, fmt.Errorf("wire: operation: %w", err)
	}
	if envelope.Kind != OperationKind {
		return Operation{}, fmt.Errorf("wire: operation kind %q", envelope.Kind)
	}
	logical, err := identity.ParseLogicalMailboxID(envelope.LogicalMailboxID)
	if err != nil {
		return Operation{}, fmt.Errorf("wire: operation mailbox: %w", err)
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(envelope.Signature)
	if err != nil || len(signature) != 64 {
		return Operation{}, errors.New("wire: operation signature")
	}
	epoch, ok := decimal(envelope.AuthorityEpoch, false)
	if !ok {
		return Operation{}, errors.New("wire: operation authority epoch")
	}
	actor := activity.OperationActor{Origin: activity.Origin(envelope.Actor.Origin), RunID: envelope.Actor.RunID, Surface: envelope.Actor.Surface}
	if actor.Validate() != nil {
		return Operation{}, errors.New("wire: operation actor")
	}
	var variant struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(envelope.Operation, &variant); err != nil || variant.Kind == "" {
		return Operation{}, errors.New("wire: operation variant")
	}
	return Operation{AccountID: envelope.AccountID, ClientID: envelope.ClientID, NodeID: envelope.NodeID, Actor: actor,
		IdempotencyKey: envelope.IdempotencyKey, IssuedAt: envelope.IssuedAt, Kind: envelope.Kind, Logical: logical,
		AuthorityEpoch: epoch, TrustEpoch: envelope.TrustEpoch, Signature: signature,
		Variant: append(json.RawMessage(nil), envelope.Operation...), VariantKind: variant.Kind}, nil
}

// UnsignedOperation is the canonical bytes custody signed for a signed operation: the envelope without
// its signature member (NodeSyncCodec.canonicalUnsignedOperation).
func UnsignedOperation(canonical []byte) ([]byte, error) {
	var envelope operationEnvelopeWire
	if err := decodeStrict(canonical, &envelope); err != nil {
		return nil, fmt.Errorf("wire: operation: %w", err)
	}
	return canonicalJSON(unsignedOperationWire{AccountID: envelope.AccountID, Actor: envelope.Actor, AuthorityEpoch: envelope.AuthorityEpoch,
		ClientID: envelope.ClientID, IdempotencyKey: envelope.IdempotencyKey, IssuedAt: envelope.IssuedAt, Kind: envelope.Kind,
		LogicalMailboxID: envelope.LogicalMailboxID, NodeID: envelope.NodeID, Operation: envelope.Operation,
		TrustEpoch: envelope.TrustEpoch})
}

// mutationRequestWire is clientapi/model.go's.
type mutationRequestWire struct {
	CanonicalOperation      string `json:"canonicalOperation"`
	CanonicalOperationBytes uint32 `json:"canonicalOperationBytes"`
	Kind                    string `json:"kind"`
}

// MutationRequestBody is the POST /v1/mutations body: node-sync.mutation-request.v1 around the exact
// signed canonical bytes (base64url, their length).
func MutationRequestBody(canonical []byte) []byte {
	body, err := canonicalJSON(mutationRequestWire{CanonicalOperation: b64(canonical),
		CanonicalOperationBytes: uint32(len(canonical)), Kind: "node-sync.mutation-request.v1"})
	if err != nil {
		panic(fmt.Sprintf("wire: mutation request: %v", err)) // a struct of strings always encodes
	}
	return body
}

// MaxCanonicalOperationBytes bounds a signed operation (the mutation request's canonicalOperationBytes).
const MaxCanonicalOperationBytes = nodesyncv1.SyncMutationRequestCanonicalOperationBytesMaximum

// MutationResult is node-sync.mutation-result.v1: the Node's state for an idempotency key.
type MutationResult struct{ IdempotencyKey, State string }

// AnswerKind is how a POST /v1/mutations answer reads (MailIntentRouter.post over NodeSyncClient.mutation).
type AnswerKind int

const (
	// AnswerOther is anything else: a transport-level answer the router treats as ambiguous (the
	// operation may have applied; settle the retained request).
	AnswerOther AnswerKind = iota
	// AnswerResult is a 2xx mutation result. The router still checks Result.IdempotencyKey against its
	// own key (a different key is ambiguous).
	AnswerResult
	// AnswerConflict is a 409 conflict without a reason (NodeSyncClientError.conflict).
	AnswerConflict
	// AnswerNotFound is a 404.
	AnswerNotFound
	// AnswerInvalidRequest is an invalid_request problem, whatever its reason.
	AnswerInvalidRequest
	// AnswerSendingLimit is any other problem whose reason is sending_limit_reached: a hosted Node's
	// sending cap refused before recording anything.
	AnswerSendingLimit
)

// MutationAnswer is a classified POST /v1/mutations answer. Reason is the problem's reason when the Node
// named one (any kind but AnswerResult and AnswerNotFound).
type MutationAnswer struct {
	Kind   AnswerKind
	Result MutationResult
	Reason string
}

// ReasonSendingLimitReached is the problem reason of a hosted Node's sending cap.
const ReasonSendingLimitReached = "sending_limit_reached"

// ClassifyMutationResponse reads a POST /v1/mutations answer as NodeSyncClient.mutation and
// MailIntentRouter.post do. A 2xx body that isn't a mutation result is AnswerOther (Swift's
// invalidResponse, ambiguous to the router).
func ClassifyMutationResponse(response nodeclient.Response) MutationAnswer {
	if response.Status >= 200 && response.Status <= 299 {
		result, err := decodeMutationResult(response.Body)
		if err != nil {
			return MutationAnswer{Kind: AnswerOther}
		}
		return MutationAnswer{Kind: AnswerResult, Result: result}
	}
	failure := NewResponseError(response)
	answer := MutationAnswer{Kind: AnswerOther, Reason: failure.Reason}
	switch {
	case failure.Kind == KindNotFound:
		answer.Kind = AnswerNotFound
	case failure.Kind == KindConflict:
		answer.Kind = AnswerConflict
	case failure.Kind == KindProblem && failure.Category == ProblemInvalidRequest:
		answer.Kind = AnswerInvalidRequest
	case failure.Kind == KindProblem && failure.HasReason && failure.Reason == ReasonSendingLimitReached:
		answer.Kind = AnswerSendingLimit
	}
	return answer
}

// decodeMutationResult is NodeSyncCodec.decodeMutationResult, a relaxed read: members a newer Node adds
// are set aside; the kind and both strings are required.
func decodeMutationResult(body []byte) (MutationResult, error) {
	var w struct {
		IdempotencyKey *string `json:"idempotencyKey"`
		Kind           string  `json:"kind"`
		State          *string `json:"state"`
	}
	if err := json.Unmarshal(body, &w); err != nil {
		return MutationResult{}, err
	}
	if w.Kind != "node-sync.mutation-result.v1" || w.IdempotencyKey == nil || w.State == nil || *w.IdempotencyKey == "" || *w.State == "" {
		return MutationResult{}, errors.New("wire: not a mutation result")
	}
	return MutationResult{IdempotencyKey: *w.IdempotencyKey, State: *w.State}, nil
}

// Problem categories (node-sync.problem.v1; NodeSyncProblem). ProblemUnknown is a category this client
// doesn't know.
const (
	ProblemInvalidRequest = "invalid_request"
	ProblemUnauthorized   = "unauthorized"
	ProblemConflict       = "conflict"
	ProblemStaleCursor    = "stale_cursor"
	ProblemUnavailable    = "unavailable"
	ProblemUnknown        = "unknown"
)

// ResponseError kinds: NodeSyncClientError's cases for a Node answer.
const (
	KindNotFound        = "notFound"
	KindConflict        = "conflict"
	KindProblem         = "problem"
	KindInvalidResponse = "invalidResponse"
)

// ResponseError is a non-2xx (or unreadable) Node answer to a read the encoder or the router made,
// classified as NodeSyncClient.map does: Kind notFound (404), conflict (a 409 conflict without a reason),
// problem (Category, and Reason when the Node named one), or invalidResponse.
type ResponseError struct {
	Status    int
	Kind      string
	Category  string
	Reason    string
	HasReason bool
}

func (e *ResponseError) Error() string {
	switch e.Kind {
	case KindProblem:
		if e.HasReason {
			return fmt.Sprintf("wire: node answered %d: problem %s (%s)", e.Status, e.Category, e.Reason)
		}
		return fmt.Sprintf("wire: node answered %d: problem %s", e.Status, e.Category)
	}
	return fmt.Sprintf("wire: node answered %d: %s", e.Status, e.Kind)
}

// NewResponseError classifies a non-2xx answer (NodeSyncClient.map(response)).
func NewResponseError(response nodeclient.Response) *ResponseError {
	status := response.Status
	if status == 404 {
		return &ResponseError{Status: status, Kind: KindNotFound}
	}
	if category, reason, hasReason, ok := decodeProblem(response.Body); ok {
		problem := func(category string) *ResponseError {
			return &ResponseError{Status: status, Kind: KindProblem, Category: category, Reason: reason, HasReason: hasReason}
		}
		switch category {
		case ProblemConflict:
			// A conflict that names why (a draft upload's) keeps its reason.
			if hasReason {
				return problem(ProblemConflict)
			}
			return &ResponseError{Status: status, Kind: KindConflict}
		case ProblemStaleCursor, ProblemUnauthorized, ProblemInvalidRequest, ProblemUnavailable:
			return problem(category)
		}
		// A category a newer Node added: its status still says what kind of failure it is.
		switch byStatus := statusError(status); byStatus.Kind {
		case KindInvalidResponse:
			return problem(ProblemUnknown)
		case KindProblem:
			return problem(byStatus.Category)
		default:
			return byStatus
		}
	}
	if status >= 500 {
		return &ResponseError{Status: status, Kind: KindProblem, Category: ProblemUnavailable}
	}
	return &ResponseError{Status: status, Kind: KindInvalidResponse}
}

// statusError is NodeSyncClient.map(statusCode:).
func statusError(status int) *ResponseError {
	switch {
	case status == 404:
		return &ResponseError{Status: status, Kind: KindNotFound}
	case status == 401 || status == 403:
		return &ResponseError{Status: status, Kind: KindProblem, Category: ProblemUnauthorized}
	case status == 409:
		return &ResponseError{Status: status, Kind: KindConflict}
	case status >= 500:
		return &ResponseError{Status: status, Kind: KindProblem, Category: ProblemUnavailable}
	}
	return &ResponseError{Status: status, Kind: KindInvalidResponse}
}

// decodeProblem is NodeSyncCodec.decodeProblem through wire/mailmode's forward-compatible ReadProblemV1: kind
// node-sync.problem.v1, an identifier category (one this client doesn't know reads as ProblemUnknown), an optional
// reason (one it doesn't know, empty included, reads as "unknown"; null is not the canonical omission and is
// refused).
func decodeProblem(body []byte) (category, reason string, hasReason, ok bool) {
	problem, err := mailmode.ReadProblemV1(body)
	if err != nil {
		return "", "", false, false
	}
	return string(problem.Category), string(problem.Reason), problem.Reason != "", true
}

func identifier(value string) bool {
	return value != "" && len(value) <= nodesyncv1.SyncIdentifierMaxUTF8Bytes && utf8.ValidString(value) &&
		!bytes.ContainsRune([]byte(value), 0)
}

// decimal is NodeSyncValidation.decimal: a canonical decimal UInt64 (no sign, no leading zeros).
func decimal(value string, allowZero bool) (uint64, bool) {
	number, err := strconv.ParseUint(value, 10, 64)
	if err != nil || (!allowZero && number == 0) || strconv.FormatUint(number, 10) != value {
		return 0, false
	}
	return number, true
}
