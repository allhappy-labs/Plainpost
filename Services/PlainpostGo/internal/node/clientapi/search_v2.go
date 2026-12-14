package clientapi

import (
	"context"
	"log/slog"
	"net/http"
	"slices"

	"github.com/allhappy-labs/plainpost/services/internal/node/search"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ProviderSearchCapability is the /v1/capabilities feature a Node lists when
// POST /v1/search answers node-sync.search-request.v2: it also searches the
// text inside messages at the provider of every mail account whose server
// body index is off, and every page says whether bodies were searched.
const ProviderSearchCapability = "provider_search.v1"

const (
	searchRequestV2Kind = "node-sync.search-request.v2"
	searchPageV2Kind    = "node-sync.search-page.v2"
)

// SearchV2Service answers node-sync.search-request.v2. It is optional on an
// HTTPService, asserted like SearchSettingsService: a service without it
// answers v2 requests 503.
type SearchV2Service interface {
	// SearchV2 is Search merged with the provider's text search; the bool
	// is the page's bodySearched.
	SearchV2(ctx context.Context, p sessionauth.Principal, r SearchRequest) (SearchPage, bool, error)
}

// searchPageV2Wire is node-sync.search-page.v2: kind, messages, nextCursor,
// revision, bodySearched and owners: owners[i] is the logical mailbox (mail
// account) messages[i] belongs to. A page-level array, so the message family
// stays the node-sync v1 one.
type searchPageV2Wire struct {
	BodySearched bool      `json:"bodySearched"`
	Kind         string    `json:"kind"`
	Messages     []Message `json:"messages"`
	NextCursor   string    `json:"nextCursor"`
	Owners       []string  `json:"owners"`
	Revision     string    `json:"revision"`
}

// DecodeSearchRequestV2 reads node-sync.search-request.v2, strictly.
func DecodeSearchRequestV2(raw []byte) (SearchRequest, error) {
	var w searchRequestWire
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != searchRequestV2Kind {
		return SearchRequest{}, invalid("search request")
	}
	logical, err := decodeLogicalMailboxIDsV1(w.LogicalMailboxIDs)
	if err != nil {
		return SearchRequest{}, err
	}
	v := SearchRequest{After: w.After, Limit: w.Limit, LogicalMailboxIDs: logical, Query: w.Query}
	return v, v.validate()
}

// EncodeSearchRequestV2 writes node-sync.search-request.v2.
func EncodeSearchRequestV2(v SearchRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDsV1(v.LogicalMailboxIDs)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(searchRequestWire{After: v.After, Kind: searchRequestV2Kind, Limit: v.Limit, LogicalMailboxIDs: logical, Query: v.Query})
}

// EncodeSearchPageV2 writes node-sync.search-page.v2. v.Owners is required:
// one owner per message.
func EncodeSearchPageV2(v SearchPage, bodySearched bool) ([]byte, error) {
	if err := v.validateV2(); err != nil {
		return nil, err
	}
	owners, err := encodeLogicalMailboxIDsV1(v.Owners)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(searchPageV2Wire{BodySearched: bodySearched, Kind: searchPageV2Kind, Messages: v.Messages, NextCursor: v.NextCursor, Owners: owners, Revision: v.Revision})
}

// DecodeSearchPageV2 reads node-sync.search-page.v2, strictly: bodySearched
// is a required boolean, and owners a required array with one logical
// mailbox per message.
func DecodeSearchPageV2(raw []byte) (SearchPage, bool, error) {
	var w struct {
		BodySearched *bool     `json:"bodySearched"`
		Kind         string    `json:"kind"`
		Messages     []Message `json:"messages"`
		NextCursor   string    `json:"nextCursor"`
		Owners       []string  `json:"owners"`
		Revision     string    `json:"revision"`
	}
	if err := decodeCanonical(raw, &w); err != nil || w.Kind != searchPageV2Kind || w.BodySearched == nil || w.Owners == nil {
		return SearchPage{}, false, invalid("search page")
	}
	owners, err := decodeLogicalMailboxIDsV1(w.Owners)
	if err != nil {
		return SearchPage{}, false, invalid("search page")
	}
	v := SearchPage{Messages: w.Messages, NextCursor: w.NextCursor, Owners: owners, Revision: w.Revision}
	return v, *w.BodySearched, v.validateV2()
}

// validateV2 is SearchPage.validate plus one non-zero owner per message.
func (v SearchPage) validateV2() error {
	if err := v.validate(); err != nil {
		return err
	}
	if v.Owners == nil || len(v.Owners) != len(v.Messages) || slices.Contains(v.Owners, identity.LogicalMailboxID{}) {
		return invalid("search page owners")
	}
	return nil
}

// SearchV2 is the account's index search, merged with the provider's text
// search for every mail account whose body index is off. Its body budget is
// checked against the v2 encoding.
func (service *Service) SearchV2(ctx context.Context, principal sessionauth.Principal, request SearchRequest) (SearchPage, bool, error) {
	engine, scope, err := service.searchEngine(ctx, principal, request)
	if err != nil {
		return SearchPage{}, false, err
	}
	stored, err := engine.SearchV2(ctx, search.RequestV2{Request: search.Request{Scope: scope, Query: request.Query, Limit: int(request.Limit), Cursor: request.After}, Gate: service.providerSearchGate}, service.providerSearch)
	if err != nil {
		return SearchPage{}, false, mapSearchError(err)
	}
	page, err := service.searchPage(ctx, principal, request, stored.Page, func(page SearchPage) bool { return searchFitsV2(page, stored.BodySearched) })
	if err != nil {
		return SearchPage{}, false, err
	}
	return page, stored.BodySearched, nil
}

var _ SearchV2Service = (*Service)(nil)

func searchFitsV2(page SearchPage, bodySearched bool) bool {
	encoded, err := EncodeSearchPageV2(page, bodySearched)
	return err == nil && len(encoded) <= maxCanonicalFamilyBytes
}

// serveSearchV2 answers a decoded v2 request on POST /v1/search. Only a
// failure is logged, in fixed vocabulary: never the query.
func serveSearchV2(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal, value SearchRequest) {
	service, ok := dependencies.Service.(SearchV2Service)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	type answer struct {
		page         SearchPage
		bodySearched bool
	}
	page, bodySearched, err := service.SearchV2(request.Context(), principal, value)
	if err != nil {
		slog.Warn("sync node search route", "route", "search", "version", "v2", "outcome", "failed", "category", string(ProblemCategory(err)))
	}
	writeHTTPJSONResult(writer, answer{page, bodySearched}, err, func(value answer) ([]byte, error) { return EncodeSearchPageV2(value.page, value.bodySearched) })
}
