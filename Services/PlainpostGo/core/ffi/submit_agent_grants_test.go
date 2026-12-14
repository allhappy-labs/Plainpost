package ffi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/agentgrants"
	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
)

// The local agent grants through the core (agent-actions slice 7): IssueAgentGrant, AgentGrants and RevokeAgentGrant,
// and a signed PerformAction under an issued grant.

func testAgentKey(t *testing.T, seed string) *ecdsa.PrivateKey {
	t.Helper()
	d := sha256.Sum256([]byte(seed))
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d[:])
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func agentKeyText(t *testing.T, key *ecdsa.PrivateKey) string {
	t.Helper()
	raw, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// callRequest sends request through call.
func callRequest(t *testing.T, handle int64, request map[string]any) api.ResponseEnvelope {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"request": request})
	if err != nil {
		t.Fatal(err)
	}
	return decodeResponse(t, Call(handle, raw))
}

// issueGrant issues a grant to key for capabilities, for a day, under issueKey; it answers the grant.
func issueGrant(t *testing.T, handle int64, issueKey string, key *ecdsa.PrivateKey, mailboxes []string, capabilities ...string) api.AgentGrant {
	t.Helper()
	request := map[string]any{"kind": "IssueAgentGrant", "idempotencyKey": issueKey, "label": "Claude Desktop",
		"clientName": "claude-desktop", "agentKey": agentKeyText(t, key), "capabilities": capabilities,
		"expiresAt": float64(time.Now().Add(24 * time.Hour).Unix()), "issuedBy": person}
	if mailboxes != nil {
		request["logicalMailboxIDs"], request["allMailboxes"] = mailboxes, false
	} else {
		request["allMailboxes"] = true
	}
	response := callRequest(t, handle, request)
	if !response.Ok || response.Result.AgentGrantResult == nil {
		t.Fatalf("IssueAgentGrant = %+v (error %+v)", response, response.Error)
	}
	return response.Result.AgentGrantResult.Grant
}

// signRequest adds grantID and its signature (sequence, issuedAt) to request, signed by key.
func signRequest(t *testing.T, request map[string]any, grantID string, key *ecdsa.PrivateKey, sequence int64, issuedAt time.Time) map[string]any {
	t.Helper()
	request["kind"], request["grantID"] = "PerformAction", grantID
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var typed api.PerformAction
	if err := json.Unmarshal(raw, &typed); err != nil {
		t.Fatal(err)
	}
	stamp := issuedAt.UTC().Truncate(time.Second).Format(time.RFC3339)
	typed.Signature = &api.AgentRequestSignature{Sequence: sequence, IssuedAt: stamp}
	transcript, err := agentgrants.RequestTranscript(typed)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := agentgrants.Sign(key, transcript)
	if err != nil {
		t.Fatal(err)
	}
	request["signature"] = map[string]any{"sequence": sequence, "issuedAt": stamp, "value": base64.RawURLEncoding.EncodeToString(signature)}
	return request
}

var mcpAgent = map[string]any{"origin": "agent", "surface": "mcp"}

const (
	issueKey      = "1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f"
	otherIssueKey = "2d3e4f5a-6b7c-4d8e-9fa0-1b2c3d4e5f60"
)

