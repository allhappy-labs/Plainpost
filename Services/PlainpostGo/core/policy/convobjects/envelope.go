// Package convobjects is the conversation-object channel (conversation-objects-v1; design:
// docs/plans/2026-11-19-conversation-state-design.md, §2.3 and §3.3; issue #25): the object envelope, its object IDs,
// and the fold a store and a reader apply to it.
//
// A conversation object is per-member or shared state on a conversation that isn't provider truth (a pin, a snooze,
// an assignment, a comment …). It is filed under a scope (a logical mailbox) with the conversation's anchor key and
// key set, and carries its kind's own JSON as an opaque payload, so the store needs no knowledge of kinds:
// cardinality is in the object ID (s. for single-valued kinds, a. for append kinds), writes are compare-and-set on
// baseRevision, and a reader shows an object when its keys meet the thread's key set. Protocol/conversation-objects-v1
// pins the envelope, the IDs and the fold.
package convobjects

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	gen "github.com/allhappy-labs/plainpost/services/protocol/gen/conversationobjectsv1"
)

// The envelope kinds.
const (
	ObjectKind = "conversation-object.v1"
	WriteKind  = "conversation-object-write.v1"
)

// Bounds, from Protocol/conversation-objects-v1/conversation-object.schema.json.
const (
	MaxPayloadBytes     = gen.PayloadBytesMaximum
	MaxKeys             = gen.KeysMaxItems
	MaxPrincipalBytes   = gen.PrincipalIDMaxUTF8Bytes
	MaxCommentBodyBytes = gen.CommentPayloadBodyMarkdownMaxUTF8Bytes
)

// Visibility says who may read an object: its owner only, or every principal the scope admits.
type Visibility string

const (
	VisibilityOwner Visibility = "owner"
	VisibilityScope Visibility = "scope"
)

// Error is a refusal: a node-sync-v1 problem category (invalid_request, unauthorized) and a stable reason.
type Error struct {
	Category string `json:"category"`
	Reason   string `json:"reason"`
}

func (e *Error) Error() string { return "convobjects: " + e.Category + ": " + e.Reason }

func invalid(reason string) error { return &Error{Category: "invalid_request", Reason: reason} }

// Object is a stored record, as the store keeps it and a reader receives it.
type Object struct {
	ObjectID        string
	Scope           string
	ConversationKey string
	Keys            []string
	ObjectKind      string
	Owner           string
	Visibility      Visibility
	Revision        string
	BaseRevision    string
	Actor           json.RawMessage
	CreatedAt       time.Time
	UpdatedAt       time.Time
	Deleted         bool
	Payload         []byte
}

// Write is a put or a delete (Deleted) of one object, compare-and-set on BaseRevision ("0" creates).
type Write struct {
	ObjectID        string
	Scope           string
	ConversationKey string
	Keys            []string
	ObjectKind      string
	Owner           string
	Visibility      Visibility
	BaseRevision    string
	Actor           json.RawMessage
	Deleted         bool
	Payload         []byte
}

type objectWire struct {
	Kind            string          `json:"kind"`
	ObjectID        string          `json:"objectID"`
	Scope           string          `json:"scope"`
	ConversationKey string          `json:"conversationKey"`
	Keys            []string        `json:"keys"`
	ObjectKind      string          `json:"objectKind"`
	Owner           string          `json:"owner"`
	Visibility      Visibility      `json:"visibility"`
	Revision        string          `json:"revision"`
	BaseRevision    string          `json:"baseRevision"`
	Actor           json.RawMessage `json:"actor"`
	CreatedAt       string          `json:"createdAt"`
	UpdatedAt       string          `json:"updatedAt"`
	Deleted         bool            `json:"deleted"`
	Payload         string          `json:"payload"`
}

type writeWire struct {
	Kind            string          `json:"kind"`
	ObjectID        string          `json:"objectID"`
	Scope           string          `json:"scope"`
	ConversationKey string          `json:"conversationKey"`
	Keys            []string        `json:"keys"`
	ObjectKind      string          `json:"objectKind"`
	Owner           string          `json:"owner"`
	Visibility      Visibility      `json:"visibility"`
	BaseRevision    string          `json:"baseRevision"`
	Actor           json.RawMessage `json:"actor"`
	Deleted         bool            `json:"deleted"`
	Payload         string          `json:"payload"`
}

var (
	objectFields = []string{"kind", "objectID", "scope", "conversationKey", "keys", "objectKind", "owner", "visibility",
		"revision", "baseRevision", "actor", "createdAt", "updatedAt", "deleted", "payload"}
	writeFields = []string{"kind", "objectID", "scope", "conversationKey", "keys", "objectKind", "owner", "visibility",
		"baseRevision", "actor", "deleted", "payload"}

	scopePattern      = regexp.MustCompile(patterns["scope"])
	keyPattern        = regexp.MustCompile(patterns["conversationKey"])
	objectKindPattern = regexp.MustCompile(patterns["objectKind"])
	revisionPattern   = regexp.MustCompile(patterns["revision"])
	timestampPattern  = regexp.MustCompile(patterns["timestamp"])
	objectIDPattern   = regexp.MustCompile(patterns["objectID"])
	zeroScope         = strings.Repeat("A", 43)
)

