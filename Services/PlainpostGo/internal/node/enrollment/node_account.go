package enrollment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodeenrollment"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// ActivationVersionNodeAccount is the active state of a Node that is the
// account: it was activated by the owner's genesis with a v3 Server Setup
// file and orders its account's trust itself. It is the only one; the
// earlier versions were Central activations (ErrCentralEnrolled).
const ActivationVersionNodeAccount uint16 = 4

// NodePresentationKind is the presentation a v3 Server Setup file fetches:
// the Node's public keys, signed with its signing key, bound to the
// capability, origin and purpose. The file pins the signing key's digest.
const NodePresentationKind = "sync-node.node-presentation.v1"

type nodePresentationWire struct {
	AgreementPublicKey    string `json:"agreementPublicKey"`
	CanonicalOrigin       string `json:"canonicalOrigin"`
	CapabilityID          string `json:"capabilityID"`
	Kind                  string `json:"kind"`
	NodeDeviceID          string `json:"nodeDeviceID"`
	NoiseStaticPublicKey  string `json:"noiseStaticPublicKey"`
	PresentationSignature string `json:"presentationSignature"`
	Purpose               string `json:"purpose"`
	SigningPublicKey      string `json:"signingPublicKey"`
}

// PresentNode answers POST /v1/bootstrap/enrollment-presentation: the
// holder of the capability gets the Node's keys and the Node's signature
// over them.
func (service *EnrollmentService) PresentNode(ctx context.Context, descriptor BootstrapDescriptor, credential BootstrapCredential) ([]byte, error) {
	defer wipeBootstrapCredentialCopy(&credential)
	if service == nil || !descriptor.Authorizes(credential) || descriptor.CanonicalOrigin != service.endpoint {
		return nil, ErrBootstrapUnavailable
	}
	state, err := service.store.Load(ctx)
	if err != nil || bootstrapStateUnavailable(state, descriptor) {
		return nil, ErrBootstrapUnavailable
	}
	public := state.Identity.Public()
	signature, err := signLowS(state.Identity.SigningScalar, trust.NodePresentationTranscript(descriptor.CapabilityID, public.NodeID, public.SigningPublic, public.AgreementPublic, public.NoiseStaticPublic, descriptor.CanonicalOrigin, descriptor.Purpose), service.entropy)
	if err != nil {
		return nil, ErrRejected
	}
	encode := base64.RawURLEncoding.EncodeToString
	wire, err := json.Marshal(nodePresentationWire{AgreementPublicKey: encode(public.AgreementPublic), CanonicalOrigin: descriptor.CanonicalOrigin, CapabilityID: descriptor.CapabilityID.String(), Kind: NodePresentationKind, NodeDeviceID: public.NodeID.String(), NoiseStaticPublicKey: encode(public.NoiseStaticPublic), PresentationSignature: encode(signature), Purpose: descriptor.Purpose, SigningPublicKey: encode(public.SigningPublic)})
	if err != nil {
		return nil, ErrRejected
	}
	return append(wire, '\n'), nil
}

// GenesisRequest is the body of POST /v1/bootstrap/genesis: the owner's
// trust v2 genesis (the owner device as admin and this Node, with this Node's
// presentation as evidence) and the owner device's label.
type GenesisRequest struct {
	Genesis trust.HistoryEntryV2
	Label   string
	// Digest is the SHA-256 of the exact request body, the activation's
	// idempotency key.
	Digest [32]byte
}

const genesisRequestKind = "node.genesis-request.v2"

