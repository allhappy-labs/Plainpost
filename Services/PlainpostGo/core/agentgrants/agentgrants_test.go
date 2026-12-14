package agentgrants

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Canonical is RFC 8785 over the values a signed body holds: sorted members (by UTF-16 code units), JSON's required
// escapes only, integers; anything it can't write the same in every reader is refused.
func TestCanonicalJSON(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`{ "b": 1, "a": [true, false, null, {"z": "", "y": -0}] }`, `{"a":[true,false,null,{"y":0,"z":""}],"b":1}`},
		{`"é 😀\u001f\/"`, "\"é 😀\\u001f/\""},
		{`"\"\\\b\f\n\r\t"`, `"\"\\\b\f\n\r\t"`},
		// UTF-16 order puts U+FB33 (one unit, 0xFB33) after U+1F600 (surrogates 0xD83D...): UTF-8 order would not.
		{`{"דּ": 1, "😀": 2, "a": 3}`, "{\"a\":3,\"😀\":2,\"דּ\":1}"},
		{`9007199254740991`, `9007199254740991`},
		{`[]`, `[]`},
	} {
		got, err := Canonical([]byte(c.in))
		if err != nil || string(got) != c.want {
			t.Errorf("Canonical(%s) = %s, %v; want %s", c.in, got, err, c.want)
		}
	}
	for _, refused := range []string{`1.5`, `1e3`, `9007199254740992`, `{"a": 1, "a": 2}`, `[1] [2]`, `{`, `"a`} {
		if got, err := Canonical([]byte(refused)); err == nil {
			t.Errorf("Canonical(%s) = %s, want a refusal", refused, got)
		}
	}
}

// The transcript's fields, each length-prefixed: a change to any one changes the bytes.
func TestTranscriptFraming(t *testing.T) {
	id, _ := ParseUUID("13d72948-17a8-51a7-bc6d-8898957ba049")
	var digest [32]byte
	got := Transcript(id, 1, "PerformAction", digest, "2026-11-21T10:00:00Z")
	if !strings.HasPrefix(string(got), "\x00\x00\x00\x1dPlainpost.CoreAgentRequest.v1\x00\x00\x00\x02\x00\x01\x00\x00\x00\x10") {
		t.Fatalf("transcript head %q", got[:60])
	}
	if want := 7*4 + len(Domain) + 2 + 16 + 8 + len("PerformAction") + 32 + 20; len(got) != want {
		t.Fatalf("transcript is %d bytes, want %d", len(got), want)
	}
	if _, ok := ParseUUID("13D72948-17A8-51A7-BC6D-8898957BA049"); ok {
		t.Fatal("an uppercase UUID parsed")
	}
}

func issueRequest() api.IssueAgentGrant {
	return api.IssueAgentGrant{IdempotencyKey: "0f1e2d3c-4b5a-4968-8776-655443322110", Label: "Claude Desktop", ClientName: "claude-desktop",
		AgentKey:     "BJODLBL567OX-_r50Crfs-ZDbmEaZpFsahEX3o6_Eq6qhF0tJax6QHS8-99xbGEJoD8xMpJ_kZB332E83jho1bg",
		Capabilities: []api.ActionCapability{"read", "change"}, AllMailboxes: true, ExpiresAt: 1795255200 + 86400, IssuedBy: api.ActionActor{Origin: api.ActionActorOriginHuman}}
}

// Issue keeps what the person approved, and refuses what no grant may say.
func TestIssueValidatesTheGrant(t *testing.T) {
	now := time.Unix(1795255200, 0).UTC()
	record, err := Issue(issueRequest(), now)
	if err != nil {
		t.Fatal(err)
	}
	if record.GrantID != GrantIDFor(issueRequest().IdempotencyKey) || record.NotBefore != 1795255200 || record.IssuedAt != 1795255200 ||
		len(record.AgentKey) != AgentKeyLength || record.LogicalMailboxIDs != nil || len(record.IssueFingerprint) != 64 {
		t.Fatalf("record %+v", record)
	}
	agentSurface := api.ActionActorSurfaceMcp
	grant := "13d72948-17a8-51a7-bc6d-8898957ba049"
	before := 1795255200.0 + 90000
	for name, edit := range map[string]func(*api.IssueAgentGrant){
		"an agent issuing": func(r *api.IssueAgentGrant) {
			r.IssuedBy = api.ActionActor{Origin: api.ActionActorOriginAgent, Surface: &agentSurface}
		},
		"an issuer with a grant": func(r *api.IssueAgentGrant) { r.IssuedBy.GrantID = &grant },
		"no class":               func(r *api.IssueAgentGrant) { r.Capabilities = nil },
		"a class twice":          func(r *api.IssueAgentGrant) { r.Capabilities = []api.ActionCapability{"read", "read"} },
		"an unknown class":       func(r *api.IssueAgentGrant) { r.Capabilities = []api.ActionCapability{"export"} },
		"no mailbox":             func(r *api.IssueAgentGrant) { r.AllMailboxes, r.LogicalMailboxIDs = false, []string{} },
		"a null mailbox list":    func(r *api.IssueAgentGrant) { r.AllMailboxes, r.LogicalMailboxIDs = false, nil },
		"every mailbox and some": func(r *api.IssueAgentGrant) { r.LogicalMailboxIDs = []string{"acct"} },
		"expired":                func(r *api.IssueAgentGrant) { r.ExpiresAt = 1795255200 },
		"past 90 days":           func(r *api.IssueAgentGrant) { r.ExpiresAt = 1795255200 + 90*86400 + 1 },
		"starting after its end": func(r *api.IssueAgentGrant) { r.NotBefore = &before },
		"a compressed key":       func(r *api.IssueAgentGrant) { r.AgentKey = "A" + r.AgentKey[1:] },
		"a padded key":           func(r *api.IssueAgentGrant) { r.AgentKey += "=" },
		"a key that isn't UUID":  func(r *api.IssueAgentGrant) { r.IdempotencyKey = strings.ToUpper(r.IdempotencyKey) },
	} {
		request := issueRequest()
		edit(&request)
		var invalid *InvalidError
		if _, err := Issue(request, now); !errors.As(err, &invalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// 90 days to the second is allowed.
	request := issueRequest()
	request.ExpiresAt = 1795255200 + 90*86400
	if _, err := Issue(request, now); err != nil {
		t.Fatalf("90 days: %v", err)
	}
}

// State reads a grant at a time, revocation first.
func TestState(t *testing.T) {
	revoked := 150.0
	g := sqlite.AgentGrantRecord{NotBefore: 100, ExpiresAt: 200}
	for at, want := range map[int64]api.AgentGrantState{99: api.AgentGrantStateNotYetValid, 100: api.AgentGrantStateActive,
		199: api.AgentGrantStateActive, 200: api.AgentGrantStateExpired} {
		if got := State(g, time.Unix(at, 0)); got != want {
			t.Errorf("at %d: %s, want %s", at, got, want)
		}
	}
	g.RevokedAt = &revoked
	if got := State(g, time.Unix(120, 0)); got != api.AgentGrantStateRevoked {
		t.Errorf("revoked: %s", got)
	}
}
