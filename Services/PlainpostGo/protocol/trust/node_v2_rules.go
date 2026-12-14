package trust

import (
	"bytes"
	"crypto/sha256"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// NodeGenesisBindingV2 is what a Node expects a genesis to bind: itself and
// the capability presented with it.
type NodeGenesisBindingV2 struct {
	NodeID               identity.DeviceID
	NodeSigningPublicKey []byte
	NodeAgreementPublic  []byte
	NodeNoisePublic      []byte
	CanonicalOrigin      string
	CapabilityID         [16]byte
	// RequireNoOperatorAdmission: this Node takes only a chain whose policy
	// refuses server-added devices (every hosted Node).
	RequireNoOperatorAdmission bool
}

// ValidateNodeGenesisV2 checks a Node-rooted account's genesis: a v2 genesis
// (ChainV2) whose evidence is this Node's presentation for this capability,
// with its Node record carrying exactly the presented keys. Only an empty Node
// may accept it, once, with its bootstrap capability; the caller enforces
// that.
func ValidateNodeGenesisV2(entry HistoryEntryV2, binding NodeGenesisBindingV2) (VerifiedStateV2, error) {
	verified, err := NewChainV2().Append(entry.State)
	if err != nil {
		return VerifiedStateV2{}, err
	}
	state := verified.State
	if entry.Evidence == nil || state.Transition.EvidenceDigest == nil || sha256.Sum256(entry.Evidence) != *state.Transition.EvidenceDigest {
		return VerifiedStateV2{}, ErrRejected
	}
	evidence, err := DecodeNodeGenesisEvidenceV2(entry.Evidence)
	if err != nil {
		return VerifiedStateV2{}, ErrRejected
	}
	node, found := nodeRecordV2(state.Members)
	if !found || node.Suite != account.SuiteP256V1 || evidence.AccountID != state.AccountID || evidence.NodeID != node.DeviceID || !bytes.Equal(evidence.SigningKey, node.PublicBundle.SigningKey) || !bytes.Equal(evidence.AgreementKey, node.PublicBundle.AgreementKey) {
		return VerifiedStateV2{}, ErrRejected
	}
	if !account.VerifyProtocolSignature(account.OperationNodePresentationVerify, account.RoleDeviceSigning, evidence.SigningKey, NodePresentationTranscript(evidence.CapabilityID, evidence.NodeID, evidence.SigningKey, evidence.AgreementKey, evidence.NoiseStaticPublicKey, evidence.CanonicalOrigin, NodePresentationPurposeGenesis), evidence.PresentationSignature) {
		return VerifiedStateV2{}, ErrRejected
	}
	if evidence.NodeID != binding.NodeID || !bytes.Equal(evidence.SigningKey, binding.NodeSigningPublicKey) || !bytes.Equal(evidence.AgreementKey, binding.NodeAgreementPublic) || !bytes.Equal(evidence.NoiseStaticPublicKey, binding.NodeNoisePublic) || evidence.CanonicalOrigin != binding.CanonicalOrigin || evidence.CapabilityID != binding.CapabilityID {
		return VerifiedStateV2{}, ErrRejected
	}
	if binding.RequireNoOperatorAdmission && !state.Policy.NoOperatorAdmission {
		return VerifiedStateV2{}, ErrRejected
	}
	return verified, nil
}

// NodeJoinContextV2 is what the Node holds about a join when it orders the
// admission: its own copy of the offer and of the pending record, and its
// clock.
type NodeJoinContextV2 struct {
	Offer   NodeJoinOffer
	Pending NodeJoinPending
	Now     time.Time
}

// NodeValidationV2 is the Node's own state for one locally ordered change.
// Join is required for a join admission and checked against the evidence.
// RecoveryUse is true only on the recovery route: a use is refused anywhere
// else, and that route takes nothing else.
type NodeValidationV2 struct {
	Head        account.TrustStateV2
	Join        *NodeJoinContextV2
	RecoveryUse bool
}

// ValidateNodeSuccessorV2 is the rule a Sync Node applies before it orders a
// state on its own head: the chain's own verdict (ChainV2, resumed at the
// head), and then what only the Node can check.
//
//   - A change that targets the Node is ErrNodeTarget; a recovery use off the
//     recovery route (or anything else on it) is ErrRecoveryRefused.
//   - A signer whose key suite this verifier does not know is ErrSuiteUnknown:
//     a newer client, not tampering. Only an entry that links to the head
//     gets that answer: an unlinked one is the chain's ReasonLink rejection
//     first, whoever it names as signer.
//   - Admission needs evidence: join evidence whose offer and pending record
//     are the Node's own (device-approved, or the Node's operator offer), or a
//     recovery key's own signature for a recovery record.
//   - A removal or role change signed by a device carries no evidence; a
//     removal the Node signs carries its operator evidence and removes one
//     device.
//   - A recovery use carries its evidence: the key's ID, the new device and
//     when it was made.
func ValidateNodeSuccessorV2(validation NodeValidationV2, entry HistoryEntryV2) (VerifiedStateV2, error) {
	head, state := validation.Head, entry.State
	kind := state.Transition.Kind
	if (kind == account.TransitionV2Recovery) != validation.RecoveryUse {
		return VerifiedStateV2{}, ErrRecoveryRefused
	}
	if node, found := nodeRecordV2(head.Members); found {
		for _, target := range state.Transition.TargetDeviceIDs {
			if target == node.DeviceID {
				return VerifiedStateV2{}, ErrNodeTarget
			}
		}
	}
	// The link before the suite: a forged entry that doesn't follow the head
	// is an untrusted chain, not a reason to ask for an update.
	if err := linkV2(head, account.TrustCommitV2Digest(head), state); err != nil {
		return VerifiedStateV2{}, err
	}
	if signer, found := memberV2(head.Members, state.SignerDeviceID); found && signer.Suite != account.SuiteP256V1 {
		return VerifiedStateV2{}, ErrSuiteUnknown
	}
	chain, err := ResumeChainV2(TrustCheckpointV2{AccountID: head.AccountID, Epoch: head.Epoch, Revision: head.Revision, CommitDigest: account.TrustCommitV2Digest(head), Policy: head.Policy}, head)
	if err != nil {
		return VerifiedStateV2{}, err
	}
	verified, err := chain.Append(state)
	if err != nil {
		return VerifiedStateV2{}, err
	}
	state = verified.State
	signer, _ := memberV2(head.Members, state.SignerDeviceID)
	evidence := entry.Evidence
	if (evidence == nil) != (state.Transition.EvidenceDigest == nil) || (evidence != nil && sha256.Sum256(evidence) != *state.Transition.EvidenceDigest) {
		return VerifiedStateV2{}, ErrRejected
	}
	evidenceKind := entry.EvidenceKind()
	switch kind {
	case account.TransitionV2Admission:
		switch evidenceKind {
		case EvidenceNodeJoinV2:
			err = validateNodeJoinV2(head, state, signer, evidence, validation.Join)
		case EvidenceRecoveryMemberV2:
			err = validateRecoveryMemberV2(head, state, signer, evidence)
		default:
			err = ErrRejected
		}
	case account.TransitionV2Revocation, account.TransitionV2Suspension:
		if signer.Kind == account.RecordKindNode {
			err = validateOperatorRemovalV2(head, state, evidence, evidenceKind)
		} else if evidence != nil {
			err = ErrRejected
		}
	case account.TransitionV2RoleChange:
		if evidence != nil {
			err = ErrRejected
		}
	case account.TransitionV2Recovery:
		err = validateRecoveryUseV2(state, evidence, evidenceKind)
	default:
		err = ErrRejected
	}
	if err != nil {
		return VerifiedStateV2{}, err
	}
	return verified, nil
}

// validateNodeJoinV2 checks a join admission against the Node's own offer and
// pending record: the offer's creator signed the state and the offer (a
// member device, or the Node for its operator offer), and the added record is
// the requesting device with its platform and keys.
func validateNodeJoinV2(head, state account.TrustStateV2, signer account.DeviceTrustRecordV2, document []byte, join *NodeJoinContextV2) error {
	evidence, err := DecodeNodeJoinEvidenceV2(document)
	if err != nil || join == nil {
		return ErrRejected
	}
	offer, request, pending := evidence.Offer, evidence.Request, evidence.Pending
	stored, _ := EncodeNodeJoinOffer(join.Offer)
	sent, _ := EncodeNodeJoinOffer(offer)
	storedPending, _ := EncodeNodeJoinPending(join.Pending)
	sentPending, _ := EncodeNodeJoinPending(pending)
	if stored == nil || !bytes.Equal(stored, sent) || storedPending == nil || !bytes.Equal(storedPending, sentPending) {
		return ErrRejected
	}
	node, found := nodeRecordV2(head.Members)
	if !found || offer.NodeID != node.DeviceID || offer.AccountID != state.AccountID || offer.CreatorDeviceID != signer.DeviceID {
		return ErrRejected
	}
	if !account.VerifyProtocolSignature(account.OperationNodeJoinOfferVerify, account.RoleDeviceSigning, signer.PublicBundle.SigningKey, NodeJoinOfferTranscript(offer), offer.Signature) {
		return ErrRejected
	}
	// The offer is stamped by the approver's clock and the pending record by
	// the Node's; they may differ by up to NodeJoinClockSkew.
	now := join.Now.UTC()
	if pending.ReceivedAt.Before(offer.CreatedAt.Add(-NodeJoinClockSkew)) || !pending.ReceivedAt.Before(offer.ExpiresAt) || now.Before(pending.ReceivedAt) || !now.Before(pending.ExpiresAt) {
		return ErrRejected
	}
	if len(state.Transition.TargetDeviceIDs) != 1 || state.Transition.TargetDeviceIDs[0] != request.DeviceID {
		return ErrRejected
	}
	added, found := memberV2(state.Members, request.DeviceID)
	if !found || added.Kind != account.RecordKindDevice || added.Suite != account.SuiteP256V1 || added.Platform != request.Platform || !equalBundle(added.PublicBundle, request.PublicBundle) {
		return ErrRejected
	}
	return nil
}

// validateRecoveryMemberV2 checks adding a recovery key: the added record is
// the key the evidence names, which signed its own binding to this account,
// this Node, its person and role.
func validateRecoveryMemberV2(head, state account.TrustStateV2, signer account.DeviceTrustRecordV2, document []byte) error {
	evidence, err := DecodeRecoveryMemberEvidenceV2(document)
	if err != nil || signer.Kind != account.RecordKindDevice {
		return ErrRejected
	}
	node, found := nodeRecordV2(head.Members)
	if !found || evidence.AccountID != state.AccountID || evidence.NodeID != node.DeviceID || evidence.NodeSigningKeyDigest != sha256.Sum256(node.PublicBundle.SigningKey) {
		return ErrRejected
	}
	added, found := memberV2(state.Members, evidence.DeviceID)
	if !found || len(state.Transition.TargetDeviceIDs) != 1 || state.Transition.TargetDeviceIDs[0] != evidence.DeviceID || added.Kind != account.RecordKindRecovery || added.Suite != account.SuiteP256V1 || added.PersonID != evidence.PersonID || added.Role != evidence.Role || !equalBundle(added.PublicBundle, evidence.Bundle) {
		return ErrRejected
	}
	return nil
}

// validateOperatorRemovalV2 checks a removal the Node signs: one target, a
// device (never a recovery key: only the account's own devices remove it),
// named by its evidence.
func validateOperatorRemovalV2(head, state account.TrustStateV2, document []byte, kind string) error {
	if kind != EvidenceNodeOperatorRemovalV2 || state.Transition.Kind != account.TransitionV2Revocation || len(state.Transition.TargetDeviceIDs) != 1 {
		return ErrRejected
	}
	evidence, err := DecodeNodeOperatorRemovalEvidenceV2(document)
	if err != nil || evidence.AccountID != state.AccountID || evidence.NodeID != state.SignerDeviceID || evidence.TargetDeviceID != state.Transition.TargetDeviceIDs[0] {
		return ErrRejected
	}
	if target, found := memberV2(head.Members, evidence.TargetDeviceID); !found || target.Kind != account.RecordKindDevice {
		return ErrRejected
	}
	return nil
}

// validateRecoveryUseV2 checks a use's evidence names the key that signed the
// state and the device it adds.
func validateRecoveryUseV2(state account.TrustStateV2, document []byte, kind string) error {
	if kind != EvidenceRecoveryUseV2 {
		return ErrRejected
	}
	evidence, err := DecodeRecoveryUseEvidenceV2(document)
	if err != nil || evidence.AccountID != state.AccountID || evidence.RecoveryDeviceID != state.SignerDeviceID {
		return ErrRejected
	}
	for _, target := range state.Transition.TargetDeviceIDs {
		if target == evidence.NewDeviceID {
			return ErrRejected
		}
	}
	if _, found := memberV2(state.Members, evidence.NewDeviceID); !found {
		return ErrRejected
	}
	return nil
}

// RecoveryUseSignerV2 reports whether state is signed by head's recovery
// member, with that member's key: the cheap proof an unauthenticated recovery
// request must give before the Node does any other work for it.
func RecoveryUseSignerV2(head, state account.TrustStateV2) bool {
	signer, found := memberV2(head.Members, state.SignerDeviceID)
	return found && AuthorityV2(signer) == AuthorityRecovery && state.Transition.Kind == account.TransitionV2Recovery &&
		account.VerifyProtocolSignature(account.OperationTrustStateVerify, account.RoleDeviceSigning, signer.PublicBundle.SigningKey, account.TrustStateV2Transcript(state), state.Signature)
}

// NodeRecordV2 is the chain's one Node record.
func NodeRecordV2(members []account.DeviceTrustRecordV2) (account.DeviceTrustRecordV2, bool) {
	return nodeRecordV2(members)
}

// MemberV2 is the record of device in members.
func MemberV2(members []account.DeviceTrustRecordV2, device identity.DeviceID) (account.DeviceTrustRecordV2, bool) {
	return memberV2(members, device)
}

func nodeRecordV2(members []account.DeviceTrustRecordV2) (account.DeviceTrustRecordV2, bool) {
	for _, member := range members {
		if member.Kind == account.RecordKindNode {
			return member, true
		}
	}
	return account.DeviceTrustRecordV2{}, false
}
