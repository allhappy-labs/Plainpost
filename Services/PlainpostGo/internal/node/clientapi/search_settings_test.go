package clientapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// searchSettingsStoreStub records what the service asked the repository.
type searchSettingsStoreStub struct {
	settings      postgres.SearchSettings
	err           error
	reads, puts   int
	account       identity.AccountID
	configDefault bool
	update        postgres.SearchSettingsUpdate
}

func (stub *searchSettingsStoreStub) SearchSettings(_ context.Context, account identity.AccountID, configDefault bool) (postgres.SearchSettings, error) {
	stub.reads++
	stub.account, stub.configDefault = account, configDefault
	return stub.settings, stub.err
}

func (stub *searchSettingsStoreStub) PutSearchSettings(_ context.Context, account identity.AccountID, configDefault bool, update postgres.SearchSettingsUpdate) (postgres.SearchSettings, error) {
	stub.puts++
	stub.account, stub.configDefault, stub.update = account, configDefault, update
	return stub.settings, stub.err
}

// platformVector is the fixture's JSON for a family whose bytes contain needle.
func platformVector(t *testing.T, family, expect, needle string) []byte {
	t.Helper()
	for _, vector := range loadPlatformVectors(t).Vectors {
		if vector.Family == family && vector.Expect == expect && strings.Contains(vector.JSON, needle) {
			return []byte(vector.JSON)
		}
	}
	t.Fatalf("no %s %s vector contains %q", expect, family, needle)
	return nil
}

func fixtureMailboxes(t *testing.T) (identity.LogicalMailboxID, identity.LogicalMailboxID) {
	t.Helper()
	first := make([]byte, 32)
	for index := range first {
		first[index] = byte(index)
	}
	a, err := identity.NewLogicalMailboxID(first)
	if err != nil {
		t.Fatal(err)
	}
	return a, clientMailbox(t, 9)
}

func serveSearchSettings(t *testing.T, service HTTPService, method string, body []byte, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	var request *http.Request
	if body == nil {
		request = httptest.NewRequest(method, "/v1/search/settings", nil)
	} else {
		request = httptest.NewRequest(method, "/v1/search/settings", bytes.NewReader(body))
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response := httptest.NewRecorder()
	mailModeHTTPHandler(t, service, clientAPIHTTPReady).ServeHTTP(response, request)
	return response
}

// GET answers the account's settings in the fixture's exact bytes; PUT hands
// the fixture's update to the repository (default off, M on) with the cell
// default, and answers the settings after it canonically.
func TestSearchSettingsRouteRoundTrip(t *testing.T) {
	principal := clientAPIHTTPPrincipal(t)
	a, b := fixtureMailboxes(t)
	stub := &searchSettingsStoreStub{settings: postgres.SearchSettings{Default: false, Accounts: []postgres.SearchAccountSetting{
		{Logical: a, Override: postgres.SearchOverrideInherit, Effective: false, Rebuilding: false},
		{Logical: b, Override: postgres.SearchOverrideOn, Effective: true, Rebuilding: true},
	}}}
	service := &Service{searchSettings: stub, searchBodyIndexDefault: true}

	want := platformVector(t, "searchSettings", "valid", `"override":"on","rebuilding":true`)
	response := serveSearchSettings(t, service, http.MethodGet, nil, "")
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), want) {
		t.Fatalf("GET = %d %s, want %s", response.Code, response.Body.String(), want)
	}
	if response.Header().Get("Content-Type") != "application/json" || stub.reads != 1 || stub.account != principal.AccountID || !stub.configDefault {
		t.Fatalf("GET read %d times for %v with default %t", stub.reads, stub.account, stub.configDefault)
	}

	update := platformVector(t, "searchSettingsUpdate", "valid", `"override":"on"`)
	response = serveSearchSettings(t, service, http.MethodPut, update, "application/json")
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), want) {
		t.Fatalf("PUT = %d %s, want %s", response.Code, response.Body.String(), want)
	}
	wantUpdate := postgres.SearchSettingsUpdate{Default: false, Overrides: map[identity.LogicalMailboxID]postgres.SearchOverride{a: postgres.SearchOverrideOn}}
	if stub.puts != 1 || stub.account != principal.AccountID || !stub.configDefault || !reflect.DeepEqual(stub.update, wantUpdate) {
		t.Fatalf("PUT reached the store %d times with %v %t %#v", stub.puts, stub.account, stub.configDefault, stub.update)
	}
	decoded, err := DecodeSearchSettingsV1(response.Body.Bytes())
	if err != nil || len(decoded.Accounts) != 2 || decoded.Accounts[1] != (SearchAccountState{LogicalMailboxID: b, Override: SearchOverrideOn, BodyIndex: true, Rebuilding: true}) {
		t.Fatalf("decoded = %#v, %v", decoded, err)
	}
	// The codec round-trips every fixture value exactly.
	again, err := EncodeSearchSettingsV1(decoded)
	if err != nil || !bytes.Equal(again, want) {
		t.Fatalf("re-encoded = %s, %v", again, err)
	}
}