// Issue answers the grant under its derived ID, a retry answers it again, the key can't hold two grants in force,
// the list shows it, and a revoke voids it once.
func TestAgentGrantsAreIssuedListedAndRevoked(t *testing.T) {
	events := newRecorder()
	handle, _ := openIntentCore(t, "", events)
	key := testAgentKey(t, "agent")
	grant := issueGrant(t, handle, issueKey, key, []string{"acct"}, "read", "change")
	if grant.GrantID != agentgrants.GrantIDFor(issueKey) || grant.State != api.AgentGrantStateActive || grant.AgentKey != agentKeyText(t, key) ||
		len(grant.Capabilities) != 2 || len(grant.LogicalMailboxIDs) != 1 || grant.IssuedBy.Origin != api.ActionActorOriginHuman {
		t.Fatalf("issued %+v", grant)
	}
	// The same request again (the app retried) is the same grant; the key with other members is refused.
	request := map[string]any{"kind": "IssueAgentGrant", "idempotencyKey": issueKey, "label": "Claude Desktop", "clientName": "claude-desktop",
		"agentKey": agentKeyText(t, key), "capabilities": []string{"read", "change"}, "allMailboxes": false, "logicalMailboxIDs": []string{"acct"},
		"expiresAt": grant.ExpiresAt, "issuedBy": person}
	if again := callRequest(t, handle, request); !again.Ok || again.Result.AgentGrantResult.Grant.IssuedAt != grant.IssuedAt {
		t.Fatalf("retry %+v", again)
	}
	request["label"] = "Another"
	if other := callRequest(t, handle, request); other.Ok || other.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("the key with another label: %+v", other)
	}
	request["idempotencyKey"] = otherIssueKey
	if held := callRequest(t, handle, request); held.Ok || !strings.Contains(held.Error.Message, "holds this agent key") {
		t.Fatalf("a second grant for the key: %+v", held)
	}
	for _, refused := range []map[string]any{
		{"issuedBy": askMail},
		{"issuedBy": mcpAgent},
		{"agentKey": strings.Repeat("A", 87)},
		{"capabilities": []string{}},
		{"expiresAt": float64(time.Now().Add(91 * 24 * time.Hour).Unix())},
		{"expiresAt": float64(time.Now().Add(-time.Minute).Unix())},
		{"notBefore": float64(time.Now().Add(48 * time.Hour).Unix())},
		{"idempotencyKey": "not-a-uuid-not-a-uuid-not-a-uuid-not"},
		{"allMailboxes": false},
		{"allMailboxes": false, "logicalMailboxIDs": nil},
	} {
		attempt := map[string]any{"kind": "IssueAgentGrant", "idempotencyKey": otherIssueKey, "label": "x", "clientName": "x",
			"agentKey": agentKeyText(t, testAgentKey(t, "fresh")), "capabilities": []string{"read"}, "allMailboxes": true,
			"expiresAt": float64(time.Now().Add(time.Hour).Unix()), "issuedBy": person}
		for k, v := range refused {
			attempt[k] = v
		}
		if response := callRequest(t, handle, attempt); response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
			t.Fatalf("%v: %+v", refused, response)
		}
	}

	list := callRequest(t, handle, map[string]any{"kind": "AgentGrants"})
	if !list.Ok || len(list.Result.AgentGrantsResult.Grants) != 1 || list.Result.AgentGrantsResult.Grants[0].GrantID != grant.GrantID {
		t.Fatalf("AgentGrants %+v", list)
	}
	revoke := map[string]any{"kind": "RevokeAgentGrant", "grantID": grant.GrantID, "revokedBy": person}
	revoked := submitIntent(t, handle, events, 1, revoke)
	if !revoked.Ok || revoked.Result.AgentGrantResult.Grant.State != api.AgentGrantStateRevoked || revoked.Result.AgentGrantResult.Grant.RevokedAt == nil {
		t.Fatalf("revoked %+v", revoked)
	}
	first := *revoked.Result.AgentGrantResult.Grant.RevokedAt
	if again := callRequest(t, handle, revoke); !again.Ok || *again.Result.AgentGrantResult.Grant.RevokedAt != first {
		t.Fatalf("a second revoke: %+v", again)
	}
	revoke["grantID"] = "9e8d7c6b-5a49-5382-9170-6f5e4d3c2b1a"
	if missing := callRequest(t, handle, revoke); missing.Ok || missing.Error.Code != api.CoreErrorCodeNotFound {
		t.Fatalf("an unknown grant: %+v", missing)
	}
	revoke["grantID"], revoke["revokedBy"] = grant.GrantID, mcpAgent
	if agent := callRequest(t, handle, revoke); agent.Ok || agent.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("an agent revoking: %+v", agent)
	}
	// Revoked, the key may be granted again.
	request["label"] = "Claude Desktop"
	if fresh := callRequest(t, handle, request); !fresh.Ok {
		t.Fatalf("a new grant after the revoke: %+v", fresh.Error)
	}
}

