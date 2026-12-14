package clientapi

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	userRecordChangesRequestKind = "node-sync.user-record-changes-request.v1"
	userRecordChangesResultKind  = "node-sync.user-record-changes-result.v1"
	userRecordPutRequestKind     = "node-sync.user-record-put-request.v1"
	userRecordDeleteRequestKind  = "node-sync.user-record-delete-request.v1"
	userRecordResultKind         = "node-sync.user-record-result.v1"
	userRecordConflictKind       = "node-sync.user-record-conflict.v1"
	userRecordsPrefix            = "/v1/user-records/"
)

type UserRecord struct {
	Kind     string
	RecordID string
	Revision uint64
	Payload  []byte
	Deleted  bool
}

// UserRecordsCASCapability: a user-record put or delete may name
// expectedRevision (a stale one answers 409 user-record-conflict) and scope,
// and a changes request scope. A Node without it refuses those members.
const UserRecordsCASCapability = "user_records_cas.v1"

// UserRecordChangesRequest pages one scope's records: Scope "" (omitted on
// the wire) or "member" is the account's, "tenant" the tenant's.
type UserRecordChangesRequest struct {
	Since uint64
	Limit uint16
	Scope string
}
type UserRecordChangesResult struct {
	Records  []UserRecord
	Revision uint64
	More     bool
	// Generation is the Node's restore generation as the page was read, sent only to a client that names
	// user_record_generation.v1 (issue #84); nil leaves it off the wire.
	Generation *uint64
}

// UserRecordWriteRequest is a put or delete. Scope is as the changes
// request's; ExpectedRevision (nil when omitted) is the compare-and-set base.
// The wire keeps an explicit "member" scope as sent.
type UserRecordWriteRequest struct {
	OperationID      string
	Payload          []byte // nil for a delete
	Scope            string
	ExpectedRevision *uint64
}

// UserRecordConflict is the 409 body of a write whose expected revision is
// not the record's: Current is the stored record, nil when there is none.
type UserRecordConflict struct {
	Current *UserRecord
}

// UserRecordConflictError is the service's answer to such a write. It reads
// as a conflict problem to anything that only knows problems; the HTTP route
// writes its UserRecordConflict body instead.
type UserRecordConflictError struct {
	Conflict UserRecordConflict
}

func (e *UserRecordConflictError) Error() string { return "user record revision conflict" }

func (e *UserRecordConflictError) Unwrap() error { return serviceProblem(ProblemConflict) }

type UserRecordResult struct {
	Kind     string
	RecordID string
	Revision uint64
	Deleted  bool
}

// UserRecordService is optional on HTTPService; without it every
// /v1/user-records/ route answers unavailable.
type UserRecordService interface {
	UserRecordChanges(context.Context, sessionauth.Principal, UserRecordChangesRequest) (UserRecordChangesResult, error)
	PutUserRecord(ctx context.Context, principal sessionauth.Principal, kind, recordID string, request UserRecordWriteRequest) (UserRecordResult, error)
	DeleteUserRecord(ctx context.Context, principal sessionauth.Principal, kind, recordID string, request UserRecordWriteRequest) (UserRecordResult, error)
}

type userRecordStore interface {
	ApplyUserRecordWrite(context.Context, identity.AccountID, userrecord.Write) (userrecord.Record, error)
	UserRecordChanges(context.Context, identity.AccountID, uint64, int) (userrecord.Page, error)
	TenantRecordChanges(context.Context, uint64, int) (userrecord.Page, error)
}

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
	Generation *string          `json:"generation,omitempty"`
	Kind       string           `json:"kind"`
	More       bool             `json:"more"`
	Records    []userRecordWire `json:"records"`
	Revision   string           `json:"revision"`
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

func DecodeUserRecordChangesRequestV1(raw []byte) (UserRecordChangesRequest, error) {
	var w userRecordChangesRequestWire
	if err := decodePlatformFamily(raw, userRecordChangesRequestKind, &w); err != nil || !validDecimal(w.Since, true) || w.Limit < 1 || w.Limit > userrecord.MaxPageSize ||
		!userrecord.ValidScope(w.Scope) {
		return UserRecordChangesRequest{}, invalid("user record changes request")
	}
	since, _ := strconv.ParseUint(w.Since, 10, 64)
	return UserRecordChangesRequest{Since: since, Limit: w.Limit, Scope: w.Scope}, nil
}

