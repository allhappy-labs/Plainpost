package mirror

import (
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Scroll past the window (phase 2): PageOlder loads a windowed account's folder below the window a page at a time.
// The vectors (mirror-pass-v1 paging-*) pin the requests and commits; these cover the paging record, the edges the
// lists read and the window's bookkeeping.

// windowedSeries is a windowed account (window 4, pages of 3) whose INBOX holds b000 (newest) … b009, bootstrapped:
// the device holds b000…b003.
func windowedSeries(t *testing.T) (*scenario, map[string]int) {
	t.Helper()
	s := newScenario(t, scenarioOptions{pageSize: 3, window: intPtr(4)})
	commits := observeCommits(s)
	addSeries(s, 10)
	s.flipToNode(0)
	s.untilBootstrapped(0)
	eq(t, s.messageCount(), 4, "messages in the window")
	return s, commits
}

func (s *scenario) pageOlder(path string) PageOlderResult {
	s.t.Helper()
	result, err := s.mirror.PageOlder(s.ctx, s.accounts[0], path)
	if err != nil {
		s.t.Fatalf("page older: %v", err)
	}
	return result
}

func (s *scenario) paging() *sqlite.NodeMirrorPaging {
	s.t.Helper()
	paging, err := s.db.NodeMirrorPaging(s.ctx, s.accounts[0])
	if err != nil {
		s.t.Fatal(err)
	}
	return paging
}

func (s *scenario) listedCount() int {
	s.t.Helper()
	count, err := s.db.NodeMirrorListedCount(s.ctx, s.accounts[0])
	if err != nil {
		s.t.Fatal(err)
	}
	return count
}

func (s *scenario) edges(paths ...string) []sqlite.OlderMailEdge {
	s.t.Helper()
	folders := make([]sqlite.AccountFolder, len(paths))
	for i, path := range paths {
		folders[i] = sqlite.AccountFolder{AccountID: s.accounts[0], Path: path}
	}
	edges, err := s.db.OlderMailEdges(s.ctx, folders)
	if err != nil {
		s.t.Fatal(err)
	}
	return edges
}

func hourCut(hoursBefore int) float64 {
	return float64(scenarioStart.Add(-time.Duration(hoursBefore) * time.Hour).Unix())
}

func TestPagingLoadsAFoldersOlderMailBelowTheWindow(t *testing.T) {
	s, commits := windowedSeries(t)
	paging := s.paging()
	if paging == nil || paging.Floor == nil || paging.Floor.MessageID != "b003" {
		t.Fatalf("the window's floor = %+v; want b003", paging)
	}

	// A Node without the route: nothing is read, and the lists don't wait on it.
	s.node.ClearRequests()
	eq(t, s.pageOlder("INBOX"), PageOlderResult{Unsupported: true}, "an older Node")
	eq(t, s.count("POST /v1/mail/mailbox-page"), 0, "mailbox pages asked of an older Node")
	if _, err := s.db.SetNodeFeatures(s.ctx, s.nodeID, []string{}); err != nil {
		t.Fatal(err)
	}
	eq(t, len(s.edges("INBOX")), 0, "edges on an older Node")

	s.node.SetMailboxPages(true)
	if _, err := s.db.SetNodeFeatures(s.ctx, s.nodeID, []string{sqlite.NodeMailboxPagesFeature}); err != nil {
		t.Fatal(err)
	}
	edges := s.edges("INBOX", "Archive")
	eq(t, len(edges), 2, "edges at the floor")
	eq(t, edges[0].Cut, hourCut(3), "the Inbox's cut at the floor")

	eq(t, s.pageOlder("INBOX"), PageOlderResult{Loaded: 3}, "the first page")
	for _, id := range []string{"b004", "b005", "b006"} {
		if s.linked(0, id) == "" {
			t.Fatalf("%s isn't mirrored", id)
		}
		eq(t, commits[id], 1, id+" commits")
	}
	eq(t, s.listedCount(), 4, "the window's listed count after paging")
	edges = s.edges("INBOX", "Archive")
	eq(t, edges[0].Cut, hourCut(6), "the Inbox's cut after a page")
	eq(t, edges[1].Cut, hourCut(3), "another folder stays at the floor")

	eq(t, s.pageOlder("INBOX"), PageOlderResult{Loaded: 3, Exhausted: true}, "the last page")
	eq(t, len(s.edges("INBOX")), 0, "edges of a whole Inbox")
	eq(t, s.pageOlder("INBOX"), PageOlderResult{Closed: true, Exhausted: true}, "a whole folder")
	eq(t, s.messageCount(), 10, "messages after paging")

	// The window is still full: an idle pass fetches nothing more and commits nothing again.
	s.node.ClearRequests()
	s.pass()
	eq(t, s.count("POST /v1/mail/snapshot"), 0, "snapshot pages after paging")
	for id, count := range commits {
		eq(t, count, 1, id+" commits after a pass")
	}
}

// A search hit below the window neither fills the window nor lowers its floor (the design's window bookkeeping), and
// paging past it only moves the edge.
func TestPagingPastASearchHitOnlyMovesTheEdge(t *testing.T) {
	s, commits := windowedSeries(t)
	s.node.SetMailboxPages(true)
	floorCount, floorAt, err := s.db.NodeMirrorWindow(s.ctx, s.accounts[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.mirror.MirrorSearchHits(s.ctx, []string{"b005", "b008"}, s.accounts[0]); err != nil {
		t.Fatal(err)
	}
	eq(t, s.listedCount(), 4, "listed count after search hits")
	count, at, err := s.db.NodeMirrorWindow(s.ctx, s.accounts[0])
	if err != nil {
		t.Fatal(err)
	}
	eq(t, count, floorCount, "window count after search hits")
	eq(t, *at, *floorAt, "window floor after search hits")

	// A change to a message older than the window, newer than the hits, stays out.
	s.node.Touch("b007")
	s.pass()
	eq(t, s.linked(0, "b007"), "", "an old message changed on the Node")

	eq(t, s.pageOlder("INBOX"), PageOlderResult{Loaded: 2}, "a page with a held hit")
	eq(t, commits["b005"], 1, "the held hit's commits")
	eq(t, s.paging().Folders["INBOX"].Horizon.MessageID, "b006", "the Inbox's horizon")
}

// A failed step is recorded on the folder (its lists answer failed) until one reads a page; a stale continuation
// reads below the edge again.
func TestPagingFailureAndStaleCursor(t *testing.T) {
	s, _ := windowedSeries(t)
	s.node.SetMailboxPages(true)
	if _, err := s.db.SetNodeFeatures(s.ctx, s.nodeID, []string{sqlite.NodeMailboxPagesFeature}); err != nil {
		t.Fatal(err)
	}
	s.node.FailRoute("/v1/mail/mailbox-page", nodetest.ProblemAnswer(nodetest.ProblemUnavailable, ""), 2) // a read is retried once
	if _, err := s.mirror.PageOlder(s.ctx, s.accounts[0], "INBOX"); !IsProblem(err, ProblemUnavailable) {
		t.Fatalf("a failed page = %v", err)
	}
	edges := s.edges("INBOX")
	if len(edges) != 1 || edges[0].FailedAt == nil || *edges[0].FailedAt != float64(scenarioStart.Unix()) {
		t.Fatalf("edges after a failure = %+v", edges)
	}
	eq(t, s.pageOlder("INBOX"), PageOlderResult{Loaded: 3}, "the page after a failure")
	edges = s.edges("INBOX")
	if len(edges) != 1 || edges[0].FailedAt != nil {
		t.Fatalf("edges after a page = %+v", edges)
	}
	if s.paging().Folders["INBOX"].Cursor == "" {
		t.Fatal("no continuation after a page")
	}

	s.node.FailRoute("/v1/mail/mailbox-page", nodetest.ProblemAnswer(nodetest.ProblemStaleCursor, ""), 1)
	s.node.ClearRequests()
	eq(t, s.pageOlder("INBOX"), PageOlderResult{Loaded: 3, Exhausted: true}, "the page after a stale continuation")
	eq(t, s.count("POST /v1/mail/mailbox-page"), 2, "mailbox pages read after a stale continuation")
}

// A window that isn't full holds the account whole: nothing to page.
func TestPagingAWholeAccountReadsNothing(t *testing.T) {
	s := newScenario(t, scenarioOptions{window: intPtr(4)})
	addSeries(s, 3)
	s.flipToNode(0)
	s.untilBootstrapped(0)
	s.node.SetMailboxPages(true)
	s.node.ClearRequests()
	eq(t, s.pageOlder("INBOX"), PageOlderResult{Closed: true}, "a whole account")
	eq(t, len(s.node.Requests()), 0, "requests")
}

// A snapshot an earlier build finished recorded no floor (nor, before #105, a backfill position): the next pass
// estimates one a day above the window's oldest send date, and paging from it meets only held mail before the older
// mail, which it then loads.
func TestPagingAfterAnEarlierBuildsSnapshotEstimatesTheFloor(t *testing.T) {
	s, commits := windowedSeries(t)
	s.node.SetMailboxPages(true)
	s.exec(`DELETE FROM core_store_meta WHERE key LIKE 'node_mirror.%'`)
	eq(t, s.pageOlder("INBOX"), PageOlderResult{Closed: true}, "no floor yet")
	s.pass()
	paging := s.paging()
	if paging == nil || paging.Floor == nil || paging.FloorSentAt == nil || *paging.FloorSentAt != hourCut(3) {
		t.Fatalf("estimated floor = %+v", paging)
	}
	eq(t, s.listedCount(), 4, "the window's listed count")
	// The estimate sits a day above b003: the window's messages come back first and only move the edge.
	for s.paging().Folders["INBOX"].Exhausted == false {
		s.pageOlder("INBOX")
	}
	eq(t, s.messageCount(), 10, "messages after paging")
	for id, count := range commits {
		eq(t, count, 1, id+" commits")
	}
}

// A provider that spells its Inbox "Inbox": the lists name it INBOX (the split tabs, All Inboxes) or as the folder is
// stored (an account's folder list), and the step asks the Node for the provider's spelling, so the page isn't empty
// and the folder isn't marked whole while the Node holds its older mail. Both spellings share one paging state.
func TestPagingAnInboxTheProviderSpellsInbox(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 3, window: intPtr(4)})
	for index := range 10 {
		id := fmt.Sprintf("b%03d", index)
		s.addSpec(nodetest.MessageSpec{ID: id, RFCMessageID: rfc("<" + id + "@example.test>"),
			Memberships: []nodetest.Membership{mb("Inbox", 7, uint32(10-index))},
			ReceivedAt:  scenarioStart.Add(-time.Duration(index) * time.Hour)})
	}
	s.flipToNode(0)
	s.untilBootstrapped(0)
	eq(t, s.messageCount(), 4, "messages in the window")
	s.node.SetMailboxPages(true)
	if _, err := s.db.SetNodeFeatures(s.ctx, s.nodeID, []string{sqlite.NodeMailboxPagesFeature}); err != nil {
		t.Fatal(err)
	}

	eq(t, s.pageOlder("INBOX"), PageOlderResult{Loaded: 3}, "the first page asked as INBOX")
	for _, path := range []string{"INBOX", "Inbox", "inbox"} {
		edges := s.edges(path)
		if len(edges) != 1 || edges[0].Cut != hourCut(6) {
			t.Fatalf("%s edges after a page = %+v", path, edges)
		}
	}
	eq(t, s.pageOlder("Inbox"), PageOlderResult{Loaded: 3, Exhausted: true}, "the last page asked as the folder")
	eq(t, len(s.edges("INBOX")), 0, "edges of a whole Inbox")
	eq(t, s.messageCount(), 10, "messages after paging")
}

// A window message whose Date is far before its arrival (1970, a sender's broken clock) says nothing about the
// window's floor: the floor's send date stays the window's own, so paged mail still stays out of the window's
// bookkeeping and the AI classification.
func TestPagingABadlyDatedWindowMessageLeavesTheFloor(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 3, window: intPtr(4)})
	for index := range 10 {
		id := fmt.Sprintf("b%03d", index)
		spec := nodetest.MessageSpec{ID: id, RFCMessageID: rfc("<" + id + "@example.test>"),
			Memberships: []nodetest.Membership{mb("INBOX", 7, uint32(10-index))},
			ReceivedAt:  scenarioStart.Add(-time.Duration(index) * time.Hour)}
		if index == 1 {
			spec.SentAt = new(time.Unix(86_400, 0))
		}
		s.addSpec(spec)
	}
	s.flipToNode(0)
	s.untilBootstrapped(0)
	// The window's floor is its oldest message by arrival, sent when it arrived; the 1970 Date doesn't lower it.
	paging := s.paging()
	if paging == nil || paging.Floor == nil || paging.FloorSentAt == nil {
		t.Fatalf("the window's floor = %+v", paging)
	}
	floorAt, _ := paging.Floor.Seconds()
	eq(t, *paging.FloorSentAt, floorAt, "the window floor's send date")
	floors, err := s.db.NodeWindowFloors(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, floors[s.accounts[0]], floorAt, "the AI classification's floor")

	s.node.SetMailboxPages(true)
	if _, err := s.db.SetNodeFeatures(s.ctx, s.nodeID, []string{sqlite.NodeMailboxPagesFeature}); err != nil {
		t.Fatal(err)
	}
	listed := s.listedCount()
	eq(t, s.pageOlder("INBOX"), PageOlderResult{Loaded: 3}, "a page")
	eq(t, s.listedCount(), listed, "the window's listed count after a page")
}
