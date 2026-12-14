package ffi

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// NodeSearch end to end through the bridge (P6-n): the host's custody, the core's lane to nodetest's verifying Node,
// its real search route, and on-demand mirroring into the writer's store.

func seedSearchSources(t *testing.T, w *laneWorld) {
	t.Helper()
	db := lookup(w.handle).sync.store
	a, _ := mailmode.EncodeLogicalMailboxIDV1(nodetest.AccountLogical(0))
	b, _ := mailmode.EncodeLogicalMailboxIDV1(nodetest.AccountLogical(1))
	for _, row := range []struct{ account, mode, node, logical string }{
		{"acc-node", "node", nodetest.VectorNode, a},
		{"acc-elsewhere", "node", nodetest.VectorOtherNode, b},
		{"acc-fallback", "fallback", nodetest.VectorNode, b},
	} {
		if err := db.ExecForTest(context.Background(), `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
			provider_identity, generation, mode_changed_at) VALUES (?, 'node_backed', ?, ?, ?, ?, 1, 0)`,
			row.account, row.mode, row.node, row.logical, row.account+"@example.test"); err != nil {
			t.Fatal(err)
		}
	}
	rfc := "<n1@example.test>"
	logical := nodetest.AccountLogical(0)
	w.node.AddMessage(nodetest.MessageSpec{ID: "n1", RFCMessageID: &rfc, Logical: &logical, Subject: "Lighthouse keeper", Unpublished: true,
		Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: 1}}})
}

func nodeSearchSubmission(cursor *string) map[string]any {
	request := map[string]any{"kind": "NodeSearch", "nodeAccountID": laneAccount, "query": "lighthouse",
		"scope": map[string]any{"accountIDs": []string{}, "mailboxIDs": []string{}}, "mode": "messages", "limit": 50}
	if cursor != nil {
		request["cursor"] = *cursor
	}
	return request
}

func TestNodeSearchMirrorsAHitAndAnswersItsRow(t *testing.T) {
	w := newLaneWorld(t)
	seedSearchSources(t, w)
	w.node.FailRoute("/v1/capabilities", nodetest.Answer{Status: 200, Body: []byte(`{"features":["hosted.v1"],"kind":"node-sync.capabilities.v1"}`)}, 1)

	response := w.submit(nodeSearchSubmission(nil))
	if !response.Ok || response.Result.NodeSearchResult == nil {
		t.Fatalf("response = %+v", response.Error)
	}
	result := response.Result.NodeSearchResult
	want := api.NodeSearchBodySearch{BodySearched: true, StartsChain: true, AccountIDs: []string{"acc-node"}, AtProvider: true}
	if got := result.BodySearch; got.BodySearched != want.BodySearched || got.StartsChain != want.StartsChain || got.AtProvider != want.AtProvider ||
		len(got.AccountIDs) != 1 || got.AccountIDs[0] != "acc-node" {
		t.Fatalf("bodySearch = %+v, want %+v (the other Node's account isn't searched on this lane)", got, want)
	}
	local, err := lookup(w.handle).sync.store.NodeMirrorLinkedMessage(context.Background(), "acc-node", "n1")
	if err != nil || local == "" {
		t.Fatalf("n1 not mirrored: %q %v", local, err)
	}
	if len(result.Hits) != 1 || result.Hits[0].MessageSearchHit == nil || result.Hits[0].MessageSearchHit.MessageID != local ||
		result.Hits[0].MessageSearchHit.AccountID != "acc-node" || result.Hits[0].MessageSearchHit.Subject != "Lighthouse keeper" {
		raw, _ := json.Marshal(result.Hits)
		t.Fatalf("hits = %s", raw)
	}
	var searched []wire.SearchRequest
	for _, arrival := range w.node.Arrivals() {
		if arrival.Path == wire.SearchPath {
			request, err := wire.DecodeSearchRequestV2(arrival.Body)
			if err != nil {
				t.Fatal(err)
			}
			searched = append(searched, request)
		}
	}
	if len(searched) != 1 || len(searched[0].LogicalMailboxIDs) != 1 || searched[0].LogicalMailboxIDs[0] != nodetest.AccountLogical(0) || searched[0].Limit != 50 {
		t.Fatalf("search requests = %+v", searched)
	}
	// The capability listing is kept: the next page doesn't ask again.
	before := w.node.Count("/v1/capabilities")
	if response := w.submit(nodeSearchSubmission(nil)); !response.Ok || !response.Result.NodeSearchResult.BodySearch.AtProvider {
		t.Fatalf("second = %+v", response)
	}
	if after := w.node.Count("/v1/capabilities"); after != before {
		t.Fatalf("capabilities asked %d times more", after-before)
	}
}

// A store that can't read the hits' messages answers a failure, not an empty page that searched everything
// (issue #14); rows over the reply budget answer reply_too_large.
func TestNodeSearchAFailedSummaryReadIsAFailure(t *testing.T) {
	w := newLaneWorld(t)
	seedSearchSources(t, w)
	if response := w.submit(nodeSearchSubmission(nil)); !response.Ok || len(response.Result.NodeSearchResult.Hits) != 1 {
		t.Fatalf("first page = %+v", response)
	}
	c := lookup(w.handle)
	if response := c.nodeSearch(store.WithReplyBudget(context.Background(), 1), nodeSearchRequestWire()); response.Ok ||
		response.Error == nil || response.Error.Code != api.CoreErrorCodeReplyTooLarge {
		t.Fatalf("over the budget = %+v, want reply_too_large", response)
	}
	if err := c.sync.store.ExecForTest(context.Background(), `ALTER TABLE messages RENAME COLUMN preview TO preview_unreadable`); err != nil {
		t.Fatal(err)
	}
	response := w.submit(nodeSearchSubmission(nil))
	if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeInternal {
		t.Fatalf("a failed summary read = %+v, want internal", response)
	}
}

