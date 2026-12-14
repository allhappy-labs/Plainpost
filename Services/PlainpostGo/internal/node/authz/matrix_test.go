package authz

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// The design's role table (§2.4) and agent column (§2.5), written out: a change to
// who may do what changes this table and the matrix together.
type expectation struct {
	admin, member bool
	// agent is what a grant needs: "" never, "any" any grant, a capability's name, or
	// "resource" (the request names the capability) or "own" (its own grant).
	agent string
}

var designTable = map[Act]expectation{
	ActDescribe:           {true, true, "any"},
	ActMailRead:           {true, true, "read"},
	ActMailMutate:         {true, true, "resource"},
	ActMailChange:         {true, true, "change"},
	ActDraftWrite:         {true, true, "draft"},
	ActCalendarChange:     {true, true, "change"},
	ActSettingsChange:     {true, true, ""},
	ActProvidersConfigure: {true, true, ""},
	ActTrustRead:          {true, true, ""},
	ActTrustChange:        {true, true, ""},
	ActCentralLink:        {true, true, ""},
	ActPushToken:          {true, true, ""},
	ActTenantErase:        {true, false, ""},
	ActEraseCancel:        {true, true, ""},
	ActAccountExport:      {true, false, ""},
	ActBackup:             {true, false, ""},
	ActGrantIssue:         {true, true, ""},
	ActGrantRevoke:        {true, false, "own"}, // a member: only their own person's (below)
}

var capabilityNames = map[string]Capability{
	"read": CapabilityRead, "draft": CapabilityDraft, "change": CapabilityChange, "send": CapabilitySend, "erase": CapabilityErase,
}

const allCapabilities = Capabilities(CapabilityRead | CapabilityDraft | CapabilityChange | CapabilitySend | CapabilityErase)

var (
	person      = [16]byte{1}
	otherPerson = [16]byte{2}
	grant       = [16]byte{3}
	otherGrant  = [16]byte{4}
)

func device(role Role) Principal {
	return Principal{Kind: KindDevice, Role: role, PersonID: person}
}

func agent(role Role, capabilities Capabilities) Principal {
	return Principal{Kind: KindAgent, Role: role, PersonID: person, GrantID: grant, Capabilities: capabilities}
}

func TestMatrixCoversEveryActOfTheDesign(t *testing.T) {
	for _, act := range Acts() {
		if _, ok := designTable[act]; !ok {
			t.Errorf("act %q has no row in the design table", act)
		}
	}
	for act := range designTable {
		if _, ok := matrix[act]; !ok {
			t.Errorf("design act %q is missing from the matrix", act)
		}
	}
}

func TestMatrixAdminMemberAgent(t *testing.T) {
	for act, want := range designTable {
		t.Run(string(act), func(t *testing.T) {
			if got := Decide(device(RoleAdmin), act, Resource{}); got != want.admin {
				t.Errorf("admin = %v, want %v", got, want.admin)
			}
			if got := Decide(device(RoleMember), act, Resource{}); got != want.member {
				t.Errorf("member = %v, want %v", got, want.member)
			}
			testAgentColumn(t, act, want)
		})
	}
}

func testAgentColumn(t *testing.T, act Act, want expectation) {
	t.Helper()
	// An agent with every capability, as its admin person's grant: only the
	// agent column limits it.
	full := agent(RoleAdmin, allCapabilities)
	switch want.agent {
	case "":
		if Decide(full, act, Resource{Capability: CapabilityRead, GrantID: grant, PersonID: person}) {
			t.Error("an agent grant may perform a never-grantable act")
		}
	case "any":
		if !Decide(agent(RoleMember, 0), act, Resource{}) {
			t.Error("a grant without capabilities is refused an any-grant act")
		}
	case "resource":
		if Decide(full, act, Resource{}) {
			t.Error("an agent passes an act whose capability the request didn't name")
		}
		for name, capability := range capabilityNames {
			if !Decide(agent(RoleMember, Capabilities(capability)), act, Resource{Capability: capability}) {
				t.Errorf("a grant holding %s is refused a request needing it", name)
			}
			if Decide(agent(RoleMember, allCapabilities&^Capabilities(capability)), act, Resource{Capability: capability}) {
				t.Errorf("a grant without %s passes a request needing it", name)
			}
		}
	case "own":
		if !Decide(agent(RoleMember, 0), act, Resource{GrantID: grant, PersonID: person}) {
			t.Error("an agent is refused giving up its own grant")
		}
		if Decide(full, act, Resource{GrantID: otherGrant, PersonID: person}) {
			t.Error("an agent revokes another grant")
		}
	default:
		need := capabilityNames[want.agent]
		if !Decide(agent(RoleMember, Capabilities(need)), act, Resource{}) {
			t.Errorf("a grant holding exactly %s is refused", want.agent)
		}
		if Decide(agent(RoleMember, allCapabilities&^Capabilities(need)), act, Resource{}) {
			t.Errorf("a grant without %s passes", want.agent)
		}
	}
	// A grant is never more than its person: a member's grant gets no admin-only act.
	if !want.member && want.agent != "own" && Decide(agent(RoleMember, allCapabilities), act, Resource{Capability: CapabilityRead}) {
		t.Error("a member's grant passes an admin-only act")
	}
}

func TestGrantRevokeFollowsThePerson(t *testing.T) {
	if !Decide(device(RoleAdmin), ActGrantRevoke, Resource{PersonID: otherPerson}) {
		t.Error("an admin may revoke any grant in the tenant")
	}
	if !Decide(device(RoleMember), ActGrantRevoke, Resource{PersonID: person}) {
		t.Error("a member may revoke their own person's grant")
	}
	if Decide(device(RoleMember), ActGrantRevoke, Resource{PersonID: otherPerson}) {
		t.Error("a member revoked another person's grant")
	}
	noPerson := device(RoleMember)
	noPerson.PersonID = [16]byte{}
	if Decide(noPerson, ActGrantRevoke, Resource{}) {
		t.Error("a member without a person matched an empty resource")
	}
	if Decide(agent(RoleMember, allCapabilities), ActGrantRevoke, Resource{PersonID: otherPerson, GrantID: grant}) {
		t.Error("a member's agent gave up its grant on another person's record")
	}
}

func TestDecideRefusesWhatItDoesNotKnow(t *testing.T) {
	if Decide(device(RoleAdmin), Act("mail.unknown"), Resource{}) {
		t.Error("an unknown act was allowed")
	}
	if Decide(Principal{Role: RoleAdmin}, ActMailRead, Resource{}) {
		t.Error("a principal without a kind was allowed")
	}
	if Decide(Principal{Kind: KindDevice, Role: "owner"}, ActMailRead, Resource{}) {
		t.Error("an unknown role was allowed")
	}
	noGrant := agent(RoleAdmin, allCapabilities)
	noGrant.GrantID = [16]byte{}
	if Decide(noGrant, ActDescribe, Resource{}) {
		t.Error("an agent without a grant ID was allowed")
	}
}

func TestDeviceHoldsANonAdminToAMember(t *testing.T) {
	for _, role := range []string{"", "member", "owner", "Admin"} {
		if got := Device(sessionauth.Principal{Role: role}).Role; got != RoleMember {
			t.Errorf("role %q = %q, want member", role, got)
		}
	}
	got := Device(sessionauth.Principal{Role: sessionauth.RoleAdmin, PersonID: person})
	if got.Kind != KindDevice || got.Role != RoleAdmin || got.PersonID != person {
		t.Errorf("admin device = %#v", got)
	}
}
