package clientapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

const conversationTestKey = "cv1_1111111111111111111111111111111111111111"

var conversationTestPerson = [16]byte{0x41, 1, 2, 3}

// conversationTestOperations numbers the test writes' operation IDs.
var conversationTestOperations int

type recordingConversationStore struct {
	writes     []convobject.Write
	principals []string
	err        error
}

func (s *recordingConversationStore) ApplyConversationObjectWrite(_ context.Context, _ identity.AccountID, write convobject.Write) (convobjects.WriteResult, error) {
	s.writes = append(s.writes, write)
	if s.err != nil {
		return convobjects.WriteResult{}, s.err
	}
	return convobjects.WriteResult{ObjectID: write.Object.ObjectID, Revision: uint64(len(s.writes)), CreatedAt: write.At, UpdatedAt: write.At}, nil
}

func (s *recordingConversationStore) ConversationObjectChanges(_ context.Context, _ identity.AccountID, principal string, request convobjects.ChangesRequest) (convobjects.ChangesResult, error) {
	s.principals = append(s.principals, principal)
	if s.err != nil {
		return convobjects.ChangesResult{}, s.err
	}
	return convobjects.ChangesResult{Objects: []convobjects.Object{}, Revision: request.Since}, nil
}

func conversationTestService(store convobject.Store) (*Service, sessionauth.Principal) {
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.PersonID = conversationTestPerson
	principal.Role = "member"
	authority := currentAuthorityLoaderStub{state: accounttrust.Head{Checkpoint: trust.TrustCheckpoint{Epoch: principal.TrustEpoch, Revision: 1}, CommitWire: []byte("verified")}}
	now := time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)
	return &Service{conversationObjects: store, currentAuthority: authority, now: func() time.Time { return now }}, principal
}

func conversationTestWrite(kind, owner string, visibility convobjects.Visibility, payload string) convobjects.Write {
	scope := identity.EncodeLogicalMailboxID(clientMailboxBytes(7))
	return convobjects.Write{ObjectID: convobjects.SingleObjectID(scope, kind, owner, conversationTestKey), Scope: scope, ConversationKey: conversationTestKey,
		Keys: []string{conversationTestKey}, ObjectKind: kind, Owner: owner, Visibility: visibility, BaseRevision: "0", Actor: json.RawMessage(`{}`), Payload: []byte(payload)}
}

func clientMailboxBytes(seed byte) identity.LogicalMailboxID {
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{seed}, 32))
	return logical
}

func serveConversationObjects(t *testing.T, service HTTPService, principal sessionauth.Principal, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(sessionauth.WithPrincipalForTesting(request.Context(), principal))
	response := httptest.NewRecorder()
	newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady}).ServeHTTP(response, request)
	return response
}

func writeRequestBody(t *testing.T, write convobjects.Write) []byte {
	t.Helper()
	conversationTestOperations++
	raw, err := convobjects.WriteRequest{OperationID: fmt.Sprintf("op-%d", conversationTestOperations), Write: write}.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestConversationObjectWriteAndChangesReachTheStoreAsThePerson(t *testing.T) {
	store := &recordingConversationStore{}
	service, principal := conversationTestService(store)
	person := convobject.Person(conversationTestPerson)
	write := serveConversationObjects(t, service, principal, http.MethodPost, "/v1/conversation-objects/write", writeRequestBody(t, conversationTestWrite("pin", person, convobjects.VisibilityOwner, `{}`)))
	if write.Code != http.StatusOK || len(store.writes) != 1 || store.writes[0].Writer != person || store.writes[0].Device != principal.ClientID || !strings.HasPrefix(store.writes[0].OperationID, "op-") {
		t.Fatalf("write = %d %s, store %+v", write.Code, write.Body.String(), store.writes)
	}
	result, err := convobjects.DecodeWriteResult(write.Body.Bytes())
	if err != nil || result.Revision != 1 || result.CreatedAt != time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC) {
		t.Fatalf("write result = %+v, %v", result, err)
	}
	changes, _ := convobjects.ChangesRequest{Scope: identity.EncodeLogicalMailboxID(clientMailboxBytes(7)), Since: 4, Limit: 10}.MarshalJSON()
	page := serveConversationObjects(t, service, principal, http.MethodPost, "/v1/conversation-objects/changes", changes)
	if page.Code != http.StatusOK || len(store.principals) != 1 || store.principals[0] != person {
		t.Fatalf("changes = %d %s, principals %v", page.Code, page.Body.String(), store.principals)
	}
	if decoded, err := convobjects.DecodeChangesResult(page.Body.Bytes()); err != nil || decoded.Revision != 4 {
		t.Fatalf("changes result = %+v, %v", decoded, err)
	}
}

