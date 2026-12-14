package ffi

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/switcher"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// switchSessions is switcher.Sessions over a nodetest lane (P6-h0's Node client supplies the real one).
type switchSessions struct {
	lane *nodetest.Lane
}

func (s switchSessions) Trust(context.Context) (*switcher.Trust, error) {
	return &switcher.Trust{NodeID: nodetest.VectorNode, Membership: "acc-0", TrustEpoch: 1, ReadWrite: true}, nil
}

func (s switchSessions) Session(ctx context.Context, account string) (string, nodeclient.Session, error) {
	if account == "" {
		account = "acc-0"
	}
	session, err := s.lane.Session(ctx, account, "acc-0")
	return nodetest.VectorNode, session, err
}

// switchSide is the tests' one membership's side key.
const switchSide = "acc-0"

// installSwitchSide installs one side on the core's switcher without starting its loop (the test drives it).
func installSwitchSide(t *testing.T, c *core, sessions switcher.Sessions) *switcher.Switcher {
	t.Helper()
	sw, err := c.nodeSwitcher()
	if err != nil {
		t.Fatal(err)
	}
	sw.SetSide(switcher.Side{Key: switchSide, NodeID: nodetest.VectorNode, Sessions: sessions})
	return sw
}

// sourceHook is a CalendarSourceHook that records its calls and answers err.
type sourceHook struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (h *sourceHook) OnSourceChange(_ context.Context, accountID string, from, to api.CalendarRoute) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, accountID+":"+string(from)+"→"+string(to))
	return h.err
}

func (h *sourceHook) list() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

func TestNodeSwitchThroughTheCore(t *testing.T) {
	fake, c, events := newNodeHostWorld(t, nil)
	// CR-5: the switcher reads the core's registry, and a sign-in here is the vault's SecretProbe answer.
	fake.set("SecretProbe", `{"kind":"SecretProbeResult","state":"present"}`)
	putRegistryAccount(t, c, "pat")
	if err := c.sync.store.ExecForTest(context.Background(),
		`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('pat', 'direct', 1, 0)`); err != nil {
		t.Fatal(err)
	}
	// Direct→Node disconnects the device calendar through the hook; an unavailable calendar is nothing to disconnect.
	hook := &sourceHook{err: unavailableProblem("no Direct calendar engine yet")}
	st := c.calendar()
	st.mu.Lock()
	st.source = hook
	st.mu.Unlock()

	attach := `{"request":{"kind":"AttachNodeAccount","accountID":"pat","nodeAccountID":"` + switchSide + `"}}`
	if response := submitAndWait(t, fake.handle, events, 1, attach); response.Ok || response.Error.Code != api.CoreErrorCodeNodeUnavailable {
		t.Fatalf("without a Node client: %+v", response)
	}

	clock := nodetest.NewClock(time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC))
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{7}))
	custody.Enroll("acc-0", nodetest.LaneEnrollment(1))
	node := nodetest.New(t, nodetest.Config{Clock: clock, Verify: custody.Verification("acc-0")})
	nodeID, _ := identity.ParseDeviceID(nodetest.VectorNode)
	lane := nodetest.NewLane(node, custody, clock, nodeID)
	t.Cleanup(func() { _ = lane.Close() })
	installSwitchSide(t, c, switchSessions{lane: lane})
	t.Cleanup(c.closeNodeSwitch)

	response := submitAndWait(t, fake.handle, events, 2, attach)
	if !response.Ok || response.Result.AttachNodeAccountResult == nil {
		t.Fatalf("attach %+v", response)
	}
	if got := response.Result.AttachNodeAccountResult; got.Outcome != api.AttachNodeAccountResultOutcomeMoved || got.AccountID != "pat" {
		t.Fatalf("attach result %+v", got)
	}
	sources, _ := c.sync.store.MailSources(context.Background())
	if len(sources) != 1 || sources[0].Kind != "node_backed" || sources[0].Generation != 2 {
		t.Fatalf("sources %+v", sources)
	}
	if got := hook.list(); len(got) != 1 || got[0] != "pat:direct→node" {
		t.Fatalf("calendar %v", got)
	}
	events.waitFor(t, "AccountsChanged", func(e api.EventEnvelope) bool {
		changed := e.Event.AccountsChanged
		return changed != nil && slices.Equal(changed.AccountIDs, []string{"pat"})
	})
	// The flip logged its sourceChanged (P6-e: the hosts' replay ends the Direct work from it, not the switcher), and
	// MailboxChanged at that seq wakes the replay at once.
	changes := readOK(t, fake.handle, `{"kind":"ChangesSince","seq":0,"limit":100}`).ChangesSinceResult.Changes
	var flip *api.CoreChange
	for i := range changes {
		if changes[i].Change == "sourceChanged" && changes[i].Source != nil && changes[i].Source.To == "node" {
			flip = &changes[i]
		}
	}
	if flip == nil || flip.Source.From == nil || *flip.Source.From != "direct" || flip.Source.Generation != 2 || !flip.Source.EndDirectWork {
		t.Fatalf("no sourceChanged for the flip: %+v", changes)
	}
	events.waitFor(t, "MailboxChanged after the switch", func(e api.EventEnvelope) bool {
		m := e.Event.MailboxChanged
		return m != nil && m.AccountID == "pat" && m.Seq >= flip.Seq
	})

	diagnosis := decodeResponse(t, Call(fake.handle, []byte(`{"request":{"kind":"NodeSwitchDiagnosis"}}`)))
	if !diagnosis.Ok || len(diagnosis.Result.NodeSwitchDiagnosisResult.Pending) != 0 {
		t.Fatalf("diagnosis %+v", diagnosis)
	}

	hook.mu.Lock()
	hook.err = nil
	hook.mu.Unlock()
	release := submitAndWait(t, fake.handle, events, 3, `{"request":{"kind":"ReleaseNodeAccounts","nodeID":"`+nodetest.VectorNode+`"}}`)
	if !release.Ok || len(release.Result.ReleaseNodeAccountsResult.Released) != 1 ||
		release.Result.ReleaseNodeAccountsResult.Released[0].Outcome != api.NodeAccountReleaseOutcomeKeptDirect {
		t.Fatalf("release %+v", release)
	}
	if sources, _ = c.sync.store.MailSources(context.Background()); sources[0].Kind != "direct" || sources[0].Generation != 3 {
		t.Fatalf("released %+v", sources)
	}
	if got := hook.list(); len(got) != 2 || got[1] != "pat:node→direct" {
		t.Fatalf("calendar %v", got)
	}
}