func EncodeUserRecordChangesRequestV1(v UserRecordChangesRequest) ([]byte, error) {
	if v.Limit < 1 || v.Limit > userrecord.MaxPageSize || !userrecord.ValidScope(v.Scope) {
		return nil, invalid("user record changes request")
	}
	return encodePlatformFamily(userRecordChangesRequestKind, userRecordChangesRequestWire{Kind: userRecordChangesRequestKind, Limit: v.Limit, Scope: v.Scope, Since: strconv.FormatUint(v.Since, 10)})
}

// decodeExpectedRevision reads an optional expectedRevision: absent is nil,
// present a canonical decimal within BIGINT.
func decodeExpectedRevision(value *string) (*uint64, bool) {
	if value == nil {
		return nil, true
	}
	if !validDecimal(*value, true) {
		return nil, false
	}
	parsed, _ := strconv.ParseUint(*value, 10, 64)
	if parsed > userrecord.MaxRevision {
		return nil, false
	}
	return &parsed, true
}

func encodeExpectedRevision(value *uint64) *string {
	if value == nil {
		return nil
	}
	encoded := strconv.FormatUint(*value, 10)
	return &encoded
}

func (v UserRecordWriteRequest) validOptions() bool {
	return userrecord.ValidScope(v.Scope) && (v.ExpectedRevision == nil || *v.ExpectedRevision <= userrecord.MaxRevision)
}

func (r UserRecord) validate() error {
	if !userrecord.ValidKind(r.Kind) || !userrecord.ValidRecordID(r.RecordID) || r.Revision == 0 || r.Deleted == (r.Payload != nil) || len(r.Payload) > userrecord.MaxPayloadBytes {
		return invalid("user record")
	}
	return nil
}

func DecodeUserRecordChangesResultV1(raw []byte) (UserRecordChangesResult, error) {
	var w userRecordChangesResultWire
	if err := decodePlatformFamily(raw, userRecordChangesResultKind, &w); err != nil || !validDecimal(w.Revision, true) {
		return UserRecordChangesResult{}, invalid("user record changes result")
	}
	result := UserRecordChangesResult{Records: make([]UserRecord, 0, len(w.Records)), More: w.More}
	result.Revision, _ = strconv.ParseUint(w.Revision, 10, 64)
	if w.Generation != nil {
		if !validDecimal(*w.Generation, true) {
			return UserRecordChangesResult{}, invalid("user record changes generation")
		}
		generation, _ := strconv.ParseUint(*w.Generation, 10, 64)
		result.Generation = &generation
	}
	for _, item := range w.Records {
		revision, err := strconv.ParseUint(item.Revision, 10, 64)
		if err != nil {
			return UserRecordChangesResult{}, invalid("user record revision")
		}
		record := UserRecord{Kind: item.RecordKind, RecordID: item.RecordID, Revision: revision, Deleted: item.Deleted}
		if item.Payload != nil {
			if record.Payload, err = decodeBase64URL(*item.Payload); err != nil {
				return UserRecordChangesResult{}, err
			}
		}
		if err := record.validate(); err != nil {
			return UserRecordChangesResult{}, err
		}
		result.Records = append(result.Records, record)
	}
	return result, nil
}

func EncodeUserRecordChangesResultV1(v UserRecordChangesResult) ([]byte, error) {
	w := userRecordChangesResultWire{Kind: userRecordChangesResultKind, More: v.More, Records: make([]userRecordWire, 0, len(v.Records)), Revision: strconv.FormatUint(v.Revision, 10)}
	if v.Generation != nil {
		generation := strconv.FormatUint(*v.Generation, 10)
		w.Generation = &generation
	}
	for _, record := range v.Records {
		if err := record.validate(); err != nil {
			return nil, err
		}
		item := userRecordWire{Deleted: record.Deleted, RecordID: record.RecordID, RecordKind: record.Kind, Revision: strconv.FormatUint(record.Revision, 10)}
		if record.Payload != nil {
			encoded := base64.RawURLEncoding.EncodeToString(record.Payload)
			item.Payload = &encoded
		}
		w.Records = append(w.Records, item)
	}
	return encodePlatformFamily(userRecordChangesResultKind, w)
}

