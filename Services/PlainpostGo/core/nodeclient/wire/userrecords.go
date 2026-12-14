package wire

import (
	"encoding/base64"
	"math"
	"slices"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
)

// The user-record routes (P6-u1; NodeSyncClient+Platform.swift's userRecordChanges, putUserRecord and
// deleteUserRecord, NodeSyncPlatformCodec's codecs): POST /v1/user-records/changes, PUT and DELETE
// /v1/user-records/<kind>/<recordID>. Requests are written canonical; the Node's answers (the changes page and a
// write's result) are read forward-compatibly, as the status and capabilities are: canonical JSON, every known member
// present and well formed, members this reader doesn't know set aside.

const (
	userRecordChangesRequestKind = "node-sync.user-record-changes-request.v1"
	userRecordChangesResultKind  = "node-sync.user-record-changes-result.v1"
	userRecordPutRequestKind     = "node-sync.user-record-put-request.v1"
	userRecordDeleteRequestKind  = "node-sync.user-record-delete-request.v1"
	userRecordResultKind         = "node-sync.user-record-result.v1"
	userRecordConflictKind       = "node-sync.user-record-conflict.v1"

	// UserRecordChangesPath is the changes route (POST).
	UserRecordChangesPath = "/v1/user-records/changes"
	userRecordsPrefix     = "/v1/user-records/"
)

// MaxUserRecordPayloadBytes is a record payload's cap (NodeSyncPlatformCodec.maximumRecordPayloadBytes, 64 KiB).
const MaxUserRecordPayloadBytes = 64 << 10

// MaxUserRecordRevision is the largest revision a device takes: revisions cross into Int64 in the stores.
const MaxUserRecordRevision = uint64(math.MaxInt64)

// UserRecordPageLimit is the largest changes page a device asks for.
const UserRecordPageLimit = nodesyncv1.PlatformUserRecordChangesRequestLimitMaximum

// The record scopes (user_records_cas.v1): a request names one only when it is not the default; the empty scope is
// the member one, omitted on the wire.
const (
	UserRecordScopeMember = "member"
	UserRecordScopeTenant = "tenant"
)

// ValidUserRecordScope is NodeSyncPlatformCodec.validRecordScope: empty (omitted), member or tenant.
func ValidUserRecordScope(scope string) bool {
	return scope == "" || slices.Contains(nodesyncv1.PlatformRecordScopeValues(), scope)
}

// UserRecordWriteOptions are a put's or delete's optional members (user_records_cas.v1; only a Node that lists
// FeatureUserRecordsCAS takes them). Scope "" is the member scope, omitted; ExpectedRevision nil is last arrival
// wins, else the record's revision the writer last saw (0: none), which the Node answers with a conflict
// (ReadUserRecordConflict) when it is not the current one. The zero value writes today's bytes.
type UserRecordWriteOptions struct {
	Scope            string
	ExpectedRevision *uint64
}

func (o UserRecordWriteOptions) valid() bool {
	return ValidUserRecordScope(o.Scope) && (o.ExpectedRevision == nil || *o.ExpectedRevision <= MaxUserRecordRevision)
}

func (o UserRecordWriteOptions) expected() string {
	if o.ExpectedRevision == nil {
		return ""
	}
	return strconv.FormatUint(*o.ExpectedRevision, 10)
}

// recordIdentifierPattern is scheduled_job_operation.go's (the same record-identifier rule).

// ValidRecordKind is NodeSyncPlatformCodec.validRecordKind: a feature name (name.vN, 4…64 bytes).
func ValidRecordKind(kind string) bool { return validFeature(kind) }

// ValidRecordIdentifier is NodeSyncPlatformCodec.validRecordIdentifier: 1…128 bytes of [A-Za-z0-9._-], not . or ..
func ValidRecordIdentifier(id string) bool {
	return id != "." && id != ".." && len(id) >= nodesyncv1.PlatformRecordIdentifierMinLength &&
		len(id) <= nodesyncv1.PlatformRecordIdentifierMaxUTF8Bytes && recordIdentifierPattern.MatchString(id)
}

// UserRecord is one record of a changes page (NodeSyncUserRecord): Payload is nil exactly when Deleted.
type UserRecord struct {
	Kind     string
	RecordID string
	Revision uint64
	Payload  []byte
	Deleted  bool
}

func (r UserRecord) valid() bool {
	return ValidRecordKind(r.Kind) && ValidRecordIdentifier(r.RecordID) && r.Revision > 0 && r.Revision <= MaxUserRecordRevision &&
		r.Deleted == (r.Payload == nil) && len(r.Payload) <= MaxUserRecordPayloadBytes
}

// UserRecordChanges is a changes page (NodeSyncUserRecordChanges): the records after the asked cursor, the cursor to
// ask next (Revision), and whether more follow.
type UserRecordChanges struct {
	Records  []UserRecord
	Revision uint64
	More     bool
	// Generation is the Node's restore generation as it read the page (issue #84; it answers it to a client that
	// names user_record_generation.v1): nil from a Node that doesn't send it.
	Generation *uint64
}

