// Package authz is the Sync Node's policy point (team-foundations design §3.1): every
// authenticated client route maps to one act in a static table (routes.go), and Decide
// checks a principal against the §2.4 role table and the §2.5 agent capabilities
// (matrix.go) before the route's handler runs. It holds no wire shapes and no state;
// the transports write the refusal in their own problem family.
package authz

import (
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Kind is who signed the request.
type Kind uint8

const (
	// KindDevice is a trusted device of the chain (sessionauth's Principal).
	KindDevice Kind = iota + 1
	// KindAgent is an agent grant acting for one person (design §2.5). Grants arrive
	// with TF-15; until then no request carries one and only tests build this kind.
	KindAgent
)

// Role is a device's trust v2 role. A grant has its person's role.
type Role string

const (
	RoleAdmin  Role = "admin"
	RoleMember Role = "member"
)

// Capability is one thing an agent grant may do (agent-grant.v1 capabilities).
type Capability uint8

const (
	CapabilityRead Capability = 1 << iota
	CapabilityDraft
	CapabilityChange
	CapabilitySend
	CapabilityErase
)

// Capabilities is a set of Capability; the zero value grants nothing.
type Capabilities uint8

// Has reports whether every capability in want is in the set.
func (set Capabilities) Has(want Capability) bool {
	return want != 0 && Capabilities(want)&set == Capabilities(want)
}

// Principal is the policy's view of who asks: the verified request's signer and what
// the chain says about it. It is never self-asserted.
type Principal struct {
	Kind       Kind
	AccountID  identity.AccountID
	DeviceID   identity.DeviceID // the device; for an agent, the grant's issuing device
	NodeID     identity.DeviceID
	TrustEpoch identity.TrustEpoch
	PersonID   [16]byte
	Role       Role
	// GrantID and Capabilities are set for KindAgent only.
	GrantID      [16]byte
	Capabilities Capabilities
}

// Device is the principal of a request sessionauth verified. A device whose role is
// not admin has a member's rights, never more: the chain admits only admin and
// member, so anything else is held to the least a person may do.
func Device(principal sessionauth.Principal) Principal {
	role := RoleMember
	if principal.IsAdmin() {
		role = RoleAdmin
	}
	return Principal{
		Kind:       KindDevice,
		AccountID:  principal.AccountID,
		DeviceID:   principal.ClientID,
		NodeID:     principal.NodeID,
		TrustEpoch: principal.TrustEpoch,
		PersonID:   principal.PersonID,
		Role:       role,
	}
}
