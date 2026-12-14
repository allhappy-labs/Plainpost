package clientapi

import (
	"bytes"
	"context"
	"errors"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

type userRecordRouteService struct {
	*clientAPIHTTPServiceSpy
	lastKind, lastID string
	lastWrite        UserRecordWriteRequest
	lastChanges      UserRecordChangesRequest
	err              error
}

func (s *userRecordRouteService) UserRecordChanges(_ context.Context, _ sessionauth.Principal, request UserRecordChangesRequest) (UserRecordChangesResult, error) {
	s.lastChanges = request
	return UserRecordChangesResult{Records: []UserRecord{{Kind: "mail_rule.v1", RecordID: "rule-1", Revision: 3, Payload: []byte(`{"v":1}`)}}, Revision: 3}, s.err
}
func (s *userRecordRouteService) PutUserRecord(_ context.Context, _ sessionauth.Principal, kind, id string, request UserRecordWriteRequest) (UserRecordResult, error) {
	s.lastKind, s.lastID, s.lastWrite = kind, id, request
	return UserRecordResult{Kind: kind, RecordID: id, Revision: 4}, s.err
}
func (s *userRecordRouteService) DeleteUserRecord(_ context.Context, _ sessionauth.Principal, kind, id string, request UserRecordWriteRequest) (UserRecordResult, error) {
	s.lastKind, s.lastID, s.lastWrite = kind, id, request
	return UserRecordResult{Kind: kind, RecordID: id, Revision: 5, Deleted: true}, s.err
}

func serveUserRecord(t *testing.T, service HTTPService, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	policyHTTPHandler(service).ServeHTTP(response, request)
	return response
}

func TestUserRecordRoutes(t *testing.T) {
	service := &userRecordRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}
	changes := serveUserRecord(t, service, http.MethodPost, "/v1/user-records/changes", `{"kind":"node-sync.user-record-changes-request.v1","limit":50,"since":"2"}`)
	if changes.Code != http.StatusOK || service.lastChanges.Since != 2 || service.lastChanges.Limit != 50 {
		t.Fatalf("changes = %d %s %#v", changes.Code, changes.Body.String(), service.lastChanges)
	}
	if got := changes.Body.String(); got != `{"kind":"node-sync.user-record-changes-result.v1","more":false,"records":[{"deleted":false,"payload":"eyJ2IjoxfQ","recordID":"rule-1","recordKind":"mail_rule.v1","revision":"3"}],"revision":"3"}` {
		t.Fatalf("changes body = %s", got)
	}
	put := serveUserRecord(t, service, http.MethodPut, "/v1/user-records/mail_rule.v1/rule-1", `{"kind":"node-sync.user-record-put-request.v1","operationID":"op-1","payload":"e30"}`)
	if put.Code != http.StatusOK || service.lastKind != "mail_rule.v1" || service.lastID != "rule-1" || string(service.lastWrite.Payload) != "{}" {
		t.Fatalf("put = %d %s", put.Code, put.Body.String())
	}
	del := serveUserRecord(t, service, http.MethodDelete, "/v1/user-records/template.v1/tpl-1", `{"kind":"node-sync.user-record-delete-request.v1","operationID":"op-2"}`)
	if del.Code != http.StatusOK || service.lastWrite.Payload != nil || del.Body.String() != `{"deleted":true,"kind":"node-sync.user-record-result.v1","recordID":"tpl-1","recordKind":"template.v1","revision":"5"}` {
		t.Fatalf("delete = %d %s", del.Code, del.Body.String())
	}
}

func TestUserRecordRoutesRejectMalformedPathsAndUnavailableServices(t *testing.T) {
	service := &userRecordRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}
	for _, path := range []string{"/v1/user-records/", "/v1/user-records/mail_rule.v1", "/v1/user-records/Rules/x", "/v1/user-records/mail_rule.v1/a/b"} {
		if got := serveUserRecord(t, service, http.MethodPut, path, `{"kind":"node-sync.user-record-put-request.v1","operationID":"op-1","payload":"e30"}`).Code; got != http.StatusNotFound && got != http.StatusBadRequest {
			t.Fatalf("%s = %d", path, got)
		}
	}
	plain := serveUserRecord(t, newClientAPIHTTPServiceSpy(t), http.MethodPost, "/v1/user-records/changes", `{"kind":"node-sync.user-record-changes-request.v1","limit":1,"since":"0"}`)
	if plain.Code != http.StatusServiceUnavailable {
		t.Fatalf("service without user records = %d", plain.Code)
	}
}

