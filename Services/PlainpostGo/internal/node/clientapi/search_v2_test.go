package clientapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/search"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func serveSearchRoute(t *testing.T, service HTTPService, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/search", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	mailModeHTTPHandler(t, service, clientAPIHTTPReady).ServeHTTP(response, request)
	return response
}

// searchV2Fixture is a content service over two projected messages, "header"
// of mail account 81 and "body" of mail account 84, whose engine answers page, with a provider searcher that counts its calls.
func searchV2Fixture(t *testing.T, page search.PageV2) (*Service, *clientContentSearch, *int) {
	t.Helper()
	principal := clientAPIHTTPPrincipal(t)
	when := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)
	store := &clientProjectionStoreFake{messages: map[string]projectionMessage{
		principal.AccountID.String() + "/header": clientProjectionMessage("header", when, clientMailbox(t, 81)),
		principal.AccountID.String() + "/body":   clientProjectionMessage("body", when.Add(-time.Hour), clientMailbox(t, 84)),
	}}
	engine := &clientContentSearch{account: principal.AccountID, page: page.Page, pageV2: page}
	service := newContentService(store, &clientProjectionSecretStore{key: cursorKey(81)}, &clientContentCapabilities{}, engine)
	calls := 0
	service.providerSearch = func(context.Context, identity.AccountID, identity.LogicalMailboxID, provider.TextSearch) (provider.TextSearchResult, error) {
		calls++
		return provider.TextSearchResult{}, nil
	}
	return service, engine, &calls
}

func TestSearchV2RouteAnswersTheMergedPageWithBodySearched(t *testing.T) {
	when := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)
	for _, bodySearched := range []bool{true, false} {
		service, engine, _ := searchV2Fixture(t, search.PageV2{Page: search.Page{
			Results:          []mail.SearchResult{{MessageID: "header", Rank: 1, ReceivedAt: when}, {MessageID: "body", ReceivedAt: when.Add(-time.Hour)}},
			NextCursor:       "v2-cursor",
			MaxScopeRevision: 4,
		}, BodySearched: bodySearched})
		request := SearchRequest{After: "prior", Limit: 2, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "zebra"}
		response := serveSearchRoute(t, service, mustEncodeClientAPIHTTP(t, EncodeSearchRequestV2, request))
		if response.Code != http.StatusOK {
			t.Fatalf("v2 search = %d %s", response.Code, response.Body.String())
		}
		page, gotBodySearched, err := DecodeSearchPageV2(response.Body.Bytes())
		if err != nil || gotBodySearched != bodySearched || len(page.Messages) != 2 || page.Messages[0].ID != "header" || page.Messages[1].ID != "body" || page.NextCursor != "v2-cursor" || page.Revision != "4" {
			t.Fatalf("v2 page = %+v bodySearched %t, %v", page, gotBodySearched, err)
		}
		// Each hit names its own mail account.
		if want := []identity.LogicalMailboxID{clientMailbox(t, 81), clientMailbox(t, 84)}; !slices.Equal(page.Owners, want) {
			t.Fatalf("v2 owners = %v; want %v", page.Owners, want)
		}
		if len(engine.requests) != 1 || !engine.providersGiven {
			t.Fatalf("engine searches %d providers %t; want one v2 search with the provider searcher", len(engine.requests), engine.providersGiven)
		}
		got := engine.requests[0]
		if got.Query != "zebra" || got.Cursor != "prior" || got.Limit != 2 || got.Scope.Kind != search.ScopeAllCurrent {
			t.Fatalf("v2 request = %+v; want the request's scope and fields", got)
		}
	}
}

func TestSearchV2ControlCharacterIs400(t *testing.T) {
	service, engine, calls := searchV2Fixture(t, search.PageV2{})
	for _, body := range []string{
		`{"after":"","kind":"node-sync.search-request.v2","limit":1,"logicalMailboxIDs":[],"query":"a\nb"}`,
		`{"after":"","kind":"node-sync.search-request.v2","limit":1,"logicalMailboxIDs":[],"query":"a\u0001b"}`,
		`{"after":"","kind":"node-sync.search-request.v2","limit":1,"logicalMailboxIDs":[],"query":"ok","extra":1}`,
		`{"after":"","kind":"node-sync.search-request.v3","limit":1,"logicalMailboxIDs":[],"query":"ok"}`,
		// Search v1 is no longer served.
		`{"after":"","kind":"node-sync.search-request.v1","limit":1,"logicalMailboxIDs":[],"query":"ok"}`,
	} {
		response := serveSearchRoute(t, service, []byte(body))
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), string(ProblemInvalidRequest)) {
			t.Fatalf("%s = %d %s; want 400 invalid_request", body, response.Code, response.Body.String())
		}
	}
	if len(engine.requests) != 0 || *calls != 0 {
		t.Fatal("a refused request reached the search")
	}
}

// v2 is optional on the service, as the settings routes are.
func TestSearchV2WithoutTheServiceIs503(t *testing.T) {
	request := mustEncodeClientAPIHTTP(t, EncodeSearchRequestV2, SearchRequest{Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "zebra"})
	response := serveSearchRoute(t, searchWithoutV2Service{HTTPService: newContentService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(82)}, &clientContentCapabilities{}, &clientContentSearch{})}, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("v2 on a service without SearchV2 = %d; want 503", response.Code)
	}
}

type searchWithoutV2Service struct{ HTTPService }

