package account

// Trust v2 (Protocol/account-v1/trust-transcript.md, "Trust v2"): a record
// names a person, a kind, an open platform and a role; a state has no group
// key, so the commit is the signed state alone. It lives beside v1 until the
// runtime switches to it.

import (
	"crypto/sha256"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/accountv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// PersonID is a person inside one tenant. The Node record carries the zero ID.
type PersonID [16]byte

// IsZero reports whether the ID is the all-zero one only the Node record uses.
func (id PersonID) IsZero() bool { return id == PersonID{} }

// The v2 record kinds, roles and suite a verifier knows. Any other kind, role
// or suite is kept and has no authority; the keys of another suite are never
// parsed.
const (
	RecordKindDevice   = "device"
	RecordKindNode     = "node"
	RecordKindRecovery = "recovery"

	RoleAdmin  = "admin"
	RoleMember = "member"

	SuiteP256V1 = "p256-v1"
)

// The v2 transitions. The three reserved ones are refused until specified.
const (
	TransitionV2Genesis         = "genesis"
	TransitionV2Admission       = "admission"
	TransitionV2Revocation      = "revocation"
	TransitionV2Suspension      = "suspension"
	TransitionV2Recovery        = "recovery"
	TransitionV2RoleChange      = "role-change"
	TransitionV2Rekey           = "rekey"
	TransitionV2PolicyAmendment = "policy-amendment"
	TransitionV2NodeMove        = "node-move"
)

// The audiences a genesis fixes.
const (
	AudiencePersonal = "personal"
	AudienceTeam     = "team"
)

// The signed ceilings of a v2 state (Q2: 512 members).
const (
	MaxTrustMembersV2        = accountv1.TrustStateV2MembersMaxItems
	MaxDevicesPerPersonV2    = accountv1.TrustLimitsV2DevicesPerPersonValue
	MaxRecoveryKeysPerPerson = accountv1.TrustLimitsV2RecoveryKeysPerPersonValue
	MaxNodesPerStateV2       = accountv1.TrustLimitsV2NodesPerStateValue
	MaxTrustStateV2WireBytes = accountv1.TrustLimitsV2StateWireMaxBytesValue
	// MaxSuiteKeyBytesV2 bounds each key of a suite the verifier does not know.
	MaxSuiteKeyBytesV2 = accountv1.TrustLimitsV2SuiteKeyMaxBytesValue
)

// DeviceTrustRecordV2 is one member of a v2 state.
type DeviceTrustRecordV2 struct {
	AccountID      ID
	Epoch          identity.TrustEpoch
	Revision       uint64
	DeviceID       identity.DeviceID
	PersonID       PersonID
	Kind           string
	Platform       string
	Role           string
	Suite          string
	PublicBundle   DeviceBundle
	SignerDeviceID identity.DeviceID
	Signature      []byte
}

// TrustPolicyV2 is fixed at genesis for the chain's life. Every state carries
// and signs it, so a successor or checkpoint cannot change it unsigned.
type TrustPolicyV2 struct {
	Audience            string
	NoOperatorAdmission bool
}

// TrustTransitionV2 names the members a state adds, removes or re-signs.
type TrustTransitionV2 struct {
	Kind               string
	TargetDeviceIDs    []identity.DeviceID
	PriorRecordDigests []PriorRecordDigest
	EvidenceDigest     *[32]byte
}

// TrustStateV2 is a complete v2 state, and its own commit.
type TrustStateV2 struct {
	AccountID            ID
	Epoch                identity.TrustEpoch
	Revision             uint64
	PreviousCommitDigest *[32]byte
	Transition           TrustTransitionV2
	Policy               TrustPolicyV2
	Members              []DeviceTrustRecordV2
	SignerDeviceID       identity.DeviceID
	Signature            []byte
}

// TrustRecordV2Transcript is what a record's signer signs.
func TrustRecordV2Transcript(record DeviceTrustRecordV2) []byte {
	return transcript(
		[]byte("Plainpost.DeviceTrustRecord.v2"), u16(2), record.AccountID[:], u64(record.Epoch), u64(record.Revision), record.DeviceID[:],
		record.PersonID[:], []byte(record.Kind), []byte(record.Platform), []byte(record.Role), []byte(record.Suite),
		record.PublicBundle.SigningKey, record.PublicBundle.AgreementKey, record.SignerDeviceID[:],
	)
}

// CanonicalSignedTrustRecordV2 is the record transcript followed by its signature.
func CanonicalSignedTrustRecordV2(record DeviceTrustRecordV2) []byte {
	return appendTranscriptPart(TrustRecordV2Transcript(record), record.Signature)
}

// TrustRecordV2Digest is SHA-256 of the signed record.
func TrustRecordV2Digest(record DeviceTrustRecordV2) [32]byte {
	return sha256.Sum256(CanonicalSignedTrustRecordV2(record))
}

// TrustPolicyV2Bytes is the policy as every state signs it.
func TrustPolicyV2Bytes(policy TrustPolicyV2) []byte {
	flag := uint16(0)
	if policy.NoOperatorAdmission {
		flag = 1
	}
	return transcript([]byte("Plainpost.TrustPolicy.v2"), []byte(policy.Audience), u16(flag))
}

// TrustTransitionV2Bytes is the transition as the state signs it.
func TrustTransitionV2Bytes(transition TrustTransitionV2) []byte {
	parts := [][]byte{[]byte(transition.Kind), u16(uint16(len(transition.TargetDeviceIDs)))}
	for _, target := range transition.TargetDeviceIDs {
		parts = append(parts, target[:])
	}
	parts = append(parts, u16(uint16(len(transition.PriorRecordDigests))))
	for _, prior := range transition.PriorRecordDigests {
		parts = append(parts, prior.DeviceID[:], prior.RecordDigest[:])
	}
	if transition.EvidenceDigest == nil {
		parts = append(parts, nil)
	} else {
		parts = append(parts, transition.EvidenceDigest[:])
	}
	return transcript(parts...)
}

// TrustStateV2Transcript is what a state's signer signs.
func TrustStateV2Transcript(state TrustStateV2) []byte {
	parts := [][]byte{[]byte("Plainpost.TrustState.v2"), u16(2), state.AccountID[:], u64(state.Epoch), u64(state.Revision)}
	if state.PreviousCommitDigest == nil {
		parts = append(parts, nil)
	} else {
		parts = append(parts, state.PreviousCommitDigest[:])
	}
	parts = append(parts, TrustTransitionV2Bytes(state.Transition), TrustPolicyV2Bytes(state.Policy))
	parts = append(parts, u16(uint16(len(state.Members))))
	for _, member := range state.Members {
		parts = append(parts, CanonicalSignedTrustRecordV2(member))
	}
	parts = append(parts, state.SignerDeviceID[:])
	return transcript(parts...)
}

// CanonicalSignedTrustStateV2 is the state transcript followed by its signature.
func CanonicalSignedTrustStateV2(state TrustStateV2) []byte {
	return appendTranscriptPart(TrustStateV2Transcript(state), state.Signature)
}

// TrustCommitV2Digest is the v2 commit digest: SHA-256 of the signed state.
// It is the chain link, the checkpoint and the compare-and-swap identity.
func TrustCommitV2Digest(state TrustStateV2) [32]byte {
	return sha256.Sum256(CanonicalSignedTrustStateV2(state))
}