// patterns are the schema's $defs patterns the envelope checks with a regular expression (codegen emits bounds and
// enums, not patterns; a test holds these to the schema).
var patterns = map[string]string{
	"scope":           `^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$`,
	"conversationKey": `^(cv1_|cv1s_|cvl_|gmt1_)[0-9a-f]{40}$`,
	"objectKind":      `^[a-z][a-z0-9_]{0,63}$`,
	"revision":        `^(0|[1-9][0-9]{0,19})$`,
	"timestamp":       `^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`,
	"objectID":        `^(s\.[0-9a-f]{40}|a\.[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})$`,
}

// DecodeObject decodes and validates a stored record: exact keys, every bound, the ID rule and the kind's payload.
func DecodeObject(raw []byte) (Object, error) {
	var wire objectWire
	if err := decodeExact(raw, objectFields, &wire); err != nil {
		return Object{}, err
	}
	if wire.Kind != ObjectKind {
		return Object{}, invalid("kind")
	}
	payload, err := decodePayload(wire.Payload)
	if err != nil {
		return Object{}, err
	}
	o := Object{ObjectID: wire.ObjectID, Scope: wire.Scope, ConversationKey: wire.ConversationKey, Keys: wire.Keys,
		ObjectKind: wire.ObjectKind, Owner: wire.Owner, Visibility: wire.Visibility, Revision: wire.Revision,
		BaseRevision: wire.BaseRevision, Actor: wire.Actor, Deleted: wire.Deleted, Payload: payload}
	if o.CreatedAt, err = parseTimestamp(wire.CreatedAt, "createdAt"); err != nil {
		return Object{}, err
	}
	if o.UpdatedAt, err = parseTimestamp(wire.UpdatedAt, "updatedAt"); err != nil {
		return Object{}, err
	}
	return o, ValidateObject(o)
}

// DecodeWrite decodes and validates a write.
func DecodeWrite(raw []byte) (Write, error) {
	var wire writeWire
	if err := decodeExact(raw, writeFields, &wire); err != nil {
		return Write{}, err
	}
	if wire.Kind != WriteKind {
		return Write{}, invalid("kind")
	}
	payload, err := decodePayload(wire.Payload)
	if err != nil {
		return Write{}, err
	}
	w := Write{ObjectID: wire.ObjectID, Scope: wire.Scope, ConversationKey: wire.ConversationKey, Keys: wire.Keys,
		ObjectKind: wire.ObjectKind, Owner: wire.Owner, Visibility: wire.Visibility, BaseRevision: wire.BaseRevision,
		Actor: wire.Actor, Deleted: wire.Deleted, Payload: payload}
	return w, ValidateWrite(w)
}

// MarshalJSON is the record's wire form, every member present, the payload unpadded base64url.
func (o Object) MarshalJSON() ([]byte, error) {
	return json.Marshal(objectWire{Kind: ObjectKind, ObjectID: o.ObjectID, Scope: o.Scope, ConversationKey: o.ConversationKey,
		Keys: o.Keys, ObjectKind: o.ObjectKind, Owner: o.Owner, Visibility: o.Visibility, Revision: o.Revision,
		BaseRevision: o.BaseRevision, Actor: o.Actor, CreatedAt: formatTimestamp(o.CreatedAt),
		UpdatedAt: formatTimestamp(o.UpdatedAt), Deleted: o.Deleted, Payload: base64.RawURLEncoding.EncodeToString(o.Payload)})
}

// MarshalJSON is the write's wire form.
func (w Write) MarshalJSON() ([]byte, error) {
	return json.Marshal(writeWire{Kind: WriteKind, ObjectID: w.ObjectID, Scope: w.Scope, ConversationKey: w.ConversationKey,
		Keys: w.Keys, ObjectKind: w.ObjectKind, Owner: w.Owner, Visibility: w.Visibility, BaseRevision: w.BaseRevision,
		Actor: w.Actor, Deleted: w.Deleted, Payload: base64.RawURLEncoding.EncodeToString(w.Payload)})
}

// ValidateObject checks a record: the write's rules, a revision of at least 1, and updatedAt not before createdAt.
func ValidateObject(o Object) error {
	if err := validateCommon(o.ObjectID, o.Scope, o.ConversationKey, o.Keys, o.ObjectKind, o.Owner, o.Visibility,
		o.BaseRevision, o.Actor, o.Deleted, o.Payload); err != nil {
		return err
	}
	if !revisionPattern.MatchString(o.Revision) || o.Revision == "0" {
		return invalid("revision")
	}
	if o.UpdatedAt.Before(o.CreatedAt) {
		return invalid("updatedAt")
	}
	return nil
}

