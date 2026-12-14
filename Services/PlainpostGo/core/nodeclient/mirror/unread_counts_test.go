package mirror

// Port of Tests/PlainpostNodeMailModeTests/NodeMailMirrorUnreadCountsTests.swift: a windowed account's folders show
// the Node's unread count. Swift counts MailStoreChangeSignal posts for "a changed count refreshes the folders"; the
// core logs core_changes instead, so the tests count the change log's entries.

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

func addUnreadHistory(s *scenario, count int) {
	start := time.Unix(1_800_000_000, 0)
	for index := range count {
		id := "m" + itoa(index)
		s.addSpec(nodetest.MessageSpec{ID: id, RFCMessageID: rfc("<" + id + "@example.test>"),
			Memberships: []nodetest.Membership{mb("INBOX", 7, uint32(count-index))},
			ReceivedAt:  start.Add(time.Duration(-60*index) * time.Second)})
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func hasSuffix(s, suffix string) bool { return strings.HasSuffix(s, suffix) }

func unreadCounts(inbox int, archive *int) *nodetest.UnreadCounts {
	mailboxes := []nodetest.MailboxUnreadCount{{Path: "INBOX", Inbox: true, Unread: uint64(inbox)}}
	if archive != nil {
		mailboxes = append([]nodetest.MailboxUnreadCount{{Path: "Archive", Unread: uint64(*archive)}}, mailboxes...)
	}
	return &nodetest.UnreadCounts{Accounts: []nodetest.AccountUnreadCounts{{Logical: nodetest.AccountA, Mailboxes: mailboxes}}}
}

func (s *scenario) inboxUnread(index int) int {
	s.t.Helper()
	counts, err := s.db.FolderUnreadCounts(s.ctx, s.accounts[index])
	if err != nil {
		s.t.Fatal(err)
	}
	return counts["INBOX"]
}

func (s *scenario) changeCount() int {
	s.t.Helper()
	return int(s.rows(`SELECT COUNT(*) AS n FROM core_changes`)[0]["n"].(int64))
}

func TestAWindowedAccountShowsTheNodesUnreadCount(t *testing.T) {
	s := newScenario(t, scenarioOptions{window: intPtr(10)})
	s.flipToNode(0)
	addUnreadHistory(s, 30)
	s.node.SetUnreadCounts(unreadCounts(30, nil))
	signals := s.changeCount()

	s.pass()

	eq(t, s.messageCount(), 10, "the window still holds only the newest ten")
	eq(t, s.inboxUnread(0), 30, "inbox unread")
	if s.changeCount() <= signals {
		t.Fatal("no change logged")
	}

	// The Node's count moves on (mail read elsewhere): the next pass shows it.
	s.node.SetUnreadCounts(unreadCounts(21, nil))
	before := s.changeCount()
	s.pass()
	eq(t, s.inboxUnread(0), 21, "inbox unread after the Node's count moved")
	if s.changeCount() <= before {
		t.Fatal("a changed count refreshes the folders")
	}

	// A read that fails keeps the count stored before.
	s.node.FailUnreadCounts(10)
	s.pass()
	eq(t, s.inboxUnread(0), 21, "inbox unread after a failed read")
}

func TestACompleteHistoryAccountKeepsItsOwnCountAndNeverAsks(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	addUnreadHistory(s, 12)
	s.node.SetUnreadCounts(unreadCounts(99, nil))
	s.node.ClearRequests()

	s.pass()

	eq(t, s.inboxUnread(0), 12, "inbox unread")
	if s.anyRequest(func(r string) bool { return hasSuffix(r, "/v1/mail/unread-counts") || hasSuffix(r, "/v1/capabilities") }) {
		t.Fatalf("requests %v", s.node.Requests())
	}
}

func TestAnOlderNodeLeavesLocalCountsAndIsAskedOnce(t *testing.T) {
	s := newScenario(t, scenarioOptions{window: intPtr(10)})
	s.flipToNode(0)
	addUnreadHistory(s, 30)
	s.node.ClearRequests()

	s.pass()
	s.pass()

	eq(t, s.inboxUnread(0), 10, "inbox unread")
	eq(t, s.count("GET /v1/capabilities"), 1, "capability asks")
	eq(t, s.count("GET /v1/mail/unread-counts"), 0, "unread-count reads")
}

func (s *scenario) inboxConversations(index int, query string) int {
	s.t.Helper()
	count, err := s.db.UnreadConversationCount(s.ctx, "INBOX", store.OnlyAccounts(s.accounts[index]), query)
	if err != nil {
		s.t.Fatal(err)
	}
	// The split tabs' All tab is the same Inbox, so it counts the same conversations.
	tabs, err := s.db.SplitCounts(s.ctx, sqlite.TriageContext{
		Stored: sqlite.TriageParts{Splits: true, Overrides: true, Returns: true}, Now: time.Now(), Location: time.UTC,
	}, store.OnlyAccounts(s.accounts[index]), query, sqlite.SplitCountOverlay{})
	if err != nil {
		s.t.Fatal(err)
	}
	if all := tabs[len(tabs)-1]; all.Unread != count {
		s.t.Fatalf("the All tab counts %d, the Inbox %d (query %q)", all.Unread, count, query)
	}
	return count
}

// The Inbox counts conversations (the scroll-past-window design, decision 5): a windowed account's Inbox shows the
// Node's unread conversations, moved by what the device reads since, while its folders keep counting messages.
func TestAWindowedAccountsInboxShowsTheNodesUnreadConversations(t *testing.T) {
	s := newScenario(t, scenarioOptions{window: intPtr(10)})
	s.flipToNode(0)
	addUnreadHistory(s, 30)
	counts := unreadCounts(30, nil)
	conversations := uint64(18)
	counts.Accounts[0].Mailboxes[0].Conversations = &conversations
	s.node.SetUnreadCounts(counts)

	s.pass()

	eq(t, s.count("GET /v1/mail/unread-counts/conversations"), 1, "conversation count reads")
	eq(t, s.inboxConversations(0, ""), 18, "the Node's unread Inbox conversations")
	eq(t, s.inboxUnread(0), 30, "the Inbox folder's unread messages")
	eq(t, s.inboxConversations(0, "nothing matches this"), 0, "a search counts only what the device holds")
	parts, err := s.db.InboxNodeParts(s.ctx, store.AllAccounts())
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || parts[0].NodeID != strings.ToLower(s.nodeID) || parts[0].Conversations != 18 {
		t.Fatalf("the push badge's parts = %+v; want the Node's 18", parts)
	}

	// Read here: the count drops at once, before the Node hears of it.
	if err := s.db.ExecForTest(s.ctx, `UPDATE messages SET is_seen = 1 WHERE id = (SELECT id FROM messages ORDER BY id LIMIT 1)`); err != nil {
		t.Fatal(err)
	}
	eq(t, s.inboxConversations(0, ""), 17, "after a message read here")

	// An older Node, without the conversations: the Inbox counts what the device holds.
	s.node.SetUnreadCounts(unreadCounts(30, nil))
	s.pass()
	// The client still names the route its last capability list had: the Node's 404 sends it to the plain one.
	eq(t, s.count("GET /v1/mail/unread-counts")-s.count("GET /v1/mail/unread-counts/conversations"), 1, "plain count reads")
	eq(t, s.inboxConversations(0, ""), 9, "the device's own unread conversations")
	if parts, err := s.db.InboxNodeParts(s.ctx, store.AllAccounts()); err != nil || len(parts) != 0 {
		t.Fatalf("an older Node's parts = %+v, %v; want none (its pushes count messages)", parts, err)
	}
}

// Paged mail was in the Node's counts already: a page leaves the Inbox's message and conversation counts where they
// were (its unread mail joins the local baselines), and a message read here after it still lowers them.
func TestPagingOlderMailLeavesTheNodesCounts(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 3, window: intPtr(4)})
	addSeries(s, 10)
	s.node.SetMailboxPages(true)
	counts := unreadCounts(10, nil)
	conversations := uint64(10)
	counts.Accounts[0].Mailboxes[0].Conversations = &conversations
	s.node.SetUnreadCounts(counts)
	s.flipToNode(0)
	s.untilBootstrapped(0)
	s.pass()
	eq(t, s.inboxUnread(0), 10, "Inbox unread before paging")
	eq(t, s.inboxConversations(0, ""), 10, "Inbox conversations before paging")

	eq(t, s.pageOlder("INBOX"), PageOlderResult{Loaded: 3}, "a page")
	eq(t, s.messageCount(), 7, "messages after a page")
	eq(t, s.inboxUnread(0), 10, "Inbox unread after a page")
	eq(t, s.inboxConversations(0, ""), 10, "Inbox conversations after a page")

	paged := s.mustLinked(0, "b005")
	if err := s.db.ExecForTest(s.ctx, `UPDATE messages SET is_seen = 1 WHERE id = ?`, paged); err != nil {
		t.Fatal(err)
	}
	eq(t, s.inboxUnread(0), 9, "Inbox unread after a paged message is read here")
	eq(t, s.inboxConversations(0, ""), 9, "Inbox conversations after a paged message is read here")
}