// An update whose accounts are out of byte order, repeated, or carry an
// unknown override is refused before the repository.
func TestSearchSettingsUpdateRejectsUnsortedOrDuplicate(t *testing.T) {
	stub := &searchSettingsStoreStub{}
	service := &Service{searchSettings: stub}
	for _, needle := range []string{`"override":"off"},{"logicalMailboxID":"AAEC`, `"override":"on"},{"logicalMailboxID":"AAEC`, `"override":"auto"`, `"extra":true`} {
		body := platformVector(t, "searchSettingsUpdate", "invalid", needle)
		response := serveSearchSettings(t, service, http.MethodPut, body, "application/json")
		if response.Code != http.StatusBadRequest || decodeProblemCategory(t, response.Body.Bytes()) != ProblemInvalidRequest {
			t.Fatalf("PUT %s = %d %s", body, response.Code, response.Body.String())
		}
	}
	if _, err := DecodeSearchSettingsUpdateV1([]byte(`{"accounts":[],"bodyIndex":true,"kind":"node-sync.search-settings-update.v1"} `)); err == nil {
		t.Fatal("a non-canonical update decoded")
	}
	if stub.puts != 0 {
		t.Fatalf("a refused update reached the store %d times", stub.puts)
	}
}

// A mail account the Plainpost account doesn't have, or an override the
// repository refuses, is the device's mistake: 400 invalid_request. A missing
// account is a conflict and anything else is unavailable.
func TestSearchSettingsUnknownMailboxIs400(t *testing.T) {
	update := platformVector(t, "searchSettingsUpdate", "valid", `"override":"on"`)
	for _, tc := range []struct {
		err      error
		status   int
		category NodeSyncProblem
	}{
		{postgres.ErrUnknownLogicalMailbox, http.StatusBadRequest, ProblemInvalidRequest},
		{postgres.ErrInvalidSearchOverride, http.StatusBadRequest, ProblemInvalidRequest},
		{mail.ErrNotFound, http.StatusConflict, ProblemConflict},
		{errors.New("database down"), http.StatusServiceUnavailable, ProblemUnavailable},
	} {
		stub := &searchSettingsStoreStub{err: tc.err}
		response := serveSearchSettings(t, &Service{searchSettings: stub}, http.MethodPut, update, "application/json")
		if response.Code != tc.status || decodeProblemCategory(t, response.Body.Bytes()) != tc.category {
			t.Fatalf("PUT with %v = %d %s", tc.err, response.Code, response.Body.String())
		}
	}
	stub := &searchSettingsStoreStub{err: errors.New("database down")}
	if response := serveSearchSettings(t, &Service{searchSettings: stub}, http.MethodGet, nil, ""); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed GET = %d", response.Code)
	}
}

