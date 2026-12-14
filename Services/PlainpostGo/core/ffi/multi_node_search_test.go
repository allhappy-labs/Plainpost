package ffi

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// #76: a search's Node phase and the paired Node's calendar capabilities for every membership, not just the first,
// over two nodetest Nodes (newTwoNodeWorld: acc-a on Node A, membership laneAccount; acc-b on Node B, laneAccountB).

// startStoppedClients starts a client per membership and stops them again: their configs stay (the Node accounts
// still route) while no mirror loop or supervisor sends anything.
func (w *twoNodeWorld) startStoppedClients(accounts ...string) {
	w.t.Helper()
	if response := w.submit(twoClientStart(accounts...)); !response.Ok {
		w.t.Fatalf("start = %+v", response.Error)
	}
	if response := w.submit(map[string]any{"kind": "NodeClientStop"}); !response.Ok {
		w.t.Fatalf("stop = %+v", response.Error)
	}
	w.node.ClearRequests()
	w.nodeB.ClearRequests()
}

// addReports gives node "Report <id>" messages of account index, each received hoursAgo before the Node clock's now.
func addReports(node *nodetest.Node, index int, hoursAgo map[string]int) {
	logical := nodetest.AccountLogical(index)
	for id, hours := range hoursAgo {
		rfc := "<" + id + "@example.test>"
		node.AddMessage(nodetest.MessageSpec{ID: id, RFCMessageID: &rfc, Logical: &logical, Subject: "Report " + id,
			ReceivedAt:  nodetest.Epoch.Add(-time.Duration(hours) * time.Hour),
			Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(100 + hours)}}})
	}
}

func mergedSearch(accountIDs []string, limit int, cursor *string) map[string]any {
	request := map[string]any{"kind": "NodeSearch", "query": "report",
		"scope": map[string]any{"accountIDs": accountIDs, "mailboxIDs": []string{}}, "mode": "messages", "limit": limit}
	if cursor != nil {
		request["cursor"] = *cursor
	}
	return request
}

func searchSubjects(result *api.NodeSearchResult) []string {
	var out []string
	for _, hit := range result.Hits {
		if hit.MessageSearchHit != nil {
			out = append(out, hit.MessageSearchHit.Subject)
		}
	}
	return out
}

func (w *twoNodeWorld) mergedPage(accountIDs []string, limit int, cursor *string) *api.NodeSearchResult {
	w.t.Helper()
	response := w.submit(mergedSearch(accountIDs, limit, cursor))
	if !response.Ok || response.Result.NodeSearchResult == nil {
		w.t.Fatalf("NodeSearch = %+v", response.Error)
	}
	return response.Result.NodeSearchResult
}

// Without nodeAccountID each account's own Node is searched and the rows merge newest first, limit per page, a
// Node's rows a page didn't take shown on the next one, never twice.
func TestNodeSearchMergesEveryMembershipsNode(t *testing.T) {
	w := newTwoNodeWorld(t)
	w.startStoppedClients(laneAccount, laneAccountB)
	addReports(w.node, 0, map[string]int{"a1": 1, "a2": 3, "a3": 5})
	addReports(w.nodeB, 1, map[string]int{"b1": 2, "b2": 4})

	var pages [][]string
	var cursor *string
	for range 5 {
		page := w.mergedPage([]string{}, 2, cursor)
		pages = append(pages, searchSubjects(page))
		if cursor == nil {
			if !page.BodySearch.StartsChain || !page.BodySearch.BodySearched || strings.Join(page.BodySearch.AccountIDs, ",") != "acc-a,acc-b" {
				t.Fatalf("first page's body search %+v", page.BodySearch)
			}
			if want := nodetest.VectorNode + "="; !strings.HasPrefix(page.IndexRevision, want) || !strings.Contains(page.IndexRevision, ","+nodeBID+"=") {
				t.Fatalf("indexRevision %q", page.IndexRevision)
			}
		} else if page.BodySearch.StartsChain {
			t.Fatalf("a later page started the chain: %+v", page.BodySearch)
		}
		if page.NextCursor == nil {
			break
		}
		cursor = page.NextCursor
	}
	got := []string{}
	for _, page := range pages {
		got = append(got, strings.Join(page, "+"))
	}
	if want := "Report a1+Report b1|Report a2+Report b2|Report a3"; strings.Join(got, "|") != want {
		t.Fatalf("pages %v, want %s", got, want)
	}
	// Node B's chain ended on the second page: the third asked only Node A.
	if a, b := w.node.Searches(), w.nodeB.Searches(); a != 3 || b != 2 {
		t.Fatalf("searches: Node A %d, Node B %d", a, b)
	}
}

