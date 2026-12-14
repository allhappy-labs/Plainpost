package accounttrust

import (
	"context"
	"sync"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

type AuthorizerConfig struct {
	Store               Store
	Account             identity.AccountID
	NodeID              identity.DeviceID
	Audience            string
	NodeSigningPublic   []byte
	NodeAgreementPublic []byte
}

// Authorizer authorizes signed client requests against the Node's trust
// head: a request needs only the stored head. An authentic request from a
// device the stored chain removed fails with sessionauth.ErrDeviceRemoved,
// so the Node can answer it with the chain.
type Authorizer struct {
	store         Store
	account       identity.AccountID
	node          identity.DeviceID
	audience      string
	nodeSigning   []byte
	nodeAgreement []byte

	mu       sync.Mutex
	verified *verifiedHead
	removed  *removedSet
	fresh    map[sessionauth.Principal]trust.TrustCheckpoint
}

// removedSet is every device a stored commit removed, for one stored head,
// with the device's last stored record (absent when no stored state listed
// it). It is built once per head, so a request naming a removed device costs
// a map lookup and one signature verification, never a chain load.
type removedSet struct {
	revision uint64
	devices  map[identity.DeviceID]*account.DeviceTrustRecordV2
}

// verifiedHead caches the member check of one head, so a request costs one
// signature verification.
type verifiedHead struct {
	checkpoint trust.TrustCheckpoint
	members    HeadMembers
	nodeListed bool
}

func NewAuthorizer(config AuthorizerConfig) (*Authorizer, error) {
	if config.Store == nil || config.Account.IsZero() || config.NodeID.IsZero() || config.Audience == "" || len(config.NodeSigningPublic) != 65 || len(config.NodeAgreementPublic) != 65 {
		return nil, ErrRejected
	}
	return &Authorizer{store: config.Store, account: config.Account, node: config.NodeID, audience: config.Audience, nodeSigning: append([]byte(nil), config.NodeSigningPublic...), nodeAgreement: append([]byte(nil), config.NodeAgreementPublic...), fresh: make(map[sessionauth.Principal]trust.TrustCheckpoint)}, nil
}

// Ready needs only a readable, seeded store.
func (authorizer *Authorizer) Ready(ctx context.Context) error {
	if authorizer == nil || ctx == nil {
		return ErrUnavailable
	}
	_, err := authorizer.store.Load(ctx)
	return err
}

// Authorize accepts a request when its client is a device of the local head
// with a role and key suite this Node knows (Authenticates), its signature
// verifies with that member's signing key, and it names the head's epoch. The
// head must still list this Node with its own keys. The principal carries the
// member's person and role.
func (authorizer *Authorizer) Authorize(ctx context.Context, candidate sessionauth.Candidate) (sessionauth.Principal, error) {
	signed := candidate.Signed
	if authorizer == nil || ctx == nil || signed.AccountID != authorizer.account || signed.NodeID != authorizer.node || signed.Audience != authorizer.audience || signed.ClientID.IsZero() || signed.ClientID == authorizer.node || len(candidate.Transcript) == 0 || len(signed.Signature) != 64 {
		return sessionauth.Principal{}, ErrRejected
	}
	head, accepted, err := authorizer.decide(ctx, candidate)
	if err != nil {
		return sessionauth.Principal{}, err
	}
	if !accepted {
		if authorizer.removedDeviceSigned(ctx, head, candidate) {
			return sessionauth.Principal{}, sessionauth.ErrDeviceRemoved
		}
		return sessionauth.Principal{}, ErrRejected
	}
	principal := authorizer.principal(head, signed.ClientID)
	authorizer.setFresh(principal, head.Checkpoint)
	return principal, nil
}

// principal is the accepted client's principal under head.
func (authorizer *Authorizer) principal(head Head, client identity.DeviceID) sessionauth.Principal {
	member := authorizer.verify(head).members[client]
	return sessionauth.Principal{AccountID: authorizer.account, NodeID: authorizer.node, ClientID: client, TrustEpoch: head.Checkpoint.Epoch, PersonID: member.PersonID, Role: member.Role}
}

// keptHeadStore is a Store that keeps the head it read last (PostgresStore).
type keptHeadStore interface {
	kept() (Head, secrets.TrustHeadStamp, bool)
}

// AuthorizeKept is Authorize against the head the store read last, without
// reading the store: it answers only an acceptance, with that head's stamp,
// which the caller must find still stored when it consumes the request's
// sequence (sessionauth.StampedSequences). A head that does not accept the
// request, or no kept head, is ok false: Authorize then decides against the
// stored head, so a rejection or a removal is never answered from a kept
// head.
func (authorizer *Authorizer) AuthorizeKept(ctx context.Context, candidate sessionauth.Candidate) (sessionauth.Principal, sessionauth.TrustStamp, bool) {
	signed := candidate.Signed
	if authorizer == nil || ctx == nil || signed.AccountID != authorizer.account || signed.NodeID != authorizer.node || signed.Audience != authorizer.audience || signed.ClientID.IsZero() || signed.ClientID == authorizer.node || len(candidate.Transcript) == 0 || len(signed.Signature) != 64 {
		return sessionauth.Principal{}, sessionauth.TrustStamp{}, false
	}
	store, ok := authorizer.store.(keptHeadStore)
	if !ok {
		return sessionauth.Principal{}, sessionauth.TrustStamp{}, false
	}
	head, stamp, ok := store.kept()
	if !ok || !authorizer.accepts(head, candidate) {
		return sessionauth.Principal{}, sessionauth.TrustStamp{}, false
	}
	principal := authorizer.principal(head, signed.ClientID)
	authorizer.setFresh(principal, head.Checkpoint)
	return principal, sessionauth.TrustStamp{Revision: stamp.Revision, Nonce: []byte(stamp.Nonce)}, true
}

// decide reports whether the stored head accepts the request.
func (authorizer *Authorizer) decide(ctx context.Context, candidate sessionauth.Candidate) (Head, bool, error) {
	head, err := authorizer.store.Load(ctx)
	if err != nil {
		return Head{}, false, ErrUnavailable
	}
	return head, authorizer.accepts(head, candidate), nil
}

// accepts reports whether head accepts the request: its client is a member
// that authenticates, the request names head's epoch and its signature
// verifies with the member's signing key, and head still lists this Node.
func (authorizer *Authorizer) accepts(head Head, candidate sessionauth.Candidate) bool {
	verified := authorizer.verify(head)
	signed := candidate.Signed
	if !verified.nodeListed || signed.TrustEpoch != head.Checkpoint.Epoch {
		return false
	}
	member, found := verified.members[signed.ClientID]
	return found && Authenticates(member) && account.VerifyProtocolSignature(account.OperationTrustRecordVerify, account.RoleDeviceSigning, member.PublicBundle.SigningKey, candidate.Transcript, signed.Signature)
}

func (authorizer *Authorizer) verify(head Head) *verifiedHead {
	authorizer.mu.Lock()
	cached := authorizer.verified
	authorizer.mu.Unlock()
	if cached != nil && cached.checkpoint == head.Checkpoint {
		return cached
	}
	result := &verifiedHead{checkpoint: head.Checkpoint}
	result.members, _, result.nodeListed = VerifyHeadMembers(head.CommitWire, authorizer.account, authorizer.node, authorizer.nodeSigning, authorizer.nodeAgreement)
	authorizer.mu.Lock()
	authorizer.verified = result
	authorizer.mu.Unlock()
	return result
}

// removedRecord reports whether a commit the Node holds removed client and,
// if so, the client's last stored record (nil when none). The set is built
// from the chain once per stored head and cached.
func (authorizer *Authorizer) removedRecord(ctx context.Context, head Head, client identity.DeviceID) (*account.DeviceTrustRecordV2, bool) {
	authorizer.mu.Lock()
	cached := authorizer.removed
	authorizer.mu.Unlock()
	if cached == nil || cached.revision != head.Revision {
		commits, err := authorizer.store.Commits(ctx)
		if err != nil {
			return nil, false
		}
		cached = buildRemovedSet(head.Revision, commits)
		authorizer.mu.Lock()
		authorizer.removed = cached
		authorizer.mu.Unlock()
	}
	record, removed := cached.devices[client]
	return record, removed
}

// buildRemovedSet collects the devices the stored commits (oldest first)
// removed, each with its record in the newest stored state that listed it.
func buildRemovedSet(revision uint64, commits []Commit) *removedSet {
	set := &removedSet{revision: revision, devices: make(map[identity.DeviceID]*account.DeviceTrustRecordV2)}
	last := make(map[identity.DeviceID]account.DeviceTrustRecordV2)
	for _, stored := range commits {
		state, err := ParseHeadState(stored.CommitWire)
		if err != nil {
			continue
		}
		for _, member := range state.Members {
			last[member.DeviceID] = member
		}
		for _, target := range removedTargets(state) {
			set.devices[target] = nil
		}
	}
	for device := range set.devices {
		if record, ok := last[device]; ok {
			set.devices[device] = &record
		}
	}
	return set
}

// removedDeviceSigned reports whether the request comes from a device that a
// stored commit removed and that is not a member of head: its signature must
// verify with the key of the device's last stored record, so an impostor
// using a removed device's ID stays a plain rejection.
func (authorizer *Authorizer) removedDeviceSigned(ctx context.Context, head Head, candidate sessionauth.Candidate) bool {
	client := candidate.Signed.ClientID
	if verified := authorizer.verify(head); verified.members != nil {
		if _, member := verified.members[client]; member {
			return false
		}
	}
	record, removed := authorizer.removedRecord(ctx, head, client)
	if !removed || record == nil {
		return false
	}
	return Authenticates(*record) && account.VerifyProtocolSignature(account.OperationTrustRecordVerify, account.RoleDeviceSigning, record.PublicBundle.SigningKey, candidate.Transcript, candidate.Signed.Signature)
}

// removedTargets are the devices a state removed: a revocation's or
// suspension's targets, and the devices a recovery use took out.
func removedTargets(state account.TrustStateV2) []identity.DeviceID {
	switch state.Transition.Kind {
	case account.TransitionV2Revocation, account.TransitionV2Suspension, account.TransitionV2Recovery:
		return state.Transition.TargetDeviceIDs
	}
	return nil
}

func (authorizer *Authorizer) setFresh(principal sessionauth.Principal, checkpoint trust.TrustCheckpoint) {
	authorizer.mu.Lock()
	defer authorizer.mu.Unlock()
	for _, current := range authorizer.fresh {
		if current != checkpoint {
			// Fresh authority is scoped to one head. A trust change drops every
			// entry, which also bounds the map to members of the current head.
			authorizer.fresh = make(map[sessionauth.Principal]trust.TrustCheckpoint)
			break
		}
	}
	authorizer.fresh[principal.Stream()] = checkpoint
}

func (authorizer *Authorizer) clearFresh(principal sessionauth.Principal) {
	authorizer.mu.Lock()
	delete(authorizer.fresh, principal.Stream())
	authorizer.mu.Unlock()
}

// VerifyNodeSyncMutation verifies a mutation signature by the member that
// Authorize just accepted, under the same head. A trust change since then
// rejects the mutation.
func (authorizer *Authorizer) VerifyNodeSyncMutation(ctx context.Context, principal sessionauth.Principal, transcript, signature []byte) error {
	if authorizer == nil || ctx == nil || principal.AccountID != authorizer.account || principal.NodeID != authorizer.node || principal.ClientID.IsZero() || principal.ClientID == principal.NodeID || principal.TrustEpoch.Uint64() == 0 || len(transcript) == 0 || len(signature) != 64 {
		return ErrRejected
	}
	authorizer.mu.Lock()
	checkpoint, found := authorizer.fresh[principal.Stream()]
	authorizer.mu.Unlock()
	if !found {
		return ErrRejected
	}
	head, err := authorizer.store.Load(ctx)
	if err != nil || head.Checkpoint != checkpoint || head.Checkpoint.Epoch != principal.TrustEpoch {
		authorizer.clearFresh(principal)
		return ErrRejected
	}
	verified := authorizer.verify(head)
	member, ok := verified.members[principal.ClientID]
	if !verified.nodeListed || !ok || !Authenticates(member) || !account.VerifyProtocolSignature(account.OperationNodeSyncMutationVerify, account.RoleDeviceSigning, member.PublicBundle.SigningKey, transcript, signature) {
		return ErrRejected
	}
	return nil
}

// CurrentMutationSigner says whether principal's device is still a member of the current
// local head, at the epoch it signed under: a recorded mutation of
// a device revoked since (a revocation keeps the epoch) must not run. It verifies no
// signature. An error means the head couldn't be read.
func (authorizer *Authorizer) CurrentMutationSigner(ctx context.Context, principal sessionauth.Principal) (bool, error) {
	_, current, err := authorizer.RecordedMutationSigner(ctx, principal)
	return current, err
}

// RecordedMutationSigner is CurrentMutationSigner that also answers the signer's
// principal as the current head has it (its person and role), which a recorded
// mutation's receipt does not keep. Not current: principal unchanged, false.
func (authorizer *Authorizer) RecordedMutationSigner(ctx context.Context, principal sessionauth.Principal) (sessionauth.Principal, bool, error) {
	if authorizer == nil || ctx == nil || principal.AccountID != authorizer.account || principal.NodeID != authorizer.node || principal.ClientID.IsZero() || principal.ClientID == principal.NodeID || principal.TrustEpoch.Uint64() == 0 {
		return principal, false, nil
	}
	head, err := authorizer.store.Load(ctx)
	if err != nil {
		return principal, false, err
	}
	if head.Checkpoint.Epoch != principal.TrustEpoch {
		return principal, false, nil
	}
	verified := authorizer.verify(head)
	member, ok := verified.members[principal.ClientID]
	if !verified.nodeListed || !ok || !Authenticates(member) {
		return principal, false, nil
	}
	principal.PersonID, principal.Role = member.PersonID, member.Role
	return principal, true, nil
}

// HeadReader reads the Node's trust head. It is the read-only view the rest
// of the Node uses (notification recipients, policy, calendar and held-draft
// checks); every Store is one.
type HeadReader interface {
	Load(context.Context) (Head, error)
}