// A signed request runs under its grant: journaled with the actor naming the grant, the grant's last use recorded; the
// same request again is refused (forbidden), and a revoked grant is denied.
func TestASignedPerformActionRunsOnceUnderItsGrant(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "m1", 41)
	key := testAgentKey(t, "agent")
	grant := issueGrant(t, handle, issueKey, key, nil, "change")
	request := signRequest(t, map[string]any{"action": map[string]any{"kind": "mail.archive", "messageIDs": []string{"m1"}}, "actor": mcpAgent,
		"context": present, "idempotencyKey": actionKey, "undoWindowMs": 4000}, grant.GrantID, key, 1, time.Now())
	result := actionResult(t, submitIntent(t, handle, events, 1, request))
	if result.Status != api.ActionResultStatusQueued || result.Verdict != api.ActionResultVerdictAllow {
		t.Fatalf("result %+v", result)
	}
	journaled := journaledIntent(t, db, *result.Targets[0].OperationID)
	if journaled.Actor == nil || *journaled.Actor != `{"origin":"agent","surface":"mcp","grantID":"`+grant.GrantID+`"}` {
		t.Fatalf("journaled actor %v", journaled.Actor)
	}
	// The log records the outside agent under its grant, which stands as its run (TF-14 with slice 7).
	if logged := activityLog(t, db); len(logged) != 1 || logged[0].Actor.Origin != activity.OriginAgent ||
		logged[0].Actor.Surface != "mcp" || logged[0].Actor.RunID != grant.GrantID || logged[0].Action != "mail.archive" {
		t.Fatalf("activity %+v", logged)
	}
	list := callRequest(t, handle, map[string]any{"kind": "AgentGrants"})
	if used := list.Result.AgentGrantsResult.Grants[0].LastUsedAt; used == nil {
		t.Fatal("the grant's last use isn't recorded")
	}
	if replayed := submitIntent(t, handle, events, 2, request); replayed.Ok || replayed.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("the same request again: %+v", replayed)
	}
	if revoked := callRequest(t, handle, map[string]any{"kind": "RevokeAgentGrant", "grantID": grant.GrantID, "revokedBy": person}); !revoked.Ok {
		t.Fatal(revoked.Error)
	}
	after := signRequest(t, map[string]any{"action": map[string]any{"kind": "mail.flag", "messageIDs": []string{"m1"}}, "actor": mcpAgent,
		"context": present, "idempotencyKey": otherActionKey}, grant.GrantID, key, 2, time.Now())
	denied := actionResult(t, submitIntent(t, handle, events, 3, after))
	if denied.Status != api.ActionResultStatusDenied || denied.Reason == nil || *denied.Reason != "grant_revoked" {
		t.Fatalf("after the revoke: %+v", denied)
	}
	// A grant object in the payload is never read.
	object := map[string]any{"kind": "PerformAction", "action": map[string]any{"kind": "mail.flag", "messageIDs": []string{"m1"}}, "actor": mcpAgent,
		"context": present, "idempotencyKey": otherActionKey,
		"grant": map[string]any{"grantID": grant.GrantID, "capabilities": []string{"change"}, "notBefore": 0, "expiresAt": 4102444800}}
	if refused := submitIntent(t, handle, events, 4, object); refused.Ok || refused.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("a grant object: %+v", refused)
	}
}

// The browser extension's read state on open (agent-actions section 16) is the agent on local_api under its grant:
// journaled with the grant, logged with the grant as its run (TF-14: no placeholder run), and no undo entry.
func TestTheBrowserExtensionsSignedReadIsLoggedUnderItsGrant(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "m1", 41)
	key := testAgentKey(t, "browser")
	grant := issueGrant(t, handle, issueKey, key, nil, "change")
	extension := map[string]any{"origin": "agent", "surface": "local_api"}
	request := signRequest(t, map[string]any{"action": map[string]any{"kind": "mail.mark_read", "messageIDs": []string{"m1"}}, "actor": extension,
		"context": present, "idempotencyKey": actionKey, "undoTitle": "Read"}, grant.GrantID, key, 1, time.Now())
	result := actionResult(t, submitIntent(t, handle, events, 1, request))
	if result.Verdict != api.ActionResultVerdictAllow || (result.Undo != nil && result.Undo.UndoEntryID != nil) {
		t.Fatalf("result %+v", result)
	}
	journaled := journaledIntent(t, db, *result.Targets[0].OperationID)
	if journaled.Actor == nil || *journaled.Actor != `{"origin":"agent","surface":"local_api","grantID":"`+grant.GrantID+`"}` {
		t.Fatalf("journaled actor %v", journaled.Actor)
	}
	if logged := activityLog(t, db); len(logged) != 1 || logged[0].Actor.Origin != activity.OriginAgent ||
		logged[0].Actor.Surface != "local_api" || logged[0].Actor.RunID != grant.GrantID || logged[0].Action != "mail.mark_read" {
		t.Fatalf("activity %+v", logged)
	}
}