func TestUserRecordConflictAndStaleCursorAre409(t *testing.T) {
	for _, problem := range []NodeSyncProblem{ProblemConflict, ProblemStaleCursor} {
		service := &userRecordRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t), err: serviceProblem(problem)}
		if got := serveUserRecord(t, service, http.MethodPost, "/v1/user-records/changes", `{"kind":"node-sync.user-record-changes-request.v1","limit":1,"since":"0"}`).Code; got != http.StatusConflict {
			t.Fatalf("%s = %d", problem, got)
		}
	}
}

type recordingUserRecordStore struct {
	writes        []userrecord.Write
	writeErr      error
	memberPages   int
	tenantPages   int
	tenantRecords []userrecord.Record
	generation    uint64
}

func (s *recordingUserRecordStore) ApplyUserRecordWrite(_ context.Context, _ identity.AccountID, write userrecord.Write) (userrecord.Record, error) {
	s.writes = append(s.writes, write)
	if s.writeErr != nil {
		return userrecord.Record{}, s.writeErr
	}
	return userrecord.Record{Kind: write.Kind, RecordID: write.RecordID, Revision: uint64(len(s.writes)), Deleted: write.Deleting()}, nil
}
func (s *recordingUserRecordStore) UserRecordChanges(context.Context, identity.AccountID, uint64, int) (userrecord.Page, error) {
	s.memberPages++
	return userrecord.Page{Generation: s.generation}, nil
}
func (s *recordingUserRecordStore) TenantRecordChanges(context.Context, uint64, int) (userrecord.Page, error) {
	s.tenantPages++
	return userrecord.Page{Records: s.tenantRecords, Revision: 9}, nil
}

func userRecordTestService(store userRecordStore) (*Service, sessionauth.Principal) {
	principal := clientAPIHTTPPrincipalForPolicy()
	authority := currentAuthorityLoaderStub{state: accounttrust.Head{Checkpoint: trust.TrustCheckpoint{Epoch: principal.TrustEpoch, Revision: 1}, CommitWire: []byte("verified")}}
	return &Service{userRecords: store, currentAuthority: authority}, principal
}

