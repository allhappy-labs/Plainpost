// Package trusttest builds signed trust v2 states and Node account requests
// for tests, as the apps build them: a genesis of an admin device and the
// Node, successors that add, remove or re-sign records, join evidence and the
// request bodies the Node's trust routes take. It is test support only and
// imports no Node package, so any package's tests may use it.
package trusttest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// Device is a key holder of a chain: a device, a recovery key or the Node.
type Device struct {
	ID        identity.DeviceID
	PersonID  account.PersonID
	Kind      string
	Platform  string
	Role      string
	Signing   *ecdsa.PrivateKey
	Agreement *ecdsa.PrivateKey
	// Suite is the record's key suite; empty is p256-v1. A record of another
	// suite carries the same key bytes, which a verifier treats as opaque.
	Suite string
}

// NewKey is a fresh P-256 key.
func NewKey() *ecdsa.PrivateKey {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	return key
}

// Public is key's uncompressed public point.
func Public(key *ecdsa.PrivateKey) []byte {
	return elliptic.Marshal(elliptic.P256(), key.X, key.Y)
}

// Scalar is key's private scalar.
func Scalar(key *ecdsa.PrivateKey) [32]byte {
	var scalar [32]byte
	key.D.FillBytes(scalar[:])
	return scalar
}

// Sign is a low-S P-256 signature over SHA-256(transcript), raw r‖s.
func Sign(key *ecdsa.PrivateKey, transcript []byte) []byte {
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		panic(err)
	}
	half := new(big.Int).Rsh(elliptic.P256().Params().N, 1)
	if s.Cmp(half) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature
}

// NewDevice is a device of person with role, with fresh keys.
func NewDevice(person account.PersonID, platform, role string) Device {
	return Device{ID: identity.DeviceID(uuid.New()), PersonID: person, Kind: account.RecordKindDevice, Platform: platform, Role: role, Signing: NewKey(), Agreement: NewKey()}
}

// NewPerson is a fresh person ID.
func NewPerson() account.PersonID { return account.PersonID(uuid.New()) }

// NewNode is a Node record holder with fresh keys.
func NewNode() Device {
	return Device{ID: identity.DeviceID(uuid.New()), Kind: account.RecordKindNode, Signing: NewKey(), Agreement: NewKey()}
}

// Bundle is the device's public keys.
func (device Device) Bundle() account.DeviceBundle {
	return account.DeviceBundle{SigningKey: Public(device.Signing), AgreementKey: Public(device.Agreement)}
}

// Record is the device's unsigned record at state's coordinates.
func (device Device) Record(accountID identity.AccountID, epoch identity.TrustEpoch, revision uint64, signer identity.DeviceID) account.DeviceTrustRecordV2 {
	suite := device.Suite
	if suite == "" {
		suite = account.SuiteP256V1
	}
	return account.DeviceTrustRecordV2{AccountID: accountID, Epoch: epoch, Revision: revision, DeviceID: device.ID, PersonID: device.PersonID, Kind: device.Kind, Platform: device.Platform, Role: device.Role, Suite: suite, PublicBundle: device.Bundle(), SignerDeviceID: signer}
}

// Genesis is a signed genesis of admin and node under policy, with evidence
// (nil for none).
func Genesis(accountID identity.AccountID, policy account.TrustPolicyV2, admin, node Device, evidence []byte) account.TrustStateV2 {
	epoch, _ := identity.NewTrustEpoch(1)
	members := []account.DeviceTrustRecordV2{admin.Record(accountID, epoch, 1, admin.ID), node.Record(accountID, epoch, 1, admin.ID)}
	for index := range members {
		members[index].Signature = Sign(admin.Signing, account.TrustRecordV2Transcript(members[index]))
	}
	sortMembers(members)
	state := account.TrustStateV2{AccountID: accountID, Epoch: epoch, Revision: 1, Transition: account.TrustTransitionV2{Kind: account.TransitionV2Genesis, TargetDeviceIDs: []identity.DeviceID{members[0].DeviceID, members[1].DeviceID}, PriorRecordDigests: []account.PriorRecordDigest{}}, Policy: policy, Members: members, SignerDeviceID: admin.ID}
	if evidence != nil {
		state.Transition.EvidenceDigest = trust.EvidenceDigestV2(evidence)
	}
	state.Signature = Sign(admin.Signing, account.TrustStateV2Transcript(state))
	return state
}

// Change is one successor's member change.
type Change struct {
	Kind     string
	Add      []Device
	Remove   []identity.DeviceID
	Resign   map[identity.DeviceID]string // device ID -> new role (role-change)
	Evidence []byte
}