// A scope of one Node's accounts asks only that Node; its page is that Node's own (revision and all).
func TestNodeSearchOfOneNodesAccountsAsksOnlyIt(t *testing.T) {
	w := newTwoNodeWorld(t)
	w.startStoppedClients(laneAccount, laneAccountB)
	addReports(w.node, 0, map[string]int{"a1": 1})
	addReports(w.nodeB, 1, map[string]int{"b1": 2})
	page := w.mergedPage([]string{"acc-b"}, 10, nil)
	if got := strings.Join(searchSubjects(page), "+"); got != "Report b1" || page.NextCursor != nil {
		t.Fatalf("page %s, next %v", got, page.NextCursor)
	}
	if strings.Contains(page.IndexRevision, "=") || strings.Join(page.BodySearch.AccountIDs, ",") != "acc-b" || !page.BodySearch.BodySearched {
		t.Fatalf("page %q %+v", page.IndexRevision, page.BodySearch)
	}
	if w.node.Searches() != 0 || w.nodeB.Searches() != 1 {
		t.Fatalf("searches: Node A %d, Node B %d", w.node.Searches(), w.nodeB.Searches())
	}
}

// An account whose Node has no client here isn't searched: the page says it didn't search everything.
func TestNodeSearchWithoutAClientForANodeSaysItDidntSearchEverything(t *testing.T) {
	w := newTwoNodeWorld(t)
	w.startStoppedClients(laneAccount)
	addReports(w.node, 0, map[string]int{"a1": 1})
	addReports(w.nodeB, 1, map[string]int{"b1": 2})
	page := w.mergedPage([]string{}, 10, nil)
	if got := strings.Join(searchSubjects(page), "+"); got != "Report a1" || page.NextCursor != nil {
		t.Fatalf("page %s", got)
	}
	if page.BodySearch.BodySearched || strings.Join(page.BodySearch.AccountIDs, ",") != "acc-a,acc-b" {
		t.Fatalf("body search %+v", page.BodySearch)
	}
	if w.nodeB.Searches() != 0 {
		t.Fatal("Node B was asked without a client")
	}
}

// A cursor that isn't a merged one starts the chain again; a Node failing is that Node's last page only.
func TestNodeSearchRestartsOnAForeignCursorAndOutlivesANodeFailure(t *testing.T) {
	w := newTwoNodeWorld(t)
	w.startStoppedClients(laneAccount, laneAccountB)
	addReports(w.node, 0, map[string]int{"a1": 1})
	addReports(w.nodeB, 1, map[string]int{"b1": 2})
	foreign := "2"
	page := w.mergedPage([]string{}, 10, &foreign)
	if got := strings.Join(searchSubjects(page), "+"); got != "Report a1+Report b1" || !page.BodySearch.StartsChain {
		t.Fatalf("after a foreign cursor %s %+v", got, page.BodySearch)
	}
	w.nodeB.SetHealthy(false)
	page = w.mergedPage([]string{}, 10, nil)
	if got := strings.Join(searchSubjects(page), "+"); got != "Report a1" || page.BodySearch.BodySearched || page.NextCursor != nil {
		t.Fatalf("with Node B failing %s %+v %v", got, page.BodySearch, page.NextCursor)
	}
}

// CalendarCapabilities{pairedNode, nodeAccountID} asks the named membership's Node: through its first Node-backed
// account, else its own session; a membership with no client is unavailable.
func TestPairedNodeCapabilitiesOfEachMembership(t *testing.T) {
	w := newTwoNodeWorld(t)
	w.startStoppedClients(laneAccount, laneAccountB)
	capabilities := nodetest.Answer{Status: 200, Body: calendarFixture(t, "capabilities"), Header: map[string]string{"Content-Type": "application/json"}}
	calendarPaths := func(node *nodetest.Node) int { return node.Count("/v1/calendar/capabilities") }

	w.nodeB.FailRoute("/v1/calendar/capabilities", capabilities, 1)
	caps := mustOK(t, w.submitJSON(`{"kind":"CalendarCapabilities","pairedNode":true,"nodeAccountID":"`+laneAccountB+`"}`)).CalendarCapabilitiesResult
	if caps == nil || !caps.Enabled || calendarPaths(w.nodeB) != 1 || calendarPaths(w.node) != 0 {
		t.Fatalf("membership B's capabilities %+v (A %d, B %d)", caps, calendarPaths(w.node), calendarPaths(w.nodeB))
	}

	// Node B's account gone: membership B's own session answers, still Node B.
	if err := lookup(w.handle).sync.store.ExecForTest(context.Background(), `DELETE FROM account_mail_sources WHERE account_id = 'acc-b'`); err != nil {
		t.Fatal(err)
	}
	w.nodeB.ClearRequests()
	w.nodeB.FailRoute("/v1/calendar/capabilities", capabilities, 1)
	mustOK(t, w.submitJSON(`{"kind":"CalendarCapabilities","pairedNode":true,"nodeAccountID":"`+laneAccountB+`"}`))
	if calendarPaths(w.nodeB) != 1 || calendarPaths(w.node) != 0 {
		t.Fatalf("membership B without an account: A %d, B %d", calendarPaths(w.node), calendarPaths(w.nodeB))
	}

	response := w.submitJSON(`{"kind":"CalendarCapabilities","pairedNode":true,"nodeAccountID":"33333333-3333-4333-8333-333333333333"}`)
	if response.Ok || response.Error.CalendarProblem == nil || response.Error.CalendarProblem.Category != api.CalendarWireProblemCategoryUnavailable {
		t.Fatalf("a membership with no client: %+v", response)
	}
}

