package search

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/mirror"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The ports of Swift's DeviceNodeProviderSearchTests (9, names kept): one search v2 chain on the Node over the
// scope's accounts in node mode, its hits mapped to (or first mirrored into) this device's mail. The Node is
// nodetest's over the real lane session and mirror client; scripted /v1/search answers stand in for Swift's
// ProviderSearchNode, and the mirror is the core's own, recorded (HitMirror's role).

const (
	accNode     = "acc-node"
	accFallback = "acc-fallback"
	accSecond   = "acc-second"
	accDirect   = "acc-direct"
	nodeAccount = "node-account"
)

var (
	nodeLogical     = nodetest.AccountLogical(0)
	fallbackLogical = nodetest.AccountLogical(1)
	secondLogical   = nodetest.AccountLogical(2)
)

type harness struct {
	t       testing.TB
	ctx     context.Context
	db      *sqlite.DB
	node    *nodetest.Node
	clock   *nodetest.Clock
	session nodeclient.Session
	mirror  *mirror.Mirror
	rec     *recordingMirror
	hosted  bool
}

type mirrorCall struct {
	accountID string
	ids       []string
}

// recordingMirror records each MirrorSearchHits call; fails makes every call fail (HitMirror's `fails`).
type recordingMirror struct {
	inner Mirror
	mu    sync.Mutex
	calls []mirrorCall
	fails bool
}

func (r *recordingMirror) MirrorSearchHits(ctx context.Context, ids []string, accountID string) (map[string]string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, mirrorCall{accountID, slices.Clone(ids)})
	fails := r.fails
	r.mu.Unlock()
	if fails {
		return nil, errors.New("network connection lost")
	}
	return r.inner.MirrorSearchHits(ctx, ids, accountID)
}

func (r *recordingMirror) recorded() []mirrorCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func newHarness(t testing.TB, second bool) *harness {
	t.Helper()
	ctx := context.Background()
	clock := nodetest.NewClock(time.Unix(1_800_000_000, 0).UTC())
	node := nodetest.New(t, nodetest.Config{Clock: clock})
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{7}))
	custody.Enroll(nodeAccount, nodetest.LaneEnrollment(1))
	nodeID, err := identity.ParseDeviceID(nodetest.VectorNode)
	if err != nil {
		t.Fatal(err)
	}
	lane := nodetest.NewLane(node, custody, clock, nodeID)
	t.Cleanup(func() { _ = lane.Close() })
	db, err := sqlite.Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &harness{t: t, ctx: ctx, db: db, node: node, clock: clock, hosted: true}
	h.source(accNode, "node", nodeLogical)
	h.source(accFallback, "fallback", fallbackLogical)
	h.exec(`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES (?, 'direct', 1, 0)`, accDirect)
	if second {
		h.source(accSecond, "node", secondLogical)
	}
	session, err := lane.Session(ctx, accNode, nodeAccount)
	if err != nil {
		t.Fatal(err)
	}
	h.session = session
	h.mirror = mirror.New(mirror.Config{Store: db, NodeID: nodetest.VectorNode, Client: mirror.NewClient(session), Clock: clock})
	h.rec = &recordingMirror{inner: h.mirror}
	return h
}

func (h *harness) exec(query string, args ...any) {
	h.t.Helper()
	if err := h.db.ExecForTest(h.ctx, query, args...); err != nil {
		h.t.Fatalf("exec %q: %v", query, err)
	}
}

func (h *harness) source(account, mode string, logical identity.LogicalMailboxID) {
	h.t.Helper()
	key, _ := mailmode.EncodeLogicalMailboxIDV1(logical)
	h.exec(`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
		VALUES (?, 'node_backed', ?, ?, ?, ?, 1, 0)`, account, mode, nodetest.VectorNode, key, account+"@example.test")
}

// serve puts message id on the Node for logical (not in any delta: only a search hit mirrors it).
func (h *harness) serve(id string, logical identity.LogicalMailboxID, subject string) {
	rfc := "<" + id + "@example.test>"
	h.node.AddMessage(nodetest.MessageSpec{ID: id, RFCMessageID: &rfc, Logical: &logical, Subject: subject, Unpublished: true,
		Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(100 + len(h.node.Requests()))}}})
}

