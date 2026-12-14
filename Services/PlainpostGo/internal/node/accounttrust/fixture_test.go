package accounttrust

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// testClock is a settable clock.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *testClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *testClock) Advance(by time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(by)
	clock.mu.Unlock()
}

// localWorld is one team account on a Node: a is the genesis admin (person
// pa); b is pa's second device; c and d are devices of their own people
// (members once admitted); node is the Node.
type localWorld struct {
	t         testing.TB
	accountID identity.AccountID
	node      NodeKeys
	nodeDev   trusttest.Device
	a, b      trusttest.Device
	c, d      trusttest.Device
	policy    account.TrustPolicyV2
	store     LocalStore
	authority *LocalAuthority
	clock     *testClock
	origin    string
	audience  string
	// capability and noise are the genesis presentation's.
	capability   [16]byte
	noise        []byte
	genesisEntry trust.HistoryEntryV2
}

type world = localWorld

func newLocalWorld(t testing.TB, operatorAdmission bool) *localWorld {
	return newLocalWorldWithStore(t, operatorAdmission, func(*localWorld) LocalStore { return NewMemoryLocalStore() })
}

func newWorld(t testing.TB) *localWorld { return newLocalWorld(t, false) }

func newLocalWorldWithStore(t testing.TB, operatorAdmission bool, store func(*localWorld) LocalStore) *localWorld {
	t.Helper()
	pa := trusttest.NewPerson()
	nodeDev := trusttest.NewNode()
	w := &localWorld{
		t: t, accountID: identity.AccountID(uuid.New()), nodeDev: nodeDev,
		node: NodeKeys{NodeID: nodeDev.ID, SigningScalar: trusttest.Scalar(nodeDev.Signing), AgreementScalar: trusttest.Scalar(nodeDev.Agreement)},
		a:    trusttest.NewDevice(pa, "macos", account.RoleAdmin), b: trusttest.NewDevice(pa, "ios", account.RoleAdmin),
		c: trusttest.NewDevice(trusttest.NewPerson(), "android", account.RoleMember), d: trusttest.NewDevice(trusttest.NewPerson(), "ios", account.RoleMember),
		policy: account.TrustPolicyV2{Audience: account.AudienceTeam, NoOperatorAdmission: !operatorAdmission},
		clock:  &testClock{now: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)}, origin: "https://node.example:443", audience: "node.example:443",
		noise: make([]byte, 32),
	}
	w.capability[0] = 7
	w.noise[0] = 9
	w.store = store(w)
	authority, err := NewLocalAuthority(LocalAuthorityConfig{Store: w.store, Account: w.accountID, Keys: w.node, Endpoints: []string{w.origin}, RecoveryAudience: w.audience, OperatorAdmission: operatorAdmission, Clock: w.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	w.authority = authority
	evidence := trusttest.GenesisEvidence(w.accountID, nodeDev, w.noise, w.capability, w.origin)
	w.genesisEntry = trust.HistoryEntryV2{State: trusttest.Genesis(w.accountID, w.policy, w.a, nodeDev, evidence), Evidence: evidence}
	return w
}

// genesis is the account's genesis entry.
func (w *localWorld) genesis() trust.HistoryEntryV2 { return w.genesisEntry }

// binding is what this Node expects its genesis to bind.
func (w *localWorld) binding() trust.NodeGenesisBindingV2 {
	return trust.NodeGenesisBindingV2{NodeID: w.nodeDev.ID, NodeSigningPublicKey: trusttest.Public(w.nodeDev.Signing), NodeAgreementPublic: trusttest.Public(w.nodeDev.Agreement), NodeNoisePublic: w.noise, CanonicalOrigin: w.origin, CapabilityID: w.capability}
}

// seedGenesis validates and seeds the genesis.
func (w *localWorld) seedGenesis() Head {
	w.t.Helper()
	if _, err := trust.ValidateNodeGenesisV2(w.genesisEntry, w.binding()); err != nil {
		w.t.Fatalf("genesis does not validate: %v", err)
	}
	head, err := SeedGenesis(context.Background(), w.store, w.genesisEntry, "Owner's Mac")
	if err != nil {
		w.t.Fatal(err)
	}
	return head
}

// head is the stored head and its state.
func (w *localWorld) head() (Head, account.TrustStateV2) {
	w.t.Helper()
	head, err := w.store.Load(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	state, err := ParseHeadState(head.CommitWire)
	if err != nil {
		w.t.Fatal(err)
	}
	return head, state
}

// principal is device's principal under the current head.
func (w *localWorld) principal(device trusttest.Device) sessionauth.Principal {
	epoch, _ := identity.NewTrustEpoch(1)
	return sessionauth.Principal{AccountID: w.accountID, ClientID: device.ID, NodeID: w.node.NodeID, TrustEpoch: epoch, PersonID: device.PersonID, Role: device.Role}
}

// joinCode is a registered offer with its MAC key.
type joinCode struct {
	offer  trust.NodeJoinOffer
	wire   []byte
	macKey [32]byte
}

// offer is a join offer creator signs, expiring after ttl.
func (w *localWorld) offer(creator trusttest.Device, ttl time.Duration) joinCode {
	w.t.Helper()
	offer, macKey := trusttest.Offer(w.accountID, w.node.NodeID, creator, w.clock.Now())
	offer.ExpiresAt = offer.CreatedAt.Add(ttl)
	offer.Signature = trusttest.Sign(creator.Signing, trust.NodeJoinOfferTranscript(offer))
	wire, err := trust.EncodeNodeJoinOffer(offer)
	if err != nil {
		w.t.Fatal(err)
	}
	return joinCode{offer: offer, wire: wire, macKey: macKey}
}

// request is device's join request for code and its MAC.
func (w *localWorld) request(device trusttest.Device, code joinCode, label string) ([]byte, [32]byte) {
	w.t.Helper()
	request := trusttest.Request(code.offer, device, label, w.clock.Now())
	wire, err := trust.EncodeNodeJoinRequest(request)
	if err != nil {
		w.t.Fatal(err)
	}
	return wire, trust.NodeJoinRequestMAC(code.macKey, request)
}

// joinAdmission is approver's admission of pending's device after previous,
// for newcomer's person and role.
func (w *localWorld) joinAdmission(previous account.TrustStateV2, approver trusttest.Device, newcomer trusttest.Device, code joinCode, pending PendingJoin) trust.HistoryEntryV2 {
	evidence := trusttest.JoinEvidence(code.offer, pending.Request, pending.Pending)
	state := trusttest.Next(previous, approver, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{newcomer}, Evidence: evidence})
	return trust.HistoryEntryV2{State: state, Evidence: evidence}
}

// join runs a whole device-approved join of newcomer by approver.
func (w *localWorld) join(approver, newcomer trusttest.Device, label string) Head {
	w.t.Helper()
	ctx := context.Background()
	code := w.offer(approver, 10*time.Minute)
	if _, err := w.authority.RegisterOffer(ctx, w.principal(approver), code.wire, code.macKey); err != nil {
		w.t.Fatalf("register offer: %v", err)
	}
	requestWire, mac := w.request(newcomer, code, label)
	if _, err := w.authority.SubmitJoin(ctx, requestWire, mac); err != nil {
		w.t.Fatalf("submit join: %v", err)
	}
	pending, found, err := w.store.Pending(ctx, code.offer.OfferID)
	if err != nil || !found {
		w.t.Fatalf("pending = %v/%v", found, err)
	}
	head, previous := w.head()
	written, err := w.authority.Submit(ctx, w.principal(approver), head.Checkpoint, w.wire(w.joinAdmission(previous, approver, newcomer, code, pending)))
	if err != nil {
		w.t.Fatalf("admission = %v", err)
	}
	return written
}

// next is signer's successor of the head.
func (w *localWorld) next(signer trusttest.Device, change trusttest.Change) trust.HistoryEntryV2 {
	_, previous := w.head()
	return trust.HistoryEntryV2{State: trusttest.Next(previous, signer, change), Evidence: change.Evidence}
}

// submit sends signer's change to the authority.
func (w *localWorld) submit(signer trusttest.Device, change trusttest.Change) (Head, error) {
	head, _ := w.head()
	return w.authority.Submit(context.Background(), w.principal(signer), head.Checkpoint, w.wire(w.next(signer, change)))
}

// wire is entry's canonical wire.
func (w *localWorld) wire(entry trust.HistoryEntryV2) []byte {
	w.t.Helper()
	encoded, err := trust.EncodeHistoryEntryV2(entry)
	if err != nil {
		w.t.Fatal(err)
	}
	return encoded
}

// writeNext stores entry as the head's successor directly (no validation
// beyond the store's).
func (w *localWorld) writeNext(store Store, entry trust.HistoryEntryV2) Head {
	w.t.Helper()
	ctx := context.Background()
	head, err := store.Load(ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	commitWire, err := trust.EncodeTrustStateV2(entry.State)
	if err != nil {
		w.t.Fatal(err)
	}
	next := cloneHead(head)
	next.Revision, next.Checkpoint, next.CommitWire = head.Revision+1, entry.Checkpoint(), commitWire
	previous := *entry.State.PreviousCommitDigest
	written, err := store.Write(ctx, head.Revision, next, []Commit{{Checkpoint: next.Checkpoint, Previous: &previous, CommitWire: commitWire, EntryWire: w.wire(entry)}})
	if err != nil {
		w.t.Fatal(err)
	}
	return written
}

// authorizer is an authorizer over store.
func (w *localWorld) authorizer(store Store) *Authorizer {
	w.t.Helper()
	authorizer, err := NewAuthorizer(AuthorizerConfig{Store: store, Account: w.accountID, NodeID: w.node.NodeID, Audience: w.audience, NodeSigningPublic: w.node.SigningPublic(), NodeAgreementPublic: w.node.AgreementPublic()})
	if err != nil {
		w.t.Fatal(err)
	}
	return authorizer
}

// candidate is device's signed request with sequence.
func (w *localWorld) candidate(device trusttest.Device, sequence uint64) sessionauth.Candidate {
	epoch, _ := identity.NewTrustEpoch(1)
	return w.candidateAt(device, sequence, epoch)
}

func (w *localWorld) candidateAt(device trusttest.Device, sequence uint64, epoch identity.TrustEpoch) sessionauth.Candidate {
	body := []byte(`{}`)
	signed := nodesession.SignedRequestV1{AccountID: w.accountID, ClientID: device.ID, NodeID: w.node.NodeID, TrustEpoch: epoch, Audience: w.audience, Sequence: sequence, Method: http.MethodPost, Path: "/v1/probe", BodySHA256: sha256.Sum256(body), IssuedAt: w.clock.Now().Truncate(time.Second)}
	signed.Signature = trusttest.Sign(device.Signing, nodesession.RequestTranscript(signed))
	return sessionauth.Candidate{Signed: signed, Transcript: nodesession.RequestTranscript(signed), Body: body}
}

func mustHead(t testing.TB, store Store) Head {
	t.Helper()
	head, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func mustJSON(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return fields
}

// benchWorld is a seeded account on store (memory when nil) with b's device
// joined.
func benchWorld(t testing.TB, store func(*localWorld) LocalStore) (*localWorld, LocalStore) {
	if store == nil {
		store = func(*localWorld) LocalStore { return NewMemoryLocalStore() }
	}
	w := newLocalWorldWithStore(t, false, store)
	w.seedGenesis()
	w.join(w.a, w.b, "iPhone")
	return w, w.store
}

// seedStore writes the genesis into an empty store.
func (w *localWorld) seedStore(store Store) Head {
	w.t.Helper()
	genesis := w.genesis()
	commitWire, err := trust.EncodeTrustStateV2(genesis.State)
	if err != nil {
		w.t.Fatal(err)
	}
	checkpoint := genesis.Checkpoint()
	head, err := store.Write(context.Background(), 0, Head{Revision: 1, Checkpoint: checkpoint, CommitWire: commitWire, Base: checkpoint, FromGenesis: true}, []Commit{{Checkpoint: checkpoint, CommitWire: commitWire, EntryWire: w.wire(genesis)}})
	if err != nil {
		w.t.Fatal(err)
	}
	return head
}

// admit is signer's admission of device after state (no evidence: the
// store's rules only).
func (w *localWorld) admit(state account.TrustStateV2, signer, device trusttest.Device) trust.HistoryEntryV2 {
	return trust.HistoryEntryV2{State: trusttest.Next(state, signer, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{device}})}
}

func mustAccountID(t testing.TB, value string) identity.AccountID {
	t.Helper()
	id, err := identity.ParseAccountID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mustDeviceID(t testing.TB, value string) identity.DeviceID {
	t.Helper()
	id, err := identity.ParseDeviceID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
