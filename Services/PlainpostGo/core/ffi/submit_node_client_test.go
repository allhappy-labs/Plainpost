package ffi

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The Node client's lifecycle end to end through the bridge (P6-h0): the host's custody, the core's lanes to
// nodetest's verifying Node, the mirror loop, the supervisor and the router's attached clients over the writer's
// store.

func clientStart(foregroundOnly bool) map[string]any {
	return map[string]any{"kind": "NodeClientStart", "configs": []any{map[string]any{"nodeAccountID": laneAccount,
		"nodeID": nodetest.VectorNode, "policy": "device", "foregroundOnly": foregroundOnly, "mirrorWindow": true}}}
}

// seedNodeAccount puts one account in node mode on the lane's Node, with one published Inbox message on the Node.
func seedClientNodeAccount(t *testing.T, w *laneWorld) {
	t.Helper()
	db := lookup(w.handle).sync.store
	logical, _ := mailmode.EncodeLogicalMailboxIDV1(nodetest.AccountLogical(0))
	if err := db.ExecForTest(context.Background(), `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
		provider_identity, generation, mode_changed_at) VALUES ('acc-node', 'node_backed', 'node', ?, ?, 'acc-node@example.test', 1, 0)`,
		nodetest.VectorNode, logical); err != nil {
		t.Fatal(err)
	}
	rfc := "<m1@example.test>"
	account := nodetest.AccountLogical(0)
	w.node.AddMessage(nodetest.MessageSpec{ID: "m1", RFCMessageID: &rfc, Logical: &account, Subject: "Harbour report",
		Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: 1}}})
}

func (w *laneWorld) clientState(t *testing.T) *nodeClientState {
	t.Helper()
	n := lookup(w.handle).existingNodeClients()
	var st *nodeClientState
	if n != nil {
		st = n.get(laneAccount)
	}
	if st == nil {
		t.Fatal("no Node client")
	}
	return st
}

// tickFakeClock advances the lanes' fake clock by a second every 20 ms until stopped.
func tickFakeClock(t *testing.T) (stop func()) {
	t.Helper()
	clock, ok := nodeLaneTestOptions.Clock.(*nodetest.Clock)
	if !ok {
		t.Fatal("the lanes don't run on a nodetest clock")
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				clock.Advance(time.Second)
			}
		}
	}()
	return func() { close(done); <-finished }
}

func clientWaitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNodeClientStartsOnceStopsAndAnnouncesBoth(t *testing.T) {
	w := newLaneWorld(t)
	response := w.submit(clientStart(false))
	if !response.Ok || len(response.Result.NodeClientStartResult.Started) != 1 {
		t.Fatalf("start = %+v", response.Error)
	}
	w.events.waitFor(t, "running state", func(e api.EventEnvelope) bool {
		return e.Event.NodeClientState != nil && e.Event.NodeClientState.Running
	})
	c := lookup(w.handle)
	routerBefore := c.sync.router
	// A second start with the same config changes nothing.
	if response := w.submit(clientStart(false)); !response.Ok || len(response.Result.NodeClientStartResult.Started) != 0 {
		t.Fatalf("second start = %+v", response)
	}
	if starts := w.clientState(t).client.Starts(); starts != 1 {
		t.Fatalf("parts built %d times", starts)
	}
	if response := w.submit(map[string]any{"kind": "NodeMirrorWake", "urgent": true}); !response.Ok || !response.Result.NodeMirrorWakeResult.Running {
		t.Fatalf("wake = %+v", response)
	}
	response = w.submit(map[string]any{"kind": "NodeClientStop"})
	if !response.Ok || !response.Result.NodeClientStopResult.Stopped {
		t.Fatalf("stop = %+v", response.Error)
	}
	w.events.waitFor(t, "stopped state", func(e api.EventEnvelope) bool {
		return e.Event.NodeClientState != nil && !e.Event.NodeClientState.Running
	})
	if response := w.submit(map[string]any{"kind": "NodeMirrorWake"}); !response.Ok || response.Result.NodeMirrorWakeResult.Running {
		t.Fatalf("wake while stopped = %+v", response)
	}
	if response := w.submit(map[string]any{"kind": "NodeClientStop"}); !response.Ok || response.Result.NodeClientStopResult.Stopped {
		t.Fatalf("second stop = %+v", response)
	}
	// Starting again in the same process reuses the store's router: restart recovery (once per router, its
	// cutoff the core's open) doesn't run again for a new start (router-v1; decision 4).
	if response := w.submit(clientStart(false)); !response.Ok || len(response.Result.NodeClientStartResult.Started) != 1 {
		t.Fatalf("restart = %+v", response)
	}
	if c.sync.router != routerBefore {
		t.Fatal("a new start made a new router (restart recovery would run again)")
	}
	if starts := w.clientState(t).client.Starts(); starts != 2 {
		t.Fatalf("parts built %d times", starts)
	}
}