// commit is the Swift test's commit(nodeMessageID:…): the device holds id for account, mirrored before the search.
func (h *harness) commit(account string, logical identity.LogicalMailboxID, id, subject string) string {
	h.t.Helper()
	h.serve(id, logical, subject)
	mapped, err := h.mirror.MirrorSearchHits(h.ctx, []string{id}, account)
	if err != nil || mapped[id] == "" {
		h.t.Fatalf("commit %s: %v %v", id, mapped, err)
	}
	return mapped[id]
}

func (h *harness) linked(account, id string) string {
	h.t.Helper()
	local, err := h.db.NodeMirrorLinkedMessage(h.ctx, account, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return local
}

func message(id string) mailmode.Message {
	sent := "2025-03-02T09:00:00Z"
	text := "Body"
	return mailmode.Message{Attachments: []mailmode.Attachment{}, BCC: []mailmode.Address{}, CC: []mailmode.Address{},
		ConversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", Flags: []string{},
		From: []mailmode.Address{{DisplayName: "Sender", Mailbox: "sender@example.test"}}, HTMLBody: mailmode.Body{State: mailmode.BodyAbsent},
		ID: id, InReplyTo: []string{}, Labels: []string{}, ReceivedAt: "2025-03-02T09:00:00Z", References: []string{},
		ReplyTo: []mailmode.Address{}, SentAt: &sent, Subject: "Lighthouse " + id, TextBody: mailmode.Body{State: mailmode.BodyComplete, Value: &text},
		ThreadID: "thread-" + id, To: []mailmode.Address{}}
}

func ptr[T any](v T) *T { return &v }

// page scripts the next /v1/search answer (ProviderSearchNode.Answer.page); owners nil: every hit is acc-node's.
func (h *harness) page(ids []string, next string, bodySearched bool, owners []identity.LogicalMailboxID) {
	h.t.Helper()
	if owners == nil {
		owners = []identity.LogicalMailboxID{}
		for range ids {
			owners = append(owners, nodeLogical)
		}
	}
	messages := make([]mailmode.Message, len(ids))
	for i, id := range ids {
		messages[i] = message(id)
	}
	body, err := wire.EncodeSearchPageV2(wire.SearchPage{Messages: messages, NextCursor: next, Owners: owners, Revision: "1", BodySearched: bodySearched})
	if err != nil {
		h.t.Fatal(err)
	}
	h.node.FailRoute(wire.SearchPath, nodetest.Answer{Status: 200, Body: body}, 1)
}

func (h *harness) problem(category string) {
	h.node.FailRoute(wire.SearchPath, nodetest.ProblemAnswer(category, ""), 1)
}

// sent is the decoded /v1/search requests the Node received.
func (h *harness) sent() []wire.SearchRequest {
	h.t.Helper()
	var out []wire.SearchRequest
	for _, arrival := range h.node.Arrivals() {
		if arrival.Path != wire.SearchPath || !arrival.Reached {
			continue
		}
		request, err := wire.DecodeSearchRequestV2(arrival.Body)
		if err != nil {
			h.t.Fatalf("search request: %v", err)
		}
		out = append(out, request)
	}
	return out
}

func (h *harness) search() Search {
	client := mirror.NewClient(h.session)
	return Search{Store: h.db, Node: client, Mirror: h.rec, AtProvider: func(context.Context) bool { return h.hosted }}
}

func (h *harness) run(request Request) Page {
	h.t.Helper()
	if request.Limit == 0 {
		request.Limit = 50
	}
	if request.Mode == "" {
		request.Mode = sqlite.SearchConversations
	}
	accounts, err := Accounts(h.ctx, h.db, request.Scope)
	if err != nil {
		h.t.Fatal(err)
	}
	page, err := h.search().Page(h.ctx, OnNode(accounts, nodetest.VectorNode), request)
	if err != nil {
		h.t.Fatalf("page: %v", err)
	}
	return page
}

func (h *harness) providerAccounts(scope sqlite.SearchScope) []string {
	h.t.Helper()
	accounts, err := Accounts(h.ctx, h.db, scope)
	if err != nil {
		h.t.Fatal(err)
	}
	return IDs(accounts)
}

func hitMessageIDs(page Page) []string {
	var out []string
	for _, hit := range page.Hits {
		if hit.Message != nil {
			out = append(out, hit.Message.MessageID)
		} else {
			out = append(out, hit.Conversation.BestMatchingMessageID)
		}
	}
	return out
}

func hitAccountIDs(page Page) []string {
	var out []string
	for _, hit := range page.Hits {
		if hit.Message != nil {
			out = append(out, hit.Message.AccountID)
		} else {
			out = append(out, hit.Conversation.AccountID)
		}
	}
	return out
}

func eqList[T comparable](t testing.TB, got, want []T, what string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func cursor(v string) *string { return &v }

func TestNoProviderPhaseWithoutANodeAccountInNodeMode(t *testing.T) {
	h := newHarness(t, false)
	onlyOthers := sqlite.SearchScope{AccountIDs: []string{accDirect, accFallback}}
	eqList(t, h.providerAccounts(onlyOthers), nil, "accounts")
	eqList(t, h.providerAccounts(sqlite.SearchScope{MailboxIDs: []string{"mb-1"}}), nil, "the Node searches whole accounts, never one folder")
	page := h.run(Request{Query: "lighthouse", Scope: onlyOthers})
	if len(page.Hits) != 0 || page.NextCursor != nil || page.BodySearch.BodySearched {
		t.Fatalf("page %+v", page)
	}
	if n := h.node.Count(wire.SearchPath); n != 0 {
		t.Fatalf("%d search requests, want none", n)
	}
}

func TestOnlyNodeAccountsInNodeModeAreSearched(t *testing.T) {
	h := newHarness(t, false)
	h.page(nil, "", true, nil)
	eqList(t, h.providerAccounts(sqlite.SearchScope{}), []string{accNode}, "accounts")

	page := h.run(Request{Query: "lighthouse"})
	sent := h.sent()
	if len(sent) != 1 || !slices.Equal(sent[0].LogicalMailboxIDs, []identity.LogicalMailboxID{nodeLogical}) || sent[0].Query != "lighthouse" {
		t.Fatalf("sent %+v", sent)
	}
	want := BodySearch{BodySearched: true, StartsChain: true, AccountIDs: []string{accNode}, AtProvider: true}
	if !bodySearchEqual(page.BodySearch, want) || page.NextCursor != nil {
		t.Fatalf("body search %+v, cursor %v", page.BodySearch, page.NextCursor)
	}
}

func TestHitsMapToTheDevicesMessagesAndMissingOnesAreMirroredFirst(t *testing.T) {
	h := newHarness(t, false)
	held := h.commit(accNode, nodeLogical, "n1", "Held")
	h.serve("n2", nodeLogical, "Mirrored n2")
	h.page([]string{"n1", "n2", "n3"}, "c1", true, nil)

	page := h.run(Request{Query: "lighthouse", Mode: sqlite.SearchMessages})

	calls := h.rec.recorded()
	if len(calls) != 1 || !slices.Equal(calls[0].ids, []string{"n2", "n3"}) {
		t.Fatalf("calls %+v: one call for the messages the device doesn't hold", calls)
	}
	mirrored := h.linked(accNode, "n2")
	if mirrored == "" {
		t.Fatal("n2 not mirrored")
	}
	eqList(t, hitMessageIDs(page), []string{held, mirrored}, "page order; the unmapped n3 is left out")
	first := page.Hits[0].Message
	if first == nil || first.AccountID != accNode || first.Subject != "Held" {
		t.Fatalf("first hit %+v", page.Hits[0])
	}
	if page.NextCursor == nil || *page.NextCursor != "c1" || !page.BodySearch.StartsChain {
		t.Fatalf("cursor %v, body search %+v", page.NextCursor, page.BodySearch)
	}
}

// A hit the device couldn't mirror is left out, so the page doesn't claim it searched everything: the note then
// says to search again later.
func TestAFailedMirrorMakesThePageNotSearched(t *testing.T) {
	h := newHarness(t, false)
	held := h.commit(accNode, nodeLogical, "n1", "Held")
	h.serve("n2", nodeLogical, "Mirrored n2")
	h.page([]string{"n1", "n2"}, "", true, nil)
	h.rec.fails = true
	page := h.run(Request{Query: "lighthouse", Mode: sqlite.SearchMessages})
	eqList(t, hitMessageIDs(page), []string{held}, "the held hit still shows")
	if page.BodySearch.BodySearched {
		t.Fatal("bodySearched after a failed mirror")
	}
	calls := h.rec.recorded()
	if len(calls) != 1 || !slices.Equal(calls[0].ids, []string{"n2"}) {
		t.Fatalf("calls %+v", calls)
	}
}

// The hit's account answered and held nothing for it: dropping it changes nothing.
func TestAHitNoAccountHoldsIsDroppedWithoutChangingBodySearched(t *testing.T) {
	h := newHarness(t, false)
	h.page([]string{"gone"}, "", true, nil)
	page := h.run(Request{Query: "lighthouse"})
	if len(page.Hits) != 0 || !page.BodySearch.BodySearched {
		t.Fatalf("page %+v", page)
	}
}

// Each hit names its account: it's looked up and mirrored in that account only, never in the other searched ones,
// and a hit of an account that wasn't searched is left out, so the page doesn't claim it searched everything.
func TestEachHitIsMirroredIntoItsOwnAccountOnly(t *testing.T) {
	h := newHarness(t, true)
	held := h.commit(accNode, nodeLogical, "n1", "Held")
	// Held by the first account, but the page says the second owns it.
	h.commit(accNode, nodeLogical, "n4", "Elsewhere")
	h.serve("n2", secondLogical, "Mirrored n2")
	h.serve("n3", nodeLogical, "Mirrored n3")
	h.serve("x", fallbackLogical, "Mirrored x")
	h.node.ClearRequests()
	h.page([]string{"n1", "n2", "n3", "n4", "x"}, "", true,
		[]identity.LogicalMailboxID{nodeLogical, secondLogical, nodeLogical, secondLogical, fallbackLogical})

	page := h.run(Request{Query: "lighthouse", Mode: sqlite.SearchMessages})

	sent := h.sent()
	if len(sent) != 1 || !slices.Equal(sent[0].LogicalMailboxIDs, wire.SortLogicalMailboxIDs([]identity.LogicalMailboxID{nodeLogical, secondLogical})) {
		t.Fatalf("sent %+v", sent)
	}
	calls := h.rec.recorded()
	if len(calls) != 2 || calls[0].accountID != accSecond || calls[1].accountID != accNode {
		t.Fatalf("calls %+v: one call per account, in page order", calls)
	}
	eqList(t, calls[0].ids, []string{"n2", "n4"}, "the second account's call")
	eqList(t, calls[1].ids, []string{"n3"}, "the first account's call (n1 is held; x wasn't searched)")
	n2, n3 := h.linked(accSecond, "n2"), h.linked(accNode, "n3")
	if n2 == "" || n3 == "" {
		t.Fatalf("n2 %q n3 %q", n2, n3)
	}
	eqList(t, hitMessageIDs(page), []string{held, n2, n3}, "hits")
	eqList(t, hitAccountIDs(page), []string{accNode, accSecond, accNode}, "hit accounts")
	if page.BodySearch.BodySearched {
		t.Fatal("x was dropped for an owner that wasn't searched")
	}
}

// A Node ID alone is not a local account identity: both owners can hold a copy.
func TestSameNodeMessageInTwoAccountsKeepsBothOwners(t *testing.T) {
	h := newHarness(t, true)
	first := h.commit(accNode, nodeLogical, "shared", "First copy")
	second := h.commit(accSecond, secondLogical, "shared", "Second copy")
	h.page([]string{"shared", "shared"}, "", true, []identity.LogicalMailboxID{nodeLogical, secondLogical})
	page := h.run(Request{Query: "lighthouse", Mode: sqlite.SearchMessages})
	eqList(t, hitAccountIDs(page), []string{accNode, accSecond}, "each hit keeps its owner")
	eqList(t, hitMessageIDs(page), []string{first, second}, "each account's local copy")
}

func TestHitsOfSearchedAccountsKeepBodySearched(t *testing.T) {
	h := newHarness(t, true)
	h.serve("n1", nodeLogical, "Mirrored n1")
	h.serve("n2", secondLogical, "Mirrored n2")
	h.page([]string{"n1", "n2"}, "", true, []identity.LogicalMailboxID{nodeLogical, secondLogical})
	page := h.run(Request{Query: "lighthouse", Mode: sqlite.SearchMessages})
	eqList(t, hitAccountIDs(page), []string{accNode, accSecond}, "hit accounts")
	if !page.BodySearch.BodySearched {
		t.Fatal("bodySearched")
	}
}

func TestAStaleCursorRestartsTheChainOnce(t *testing.T) {
	h := newHarness(t, false)
	h.problem("stale_cursor")
	h.page(nil, "", true, nil)
	page := h.run(Request{Query: "lighthouse", Cursor: cursor("c1")})
	var after []string
	for _, request := range h.sent() {
		after = append(after, request.After)
	}
	eqList(t, after, []string{"c1", ""}, "after")
	if !page.BodySearch.StartsChain || !page.BodySearch.BodySearched {
		t.Fatalf("body search %+v", page.BodySearch)
	}
}

func TestAFailedProviderPageEndsThePhaseAsNotSearched(t *testing.T) {
	for name, script := range map[string]func(h *harness){
		"transport failure": func(h *harness) {
			h.node.FailRoute(wire.SearchPath, nodetest.Answer{Fail: nodetest.FailAfterDispatch}, 2)
		},
		"unreachable": func(h *harness) {
			h.node.FailRoute(wire.SearchPath, nodetest.Answer{Fail: nodetest.FailUnreachable}, 2)
		},
		"stale twice": func(h *harness) { h.problem("stale_cursor"); h.problem("stale_cursor") },
		"unavailable": func(h *harness) { h.problem("unavailable"); h.problem("unavailable") },
		"malformed page": func(h *harness) {
			h.node.FailRoute(wire.SearchPath, nodetest.Answer{Status: 200, Body: []byte(`{}`)}, 1)
		},
		"unauthorized":      func(h *harness) { h.problem("unauthorized") },
		"not found (older)": func(h *harness) { h.node.FailRoute(wire.SearchPath, nodetest.Answer{Status: 404}, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, false)
			script(h)
			page := h.run(Request{Query: "lighthouse", Cursor: cursor("c1")})
			if len(page.Hits) != 0 || page.NextCursor != nil || page.BodySearch.BodySearched {
				t.Fatalf("page %+v: want a last page, not searched", page)
			}
		})
	}
}

// MARK: - Beyond the Swift scenarios

// A blank query searches everything on the Node ("*"), and AtProvider is the Node's hosted.v1 listing.
func TestABlankQueryAsksForEverythingAndAtProviderFollowsTheNode(t *testing.T) {
	h := newHarness(t, false)
	h.hosted = false
	h.page(nil, "", false, nil)
	page := h.run(Request{Query: "  \t"})
	if sent := h.sent(); len(sent) != 1 || sent[0].Query != "*" {
		t.Fatalf("sent %+v", sent)
	}
	if page.BodySearch.AtProvider || page.BodySearch.BodySearched {
		t.Fatalf("body search %+v", page.BodySearch)
	}
}

// Conversations mode rows are NodeSearchHitMapping's conversation rows.
func TestConversationRowsAreOneMessageConversations(t *testing.T) {
	h := newHarness(t, false)
	held := h.commit(accNode, nodeLogical, "n1", "Held")
	h.page([]string{"n1"}, "", true, nil)
	page := h.run(Request{Query: "lighthouse", Mode: sqlite.SearchConversations})
	if len(page.Hits) != 1 || page.Hits[0].Conversation == nil {
		t.Fatalf("hits %+v", page.Hits)
	}
	c := page.Hits[0].Conversation
	if c.BestMatchingMessageID != held || c.MatchingMessageCount != 1 || c.TotalMessageCount != 1 || c.UnreadMessageCount != 1 ||
		c.StableID != sqlite.StableThreadIdentity(accNode, c.ThreadID) || c.Subject != "Held" {
		t.Fatalf("conversation %+v", c)
	}
}

// A search the host cancels ends within 50 ms while the Node holds it (the gate's cancellation bound).
func TestCancellingASearchHeldByTheNodeEndsItWithin50ms(t *testing.T) {
	h := newHarness(t, false)
	gate := h.node.Hold(wire.SearchPath)
	defer gate.Release()
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan error, 1)
	accounts, _ := Accounts(h.ctx, h.db, sqlite.SearchScope{})
	go func() {
		_, err := h.search().Page(ctx, accounts, Request{Query: "lighthouse", Mode: sqlite.SearchMessages, Limit: 50})
		done <- err
	}()
	select {
	case <-gate.Arrived():
	case <-time.After(10 * time.Second):
		t.Fatal("the search never reached the Node")
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
			t.Fatalf("cancelled after %v, want ≤ 50 ms", elapsed)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err %v, want cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled search kept running")
	}
}

