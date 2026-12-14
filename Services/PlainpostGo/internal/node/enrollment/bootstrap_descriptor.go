package enrollment

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// bootstrapDescriptorKind is the verifier of a v3 Server Setup file: a
// purpose, genesis or replace. (v1 and v2 were Central enrollments.)
const bootstrapDescriptorKind = "sync-node.bootstrap-verifier.v3"

// Bootstrap purposes of a verifier.
const (
	BootstrapPurposeGenesis = "genesis"
	BootstrapPurposeReplace = "replace"
)

// ErrBootstrapUnavailable is the single public classification for a missing,
// invalid, mismatched, active, or consumed owner-bootstrap binding.
var ErrBootstrapUnavailable = fmt.Errorf("node bootstrap is unavailable")

// ErrBootstrapNotStarted is ErrBootstrapUnavailable while the Node has not yet
// published its activation (it is still starting). A caller sees the same
// answer, but no credential was checked, so the bootstrap failure limiter
// doesn't charge it: a device retrying while a Node starts isn't locked out.
var ErrBootstrapNotStarted = fmt.Errorf("%w: not started", ErrBootstrapUnavailable)

// BootstrapCredential is the short-lived bearer value received by the Node.
// Callers own wiping every copy after Present returns.
type BootstrapCredential struct {
	CapabilityID [16]byte
	Capability   [32]byte
}

// BootstrapDescriptor is the verifier-only deployment input pinned to one
// existing installation identity and canonical public origin.
type BootstrapDescriptor struct {
	CapabilityID       BootstrapCapabilityID
	CapabilityVerifier [32]byte
	CanonicalOrigin    string
	NodeDeviceID       identity.DeviceID
	SigningKeyDigest   [32]byte
	// Purpose: the capability creates a Node account (genesis) or moves one
	// to this Node (replace).
	Purpose string
}

type bootstrapDescriptorDocument struct {
	CapabilityID       string `json:"capabilityID"`
	CapabilityVerifier string `json:"capabilityVerifier"`
	CanonicalOrigin    string `json:"canonicalOrigin"`
	Kind               string `json:"kind"`
	NodeDeviceID       string `json:"nodeDeviceID"`
	Purpose            string `json:"purpose"`
	SigningKeyDigest   string `json:"signingKeyDigest"`
}

// DecodeBootstrapDescriptor accepts only the closed canonical verifier
// document. The verifier is public to the Node process but is never config
// data or an HTTP credential.
func DecodeBootstrapDescriptor(wire []byte) (BootstrapDescriptor, error) {
	if len(wire) == 0 || len(wire) > 4096 || !strictJSONObject(wire) {
		return BootstrapDescriptor{}, ErrRejected
	}
	var document bootstrapDescriptorDocument
	decoder := json.NewDecoder(bytes.NewReader(wire))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return BootstrapDescriptor{}, ErrRejected
	}
	canonical, err := json.Marshal(document)
	if err != nil || !bytes.Equal(canonical, wire) {
		return BootstrapDescriptor{}, ErrRejected
	}
	if document.Kind != bootstrapDescriptorKind || (document.Purpose != BootstrapPurposeGenesis && document.Purpose != BootstrapPurposeReplace) {
		return BootstrapDescriptor{}, ErrRejected
	}
	capabilityID, idErr := ParseBootstrapCapabilityID(document.CapabilityID)
	nodeID, nodeErr := identity.ParseDeviceID(document.NodeDeviceID)
	descriptor := BootstrapDescriptor{CapabilityID: capabilityID, CanonicalOrigin: document.CanonicalOrigin, NodeDeviceID: nodeID, Purpose: document.Purpose}
	if idErr != nil || nodeErr != nil || !decode32(document.CapabilityVerifier, &descriptor.CapabilityVerifier) || !decode32(document.SigningKeyDigest, &descriptor.SigningKeyDigest) || !validBootstrapDescriptor(descriptor) {
		return BootstrapDescriptor{}, ErrRejected
	}
	return descriptor, nil
}

// Binding returns the public installation-state binding represented by the
// descriptor. A freshly provisioned descriptor is always unconsumed.
func (descriptor BootstrapDescriptor) Binding() BootstrapState {
	return BootstrapState{CapabilityID: descriptor.CapabilityID, NodeDeviceID: descriptor.NodeDeviceID, SigningKeyDigest: descriptor.SigningKeyDigest}
}

// Authorizes verifies the complete fixed-size bearer credential without an
// early-exit comparison of the public ID or derived verifier.
func (descriptor BootstrapDescriptor) Authorizes(credential BootstrapCredential) bool {
	defer wipeBootstrapCredentialCopy(&credential)
	id := BootstrapCapabilityID(credential.CapabilityID)
	verifier, err := BootstrapCapabilityVerifier(id, credential.Capability[:])
	if err != nil {
		return false
	}
	idMatches := subtle.ConstantTimeCompare(descriptor.CapabilityID[:], credential.CapabilityID[:])
	verifierMatches := subtle.ConstantTimeCompare(descriptor.CapabilityVerifier[:], verifier[:])
	return validBootstrapDescriptor(descriptor) && idMatches&verifierMatches == 1
}

func wipeBootstrapCredentialCopy(credential *BootstrapCredential) {
	if credential == nil {
		return
	}
	for index := range credential.CapabilityID {
		credential.CapabilityID[index] = 0
	}
	for index := range credential.Capability {
		credential.Capability[index] = 0
	}
}

func bootstrapStateUnavailable(state InstallationState, descriptor BootstrapDescriptor) bool {
	if !validState(state) || state.Active != nil || state.Bootstrap == nil || state.Bootstrap.Consumed {
		return true
	}
	return *state.Bootstrap != descriptor.Binding()
}

func validBootstrapDescriptor(descriptor BootstrapDescriptor) bool {
	canonical, err := CanonicalEndpoint(descriptor.CanonicalOrigin)
	return err == nil && canonical == descriptor.CanonicalOrigin && !descriptor.NodeDeviceID.IsZero() && descriptor.CapabilityID != (BootstrapCapabilityID{}) && descriptor.CapabilityVerifier != ([32]byte{}) && descriptor.SigningKeyDigest != ([32]byte{})
}
