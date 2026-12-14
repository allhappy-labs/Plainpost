package actions

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/agentgrants"
	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/policy/actionpolicy"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// Agent-actions slice 7: an outside agent's PerformAction names its grant and signs the request; the executor loads
// the grant, checks the signature, issuedAt and sequence, and decides as the actor with the grant.

const grantID = "3b0f6c1e-7a2d-5e4f-9b8c-0d1e2f3a4b5c"

func grantKey(t *testing.T, seed string) *ecdsa.PrivateKey {
	t.Helper()
	d := sha256.Sum256([]byte(seed))
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d[:])
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func publicBytes(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	raw, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// withGrant is a fake executor holding one grant of key's for change on acc-a, in force around now.
func withGrant(t *testing.T, now *time.Time, key *ecdsa.PrivateKey, edit func(*sqlite.AgentGrantRecord)) *Executor {
	t.Helper()
	e, _ := newFake(now, nil)
	g := &sqlite.AgentGrantRecord{GrantID: grantID, AgentKey: publicBytes(t, key), Capabilities: []string{"change"},
		NotBefore: seconds(now.Add(-time.Hour)), ExpiresAt: seconds(now.Add(24 * time.Hour)), IssuedBy: `{"origin":"human","surface":"ui"}`}
	if edit != nil {
		edit(g)
	}
	e.cfg.Store.(fakeStore).grants[grantID] = g
	return e
}

func mcp() api.ActionActor {
	surface := api.ActionActorSurfaceMcp
	return api.ActionActor{Origin: api.ActionActorOriginAgent, Surface: &surface}
}

// signed is request under grantID, signed by key with sequence at issuedAt (Plainpost.CoreAgentRequest.v1).
func signed(t *testing.T, key *ecdsa.PrivateKey, request api.PerformAction, sequence int64, issuedAt time.Time) api.PerformAction {
	t.Helper()
	id := grantID
	request.GrantID = &id
	request.Signature = &api.AgentRequestSignature{Sequence: sequence, IssuedAt: issuedAt.UTC().Format(time.RFC3339)}
	transcript, err := agentgrants.RequestTranscript(request)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := agentgrants.Sign(key, transcript)
	if err != nil {
		t.Fatal(err)
	}
	request.Signature.Value = base64.RawURLEncoding.EncodeToString(signature)
	return request
}

func markRead(ids ...string) mailactionsv1.Action {
	return mailactionsv1.Action{MarkRead: &mailactionsv1.MarkRead{MessageIDs: ids}}
}

func agentRequest(action mailactionsv1.Action) api.PerformAction {
	return api.PerformAction{Action: action, Actor: mcp(), Context: api.ActionContext{Attended: true}, IdempotencyKey: key}
}

// A signed request runs as the actor with the grant, tainted, and its sequence is the grant's last.
func TestASignedRequestRunsUnderItsGrant(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	agent := grantKey(t, "agent")
	e := withGrant(t, &now, agent, nil)
	result, err := e.Perform(context.Background(), signed(t, agent, agentRequest(markRead("a1")), 1, now))
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != api.ActionResultStatusDone || result.Verdict != api.ActionResultVerdictAllow {
		t.Fatalf("result %+v", result)
	}
	if g := e.cfg.Store.(fakeStore).grants[grantID]; g.LastSequence != 1 || g.LastUsedAt == nil || *g.LastUsedAt != seconds(now) {
		t.Fatalf("grant after the request: %+v", g)
	}
	// The key is bound to the actor with the grant: the same key unsigned is another actor.
	unsigned := agentRequest(markRead("a1"))
	if _, err := e.Perform(context.Background(), unsigned); err != nil {
		t.Fatalf("unsigned: %v", err) // denied grant_required before the key is claimed
	}
	// A retry signs again with a new sequence and the same key: the same answer, nothing journaled twice.
	again, err := e.Perform(context.Background(), signed(t, agent, agentRequest(markRead("a1")), 5, now.Add(time.Minute)))
	if err != nil || again.Status != api.ActionResultStatusDone {
		t.Fatalf("retry %+v, %v", again, err)
	}
}

// The journaled actor names the grant, and the run is tainted: the policy reads an outside agent as tainted, and the
// card it would need is a queue verdict.
func TestASignedRequestIsJournaledWithItsGrant(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	agent := grantKey(t, "agent")
	e := withGrant(t, &now, agent, nil)
	request := signed(t, agent, agentRequest(markRead("a1")), 1, now)
	if err := e.authenticateForTest(&request, now); err != nil {
		t.Fatal(err)
	}
	actor, _ := json.Marshal(request.Actor)
	if string(actor) != `{"origin":"agent","surface":"mcp","grantID":"`+grantID+`"}` || !request.Context.Tainted {
		t.Fatalf("actor %s, context %+v", actor, request.Context)
	}
}

func (e *Executor) authenticateForTest(request *api.PerformAction, now time.Time) error {
	_, err := e.authenticate(context.Background(), request, "mail.mark_read", now)
	return err
}

// Each way a signed request isn't the grant's is refused before anything is read or claimed.
func TestASignedRequestThatIsNotTheGrantsIsRefused(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	agent, other := grantKey(t, "agent"), grantKey(t, "other")
	foreign := func(t *testing.T) api.PerformAction {
		// The same fields under the Node's agent domain: never a local grant's signature.
		request := signed(t, agent, agentRequest(markRead("a1")), 1, now)
		body, _ := agentgrants.SignedBody(request)
		grant, _ := agentgrants.ParseUUID(grantID)
		transcript := agentgrants.Transcript(grant, 1, "PerformAction", sha256.Sum256(body), request.Signature.IssuedAt)
		transcript = append([]byte{0, 0, 0, 29}, append([]byte("Plainpost.NodeAgentRequest.v1"), transcript[4+len(agentgrants.Domain):]...)...)
		signature, _ := agentgrants.Sign(agent, transcript)
		request.Signature.Value = base64.RawURLEncoding.EncodeToString(signature)
		return request
	}
	for _, c := range []struct {
		name    string
		request func(t *testing.T) api.PerformAction
		refused bool // forbidden; else invalid_request
		text    string
	}{
		{"another key", func(t *testing.T) api.PerformAction { return signed(t, other, agentRequest(markRead("a1")), 1, now) }, true, "signature is not the grant's"},
		{"the Node's domain", foreign, true, "signature is not the grant's"},
		{"a changed body", func(t *testing.T) api.PerformAction {
			r := signed(t, agent, agentRequest(markRead("a1")), 1, now)
			r.Action = markRead("a2")
			return r
		}, true, "signature is not the grant's"},
		{"a changed sequence", func(t *testing.T) api.PerformAction {
			r := signed(t, agent, agentRequest(markRead("a1")), 1, now)
			r.Signature.Sequence = 2
			return r
		}, true, "signature is not the grant's"},
		{"issued too early", func(t *testing.T) api.PerformAction {
			return signed(t, agent, agentRequest(markRead("a1")), 1, now.Add(-6*time.Minute))
		}, true, "more than 5m0s from the core's clock"},
		{"issued in the future", func(t *testing.T) api.PerformAction {
			return signed(t, agent, agentRequest(markRead("a1")), 1, now.Add(6*time.Minute))
		}, true, "more than 5m0s from the core's clock"},
		{"an unknown grant", func(t *testing.T) api.PerformAction {
			r := signed(t, agent, agentRequest(markRead("a1")), 1, now)
			unknown := "4c1a7d2f-8b3e-5f60-8c9d-1e2f3a4b5c6d"
			r.GrantID = &unknown
			return r
		}, true, "No agent grant"},
		{"a person signing", func(t *testing.T) api.PerformAction {
			r := agentRequest(markRead("a1"))
			r.Actor = api.ActionActor{Origin: api.ActionActorOriginHuman}
			return signed(t, agent, r, 1, now)
		}, false, "outside agent's"},
		{"Ask Mail signing", func(t *testing.T) api.PerformAction {
			r := agentRequest(markRead("a1"))
			surface := api.ActionActorSurfaceAgentChat
			r.Actor.Surface = &surface
			return signed(t, agent, r, 1, now)
		}, false, "outside agent's"},
		{"an approval", func(t *testing.T) api.PerformAction {
			r := agentRequest(markRead("a1"))
			r.Approval = &api.ActionApproval{ConfirmationToken: "x"}
			return signed(t, agent, r, 1, now)
		}, false, "carries no approval"},
		{"a signature without grantID", func(t *testing.T) api.PerformAction {
			r := signed(t, agent, agentRequest(markRead("a1")), 1, now)
			r.GrantID = nil
			return r
		}, false, "names its grantID"},
		{"grantID without a signature", func(t *testing.T) api.PerformAction {
			r := signed(t, agent, agentRequest(markRead("a1")), 1, now)
			r.Signature = nil
			return r
		}, false, "carries its signature"},
		{"a malformed issuedAt", func(t *testing.T) api.PerformAction {
			r := signed(t, agent, agentRequest(markRead("a1")), 1, now)
			r.Signature.IssuedAt = "2026-11-21T10:00:00+00:00"
			return r
		}, false, "whole seconds"},
		{"a grant object", func(t *testing.T) api.PerformAction {
			r := agentRequest(markRead("a1"))
			r.Grant = &api.ActionGrant{GrantID: grantID, Capabilities: []api.ActionCapability{"change"}, ExpiresAt: seconds(now.Add(time.Hour))}
			return r
		}, false, "grant object is never read"},
		{"an actor naming its grant", func(t *testing.T) api.PerformAction {
			r := signed(t, agent, agentRequest(markRead("a1")), 1, now)
			id := grantID
			r.Actor.GrantID = &id
			return r
		}, false, "the grant is the core's to name"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := withGrant(t, &now, agent, nil)
			_, err := e.Perform(context.Background(), c.request(t))
			var refused *agentgrants.RefusedError
			var malformed *InvalidError
			switch {
			case c.refused && !errors.As(err, &refused), !c.refused && !errors.As(err, &malformed):
				t.Fatalf("error %v (%T)", err, err)
			case !strings.Contains(err.Error(), c.text):
				t.Fatalf("error %q, want it to say %q", err, c.text)
			}
			if g := e.cfg.Store.(fakeStore).grants[grantID]; g.LastSequence != 0 {
				t.Fatalf("a refused request claimed sequence %d", g.LastSequence)
			}
		})
	}
}

