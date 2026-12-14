package enrollment

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

const nodeAccountOrigin = "https://node.tailnet.ts.net:18443"

type nodeAccountFixture struct {
	t          *testing.T
	local      Identity
	credential BootstrapCredential
	descriptor BootstrapDescriptor
	store      *memoryInstallationState
	service    *EnrollmentService
	owner      *ecdsa.PrivateKey
	agreement  *ecdsa.PrivateKey
	ownerID    identity.DeviceID
	accountID  identity.AccountID
	seeded     int
}

func newNodeAccountFixture(t *testing.T, purpose string) *nodeAccountFixture {
	t.Helper()
	local, err := GenerateIdentity(bytes.NewReader(bytes.Repeat([]byte{7}, 256)))
	if err != nil {
		t.Fatal(err)
	}
	credential := BootstrapCredential{CapabilityID: [16]byte{4, 2}, Capability: [32]byte{9, 9}}
	verifier, err := BootstrapCapabilityVerifier(BootstrapCapabilityID(credential.CapabilityID), credential.Capability[:])
	if err != nil {
		t.Fatal(err)
	}
	descriptor := BootstrapDescriptor{CapabilityID: BootstrapCapabilityID(credential.CapabilityID), CapabilityVerifier: verifier, CanonicalOrigin: nodeAccountOrigin, NodeDeviceID: local.NodeID, SigningKeyDigest: sha256.Sum256(local.Public().SigningPublic), Purpose: purpose}
	binding := descriptor.Binding()
	store := &memoryInstallationState{state: InstallationState{Revision: 2, Identity: local, Bootstrap: &binding}}
	service, err := newEnrollmentService(store, nodeAccountOrigin, time.Now, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	agreement, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ownerID, _ := identity.ParseDeviceID("70000000-0000-4000-8000-000000000003")
	accountID, _ := identity.ParseAccountID("70000000-0000-4000-8000-000000000001")
	return &nodeAccountFixture{t: t, local: local, credential: credential, descriptor: descriptor, store: store, service: service, owner: owner, agreement: agreement, ownerID: ownerID, accountID: accountID}
}

func (fixture *nodeAccountFixture) sign(key *ecdsa.PrivateKey, transcript []byte) []byte {
	fixture.t.Helper()
	signature, err := signLowS([32]byte(key.D.FillBytes(make([]byte, 32))), transcript, rand.Reader)
	if err != nil {
		fixture.t.Fatal(err)
	}
	return signature
}

// genesisBody is the owner's genesis request for the fixture's Node, bound to
// capability.
func (fixture *nodeAccountFixture) genesisBody(capability [16]byte, label string) []byte {
	fixture.t.Helper()
	return fixture.genesisBodyWith(capability, label, account.TrustPolicyV2{Audience: account.AudiencePersonal, NoOperatorAdmission: true})
}

// genesisBodyWith is genesisBody under policy.
func (fixture *nodeAccountFixture) genesisBodyWith(capability [16]byte, label string, policy account.TrustPolicyV2) []byte {
	fixture.t.Helper()
	public := fixture.local.Public()
	owner := trusttest.Device{ID: fixture.ownerID, PersonID: account.PersonID{7, 1}, Kind: account.RecordKindDevice, Platform: "ios", Role: account.RoleAdmin, Signing: fixture.owner, Agreement: fixture.agreement}
	node := trusttest.Device{ID: public.NodeID, Kind: account.RecordKindNode, Signing: scalarKey(fixture.local.SigningScalar), Agreement: scalarKey(fixture.local.AgreementScalar)}
	evidence := trusttest.GenesisEvidence(fixture.accountID, node, public.NoiseStaticPublic, capability, nodeAccountOrigin)
	state := trusttest.Genesis(fixture.accountID, policy, owner, node, evidence)
	body, err := EncodeGenesisRequest(trust.HistoryEntryV2{State: state, Evidence: evidence}, label)
	if err != nil {
		fixture.t.Fatal(err)
	}
	return body
}

func scalarKey(scalar [32]byte) *ecdsa.PrivateKey {
	x, y := elliptic.P256().ScalarBaseMult(scalar[:])
	return &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, D: new(big.Int).SetBytes(scalar[:])}
}

