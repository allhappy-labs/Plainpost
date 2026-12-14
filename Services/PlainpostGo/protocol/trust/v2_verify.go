package trust

// Trust v2 chain verification (Protocol/account-v1/trust-transcript.md,
// "Trust v2"). Every verifier, on every platform, runs the same checks in the
// same order and reports the first that fails, so the shared vectors
// (Protocol/account-v1/fixtures/trust-v2.json) can name the reason.

import (
	"bytes"
	"sort"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ReasonV2 is why a v2 verifier refused a state.
type ReasonV2 string

// The reasons, in the order a verifier checks them.
const (
	ReasonMalformed          ReasonV2 = "malformed"
	ReasonVersion            ReasonV2 = "version"
	ReasonCap                ReasonV2 = "cap"
	ReasonCheckpoint         ReasonV2 = "checkpoint"
	ReasonLink               ReasonV2 = "link"
	ReasonRefusedTransition  ReasonV2 = "refused-transition"
	ReasonPolicy             ReasonV2 = "policy"
	ReasonUnauthorized       ReasonV2 = "unauthorized"
	ReasonSignature          ReasonV2 = "signature"
	ReasonTransitionMismatch ReasonV2 = "transition-mismatch"
	ReasonConsistency        ReasonV2 = "consistency"
)

// RejectionV2 is a refused v2 state or checkpoint.
type RejectionV2 struct {
	Reason ReasonV2
	Detail string
}

func (rejection *RejectionV2) Error() string {
	return "trust v2 rejected (" + string(rejection.Reason) + "): " + rejection.Detail
}

func reject(reason ReasonV2, detail string) error {
	return &RejectionV2{Reason: reason, Detail: detail}
}

// ReasonOfV2 is the reason a v2 error carries; malformed for any other error.
func ReasonOfV2(err error) ReasonV2 {
	if rejection, ok := err.(*RejectionV2); ok {
		return rejection.Reason
	}
	return ReasonMalformed
}

// ActV2 classifies an accepted transition.
type ActV2 string

const (
	ActGenesis              ActV2 = "genesis"
	ActAdmissionOwnPerson   ActV2 = "admission-own-person"
	ActAdmissionNewPerson   ActV2 = "admission-new-person"
	ActAdmissionOtherPerson ActV2 = "admission-other-person"
	ActOperatorAdmission    ActV2 = "operator-admission"
	ActRemovalOwnPerson     ActV2 = "removal-own-person"
	ActRemovalOtherPerson   ActV2 = "removal-other-person"
	ActOperatorRemoval      ActV2 = "operator-removal"
	ActRecovery             ActV2 = "recovery"
	ActRoleChange           ActV2 = "role-change"
)

// AdminNoticeV2 is what admins are shown for a change no admin signed: a
// member's self-admission, a member's recovery use or an operator admission
// (the added record; an admin undoes it with an ordinary revocation of
// DeviceID), and an operator removal (one per removed record). The activity
// entry itself is the Node's (TF-13).
type AdminNoticeV2 struct {
	Act            ActV2
	Revision       uint64
	CommitDigest   [32]byte
	SignerDeviceID identity.DeviceID
	DeviceID       identity.DeviceID
	PersonID       account.PersonID
	Kind           string
	Platform       string
}

// VerifiedStateV2 is one accepted state.
type VerifiedStateV2 struct {
	State        account.TrustStateV2
	CommitDigest [32]byte
	Act          ActV2
	Notices      []AdminNoticeV2
}

// TrustCheckpointV2 is a verified head a device resumes from, with the
// chain's policy, which the head signs. It is device-local: a verifier never
// accepts one from a peer or the Node.
type TrustCheckpointV2 struct {
	AccountID    account.ID
	Epoch        identity.TrustEpoch
	Revision     uint64
	CommitDigest [32]byte
	Policy       account.TrustPolicyV2
}

// CheckpointV2Of is the checkpoint of a verified head.
func CheckpointV2Of(head VerifiedStateV2, policy account.TrustPolicyV2) TrustCheckpointV2 {
	return TrustCheckpointV2{AccountID: head.State.AccountID, Epoch: head.State.Epoch, Revision: head.State.Revision, CommitDigest: head.CommitDigest, Policy: policy}
}

// The authority a member has on this verifier.
const (
	AuthorityAdmin    = "admin"
	AuthorityMember   = "member"
	AuthorityRecovery = "recovery"
	AuthorityNode     = "node"
	AuthorityNone     = "none"
)

// AuthorityV2 is what record may do here: a record of a kind, role or key
// suite this verifier does not know is kept and may do nothing. A suite added
// later is decided here too, never by the decoder or the transition checks: a
// record of it whose keys fail that suite's checks, or equal another record's
// key, gets AuthorityNone (trust-transcript.md, Suites).
func AuthorityV2(record account.DeviceTrustRecordV2) string {
	known := record.Role == account.RoleAdmin || record.Role == account.RoleMember
	switch {
	case record.Suite != account.SuiteP256V1:
		return AuthorityNone
	case record.Kind == account.RecordKindNode:
		return AuthorityNode
	case record.Kind == account.RecordKindDevice && known:
		return record.Role
	case record.Kind == account.RecordKindRecovery && known:
		return AuthorityRecovery
	default:
		return AuthorityNone
	}
}

// ChainV2 verifies a v2 chain state by state. Start it with NewChainV2 (from
// genesis) or ResumeChainV2 (from a checkpoint).
type ChainV2 struct {
	head     *account.TrustStateV2
	headHash [32]byte
}

// NewChainV2 is a chain whose first state must be a genesis.
func NewChainV2() *ChainV2 { return &ChainV2{} }

// ResumeChainV2 continues from a stored checkpoint and its head state, which
// is trusted (it was verified when the checkpoint was made) once it passes the
// decoder's shape checks and its digest, coordinates and signed policy match
// the checkpoint.
func ResumeChainV2(checkpoint TrustCheckpointV2, head account.TrustStateV2) (*ChainV2, error) {
	head, err := reshapeV2(head)
	if err != nil {
		return nil, err
	}
	digest := account.TrustCommitV2Digest(head)
	if digest != checkpoint.CommitDigest || head.AccountID != checkpoint.AccountID || head.Epoch != checkpoint.Epoch || head.Revision != checkpoint.Revision || head.Policy != checkpoint.Policy {
		return nil, reject(ReasonCheckpoint, "head does not match the checkpoint")
	}
	return &ChainV2{head: &head, headHash: digest}, nil
}

// reshapeV2 runs the decoder's shape checks (order, uniqueness, counts,
// per-kind fields, key validity, canonical form) on an in-memory state, by
// decoding its canonical encoding, so a state built in memory meets exactly
// the rules a wire state does. The refusal is the decoder's.
func reshapeV2(state account.TrustStateV2) (account.TrustStateV2, error) {
	encoded, err := EncodeTrustStateV2(state)
	if err != nil {
		return account.TrustStateV2{}, reject(ReasonMalformed, "state does not encode")
	}
	return DecodeTrustStateV2(encoded)
}

// Policy is the chain's policy; valid once a genesis or checkpoint is in.
func (chain *ChainV2) Policy() account.TrustPolicyV2 {
	if chain.head == nil {
		return account.TrustPolicyV2{}
	}
	return chain.head.Policy
}

// Head is the last accepted state and its digest.
func (chain *ChainV2) Head() (account.TrustStateV2, [32]byte, bool) {
	if chain.head == nil {
		return account.TrustStateV2{}, [32]byte{}, false
	}
	return *chain.head, chain.headHash, true
}

// Checkpoint is the checkpoint of the head.
func (chain *ChainV2) Checkpoint() (TrustCheckpointV2, bool) {
	if chain.head == nil {
		return TrustCheckpointV2{}, false
	}
	return TrustCheckpointV2{AccountID: chain.head.AccountID, Epoch: chain.head.Epoch, Revision: chain.head.Revision, CommitDigest: chain.headHash, Policy: chain.head.Policy}, true
}

// Append verifies next against the head and, when it is accepted, makes it the
// head. It first re-runs the decoder's shape checks, so a state built in
// memory is held to the wire's rules. A refusal leaves the chain as it was.
func (chain *ChainV2) Append(next account.TrustStateV2) (VerifiedStateV2, error) {
	next, err := reshapeV2(next)
	if err != nil {
		return VerifiedStateV2{}, err
	}
	var verified VerifiedStateV2
	if chain.head == nil {
		verified, err = verifyGenesisV2(next)
	} else {
		verified, err = verifySuccessorV2(*chain.head, chain.headHash, next)
	}
	if err != nil {
		return VerifiedStateV2{}, err
	}
	chain.head, chain.headHash = &verified.State, verified.CommitDigest
	return verified, nil
}

func verifyGenesisV2(state account.TrustStateV2) (VerifiedStateV2, error) {
	if state.Transition.Kind != account.TransitionV2Genesis || state.Epoch != 1 || state.Revision != 1 || state.PreviousCommitDigest != nil {
		return VerifiedStateV2{}, reject(ReasonLink, "a chain starts with a genesis at epoch 1, revision 1")
	}
	signer, found := memberV2(state.Members, state.SignerDeviceID)
	if !found || AuthorityV2(signer) != AuthorityAdmin {
		return VerifiedStateV2{}, reject(ReasonUnauthorized, "genesis is signed by its admin device, of a suite this verifier knows")
	}
	if !verifyV2(account.OperationTrustStateVerify, signer, account.TrustStateV2Transcript(state), state.Signature) {
		return VerifiedStateV2{}, reject(ReasonSignature, "genesis state signature")
	}
	if len(state.Members) != 2 || len(state.Transition.PriorRecordDigests) != 0 || !sameIDs(state.Transition.TargetDeviceIDs, memberIDs(state.Members)) {
		return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "genesis is its admin device and the Node")
	}
	nodes := 0
	for _, member := range state.Members {
		if member.Kind == account.RecordKindNode {
			nodes++
		} else if member.DeviceID != signer.DeviceID {
			return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "genesis is its admin device and the Node")
		}
		if member.Revision != state.Revision || member.SignerDeviceID != signer.DeviceID {
			return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "genesis records are signed by its admin device")
		}
	}
	if nodes != 1 {
		return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "genesis is its admin device and the Node")
	}
	if sharesAKeyV2(state.Members[0], state.Members[1]) {
		return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "the admin device and the Node share a key")
	}
	for _, member := range state.Members {
		if !verifyV2(account.OperationTrustRecordVerify, signer, account.TrustRecordV2Transcript(member), member.Signature) {
			return VerifiedStateV2{}, reject(ReasonSignature, "genesis record signature")
		}
	}
	if err := checkResultV2(state.Policy, state.Members); err != nil {
		return VerifiedStateV2{}, err
	}
	return VerifiedStateV2{State: state, CommitDigest: account.TrustCommitV2Digest(state), Act: ActGenesis}, nil
}