// UserRecordResult is a write's answer (NodeSyncUserRecordResult).
type UserRecordResult struct {
	Kind     string
	RecordID string
	Revision uint64
	Deleted  bool
}

type userRecordChangesRequestWire struct {
	Kind  string `json:"kind"`
	Limit int    `json:"limit"`
	Scope string `json:"scope,omitempty"`
	Since string `json:"since"`
}

type userRecordWire struct {
	Deleted    *bool   `json:"deleted"`
	Payload    *string `json:"payload,omitempty"`
	RecordID   *string `json:"recordID"`
	RecordKind *string `json:"recordKind"`
	Revision   *string `json:"revision"`
}

type userRecordChangesResultWire struct {
	Generation *string           `json:"generation,omitempty"`
	Kind       string            `json:"kind"`
	More       *bool             `json:"more"`
	Records    *[]userRecordWire `json:"records"`
	Revision   *string           `json:"revision"`
}

type userRecordPutRequestWire struct {
	ExpectedRevision string `json:"expectedRevision,omitempty"`
	Kind             string `json:"kind"`
	OperationID      string `json:"operationID"`
	Payload          string `json:"payload"`
	Scope            string `json:"scope,omitempty"`
}

type userRecordDeleteRequestWire struct {
	ExpectedRevision string `json:"expectedRevision,omitempty"`
	Kind             string `json:"kind"`
	OperationID      string `json:"operationID"`
	Scope            string `json:"scope,omitempty"`
}

type userRecordConflictWire struct {
	Kind       string          `json:"kind"`
	UserRecord *userRecordWire `json:"userRecord,omitempty"`
}

type userRecordResultWire struct {
	Deleted    *bool   `json:"deleted"`
	Kind       string  `json:"kind"`
	RecordID   *string `json:"recordID"`
	RecordKind *string `json:"recordKind"`
	Revision   *string `json:"revision"`
}

// EncodeUserRecordChangesRequest is NodeSyncPlatformCodec.encodeUserRecordChangesRequest: limit is 1…200, scope ""
// (the member records, omitted) or a ValidUserRecordScope.
func EncodeUserRecordChangesRequest(scope string, since uint64, limit int) ([]byte, error) {
	if limit < nodesyncv1.PlatformUserRecordChangesRequestLimitMinimum || limit > nodesyncv1.PlatformUserRecordChangesRequestLimitMaximum ||
		!ValidUserRecordScope(scope) {
		return nil, ErrInvalid
	}
	return canonical(userRecordChangesRequestWire{Kind: userRecordChangesRequestKind, Limit: limit, Scope: scope, Since: strconv.FormatUint(since, 10)})
}

// EncodeUserRecordPutRequest is NodeSyncPlatformCodec.encodeUserRecordPutRequest: a valid operation ID, a payload of
// 2…64 KiB and valid options. A change this refuses can never be sent (NodeSyncError.invalidValue).
func EncodeUserRecordPutRequest(operationID string, payload []byte, options UserRecordWriteOptions) ([]byte, error) {
	if !ValidRecordIdentifier(operationID) || len(payload) < 2 || len(payload) > MaxUserRecordPayloadBytes || !options.valid() {
		return nil, ErrInvalid
	}
	return canonical(userRecordPutRequestWire{ExpectedRevision: options.expected(), Kind: userRecordPutRequestKind, OperationID: operationID,
		Payload: base64.RawURLEncoding.EncodeToString(payload), Scope: options.Scope})
}

// EncodeUserRecordDeleteRequest is NodeSyncPlatformCodec.encodeUserRecordDeleteRequest.
func EncodeUserRecordDeleteRequest(operationID string, options UserRecordWriteOptions) ([]byte, error) {
	if !ValidRecordIdentifier(operationID) || !options.valid() {
		return nil, ErrInvalid
	}
	return canonical(userRecordDeleteRequestWire{ExpectedRevision: options.expected(), Kind: userRecordDeleteRequestKind, OperationID: operationID,
		Scope: options.Scope})
}

// UserRecordPath is a record's route (NodeSyncClient.userRecordPath): a kind or record ID that can't name one is
// refused before anything is sent.
func UserRecordPath(kind, recordID string) (string, error) {
	if !ValidRecordKind(kind) || !ValidRecordIdentifier(recordID) {
		return "", ErrInvalid
	}
	return userRecordsPrefix + kind + "/" + recordID, nil
}