func (fixture *nodeAccountFixture) activate(body []byte) error {
	fixture.t.Helper()
	request, err := DecodeGenesisRequest(body)
	if err != nil {
		return err
	}
	return fixture.service.ActivateGenesis(context.Background(), fixture.descriptor, fixture.credential, request, func(context.Context, identity.AccountID, GenesisRequest) error {
		fixture.seeded++
		return nil
	})
}

func (store *memoryInstallationState) CommitGenesisActivation(_ context.Context, revision uint64, active ActiveState) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	current := store.state
	if !validState(current) || current.Revision != revision || current.Active != nil || current.Bootstrap == nil || current.Bootstrap.Consumed {
		return ErrConflict
	}
	next := InstallationState{Revision: revision + 1, Identity: current.Identity, Active: cloneActive(&active), Bootstrap: cloneBootstrap(current.Bootstrap)}
	next.Bootstrap.Consumed = true
	store.commits++
	store.state = next
	return nil
}

func TestBootstrapVerifierCarriesAPurposeAndNoCentralAudience(t *testing.T) {
	descriptor, err := DecodeBootstrapDescriptor([]byte(canonicalBootstrapDescriptor))
	if err != nil || descriptor.Purpose != BootstrapPurposeGenesis {
		t.Fatalf("verifier = %+v, %v", descriptor, err)
	}
	for name, wire := range map[string]string{
		"Central audience":  strings.Replace(canonicalBootstrapDescriptor, `,"kind"`, `,"centralAudience":"central.example","kind"`, 1),
		"purpose misplaced": strings.Replace(strings.Replace(canonicalBootstrapDescriptor, `,"purpose":"genesis"`, "", 1), `{"capabilityID"`, `{"purpose":"genesis","capabilityID"`, 1),
	} {
		if _, err := DecodeBootstrapDescriptor([]byte(wire)); !errors.Is(err, ErrRejected) {
			t.Fatalf("%s: DecodeBootstrapDescriptor() = %v, want rejected", name, err)
		}
	}
}