func DecodeUserRecordPutRequestV1(raw []byte) (UserRecordWriteRequest, error) {
	var w userRecordPutRequestWire
	if err := decodePlatformFamily(raw, userRecordPutRequestKind, &w); err != nil || !userrecord.ValidScope(w.Scope) {
		return UserRecordWriteRequest{}, invalid("user record put request")
	}
	expected, ok := decodeExpectedRevision(w.ExpectedRevision)
	if !ok {
		return UserRecordWriteRequest{}, invalid("user record expected revision")
	}
	payload, err := decodeBase64URL(w.Payload)
	if err != nil || len(payload) > userrecord.MaxPayloadBytes {
		return UserRecordWriteRequest{}, invalid("user record payload")
	}
	return UserRecordWriteRequest{OperationID: w.OperationID, Payload: payload, Scope: w.Scope, ExpectedRevision: expected}, nil
}

func EncodeUserRecordPutRequestV1(v UserRecordWriteRequest) ([]byte, error) {
	if v.Payload == nil || !v.validOptions() {
		return nil, invalid("user record put request")
	}
	return encodePlatformFamily(userRecordPutRequestKind, userRecordPutRequestWire{ExpectedRevision: encodeExpectedRevision(v.ExpectedRevision), Kind: userRecordPutRequestKind,
		OperationID: v.OperationID, Payload: base64.RawURLEncoding.EncodeToString(v.Payload), Scope: v.Scope})
}

func DecodeUserRecordDeleteRequestV1(raw []byte) (UserRecordWriteRequest, error) {
	var w userRecordDeleteRequestWire
	if err := decodePlatformFamily(raw, userRecordDeleteRequestKind, &w); err != nil || !userrecord.ValidScope(w.Scope) {
		return UserRecordWriteRequest{}, invalid("user record delete request")
	}
	expected, ok := decodeExpectedRevision(w.ExpectedRevision)
	if !ok {
		return UserRecordWriteRequest{}, invalid("user record expected revision")
	}
	return UserRecordWriteRequest{OperationID: w.OperationID, Scope: w.Scope, ExpectedRevision: expected}, nil
}

func EncodeUserRecordDeleteRequestV1(v UserRecordWriteRequest) ([]byte, error) {
	if v.Payload != nil || !v.validOptions() {
		return nil, invalid("user record delete request")
	}
	return encodePlatformFamily(userRecordDeleteRequestKind, userRecordDeleteRequestWire{ExpectedRevision: encodeExpectedRevision(v.ExpectedRevision), Kind: userRecordDeleteRequestKind,
		OperationID: v.OperationID, Scope: v.Scope})
}

func DecodeUserRecordConflictV1(raw []byte) (UserRecordConflict, error) {
	var w userRecordConflictWire
	if err := decodePlatformFamily(raw, userRecordConflictKind, &w); err != nil {
		return UserRecordConflict{}, invalid("user record conflict")
	}
	if w.UserRecord == nil {
		return UserRecordConflict{}, nil
	}
	item := *w.UserRecord
	revision, err := strconv.ParseUint(item.Revision, 10, 64)
	if err != nil {
		return UserRecordConflict{}, invalid("user record revision")
	}
	record := UserRecord{Kind: item.RecordKind, RecordID: item.RecordID, Revision: revision, Deleted: item.Deleted}
	if item.Payload != nil {
		if record.Payload, err = decodeBase64URL(*item.Payload); err != nil {
			return UserRecordConflict{}, err
		}
	}
	if err := record.validate(); err != nil {
		return UserRecordConflict{}, err
	}
	return UserRecordConflict{Current: &record}, nil
}

func EncodeUserRecordConflictV1(v UserRecordConflict) ([]byte, error) {
	w := userRecordConflictWire{Kind: userRecordConflictKind}
	if v.Current != nil {
		if err := v.Current.validate(); err != nil {
			return nil, err
		}
		item := userRecordWire{Deleted: v.Current.Deleted, RecordID: v.Current.RecordID, RecordKind: v.Current.Kind, Revision: strconv.FormatUint(v.Current.Revision, 10)}
		if v.Current.Payload != nil {
			encoded := base64.RawURLEncoding.EncodeToString(v.Current.Payload)
			item.Payload = &encoded
		}
		w.UserRecord = &item
	}
	return encodePlatformFamily(userRecordConflictKind, w)
}