// GET takes no body, as /v1/capabilities; other methods are refused, and a
// service without the capability answers unavailable.
func TestSearchSettingsGetRejectsBody(t *testing.T) {
	stub := &searchSettingsStoreStub{settings: postgres.SearchSettings{Default: true}}
	service := &Service{searchSettings: stub}
	if response := serveSearchSettings(t, service, http.MethodGet, []byte(`{}`), "application/json"); response.Code != http.StatusBadRequest {
		t.Fatalf("GET with a body = %d", response.Code)
	}
	if response := serveSearchSettings(t, service, http.MethodPost, []byte(`{}`), "application/json"); response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d", response.Code)
	}
	update := platformVector(t, "searchSettingsUpdate", "valid", `"accounts":[],"bodyIndex":true`)
	if response := serveSearchSettings(t, service, http.MethodPut, update, "text/plain"); response.Code == http.StatusOK {
		t.Fatalf("PUT without a JSON content type = %d", response.Code)
	}
	if stub.reads != 0 || stub.puts != 0 {
		t.Fatalf("refused requests reached the store: %d reads, %d puts", stub.reads, stub.puts)
	}
	response := serveSearchSettings(t, service, http.MethodGet, nil, "")
	if response.Code != http.StatusOK || response.Body.String() != `{"accounts":[],"bodyIndex":true,"kind":"node-sync.search-settings.v1"}` {
		t.Fatalf("GET = %d %s", response.Code, response.Body.String())
	}
	if response := serveSearchSettings(t, &Service{}, http.MethodGet, nil, ""); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("no store = %d", response.Code)
	}
	if response := serveSearchSettings(t, &clientAPIHTTPServiceSpy{}, http.MethodGet, nil, ""); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("a service without SearchSettingsService = %d", response.Code)
	}
}

// The family holds at most 200 mail accounts, each named once, in byte order.
func TestSearchSettingsCodecBounds(t *testing.T) {
	accounts := make([]SearchAccountState, 0, maxSearchSettingsAccounts+1)
	for index := 0; index <= maxSearchSettingsAccounts; index++ {
		raw := make([]byte, 32)
		raw[0], raw[1], raw[31] = byte(index>>8), byte(index), 1
		id, err := identity.NewLogicalMailboxID(raw)
		if err != nil {
			t.Fatal(err)
		}
		accounts = append(accounts, SearchAccountState{LogicalMailboxID: id, Override: SearchOverrideInherit})
	}
	if _, err := EncodeSearchSettingsV1(SearchSettingsResult{Accounts: accounts[:maxSearchSettingsAccounts]}); err != nil {
		t.Fatalf("200 accounts: %v", err)
	}
	if _, err := EncodeSearchSettingsV1(SearchSettingsResult{Accounts: accounts}); err == nil {
		t.Fatal("201 accounts encoded")
	}
	if _, err := EncodeSearchSettingsV1(SearchSettingsResult{Accounts: []SearchAccountState{{LogicalMailboxID: accounts[0].LogicalMailboxID, Override: "auto"}}}); err == nil {
		t.Fatal("an unknown override encoded")
	}
	// A repository answer the family can't carry is a conflict, never a
	// truncated list.
	many := postgres.SearchSettings{}
	for _, account := range accounts {
		many.Accounts = append(many.Accounts, postgres.SearchAccountSetting{Logical: account.LogicalMailboxID, Override: postgres.SearchOverrideInherit})
	}
	if _, err := (&Service{searchSettings: &searchSettingsStoreStub{settings: many}}).SearchSettings(context.Background(), clientAPIHTTPPrincipal(t)); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("201 accounts = %v, want conflict", err)
	}
}

func decodeProblemCategory(t *testing.T, raw []byte) NodeSyncProblem {
	t.Helper()
	problem, err := DecodeProblemV1(raw)
	if err != nil {
		t.Fatalf("problem %s: %v", raw, err)
	}
	return problem.Category
}
