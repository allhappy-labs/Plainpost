package mirror

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Device views page too (the scroll-past-window design's addendum): PageOlderView loads a view of a windowed account's
// mail below the view's edge a page at a time (POST /v1/mail/view-page).

// viewSeries is a windowed account (window 4, pages of 3) whose INBOX holds c000 (newest) … c011, c005, c006, c008 and
// c010 flagged (c001 too, in the window) and c007 a reply to c002, bootstrapped: the device holds c000…c003.
func viewSeries(t *testing.T) (*scenario, map[string]int) {
	t.Helper()
	s := newScenario(t, scenarioOptions{pageSize: 3, window: intPtr(4)})
	commits := observeCommits(s)
	for index := range 12 {
		id := fmt.Sprintf("c%03d", index)
		membership := mb("INBOX", 7, uint32(12-index))
		if slices.Contains([]int{1, 5, 6, 8, 10}, index) {
			membership.Flags = []string{"flagged"}
		}
		spec := nodetest.MessageSpec{ID: id, RFCMessageID: rfc("<" + id + "@example.test>"),
			Memberships: []nodetest.Membership{membership}, ReceivedAt: scenarioStart.Add(-time.Duration(index) * time.Hour)}
		if index == 7 {
			spec.InReplyTo = "<C002@example.test>"
		}
		s.addSpec(spec)
	}
	s.flipToNode(0)
	s.untilBootstrapped(0)
	eq(t, s.messageCount(), 4, "messages in the window")
	s.node.SetMailboxPages(true)
	return s, commits
}

func (s *scenario) pageOlderView(view sqlite.AccountFolder, filter mailmode.ViewFilter) PageOlderResult {
	s.t.Helper()
	result, err := s.mirror.PageOlderView(s.ctx, view, filter)
	if err != nil {
		s.t.Fatalf("page older view: %v", err)
	}
	return result
}

func (s *scenario) viewEdges(views ...sqlite.AccountFolder) []sqlite.OlderMailEdge {
	s.t.Helper()
	edges, err := s.db.OlderMailEdges(s.ctx, views)
	if err != nil {
		s.t.Fatal(err)
	}
	return edges
}

func TestPagingAViewLoadsItsOlderMailBelowTheWindow(t *testing.T) {
	s, commits := viewSeries(t)
	account := s.accounts[0]
	starred := sqlite.AccountFolder{AccountID: account, View: sqlite.ViewFlagged}
	flagged := mailmode.ViewFilter{Kind: mailmode.ViewFilterFlagged}

	// A Node without the view route: nothing is read, and the views don't wait on it.
	s.node.ClearRequests()
	eq(t, s.pageOlderView(starred, flagged), PageOlderResult{Unsupported: true}, "a Node without view pages")
	eq(t, s.count("POST /v1/mail/view-page"), 0, "view pages asked of an older Node")
	if _, err := s.db.SetNodeFeatures(s.ctx, s.nodeID, []string{sqlite.NodeMailboxPagesFeature}); err != nil {
		t.Fatal(err)
	}
	eq(t, len(s.viewEdges(starred)), 0, "view edges under a Node without view pages")

	s.node.SetViewPages(true)
	if _, err := s.db.SetNodeFeatures(s.ctx, s.nodeID, []string{sqlite.NodeMailboxPagesFeature, sqlite.NodeViewPagesFeature}); err != nil {
		t.Fatal(err)
	}
	edges := s.viewEdges(starred)
	if len(edges) != 1 || edges[0].Cut != hourCut(3) {
		t.Fatalf("the starred view's edges at the floor = %+v", edges)
	}
	eq(t, s.pageOlderView(starred, flagged), PageOlderResult{Loaded: 3}, "the first starred page")
	for _, id := range []string{"c005", "c006", "c008"} {
		eq(t, commits[id], 1, id+" commits")
	}
	eq(t, s.listedCount(), 4, "the window's listed count after a view page")
	eq(t, s.viewEdges(starred)[0].Cut, hourCut(8), "the starred view's cut after a page")
	eq(t, s.edges("INBOX")[0].Cut, hourCut(3), "the Inbox stays at the floor")
	eq(t, s.pageOlderView(starred, flagged), PageOlderResult{Loaded: 1, Exhausted: true}, "the last starred page")
	eq(t, len(s.viewEdges(starred)), 0, "edges of a whole starred view")
	eq(t, s.pageOlderView(starred, flagged), PageOlderResult{Closed: true, Exhausted: true}, "a whole view")

	// The folder's page meets the view's mail already linked: it only moves the edge.
	eq(t, s.pageOlder("INBOX"), PageOlderResult{Loaded: 1}, "the Inbox's page over starred mail")
	eq(t, commits["c005"], 1, "a starred message's commits after the folder's page")

	// A muted view's roots find a reply below the window.
	roots := mailmode.ViewFilterRoots([]string{"<c002@example.test>"})
	muted := sqlite.AccountFolder{AccountID: account, View: sqlite.MutedView(roots)}
	eq(t, s.viewEdges(muted)[0].Cut, hourCut(3), "the muted view's cut at the floor")
	eq(t, s.pageOlderView(muted, mailmode.ViewFilter{Kind: mailmode.ViewFilterThread, Roots: roots}),
		PageOlderResult{Loaded: 1, Exhausted: true}, "the muted page")
	if s.linked(0, "c007") == "" {
		t.Fatal("the muted reply isn't mirrored")
	}

	// An unseen view starts at its folder's edge (c006 now), not the floor.
	unseen := sqlite.AccountFolder{AccountID: account, Path: "INBOX", View: sqlite.ViewUnseen}
	eq(t, s.viewEdges(unseen)[0].Cut, hourCut(6), "the unseen view's cut at the folder's edge")
	eq(t, s.pageOlderView(unseen, mailmode.ViewFilter{Kind: mailmode.ViewFilterUnseen}), PageOlderResult{Loaded: 1}, "the unseen page")
	eq(t, s.viewEdges(unseen)[0].Cut, hourCut(9), "the unseen view's cut after a page")
	eq(t, s.edges("INBOX")[0].Cut, hourCut(6), "the Inbox after an unseen page")
	if paging := s.paging(); paging.Views["unseen:INBOX"].Cursor == "" || paging.Folders["INBOX"].Horizon.MessageID != "c006" {
		t.Fatalf("the paging record = %+v", paging)
	}
}

// A failed view step is recorded on the view until one reads a page; a stale continuation reads below the edge again.
func TestPagingAViewFailureAndStaleCursor(t *testing.T) {
	s, _ := viewSeries(t)
	s.node.SetViewPages(true)
	if _, err := s.db.SetNodeFeatures(s.ctx, s.nodeID, []string{sqlite.NodeMailboxPagesFeature, sqlite.NodeViewPagesFeature}); err != nil {
		t.Fatal(err)
	}
	unseen := sqlite.AccountFolder{AccountID: s.accounts[0], Path: "INBOX", View: sqlite.ViewUnseen}
	filter := mailmode.ViewFilter{Kind: mailmode.ViewFilterUnseen}
	s.node.FailRoute("/v1/mail/view-page", nodetest.ProblemAnswer(nodetest.ProblemUnavailable, ""), 2) // a read is retried once
	if _, err := s.mirror.PageOlderView(s.ctx, unseen, filter); !IsProblem(err, ProblemUnavailable) {
		t.Fatalf("a failed view page = %v", err)
	}
	if edges := s.viewEdges(unseen); len(edges) != 1 || edges[0].FailedAt == nil {
		t.Fatalf("view edges after a failure = %+v", edges)
	}
	if edges := s.edges("INBOX"); edges[0].FailedAt != nil {
		t.Fatalf("the folder beside a failed view = %+v", edges)
	}
	eq(t, s.pageOlderView(unseen, filter), PageOlderResult{Loaded: 3}, "the page after a failure")
	if edges := s.viewEdges(unseen); edges[0].FailedAt != nil {
		t.Fatalf("view edges after a page = %+v", edges)
	}
	s.node.FailRoute("/v1/mail/view-page", nodetest.ProblemAnswer(nodetest.ProblemStaleCursor, ""), 1)
	s.node.ClearRequests()
	eq(t, s.pageOlderView(unseen, filter), PageOlderResult{Loaded: 3}, "the page after a stale continuation")
	eq(t, s.count("POST /v1/mail/view-page"), 2, "view pages read after a stale continuation")
}