func DecodeUserRecordResultV1(raw []byte) (UserRecordResult, error) {
	var w userRecordResultWire
	if err := decodePlatformFamily(raw, userRecordResultKind, &w); err != nil || !validDecimal(w.Revision, false) {
		return UserRecordResult{}, invalid("user record result")
	}
	revision, _ := strconv.ParseUint(w.Revision, 10, 64)
	return UserRecordResult{Kind: w.RecordKind, RecordID: w.RecordID, Revision: revision, Deleted: w.Deleted}, nil
}

func EncodeUserRecordResultV1(v UserRecordResult) ([]byte, error) {
	if v.Revision == 0 {
		return nil, invalid("user record result")
	}
	return encodePlatformFamily(userRecordResultKind, userRecordResultWire{Deleted: v.Deleted, Kind: userRecordResultKind, RecordID: v.RecordID, RecordKind: v.Kind, Revision: strconv.FormatUint(v.Revision, 10)})
}

func (service *Service) UserRecordChanges(ctx context.Context, principal sessionauth.Principal, request UserRecordChangesRequest) (UserRecordChangesResult, error) {
	if err := service.requireUserRecords(ctx, principal); err != nil {
		return UserRecordChangesResult{}, err
	}
	if !userrecord.ValidScope(request.Scope) {
		return UserRecordChangesResult{}, serviceProblem(ProblemInvalidRequest)
	}
	var page userrecord.Page
	var err error
	if userrecord.Tenant(request.Scope) {
		page, err = service.userRecords.TenantRecordChanges(ctx, request.Since, int(request.Limit))
	} else {
		page, err = service.userRecords.UserRecordChanges(ctx, principal.AccountID, request.Since, int(request.Limit))
	}
	if err != nil {
		return UserRecordChangesResult{}, mapUserRecordError(err)
	}
	result := UserRecordChangesResult{Records: make([]UserRecord, 0, len(page.Records)), Revision: page.Revision, More: page.More}
	if admitted, ok := HandshakeFrom(ctx); ok && admitted.Client.Has(handshake.UserRecordGeneration) {
		// The restore generation the page was read under (issue #84): the client compares it with the one it kept
		// beside its cursor, and starts over once the Node was restored since.
		generation := page.Generation
		result.Generation = &generation
	}
	for _, record := range page.Records {
		result.Records = append(result.Records, UserRecord{Kind: record.Kind, RecordID: record.RecordID, Revision: record.Revision, Payload: record.Payload, Deleted: record.Deleted})
	}
	return result, nil
}

func (service *Service) PutUserRecord(ctx context.Context, principal sessionauth.Principal, kind, recordID string, request UserRecordWriteRequest) (UserRecordResult, error) {
	if request.Payload == nil {
		return UserRecordResult{}, serviceProblem(ProblemInvalidRequest)
	}
	return service.writeUserRecord(ctx, principal, kind, recordID, request)
}

func (service *Service) DeleteUserRecord(ctx context.Context, principal sessionauth.Principal, kind, recordID string, request UserRecordWriteRequest) (UserRecordResult, error) {
	request.Payload = nil
	return service.writeUserRecord(ctx, principal, kind, recordID, request)
}

func (service *Service) writeUserRecord(ctx context.Context, principal sessionauth.Principal, kind, recordID string, request UserRecordWriteRequest) (UserRecordResult, error) {
	if err := service.requireUserRecords(ctx, principal); err != nil {
		return UserRecordResult{}, err
	}
	// Node-authored kinds (rule status results) are never writable by a device
	// session, whatever its payload; the Node writes them through the repository.
	if userrecord.NodeAuthored(kind) {
		return UserRecordResult{}, serviceProblem(ProblemInvalidRequest)
	}
	// Tenant-scope records are read and written by every current-epoch
	// device of the tenant: a Node tenant holds one account today, so its
	// person is the tenant's admin. Team-foundations' scope check narrows the
	// writers here once a tenant has members and roles.
	record, err := service.userRecords.ApplyUserRecordWrite(ctx, principal.AccountID, userrecord.Write{OperationID: request.OperationID, Kind: kind, RecordID: recordID,
		Payload: request.Payload, Device: principal.ClientID, Person: recordPerson(principal), Scope: request.Scope, ExpectedRevision: request.ExpectedRevision})
	var stale *userrecord.RevisionConflict
	if errors.As(err, &stale) {
		conflict := UserRecordConflict{}
		if stale.Current != nil {
			conflict.Current = &UserRecord{Kind: stale.Current.Kind, RecordID: stale.Current.RecordID, Revision: stale.Current.Revision, Payload: stale.Current.Payload, Deleted: stale.Current.Deleted}
		}
		return UserRecordResult{}, &UserRecordConflictError{Conflict: conflict}
	}
	if err != nil {
		return UserRecordResult{}, mapUserRecordError(err)
	}
	return UserRecordResult{Kind: record.Kind, RecordID: record.RecordID, Revision: record.Revision, Deleted: record.Deleted}, nil
}

