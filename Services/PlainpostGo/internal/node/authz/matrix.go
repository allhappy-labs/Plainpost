package authz

// Act is what a request does, in the words of the design's role table (§2.4).
type Act string

const (
	// ActDescribe reads what the Node offers: capabilities, status, descriptors.
	ActDescribe Act = "node.describe"
	// ActMailRead reads mail, calendar, search and the person's settings, and asks
	// the Node to sync now.
	ActMailRead Act = "mail.read"
	// ActMailMutate submits a signed operation (/v1/mutations). What an agent needs
	// depends on the operation's kind, so the route-level check names no capability.
	ActMailMutate Act = "mail.mutate"
	// ActMailChange changes conversation state that is not provider truth: a
	// conversation object's put or delete (a pin, a read state, an assignment, a
	// comment …; conversation-state design §3.3). Which objects a person may write
	// is the conversation-object service's scope check (internal/node/convobject).
	ActMailChange Act = "mail.change"
	// ActDraftWrite uploads a draft's content ahead of its save_draft operation.
	ActDraftWrite Act = "mail.draft"
	// ActCalendarChange submits a calendar command (event edit, invitation reply).
	ActCalendarChange Act = "calendar.change"
	// ActSettingsChange writes the person's records and settings: user records
	// (rules, templates, reminders, notification filters), search settings and the
	// notification policy.
	ActSettingsChange Act = "settings.change"
	// ActProvidersConfigure imports, authorizes, assigns or removes a provider
	// credential or connection (mail and calendar).
	ActProvidersConfigure Act = "providers.configure"
	// ActTrustRead reads the trust chain, a join offer, or device activity.
	ActTrustRead Act = "trust.read"
	// ActTrustChange submits a signed trust transition, a join offer or a recovery
	// confirmation. The chain's own rules decide which transition this device may
	// sign (who may admit, remove, change a role); the policy point only keeps
	// non-devices out.
	ActTrustChange Act = "trust.change"
	// ActCentralLink links the Node to Central, unlinks it, or asks for the link's
	// deletion order.
	ActCentralLink Act = "central.link"
	// ActPushToken registers or removes this device's own push token.
	ActPushToken Act = "device.push-token"
	// ActTenantErase erases the tenant, asks for an erase authorization, or fetches the Central link deletion order an
	// erase sends to Central.
	ActTenantErase Act = "tenant.erase"
	// ActEraseCancel cancels a scheduled erase: open to any member (owner decision
	// 2026-11-20).
	ActEraseCancel Act = "tenant.erase-cancel"
	// ActAccountExport downloads the full account export.
	ActAccountExport Act = "account.export"
	// ActBackup starts an on-demand backup.
	ActBackup Act = "operations.backup"
	// ActGrantIssue issues an agent grant for the issuer's own person (TF-15).
	ActGrantIssue Act = "grant.issue"
	// ActGrantRevoke revokes an agent grant (TF-15): an admin any in the tenant, a
	// member their own person's, an agent its own.
	ActGrantRevoke Act = "grant.revoke"
)

// Resource is what an act applies to, where the decision depends on it.
type Resource struct {
	// PersonID is the person the target belongs to (a grant's person for
	// ActGrantRevoke).
	PersonID [16]byte
	// GrantID is the target grant (ActGrantRevoke).
	GrantID [16]byte
	// Capability is what an agent needs for this request, for an act whose need
	// depends on the request (ActMailMutate: the operation's kind). Zero names none,
	// and such an act is then refused to an agent.
	Capability Capability
}

// agentRule is what an agent grant needs for an act.
type agentRule uint8

const (
	// agentNever: no grant carries this act (design §2.5: trust changes, grants,
	// tenant erase, export, credentials, and every admin-only act).
	agentNever agentRule = iota
	// agentAnyGrant: any valid grant may (it only describes the Node).
	agentAnyGrant
	// agentCapability: the grant holds rule.capability.
	agentCapability
	// agentByResource: the grant holds the Resource's Capability.
	agentByResource
	// agentOwnGrant: the grant is the Resource's grant (give up).
	agentOwnGrant
)

type rule struct {
	admin bool
	// member: a member device may.
	member bool
	// memberOwnPerson: a member may only for a Resource of their own person.
	memberOwnPerson bool
	agent           agentRule
	capability      Capability
}

// matrix is the design's §2.4 role table with the §2.5 agent column, over the acts
// the Node serves. Device admission, removal and role changes are not acts here:
// they are signed trust transitions (ActTrustChange), and the chain decides them.
var matrix = map[Act]rule{
	ActDescribe:           {admin: true, member: true, agent: agentAnyGrant},
	ActMailRead:           {admin: true, member: true, agent: agentCapability, capability: CapabilityRead},
	ActMailMutate:         {admin: true, member: true, agent: agentByResource},
	ActMailChange:         {admin: true, member: true, agent: agentCapability, capability: CapabilityChange},
	ActDraftWrite:         {admin: true, member: true, agent: agentCapability, capability: CapabilityDraft},
	ActCalendarChange:     {admin: true, member: true, agent: agentCapability, capability: CapabilityChange},
	ActSettingsChange:     {admin: true, member: true},
	ActProvidersConfigure: {admin: true, member: true},
	ActTrustRead:          {admin: true, member: true},
	ActTrustChange:        {admin: true, member: true},
	ActCentralLink:        {admin: true, member: true},
	ActPushToken:          {admin: true, member: true},
	ActTenantErase:        {admin: true},
	ActEraseCancel:        {admin: true, member: true},
	ActAccountExport:      {admin: true},
	ActBackup:             {admin: true},
	ActGrantIssue:         {admin: true, member: true},
	ActGrantRevoke:        {admin: true, memberOwnPerson: true, agent: agentOwnGrant},
}

// Acts lists every act the matrix knows, for tests and documentation.
func Acts() []Act {
	acts := make([]Act, 0, len(matrix))
	for act := range matrix {
		acts = append(acts, act)
	}
	return acts
}

// Decide reports whether principal may perform act on resource. An unknown act, an
// unknown principal kind and an unknown role are refused. An agent needs both its
// grant's capability and its person's role: a grant is never more than its person.
func Decide(principal Principal, act Act, resource Resource) bool {
	rule, known := matrix[act]
	if !known {
		return false
	}
	switch principal.Kind {
	case KindDevice:
		return rule.allowsRole(principal, resource)
	case KindAgent:
		return principal.GrantID != [16]byte{} && rule.allowsRole(principal, resource) && rule.allowsAgent(principal, resource)
	}
	return false
}

func (rule rule) allowsRole(principal Principal, resource Resource) bool {
	switch principal.Role {
	case RoleAdmin:
		return rule.admin
	case RoleMember:
		if rule.member {
			return true
		}
		return rule.memberOwnPerson && principal.PersonID != [16]byte{} && resource.PersonID == principal.PersonID
	}
	return false
}

func (rule rule) allowsAgent(principal Principal, resource Resource) bool {
	switch rule.agent {
	case agentAnyGrant:
		return true
	case agentCapability:
		return principal.Capabilities.Has(rule.capability)
	case agentByResource:
		return principal.Capabilities.Has(resource.Capability)
	case agentOwnGrant:
		return resource.GrantID == principal.GrantID
	}
	return false
}