// A reader core issues and revokes nothing; it lists.
func TestAReaderCoreListsButDoesNotWriteAgentGrants(t *testing.T) {
	events := newRecorder()
	handle, _ := openIntentCore(t, "", events)
	issueGrant(t, handle, issueKey, testAgentKey(t, "agent"), nil, "read")
	dir := lookup(handle).config.DataDir
	raw, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "reader", "dataDir": dir})
	reader := Open(raw, newRecorder().host())
	if reader <= 0 {
		t.Fatalf("Open = %d", reader)
	}
	t.Cleanup(func() { Close(reader) })
	if list := callRequest(t, reader, map[string]any{"kind": "AgentGrants"}); !list.Ok || len(list.Result.AgentGrantsResult.Grants) != 1 {
		t.Fatalf("reader AgentGrants %+v", list)
	}
	revoke := map[string]any{"kind": "RevokeAgentGrant", "grantID": agentgrants.GrantIDFor(issueKey), "revokedBy": person}
	if response := callRequest(t, reader, revoke); response.Ok || response.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("reader RevokeAgentGrant %+v", response)
	}
	var revokedAt *float64
	if g, err := lookup(handle).sync.store.AgentGrant(context.Background(), agentgrants.GrantIDFor(issueKey)); err != nil || g == nil {
		t.Fatalf("AgentGrant %v, %v", g, err)
	} else {
		revokedAt = g.RevokedAt
	}
	if revokedAt != nil {
		t.Fatal("a reader revoked the grant")
	}
}

// A signed request the core refuses before the policy says why (security review S3), so the CLI re-signs a stale
// clock or a used sequence once and tells the person apart "not approved" from "signed wrong".
func TestARefusedSignedRequestSaysWhy(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "m1", 41)
	key := testAgentKey(t, "agent")
	grant := issueGrant(t, handle, issueKey, key, nil, "change")
	action := func(idempotencyKey string) map[string]any {
		return map[string]any{"action": map[string]any{"kind": "mail.flag", "messageIDs": []string{"m1"}}, "actor": mcpAgent,
			"context": present, "idempotencyKey": idempotencyKey}
	}
	accepted := signRequest(t, action(actionKey), grant.GrantID, key, 5, time.Now())
	if result := actionResult(t, submitIntent(t, handle, events, 1, accepted)); result.Verdict != api.ActionResultVerdictAllow {
		t.Fatalf("result %+v", result)
	}
	cases := []struct {
		name    string
		request map[string]any
		want    api.AgentRefusal
	}{
		{"unknown grant", signRequest(t, action(otherActionKey), "6f1e2d3c-4b5a-4968-8776-655443322110", key, 6, time.Now()), api.AgentRefusalUnknownGrant},
		{"another key", signRequest(t, action(otherActionKey), grant.GrantID, testAgentKey(t, "other"), 6, time.Now()), api.AgentRefusalBadSignature},
		{"stale clock", signRequest(t, action(otherActionKey), grant.GrantID, key, 6, time.Now().Add(-10*time.Minute)), api.AgentRefusalIssuedAtSkew},
		{"used sequence", signRequest(t, action(otherActionKey), grant.GrantID, key, 5, time.Now()), api.AgentRefusalSequenceReplayed},
	}
	for i, c := range cases {
		response := submitIntent(t, handle, events, uint64(2+i), c.request)
		if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeForbidden {
			t.Fatalf("%s: %+v", c.name, response)
		}
		if response.Error.AgentRefusal == nil || *response.Error.AgentRefusal != c.want {
			t.Fatalf("%s: agentRefusal %v, want %s (%s)", c.name, response.Error.AgentRefusal, c.want, response.Error.Message)
		}
	}
}