// requireUserRecords admits only the current trust epoch, exactly like
// notification policy: a removed device's still-valid session cannot write.
func (service *Service) requireUserRecords(ctx context.Context, principal sessionauth.Principal) error {
	if err := validatePrincipal(principal); err != nil {
		return err
	}
	if service == nil || service.userRecords == nil || service.currentAuthority == nil {
		return serviceProblem(ProblemUnavailable)
	}
	return service.requireCurrentPolicyAuthority(ctx, principal)
}

// recordPerson is the principal ID of the request's person, or empty for a
// device without a trust v2 person.
func recordPerson(principal sessionauth.Principal) string {
	if principal.PersonID == ([16]byte{}) {
		return ""
	}
	return convobject.Person(principal.PersonID)
}

func mapUserRecordError(err error) error {
	switch {
	case errors.Is(err, userrecord.ErrDeparted):
		return serviceProblem(ProblemUnauthorized)
	case errors.Is(err, userrecord.ErrInvalid):
		return serviceProblem(ProblemInvalidRequest)
	case errors.Is(err, userrecord.ErrConflict):
		return serviceProblem(ProblemConflict)
	case errors.Is(err, userrecord.ErrStaleCursor):
		return serviceProblem(ProblemStaleCursor)
	default:
		return serviceProblem(ProblemUnavailable)
	}
}

// serveUserRecordsHTTP owns /v1/user-records/: "changes" (POST), or
// "<kind>/<recordID>" (PUT, DELETE). Anything else under the prefix is 404.
func serveUserRecordsHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal) {
	rest := strings.TrimPrefix(request.URL.Path, userRecordsPrefix)
	if rest == "changes" {
		if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
			return
		}
		service, ok := dependencies.Service.(UserRecordService)
		if !ok {
			writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
			return
		}
		raw, ok := readHTTPJSON(writer, request)
		if !ok {
			return
		}
		value, err := DecodeUserRecordChangesRequestV1(raw)
		if err != nil {
			writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
			return
		}
		result, err := service.UserRecordChanges(request.Context(), principal, value)
		writeHTTPJSONResult(writer, result, err, EncodeUserRecordChangesResultV1)
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || !userrecord.ValidKind(parts[0]) || !userrecord.ValidRecordID(parts[1]) {
		writeHTTPProblem(writer, http.StatusNotFound, ProblemInvalidRequest)
		return
	}
	if request.Method != http.MethodPut && request.Method != http.MethodDelete {
		requireHTTPMethod(writer, request, http.MethodPut)
		return
	}
	if !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	service, ok := dependencies.Service.(UserRecordService)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	raw, ok := readHTTPJSON(writer, request)
	if !ok {
		return
	}
	var result UserRecordResult
	var err error
	if request.Method == http.MethodPut {
		value, decodeErr := DecodeUserRecordPutRequestV1(raw)
		if decodeErr != nil {
			writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
			return
		}
		result, err = service.PutUserRecord(request.Context(), principal, parts[0], parts[1], value)
	} else {
		value, decodeErr := DecodeUserRecordDeleteRequestV1(raw)
		if decodeErr != nil {
			writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
			return
		}
		result, err = service.DeleteUserRecord(request.Context(), principal, parts[0], parts[1], value)
	}
	var stale *UserRecordConflictError
	if errors.As(err, &stale) {
		raw, encodeErr := EncodeUserRecordConflictV1(stale.Conflict)
		if encodeErr != nil {
			writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusConflict)
		_, _ = writer.Write(raw)
		return
	}
	writeHTTPJSONResult(writer, result, err, EncodeUserRecordResultV1)
}

var _ UserRecordService = (*Service)(nil)