// Next is previous's signed successor by signer.
func Next(previous account.TrustStateV2, signer Device, change Change) account.TrustStateV2 {
	revision := previous.Revision + 1
	removed := map[identity.DeviceID]bool{}
	for _, id := range change.Remove {
		removed[id] = true
	}
	var members []account.DeviceTrustRecordV2
	var targets []identity.DeviceID
	priors := []account.PriorRecordDigest{}
	for _, member := range previous.Members {
		if removed[member.DeviceID] {
			targets = append(targets, member.DeviceID)
			priors = append(priors, account.PriorRecordDigest{DeviceID: member.DeviceID, RecordDigest: account.TrustRecordV2Digest(member)})
			continue
		}
		if role, ok := change.Resign[member.DeviceID]; ok {
			priors = append(priors, account.PriorRecordDigest{DeviceID: member.DeviceID, RecordDigest: account.TrustRecordV2Digest(member)})
			targets = append(targets, member.DeviceID)
			member.Role, member.Revision, member.SignerDeviceID = role, revision, signer.ID
			member.Signature = Sign(signer.Signing, account.TrustRecordV2Transcript(member))
		}
		members = append(members, member)
	}
	for _, device := range change.Add {
		record := device.Record(previous.AccountID, previous.Epoch, revision, signer.ID)
		record.Signature = Sign(signer.Signing, account.TrustRecordV2Transcript(record))
		members = append(members, record)
		if change.Kind != account.TransitionV2Recovery {
			// A recovery's targets are the removed records only.
			targets = append(targets, device.ID)
		}
	}
	sortMembers(members)
	slices.SortFunc(targets, func(left, right identity.DeviceID) int { return bytes.Compare(left[:], right[:]) })
	slices.SortFunc(priors, func(left, right account.PriorRecordDigest) int {
		return bytes.Compare(left.DeviceID[:], right.DeviceID[:])
	})
	parent := account.TrustCommitV2Digest(previous)
	state := account.TrustStateV2{AccountID: previous.AccountID, Epoch: previous.Epoch, Revision: revision, PreviousCommitDigest: &parent, Transition: account.TrustTransitionV2{Kind: change.Kind, TargetDeviceIDs: targets, PriorRecordDigests: priors}, Policy: previous.Policy, Members: members, SignerDeviceID: signer.ID}
	if change.Evidence != nil {
		state.Transition.EvidenceDigest = trust.EvidenceDigestV2(change.Evidence)
	}
	state.Signature = Sign(signer.Signing, account.TrustStateV2Transcript(state))
	return state
}

// Entry is the canonical history entry of state with evidence.
func Entry(state account.TrustStateV2, evidence []byte) []byte {
	wire, err := trust.EncodeHistoryEntryV2(trust.HistoryEntryV2{State: state, Evidence: evidence})
	if err != nil {
		panic(err)
	}
	return wire
}

// Checkpoint is state's chain position.
func Checkpoint(state account.TrustStateV2) trust.TrustCheckpoint { return trust.CheckpointOfV2(state) }

// CommitRequest is POST /v1/trust/commits's body.
func CommitRequest(parent trust.TrustCheckpoint, entry []byte) []byte {
	parentWire, err := trust.EncodeTrustCheckpointWire(parent)
	if err != nil {
		panic(err)
	}
	body, _ := json.Marshal(map[string]any{"entry": json.RawMessage(entry), "kind": "node.trust-commit-request.v2", "parent": json.RawMessage(parentWire)})
	return body
}

// RecoveryUseRequest is POST /v1/recovery/use's body.
func RecoveryUseRequest(parent trust.TrustCheckpoint, entry []byte, label string) []byte {
	parentWire, err := trust.EncodeTrustCheckpointWire(parent)
	if err != nil {
		panic(err)
	}
	body, _ := json.Marshal(map[string]any{"entry": json.RawMessage(entry), "kind": "node.recovery-use-request.v2", "label": label, "parent": json.RawMessage(parentWire)})
	return body
}

// Offer is a join offer creator signs for the Node, with its code's MAC key.
func Offer(accountID identity.AccountID, nodeID identity.DeviceID, creator Device, now time.Time) (trust.NodeJoinOffer, [32]byte) {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	macKey, _ := trust.DeriveNodeJoinMACKey(secret)
	created := now.UTC().Truncate(time.Second)
	offer := trust.NodeJoinOffer{OfferID: account.ID(uuid.New()), AccountID: accountID, NodeID: nodeID, CreatorDeviceID: creator.ID, MACKeyDigest: trust.NodeJoinMACKeyDigest(macKey[:]), CreatedAt: created, ExpiresAt: created.Add(10 * time.Minute)}
	offer.Signature = Sign(creator.Signing, trust.NodeJoinOfferTranscript(offer))
	return offer, macKey
}