type memberDiffV2 struct {
	removed, added, changed []account.DeviceTrustRecordV2
	// previous holds the head record of every removed or changed member.
	previous map[identity.DeviceID]account.DeviceTrustRecordV2
}

func diffV2(head, next []account.DeviceTrustRecordV2) memberDiffV2 {
	diff := memberDiffV2{previous: map[identity.DeviceID]account.DeviceTrustRecordV2{}}
	for _, prior := range head {
		current, found := memberV2(next, prior.DeviceID)
		switch {
		case !found:
			diff.removed = append(diff.removed, prior)
			diff.previous[prior.DeviceID] = prior
		case !bytes.Equal(account.CanonicalSignedTrustRecordV2(prior), account.CanonicalSignedTrustRecordV2(current)):
			diff.changed = append(diff.changed, current)
			diff.previous[prior.DeviceID] = prior
		}
	}
	for _, current := range next {
		if _, found := memberV2(head, current.DeviceID); !found {
			diff.added = append(diff.added, current)
		}
	}
	return diff
}

// linkV2 is a successor's link to head: the same account, epoch and policy
// (the policy is the chain's for its life; policy-amendment is reserved), the
// next revision, and head's commit digest as its previous one.
func linkV2(head account.TrustStateV2, headDigest [32]byte, next account.TrustStateV2) error {
	if next.AccountID != head.AccountID || next.Epoch != head.Epoch || next.Revision != head.Revision+1 || next.PreviousCommitDigest == nil || *next.PreviousCommitDigest != headDigest || next.Policy != head.Policy {
		return reject(ReasonLink, "successor does not follow the head")
	}
	return nil
}