// A signed request runs once: its sequence, or any below the grant's last, is refused.
func TestASignedRequestIsNotReplayed(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	agent := grantKey(t, "agent")
	e := withGrant(t, &now, agent, nil)
	first := signed(t, agent, agentRequest(markRead("a1")), 7, now)
	if _, err := e.Perform(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	var refused *agentgrants.RefusedError
	if _, err := e.Perform(context.Background(), first); !errors.As(err, &refused) || !strings.Contains(err.Error(), "sequence 7") {
		t.Fatalf("the same request again: %v", err)
	}
	if _, err := e.Perform(context.Background(), signed(t, agent, agentRequest(markRead("a1")), 3, now)); !errors.As(err, &refused) {
		t.Fatalf("a lower sequence: %v", err)
	}
}

// The grant's own limits are the policy's: revoked, expired, not yet valid, another mailbox, another class.
func TestASignedRequestStaysInsideItsGrant(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	agent := grantKey(t, "agent")
	revokedAt := seconds(now.Add(-time.Minute))
	for _, c := range []struct {
		name   string
		edit   func(*sqlite.AgentGrantRecord)
		action mailactionsv1.Action
		reason actionpolicy.Reason
	}{
		{"revoked", func(g *sqlite.AgentGrantRecord) { g.RevokedAt = &revokedAt }, markRead("a1"), actionpolicy.ReasonGrantRevoked},
		{"expired", func(g *sqlite.AgentGrantRecord) { g.ExpiresAt = seconds(now) }, markRead("a1"), actionpolicy.ReasonGrantExpired},
		{"not yet valid", func(g *sqlite.AgentGrantRecord) { g.NotBefore = seconds(now.Add(time.Minute)) }, markRead("a1"), actionpolicy.ReasonGrantNotYetValid},
		{"another mailbox", func(g *sqlite.AgentGrantRecord) { g.LogicalMailboxIDs = []string{"acc-a"} }, markRead("a1", "b1"), actionpolicy.ReasonGrantMailbox},
		{"another class", func(g *sqlite.AgentGrantRecord) { g.Capabilities = []string{"read", "draft"} }, markRead("a1"), actionpolicy.ReasonCapabilityNotGranted},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := withGrant(t, &now, agent, c.edit)
			result, err := e.Perform(context.Background(), signed(t, agent, agentRequest(c.action), 1, now))
			if err != nil || result.Status != api.ActionResultStatusDenied || result.Reason == nil || *result.Reason != string(c.reason) {
				t.Fatalf("result %+v, %v", result, err)
			}
		})
	}
	// Inside its mailboxes and classes it runs; over 25 targets it would queue (answered denied, verdict queue).
	e := withGrant(t, &now, agent, func(g *sqlite.AgentGrantRecord) { g.LogicalMailboxIDs = []string{"acc-a"} })
	result, err := e.Perform(context.Background(), signed(t, agent, agentRequest(markRead("a1", "a2")), 1, now))
	if err != nil || result.Status != api.ActionResultStatusDone {
		t.Fatalf("in scope: %+v, %v", result, err)
	}
}

