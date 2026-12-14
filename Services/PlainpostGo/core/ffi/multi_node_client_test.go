package ffi

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// #76: one Node client per live membership, end to end through the bridge: two memberships (custody accounts) on
// two nodetest Nodes behind one transport, each client with its own lane, supervisor, mirror and switcher side.

const (
	laneAccountB = "22222222-2222-4222-8222-222222222222"
	nodeBID      = "40000000-0000-4000-8000-000000000918"
	nodeBHost    = "node-b.example.ts.net:8443"
)

type twoNodeWorld struct {
	*laneWorld
	nodeB *nodetest.Node
}

// newTwoNodeWorld is newLaneWorld with a second membership: laneAccountB on Node B. Node A lists only a@example.test
// (account acc-a), Node B only b@example.test (acc-b); each holds one Inbox message.
func newTwoNodeWorld(t *testing.T) *twoNodeWorld {
	t.Helper()
	clock := nodetest.NewClock(nodetest.Epoch)
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.NewKey())
	custody.Enroll(laneAccount, nodetest.LaneEnrollment(1))
	custody.Enroll(laneAccountB, nodetest.Enrollment{NodeAccountID: laneAccountB, ClientID: "44444444-4444-4444-8444-444444444444",
		NodeID: nodeBID, TrustEpoch: 1, Endpoint: "https://" + nodeBHost, NextSequence: 1})
	nodeA := nodetest.New(t, nodetest.Config{Clock: clock, Verify: custody.Verification(laneAccount)})
	nodeB := nodetest.New(t, nodetest.Config{Host: nodeBHost, Clock: clock, Verify: custody.Verification(laneAccountB)})
	nodes := nodetest.Nodes{nodeA, nodeB}
	nodeLaneTestOptions = &nodeLaneOptions{Dialer: nodes.Dialer(), RootCAs: nodes.RootCAs(), Wrap: nodes.WrapTransport, Clock: clock}
	t.Cleanup(func() { nodeLaneTestOptions = nil })
	events := newRecorder()
	handle, _ := openCore(t, nil, Host{})
	host := &custodyHost{handle: handle, custody: custody}
	events.onHost = host.answer
	replace(t, handle, events.host())
	w := &twoNodeWorld{laneWorld: &laneWorld{t: t, handle: handle, events: events, node: nodeA, custody: custody, host: host}, nodeB: nodeB}
	w.seed(nodeA, nodetest.VectorNode, "acc-a", "a@example.test", 0, "ma")
	w.seed(nodeB, nodeBID, "acc-b", "b@example.test", 1, "mb")
	return w
}

// seed lists address on node as logical index's account, binds account to it in node mode and gives it one message.
func (w *twoNodeWorld) seed(node *nodetest.Node, nodeID, account, address string, index int, message string) {
	w.t.Helper()
	logical := nodetest.AccountLogical(index)
	node.SetListedAccounts(logical)
	node.SetAccountListing(logical, nodetest.AccountListing{ProviderIdentity: address})
	encoded, _ := mailmode.EncodeLogicalMailboxIDV1(logical)
	if err := lookup(w.handle).sync.store.ExecForTest(context.Background(), `INSERT INTO account_mail_sources (account_id, kind,
		mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at) VALUES (?, 'node_backed', 'node', ?, ?, ?, 1, 0)`,
		account, nodeID, encoded, address); err != nil {
		w.t.Fatal(err)
	}
	rfc := "<" + message + "@example.test>"
	node.AddMessage(nodetest.MessageSpec{ID: message, RFCMessageID: &rfc, Logical: &logical, Subject: "For " + account,
		Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: 1}}})
}

func twoClientStart(accounts ...string) map[string]any {
	nodes := map[string]string{laneAccount: nodetest.VectorNode, laneAccountB: nodeBID}
	configs := []any{}
	for _, account := range accounts {
		configs = append(configs, map[string]any{"nodeAccountID": account, "nodeID": nodes[account], "policy": "device",
			"mirrorWindow": true})
	}
	return map[string]any{"kind": "NodeClientStart", "configs": configs}
}

