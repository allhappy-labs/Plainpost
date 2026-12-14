package main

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
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/centrallink"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodeenrollment"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

const nodeAccountTestOrigin = "https://node.tailnet.ts.net:18443"

func signNodeAccountTest(t *testing.T, key *ecdsa.PrivateKey, transcript []byte) []byte {
	t.Helper()
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if half := new(big.Int).Rsh(elliptic.P256().Params().N, 1); s.Cmp(half) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature
}

// nodeAccountGenesisBody is an owner's genesis request for local, as an app
// builds it, with really sealed packages so the Node can open its own.
func nodeAccountGenesisBody(t *testing.T, local enrollment.Identity, capability [16]byte) ([]byte, identity.AccountID) {
	t.Helper()
	// A self-hosted Node whose owner lets the setup tool add devices.
	owner := nodeAccountGenesisOwnerFor(t, local, capability, nodeAccountTestOrigin, false)
	return owner.body, owner.account
}

// nodeAccountGenesisBodyFor is nodeAccountGenesisBody for a Node presented
// under origin.
func nodeAccountGenesisBodyFor(t *testing.T, local enrollment.Identity, capability [16]byte, origin string) ([]byte, identity.AccountID) {
	t.Helper()
	owner := nodeAccountGenesisOwnerFor(t, local, capability, origin, true)
	return owner.body, owner.account
}

// nodeAccountGenesisOwner is an owner's genesis request and what the owner
// device (a macOS member of the account) holds: its signing key, its keys
// for sealing group key packages, and the account's group key material, so a
// test can sign its requests and operations and approve a joining device.
type nodeAccountGenesisOwner struct {
	body      []byte
	account   identity.AccountID
	device    identity.DeviceID
	signing   *ecdsa.PrivateKey
	agreement *ecdsa.PrivateKey
	person    account.PersonID
}

// nodeAccountGenesisOwnerFor is nodeAccountGenesisBodyFor with the owner's
// keys: a trust v2 genesis of the owner's Mac (a personal chain's admin) and
// this Node, with the Node's presentation as evidence.
func nodeAccountGenesisOwnerFor(t *testing.T, local enrollment.Identity, capability [16]byte, origin string, noOperatorAdmission bool) nodeAccountGenesisOwner {
	t.Helper()
	owner, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	agreement, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	accountID, _ := identity.ParseAccountID("80000000-0000-4000-8000-000000000001")
	ownerID, _ := identity.ParseDeviceID("80000000-0000-4000-8000-000000000003")
	person := account.PersonID{0x80, 0, 0, 0, 0, 0, 0x40, 0, 0x80, 0, 0, 0, 0, 0, 0, 0x07}
	public := local.Public()
	ownerDevice := trusttest.Device{ID: ownerID, PersonID: person, Kind: account.RecordKindDevice, Platform: "macos", Role: account.RoleAdmin, Signing: owner, Agreement: agreement}
	nodeDevice := trusttest.Device{ID: public.NodeID, Kind: account.RecordKindNode, Signing: scalarSigningKey(local.SigningScalar), Agreement: scalarSigningKey(local.AgreementScalar)}
	evidence := trusttest.GenesisEvidence(accountID, nodeDevice, public.NoiseStaticPublic, capability, origin)
	state := trusttest.Genesis(accountID, account.TrustPolicyV2{Audience: account.AudiencePersonal, NoOperatorAdmission: noOperatorAdmission}, ownerDevice, nodeDevice, evidence)
	body, err := enrollment.EncodeGenesisRequest(trust.HistoryEntryV2{State: state, Evidence: evidence}, "Olha's MacBook Pro")
	if err != nil {
		t.Fatal(err)
	}
	return nodeAccountGenesisOwner{body: body, account: accountID, device: ownerID, signing: owner, agreement: agreement, person: person}
}