// DecodeGenesisRequest decodes {"entry","kind","label"}.
func DecodeGenesisRequest(body []byte) (GenesisRequest, error) {
	var wire struct {
		Entry json.RawMessage `json:"entry"`
		Kind  string          `json:"kind"`
		Label string          `json:"label"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if len(body) == 0 || decoder.Decode(&wire) != nil || decoder.More() || wire.Kind != genesisRequestKind || !trust.ValidNodeDeviceLabel(wire.Label) {
		return GenesisRequest{}, ErrRejected
	}
	genesis, err := trust.DecodeHistoryEntryV2(wire.Entry)
	if err != nil || genesis.State.Transition.Kind != account.TransitionV2Genesis {
		return GenesisRequest{}, ErrRejected
	}
	return GenesisRequest{Genesis: genesis, Label: wire.Label, Digest: sha256.Sum256(body)}, nil
}

// EncodeGenesisRequest is the inverse of DecodeGenesisRequest.
func EncodeGenesisRequest(genesis trust.HistoryEntryV2, label string) ([]byte, error) {
	entry, err := trust.EncodeHistoryEntryV2(genesis)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Entry json.RawMessage `json:"entry"`
		Kind  string          `json:"kind"`
		Label string          `json:"label"`
	}{entry, genesisRequestKind, label})
}

// GenesisSeeder stores the validated genesis chain as the Node's trust head.
// It is called only while the Node has no account and its capability is
// unconsumed: it must accept the same chain again, and may replace a head an
// interrupted genesis left.
type GenesisSeeder func(ctx context.Context, accountID identity.AccountID, request GenesisRequest) error

type genesisActivationStore interface {
	CommitGenesisActivation(context.Context, uint64, ActiveState) error
}

// ActivateGenesis is activation v4: the capability holder's genesis makes
// this Node the account. The Node checks the capability, validates both
// commits against itself and the capability, seeds its trust head, and then
// consumes the capability by committing the active state. A replay of the
// same request converges; any other genesis on an active Node is
// ErrConflict.
func (service *EnrollmentService) ActivateGenesis(ctx context.Context, descriptor BootstrapDescriptor, credential BootstrapCredential, request GenesisRequest, seed GenesisSeeder) error {
	defer wipeBootstrapCredentialCopy(&credential)
	if service == nil || seed == nil || descriptor.Purpose != BootstrapPurposeGenesis || !descriptor.Authorizes(credential) || descriptor.CanonicalOrigin != service.endpoint {
		return ErrBootstrapUnavailable
	}
	store, ok := service.store.(genesisActivationStore)
	if !ok {
		return ErrBootstrapUnavailable
	}
	// One genesis at a time per installation: a second one would discard the
	// head the first seeded and seed its own while the first commits the
	// installation, so the Node went active for one genesis with another's
	// head. The second now waits, then finds the Node active (ErrConflict,
	// or nil for the same request).
	unlock, err := lockGenesis(ctx, genesisLockKey(service, descriptor))
	if err != nil {
		return err
	}
	defer unlock()
	if locker, ok := service.store.(genesisLocker); ok {
		// The same, across the processes sharing the installation's database.
		release, err := locker.HoldGenesisLock(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	state, err := service.store.Load(ctx)
	if err != nil {
		return err
	}
	if !validState(state) {
		return ErrRejected
	}
	if state.Active != nil {
		if state.Active.ActivationVersion == ActivationVersionNodeAccount && state.Active.ActivationTranscriptDigest == request.Digest {
			return nil
		}
		return ErrConflict
	}
	if bootstrapStateUnavailable(state, descriptor) {
		return ErrBootstrapUnavailable
	}
	public := state.Identity.Public()
	binding := trust.NodeGenesisBindingV2{RequireNoOperatorAdmission: service.requireNoOperatorAdmission, NodeID: public.NodeID, NodeSigningPublicKey: public.SigningPublic, NodeAgreementPublic: public.AgreementPublic, NodeNoisePublic: public.NoiseStaticPublic, CanonicalOrigin: descriptor.CanonicalOrigin, CapabilityID: descriptor.CapabilityID}
	verified, err := trust.ValidateNodeGenesisV2(request.Genesis, binding)
	if err != nil {
		return ErrRejected
	}
	commitWire, err := trust.EncodeTrustStateV2(verified.State)
	if err != nil {
		return ErrRejected
	}
	accountID := verified.State.AccountID
	capability, err := service.localCleanupCapability(accountID, public.NodeID)
	if err != nil {
		return ErrRejected
	}
	active := ActiveState{AccountID: accountID, NodeID: public.NodeID, TrustEpoch: verified.State.Epoch, TrustCommitWire: commitWire, EvidenceWire: append([]byte(nil), request.Genesis.Evidence...), TrustCommitDigest: verified.CommitDigest, ActivationTranscriptDigest: request.Digest, ActivationVersion: ActivationVersionNodeAccount, CleanupCapabilityWire: capability}
	// The head is seeded first: a crash before the commit below leaves an
	// unconsumed capability and a head. The same request seeds it again; a
	// different genesis may replace it (GenesisSeeder), since nothing was
	// activated.
	if err := seed(ctx, accountID, request); err != nil {
		return err
	}
	if err := store.CommitGenesisActivation(ctx, state.Revision, active); err != nil {
		if errors.Is(err, ErrConflict) {
			current, loadErr := service.store.Load(ctx)
			if loadErr == nil && current.Active != nil && current.Active.ActivationVersion == ActivationVersionNodeAccount && current.Active.ActivationTranscriptDigest == request.Digest {
				return nil
			}
		}
		return err
	}
	return nil
}

// genesisLocker is an installation store that can hold the installation's
// genesis lock across processes (PostgresInstallationStateStore).
type genesisLocker interface {
	HoldGenesisLock(context.Context) (func(), error)
}

// HoldGenesisLock holds the installation's genesis lock in its database.
func (store *PostgresInstallationStateStore) HoldGenesisLock(ctx context.Context) (func(), error) {
	return store.secrets.HoldGenesisLock(ctx)
}

// genesisLocks serializes ActivateGenesis per installation in this process,
// so waiting geneses don't each hold a database connection; the database
// lock (genesisLocker) covers other processes.
var genesisLocks sync.Map // genesisLockKey → chan struct{} (capacity 1)

// genesisLockKey is the installation's Node ID, or its store when the
// descriptor names none.
func genesisLockKey(service *EnrollmentService, descriptor BootstrapDescriptor) any {
	if !descriptor.NodeDeviceID.IsZero() {
		return descriptor.NodeDeviceID
	}
	return service.store
}

// lockGenesis takes key's genesis lock, or fails when ctx ends first.
func lockGenesis(ctx context.Context, key any) (func(), error) {
	value, _ := genesisLocks.LoadOrStore(key, make(chan struct{}, 1))
	lock := value.(chan struct{})
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// localCleanupCapability is the Node's own cleanup capability: backup,
// restore and erase keep their authenticated journals and receipts with the
// Node as the deletion authority (lifecycle.LocalCleanupAuthority).
func (service *EnrollmentService) localCleanupCapability(accountID identity.AccountID, nodeID identity.DeviceID) ([]byte, error) {
	var claim [16]byte
	var target, credential [32]byte
	for _, value := range [][]byte{claim[:], target[:], credential[:]} {
		if _, err := io.ReadFull(service.entropy, value); err != nil {
			return nil, err
		}
	}
	claim[6], claim[8] = claim[6]&0x0f|0x40, claim[8]&0x3f|0x80
	return nodeenrollment.EncodeCleanupCapability(nodeenrollment.CleanupCapabilityV1{AccountID: accountID, ClaimID: identity.ClaimID(claim), NodeDeviceID: nodeID, TargetHandle: target, CleanupCredential: credential, DeletionGeneration: 1, IssuedAt: service.clock().UTC().Truncate(time.Second)})
}

// CommitGenesisActivation commits a v4 active state on a fresh installation
// with a bound, unconsumed bootstrap, and consumes the bootstrap.
func (store *PostgresInstallationStateStore) CommitGenesisActivation(ctx context.Context, revision uint64, active ActiveState) error {
	current, err := store.load(ctx)
	if err != nil {
		return err
	}
	if !validState(current) || current.Revision != revision || current.Active != nil || current.Bootstrap == nil || current.Bootstrap.Consumed || active.ActivationVersion != ActivationVersionNodeAccount {
		return ErrConflict
	}
	next := InstallationState{Revision: revision + 1, Identity: current.Identity, Active: cloneActive(&active), Bootstrap: cloneBootstrap(current.Bootstrap)}
	next.Bootstrap.Consumed = true
	wire, err := encodeInstallationState(next)
	if err != nil {
		return secrets.ErrCorrupt
	}
	defer wipe(wire)
	err = store.secrets.CommitInstallation(ctx, revision, active.AccountID, wire)
	if errors.Is(err, secrets.ErrConflict) {
		return ErrConflict
	}
	return err
}

// validStoredNodeAccount is the at-rest check of a v4 active state: the
// genesis state and its evidence round-trip and bind each other.
func validStoredNodeAccount(value *ActiveState) bool {
	capability, err := nodeenrollment.DecodeCleanupCapability(value.CleanupCapabilityWire)
	if err != nil || capability.AccountID != value.AccountID || capability.NodeDeviceID != value.NodeID {
		return false
	}
	state, err := trust.DecodeTrustStateV2(value.TrustCommitWire)
	if err != nil || account.TrustCommitV2Digest(state) != value.TrustCommitDigest || state.AccountID != value.AccountID || state.Epoch != value.TrustEpoch || state.Transition.Kind != account.TransitionV2Genesis {
		return false
	}
	evidence, err := trust.DecodeNodeGenesisEvidenceV2(value.EvidenceWire)
	if err != nil || evidence.NodeID != value.NodeID || evidence.AccountID != value.AccountID {
		return false
	}
	return state.Transition.EvidenceDigest != nil && *state.Transition.EvidenceDigest == sha256.Sum256(value.EvidenceWire)
}
