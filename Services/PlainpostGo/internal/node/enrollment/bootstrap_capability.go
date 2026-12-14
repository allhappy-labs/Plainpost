package enrollment

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const bootstrapCapabilityDomain = "Plainpost.SyncNodeBootstrapCapability.v1"

// BootstrapCapabilityID is the public identifier for one owner-bootstrap
// capability. Its wire form is canonical unpadded base64url.
type BootstrapCapabilityID [16]byte

// BootstrapState binds one verifier descriptor to an installation identity.
type BootstrapState struct {
	CapabilityID     BootstrapCapabilityID
	NodeDeviceID     identity.DeviceID
	SigningKeyDigest [32]byte
	Consumed         bool
}

// ParseBootstrapCapabilityID decodes one canonical, nonzero capability ID.
func ParseBootstrapCapabilityID(value string) (BootstrapCapabilityID, error) {
	var result BootstrapCapabilityID
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) != len(result) || base64.RawURLEncoding.EncodeToString(decoded) != value {
		return BootstrapCapabilityID{}, ErrRejected
	}
	copy(result[:], decoded)
	if result == (BootstrapCapabilityID{}) {
		return BootstrapCapabilityID{}, ErrRejected
	}
	return result, nil
}

// String returns the canonical unpadded base64url representation.
func (value BootstrapCapabilityID) String() string {
	if value == (BootstrapCapabilityID{}) {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(value[:])
}

// BootstrapCapabilityVerifier derives the stored verifier from a raw
// capability without retaining the raw capability in installation state.
func BootstrapCapabilityVerifier(id BootstrapCapabilityID, capability []byte) ([32]byte, error) {
	if id == (BootstrapCapabilityID{}) || len(capability) != 32 || allZero(capability) {
		return [32]byte{}, ErrRejected
	}
	transcript := make([]byte, 0, len(bootstrapCapabilityDomain)+len(id)+len(capability))
	transcript = append(transcript, bootstrapCapabilityDomain...)
	transcript = append(transcript, id[:]...)
	transcript = append(transcript, capability...)
	defer wipe(transcript)
	return sha256.Sum256(transcript), nil
}

// BootstrapCapabilityMatches compares a raw capability with a verifier in
// constant time after validating the public identifier and secret length.
func BootstrapCapabilityMatches(id BootstrapCapabilityID, capability []byte, expected [32]byte) bool {
	if expected == ([32]byte{}) {
		return false
	}
	actual, err := BootstrapCapabilityVerifier(id, capability)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(actual[:], expected[:]) == 1
}

// InstallationPublicIdentity projects the existing public installation
// identity without initializing or mutating installation state.
func InstallationPublicIdentity(state InstallationState) (PublicIdentity, error) {
	if !validState(state) {
		return PublicIdentity{}, ErrRejected
	}
	return state.Identity.Public(), nil
}

func bootstrapSigningKeyDigest(value Identity) [32]byte {
	return sha256.Sum256(value.Public().SigningPublic)
}

func validBootstrapState(value BootstrapState, local Identity) bool {
	return value.CapabilityID != (BootstrapCapabilityID{}) && value.NodeDeviceID == local.NodeID && value.SigningKeyDigest != ([32]byte{}) && value.SigningKeyDigest == bootstrapSigningKeyDigest(local)
}

func cloneBootstrap(value *BootstrapState) *BootstrapState {
	if value == nil {
		return nil
	}
	result := *value
	return &result
}

func allZero(value []byte) bool {
	var aggregate byte
	for _, item := range value {
		aggregate |= item
	}
	return aggregate == 0
}