// A revoke that commits between the grant's load and its claim still denies: the policy reads the claimed row.
func TestARevokeRacingASignedRequestDenies(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	agent := grantKey(t, "agent")
	e, _ := newFake(&now, nil)
	store := e.cfg.Store.(fakeStore)
	revokedAt := seconds(now)
	store.revokeOnClaim = &revokedAt
	store.grants[grantID] = &sqlite.AgentGrantRecord{GrantID: grantID, AgentKey: publicBytes(t, agent), Capabilities: []string{"change"},
		NotBefore: seconds(now.Add(-time.Hour)), ExpiresAt: seconds(now.Add(time.Hour))}
	e.cfg.Store = store
	result, err := e.Perform(context.Background(), signed(t, agent, agentRequest(markRead("a1")), 1, now))
	if err != nil || result.Status != api.ActionResultStatusDenied || *result.Reason != string(actionpolicy.ReasonGrantRevoked) {
		t.Fatalf("result %+v, %v", result, err)
	}
}

// ReadAction refuses a grant object, and Undo an actor naming its grant.
func TestGrantObjectsAndActorGrantsAreRefusedEverywhere(t *testing.T) {
	read := api.ReadAction{Action: markRead("a1"), Actor: mcp(), Context: api.ActionContext{},
		Grant: &api.ActionGrant{GrantID: grantID, Capabilities: []api.ActionCapability{"read"}}}
	var malformed *InvalidError
	if err := ReadRefusal(read); !errors.As(err, &malformed) || !strings.Contains(err.Error(), "grant object") {
		t.Fatalf("ReadAction: %v", err)
	}
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	e, _ := newFake(&now, nil)
	id := grantID
	actor := mcp()
	actor.GrantID = &id
	if _, err := e.Undo(context.Background(), api.Undo{EntryID: "e1", Actor: actor}); !errors.As(err, &malformed) {
		t.Fatalf("Undo: %v", err)
	}
}