// A person writes objects they own, or scope-visible ones the team owns; never another person's,
// and never an owner-only object of the team.
func TestConversationObjectOwnerRule(t *testing.T) {
	person := convobject.Person(conversationTestPerson)
	for _, test := range []struct {
		name  string
		write convobjects.Write
		want  int
	}{
		{"own pin", conversationTestWrite("pin", person, convobjects.VisibilityOwner, `{}`), http.StatusOK},
		{"team status", conversationTestWrite("status", "", convobjects.VisibilityScope, `{"state":"done","reopenOnReply":true}`), http.StatusOK},
		{"another person's pin", conversationTestWrite("pin", "41000000-0000-0000-0000-00000000beef", convobjects.VisibilityOwner, `{}`), http.StatusForbidden},
		{"another person's comment", conversationTestWrite("read", "41000000-0000-0000-0000-00000000beef", convobjects.VisibilityScope, `{"readThrough":"2026-11-20T09:00:00Z","unread":false}`), http.StatusForbidden},
		{"team-owned owner-only kind", conversationTestWrite("pin", "", convobjects.VisibilityOwner, `{}`), http.StatusForbidden},
	} {
		store := &recordingConversationStore{}
		service, principal := conversationTestService(store)
		if test.write.Owner == "" {
			team := convobject.Team(principal.AccountID)
			test.write = conversationTestWrite(test.write.ObjectKind, team, test.write.Visibility, string(test.write.Payload))
		}
		response := serveConversationObjects(t, service, principal, http.MethodPost, "/v1/conversation-objects/write", writeRequestBody(t, test.write))
		if response.Code != test.want || (test.want == http.StatusOK) != (len(store.writes) == 1) {
			t.Fatalf("%s = %d %s; want %d (store writes %d)", test.name, response.Code, response.Body.String(), test.want, len(store.writes))
		}
		if test.want == http.StatusForbidden && !strings.Contains(response.Body.String(), `"category":"unauthorized"`) {
			t.Fatalf("%s = %s; want unauthorized", test.name, response.Body.String())
		}
	}
}

func TestConversationObjectsNeedAPerson(t *testing.T) {
	store := &recordingConversationStore{}
	service, principal := conversationTestService(store)
	principal.PersonID = [16]byte{}
	changes, _ := convobjects.ChangesRequest{Scope: identity.EncodeLogicalMailboxID(clientMailboxBytes(7)), Limit: 1}.MarshalJSON()
	if response := serveConversationObjects(t, service, principal, http.MethodPost, "/v1/conversation-objects/changes", changes); response.Code != http.StatusForbidden || len(store.principals) != 0 {
		t.Fatalf("changes without a person = %d %s", response.Code, response.Body.String())
	}
}