func TestNodeClientMirrorsAndAnnouncesTheCommit(t *testing.T) {
	w := newLaneWorld(t)
	seedClientNodeAccount(t, w)
	if response := w.submit(clientStart(false)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	committed := w.events.waitFor(t, "a mirror commit", func(e api.EventEnvelope) bool { return e.Event.NodeMirrorCommitted != nil })
	if got := committed.Event.NodeMirrorCommitted; got.NodeID != nodetest.VectorNode || len(got.AccountIDs) != 1 || got.AccountIDs[0] != "acc-node" {
		t.Fatalf("committed = %+v", got)
	}
	if local, err := lookup(w.handle).sync.store.NodeMirrorLinkedMessage(context.Background(), "acc-node", "m1"); err != nil || local == "" {
		t.Fatalf("m1 not mirrored: %q %v", local, err)
	}
	// The hosts replay the change log on MailboxChanged: the commit is announced at a seq that holds its entries, or
	// an open list keeps a message the Node moved until some other change comes.
	last, err := lookup(w.handle).sync.store.LastChangeSeq(context.Background())
	if err != nil || last == 0 {
		t.Fatalf("the commit logged no change: %d %v", last, err)
	}
	w.events.waitFor(t, "the commit's MailboxChanged", func(e api.EventEnvelope) bool {
		m := e.Event.MailboxChanged
		return m != nil && m.AccountID == "acc-node" && m.Mailbox == nil && m.Seq >= last
	})
	response := w.submit(map[string]any{"kind": "NodeMirrorPasses"})
	if !response.Ok || !response.Result.NodeMirrorPassesResult.Running || response.Result.NodeMirrorPassesResult.Finished < 1 ||
		response.Result.NodeMirrorPassesResult.LastSucceededAt == nil {
		t.Fatalf("passes = %+v", response)
	}
}

func TestAStoppedForegroundOnlyClientStillPassesOnce(t *testing.T) {
	w := newLaneWorld(t)
	seedClientNodeAccount(t, w)
	// Never started: nothing to pass with.
	deadline := float64(time.Now().Add(20 * time.Second).Unix())
	if response := w.submit(map[string]any{"kind": "NodeMirrorPassBefore", "deadline": deadline}); !response.Ok ||
		response.Result.NodeMirrorPassBeforeResult.Passed {
		t.Fatalf("pass before any start = %+v", response)
	}
	if response := w.submit(clientStart(true)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	if response := w.submit(map[string]any{"kind": "NodeClientStop"}); !response.Ok {
		t.Fatalf("stop = %+v", response.Error)
	}
	db := lookup(w.handle).sync.store
	rfc := "<m2@example.test>"
	account := nodetest.AccountLogical(0)
	w.node.AddMessage(nodetest.MessageSpec{ID: "m2", RFCMessageID: &rfc, Logical: &account, Subject: "Tide tables",
		Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: 2}}})
	// The lane's waits (the long-poll yield grace, the urgent hold) run on the fake clock: keep it moving while the
	// pass runs, as the wall clock would.
	stopTicking := tickFakeClock(t)
	response := w.submit(map[string]any{"kind": "NodeMirrorPassBefore", "deadline": deadline})
	stopTicking()
	if !response.Ok || !response.Result.NodeMirrorPassBeforeResult.Passed {
		t.Fatalf("pass = %+v", response)
	}
	if w.clientState(t).client.Running() {
		t.Fatal("a one-shot pass started the client")
	}
	if local, err := db.NodeMirrorLinkedMessage(context.Background(), "acc-node", "m2"); err != nil || local == "" {
		t.Fatalf("m2 not mirrored by the one-shot pass: %q %v", local, err)
	}
}