func nodeSearchRequestWire() api.NodeSearch {
	nodeAccount := laneAccount
	return api.NodeSearch{NodeAccountID: &nodeAccount, Query: "lighthouse", Scope: api.SearchScope{AccountIDs: []string{}, MailboxIDs: []string{}},
		Mode: api.SearchModeMessages, Limit: 50}
}

func TestNodeSearchAccountsIsALocalRead(t *testing.T) {
	w := newLaneWorld(t)
	seedSearchSources(t, w)
	for _, c := range []struct{ raw, want string }{
		{`{"request":{"kind":"NodeSearchAccounts","scope":{"accountIDs":[],"mailboxIDs":[]}}}`, `["acc-elsewhere","acc-node"]`},
		{`{"request":{"kind":"NodeSearchAccounts","scope":{"accountIDs":["acc-node","acc-fallback","acc-node"],"mailboxIDs":[]}}}`, `["acc-node"]`},
		{`{"request":{"kind":"NodeSearchAccounts","scope":{"accountIDs":[],"mailboxIDs":["mb-1"]}}}`, `[]`},
	} {
		response := decodeResponse(t, Call(w.handle, []byte(c.raw)))
		if !response.Ok || response.Result.NodeSearchAccountsResult == nil {
			t.Fatalf("%s: %+v", c.raw, response.Error)
		}
		if got, _ := json.Marshal(response.Result.NodeSearchAccountsResult.AccountIDs); string(got) != c.want {
			t.Fatalf("%s: accounts %s, want %s", c.raw, got, c.want)
		}
	}
	if len(w.node.Arrivals()) != 0 || len(w.custody.Calls()) != 0 {
		t.Fatal("a local read asked the host or the Node")
	}
}

// Without the Node the phase ends: a last page, not searched, listing the accounts it would have searched.
func TestNodeSearchWithoutASessionIsALastPage(t *testing.T) {
	w := newLaneWorld(t)
	seedSearchSources(t, w)
	w.custody.Refuse(laneAccount, "left")
	cursor := "c1"
	response := w.submit(nodeSearchSubmission(&cursor))
	if !response.Ok {
		t.Fatalf("response = %+v", response.Error)
	}
	result := response.Result.NodeSearchResult
	if len(result.Hits) != 0 || result.NextCursor != nil || result.BodySearch.BodySearched || result.BodySearch.StartsChain || len(result.BodySearch.AccountIDs) != 2 {
		t.Fatalf("result = %+v", result)
	}
	if len(w.node.Arrivals()) != 0 {
		t.Fatal("the Node was asked")
	}
}

// No account in scope: a last page with no host call.
func TestNodeSearchWithNoAccountAsksNothing(t *testing.T) {
	w := newLaneWorld(t)
	response := w.submit(nodeSearchSubmission(nil))
	if !response.Ok || len(response.Result.NodeSearchResult.BodySearch.AccountIDs) != 0 || !response.Result.NodeSearchResult.BodySearch.StartsChain {
		t.Fatalf("response = %+v", response)
	}
	if len(w.custody.Calls()) != 0 || len(w.node.Arrivals()) != 0 {
		t.Fatal("asked the host or the Node")
	}
}

func TestNodeSearchIsWriterAndSubmitOnly(t *testing.T) {
	w := newLaneWorld(t)
	raw, _ := json.Marshal(map[string]any{"request": nodeSearchSubmission(nil)})
	if response := decodeResponse(t, Call(w.handle, raw)); response.Ok || response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
		t.Fatalf("call = %+v", response)
	}
	reader, _ := openCore(t, map[string]any{"role": "reader"}, Host{})
	events := newRecorder()
	replace(t, reader, events.host())
	Submit(reader, 7, raw)
	if response := events.callResult(t, 7); response.Ok || response.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("reader = %+v", response)
	}
}

// CancelSubmit ends a search the Node holds within 50 ms (the gate's bound).
func TestCancelSubmitEndsANodeSearchWithin50ms(t *testing.T) {
	w := newLaneWorld(t)
	seedSearchSources(t, w)
	gate := w.node.Hold(wire.SearchPath)
	defer gate.Release()
	raw, _ := json.Marshal(map[string]any{"request": nodeSearchSubmission(nil)})
	Submit(w.handle, 900, raw)
	select {
	case <-gate.Arrived():
	case <-time.After(10 * time.Second):
		t.Fatal("the search never reached the Node")
	}
	start := time.Now()
	if response := decodeResponse(t, Call(w.handle, []byte(`{"request":{"kind":"CancelSubmit","callID":900}}`))); !response.Ok {
		t.Fatalf("CancelSubmit: %+v", response.Error)
	}
	response := w.events.callResult(t, 900)
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("answered %v after the cancel, want ≤ 50 ms", elapsed)
	}
	if response.Ok || response.Error.Code != api.CoreErrorCodeClosed {
		t.Fatalf("response = %+v", response)
	}
}