func TestNodeSwitchRefusals(t *testing.T) {
	handle, _ := openCore(t, map[string]any{"role": "reader"}, Host{})
	for _, kind := range []string{"AttachNodeAccount\",\"accountID\":\"a\",\"nodeAccountID\":\"m", "ReleaseNodeAccounts", "NodeSwitchDiagnosis"} {
		response := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"`+kind+`"}}`)))
		if response.Ok {
			t.Fatalf("%s on a reader: %+v", kind, response)
		}
	}
}

// The follow-ups' host contract: Swift's pending switches imported once, a pass that waits while the host says a
// move is giving the Node its copy, and a release that never removes an account whose sign-in the vault couldn't
// read (S1): the switcher reads the core's registry (CR-5), and only a SecretProbe that answered absent removes.
func TestNodeSwitchHostContract(t *testing.T) {
	fake, c, events := newNodeHostWorld(t, nil)
	fake.set("SecretProbe", `{"kind":"SecretProbeResult","state":"present"}`)
	fake.set("SecretDelete", `{"kind":"SecretDeleteResult"}`)
	fake.set("NodeSwitchMoving", `{"kind":"NodeSwitchMovingResult","moving":true}`)
	putRegistryAccount(t, c, "pat")
	if err := c.sync.store.ExecForTest(context.Background(),
		`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('pat', 'direct', 1, 0)`); err != nil {
		t.Fatal(err)
	}
	clock := nodetest.NewClock(time.Now().UTC().Truncate(time.Second))
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{7}))
	custody.Enroll("acc-0", nodetest.LaneEnrollment(1))
	node := nodetest.New(t, nodetest.Config{Clock: clock, Verify: custody.Verification("acc-0")})
	nodeID, _ := identity.ParseDeviceID(nodetest.VectorNode)
	lane := nodetest.NewLane(node, custody, clock, nodeID)
	t.Cleanup(func() { _ = lane.Close() })
	sw := installSwitchSide(t, c, switchSessions{lane: lane})
	t.Cleanup(c.closeNodeSwitch)

	// Swift's stored pending switch comes over once; a second import adds nothing.
	imported := `{"request":{"kind":"ImportNodePendingSwitches","plainpostAccountID":"acc-0","entries":[{"accountID":"pat","recordedAt":1767225600}]}}`
	response := submitAndWait(t, fake.handle, events, 1, imported)
	if !response.Ok || response.Result.ImportNodePendingSwitchesResult.Imported != 1 {
		t.Fatalf("import %+v", response)
	}
	if response = submitAndWait(t, fake.handle, events, 2, imported); !response.Ok || response.Result.ImportNodePendingSwitchesResult.Imported != 0 {
		t.Fatalf("import again %+v", response)
	}

	// A move is giving the Node its copy: the pass leaves the account alone.
	sw.Pass(context.Background())
	if kind := patKind(t, c); kind != "direct" {
		t.Fatalf("switched during a move: %s", kind)
	}
	fake.set("NodeSwitchMoving", `{"kind":"NodeSwitchMovingResult","moving":false}`)
	sw.Pass(context.Background())
	if kind := patKind(t, c); kind != "node_backed" {
		t.Fatalf("not switched after the move: %s", kind)
	}

	// S1: a sign-in the vault couldn't read never releases (and never removes) the account; neither does a probe the
	// host failed, nor an answer of another kind.
	for seq, answer := range []string{`{"kind":"SecretProbeResult","state":"unreadable"}`, "", `{"kind":"SecretGetResult","found":false}`} {
		if answer == "" {
			fake.mu.Lock()
			delete(fake.replies, "SecretProbe")
			fake.mu.Unlock()
		} else {
			fake.set("SecretProbe", answer)
		}
		release := submitAndWait(t, fake.handle, events, uint64(3+seq), `{"request":{"kind":"ReleaseNodeAccounts","nodeID":"`+nodetest.VectorNode+`"}}`)
		if !release.Ok || patFailure(release) != "host.signInUnreadable" {
			t.Fatalf("release with probe %q: %+v", answer, release.Result.ReleaseNodeAccountsResult)
		}
		if kind := patKind(t, c); kind != "node_backed" {
			t.Fatalf("released on probe %q: %s", answer, kind)
		}
		if _, found, _ := c.sync.store.RegistryAccount(context.Background(), "pat"); !found {
			t.Fatalf("probe %q removed the registry row", answer)
		}
	}
	// Only a probe that found no secret removes the account, with its mail, through the core's deletion.
	fake.set("SecretProbe", `{"kind":"SecretProbeResult","state":"absent"}`)
	release := submitAndWait(t, fake.handle, events, 6, `{"request":{"kind":"ReleaseNodeAccounts","nodeID":"`+nodetest.VectorNode+`"}}`)
	if !release.Ok || patFailure(release) != "released" || release.Result.ReleaseNodeAccountsResult.Released[0].Outcome != api.NodeAccountReleaseOutcomeRemoved {
		t.Fatalf("release with the secret absent %+v", release.Result.ReleaseNodeAccountsResult)
	}
	if kind := patKind(t, c); kind != "none" {
		t.Fatalf("removed account's source: %s", kind)
	}
	if _, found, _ := c.sync.store.RegistryAccount(context.Background(), "pat"); found {
		t.Fatal("the removed account's registry row stayed")
	}
	if deletions, _ := c.sync.store.AccountDeletions(context.Background()); len(deletions) != 0 {
		t.Fatalf("the deletion stayed open: %+v", deletions)
	}
	events.waitFor(t, "AccountsChanged for the removal", func(e api.EventEnvelope) bool {
		changed := e.Event.AccountsChanged
		return changed != nil && slices.Equal(changed.AccountIDs, []string{"pat"})
	})
}

// CR-6's data-loss guard: RemoveAccount (the apps' old registry loop sent it once an account was Node-backed) never
// drops the registry row of an account the switcher holds as Node-backed. Without the row a later release reads the
// account as not signed in here and deletes it with its mail and secrets instead of returning it to Direct.
func TestRemoveAccountKeepsANodeBackedAccountsRegistryRow(t *testing.T) {
	fake, c, events := newNodeHostWorld(t, nil)
	fake.set("SecretProbe", `{"kind":"SecretProbeResult","state":"present"}`)
	fake.set("SecretDelete", `{"kind":"SecretDeleteResult"}`)
	putRegistryAccount(t, c, "pat")
	if err := c.sync.store.ExecForTest(context.Background(),
		`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('pat', 'direct', 1, 0)`); err != nil {
		t.Fatal(err)
	}
	clock := nodetest.NewClock(time.Now().UTC().Truncate(time.Second))
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{7}))
	custody.Enroll("acc-0", nodetest.LaneEnrollment(1))
	node := nodetest.New(t, nodetest.Config{Clock: clock, Verify: custody.Verification("acc-0")})
	nodeID, _ := identity.ParseDeviceID(nodetest.VectorNode)
	lane := nodetest.NewLane(node, custody, clock, nodeID)
	t.Cleanup(func() { _ = lane.Close() })
	sw := installSwitchSide(t, c, switchSessions{lane: lane})
	t.Cleanup(c.closeNodeSwitch)
	if _, err := sw.Attach(context.Background(), switchSide, "pat"); err != nil {
		t.Fatal(err)
	}
	if kind := patKind(t, c); kind != "node_backed" {
		t.Fatalf("not attached: %s", kind)
	}

	for i, request := range []string{
		`{"request":{"kind":"RemoveAccount","accountID":"pat"}}`,
		`{"request":{"kind":"RemoveAccount","accountID":"pat","deleteSecrets":true}}`,
	} {
		if response := submitAndWait(t, fake.handle, events, uint64(1+i), request); response.Ok || response.Error.Code != api.CoreErrorCodeStoreRefused {
			t.Fatalf("%s: %+v", request, response)
		}
		if _, found, _ := c.sync.store.RegistryAccount(context.Background(), "pat"); !found {
			t.Fatalf("%s dropped the Node-backed account's registry row", request)
		}
	}
	if response := decodeResponse(t, Call(fake.handle, []byte(`{"request":{"kind":"RemoveAccount","accountID":"pat"}}`))); response.Ok || response.Error.Code != api.CoreErrorCodeStoreRefused {
		t.Fatalf("RemoveAccount by call: %+v", response)
	}

	release := submitAndWait(t, fake.handle, events, 9, `{"request":{"kind":"ReleaseNodeAccounts","nodeID":"`+nodetest.VectorNode+`"}}`)
	if !release.Ok || patFailure(release) != "released" || release.Result.ReleaseNodeAccountsResult.Released[0].Outcome != api.NodeAccountReleaseOutcomeKeptDirect {
		t.Fatalf("release %+v", release.Result.ReleaseNodeAccountsResult)
	}
	if kind := patKind(t, c); kind != "direct" {
		t.Fatalf("released account's source: %s", kind)
	}
	// Back on Direct, the account is the host's to remove again.
	if response := decodeResponse(t, Call(fake.handle, []byte(`{"request":{"kind":"RemoveAccount","accountID":"pat"}}`))); !response.Ok {
		t.Fatalf("RemoveAccount of a Direct account: %+v", response)
	}
}

// putRegistryAccount gives the writer's registry a password account with servers.
func putRegistryAccount(t *testing.T, c *core, id string) {
	t.Helper()
	if err := c.sync.store.PutRegistryAccount(context.Background(), sqlite.RegistryAccount{ID: id, Email: "user0@example.test",
		Username: "user0@example.test", AuthKind: sqlite.RegistryAuthPassword, IMAP: sqlite.RegistryEndpoint{Host: "imap.example.test", Port: 993, Security: "ssl"},
		SMTP: sqlite.RegistryEndpoint{Host: "smtp.example.test", Port: 465, Security: "implicitTLS"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func patKind(t *testing.T, c *core) string {
	t.Helper()
	sources, err := c.sync.store.MailSources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range sources {
		if source.AccountID == "pat" {
			return source.Kind
		}
	}
	return "none"
}

// patFailure is the release's failure code for pat ("released" when it was released, "" when it wasn't named).
func patFailure(release api.ResponseEnvelope) string {
	for _, released := range release.Result.ReleaseNodeAccountsResult.Released {
		if released.AccountID == "pat" {
			return "released"
		}
	}
	for _, failed := range release.Result.ReleaseNodeAccountsResult.Failed {
		if failed.AccountID == "pat" {
			return failed.Code
		}
	}
	return ""
}

// SW-5: a Node client restart swaps the switcher's Node side; it doesn't build a second switcher, whose passes,
// attaches and releases would overlap the first one's (each had its own run and pending-switch locks).
func TestANodeClientRestartKeepsTheCoresOneSwitcher(t *testing.T) {
	_, c, _ := newNodeHostWorld(t, nil)
	t.Cleanup(c.closeNodeSwitch)
	before, err := c.nodeSwitcher()
	if err != nil {
		t.Fatal(err)
	}
	started, err := c.setNodeSwitchSide(switcher.Side{Key: switchSide, NodeID: nodetest.VectorNode, Sessions: switchSessions{}})
	if err != nil {
		t.Fatal(err)
	}
	stopped, err := c.setNodeSwitchSide(switcher.Side{Key: switchSide})
	if err != nil {
		t.Fatal(err)
	}
	after, err := c.nodeSwitcher()
	if err != nil {
		t.Fatal(err)
	}
	if started != before || stopped != before || after != before {
		t.Fatal("a Node client start or stop built another switcher")
	}
	if after.HasSide(switchSide) {
		t.Fatal("the stopped Node client's side is still installed")
	}
}

// The personal release rule (owner decision 2026-11-21) through ReleaseNodeAccounts: a release keeps the Node's
// unsent conversation-object writes queued for that Node; erasedNodeIDs drops an erased Node's, only among the
// released Nodes, never another's or the Direct-local ones.
func TestReleaseNodeAccountsDropsOnlyAnErasedNodesObjectWrites(t *testing.T) {
	fake, c, events := newNodeHostWorld(t, nil)
	ctx := context.Background()
	nodeX, nodeY := "40000000-0000-4000-8000-0000000000aa", "40000000-0000-4000-8000-0000000000bb"
	for i, node := range []string{nodeX, nodeY, ""} {
		if err := c.sync.store.ExecForTest(ctx, `INSERT INTO core_conversation_object_outbox (scope_id, object_id, node_id, payload,
            operation_id) VALUES (?, ?, ?, x'7b7d', ?)`, strings.Repeat("s", 43), fmt.Sprintf("a.%d", i), node, fmt.Sprintf("op-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	queued := func() string {
		t.Helper()
		var nodes []string
		for _, node := range []string{nodeX, nodeY} {
			if writes, err := c.sync.store.ConversationObjectWritesFor(ctx, node, 0); err != nil {
				t.Fatal(err)
			} else if len(writes) > 0 {
				nodes = append(nodes, node[len(node)-2:])
			}
		}
		return strings.Join(nodes, ",")
	}
	seq := uint64(0)
	release := func(body string) api.ResponseEnvelope {
		seq++
		return submitAndWait(t, fake.handle, events, seq, `{"request":{"kind":"ReleaseNodeAccounts"`+body+`}}`)
	}
	if response := release(`,"nodeID":"` + nodeX + `"`); !response.Ok || queued() != "aa,bb" {
		t.Fatalf("a personal release: %+v, queued %s", response, queued())
	}
	if response := release(`,"nodeID":"` + nodeX + `","erasedNodeIDs":["` + nodeY + `"]`); response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest || queued() != "aa,bb" {
		t.Fatalf("another Node named erased: %+v, queued %s", response, queued())
	}
	if response := release(`,"nodeID":"` + nodeX + `","erasedNodeIDs":["` + strings.ToUpper(nodeX) + `"]`); !response.Ok || queued() != "bb" {
		t.Fatalf("Node X erased: %+v, queued %s", response, queued())
	}
	if response := release(`,"erasedNodeIDs":["` + nodeY + `"]`); !response.Ok || queued() != "" {
		t.Fatalf("every former Node, Y erased: %+v, queued %s", response, queued())
	}
	// The Direct-local write is no Node's: no release or erase drops it (cleared only for a Node, never for '').
	if dropped, err := c.sync.store.DropConversationObjectWritesOfNode(ctx, ""); err != nil || dropped {
		t.Fatalf("a drop without a Node: %v, %v", dropped, err)
	}
}
