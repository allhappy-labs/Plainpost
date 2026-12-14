package wire

import (
	"bytes"
	"slices"
	"strings"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Search v2 (P6-n; phase 6 plan, decision 11): node-sync.search-request.v2 and node-sync.search-page.v2, the
// device side of clientapi/search_v2.go and Swift's NodeSyncCodec.encodeSearchRequestV2/decodeSearchPageV2. The
// page is read strictly, as Swift reads it and as Protocol/node-sync-v1/errors.md requires ("Snapshot, delta, search
// ... stay strict on both sides": the device stores what a page carries, so a Node that changes it must version the
// family). A problem answer to POST /v1/search is read forward-compatibly by mailmode.ReadProblemV1 (the mirror
// client's mapResponse). The message family and the canonical JSON rules are mailmode's.

const (
	// SearchRequestV2Kind is node-sync.search-request.v2's kind.
	SearchRequestV2Kind = "node-sync.search-request.v2"
	// SearchPageV2Kind is node-sync.search-page.v2's kind.
	SearchPageV2Kind = "node-sync.search-page.v2"
	// SearchPath is the route both answer on (POST).
	SearchPath = "/v1/search"
	// MaxSearchQueryBytes is the search query's bound (node-sync-v1 searchQuery).
	MaxSearchQueryBytes = nodesyncv1.SyncSearchQueryMaxUTF8Bytes
)

// SearchRequest is node-sync.search-request.v2: After is the previous page's NextCursor ("" for the first),
// LogicalMailboxIDs the searched accounts (sorted by their bytes, no zero ID).
type SearchRequest struct {
	After             string
	Limit             uint16
	LogicalMailboxIDs []identity.LogicalMailboxID
	Query             string
}

// SearchPage is node-sync.search-page.v2: Owners[i] is the logical mailbox (mail account) Messages[i] belongs to;
// BodySearched says whether the text inside messages was searched for this page.
type SearchPage struct {
	Messages     []mailmode.Message
	NextCursor   string
	Owners       []identity.LogicalMailboxID
	Revision     string
	BodySearched bool
}

type searchRequestV2Wire struct {
	After             string   `json:"after"`
	Kind              string   `json:"kind"`
	Limit             uint16   `json:"limit"`
	LogicalMailboxIDs []string `json:"logicalMailboxIDs"`
	Query             string   `json:"query"`
}

type searchPageV2Wire struct {
	BodySearched bool               `json:"bodySearched"`
	Kind         string             `json:"kind"`
	Messages     []mailmode.Message `json:"messages"`
	NextCursor   string             `json:"nextCursor"`
	Owners       []string           `json:"owners"`
	Revision     string             `json:"revision"`
}

// searchPageV2ReadWire is the page as read: bodySearched and owners must be present.
type searchPageV2ReadWire struct {
	BodySearched *bool              `json:"bodySearched"`
	Kind         string             `json:"kind"`
	Messages     []mailmode.Message `json:"messages"`
	NextCursor   string             `json:"nextCursor"`
	Owners       []string           `json:"owners"`
	Revision     string             `json:"revision"`
}

// SortLogicalMailboxIDs sorts ids by their bytes and drops duplicates, as the request needs them.
func SortLogicalMailboxIDs(ids []identity.LogicalMailboxID) []identity.LogicalMailboxID {
	sorted := slices.Clone(ids)
	slices.SortFunc(sorted, func(a, b identity.LogicalMailboxID) int { return bytes.Compare(a.Bytes(), b.Bytes()) })
	return slices.Compact(sorted)
}

// Validate is clientapi's SearchRequest.validate: a snapshot request's limit and cursor, a non-empty list of at
// most a page of sorted, distinct, non-zero logical mailboxes, and a query of 1…4096 bytes without a control
// character.
func (v SearchRequest) Validate() error {
	if err := (mailmode.SnapshotRequest{After: v.After, Limit: v.Limit}).Validate(); err != nil || v.LogicalMailboxIDs == nil || !validSearchQuery(v.Query) {
		return mailmode.InvalidWire("search request")
	}
	if len(v.LogicalMailboxIDs) > int(mailmode.MaxPageSize) {
		return mailmode.InvalidWire("too many logical mailbox IDs")
	}
	for index, value := range v.LogicalMailboxIDs {
		if value == (identity.LogicalMailboxID{}) || index > 0 && bytes.Compare(v.LogicalMailboxIDs[index-1].Bytes(), value.Bytes()) >= 0 {
			return mailmode.InvalidWire("logical mailbox IDs are not sorted")
		}
	}
	return nil
}

func validSearchQuery(value string) bool {
	if value == "" || !mailmode.ValidOptionalText(value, MaxSearchQueryBytes) {
		return false
	}
	return !strings.ContainsFunc(value, unicode.IsControl)
}

// Validate is clientapi's SearchPage.validateV2: a snapshot page's bounds plus one non-zero owner per message.
func (v SearchPage) Validate() error {
	if err := (mailmode.SnapshotPage{Messages: v.Messages, NextCursor: v.NextCursor, Revision: v.Revision}).Validate(); err != nil {
		return err
	}
	if v.Owners == nil || len(v.Owners) != len(v.Messages) || slices.Contains(v.Owners, identity.LogicalMailboxID{}) {
		return mailmode.InvalidWire("search page owners")
	}
	return nil
}

// EncodeSearchRequestV2 writes node-sync.search-request.v2 (NodeSyncCodec.encodeSearchRequestV2).
func EncodeSearchRequestV2(v SearchRequest) ([]byte, error) {
	if err := v.Validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalIDs(v.LogicalMailboxIDs)
	if err != nil {
		return nil, err
	}
	return mailmode.CanonicalFamilyJSON(searchRequestV2Wire{After: v.After, Kind: SearchRequestV2Kind, Limit: v.Limit,
		LogicalMailboxIDs: logical, Query: v.Query})
}

// DecodeSearchRequestV2 reads node-sync.search-request.v2 strictly (tests and fakes).
func DecodeSearchRequestV2(raw []byte) (SearchRequest, error) {
	var w searchRequestV2Wire
	if err := mailmode.DecodeCanonicalFamily(raw, &w); err != nil {
		return SearchRequest{}, err
	}
	if w.Kind != SearchRequestV2Kind {
		return SearchRequest{}, mailmode.InvalidWire("search request kind")
	}
	logical, err := decodeLogicalIDs(w.LogicalMailboxIDs)
	if err != nil {
		return SearchRequest{}, err
	}
	v := SearchRequest{After: w.After, Limit: w.Limit, LogicalMailboxIDs: logical, Query: w.Query}
	return v, v.Validate()
}

// EncodeSearchPageV2 writes node-sync.search-page.v2 (tests and fakes).
func EncodeSearchPageV2(v SearchPage) ([]byte, error) {
	if err := v.Validate(); err != nil {
		return nil, err
	}
	owners, err := encodeLogicalIDs(v.Owners)
	if err != nil {
		return nil, err
	}
	return mailmode.CanonicalFamilyJSON(searchPageV2Wire{BodySearched: v.BodySearched, Kind: SearchPageV2Kind,
		Messages: v.Messages, NextCursor: v.NextCursor, Owners: owners, Revision: v.Revision})
}

// DecodeSearchPageV2 reads node-sync.search-page.v2 strictly (NodeSyncCodec.decodeSearchPageV2): bodySearched a
// required boolean, owners a required array with one logical mailbox per message.
func DecodeSearchPageV2(raw []byte) (SearchPage, error) {
	var w searchPageV2ReadWire
	if err := mailmode.DecodeCanonicalFamily(raw, &w); err != nil {
		return SearchPage{}, err
	}
	if w.Kind != SearchPageV2Kind || w.BodySearched == nil || w.Owners == nil {
		return SearchPage{}, mailmode.InvalidWire("search page")
	}
	owners, err := decodeLogicalIDs(w.Owners)
	if err != nil {
		return SearchPage{}, mailmode.InvalidWire("search page owners")
	}
	v := SearchPage{Messages: w.Messages, NextCursor: w.NextCursor, Owners: owners, Revision: w.Revision, BodySearched: *w.BodySearched}
	return v, v.Validate()
}

func encodeLogicalIDs(values []identity.LogicalMailboxID) ([]string, error) {
	out := make([]string, len(values))
	for i, value := range values {
		encoded, err := mailmode.EncodeLogicalMailboxIDV1(value)
		if err != nil {
			return nil, err
		}
		out[i] = encoded
	}
	return out, nil
}

func decodeLogicalIDs(values []string) ([]identity.LogicalMailboxID, error) {
	out := make([]identity.LogicalMailboxID, len(values))
	for i, value := range values {
		decoded, err := mailmode.DecodeLogicalMailboxIDV1(value)
		if err != nil {
			return nil, err
		}
		out[i] = decoded
	}
	return out, nil
}