// A pass refreshing the Node's counts while a page commits (another mirror of the same store: the search's runs the
// step, the pass lane's the counts) never counts the page's unread mail twice: the page's commit moves the local
// baselines in its own transaction, so the refresh sees the page either wholly before or wholly after.
func TestPagingRacingACountRefreshLeavesTheNodesCounts(t *testing.T) {
	s := newScenario(t, scenarioOptions{pageSize: 3, window: intPtr(4)})
	addSeries(s, 10)
	s.node.SetMailboxPages(true)
	counts := unreadCounts(10, nil)
	conversations := uint64(10)
	counts.Accounts[0].Mailboxes[0].Conversations = &conversations
	s.node.SetUnreadCounts(counts)
	s.flipToNode(0)
	s.untilBootstrapped(0)
	s.pass()
	eq(t, s.inboxUnread(0), 10, "Inbox unread before paging")

	pass := New(s.config)
	apply := s.mirror.applyPage
	refreshed := false
	s.mirror.applyPage = func(ctx context.Context, ops []json.RawMessage, options sqlite.MirrorPageOptions) ([]sqlite.OpOutcome, error) {
		outcomes, err := apply(ctx, ops, options)
		if err == nil && !refreshed {
			refreshed = true
			accounts, err := pass.nodeAccounts(ctx)
			if err != nil {
				t.Fatal(err)
			}
			pass.refreshUnreadCounts(ctx, accounts)
		}
		return outcomes, err
	}
	eq(t, s.pageOlder("INBOX"), PageOlderResult{Loaded: 3}, "a page")
	if !refreshed {
		t.Fatal("no refresh ran during the page")
	}
	eq(t, s.inboxUnread(0), 10, "Inbox unread after a page raced by a refresh")
	eq(t, s.inboxConversations(0, ""), 10, "Inbox conversations after a page raced by a refresh")
}