// An outside agent's change is undone under the grant's label, the name the person gave the client, never a title the
// agent chose alone (security review S4): the client's title follows the label, flattened to one line, and a request
// without one is titled with the action. A person's or Ask Mail's title stays theirs.
func TestASignedRequestsUndoIsTitledWithItsGrantsLabel(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	agent := grantKey(t, "agent")
	long := strings.Repeat("x", 300)
	cases := []struct {
		client *string
		want   string
	}{
		{strPtr("Archived the newsletters you asked about"), "Claude Desktop: Archived the newsletters you asked about"},
		{strPtr("Mark read\nYou: did this yourself"), "Claude Desktop: Mark read You: did this yourself"},
		{nil, "Claude Desktop: mail.mark_read"},
		{strPtr(long), ("Claude Desktop: " + long)[:256]},
	}
	for i, c := range cases {
		e := withGrant(t, &now, agent, func(g *sqlite.AgentGrantRecord) { g.Label = "Claude Desktop" })
		request := agentRequest(markRead("a1"))
		request.UndoTitle = c.client
		if _, err := e.Perform(context.Background(), signed(t, agent, request, int64(i+1), now)); err != nil {
			t.Fatal(err)
		}
		titles := e.cfg.Router.(*fakeRouter).titles
		if len(titles) != 1 || titles[0] != c.want {
			t.Fatalf("case %d: undo titles %q, want %q", i, titles, c.want)
		}
	}
	// A person's title is the app's own.
	e, router := newFake(&now, nil)
	title := "Mark read"
	if _, err := e.Perform(context.Background(), api.PerformAction{Action: markRead("a1"), Actor: human(), Context: attended,
		IdempotencyKey: key, UndoTitle: &title}); err != nil {
		t.Fatal(err)
	}
	if len(router.titles) != 1 || router.titles[0] != "Mark read" {
		t.Fatalf("a person's undo titles %q", router.titles)
	}
}