func TestConversationObjectStoreAnswersMapToTheWire(t *testing.T) {
	person := convobject.Person(conversationTestPerson)
	current := convobjects.Object{ObjectID: conversationTestWrite("pin", person, convobjects.VisibilityOwner, `{}`).ObjectID, Scope: identity.EncodeLogicalMailboxID(clientMailboxBytes(7)),
		ConversationKey: conversationTestKey, Keys: []string{conversationTestKey}, ObjectKind: "pin", Owner: person, Visibility: convobjects.VisibilityOwner, Revision: "3",
		BaseRevision: "2", Actor: json.RawMessage(`{}`), CreatedAt: time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), Payload: []byte(`{}`)}
	for _, test := range []struct {
		name     string
		err      error
		status   int
		category string
	}{
		{"revision conflict", &convobject.RevisionConflict{Current: &current}, http.StatusConflict, ""},
		{"absent conflict", &convobject.RevisionConflict{}, http.StatusConflict, ""},
		{"operation reused", convobject.ErrOperationConflict, http.StatusConflict, "conflict"},
		{"fold refusal", &convobject.Refusal{Err: convobjects.Error{Category: "invalid_request", Reason: "immutable"}}, http.StatusBadRequest, "invalid_request"},
		{"owner refusal", &convobject.Refusal{Err: convobjects.Error{Category: "unauthorized", Reason: "owner"}}, http.StatusForbidden, "unauthorized"},
		{"scope check", convobject.ErrUnauthorized, http.StatusForbidden, "unauthorized"},
		{"store down", context.DeadlineExceeded, http.StatusServiceUnavailable, "unavailable"},
	} {
		store := &recordingConversationStore{err: test.err}
		service, principal := conversationTestService(store)
		response := serveConversationObjects(t, service, principal, http.MethodPost, "/v1/conversation-objects/write", writeRequestBody(t, conversationTestWrite("pin", person, convobjects.VisibilityOwner, `{}`)))
		if response.Code != test.status {
			t.Fatalf("%s = %d %s; want %d", test.name, response.Code, response.Body.String(), test.status)
		}
		if test.category == "" {
			conflict, err := convobjects.DecodeConflict(response.Body.Bytes())
			if err != nil || (conflict.Current == nil) != (test.name == "absent conflict") || (conflict.Current != nil && conflict.Current.Revision != "3") {
				t.Fatalf("%s body = %s, %v", test.name, response.Body.String(), err)
			}
			continue
		}
		if !strings.Contains(response.Body.String(), `"category":"`+test.category+`"`) {
			t.Fatalf("%s body = %s; want %s", test.name, response.Body.String(), test.category)
		}
	}
	store := &recordingConversationStore{err: convobject.ErrStaleCursor}
	service, principal := conversationTestService(store)
	changes, _ := convobjects.ChangesRequest{Scope: identity.EncodeLogicalMailboxID(clientMailboxBytes(7)), Since: 9, Limit: 1}.MarshalJSON()
	if response := serveConversationObjects(t, service, principal, http.MethodPost, "/v1/conversation-objects/changes", changes); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"category":"stale_cursor"`) {
		t.Fatalf("stale cursor = %d %s", response.Code, response.Body.String())
	}
}

func TestConversationObjectRoutesRefuseBadRequests(t *testing.T) {
	store := &recordingConversationStore{}
	service, principal := conversationTestService(store)
	for _, test := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodGet, "/v1/conversation-objects/changes", "", http.StatusMethodNotAllowed},
		{http.MethodPut, "/v1/conversation-objects/write", "{}", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/conversation-objects/changes", `{"kind":"conversation-object-changes-request.v1"}`, http.StatusBadRequest},
		{http.MethodPost, "/v1/conversation-objects/write", `{"kind":"conversation-object-write-request.v1","operationID":"op","write":{}}`, http.StatusBadRequest},
		{http.MethodPost, "/v1/conversation-objects/other", "{}", http.StatusNotFound},
	} {
		if response := serveConversationObjects(t, service, principal, test.method, test.path, []byte(test.body)); response.Code != test.want {
			t.Fatalf("%s %s = %d %s; want %d", test.method, test.path, response.Code, response.Body.String(), test.want)
		}
	}
	if len(store.writes) != 0 || len(store.principals) != 0 {
		t.Fatalf("a refused request reached the store: %+v %v", store.writes, store.principals)
	}
	plain := &Service{}
	changes, _ := convobjects.ChangesRequest{Scope: identity.EncodeLogicalMailboxID(clientMailboxBytes(7)), Limit: 1}.MarshalJSON()
	if response := serveConversationObjects(t, plain, principal, http.MethodPost, "/v1/conversation-objects/changes", changes); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("service without a store = %d", response.Code)
	}
}