func verifySuccessorV2(head account.TrustStateV2, headDigest [32]byte, next account.TrustStateV2) (VerifiedStateV2, error) {
	if err := linkV2(head, headDigest, next); err != nil {
		return VerifiedStateV2{}, err
	}
	policy := head.Policy
	kind := next.Transition.Kind
	switch kind {
	case account.TransitionV2Admission, account.TransitionV2Revocation, account.TransitionV2Suspension, account.TransitionV2Recovery, account.TransitionV2RoleChange:
	default:
		return VerifiedStateV2{}, reject(ReasonRefusedTransition, "transition "+kind+" is refused")
	}
	// The signer: a member of the head with authority for this kind.
	signer, found := memberV2(head.Members, next.SignerDeviceID)
	if !found {
		return VerifiedStateV2{}, reject(ReasonUnauthorized, "signer is no member of the head")
	}
	authority := AuthorityV2(signer)
	switch authority {
	case AuthorityNode:
		if policy.NoOperatorAdmission {
			return VerifiedStateV2{}, reject(ReasonPolicy, "the chain refuses operator changes")
		}
		if kind != account.TransitionV2Admission && kind != account.TransitionV2Revocation && kind != account.TransitionV2Suspension {
			return VerifiedStateV2{}, reject(ReasonUnauthorized, "the Node may only admit and remove")
		}
	case AuthorityRecovery:
		if kind != account.TransitionV2Recovery {
			return VerifiedStateV2{}, reject(ReasonUnauthorized, "a recovery key signs only its own use")
		}
	case AuthorityAdmin, AuthorityMember:
		if kind == account.TransitionV2Recovery {
			return VerifiedStateV2{}, reject(ReasonUnauthorized, "only a recovery key signs a recovery")
		}
	default:
		return VerifiedStateV2{}, reject(ReasonUnauthorized, "signer has no authority on this verifier")
	}
	if !verifyV2(account.OperationTrustStateVerify, signer, account.TrustStateV2Transcript(next), next.Signature) {
		return VerifiedStateV2{}, reject(ReasonSignature, "state signature")
	}

	// The member changes match the transition.
	diff := diffV2(head.Members, next.Members)
	var touched []account.DeviceTrustRecordV2
	switch kind {
	case account.TransitionV2Admission:
		if len(diff.added) != 1 || len(diff.removed) != 0 || len(diff.changed) != 0 {
			return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "an admission adds one member")
		}
		touched = diff.added
	case account.TransitionV2Revocation, account.TransitionV2Suspension:
		if len(diff.removed) == 0 || len(diff.added) != 0 || len(diff.changed) != 0 || (kind == account.TransitionV2Suspension && len(diff.removed) != 1) {
			return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "a removal only removes")
		}
		touched = diff.removed
	case account.TransitionV2Recovery:
		if len(diff.removed) == 0 || len(diff.added) != 1 || len(diff.changed) != 0 {
			return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "a recovery removes its key and adds one device")
		}
		touched = diff.removed
	case account.TransitionV2RoleChange:
		if len(diff.changed) == 0 || len(diff.added) != 0 || len(diff.removed) != 0 {
			return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "a role change only re-signs")
		}
		touched = diff.changed
	}
	if !sameIDs(next.Transition.TargetDeviceIDs, memberIDs(touched)) {
		return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "targets are not the members the transition changes")
	}
	var priors []account.DeviceTrustRecordV2
	if kind != account.TransitionV2Admission {
		priors = make([]account.DeviceTrustRecordV2, 0, len(touched))
		for _, member := range touched {
			priors = append(priors, diff.previous[member.DeviceID])
		}
	}
	if len(next.Transition.PriorRecordDigests) != len(priors) {
		return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "prior record digests")
	}
	for index, prior := range priors {
		entry := next.Transition.PriorRecordDigests[index]
		if entry.DeviceID != prior.DeviceID || entry.RecordDigest != account.TrustRecordV2Digest(prior) {
			return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "prior record digests")
		}
	}

	// New and re-signed records: this revision, this signer, and their own
	// keys; then their signatures.
	fresh := diff.added
	if kind == account.TransitionV2RoleChange {
		fresh = diff.changed
	}
	for _, record := range fresh {
		if record.Revision != next.Revision || record.SignerDeviceID != signer.DeviceID {
			return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "a new or re-signed record is signed by the state's signer at its revision")
		}
		if kind == account.TransitionV2RoleChange {
			prior := diff.previous[record.DeviceID]
			if prior.PersonID != record.PersonID || prior.Kind != record.Kind || prior.Platform != record.Platform || prior.Suite != record.Suite || !equalBundle(prior.PublicBundle, record.PublicBundle) || prior.Role == record.Role || record.Kind == account.RecordKindNode {
				return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "a role change changes the role alone")
			}
			continue
		}
		if record.Kind == account.RecordKindNode {
			return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "the Node is fixed for the chain's life")
		}
		for _, prior := range head.Members {
			if sharesAKeyV2(prior, record) {
				return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "a new member reuses a member's key")
			}
		}
	}
	for _, record := range fresh {
		if !verifyV2(account.OperationTrustRecordVerify, signer, account.TrustRecordV2Transcript(record), record.Signature) {
			return VerifiedStateV2{}, reject(ReasonSignature, "record signature")
		}
	}

	// Who may do this.
	result := VerifiedStateV2{State: next, CommitDigest: account.TrustCommitV2Digest(next)}
	switch kind {
	case account.TransitionV2Admission:
		added := diff.added[0]
		existing := personExists(head.Members, added.PersonID)
		switch authority {
		case AuthorityMember:
			if added.PersonID != signer.PersonID || added.Role != signer.Role {
				return VerifiedStateV2{}, reject(ReasonUnauthorized, "a member admits only their own person's devices, with their role")
			}
		case AuthorityNode:
			if added.Kind != account.RecordKindDevice {
				return VerifiedStateV2{}, reject(ReasonUnauthorized, "the Node admits only devices")
			}
			if !existing && added.Role != account.RoleMember {
				return VerifiedStateV2{}, reject(ReasonUnauthorized, "the Node admits a new person only as a member")
			}
		}
		switch {
		case authority == AuthorityNode:
			result.Act = ActOperatorAdmission
		case !existing:
			result.Act = ActAdmissionNewPerson
		case added.PersonID == signer.PersonID:
			result.Act = ActAdmissionOwnPerson
		default:
			result.Act = ActAdmissionOtherPerson
		}
		if authority != AuthorityAdmin {
			result.Notices = []AdminNoticeV2{noticeV2(result, signer, added)}
		}
	case account.TransitionV2Revocation, account.TransitionV2Suspension:
		own := true
		for _, target := range diff.removed {
			if target.Kind == account.RecordKindNode {
				return VerifiedStateV2{}, reject(ReasonUnauthorized, "the Node cannot be removed")
			}
			if target.PersonID != signer.PersonID || authority == AuthorityNode {
				own = false
				if authority == AuthorityMember {
					return VerifiedStateV2{}, reject(ReasonUnauthorized, "a member removes only their own person's devices")
				}
			}
		}
		switch {
		case authority == AuthorityNode:
			result.Act = ActOperatorRemoval
			for _, target := range diff.removed {
				result.Notices = append(result.Notices, noticeV2(result, signer, target))
			}
		case own:
			result.Act = ActRemovalOwnPerson
		default:
			result.Act = ActRemovalOtherPerson
		}
	case account.TransitionV2Recovery:
		added := diff.added[0]
		if _, used := memberV2(diff.removed, signer.DeviceID); !used || added.Kind != account.RecordKindDevice {
			return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "a recovery removes its own key and adds one device")
		}
		if added.PersonID != signer.PersonID {
			return VerifiedStateV2{}, reject(ReasonUnauthorized, "a recovery adds a device for its own person")
		}
		if added.Role != signer.Role {
			return VerifiedStateV2{}, reject(ReasonUnauthorized, "a recovery adds a device with its key's role")
		}
		if len(diff.removed) > 2 {
			return VerifiedStateV2{}, reject(ReasonUnauthorized, "a recovery removes at most one device beside its key")
		}
		for _, target := range diff.removed {
			if target.DeviceID == signer.DeviceID {
				continue
			}
			if target.PersonID != signer.PersonID || !deviceLike(target) || personDevices(head.Members, signer.PersonID) != account.MaxDevicesPerPersonV2 {
				return VerifiedStateV2{}, reject(ReasonUnauthorized, "a recovery replaces one of its person's devices only at the cap")
			}
		}
		result.Act = ActRecovery
		if signer.Role != account.RoleAdmin {
			result.Notices = []AdminNoticeV2{noticeV2(result, signer, added)}
		}
	case account.TransitionV2RoleChange:
		if authority != AuthorityAdmin {
			return VerifiedStateV2{}, reject(ReasonUnauthorized, "only an admin changes a role")
		}
		person := diff.changed[0].PersonID
		for _, record := range diff.changed {
			if record.PersonID != person || person.IsZero() {
				return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "a role change re-signs one person")
			}
		}
		for _, record := range head.Members {
			if record.PersonID == person && !person.IsZero() {
				if _, changed := diff.previous[record.DeviceID]; !changed {
					return VerifiedStateV2{}, reject(ReasonTransitionMismatch, "a role change re-signs every record of its person")
				}
			}
		}
		result.Act = ActRoleChange
	}
	if err := checkResultV2(policy, next.Members); err != nil {
		return VerifiedStateV2{}, err
	}
	return result, nil
}