// preCleanupActiveDocument is an installation document an earlier version
// wrote for a Central activation (v3), with identity's keys.
func preCleanupActiveDocument(t *testing.T, value Identity) []byte {
	t.Helper()
	wire, err := json.Marshal(map[string]any{
		"active":            map[string]any{"accountID": "70000000-0000-4000-8000-000000000001", "activationTranscriptDigest": b64(bytes.Repeat([]byte{1}, 32)), "activationVersion": 3, "centralAudience": "central.example", "cleanupCapabilityWire": b64([]byte("capability")), "evidenceWire": b64([]byte("evidence")), "leaseWire": b64([]byte("lease")), "nodeID": value.NodeID.String(), "refreshWire": b64([]byte("refresh")), "resultWire": b64([]byte("result")), "trustCommitDigest": b64(bytes.Repeat([]byte{2}, 32)), "trustCommitWire": b64([]byte("commit")), "trustEpoch": 1},
		"agreementScalar":   b64(value.AgreementScalar[:]),
		"kind":              "active",
		"nodeID":            value.NodeID.String(),
		"noiseStaticScalar": b64(value.NoiseStaticScalar[:]),
		"setupSeed":         b64(value.SetupSeed[:]),
		"signingScalar":     b64(value.SigningScalar[:]),
	})
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func TestPreCleanupInstallationDocumentsAreRefusedWithTheOperatorMessage(t *testing.T) {
	value, err := GenerateIdentity(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	v3 := preCleanupActiveDocument(t, value)
	var document map[string]any
	_ = json.Unmarshal(v3, &document)
	active := document["active"].(map[string]any)
	// A v4 Node account an earlier version wrote kept empty Central fields.
	active["activationVersion"], active["centralAudience"], active["leaseWire"], active["refreshWire"], active["resultWire"] = 4, "", "", "", ""
	earlierV4, _ := json.Marshal(document)
	delete(document, "active")
	document["kind"] = "pending"
	document["pending"] = map[string]any{"claimID": "70000000-0000-4000-8000-000000000009"}
	pending, _ := json.Marshal(document)
	for name, wire := range map[string][]byte{"v3 activation": v3, "earlier v4": earlierV4, "pending Central claim": pending} {
		if _, err := decodeInstallationState(2, wire); !errors.Is(err, ErrPreCleanupInstallation) {
			t.Fatalf("%s = %v", name, err)
		}
	}
	if !strings.Contains(ErrPreCleanupInstallation.Error(), "erase its data directory and database volume and set it up again with a new Server Setup file") {
		t.Fatal("the refusal doesn't tell the operator what to do")
	}
	// A document that is merely corrupt stays corrupt.
	if _, err := decodeInstallationState(2, []byte(`{"kind":"active"}`)); errors.Is(err, ErrPreCleanupInstallation) || err == nil {
		t.Fatalf("corrupt document = %v", err)
	}
}

func TestPresentNodeSignsTheNodeKeysWithoutCentral(t *testing.T) {
	fixture := newNodeAccountFixture(t, BootstrapPurposeGenesis)
	wire, err := fixture.service.PresentNode(context.Background(), fixture.descriptor, fixture.credential)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]string
	if err := json.Unmarshal(bytes.TrimSuffix(wire, []byte("\n")), &document); err != nil || document["kind"] != NodePresentationKind || document["purpose"] != "genesis" {
		t.Fatalf("presentation = %s, %v", wire, err)
	}
	public := fixture.local.Public()
	signature, _ := base64.RawURLEncoding.DecodeString(document["presentationSignature"])
	signing, _ := base64.RawURLEncoding.DecodeString(document["signingPublicKey"])
	if sha256.Sum256(signing) != fixture.descriptor.SigningKeyDigest || !account.VerifyProtocolSignature(account.OperationNodePresentationVerify, account.RoleDeviceSigning, signing, trust.NodePresentationTranscript(fixture.descriptor.CapabilityID, public.NodeID, public.SigningPublic, public.AgreementPublic, public.NoiseStaticPublic, nodeAccountOrigin, "genesis"), signature) {
		t.Fatal("the presentation does not verify against the pinned key")
	}
	wrong := fixture.credential
	wrong.Capability[0] ^= 1
	if _, err := fixture.service.PresentNode(context.Background(), fixture.descriptor, wrong); !errors.Is(err, ErrBootstrapUnavailable) {
		t.Fatalf("wrong capability = %v", err)
	}
}

func TestActivateGenesisOnceAndRefusesASecondGenesis(t *testing.T) {
	fixture := newNodeAccountFixture(t, BootstrapPurposeGenesis)
	body := fixture.genesisBody(fixture.descriptor.CapabilityID, "Olha's iPhone")
	if err := fixture.activate(body); err != nil {
		t.Fatalf("ActivateGenesis = %v", err)
	}
	state, _ := fixture.store.Load(context.Background())
	if state.Active == nil || state.Active.ActivationVersion != ActivationVersionNodeAccount || state.Active.AccountID != fixture.accountID || !state.Bootstrap.Consumed || fixture.seeded != 1 {
		t.Fatalf("state after genesis = %+v seeded=%d", state.Active, fixture.seeded)
	}
	// The v4 state survives the encrypted document round trip.
	wire, err := encodeInstallationState(state)
	if err != nil {
		t.Fatalf("encode v4 = %v", err)
	}
	decoded, err := decodeInstallationState(state.Revision, wire)
	if err != nil || decoded.Active.ActivationVersion != ActivationVersionNodeAccount || !bytes.Equal(decoded.Active.TrustCommitWire, state.Active.TrustCommitWire) {
		t.Fatalf("decode v4 = %v", err)
	}
	// The same request again converges without a second seed.
	if err := fixture.activate(body); err != nil || fixture.seeded != 1 {
		t.Fatalf("replay = %v seeded=%d", err, fixture.seeded)
	}
	// Any other genesis is refused.
	if err := fixture.activate(fixture.genesisBody(fixture.descriptor.CapabilityID, "Another")); !errors.Is(err, ErrConflict) {
		t.Fatalf("second genesis = %v, want ErrConflict", err)
	}
}

func TestActivateGenesisRefusesUnboundOrForeignGeneses(t *testing.T) {
	fixture := newNodeAccountFixture(t, BootstrapPurposeGenesis)
	if err := fixture.activate(fixture.genesisBody([16]byte{1}, "Phone")); !errors.Is(err, ErrRejected) {
		t.Fatalf("genesis bound to another capability = %v", err)
	}
	replace := newNodeAccountFixture(t, BootstrapPurposeReplace)
	if err := replace.activate(replace.genesisBody(replace.descriptor.CapabilityID, "Phone")); !errors.Is(err, ErrBootstrapUnavailable) {
		t.Fatalf("genesis with a replace capability = %v", err)
	}
	wrong := newNodeAccountFixture(t, BootstrapPurposeGenesis)
	wrong.credential.Capability[0] ^= 1
	if err := wrong.activate(wrong.genesisBody(wrong.descriptor.CapabilityID, "Phone")); !errors.Is(err, ErrBootstrapUnavailable) {
		t.Fatalf("genesis with a wrong capability = %v", err)
	}
	for _, f := range []*nodeAccountFixture{fixture, replace, wrong} {
		if state, _ := f.store.Load(context.Background()); state.Active != nil || f.seeded != 0 {
			t.Fatal("a refused genesis activated the Node")
		}
	}
}

// TestLivePostgresGenesisActivationPersistsVersionFour runs activation v4 on
// the real encrypted installation store: the bootstrap is bound, the
// genesis consumes it, the v4 state reloads, and a second genesis is
// refused.
func TestLivePostgresGenesisActivationPersistsVersionFour(t *testing.T) {
	pool := liveActivationPool(t)
	store, err := secrets.NewPostgresSecretStore(context.Background(), pool, liveActivationKeySource{keys: liveActivationKeys()}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	adapter, err := NewPostgresInstallationStateStore(store)
	if err != nil {
		t.Fatal(err)
	}
	state, err := adapter.LoadOrInitialize(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixture := newNodeAccountFixture(t, BootstrapPurposeGenesis)
	fixture.local = state.Identity
	verifier, _ := BootstrapCapabilityVerifier(fixture.descriptor.CapabilityID, fixture.credential.Capability[:])
	fixture.descriptor = BootstrapDescriptor{CapabilityID: fixture.descriptor.CapabilityID, CapabilityVerifier: verifier, CanonicalOrigin: nodeAccountOrigin, NodeDeviceID: state.Identity.NodeID, SigningKeyDigest: sha256.Sum256(state.Identity.Public().SigningPublic), Purpose: BootstrapPurposeGenesis}
	if _, err := adapter.BindBootstrap(context.Background(), state.Revision, fixture.descriptor.Binding()); err != nil {
		t.Fatal(err)
	}
	fixture.service, err = newEnrollmentService(adapter, nodeAccountOrigin, time.Now, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.activate(fixture.genesisBody(fixture.descriptor.CapabilityID, "Olha's iPhone")); err != nil {
		t.Fatalf("ActivateGenesis = %v", err)
	}
	reloaded, err := adapter.Load(context.Background())
	if err != nil || reloaded.Active == nil || reloaded.Active.ActivationVersion != ActivationVersionNodeAccount || !reloaded.Bootstrap.Consumed {
		t.Fatalf("reloaded = %+v, %v", reloaded.Active, err)
	}
	if err := fixture.activate(fixture.genesisBody(fixture.descriptor.CapabilityID, "Another")); !errors.Is(err, ErrConflict) {
		t.Fatalf("second genesis = %v", err)
	}
}
