package switcher

import (
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// #76: a device with two live memberships, each with its own Node and side. Node A is the harness's; Node B is a
// second nodetest Node behind its own lane and custody account.

const (
	nodeB       = "40000000-0000-4000-8000-000000000918"
	sideB       = "node-account-b"
	membershipB = "acc-1"
	userOnlyB   = "only-b@example.test"
)

var (
	logicalB  = nodetest.AccountLogical(2)
	idOnlyB   = StableAccountID(userOnlyB)
	logicalB2 = nodetest.AccountLogical(3)
)

type twoNodes struct {
	*harness
	nodeB     *nodetest.Node
	sessionsB *fakeSessions
}

// newTwoNodes is the harness with a second side: Node B lists only-b@example.test.
func newTwoNodes(t *testing.T) *twoNodes {
	t.Helper()
	h := newHarness(t)
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{9}))
	custody.Enroll(membershipB, nodetest.Enrollment{NodeAccountID: "22222222-2222-4222-8222-222222222222",
		ClientID: "44444444-4444-4444-8444-444444444444", NodeID: nodeB, TrustEpoch: 1,
		Endpoint: "https://node-b.example.ts.net:8443", NextSequence: 1})
	node := nodetest.New(t, nodetest.Config{Host: "node-b.example.ts.net:8443", Clock: h.clock, Verify: custody.Verification(membershipB)})
	node.SetListedAccounts(logicalB)
	node.SetAccountListing(logicalB, nodetest.AccountListing{ProviderIdentity: userOnlyB})
	id, _ := identity.ParseDeviceID(nodeB)
	lane := nodetest.NewLane(node, custody, h.clock, id)
	t.Cleanup(func() { _ = lane.Close() })
	sessions := &fakeSessions{lane: lane, nodeID: nodeB, member: membershipB,
		trust: &Trust{NodeID: nodeB, Membership: membershipB, TrustEpoch: 1, ReadWrite: true}}
	h.sw.SetSide(Side{Key: sideB, NodeID: nodeB, Sessions: sessions})
	return &twoNodes{harness: h, nodeB: node, sessionsB: sessions}
}

func (w *twoNodes) nodeOf(id string) string {
	w.t.Helper()
	source, ok := w.source(id)
	if !ok || source.NodeID == nil {
		return ""
	}
	return *source.NodeID
}

// One pass syncs both Nodes' catalogs: each Node's accounts come under their own Node, neither releases the other's.
func TestAPassSyncsEveryLiveNodesCatalog(t *testing.T) {
	w := newTwoNodes(t)
	w.sw.Pass(w.ctx)
	if w.nodeOf(idA) != nodetest.VectorNode || w.nodeOf(idB) != nodetest.VectorNode || w.nodeOf(idOnlyB) != nodeB {
		t.Fatalf("Nodes: A %q, B %q, only-b %q", w.nodeOf(idA), w.nodeOf(idB), w.nodeOf(idOnlyB))
	}
	// Another pass releases nothing: each Node's accounts are its own Node's, which a live side trusts.
	w.sw.Pass(w.ctx)
	if len(w.accounts.removed) != 0 || w.kind(idOnlyB) != "node_backed" || w.kind(idA) != "node_backed" {
		t.Fatalf("a second pass removed %v", w.accounts.removed)
	}
}

// An attach names its membership: the account goes to that membership's Node.
func TestAnAttachGoesToTheNamedMembershipsNode(t *testing.T) {
	w := newTwoNodes(t)
	w.direct("pat", userOnlyB)
	result, err := w.sw.Attach(w.ctx, sideB, "pat")
	if err != nil || result.Outcome != AttachMoved {
		t.Fatalf("attach = %+v, %v", result, err)
	}
	if w.nodeOf("pat") != nodeB {
		t.Fatalf("pat is on %q", w.nodeOf("pat"))
	}
	if _, err := w.sw.Attach(w.ctx, "no-such-membership", "pat"); !errors.Is(err, ErrSessionUnavailable) {
		t.Fatalf("an attach to a membership with no side = %v", err)
	}
}

// Releasing Node A's accounts leaves Node B's alone, and removes A's account not signed in here (B doesn't list it).
func TestReleasingOneNodeLeavesTheOthersAccounts(t *testing.T) {
	w := newTwoNodes(t)
	w.sw.Pass(w.ctx)
	result, err := w.sw.ReleaseNode(w.ctx, nodetest.VectorNode)
	if err != nil {
		t.Fatal(err)
	}
	if result.Released[idA] != ReleaseRemoved || result.Released[idB] != ReleaseRemoved || len(result.Failed) != 0 {
		t.Fatalf("release = %+v", result)
	}
	if w.kind(idOnlyB) != "node_backed" || w.nodeOf(idOnlyB) != nodeB {
		t.Fatal("releasing Node A touched Node B's account")
	}
}