// ReadUserRecordChanges reads a changes page forward-compatibly (NodeSyncPlatformCodec.decodeUserRecordChanges's
// checks): at most 200 records, each with a valid kind and record ID, a revision in 1…Int64.max, and a payload (at
// most 64 KiB, unpadded base64url) exactly when it isn't deleted.
func ReadUserRecordChanges(data []byte) (UserRecordChanges, error) {
	var w userRecordChangesResultWire
	record := shape{"deleted": nil, "payload": nil, "recordID": nil, "recordKind": nil, "revision": nil}
	known := shape{"generation": nil, "kind": nil, "more": nil, "records": record, "revision": nil}
	if err := readRelaxedShaped(data, known, &w); err != nil {
		return UserRecordChanges{}, err
	}
	if w.Kind != userRecordChangesResultKind || w.More == nil || w.Records == nil || w.Revision == nil {
		return UserRecordChanges{}, ErrInvalid
	}
	revision, ok := decimal(*w.Revision, true)
	if !ok || revision > MaxUserRecordRevision || len(*w.Records) > nodesyncv1.PlatformUserRecordChangesResultRecordsMaxItems {
		return UserRecordChanges{}, ErrInvalid
	}
	out := UserRecordChanges{Records: make([]UserRecord, 0, len(*w.Records)), Revision: revision, More: *w.More}
	if w.Generation != nil {
		generation, ok := decimal(*w.Generation, true)
		if !ok {
			return UserRecordChanges{}, ErrInvalid
		}
		out.Generation = &generation
	}
	for _, item := range *w.Records {
		record, err := item.read()
		if err != nil {
			return UserRecordChanges{}, err
		}
		out.Records = append(out.Records, record)
	}
	return out, nil
}

// read is one record of a changes page or a conflict: every member present and the record valid.
func (item userRecordWire) read() (UserRecord, error) {
	if item.Deleted == nil || item.RecordID == nil || item.RecordKind == nil || item.Revision == nil {
		return UserRecord{}, ErrInvalid
	}
	record := UserRecord{Kind: *item.RecordKind, RecordID: *item.RecordID, Deleted: *item.Deleted}
	var ok bool
	if record.Revision, ok = decimal(*item.Revision, false); !ok {
		return UserRecord{}, ErrInvalid
	}
	if item.Payload != nil {
		payload, err := decodeBase64URL(*item.Payload)
		if err != nil {
			return UserRecord{}, err
		}
		record.Payload = payload
	}
	if !record.valid() {
		return UserRecord{}, ErrInvalid
	}
	return record, nil
}

// UserRecordConflict is a 409 answer to a write whose expected revision wasn't the record's
// (NodeSyncUserRecordConflict): Current is the record as the Node holds it, a tombstone included, or nil when it
// holds none (its revision is 0).
type UserRecordConflict struct {
	Current *UserRecord
}

// ReadUserRecordConflict reads a conflict answer forward-compatibly (NodeSyncPlatformCodec.decodeUserRecordConflict's
// checks): a known member that is present is well formed; an answer of another kind is ErrInvalid.
func ReadUserRecordConflict(data []byte) (UserRecordConflict, error) {
	var w userRecordConflictWire
	record := shape{"deleted": nil, "payload": nil, "recordID": nil, "recordKind": nil, "revision": nil}
	if err := readRelaxedShaped(data, shape{"kind": nil, "userRecord": record}, &w); err != nil {
		return UserRecordConflict{}, err
	}
	if w.Kind != userRecordConflictKind {
		return UserRecordConflict{}, ErrInvalid
	}
	if w.UserRecord == nil {
		return UserRecordConflict{}, nil
	}
	current, err := w.UserRecord.read()
	if err != nil {
		return UserRecordConflict{}, err
	}
	return UserRecordConflict{Current: &current}, nil
}

// ReadUserRecordResult reads a write's answer forward-compatibly (NodeSyncPlatformCodec.decodeUserRecordResult's
// checks).
func ReadUserRecordResult(data []byte) (UserRecordResult, error) {
	var w userRecordResultWire
	if err := readRelaxed(data, names("deleted", "kind", "recordID", "recordKind", "revision"), &w); err != nil {
		return UserRecordResult{}, err
	}
	if w.Kind != userRecordResultKind || w.Deleted == nil || w.RecordID == nil || w.RecordKind == nil || w.Revision == nil {
		return UserRecordResult{}, ErrInvalid
	}
	revision, ok := decimal(*w.Revision, false)
	if !ok || revision > MaxUserRecordRevision || !ValidRecordKind(*w.RecordKind) || !ValidRecordIdentifier(*w.RecordID) {
		return UserRecordResult{}, ErrInvalid
	}
	return UserRecordResult{Kind: *w.RecordKind, RecordID: *w.RecordID, Revision: revision, Deleted: *w.Deleted}, nil
}

// decodeBase64URL is NodeSyncCodec.decodeBase64URL: nonempty, unpadded, canonical base64url.
func decodeBase64URL(value string) ([]byte, error) {
	if value == "" {
		return nil, ErrInvalid
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || base64.RawURLEncoding.EncodeToString(decoded) != value {
		return nil, ErrInvalid
	}
	return decoded, nil
}