func (w *twoNodeWorld) mode(account string) string {
	w.t.Helper()
	sources, err := lookup(w.handle).sync.store.MailSources(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	for _, source := range sources {
		if source.AccountID == account {
			if source.Mode == nil {
				return source.Kind
			}
			return *source.Mode
		}
	}
	return "none"
}

// Two clients run side by side: each mirrors its own Node's account, reports its own state and status row, routes
// its own accounts' changes and calendar, and one Node going away moves only that Node's account to Direct.
func TestTwoNodeClientsRunSideBySide(t *testing.T) {
	w := newTwoNodeWorld(t)
	c := lookup(w.handle)
	ctx := context.Background()
	// Both accounts may sync directly (their provider sign-ins are in the vault), so a Node away can fall back.
	w.host.setSecret("acc-a", api.SecretKindIMAPPassword, "secret")
	w.host.setSecret("acc-b", api.SecretKindIMAPPassword, "secret")
	response := w.submit(twoClientStart(laneAccount, laneAccountB))
	if !response.Ok || len(response.Result.NodeClientStartResult.Started) != 2 || len(response.Result.NodeClientStartResult.Stopped) != 0 {
		t.Fatalf("start = %+v %+v", response.Error, response.Result)
	}
	for _, nodeID := range []string{nodetest.VectorNode, nodeBID} {
		w.events.waitFor(t, "a commit from "+nodeID, func(e api.EventEnvelope) bool {
			return e.Event.NodeMirrorCommitted != nil && e.Event.NodeMirrorCommitted.NodeID == nodeID
		})
	}
	for account, message := range map[string]string{"acc-a": "ma", "acc-b": "mb"} {
		if local, err := c.sync.store.NodeMirrorLinkedMessage(ctx, account, message); err != nil || local == "" {
			t.Fatalf("%s's %s not mirrored: %q %v", account, message, local, err)
		}
	}
	for account, nodeID := range map[string]string{laneAccount: nodetest.VectorNode, laneAccountB: nodeBID} {
		w.events.waitFor(t, account+" running", func(e api.EventEnvelope) bool {
			s := e.Event.NodeClientState
			return s != nil && s.NodeAccountID == account && s.NodeID == nodeID && s.Running
		})
	}
	// Each supervisor writes its own Node's status row and never removes the other's.
	clientWaitUntil(t, "both Nodes' status rows", func() bool {
		rows, err := c.sync.store.NodeClientStatus(ctx)
		return err == nil && len(rows) == 2
	})
	// The router's sessions route each account's change to its own Node's client.
	sessions := routerSessions{c: c}
	for account, nodeID := range map[string]string{"acc-a": nodetest.VectorNode, "acc-b": nodeBID} {
		clientWaitUntil(t, account+" routed", func() bool {
			client, ok := sessions.Client(ctx, account, nodeID)
			return ok && client.(routerNodeClient).NodeID().String() == nodeID
		})
	}
	if _, ok := sessions.Client(ctx, "acc-a", "40000000-0000-4000-8000-000000000999"); ok {
		t.Fatal("a Node no client serves got a session")
	}
	// The calendar of a Node-backed account goes through its own Node's membership.
	for account, want := range map[string]string{"acc-a": laneAccount, "acc-b": laneAccountB} {
		if got, err := calendarNodeAccount(c, ctx, account); err != nil || got != want {
			t.Fatalf("%s's calendar Node account = %q, %v; want %q", account, got, err, want)
		}
	}
	if passes := w.submit(map[string]any{"kind": "NodeMirrorPasses"}); !passes.Ok || !passes.Result.NodeMirrorPassesResult.Running ||
		passes.Result.NodeMirrorPassesResult.Finished < 2 {
		t.Fatalf("passes = %+v", passes.Result)
	}
	// Node A goes away: its account falls back to Direct, Node B's stays with its Node.
	w.node.SetHealthy(false)
	stopTicking := tickFakeClock(t)
	clientWaitUntil(t, "acc-a's fallback", func() bool { return w.mode("acc-a") == "fallback" })
	stopTicking()
	if mode := w.mode("acc-b"); mode != "node" {
		t.Fatalf("Node A away moved acc-b to %s", mode)
	}
	// The host drops membership A: its client stops and is forgotten, B's keeps running.
	response = w.submit(twoClientStart(laneAccountB))
	if !response.Ok || len(response.Result.NodeClientStartResult.Started) != 0 ||
		len(response.Result.NodeClientStartResult.Stopped) != 1 || response.Result.NodeClientStartResult.Stopped[0] != laneAccount {
		t.Fatalf("restart without A = %+v %+v", response.Error, response.Result)
	}
	n := c.existingNodeClients()
	if n.get(laneAccount) != nil || n.get(laneAccountB) == nil || !n.get(laneAccountB).client.Running() {
		t.Fatal("membership A's client wasn't forgotten, or B's stopped")
	}
	if sw, _ := c.nodeSwitcher(); sw.HasSide(laneAccount) || !sw.HasSide(laneAccountB) {
		t.Fatal("the switcher kept A's side or lost B's")
	}
	if _, ok := sessions.Client(ctx, "acc-a", nodetest.VectorNode); ok {
		t.Fatal("a forgotten client's Node still routes")
	}
}

// ReleaseNodeAccounts releases one Node's accounts: an account not signed in here goes with its mail unless another
// live Node lists its address; the other Node's accounts are never touched.
func TestReleasingOneNodesAccountsKeepsTheGuard(t *testing.T) {
	w := newTwoNodeWorld(t)
	c := lookup(w.handle)
	if response := w.submit(twoClientStart(laneAccount, laneAccountB)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	w.events.waitFor(t, "acc-a mirrored", func(e api.EventEnvelope) bool {
		return e.Event.NodeMirrorCommitted != nil && e.Event.NodeMirrorCommitted.NodeID == nodetest.VectorNode
	})
	// Membership A ends; Node B also lists a@example.test.
	if response := w.submit(twoClientStart(laneAccountB)); !response.Ok {
		t.Fatalf("restart = %+v", response.Error)
	}
	logicalB, logicalA := nodetest.AccountLogical(1), nodetest.AccountLogical(2)
	w.nodeB.SetListedAccounts(logicalB, logicalA)
	w.nodeB.SetAccountListing(logicalA, nodetest.AccountListing{ProviderIdentity: "a@example.test"})
	release := map[string]any{"kind": "ReleaseNodeAccounts", "nodeID": nodetest.VectorNode}
	response := w.submit(release)
	if !response.Ok || len(response.Result.ReleaseNodeAccountsResult.Released) != 0 ||
		len(response.Result.ReleaseNodeAccountsResult.Failed) != 1 ||
		response.Result.ReleaseNodeAccountsResult.Failed[0].Code != "release.served_by_live_node" {
		t.Fatalf("release while B lists acc-a's address = %+v %+v", response.Error, response.Result.ReleaseNodeAccountsResult)
	}
	if local, err := c.sync.store.NodeMirrorLinkedMessage(context.Background(), "acc-a", "ma"); err != nil || local == "" ||
		w.mode("acc-a") != "node" {
		t.Fatalf("the guard dropped acc-a's mail or row: %q %v %s", local, err, w.mode("acc-a"))
	}
	// Node B no longer lists it: acc-a goes, with its mail; acc-b stays with Node B.
	w.nodeB.SetListedAccounts(logicalB)
	response = w.submit(release)
	if !response.Ok || len(response.Result.ReleaseNodeAccountsResult.Released) != 1 ||
		response.Result.ReleaseNodeAccountsResult.Released[0].AccountID != "acc-a" ||
		response.Result.ReleaseNodeAccountsResult.Released[0].Outcome != api.NodeAccountReleaseOutcomeRemoved {
		t.Fatalf("release = %+v %+v", response.Error, response.Result)
	}
	if w.mode("acc-a") != "none" || w.mode("acc-b") != "node" {
		t.Fatalf("after the release: acc-a %s, acc-b %s", w.mode("acc-a"), w.mode("acc-b"))
	}
	// The former Nodes' release (no nodeID): Node B is live, so nothing else goes.
	if response := w.submit(map[string]any{"kind": "ReleaseNodeAccounts"}); !response.Ok ||
		len(response.Result.ReleaseNodeAccountsResult.Released)+len(response.Result.ReleaseNodeAccountsResult.Failed) != 0 {
		t.Fatalf("former Nodes' release = %+v %+v", response.Error, response.Result)
	}
	if w.mode("acc-b") != "node" {
		t.Fatal("the former Nodes' release took a live Node's account")
	}
}

// An attach names its membership; with that membership's client stopped it answers node_unavailable.
func TestAnAttachNamesItsMembership(t *testing.T) {
	w := newTwoNodeWorld(t)
	if response := w.submit(twoClientStart(laneAccountB)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	attach := map[string]any{"kind": "AttachNodeAccount", "accountID": "acc-x", "nodeAccountID": laneAccount}
	if response := w.submit(attach); response.Ok || response.Error.Code != api.CoreErrorCodeNodeUnavailable {
		t.Fatalf("attach to a stopped membership = %+v", response)
	}
	attach["nodeAccountID"] = laneAccountB
	clientWaitUntil(t, "B's side", func() bool {
		sw, _ := lookup(w.handle).nodeSwitcher()
		return sw != nil && sw.HasSide(laneAccountB)
	})
	response := w.submit(attach)
	if !response.Ok || response.Result.AttachNodeAccountResult.Outcome != api.AttachNodeAccountResultOutcomeFailed ||
		response.Result.AttachNodeAccountResult.Problem.Reason != api.NodeSwitchProblemReasonNotOnDevice {
		t.Fatalf("attach of an account this device lacks = %+v %+v", response.Error, response.Result)
	}
}

// The per-Node lane activity: a request on Node B's lane is B's supervisor's signal, not A's.
func TestEachNodeHasItsOwnLaneActivity(t *testing.T) {
	w := newTwoNodeWorld(t)
	c := lookup(w.handle)
	lanes := c.nodeLanes()
	a, b := lanes.activityFor(nodetest.VectorNode), lanes.activityFor(nodeBID)
	if a == b || lanes.activityFor(nodetest.VectorNode) != a {
		t.Fatal("the Nodes share one recorder, or a Node's recorder isn't kept")
	}
	sess, err := c.nodeSession(context.Background(), laneAccountB)
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := identity.ParseDeviceID(nodeBID); sess.NodeID() != id {
		t.Fatalf("B's session is on %s", sess.NodeID())
	}
	request := proxyRequest("service", "GET", "/v1/mail/accounts", nil, false)
	request["nodeAccountID"] = laneAccountB
	if response := w.submit(request); !response.Ok {
		t.Fatalf("proxy = %+v", response.Error)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		activityB, _ := b.Snapshot()
		activityA, _ := a.Snapshot()
		if activityB.Answered {
			if activityA.Answered {
				t.Fatal("Node B's request counted as Node A's activity")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Node B's lane recorded no activity")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
