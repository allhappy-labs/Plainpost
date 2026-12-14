package convobjects

import (
	"encoding/json"
	"regexp"
	"strconv"
	"time"

	gen "github.com/allhappy-labs/plainpost/services/protocol/gen/conversationobjectsv1"
)

// The Node API's documents (conversation-object.schema.json: changesRequest, changesResult, writeRequest,
// writeResult, conflict): POST /v1/conversation-objects/changes pages one scope's records, POST
// /v1/conversation-objects/write stores one write. The Node serves them (internal/node/convobject); the core's sync
// (slice 8) sends them.
const (
	ChangesRequestKind = "conversation-object-changes-request.v1"
	ChangesResultKind  = "conversation-object-changes-result.v1"
	WriteRequestKind   = "conversation-object-write-request.v1"
	WriteResultKind    = "conversation-object-write-result.v1"
	ConflictKind       = "conversation-object-conflict.v1"
)

// API bounds.
const (
	// MaxPageSize is the most records one changes page holds, and the largest limit a request may name.
	MaxPageSize = gen.PageLimitMaximum
	// MaxActorBytes is the Node's bound on a write's actor, as the request spells it.
	MaxActorBytes = gen.ActorBytesMaximum
	// MaxRevision is the largest revision a store keeps (revisions are BIGINT on the Node).
	MaxRevision = uint64(1<<63 - 1)
)

var operationIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// ValidOperationID says whether id is a write's retry key: 1 to 128 of [A-Za-z0-9._-].
func ValidOperationID(id string) bool { return operationIDPattern.MatchString(id) }

// ChangesRequest asks for one scope's records after Since, at most Limit of them.
type ChangesRequest struct {
	Scope string
	Since uint64
	Limit int
}

// ChangesResult is one page: the records (tombstones included) the asker may read, in revision order, and the
// cursor to send next. Revision is the last record's when More, else the scope's head.
type ChangesResult struct {
	Objects  []Object
	Revision uint64
	More     bool
}

// WriteRequest is one put or delete under a retry key.
type WriteRequest struct {
	OperationID string
	Write       Write
}