// Issue #84: the restore generation goes only to a client that names user_record_generation.v1, so an older app's
// strict decoder never meets the member; it goes on the wire as a decimal.
func TestUserRecordChangesCarryTheGenerationOnlyToAClientThatReadsIt(t *testing.T) {
	store := &recordingUserRecordStore{generation: 1763800000000}
	service, principal := userRecordTestService(store)
	reads := WithHandshake(context.Background(), Admitted{Client: handshake.Client{Platform: "macos", Version: "1", Level: handshake.Level,
		Features: []string{handshake.UserRecordGeneration}}})
	older := WithHandshake(context.Background(), Admitted{Client: handshake.Client{Platform: "ios", Version: "1", Level: handshake.Level}})
	for _, c := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"reads it", reads, `{"generation":"1763800000000","kind":"node-sync.user-record-changes-result.v1","more":false,"records":[],"revision":"0"}`},
		{"older client", older, `{"kind":"node-sync.user-record-changes-result.v1","more":false,"records":[],"revision":"0"}`},
		{"no handshake", context.Background(), `{"kind":"node-sync.user-record-changes-result.v1","more":false,"records":[],"revision":"0"}`},
	} {
		result, err := service.UserRecordChanges(c.ctx, principal, UserRecordChangesRequest{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := EncodeUserRecordChangesResultV1(result)
		if err != nil || string(raw) != c.want {
			t.Fatalf("%s: %s, %v; want %s", c.name, raw, err, c.want)
		}
		decoded, err := DecodeUserRecordChangesResultV1(raw)
		if err != nil || (decoded.Generation == nil) != (result.Generation == nil) {
			t.Fatalf("%s: decoded %+v, %v", c.name, decoded, err)
		}
	}
}

func TestDeviceCannotWriteNodeAuthoredKinds(t *testing.T) {
	store := &recordingUserRecordStore{}
	service, principal := userRecordTestService(store)
	ctx := context.Background()
	put := UserRecordWriteRequest{OperationID: "op-1", Payload: []byte(`{"state":"applied"}`)}

	if _, err := service.PutUserRecord(ctx, principal, userrecord.KindMailRuleStatus, "rule-1", put); ProblemCategory(err) != ProblemInvalidRequest {
		t.Fatalf("device put of the status kind = %v; want invalid request", err)
	}
	if _, err := service.DeleteUserRecord(ctx, principal, userrecord.KindMailRuleStatus, "rule-1", UserRecordWriteRequest{OperationID: "op-2"}); ProblemCategory(err) != ProblemInvalidRequest {
		t.Fatalf("device delete of the status kind = %v; want invalid request", err)
	}
	if len(store.writes) != 0 {
		t.Fatalf("refused writes reached the repository: %#v", store.writes)
	}

	for index, kind := range []string{userrecord.KindMailRule, userrecord.KindTemplate} {
		put.OperationID = "op-ok-" + string(rune('a'+index))
		if result, err := service.PutUserRecord(ctx, principal, kind, "record-1", put); err != nil || result.Kind != kind {
			t.Fatalf("device put of %s = %#v, %v", kind, result, err)
		}
	}
	if len(store.writes) != 2 {
		t.Fatalf("accepted writes = %d; want 2", len(store.writes))
	}
}

func TestDeviceCannotWriteReminderReturn(t *testing.T) {
	store := &recordingUserRecordStore{}
	service, principal := userRecordTestService(store)
	put := UserRecordWriteRequest{OperationID: "op-1", Payload: []byte(`{"kind":"reminder_return.v1"}`)}
	if _, err := service.PutUserRecord(context.Background(), principal, userrecord.KindReminderReturn, "job-1", put); ProblemCategory(err) != ProblemInvalidRequest {
		t.Fatalf("device put = %v; want invalid request", err)
	}
	if len(store.writes) != 0 {
		t.Fatalf("refused write reached the repository: %#v", store.writes)
	}
}

func TestDeviceCanWriteReminderSeen(t *testing.T) {
	store := &recordingUserRecordStore{}
	service, principal := userRecordTestService(store)
	put := UserRecordWriteRequest{OperationID: "op-1", Payload: []byte(`{"kind":"reminder_seen.v1","jobID":"job-1","seenAt":"2026-10-31T10:00:00Z"}`)}
	if _, err := service.PutUserRecord(context.Background(), principal, userrecord.KindReminderSeen, "job-1", put); err != nil {
		t.Fatal(err)
	}
	if len(store.writes) != 1 {
		t.Fatalf("writes = %#v", store.writes)
	}
}

// The scope picks the store's sequence; the scope and the expected revision reach the store as sent.
func TestUserRecordScopeAndExpectedRevisionReachTheStore(t *testing.T) {
	store := &recordingUserRecordStore{tenantRecords: []userrecord.Record{{Kind: userrecord.KindTemplate, RecordID: "team", Revision: 9, Payload: []byte(`{}`)}}}
	service, principal := userRecordTestService(store)
	ctx := context.Background()
	tenant, err := service.UserRecordChanges(ctx, principal, UserRecordChangesRequest{Limit: 10, Scope: userrecord.ScopeTenant})
	if err != nil || store.tenantPages != 1 || store.memberPages != 0 || len(tenant.Records) != 1 || tenant.Revision != 9 {
		t.Fatalf("tenant changes = %+v, %v", tenant, err)
	}
	for _, scope := range []string{"", userrecord.ScopeMember} {
		if _, err := service.UserRecordChanges(ctx, principal, UserRecordChangesRequest{Limit: 10, Scope: scope}); err != nil {
			t.Fatal(err)
		}
	}
	if store.memberPages != 2 {
		t.Fatalf("member pages = %d", store.memberPages)
	}
	if _, err := service.UserRecordChanges(ctx, principal, UserRecordChangesRequest{Limit: 10, Scope: "team"}); ProblemCategory(err) != ProblemInvalidRequest {
		t.Fatalf("unknown scope = %v", err)
	}
	seven := uint64(7)
	if _, err := service.PutUserRecord(ctx, principal, userrecord.KindTemplate, "team", UserRecordWriteRequest{OperationID: "op-1", Payload: []byte(`{}`),
		Scope: userrecord.ScopeTenant, ExpectedRevision: &seven}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.DeleteUserRecord(ctx, principal, userrecord.KindTemplate, "team", UserRecordWriteRequest{OperationID: "op-2", ExpectedRevision: &seven}); err != nil {
		t.Fatal(err)
	}
	if len(store.writes) != 2 || !store.writes[0].Tenant() || *store.writes[0].ExpectedRevision != 7 || store.writes[1].Tenant() || *store.writes[1].ExpectedRevision != 7 ||
		!store.writes[1].Deleting() {
		t.Fatalf("writes = %+v", store.writes)
	}
}

// A stale write answers 409 with the record the Node holds, in the user-record-conflict body, not a problem.
func TestAStaleUserRecordWriteIs409WithTheStoredRecord(t *testing.T) {
	stored := &userrecord.Record{Kind: userrecord.KindTemplate, RecordID: "t", Revision: 8, Payload: []byte(`{"v":2}`)}
	for name, c := range map[string]struct {
		current *userrecord.Record
		want    string
	}{
		"stored": {stored, `{"kind":"node-sync.user-record-conflict.v1","userRecord":{"deleted":false,"payload":"eyJ2IjoyfQ","recordID":"t","recordKind":"template.v1","revision":"8"}}`},
		"none":   {nil, `{"kind":"node-sync.user-record-conflict.v1"}`},
	} {
		store := &recordingUserRecordStore{writeErr: &userrecord.RevisionConflict{Current: c.current}}
		service, principal := userRecordTestService(store)
		_, err := service.PutUserRecord(context.Background(), principal, userrecord.KindTemplate, "t", UserRecordWriteRequest{OperationID: "op-1", Payload: []byte(`{}`)})
		var conflict *UserRecordConflictError
		if !errors.As(err, &conflict) || ProblemCategory(err) != ProblemConflict {
			t.Fatalf("%s: %v", name, err)
		}
		route := &userRecordRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t), err: err}
		response := serveUserRecord(t, route, http.MethodPut, "/v1/user-records/template.v1/t",
			`{"expectedRevision":"7","kind":"node-sync.user-record-put-request.v1","operationID":"op-1","payload":"e30","scope":"tenant"}`)
		if response.Code != http.StatusConflict || response.Body.String() != c.want || response.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%s: %d %s", name, response.Code, response.Body.String())
		}
		if route.lastWrite.Scope != userrecord.ScopeTenant || route.lastWrite.ExpectedRevision == nil || *route.lastWrite.ExpectedRevision != 7 {
			t.Fatalf("%s: the route read %+v", name, route.lastWrite)
		}
	}
	// A reused operation ID stays the conflict problem today's devices drop the change on.
	store := &recordingUserRecordStore{writeErr: userrecord.ErrConflict}
	service, principal := userRecordTestService(store)
	_, err := service.PutUserRecord(context.Background(), principal, userrecord.KindTemplate, "t", UserRecordWriteRequest{OperationID: "op-1", Payload: []byte(`{}`)})
	var conflict *UserRecordConflictError
	if errors.As(err, &conflict) || ProblemCategory(err) != ProblemConflict {
		t.Fatalf("reused operation ID = %v", err)
	}
}