// A cancellation while mirroring hits ends the page with the cancellation, never a page.
func TestCancellationDuringMirroringFailsThePage(t *testing.T) {
	h := newHarness(t, false)
	h.serve("n2", nodeLogical, "Mirrored n2")
	h.page([]string{"n2"}, "", true, nil)
	ctx, cancel := context.WithCancel(h.ctx)
	s := h.search()
	s.Mirror = cancellingMirror{cancel}
	accounts, _ := Accounts(h.ctx, h.db, sqlite.SearchScope{})
	if _, err := s.Page(ctx, accounts, Request{Query: "lighthouse", Mode: sqlite.SearchMessages, Limit: 50}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want cancellation", err)
	}
}

type cancellingMirror struct{ cancel context.CancelFunc }

func (m cancellingMirror) MirrorSearchHits(ctx context.Context, _ []string, _ string) (map[string]string, error) {
	m.cancel()
	return nil, ctx.Err()
}

// failingSummaries is the store with every MessageSummaries read failing with err (issue #14).
type failingSummaries struct {
	*sqlite.DB
	err error
}

func (f failingSummaries) MessageSummaries(context.Context, []string) ([]store.MessageSummary, error) {
	return nil, f.err
}

// A store that can't read the hits' messages fails the page: the person hears the search failed, not that the Node
// found nothing (issue #14). Before, every hit was dropped and the page answered as searched.
func TestAFailedSummaryReadFailsThePage(t *testing.T) {
	h := newHarness(t, false)
	h.commit(accNode, nodeLogical, "n1", "Held")
	h.page([]string{"n1"}, "", true, nil)
	broken := errors.New("disk I/O error")
	s := h.search()
	s.Store = failingSummaries{DB: h.db, err: broken}
	accounts, _ := Accounts(h.ctx, h.db, sqlite.SearchScope{})
	page, err := s.Page(h.ctx, accounts, Request{Query: "lighthouse", Mode: sqlite.SearchMessages, Limit: 50})
	if !errors.Is(err, broken) {
		t.Fatalf("page %+v, err %v: want the store's failure", page, err)
	}
}

// Rows past the read's reply budget stay ReplyTooLargeError, so the core answers reply_too_large (as knowledge search
// does), not a failure without a cause or an empty page.
func TestASummaryReadOverTheReplyBudgetIsReplyTooLarge(t *testing.T) {
	h := newHarness(t, false)
	h.commit(accNode, nodeLogical, "n1", "Held")
	h.page([]string{"n1"}, "", true, nil)
	accounts, _ := Accounts(h.ctx, h.db, sqlite.SearchScope{})
	ctx := store.WithReplyBudget(h.ctx, 1)
	page, err := h.search().Page(ctx, accounts, Request{Query: "lighthouse", Mode: sqlite.SearchMessages, Limit: 50})
	var tooLarge *store.ReplyTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("page %+v, err %v: want ReplyTooLargeError", page, err)
	}
}

func bodySearchEqual(a, b BodySearch) bool {
	return a.BodySearched == b.BodySearched && a.StartsChain == b.StartsChain && a.AtProvider == b.AtProvider && slices.Equal(a.AccountIDs, b.AccountIDs)
}