// ValidateWrite checks a write: exact forms and bounds, the anchor-first ascending key set, the ID rule for the kind's
// cardinality, the kind's visibility, a local anchor never team-visible, a tombstone without a payload, and a live
// known kind's payload against its schema.
func ValidateWrite(w Write) error {
	return validateCommon(w.ObjectID, w.Scope, w.ConversationKey, w.Keys, w.ObjectKind, w.Owner, w.Visibility,
		w.BaseRevision, w.Actor, w.Deleted, w.Payload)
}

func validateCommon(objectID, scope, conversationKey string, keys []string, objectKind, owner string,
	visibility Visibility, baseRevision string, actor json.RawMessage, deleted bool, payload []byte) error {
	if !validScope(scope) {
		return invalid("scope")
	}
	if !keyPattern.MatchString(conversationKey) {
		return invalid("conversationKey")
	}
	if err := validateKeys(conversationKey, keys); err != nil {
		return err
	}
	if !objectKindPattern.MatchString(objectKind) {
		return invalid("objectKind")
	}
	if !validPrincipal(owner) {
		return invalid("owner")
	}
	if visibility != VisibilityOwner && visibility != VisibilityScope {
		return invalid("visibility")
	}
	if !revisionPattern.MatchString(baseRevision) {
		return invalid("baseRevision")
	}
	if !isJSONObject(actor) {
		return invalid("actor")
	}
	policy, known := kinds[objectKind]
	switch {
	case strings.HasPrefix(objectID, SinglePrefix):
		if known && policy.append {
			return invalid("cardinality")
		}
		if objectID != SingleObjectID(scope, objectKind, owner, conversationKey) {
			return invalid("objectID")
		}
	case strings.HasPrefix(objectID, AppendPrefix):
		if known && !policy.append {
			return invalid("cardinality")
		}
		if !ValidAppendObjectID(objectID) {
			return invalid("objectID")
		}
	default:
		return invalid("objectID")
	}
	if known && visibility != policy.visibility {
		return invalid("visibility")
	}
	if visibility == VisibilityScope && strings.HasPrefix(conversationKey, localKeyPrefix) {
		return invalid("local-key-team-visible")
	}
	if deleted {
		if len(payload) != 0 {
			return invalid("tombstone-payload")
		}
		return nil
	}
	if len(payload) == 0 {
		return invalid("payload")
	}
	if len(payload) > MaxPayloadBytes {
		return invalid("payload-too-large")
	}
	if known {
		if err := policy.check(payload); err != nil {
			return invalid("payload-schema")
		}
	}
	return nil
}

const localKeyPrefix = "cvl_"

// validScope: a logical mailbox in its wire form, not all zero.
func validScope(scope string) bool { return scopePattern.MatchString(scope) && scope != zeroScope }

// validateKeys: 1 to MaxKeys keys, the anchor first, the rest ascending and distinct, each a conversation key or
// alias.
func validateKeys(anchor string, keys []string) error {
	if len(keys) == 0 || len(keys) > MaxKeys {
		return invalid("keys")
	}
	if keys[0] != anchor {
		return invalid("keys-anchor")
	}
	for i, key := range keys {
		if !keyPattern.MatchString(key) {
			return invalid("keys")
		}
		if i > 0 && key == anchor {
			return invalid("keys-order")
		}
		if i > 1 && keys[i-1] >= key {
			return invalid("keys-order")
		}
	}
	return nil
}

// validPrincipal: an opaque principal ID of 1 to MaxPrincipalBytes UTF-8 bytes with no control characters.
func validPrincipal(value string) bool {
	if value == "" || len(value) > MaxPrincipalBytes || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var value map[string]json.RawMessage
	return json.Unmarshal(trimmed, &value) == nil
}

// decodePayload is strict unpadded base64url: no padding, no other alphabet, canonical trailing bits.
func decodePayload(value string) ([]byte, error) {
	payload, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil {
		return nil, invalid("payload-encoding")
	}
	return payload, nil
}

func parseTimestamp(value, field string) (time.Time, error) {
	if !timestampPattern.MatchString(value) {
		return time.Time{}, invalid(field)
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, invalid(field)
	}
	return parsed, nil
}

func formatTimestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// decodeExact decodes a JSON object whose members are exactly fields (each once, matched case-sensitively), which
// encoding/json alone doesn't check.
func decodeExact(raw []byte, fields []string, v any) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return invalid("json")
	}
	if len(members) != len(fields) {
		return invalid("members")
	}
	for _, field := range fields {
		if _, ok := members[field]; !ok {
			return invalid("members")
		}
	}
	if err := checkDuplicateMembers(raw); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return invalid("json")
	}
	return nil
}

// checkDuplicateMembers refuses an object that names a member twice at its top level.
func checkDuplicateMembers(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.Token(); err != nil {
		return invalid("json")
	}
	var seen []string
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return invalid("json")
		}
		name, _ := token.(string)
		if slices.Contains(seen, name) {
			return invalid("members")
		}
		seen = append(seen, name)
		var skip json.RawMessage
		if err := decoder.Decode(&skip); err != nil {
			return invalid("json")
		}
	}
	return nil
}

var errPayload = errors.New("payload does not match its kind")

func payloadError(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errPayload}, args...)...)
}