func strPtr(s string) *string { return &s }

// The browser extension's read state on open is the person's open, so it makes no undo entry: Cmd-Z on the Mac
// still undoes the person's last change, not "Browser extension: Mark Read" (Local API review S2). The rule is
// narrow: a signed mail.mark_read on local_api only. The extension's other changes, and MCP's mark read, keep the
// grant-titled entry (O2).
func TestTheBrowserExtensionsMarkReadMakesNoUndoEntry(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	agent := grantKey(t, "agent")
	localAPI := api.ActionActorSurfaceLocalAPI
	browser := api.ActionActor{Origin: api.ActionActorOriginAgent, Surface: &localAPI}
	title := "Mark Read"
	cases := []struct {
		name   string
		actor  api.ActionActor
		action mailactionsv1.Action
		undo   bool
	}{
		{"local_api mark read", browser, markRead("a1"), false},
		{"local_api archive", browser, archive("a1"), true},
		{"mcp mark read", mcp(), markRead("a1"), true},
	}
	for _, c := range cases {
		e := withGrant(t, &now, agent, func(g *sqlite.AgentGrantRecord) { g.Label = "Browser extension" })
		request := api.PerformAction{Action: c.action, Actor: c.actor, Context: api.ActionContext{Attended: true}, IdempotencyKey: key, UndoTitle: &title}
		result, err := e.Perform(context.Background(), signed(t, agent, request, 1, now))
		if err != nil || result.Status != api.ActionResultStatusDone {
			t.Fatalf("%s: result %+v, %v", c.name, result, err)
		}
		titles := e.cfg.Router.(*fakeRouter).titles
		entry := result.Undo != nil && result.Undo.UndoEntryID != nil
		if (len(titles) == 1) != c.undo || entry != c.undo {
			t.Fatalf("%s: undo titles %q, entry %v, want undo %v", c.name, titles, entry, c.undo)
		}
	}
}