func noticeV2(result VerifiedStateV2, signer, record account.DeviceTrustRecordV2) AdminNoticeV2 {
	return AdminNoticeV2{Act: result.Act, Revision: result.State.Revision, CommitDigest: result.CommitDigest, SignerDeviceID: signer.DeviceID, DeviceID: record.DeviceID, PersonID: record.PersonID, Kind: record.Kind, Platform: record.Platform}
}

// checkResultV2 applies the caps, then the consistency rules, to a resulting
// member list.
// Only the Node record has the zero person (the decoder refuses it on any
// other kind), so every other record counts against its person.
func checkResultV2(policy account.TrustPolicyV2, members []account.DeviceTrustRecordV2) error {
	nodes := 0
	devices := map[account.PersonID]int{}
	recoveries := map[account.PersonID]int{}
	for _, member := range members {
		switch {
		case member.Kind == account.RecordKindNode:
			nodes++
		case member.Kind == account.RecordKindRecovery:
			recoveries[member.PersonID]++
		default:
			devices[member.PersonID]++
		}
	}
	if nodes != account.MaxNodesPerStateV2 {
		return reject(ReasonCap, "a state has exactly one Node and at most 512 members")
	}
	for _, count := range devices {
		if count > account.MaxDevicesPerPersonV2 {
			return reject(ReasonCap, "a person has at most 10 devices")
		}
	}
	for _, count := range recoveries {
		if count > account.MaxRecoveryKeysPerPerson {
			return reject(ReasonCap, "a person has at most one recovery key")
		}
	}
	roles := map[account.PersonID]string{}
	admins := 0
	for _, member := range members {
		if member.Kind == account.RecordKindNode {
			continue
		}
		if role, seen := roles[member.PersonID]; seen && role != member.Role {
			return reject(ReasonConsistency, "every record of a person carries the same role")
		}
		roles[member.PersonID] = member.Role
		if member.Role == account.RoleAdmin && (member.Kind == account.RecordKindDevice || member.Kind == account.RecordKindRecovery) {
			admins++
		}
	}
	if admins == 0 {
		return reject(ReasonConsistency, "no state leaves zero admins")
	}
	if policy.Audience == account.AudiencePersonal && len(roles) != 1 {
		return reject(ReasonConsistency, "a personal chain has one person")
	}
	return nil
}