func TestSearchV2CodecsAreStrict(t *testing.T) {
	vectors := loadProtocolVectors(t)
	request, err := DecodeSearchRequestV2(vectors["searchRequestV2"])
	if err != nil || len(request.LogicalMailboxIDs) != 2 || request.Query != "query" {
		t.Fatalf("v2 request vector = %+v, %v", request, err)
	}
	roundTripVector(t, vectors["searchRequestV2"], DecodeSearchRequestV2, EncodeSearchRequestV2)
	type pageV2 struct {
		page         SearchPage
		bodySearched bool
	}
	roundTripVector(t, vectors["searchPageV2"], func(raw []byte) (pageV2, error) {
		page, bodySearched, err := DecodeSearchPageV2(raw)
		return pageV2{page, bodySearched}, err
	}, func(value pageV2) ([]byte, error) { return EncodeSearchPageV2(value.page, value.bodySearched) })
	vectorPage, bodySearched, err := DecodeSearchPageV2(vectors["searchPageV2"])
	if err != nil || !bodySearched || len(vectorPage.Messages) != 1 || len(vectorPage.Owners) != 1 || vectorPage.Owners[0] == (identity.LogicalMailboxID{}) {
		t.Fatalf("v2 page vector = %+v bodySearched %t, %v", vectorPage, bodySearched, err)
	}
	owner := `"owners":["AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"]`
	if _, err := DecodeSearchRequestV2(bytes.Replace(vectors["searchRequestV2"], []byte("search-request.v2"), []byte("search-request.v1"), 1)); err == nil {
		t.Fatal("v2 decoder accepted a v1 request")
	}
	for _, wire := range []string{
		strings.Replace(string(vectors["searchPageV2"]), `"bodySearched":true,`, ``, 1),
		strings.Replace(string(vectors["searchPageV2"]), `"bodySearched":true,`, `"bodySearched":true,"extra":1,`, 1),
		strings.Replace(string(vectors["searchPageV2"]), `"bodySearched":true`, `"bodySearched":"true"`, 1),
		strings.Replace(string(vectors["searchPageV2"]), `"bodySearched":true`, `"bodySearched":null`, 1),
		strings.Replace(string(vectors["searchPageV2"]), `{"bodySearched":true,`, `{ "bodySearched":true,`, 1),
		// owners is required, one valid logical mailbox per message.
		strings.Replace(string(vectors["searchPageV2"]), owner+`,`, ``, 1),
		strings.Replace(string(vectors["searchPageV2"]), owner, `"owners":null`, 1),
		strings.Replace(string(vectors["searchPageV2"]), owner, `"owners":[]`, 1),
		strings.Replace(string(vectors["searchPageV2"]), owner, `"owners":["AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8","AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"]`, 1),
		strings.Replace(string(vectors["searchPageV2"]), owner, `"owners":["AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"]`, 1),
		strings.Replace(string(vectors["searchPageV2"]), owner, `"owners":["AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh"]`, 1),
	} {
		if _, _, err := DecodeSearchPageV2([]byte(wire)); err == nil {
			t.Fatalf("v2 page %s accepted", wire)
		}
	}
	if _, err := EncodeSearchPageV2(SearchPage{Messages: vectorPage.Messages, Revision: "2"}, true); err == nil {
		t.Fatal("v2 encoder wrote a page without owners")
	}
}

// The family budget is checked against the v2 encoding (it carries
// bodySearched), omitting bodies as v1 does.
func TestSearchV2FitsTheFamilyBudget(t *testing.T) {
	principal := clientAPIHTTPPrincipal(t)
	logical := clientMailbox(t, 83)
	when := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)
	big := clientProjectionMessage("big", when, logical)
	big.Message.TextBody = mail.BodyValue{State: mail.BodyComplete, Value: strings.Repeat("x", maxCanonicalFamilyBytes-1500)}
	store := &clientProjectionStoreFake{messages: map[string]projectionMessage{principal.AccountID.String() + "/big": big}}
	engine := &clientContentSearch{account: principal.AccountID, pageV2: search.PageV2{Page: search.Page{Results: []mail.SearchResult{{MessageID: "big", Rank: 1, ReceivedAt: when}}, MaxScopeRevision: 1}, BodySearched: true}}
	service := newContentService(store, &clientProjectionSecretStore{key: cursorKey(83)}, &clientContentCapabilities{}, engine)
	page, bodySearched, err := service.SearchV2(context.Background(), principal, SearchRequest{Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "x"})
	if err != nil || !bodySearched || len(page.Messages) != 1 {
		t.Fatalf("SearchV2 = %+v, %t, %v", page, bodySearched, err)
	}
	encoded, err := EncodeSearchPageV2(page, bodySearched)
	if err != nil || len(encoded) > maxCanonicalFamilyBytes {
		t.Fatalf("v2 page %d bytes, %v", len(encoded), err)
	}
}

// A v2 search runs under the runtime's provider-load gate.
func TestSearchV2PassesTheRuntimeProviderGate(t *testing.T) {
	when := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)
	service, engine, _ := searchV2Fixture(t, search.PageV2{Page: search.Page{Results: []mail.SearchResult{{MessageID: "header", Rank: 1, ReceivedAt: when}}, MaxScopeRevision: 4}, BodySearched: true})
	gate := search.NewProviderGate(search.ProviderGateConfig{})
	service.providerSearchGate = gate
	request := SearchRequest{Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{}, Query: "zebra"}
	if response := serveSearchRoute(t, service, mustEncodeClientAPIHTTP(t, EncodeSearchRequestV2, request)); response.Code != http.StatusOK {
		t.Fatalf("v2 search = %d %s", response.Code, response.Body.String())
	}
	if len(engine.gatesV2) != 1 || engine.gatesV2[0] != gate {
		t.Fatalf("v2 gates = %v; want the runtime's gate", engine.gatesV2)
	}
}