// WriteResult is a stored write's revision and times.
type WriteResult struct {
	ObjectID  string
	Revision  uint64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Conflict is a 409 body: the record the write lost to, or nil when it named a record there isn't.
type Conflict struct {
	Current *Object
}

type changesRequestWire struct {
	Kind  string `json:"kind"`
	Scope string `json:"scope"`
	Since string `json:"since"`
	Limit int    `json:"limit"`
}

type changesResultWire struct {
	Kind     string            `json:"kind"`
	Objects  []json.RawMessage `json:"objects"`
	Revision string            `json:"revision"`
	More     bool              `json:"more"`
}

type writeRequestWire struct {
	Kind        string          `json:"kind"`
	OperationID string          `json:"operationID"`
	Write       json.RawMessage `json:"write"`
}

type writeResultWire struct {
	Kind      string `json:"kind"`
	ObjectID  string `json:"objectID"`
	Revision  string `json:"revision"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

type conflictWire struct {
	Kind    string          `json:"kind"`
	Current json.RawMessage `json:"current"`
}

// parseRevision reads a canonical decimal within MaxRevision; zero only when allowZero.
func parseRevision(value string, allowZero bool) (uint64, bool) {
	if !revisionPattern.MatchString(value) {
		return 0, false
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil || parsed > MaxRevision || (parsed == 0 && !allowZero) {
		return 0, false
	}
	return parsed, true
}

func validLimit(limit int) bool { return limit >= gen.PageLimitMinimum && limit <= MaxPageSize }

// DecodeChangesRequest decodes and validates a changes request.
func DecodeChangesRequest(raw []byte) (ChangesRequest, error) {
	var wire changesRequestWire
	if err := decodeExact(raw, []string{"kind", "scope", "since", "limit"}, &wire); err != nil {
		return ChangesRequest{}, err
	}
	if wire.Kind != ChangesRequestKind {
		return ChangesRequest{}, invalid("kind")
	}
	request := ChangesRequest{Scope: wire.Scope, Limit: wire.Limit}
	since, ok := parseRevision(wire.Since, true)
	if !ok {
		return ChangesRequest{}, invalid("since")
	}
	request.Since = since
	return request, request.Validate()
}

// Validate checks the scope and the limit.
func (r ChangesRequest) Validate() error {
	if !validScope(r.Scope) {
		return invalid("scope")
	}
	if r.Since > MaxRevision {
		return invalid("since")
	}
	if !validLimit(r.Limit) {
		return invalid("limit")
	}
	return nil
}

// MarshalJSON is the request's wire form.
func (r ChangesRequest) MarshalJSON() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(changesRequestWire{Kind: ChangesRequestKind, Scope: r.Scope, Since: strconv.FormatUint(r.Since, 10), Limit: r.Limit})
}

// DecodeChangesResult decodes and validates a page: every record valid and of the page's order (ascending
// revisions, each at most the cursor).
func DecodeChangesResult(raw []byte) (ChangesResult, error) {
	var wire changesResultWire
	if err := decodeExact(raw, []string{"kind", "objects", "revision", "more"}, &wire); err != nil {
		return ChangesResult{}, err
	}
	if wire.Kind != ChangesResultKind || wire.Objects == nil {
		return ChangesResult{}, invalid("kind")
	}
	result := ChangesResult{More: wire.More, Objects: make([]Object, 0, len(wire.Objects))}
	revision, ok := parseRevision(wire.Revision, true)
	if !ok {
		return ChangesResult{}, invalid("revision")
	}
	result.Revision = revision
	for _, item := range wire.Objects {
		object, err := DecodeObject(item)
		if err != nil {
			return ChangesResult{}, err
		}
		result.Objects = append(result.Objects, object)
	}
	return result, result.Validate()
}

// Validate checks a page's bounds and order.
func (r ChangesResult) Validate() error {
	if len(r.Objects) > MaxPageSize {
		return invalid("objects")
	}
	var previous uint64
	scope := ""
	for i, object := range r.Objects {
		if err := ValidateObject(object); err != nil {
			return err
		}
		revision, ok := parseRevision(object.Revision, false)
		if !ok || revision <= previous || revision > r.Revision || (i > 0 && object.Scope != scope) {
			return invalid("objects-order")
		}
		previous, scope = revision, object.Scope
	}
	if r.More && (len(r.Objects) == 0 || previous != r.Revision) {
		return invalid("more")
	}
	return nil
}

// MarshalJSON is the page's wire form.
func (r ChangesResult) MarshalJSON() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	wire := changesResultWire{Kind: ChangesResultKind, Objects: make([]json.RawMessage, 0, len(r.Objects)), Revision: strconv.FormatUint(r.Revision, 10), More: r.More}
	for _, object := range r.Objects {
		raw, err := json.Marshal(object)
		if err != nil {
			return nil, err
		}
		wire.Objects = append(wire.Objects, raw)
	}
	return json.Marshal(wire)
}

// DecodeWriteRequest decodes and validates a write request: the retry key, the write, and the actor's bound.
func DecodeWriteRequest(raw []byte) (WriteRequest, error) {
	var wire writeRequestWire
	if err := decodeExact(raw, []string{"kind", "operationID", "write"}, &wire); err != nil {
		return WriteRequest{}, err
	}
	if wire.Kind != WriteRequestKind {
		return WriteRequest{}, invalid("kind")
	}
	if !ValidOperationID(wire.OperationID) {
		return WriteRequest{}, invalid("operationID")
	}
	write, err := DecodeWrite(wire.Write)
	if err != nil {
		return WriteRequest{}, err
	}
	request := WriteRequest{OperationID: wire.OperationID, Write: write}
	return request, request.Validate()
}

// Validate checks the retry key, the write and the actor's bound.
func (r WriteRequest) Validate() error {
	if !ValidOperationID(r.OperationID) {
		return invalid("operationID")
	}
	if err := ValidateWrite(r.Write); err != nil {
		return err
	}
	if len(r.Write.Actor) > MaxActorBytes {
		return invalid("actor-too-large")
	}
	if _, ok := parseRevision(r.Write.BaseRevision, true); !ok {
		return invalid("baseRevision")
	}
	return nil
}

// MarshalJSON is the request's wire form.
func (r WriteRequest) MarshalJSON() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	write, err := json.Marshal(r.Write)
	if err != nil {
		return nil, err
	}
	return json.Marshal(writeRequestWire{Kind: WriteRequestKind, OperationID: r.OperationID, Write: write})
}

// DecodeWriteResult decodes and validates a write's answer.
func DecodeWriteResult(raw []byte) (WriteResult, error) {
	var wire writeResultWire
	if err := decodeExact(raw, []string{"kind", "objectID", "revision", "createdAt", "updatedAt"}, &wire); err != nil {
		return WriteResult{}, err
	}
	if wire.Kind != WriteResultKind {
		return WriteResult{}, invalid("kind")
	}
	result := WriteResult{ObjectID: wire.ObjectID}
	revision, ok := parseRevision(wire.Revision, false)
	if !ok {
		return WriteResult{}, invalid("revision")
	}
	result.Revision = revision
	var err error
	if result.CreatedAt, err = parseTimestamp(wire.CreatedAt, "createdAt"); err != nil {
		return WriteResult{}, err
	}
	if result.UpdatedAt, err = parseTimestamp(wire.UpdatedAt, "updatedAt"); err != nil {
		return WriteResult{}, err
	}
	return result, result.Validate()
}

// Validate checks the ID's form, the revision and the times.
func (r WriteResult) Validate() error {
	if !objectIDPattern.MatchString(r.ObjectID) {
		return invalid("objectID")
	}
	if r.Revision == 0 || r.Revision > MaxRevision {
		return invalid("revision")
	}
	if r.UpdatedAt.Before(r.CreatedAt) {
		return invalid("updatedAt")
	}
	return nil
}

// MarshalJSON is the answer's wire form.
func (r WriteResult) MarshalJSON() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(writeResultWire{Kind: WriteResultKind, ObjectID: r.ObjectID, Revision: strconv.FormatUint(r.Revision, 10),
		CreatedAt: formatTimestamp(r.CreatedAt), UpdatedAt: formatTimestamp(r.UpdatedAt)})
}

// DecodeConflict decodes and validates a 409 body.
func DecodeConflict(raw []byte) (Conflict, error) {
	var wire conflictWire
	if err := decodeExact(raw, []string{"kind", "current"}, &wire); err != nil {
		return Conflict{}, err
	}
	if wire.Kind != ConflictKind {
		return Conflict{}, invalid("kind")
	}
	if string(wire.Current) == "null" {
		return Conflict{}, nil
	}
	current, err := DecodeObject(wire.Current)
	if err != nil {
		return Conflict{}, err
	}
	return Conflict{Current: &current}, nil
}

// MarshalJSON is the body's wire form.
func (c Conflict) MarshalJSON() ([]byte, error) {
	wire := conflictWire{Kind: ConflictKind, Current: json.RawMessage("null")}
	if c.Current != nil {
		if err := ValidateObject(*c.Current); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(*c.Current)
		if err != nil {
			return nil, err
		}
		wire.Current = raw
	}
	return json.Marshal(wire)
}

// Readable says whether principal may read o: a scope-visible record, or an owner-only one principal owns. The
// changes feed and the view both apply it.
func Readable(o Object, principal string) bool {
	return o.Visibility == VisibilityScope || o.Owner == principal
}