func deviceLike(record account.DeviceTrustRecordV2) bool {
	return record.Kind != account.RecordKindNode && record.Kind != account.RecordKindRecovery
}

func personDevices(members []account.DeviceTrustRecordV2, person account.PersonID) int {
	count := 0
	for _, member := range members {
		if member.PersonID == person && deviceLike(member) {
			count++
		}
	}
	return count
}

func personExists(members []account.DeviceTrustRecordV2, person account.PersonID) bool {
	if person.IsZero() {
		return false
	}
	for _, member := range members {
		if member.PersonID == person {
			return true
		}
	}
	return false
}

// sharesAKeyV2 compares the keys of two p256-v1 records. A record of any other
// suite is never compared, even by a verifier that knows its suite: such a
// collision costs that record its authority, never the state its acceptance.
func sharesAKeyV2(left, right account.DeviceTrustRecordV2) bool {
	if left.Suite != account.SuiteP256V1 || right.Suite != account.SuiteP256V1 {
		return false
	}
	return sharesAKey(left.PublicBundle, right.PublicBundle)
}

func verifyV2(operation account.ProtocolOperation, signer account.DeviceTrustRecordV2, transcriptBytes, signature []byte) bool {
	return account.VerifyProtocolSignature(operation, account.RoleDeviceSigning, signer.PublicBundle.SigningKey, transcriptBytes, signature)
}

func memberV2(members []account.DeviceTrustRecordV2, identifier identity.DeviceID) (account.DeviceTrustRecordV2, bool) {
	index := sort.Search(len(members), func(index int) bool { return bytes.Compare(members[index].DeviceID[:], identifier[:]) >= 0 })
	if index == len(members) || members[index].DeviceID != identifier {
		return account.DeviceTrustRecordV2{}, false
	}
	return members[index], true
}

func memberIDs(members []account.DeviceTrustRecordV2) []identity.DeviceID {
	result := make([]identity.DeviceID, 0, len(members))
	for _, member := range members {
		result = append(result, member.DeviceID)
	}
	sort.Slice(result, func(left, right int) bool { return bytes.Compare(result[left][:], result[right][:]) < 0 })
	return result
}

func sameIDs(left, right []identity.DeviceID) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