func TestTheLifecycleSuspendsAndResumesTheClient(t *testing.T) {
	w := newLaneWorld(t)
	if response := w.submit(clientStart(false)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	st := w.clientState(t)
	Lifecycle(w.handle, LifecycleSuspending)
	clientWaitUntil(t, "the suspend", func() bool { return !st.client.Running() })
	if !st.client.Held() {
		t.Fatal("a suspend released the host's hold")
	}
	Lifecycle(w.handle, LifecycleForeground)
	clientWaitUntil(t, "the resume", func() bool { return st.client.Running() })
	if starts := st.client.Starts(); starts != 2 {
		t.Fatalf("parts built %d times", starts)
	}
}

func TestResetStoreRestartsTheClientOnTheNewStore(t *testing.T) {
	w := newLaneWorld(t)
	if response := w.submit(clientStart(false)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	st := w.clientState(t)
	if response := w.submit(map[string]any{"kind": "ResetStore"}); !response.Ok {
		t.Fatalf("reset = %+v", response.Error)
	}
	if !st.client.Running() || st.client.Starts() != 2 {
		t.Fatalf("after reset: running %v, starts %d", st.client.Running(), st.client.Starts())
	}
	parts := st.client.Parts().(*nodeClientParts)
	if parts.router != lookup(w.handle).sync.router {
		t.Fatal("the restarted client kept the old store's router")
	}
}

func TestVaultOpenGatesTheRouter(t *testing.T) {
	w := newLaneWorld(t)
	raw := []byte(`{"request":{"kind":"NodeClientSetVaultOpen","vaultOpen":true,"lockdown":true}}`)
	if response := decodeResponse(t, Call(w.handle, raw)); !response.Ok {
		t.Fatalf("set = %+v", response.Error)
	}
	if lookup(w.handle).existingNodeClients().mayDispatch() {
		t.Fatal("a lockdown left dispatch on")
	}
}

func TestNodeClientRequestsRefuseAReaderAndACall(t *testing.T) {
	w := newLaneWorld(t)
	for _, kind := range []string{"NodeClientStop", "NodeMirrorPassBefore"} {
		raw := []byte(`{"request":{"kind":"` + kind + `"}}`)
		if kind == "NodeMirrorPassBefore" {
			raw = []byte(`{"request":{"kind":"NodeMirrorPassBefore","deadline":1}}`)
		}
		if response := decodeResponse(t, Call(w.handle, raw)); response.Ok || response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
			t.Fatalf("%s as a call = %+v", kind, response)
		}
	}
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": lookup(w.handle).config.DataDir}, Host{})
	for _, raw := range []string{
		`{"request":{"kind":"NodeMirrorWake"}}`, `{"request":{"kind":"NodeMirrorPasses"}}`,
		`{"request":{"kind":"NodeClientSetVaultOpen","vaultOpen":true,"lockdown":false}}`,
	} {
		if response := decodeResponse(t, Call(reader, []byte(raw))); response.Ok || response.Error.Code != api.CoreErrorCodeForbidden {
			t.Fatalf("reader %s = %+v", raw, response)
		}
	}
}

// A supervisor flip is announced (P6-fb's reach.Config.MailboxChanged, wired here): the Node turns unhealthy, the
// account (its provider sign-in on this device) falls back to Direct, and a MailboxChanged for it follows at a seq
// whose change log holds that flip's sourceChanged.
func TestASupervisorFlipAnnouncesMailboxChanged(t *testing.T) {
	w := newLaneWorld(t)
	seedClientNodeAccount(t, w)
	c := lookup(w.handle)
	// The account's provider sign-in is in this device's vault; node-mode accounts aren't registered with the core
	// (the hosts register only the accounts they sync Direct).
	w.host.setSecret("acc-node", api.SecretKindIMAPPassword, "secret")
	if response := w.submit(clientStart(false)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	w.events.waitFor(t, "a mirror commit", func(e api.EventEnvelope) bool { return e.Event.NodeMirrorCommitted != nil })
	w.node.SetHealthy(false)
	stopTicking := tickFakeClock(t)
	defer stopTicking()
	db := c.sync.store
	var flip *store.Change
	clientWaitUntil(t, "the fallback flip", func() bool {
		changes, err := db.ChangesSince(context.Background(), 0, 10_000)
		if err != nil {
			t.Fatal(err)
		}
		for i := range changes {
			if changes[i].Kind == "sourceChanged" && changes[i].Source != nil && changes[i].Source.To == "fallback" {
				flip = &changes[i]
				return true
			}
		}
		return false
	})
	announced := w.events.waitFor(t, "the flip's MailboxChanged", func(e api.EventEnvelope) bool {
		m := e.Event.MailboxChanged
		return m != nil && m.AccountID == "acc-node" && m.Mailbox == nil && m.Seq >= flip.Seq
	})
	if announced.Event.MailboxChanged.Seq < flip.Seq {
		t.Fatalf("announced at seq %d, the flip is at %d", announced.Event.MailboxChanged.Seq, flip.Seq)
	}
}

// mayFallBack (decision 5) is a provider sign-in on this device: a registration with its secrets, or (a node-mode
// account, which the hosts don't register) the sign-in's secret in the host's vault. An account that came only
// through the Node has neither and waits for it.
func TestMayFallBackNeedsAProviderSignInOnThisDevice(t *testing.T) {
	w := newLaneWorld(t)
	grants := nodeClientGrants{lookup(w.handle)}
	ctx := context.Background()
	for _, tc := range []struct {
		account string
		kind    api.SecretKind
		want    bool
	}{
		{"acc-password", api.SecretKindIMAPPassword, true},
		{"acc-google", api.SecretKindGoogleRefreshToken, true},
		{"acc-microsoft", api.SecretKindMicrosoftRefreshToken, true},
		{"acc-smtp-only", api.SecretKindSMTPPassword, false},
		{"acc-through-node", "", false},
	} {
		if tc.kind != "" {
			w.host.setSecret(tc.account, tc.kind, "secret")
		}
		if may, err := grants.MayFallBack(ctx, tc.account); err != nil || may != tc.want {
			t.Errorf("%s: mayFallBack = %v, %v; want %v", tc.account, may, err, tc.want)
		}
	}
}