// The data-loss guard: an account not signed in here that another live Node lists stays, with its mail; one the
// other Node's catalog can't confirm (unread) stays too, and the release can run again.
func TestAReleaseKeepsAnAccountAnotherLiveNodeLists(t *testing.T) {
	w := newTwoNodes(t)
	w.sw.Pass(w.ctx)
	w.exec(`INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id)
		VALUES ('msg_a_1', 'x@example.test', 's', 'p', 'other', ?)`, idA)
	// Node B serves user0@example.test too.
	w.nodeB.SetListedAccounts(logicalB, logicalB2)
	w.nodeB.SetAccountListing(logicalB2, nodetest.AccountListing{ProviderIdentity: userA})
	result, err := w.sw.ReleaseNode(w.ctx, nodetest.VectorNode)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(result.Failed[idA], ErrServedByLiveNode) || Code(result.Failed[idA]) != "release.served_by_live_node" {
		t.Fatalf("A = %v (%s)", result.Failed[idA], Code(result.Failed[idA]))
	}
	if result.Released[idB] != ReleaseRemoved {
		t.Fatalf("B = %v", result.Released[idB])
	}
	if w.kind(idA) != "node_backed" || w.value(`SELECT COUNT(*) FROM messages WHERE account_id = ?`, idA) != int64(1) {
		t.Fatal("the guard dropped A's row or mail")
	}
	// Node B can't be read: nothing proves the person still has A, nor that they don't. It stays.
	w.sessionsB.mu.Lock()
	w.sessionsB.fail = errors.New("node b away")
	w.sessionsB.mu.Unlock()
	result, err = w.sw.ReleaseNode(w.ctx, nodetest.VectorNode)
	if err != nil || !errors.Is(result.Failed[idA], ErrLiveNodeUnread) || Code(result.Failed[idA]) != "release.live_node_unread" {
		t.Fatalf("with B unread: %+v, %v", result, err)
	}
	// A signed-in account goes back to Direct whatever the other Nodes say: its mail stays either way.
	w.accounts.mu.Lock()
	for i := range w.accounts.accounts {
		if w.accounts.accounts[i].ID == idA {
			w.accounts.accounts[i].SignIn = SignedInHere
		}
	}
	w.accounts.mu.Unlock()
	if result, err = w.sw.ReleaseNode(w.ctx, nodetest.VectorNode); err != nil || result.Released[idA] != ReleaseKeptDirect {
		t.Fatalf("signed in: %+v, %v", result, err)
	}
}

// A pass releases a former Node's accounts only once every side's trust is read, and only that Node's.
func TestAFormerNodesAccountsGoOnlyOnceEveryTrustIsRead(t *testing.T) {
	w := newTwoNodes(t)
	w.sw.Pass(w.ctx)
	// The chain removed this device from Node A; Node B's trust can't be read yet.
	w.sessions.mu.Lock()
	w.sessions.trust = &Trust{NodeID: "", Membership: membership, TrustEpoch: 2}
	w.sessions.fail = errors.New("removed from Node A") // its session goes with the membership
	w.sessions.mu.Unlock()
	w.sessionsB.mu.Lock()
	trustB := w.sessionsB.trust
	w.sessionsB.trust = nil
	w.sessionsB.mu.Unlock()
	w.sw.Pass(w.ctx)
	if w.kind(idA) != "node_backed" || len(w.accounts.removed) != 0 {
		t.Fatal("a former Node's accounts went while another side's trust was unread")
	}
	if _, err := w.sw.ReleaseNode(w.ctx, ""); !errors.Is(err, ErrSessionUnavailable) {
		t.Fatalf("the former Nodes' release with a trust unread = %v", err)
	}
	w.sessionsB.mu.Lock()
	w.sessionsB.trust = trustB
	w.sessionsB.mu.Unlock()
	w.sw.Pass(w.ctx)
	if w.kind(idA) != "none" || w.kind(idB) != "none" || w.kind(idOnlyB) != "node_backed" {
		t.Fatalf("after the trusts were read: A %s, B %s, only-b %s", w.kind(idA), w.kind(idB), w.kind(idOnlyB))
	}
}

// Removing a side stops its Node's switches: a pass syncs only the sides installed.
func TestARemovedSideIsNoLongerSynced(t *testing.T) {
	w := newTwoNodes(t)
	w.sw.RemoveSide(sideB)
	w.sw.Pass(w.ctx)
	if w.kind(idOnlyB) != "none" || w.kind(idA) != "node_backed" {
		t.Fatalf("only-b %s, A %s", w.kind(idOnlyB), w.kind(idA))
	}
	if w.sw.HasSide(sideB) || w.sw.Sides() != 1 {
		t.Fatal("the side is still installed")
	}
}