// A stale_cursor from one Node restarts every Node's chain, once: the page starts the chain and shows each Node's
// first rows again.
func TestNodeSearchStaleCursorOnOneNodeRestartsTheMergedChain(t *testing.T) {
	w := newTwoNodeWorld(t)
	w.startStoppedClients(laneAccount, laneAccountB)
	addReports(w.node, 0, map[string]int{"a1": 1, "a2": 3})
	addReports(w.nodeB, 1, map[string]int{"b1": 2})
	cursor := encodeMergedNodeSearchCursor(mergedNodeSearchCursor{Nodes: []mergedNodeSearchPlace{
		{NodeID: nodetest.VectorNode, Skip: 1}, {NodeID: nodeBID, After: "not-an-offset"}}})
	page := w.mergedPage([]string{}, 10, &cursor)
	if got := strings.Join(searchSubjects(page), "+"); got != "Report a1+Report b1+Report a2" || !page.BodySearch.StartsChain || page.NextCursor != nil {
		t.Fatalf("after a stale cursor %s %+v %v", got, page.BodySearch, page.NextCursor)
	}
}

// NodeOverview reads the chosen membership's Node only: its status, capabilities and catalog on that client's lane;
// a Node no client serves is node_unavailable.
func TestNodeOverviewReadsTheChosenMembershipsNode(t *testing.T) {
	w := newTwoNodeWorld(t)
	w.startStoppedClients(laneAccount, laneAccountB)
	response := w.submit(map[string]any{"kind": "NodeOverview", "nodeID": strings.ToUpper(nodeBID)})
	if !response.Ok || response.Result.NodeOverviewResult == nil {
		t.Fatalf("NodeOverview = %+v", response.Error)
	}
	overview := response.Result.NodeOverviewResult
	if overview.NodeID != nodeBID || overview.NodeAccountID != laneAccountB {
		t.Fatalf("overview names %s %s", overview.NodeID, overview.NodeAccountID)
	}
	for name, read := range map[string]api.NodeOverviewRead{"status": overview.Status, "capabilities": overview.Capabilities, "mailAccounts": overview.MailAccounts} {
		// An answer of any status is an answer (nodetest's Node without features answers capabilities 404).
		if read.Failure != nil || read.Status == nil || read.Body == nil || (name != "capabilities" && (*read.Status != 200 || *read.Body == "")) {
			t.Fatalf("%s = %+v", name, read)
		}
	}
	// Each stopped client's start-time work can be parked on its lane's custody lease and reach its own Node after
	// the counts were cleared, so either Node may see one more of these reads (status, capabilities and mail
	// accounts are all start-time reads). The overview reads Node B: B answers each at least once, A at most once.
	for _, path := range []string{"/v1/status", "/v1/capabilities", "/v1/mail/accounts"} {
		if b, a := w.nodeB.Count(path), w.node.Count(path); b < 1 || b > 2 || a > 1 {
			t.Fatalf("%s: Node A %d, Node B %d", path, w.node.Count(path), w.nodeB.Count(path))
		}
	}
	// One route failing is that part's failure only.
	w.nodeB.SetHealthy(false)
	response = w.submit(map[string]any{"kind": "NodeOverview", "nodeID": nodeBID})
	if !response.Ok || response.Result.NodeOverviewResult.Status.Failure == nil {
		t.Fatalf("Node B away = %+v %+v", response.Error, response.Result.NodeOverviewResult)
	}
	response = w.submit(map[string]any{"kind": "NodeOverview", "nodeID": "40000000-0000-4000-8000-000000000999"})
	if response.Ok || response.Error.Code != api.CoreErrorCodeNodeUnavailable {
		t.Fatalf("a Node no client serves = %+v", response)
	}
}