// OfferRegistration is POST /v1/trust/join-offers's body.
func OfferRegistration(offer trust.NodeJoinOffer, macKey [32]byte) []byte {
	wire, err := trust.EncodeNodeJoinOffer(offer)
	if err != nil {
		panic(err)
	}
	body, _ := json.Marshal(map[string]any{"kind": "node.join-offer-registration.v1", "macKey": base64.RawURLEncoding.EncodeToString(macKey[:]), "offer": json.RawMessage(wire)})
	return body
}

// Request is device's signed join request for offer.
func Request(offer trust.NodeJoinOffer, device Device, label string, now time.Time) trust.NodeJoinRequest {
	request := trust.NodeJoinRequest{OfferID: offer.OfferID, AccountID: offer.AccountID, NodeID: offer.NodeID, DeviceID: device.ID, Platform: device.Platform, PublicBundle: device.Bundle(), Label: label, IssuedAt: now.UTC().Truncate(time.Second)}
	request.Signature = Sign(device.Signing, trust.NodeJoinRequestTranscript(request))
	return request
}

// RequestSubmission is POST /v1/join/requests's body.
func RequestSubmission(request trust.NodeJoinRequest, macKey [32]byte) []byte {
	wire, err := trust.EncodeNodeJoinRequest(request)
	if err != nil {
		panic(err)
	}
	mac := trust.NodeJoinRequestMAC(macKey, request)
	body, _ := json.Marshal(map[string]any{"kind": "node.join-request-submission.v1", "mac": base64.RawURLEncoding.EncodeToString(mac[:]), "request": json.RawMessage(wire)})
	return body
}

// JoinEvidence is the canonical join evidence.
func JoinEvidence(offer trust.NodeJoinOffer, request trust.NodeJoinRequest, pending trust.NodeJoinPending) []byte {
	wire, err := trust.EncodeNodeJoinEvidenceV2(trust.NodeJoinEvidenceV2{Offer: offer, Request: request, Pending: pending})
	if err != nil {
		panic(err)
	}
	return wire
}

// GenesisEvidence is the Node's genesis evidence for capability and origin,
// with the Node's presentation signature.
func GenesisEvidence(accountID identity.AccountID, node Device, noise []byte, capability [16]byte, origin string) []byte {
	signing, agreement := Public(node.Signing), Public(node.Agreement)
	evidence := trust.NodeGenesisEvidenceV2{AccountID: accountID, NodeID: node.ID, SigningKey: signing, AgreementKey: agreement, NoiseStaticPublicKey: noise, CapabilityID: capability, CanonicalOrigin: origin}
	evidence.PresentationSignature = Sign(node.Signing, trust.NodePresentationTranscript(capability, node.ID, signing, agreement, noise, origin, trust.NodePresentationPurposeGenesis))
	wire, err := trust.EncodeNodeGenesisEvidenceV2(evidence)
	if err != nil {
		panic(err)
	}
	return wire
}

// RecoveryMemberEvidence is a recovery key's own evidence for its admission.
func RecoveryMemberEvidence(accountID identity.AccountID, key Device, node Device, issuedAt time.Time) []byte {
	evidence := trust.RecoveryMemberEvidenceV2{AccountID: accountID, DeviceID: key.ID, PersonID: key.PersonID, Role: key.Role, NodeID: node.ID, NodeSigningKeyDigest: sha256.Sum256(Public(node.Signing)), Bundle: key.Bundle(), IssuedAt: issuedAt.UTC().Truncate(time.Second)}
	evidence.SelfSignature = Sign(key.Signing, trust.RecoveryMemberTranscriptV2(evidence))
	wire, err := trust.EncodeRecoveryMemberEvidenceV2(evidence)
	if err != nil {
		panic(err)
	}
	return wire
}

// NewRecoveryKey is a recovery key of person with role.
func NewRecoveryKey(person account.PersonID, role string) Device {
	return Device{ID: identity.DeviceID(uuid.New()), PersonID: person, Kind: account.RecordKindRecovery, Role: role, Signing: NewKey(), Agreement: NewKey()}
}

// RecoveryUseEvidence is a use's evidence.
func RecoveryUseEvidence(accountID identity.AccountID, key, added identity.DeviceID, issuedAt time.Time) []byte {
	wire, err := trust.EncodeRecoveryUseEvidenceV2(trust.RecoveryUseEvidenceV2{AccountID: accountID, RecoveryDeviceID: key, NewDeviceID: added, IssuedAt: issuedAt.UTC().Truncate(time.Second)})
	if err != nil {
		panic(err)
	}
	return wire
}

func sortMembers(members []account.DeviceTrustRecordV2) {
	slices.SortFunc(members, func(left, right account.DeviceTrustRecordV2) int {
		return bytes.Compare(left.DeviceID[:], right.DeviceID[:])
	})
}