// TestLiveNodeAccountGenesisThenServesWithoutCentral activates a fresh Node
// through the genesis route's owner, then prepares its client auth: the
// Node is the account, its trust routes order changes, removed devices get
// the chain, the restore gate is skipped, and nothing asks Central.
func TestLiveNodeAccountGenesisThenServesWithoutCentral(t *testing.T) {
	cfg, _ := preparedStartupNode(t)
	cfg.EnrollmentEndpoint, cfg.ClientPublicURL = nodeAccountTestOrigin, nodeAccountTestOrigin
	// No Central at all: none of the Central settings is configured.
	cfg.CentralAPIURL = ""
	cfg.AccountBootstrapManifestFile, cfg.AccountOfflineRootKeyID, cfg.AccountOfflineRootPublicKeyFile = "", "", ""
	ctx := context.Background()
	resources, err := initializeNode(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer resources.Close()
	store, err := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.LoadOrInitialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The operator mounts a v3 verifier, as provision-owner-bootstrap.py
	// writes it; activation is configured by the production path.
	credential := enrollment.BootstrapCredential{CapabilityID: [16]byte{5}, Capability: [32]byte{6}}
	verifier, _ := enrollment.BootstrapCapabilityVerifier(enrollment.BootstrapCapabilityID(credential.CapabilityID), credential.Capability[:])
	signingDigest := sha256.Sum256(state.Identity.Public().SigningPublic)
	verifierWire, _ := json.Marshal(struct {
		CapabilityID       string `json:"capabilityID"`
		CapabilityVerifier string `json:"capabilityVerifier"`
		CanonicalOrigin    string `json:"canonicalOrigin"`
		Kind               string `json:"kind"`
		NodeDeviceID       string `json:"nodeDeviceID"`
		Purpose            string `json:"purpose"`
		SigningKeyDigest   string `json:"signingKeyDigest"`
	}{enrollment.BootstrapCapabilityID(credential.CapabilityID).String(), base64.RawURLEncoding.EncodeToString(verifier[:]), nodeAccountTestOrigin, "sync-node.bootstrap-verifier.v3", state.Identity.NodeID.String(), "genesis", base64.RawURLEncoding.EncodeToString(signingDigest[:])})
	cfg.BootstrapVerifierFile = filepath.Join(t.TempDir(), "node-bootstrap-verifier.json")
	if err := os.WriteFile(cfg.BootstrapVerifierFile, verifierWire, 0o600); err != nil {
		t.Fatal(err)
	}
	activation := &deferredActivation{}
	if active, err := activation.Configure(ctx, resources, cfg); err != nil || active {
		t.Fatalf("Configure with no Central = %t, %v", active, err)
	}
	if _, err := activation.PresentNode(ctx, credential); err != nil {
		t.Fatalf("PresentNode = %v", err)
	}
	// The capability is checked before the body: a caller without it gets
	// the rate-limited unavailable answer, whatever it sends.
	wrong := credential
	wrong.Capability[0] ^= 1
	if _, err := activation.Genesis(ctx, wrong, []byte("not a genesis")); !errors.Is(err, enrollment.ErrBootstrapUnavailable) {
		t.Fatalf("garbage genesis without the capability = %v", err)
	}
	// An earlier genesis was seeded but the Node crashed before activating:
	// the owner's next genesis replaces it.
	interruptedBody, _ := nodeAccountGenesisBody(t, state.Identity, credential.CapabilityID)
	interrupted, err := enrollment.DecodeGenesisRequest(interruptedBody)
	if err != nil {
		t.Fatal(err)
	}
	interruptedStore, err := accounttrust.NewPostgresStore(resources.secretStore, interrupted.Genesis.State.AccountID, state.Identity.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accounttrust.SeedGenesis(ctx, interruptedStore, interrupted.Genesis, "Interrupted"); err != nil {
		t.Fatal(err)
	}
	body, accountID := nodeAccountGenesisBody(t, state.Identity, credential.CapabilityID)
	result, err := activation.Genesis(ctx, credential, body)
	if err != nil {
		t.Fatalf("Genesis = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(result, &decoded); err != nil || decoded["accountID"] != accountID.String() {
		t.Fatalf("genesis result = %s, %v", result, err)
	}
	if _, err := activation.Genesis(ctx, credential, body); err != nil {
		t.Fatalf("replayed genesis = %v", err)
	}
	other, _ := nodeAccountGenesisBody(t, state.Identity, credential.CapabilityID)
	if _, err := activation.Genesis(ctx, credential, other); !errors.Is(err, enrollment.ErrConflict) {
		t.Fatalf("second genesis = %v, want conflict", err)
	}

	prepared, err := prepareClientAuth(ctx, resources, cfg)
	if err != nil {
		t.Fatalf("prepareClientAuth = %v", err)
	}
	if !prepared.valid() || prepared.trust == nil || prepared.removed == nil || prepared.follow == nil || !slices.Contains(prepared.features, accounttrust.TrustCapability) {
		t.Fatalf("prepared Node-account auth = %+v", prepared)
	}
	if err := prepared.authority.Ready(ctx); err != nil {
		t.Fatalf("authorizer ready = %v", err)
	}
	page, err := prepared.trust.Chain(ctx, nil, 32)
	if err != nil || len(page.Entries) != 1 || page.Labels[mustDeviceIDForTest(t, "80000000-0000-4000-8000-000000000003")] != "Olha's MacBook Pro" {
		t.Fatalf("chain = %d entries, labels %v, %v", len(page.Entries), page.Labels, err)
	}
	// The Central link (Batch 7) is served and listed with no Central at
	// all: a member asks for a challenge through the trust routes' mount.
	if prepared.link == nil || !slices.Contains(prepared.features, linkwire.Capability) {
		t.Fatalf("Central link not assembled: %v", prepared.features)
	}
	linkAuth := &deferredClientAuth{}
	linkAuth.publishLink(prepared.link)
	challengeRequest := httptest.NewRequest(http.MethodPost, centrallink.ChallengePath, nil)
	epochOne, _ := identity.NewTrustEpoch(1)
	challengeRequest = challengeRequest.WithContext(sessionauth.WithPrincipalForTesting(ctx, sessionauth.Principal{AccountID: accountID, ClientID: mustDeviceIDForTest(t, "80000000-0000-4000-8000-000000000003"), NodeID: state.Identity.NodeID, TrustEpoch: epochOne}))
	challengeResponse := httptest.NewRecorder()
	linkAuth.TrustRoutes(http.NotFoundHandler(), nil).ServeHTTP(challengeResponse, challengeRequest)
	if challengeResponse.Code != http.StatusOK {
		t.Fatalf("link challenge = %d %s", challengeResponse.Code, challengeResponse.Body)
	}
	if result, err := linkwire.DecodeChallengeResult(challengeResponse.Body.Bytes()); err != nil || result.CentralOrigin != "" {
		t.Fatalf("challenge result = %+v %v", result, err)
	}
	if object, found := prepared.link.StatusObject(ctx); found {
		t.Fatalf("status reports a link before Turn On: %s", object)
	}
	// The setup tool admits a device and removes one, against the same
	// database, while this process serves the join request.
	cfg.OperatorAdmission = true
	output := &lockedBuffer{}
	admitted := make(chan error, 1)
	go func() { admitted <- runLocalAdmitDeviceWithConfig(ctx, cfg, nil, output, 10*time.Millisecond) }()
	var code *url.URL
	for deadline := time.Now().Add(10 * time.Second); code == nil && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		for _, line := range strings.Split(output.String(), "\n") {
			if strings.HasPrefix(line, "plainpost-join:v1?") {
				code, _ = url.Parse(line)
			}
		}
	}
	if code == nil {
		t.Fatalf("admit-device printed no code: %q", output.String())
	}
	query := code.Query()
	if code.Scheme != "plainpost-join" || code.Opaque != "v1" {
		t.Fatalf("join code = %s", code)
	}
	secret, _ := base64.RawURLEncoding.DecodeString(query.Get("s"))
	offerID, _ := identity.ParseAccountID(query.Get("i"))
	if query.Get("o") != nodeAccountTestOrigin || query.Get("n") != state.Identity.NodeID.String() || query.Get("a") != accountID.String() {
		t.Fatalf("join code = %s", code)
	}
	macKey, _ := trust.DeriveNodeJoinMACKey(secret)
	newcomer, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	newcomerAgreement, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	newcomerID := mustDeviceIDForTest(t, "80000000-0000-4000-8000-000000000009")
	request := trust.NodeJoinRequest{OfferID: offerID, AccountID: accountID, NodeID: state.Identity.NodeID, DeviceID: newcomerID, Platform: "ios", PublicBundle: account.DeviceBundle{SigningKey: elliptic.Marshal(elliptic.P256(), newcomer.X, newcomer.Y), AgreementKey: elliptic.Marshal(elliptic.P256(), newcomerAgreement.X, newcomerAgreement.Y)}, Label: "Recovered iPhone", IssuedAt: time.Now().UTC().Truncate(time.Second)}
	request.Signature = signNodeAccountTest(t, newcomer, trust.NodeJoinRequestTranscript(request))
	requestWire, err := trust.EncodeNodeJoinRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepared.trust.SubmitJoin(ctx, requestWire, trust.NodeJoinRequestMAC(macKey, request)); err != nil {
		t.Fatalf("SubmitJoin = %v", err)
	}
	if err := <-admitted; err != nil || !strings.Contains(output.String(), "Added \"Recovered iPhone\"") {
		t.Fatalf("admit-device = %v, output %q", err, output.String())
	}
	var removal strings.Builder
	if err := runLocalRemoveDeviceWithConfig(ctx, cfg, mustDeviceIDForTest(t, "80000000-0000-4000-8000-000000000003"), &removal); err != nil {
		t.Fatalf("remove-device = %v", err)
	}
	page, err = prepared.trust.Chain(ctx, nil, 32)
	if err != nil || len(page.Entries) != 3 {
		t.Fatalf("chain after operator changes = %d entries, %v", len(page.Entries), err)
	}
	// /v1/status reports the head the setup tool moved.
	head, err := trustHeadSource(prepared.trust)(ctx)
	if err != nil || head.Revision != strconv.FormatUint(page.Head.Revision, 10) || head.CommitDigest != base64.RawURLEncoding.EncodeToString(page.Head.CommitDigest[:]) {
		t.Fatalf("status trust head = %+v, %v", head, err)
	}

	// The restore gate runs against the Node's own deletion record: no erase
	// was asked, so the Node is ready, with no Central configured at all.
	cfg.CentralAPIURL = ""
	readiness, err := newProductionRestoreReadiness(ctx, resources, cfg)
	if err != nil {
		t.Fatalf("restore readiness = %v", err)
	}
	if err := readiness.Ready(ctx); err != nil {
		t.Fatalf("restore gate for a Node account = %v", err)
	}
	_ = closeRestoreReadiness(ctx, readiness)

	nodeAccountBackupAndErase(t, ctx, cfg, resources, accountID)
}

// nodeAccountBackupAndErase backs a Node account up and verifies the
// container against its activation, checks that restore consults the Node's
// own deletion record, then erases it as a member's request does, to the
// erased state, with no Central.
func nodeAccountBackupAndErase(t *testing.T, ctx context.Context, cfg config.Config, resources nodeResources, accountID identity.AccountID) {
	t.Helper()
	// The erase owners refuse symlinked paths, and macOS temp dirs are under
	// the /var symlink.
	var err error
	if cfg.BackupRoot, err = filepath.EvalSymlinks(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir, err = filepath.EvalSymlinks(cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg.BackupRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	store, _ := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	state, err := store.Load(ctx)
	if err != nil || state.Active == nil || state.Active.ActivationVersion != enrollment.ActivationVersionNodeAccount {
		t.Fatalf("state = %v", err)
	}
	capability, err := nodeenrollment.DecodeCleanupCapability(state.Active.CleanupCapabilityWire)
	if err != nil || capability.AccountID != accountID {
		t.Fatalf("Node-made cleanup capability = %v", err)
	}
	local := lifecycle.Capability{TargetHandle: capability.TargetHandle, Credential: capability.CleanupCredential, Generation: capability.DeletionGeneration}

	// Backup: the coordinator binds the v4 activation, and the published
	// container verifies against it (the restore side's check).
	authority, err := backup.CurrentNodeSchemaAuthority()
	if err != nil {
		t.Fatal(err)
	}
	activation := backup.ActivationIdentity{AccountID: accountID, NodeID: state.Active.NodeID, TrustEpoch: state.Active.TrustEpoch, TrustCommitDigest: state.Active.TrustCommitDigest, NodeSchemaVersion: authority.Version}
	coordinator, err := backup.NewCoordinator(backup.CoordinatorDependencies{Quiescer: noopQuiescer{}, Dump: fakeDump{}, Attachments: noAttachments{}, Activation: activation, Key: fileBackupKey{path: cfg.BackupKeyFile}})
	if err != nil {
		t.Fatal(err)
	}
	destination := backup.PathDestination(filepath.Join(cfg.BackupRoot, "v4.ppb"))
	receipt, err := coordinator.Backup(ctx, destination)
	if err != nil {
		t.Fatalf("backup = %v", err)
	}
	if err := verifyBackupReceipt(ctx, destination, receipt, fileBackupKey{path: cfg.BackupKeyFile}, activation, backupLimitsOrMinimum(cfg)); err != nil {
		t.Fatalf("restore-side verification = %v", err)
	}
	// Restore asks the Node's own deletion record, not Central.
	deletion, err := openLocalCleanupAuthority(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if pending, err := (deletionGateAdapter{central: deletion, capability: local}).Check(ctx); err != nil || pending {
		t.Fatalf("restore deletion gate before erase = %t, %v", pending, err)
	}

	// Erase, as POST /v1/operations/erase from a member runs it.
	operationsConfig := buildProductionOperationsConfig(cfg, resources, nil)
	// Production owns these as the container user; here they belong to
	// whoever runs the test (macOS gives new directories their parent's group).
	info, err := os.Stat(cfg.BackupRoot)
	if err != nil {
		t.Fatal(err)
	}
	owner := info.Sys().(*syscall.Stat_t)
	operationsConfig.ownerUID, operationsConfig.ownerGID = owner.Uid, owner.Gid
	manager, err := newProductionNodeOperations(resources.repository, resources.secretStore, resources.attachments, resources.runtime, operationsConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	operations, err := manager.forAccount(ctx, accountID)
	if err != nil || operations.BackupCoordinator == nil || operations.RequestErase == nil || operations.CompleteErase == nil {
		t.Fatalf("Node-account operations = %+v, %v", operations, err)
	}
	// As the erase runbook says: erase first stops on the external-copy
	// obligation; the operator attests, reruns erase, and it completes.
	if result, err := manager.Erase(ctx, accountID); err != nil || result.State != clientapi.EraseOperationOperatorActionRequired {
		t.Fatalf("erase before attestation = %+v, %v", result, err)
	}
	if err := manager.externalCopyObligations.RecordBackup(ctx, accountID, receipt); err != nil {
		t.Fatal(err)
	}
	latest, err := manager.externalCopyObligations.Latest(ctx, accountID)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.externalCopyObligations.AttestDeleted(ctx, accountID, receipt, latest.Revision); err != nil {
		t.Fatal(err)
	}
	result, err := manager.Erase(ctx, accountID)
	if err != nil || result.State != clientapi.EraseOperationErased {
		t.Fatalf("erase = %+v, %v", result, err)
	}
	if pending, err := (deletionGateAdapter{central: deletion, capability: local}).Check(ctx); err != nil || !pending {
		t.Fatalf("restore deletion gate after erase = %t, %v", pending, err)
	}
	if _, err := os.Lstat(lifecycle.LocalCleanupAuthorityPath(cfg.DataDir)); err != nil {
		t.Fatal("the Node's deletion record is missing")
	}
}

type noopQuiescer struct{}

func (noopQuiescer) Quiesce(context.Context) (func(), error) { return func() {}, nil }

type noAttachments struct{}

func (noAttachments) WriteTo(context.Context, io.Writer) ([]backup.Entry, error) {
	return []backup.Entry{}, nil
}

type fakeDump struct{}

func (fakeDump) Dump(_ context.Context, writer io.Writer) error {
	_, err := writer.Write([]byte("PGDMP-fixture"))
	return err
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (buffer *lockedBuffer) Write(value []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.buffer.Write(value)
}

func (buffer *lockedBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.buffer.String()
}

func mustDeviceIDForTest(t *testing.T, value string) identity.DeviceID {
	t.Helper()
	id, err := identity.ParseDeviceID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// installNodeAccountState activates the installation behind store as a Node
// account through the genesis owner, with a mounted v3 verifier, and returns
// its active state.
func installNodeAccountState(t *testing.T, cfg config.Config, resources nodeResources) enrollment.ActiveState {
	t.Helper()
	ctx := context.Background()
	store, err := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.LoadOrInitialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	credential := enrollment.BootstrapCredential{CapabilityID: [16]byte{5}, Capability: [32]byte{6}}
	verifier, _ := enrollment.BootstrapCapabilityVerifier(enrollment.BootstrapCapabilityID(credential.CapabilityID), credential.Capability[:])
	signingDigest := sha256.Sum256(state.Identity.Public().SigningPublic)
	verifierWire, _ := json.Marshal(struct {
		CapabilityID       string `json:"capabilityID"`
		CapabilityVerifier string `json:"capabilityVerifier"`
		CanonicalOrigin    string `json:"canonicalOrigin"`
		Kind               string `json:"kind"`
		NodeDeviceID       string `json:"nodeDeviceID"`
		Purpose            string `json:"purpose"`
		SigningKeyDigest   string `json:"signingKeyDigest"`
	}{enrollment.BootstrapCapabilityID(credential.CapabilityID).String(), base64.RawURLEncoding.EncodeToString(verifier[:]), cfg.EnrollmentEndpoint, "sync-node.bootstrap-verifier.v3", state.Identity.NodeID.String(), "genesis", base64.RawURLEncoding.EncodeToString(signingDigest[:])})
	cfg.BootstrapVerifierFile = filepath.Join(t.TempDir(), "node-bootstrap-verifier.json")
	if err := os.WriteFile(cfg.BootstrapVerifierFile, verifierWire, 0o600); err != nil {
		t.Fatal(err)
	}
	activation := &deferredActivation{}
	if _, err := activation.Configure(ctx, resources, cfg); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	body, _ := nodeAccountGenesisBody(t, state.Identity, credential.CapabilityID)
	if _, err := activation.Genesis(ctx, credential, body); err != nil {
		t.Fatalf("Genesis = %v", err)
	}
	state, err = store.Load(ctx)
	if err != nil || state.Active == nil {
		t.Fatalf("activated state = %v", err)
	}
	return *state.Active
}
