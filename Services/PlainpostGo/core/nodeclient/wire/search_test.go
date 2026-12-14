package wire

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestVectorNodeSyncSearchV2 is the core's reader of protocol-v1.json's search v2 families (the device writes the
// request and reads the page; Swift's NodeSyncVectorTests and clientapi's tests read the same bytes), plus its
// searchQuery bound.
func TestVectorNodeSyncSearchV2(t *testing.T) {
	var fixture struct {
		Families map[string]string
		Bounds   map[string]struct{ AcceptedBytes, RejectedBytes int }
	}
	if err := json.Unmarshal(protocolFile(t, "protocol-v1.json"), &fixture); err != nil {
		t.Fatal(err)
	}
	request := []byte(fixture.Families["searchRequestV2"])
	decoded, err := DecodeSearchRequestV2(request)
	if err != nil {
		t.Fatalf("search request: %v", err)
	}
	if again, err := EncodeSearchRequestV2(decoded); err != nil || !bytes.Equal(again, request) {
		t.Fatalf("search request did not round-trip: %s %v", again, err)
	}
	page := []byte(fixture.Families["searchPageV2"])
	read, err := DecodeSearchPageV2(page)
	if err != nil {
		t.Fatalf("search page: %v", err)
	}
	if !read.BodySearched || len(read.Owners) != 1 || read.NextCursor != "search-002" {
		t.Fatalf("search page read %+v", read)
	}
	if again, err := EncodeSearchPageV2(read); err != nil || !bytes.Equal(again, page) {
		t.Fatalf("search page did not round-trip: %s %v", again, err)
	}
	bound := fixture.Bounds["searchQuery"]
	if bound.AcceptedBytes != MaxSearchQueryBytes || bound.RejectedBytes != MaxSearchQueryBytes+1 {
		t.Fatalf("searchQuery bound %+v", bound)
	}
	for _, c := range []struct {
		bytes int
		ok    bool
	}{{bound.AcceptedBytes, true}, {bound.RejectedBytes, false}} {
		value := decoded
		value.Query = strings.Repeat("q", c.bytes)
		if _, err := EncodeSearchRequestV2(value); (err == nil) != c.ok {
			t.Fatalf("a %d-byte query: %v", c.bytes, err)
		}
	}
}

// The page stays strict (errors.md: search pages are stored and acted on, so a Node changing them versions the
// family): a missing bodySearched or owners, an owner count that isn't one per message, an unknown member, a
// non-canonical form and another kind are refused.
func TestSearchPageV2IsReadStrictly(t *testing.T) {
	var fixture struct{ Families map[string]string }
	if err := json.Unmarshal(protocolFile(t, "protocol-v1.json"), &fixture); err != nil {
		t.Fatal(err)
	}
	page := fixture.Families["searchPageV2"]
	owner := `"owners":["AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"],`
	for name, raw := range map[string]string{
		"no bodySearched": strings.Replace(page, `"bodySearched":true,`, "", 1),
		"no owners":       strings.Replace(page, owner, "", 1),
		"two owners":      strings.Replace(page, owner, `"owners":["AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8","AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"],`, 1),
		"unknown member":  strings.Replace(page, `"nextCursor"`, `"newMember":1,"nextCursor"`, 1),
		"whitespace":      strings.Replace(page, `"kind":`, `"kind": `, 1),
		"v1 kind":         strings.Replace(page, `search-page.v2`, `search-page.v1`, 1),
	} {
		if raw == page {
			t.Fatalf("%s: the edit didn't apply", name)
		}
		if _, err := DecodeSearchPageV2([]byte(raw)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestSearchRequestNeedsSortedDistinctMailboxes(t *testing.T) {
	a := identity.LogicalMailboxID{1}
	b := identity.LogicalMailboxID{2}
	if _, err := EncodeSearchRequestV2(SearchRequest{Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{b, a}, Query: "x"}); err == nil {
		t.Fatal("unsorted accepted")
	}
	sorted := SortLogicalMailboxIDs([]identity.LogicalMailboxID{b, a, b})
	if len(sorted) != 2 || sorted[0] != a {
		t.Fatalf("sorted %v", sorted)
	}
	if _, err := EncodeSearchRequestV2(SearchRequest{Limit: 1, LogicalMailboxIDs: sorted, Query: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := EncodeSearchRequestV2(SearchRequest{Limit: 1, LogicalMailboxIDs: sorted, Query: "a\nb"}); err == nil {
		t.Fatal("a control character accepted")
	}
}