// A write carries the device's person to the store (a departure finds the
// records by it); a departed writer is unauthorized.
func TestUserRecordWriteCarriesThePersonAndADepartedWriterIsUnauthorized(t *testing.T) {
	store := &recordingUserRecordStore{}
	service, principal := userRecordTestService(store)
	ctx := context.Background()
	principal.PersonID = [16]byte{0x5a, 15: 0x01}
	if _, err := service.PutUserRecord(ctx, principal, userrecord.KindTemplate, "mine", UserRecordWriteRequest{OperationID: "op-1", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if len(store.writes) != 1 || store.writes[0].Person != "5a000000-0000-0000-0000-000000000001" {
		t.Fatalf("writes = %+v", store.writes)
	}
	principal.PersonID = [16]byte{}
	if _, err := service.PutUserRecord(ctx, principal, userrecord.KindTemplate, "mine", UserRecordWriteRequest{OperationID: "op-2", Payload: []byte(`{}`)}); err != nil || store.writes[1].Person != "" {
		t.Fatalf("no person = %+v, %v", store.writes, err)
	}
	store.writeErr = userrecord.ErrDeparted
	if _, err := service.PutUserRecord(ctx, principal, userrecord.KindTemplate, "mine", UserRecordWriteRequest{OperationID: "op-3", Payload: []byte(`{}`)}); ProblemCategory(err) != ProblemUnauthorized {
		t.Fatalf("departed writer = %v", err)
	}
}
