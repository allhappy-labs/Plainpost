package accounttrust

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

func TestNodeGenesisIsAcceptedOnceAndASecondGenesisIsRefused(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	head := w.seedGenesis()
	if !head.FromGenesis || head.Base != head.Checkpoint || head.Checkpoint != w.genesis().Checkpoint() {
		t.Fatalf("seeded head = %#v", head)
	}
	again, err := SeedGenesis(ctx, w.store, w.genesis(), "Owner's Mac")
	if err != nil || again.Checkpoint != head.Checkpoint {
		t.Fatalf("same genesis again = %#v/%v", again, err)
	}
	other := newWorld(t)
	if _, err := SeedGenesis(ctx, w.store, other.genesis(), "Other"); !errors.Is(err, ErrRefused) {
		t.Fatalf("second genesis = %v", err)
	}
	labels, err := w.store.Labels(ctx)
	if err != nil || labels[w.a.ID] != "Owner's Mac" {
		t.Fatalf("labels = %v/%v", labels, err)
	}
}

// TestGenesisBindsThisNodeAndRequiresEvidence: the genesis needs this Node's
// presentation as evidence, with the keys the Node record carries.
func TestGenesisBindsThisNodeAndRequiresEvidence(t *testing.T) {
	w := newWorld(t)
	if _, err := trust.ValidateNodeGenesisV2(w.genesis(), w.binding()); err != nil {
		t.Fatal(err)
	}
	bare := trust.HistoryEntryV2{State: trusttest.Genesis(w.accountID, w.policy, w.a, w.nodeDev, nil)}
	if _, err := trust.ValidateNodeGenesisV2(bare, w.binding()); err == nil {
		t.Fatal("a genesis without evidence was accepted")
	}
	otherCapability := w.binding()
	otherCapability.CapabilityID[0] ^= 1
	if _, err := trust.ValidateNodeGenesisV2(w.genesis(), otherCapability); err == nil {
		t.Fatal("a genesis for another capability was accepted")
	}
	hosted := w.binding()
	hosted.RequireNoOperatorAdmission = true
	operator := newLocalWorld(t, true)
	binding := operator.binding()
	binding.RequireNoOperatorAdmission = true
	if _, err := trust.ValidateNodeGenesisV2(operator.genesis(), binding); err == nil {
		t.Fatal("a hosted Node accepted a chain that allows operator admission")
	}
	if _, err := trust.ValidateNodeGenesisV2(w.genesis(), hosted); err != nil {
		t.Fatalf("hosted genesis = %v", err)
	}
}

// TestMemberAdmitsTheirOwnDevice: a member joins a device for their own
// person (Q1 c); the offer is consumed and the label served.
func TestMemberAdmitsTheirOwnDevice(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	w.join(w.a, w.c, "Pixel")
	second := trusttest.NewDevice(w.c.PersonID, "windows", account.RoleMember)
	head := w.join(w.c, second, "Surface")
	_, state := w.head()
	if record, found := trust.MemberV2(state.Members, second.ID); !found || record.PersonID != w.c.PersonID || record.Role != account.RoleMember || record.Platform != "windows" || head.Revision != 3 {
		t.Fatalf("member's own device = %#v/%v", record, found)
	}
	labels, _ := w.store.Labels(ctx)
	if labels[second.ID] != "Surface" {
		t.Fatalf("labels = %v", labels)
	}
}

// TestMemberCannotAdmitAnotherPerson: a member's admission of a new person,
// or of their own person as admin, is refused; an admin admits anyone.
func TestMemberCannotAdmitAnotherPerson(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	w.join(w.a, w.c, "Pixel")
	for name, newcomer := range map[string]trusttest.Device{
		"new person":       trusttest.NewDevice(trusttest.NewPerson(), "ios", account.RoleMember),
		"own person admin": trusttest.NewDevice(w.c.PersonID, "ios", account.RoleAdmin),
	} {
		code := w.offer(w.c, 10*time.Minute)
		if _, err := w.authority.RegisterOffer(ctx, w.principal(w.c), code.wire, code.macKey); err != nil {
			t.Fatal(err)
		}
		requestWire, mac := w.request(newcomer, code, "Phone")
		if _, err := w.authority.SubmitJoin(ctx, requestWire, mac); err != nil {
			t.Fatal(err)
		}
		pending, _, _ := w.store.Pending(ctx, code.offer.OfferID)
		head, previous := w.head()
		if _, err := w.authority.Submit(ctx, w.principal(w.c), head.Checkpoint, w.wire(w.joinAdmission(previous, w.c, newcomer, code, pending))); !errors.Is(err, ErrRefused) {
			t.Errorf("%s = %v", name, err)
		}
	}
	w.join(w.a, w.d, "iPad")
}

func TestNodeJoinRefusesBadMACExpiredAndReusedOffersAndWrongSigners(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	code := w.offer(w.a, 10*time.Minute)
	if _, err := w.authority.RegisterOffer(ctx, w.principal(w.b), code.wire, code.macKey); !errors.Is(err, ErrNotSigner) {
		t.Fatalf("offer by another caller = %v", err)
	}
	stranger := w.offer(w.c, 10*time.Minute)
	if _, err := w.authority.RegisterOffer(ctx, w.principal(w.c), stranger.wire, stranger.macKey); !errors.Is(err, ErrRefused) {
		t.Fatalf("offer by a stranger = %v", err)
	}
	if _, err := w.authority.RegisterOffer(ctx, w.principal(w.a), code.wire, code.macKey); err != nil {
		t.Fatal(err)
	}
	requestWire, mac := w.request(w.b, code, "iPhone")
	mac[0] ^= 1
	if _, err := w.authority.SubmitJoin(ctx, requestWire, mac); !errors.Is(err, ErrRefused) {
		t.Fatalf("bad MAC = %v", err)
	}
	mac[0] ^= 1
	receipt, err := w.authority.SubmitJoin(ctx, requestWire, mac)
	if err != nil || receipt.DeviceID != w.b.ID || receipt.ExistingMember {
		t.Fatalf("receipt = %#v/%v", receipt, err)
	}
	pending, _, _ := w.store.Pending(ctx, code.offer.OfferID)
	head, previous := w.head()
	// The admission must be the request's device with its platform and keys.
	wrongPlatform := w.b
	wrongPlatform.Platform = "macos"
	if _, err := w.authority.Submit(ctx, w.principal(w.a), head.Checkpoint, w.wire(w.joinAdmission(previous, w.a, wrongPlatform, code, pending))); !errors.Is(err, ErrRefused) {
		t.Fatalf("admission with another platform = %v", err)
	}
	// Only the offer's creator signs its admission.
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.d}}))
	head, previous = w.head()
	if _, err := w.authority.Submit(ctx, w.principal(w.d), head.Checkpoint, w.wire(w.joinAdmission(previous, w.d, w.b, code, pending))); !errors.Is(err, ErrRefused) {
		t.Fatalf("admission by another device = %v", err)
	}
	// Without evidence an admission is refused.
	bare := w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.b}})
	if _, err := w.authority.Submit(ctx, w.principal(w.a), head.Checkpoint, w.wire(bare)); !errors.Is(err, ErrRefused) {
		t.Fatalf("admission without evidence = %v", err)
	}
	// Expired.
	w.clock.Advance(trust.NodePendingDeviceLifetime)
	if _, err := w.authority.Submit(ctx, w.principal(w.a), head.Checkpoint, w.wire(w.joinAdmission(previous, w.a, w.b, code, pending))); !errors.Is(err, ErrRefused) {
		t.Fatalf("expired pending = %v", err)
	}
}

func TestNodeJoinConsumesTheOffer(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	code := w.offer(w.a, 10*time.Minute)
	if _, err := w.authority.RegisterOffer(ctx, w.principal(w.a), code.wire, code.macKey); err != nil {
		t.Fatal(err)
	}
	requestWire, mac := w.request(w.b, code, "iPhone")
	if _, err := w.authority.SubmitJoin(ctx, requestWire, mac); err != nil {
		t.Fatal(err)
	}
	pending, _, _ := w.store.Pending(ctx, code.offer.OfferID)
	head, previous := w.head()
	entry := w.wire(w.joinAdmission(previous, w.a, w.b, code, pending))
	written, err := w.authority.Submit(ctx, w.principal(w.a), head.Checkpoint, entry)
	if err != nil {
		t.Fatal(err)
	}
	// The same entry again answers the head; the offer takes nothing more.
	if again, err := w.authority.Submit(ctx, w.principal(w.a), head.Checkpoint, entry); err != nil || again.Checkpoint != written.Checkpoint {
		t.Fatalf("repeat = %#v/%v", again, err)
	}
	if _, err := w.authority.SubmitJoin(ctx, requestWire, mac); !errors.Is(err, ErrRefused) {
		t.Fatalf("request on a used offer = %v", err)
	}
	offer, _, _ := w.store.Offer(ctx, code.offer.OfferID)
	if offer.Used == nil || offer.MACKey != ([32]byte{}) {
		t.Fatalf("used offer = %#v", offer)
	}
	state, err := w.authority.JoinStatus(ctx, code.offer.OfferID, w.b.ID, w.clock.Now(), trusttest.Sign(w.b.Signing, trust.NodeJoinStatusTranscript(code.offer.OfferID, w.b.ID, w.clock.Now())))
	if err != nil || state.State != JoinAdmitted || state.Head != written.Checkpoint {
		t.Fatalf("join status = %#v/%v", state, err)
	}
}

func TestRemovalRulesStaleParentNodeTargetAndRecovery(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	w.join(w.a, w.b, "iPhone")
	w.join(w.a, w.c, "Pixel")
	w.join(w.a, w.d, "iPad")
	// A member removes only their own person's devices.
	if _, err := w.submit(w.c, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.d.ID}}); !errors.Is(err, ErrRefused) {
		t.Fatalf("member removing another person = %v", err)
	}
	if _, err := w.submit(w.c, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.c.ID}}); err != nil {
		t.Fatalf("member removing itself = %v", err)
	}
	// Nobody removes the Node.
	if _, err := w.submit(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.node.NodeID}}); !errors.Is(err, ErrNodeTarget) {
		t.Fatalf("removing the Node = %v", err)
	}
	// The last admin person stays.
	if _, err := w.submit(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.a.ID, w.b.ID}}); !errors.Is(err, ErrRefused) {
		t.Fatalf("removing every admin = %v", err)
	}
	// A stale parent answers the head.
	head, _ := w.head()
	stale := w.next(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.d.ID}})
	if _, err := w.submit(w.a, trusttest.Change{Kind: account.TransitionV2RoleChange, Resign: map[identity.DeviceID]string{w.d.ID: account.RoleAdmin}}); err != nil {
		t.Fatalf("role change = %v", err)
	}
	var staleErr StaleParentError
	if _, err := w.authority.Submit(ctx, w.principal(w.a), head.Checkpoint, w.wire(stale)); !errors.As(err, &staleErr) {
		t.Fatalf("stale parent = %v", err)
	}
	// The signer must be the caller.
	current, _ := w.head()
	if _, err := w.authority.Submit(ctx, w.principal(w.b), current.Checkpoint, w.wire(w.next(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.d.ID}}))); !errors.Is(err, ErrNotSigner) {
		t.Fatalf("caller not the signer = %v", err)
	}
	// A recovery use never goes through /v1/trust/commits.
	key := trusttest.NewRecoveryKey(w.a.PersonID, account.RoleAdmin)
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{key}}))
	replacement := trusttest.NewDevice(w.a.PersonID, "macos", account.RoleAdmin)
	evidence := trusttest.RecoveryUseEvidence(w.accountID, key.ID, replacement.ID, w.clock.Now())
	if _, err := w.submit(key, trusttest.Change{Kind: account.TransitionV2Recovery, Add: []trusttest.Device{replacement}, Remove: []identity.DeviceID{key.ID}, Evidence: evidence}); !errors.Is(err, ErrNotSigner) && !errors.Is(err, ErrRecoveryRefused) {
		t.Fatalf("recovery on the commit route = %v", err)
	}
	current, _ = w.head()
	use := w.next(key, trusttest.Change{Kind: account.TransitionV2Recovery, Add: []trusttest.Device{replacement}, Remove: []identity.DeviceID{key.ID}, Evidence: evidence})
	if _, err := w.authority.Submit(ctx, w.principal(key), current.Checkpoint, w.wire(use)); !errors.Is(err, ErrRecoveryRefused) {
		t.Fatalf("recovery on the commit route = %v", err)
	}
}

// TestAStateSignedUnderAnUnknownSuiteIsUpdateRequired: a member of a suite
// this Node does not know (a newer client admitted it) signs a change; the
// Node answers update required, never a refusal that reads as tampering.
func TestAStateSignedUnderAnUnknownSuiteIsUpdateRequired(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	newer := trusttest.NewDevice(w.a.PersonID, "macos", account.RoleAdmin)
	newer.Suite = "ml-dsa-v1"
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{newer}}))
	head, _ := w.head()
	change := w.next(newer, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.b}})
	if _, err := w.authority.Submit(ctx, w.principal(newer), head.Checkpoint, w.wire(change)); !errors.Is(err, ErrUpdateRequired) {
		t.Fatalf("unknown-suite signer = %v", err)
	}
}

func TestOperatorAdmissionIsRefusedWhenTheFlagIsOffOrTheChainSaysNo(t *testing.T) {
	ctx := context.Background()
	off := newWorld(t)
	off.seedGenesis()
	if _, err := off.authority.NewOperatorOffer(ctx, nil); !errors.Is(err, ErrOperatorAdmissionOff) {
		t.Fatalf("flag off = %v", err)
	}
	refusing := newLocalWorldWithStore(t, true, func(*localWorld) LocalStore { return NewMemoryLocalStore() })
	refusing.policy.NoOperatorAdmission = true
	evidence := trusttest.GenesisEvidence(refusing.accountID, refusing.nodeDev, refusing.noise, refusing.capability, refusing.origin)
	refusing.genesisEntry = trust.HistoryEntryV2{State: trusttest.Genesis(refusing.accountID, refusing.policy, refusing.a, refusing.nodeDev, evidence), Evidence: evidence}
	refusing.seedGenesis()
	if _, err := refusing.authority.NewOperatorOffer(ctx, nil); !errors.Is(err, ErrChainRefusesOperator) {
		t.Fatalf("chain refuses = %v", err)
	}
	if _, err := refusing.authority.OperatorRemove(ctx, refusing.a.ID); !errors.Is(err, ErrChainRefusesOperator) {
		t.Fatalf("chain refuses removal = %v", err)
	}
}

// operatorJoin runs an operator admission of newcomer for person.
func (w *localWorld) operatorJoin(newcomer trusttest.Device, person *account.PersonID) (Head, account.DeviceTrustRecordV2, error) {
	w.t.Helper()
	ctx := context.Background()
	operator, err := w.authority.NewOperatorOffer(ctx, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	stored, _, _ := w.store.Offer(ctx, operator.Offer.OfferID)
	requestWire, mac := w.request(newcomer, joinCode{offer: operator.Offer, wire: stored.Wire, macKey: stored.MACKey}, "Operator device")
	if _, err := w.authority.SubmitJoin(ctx, requestWire, mac); err != nil {
		w.t.Fatal(err)
	}
	return w.authority.OperatorAdmit(ctx, operator.Offer.OfferID, person)
}

// TestOperatorAdmissionKeepsThePersonsRole: the Node admits a new person as
// member, or a device for an existing person with that person's role (an
// admin's included: disclosed by the setup tool and an admin notice); on a
// personal chain its one person.
func TestOperatorAdmissionKeepsThePersonsRole(t *testing.T) {
	w := newLocalWorld(t, true)
	w.seedGenesis()
	_, member, err := w.operatorJoin(w.c, nil)
	if err != nil || member.Role != account.RoleMember || member.PersonID.IsZero() || member.PersonID == w.a.PersonID || member.SignerDeviceID != w.node.NodeID {
		t.Fatalf("new person = %#v/%v", member, err)
	}
	person := w.a.PersonID
	_, admin, err := w.operatorJoin(w.b, &person)
	if err != nil || admin.Role != account.RoleAdmin || admin.PersonID != w.a.PersonID {
		t.Fatalf("admin's device = %#v/%v", admin, err)
	}
	unknown := trusttest.NewPerson()
	if _, _, err := w.operatorJoin(w.d, &unknown); !errors.Is(err, ErrPersonNotFound) {
		t.Fatalf("unknown person = %v", err)
	}

	personal := newLocalWorld(t, true)
	personal.policy.Audience = account.AudiencePersonal
	evidence := trusttest.GenesisEvidence(personal.accountID, personal.nodeDev, personal.noise, personal.capability, personal.origin)
	personal.genesisEntry = trust.HistoryEntryV2{State: trusttest.Genesis(personal.accountID, personal.policy, personal.a, personal.nodeDev, evidence), Evidence: evidence}
	personal.seedGenesis()
	_, owned, err := personal.operatorJoin(personal.b, nil)
	if err != nil || owned.PersonID != personal.a.PersonID || owned.Role != account.RoleAdmin {
		t.Fatalf("personal chain = %#v/%v", owned, err)
	}
}

func TestOperatorRemoval(t *testing.T) {
	ctx := context.Background()
	w := newLocalWorld(t, true)
	w.seedGenesis()
	w.join(w.a, w.b, "iPhone")
	if _, err := w.authority.OperatorRemove(ctx, w.node.NodeID); !errors.Is(err, ErrNodeTarget) {
		t.Fatalf("removing the Node = %v", err)
	}
	if _, err := w.authority.OperatorRemove(ctx, w.c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing a stranger = %v", err)
	}
	head, err := w.authority.OperatorRemove(ctx, w.b.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, state := w.head()
	if _, found := trust.MemberV2(state.Members, w.b.ID); found || state.SignerDeviceID != w.node.NodeID || head.Revision != 3 {
		t.Fatalf("after removal: %#v", state.Transition)
	}
}

// TestChainPagesStayWithinTheirByteBudget: a page carries at least one entry
// and stops before its budget.
func TestChainPagesStayWithinTheirByteBudget(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	w.join(w.a, w.b, "iPhone")
	w.join(w.a, w.c, "Pixel")
	page, err := w.authority.Chain(ctx, nil, 0)
	if err != nil || len(page.Entries) != 3 || page.More {
		t.Fatalf("whole chain = %d/%v/%v", len(page.Entries), page.More, err)
	}
	small, err := w.authority.chain(ctx, nil, 0, 1)
	if err != nil || len(small.Entries) != 1 || !small.More {
		t.Fatalf("one-byte budget = %d/%v/%v", len(small.Entries), small.More, err)
	}
	for _, entry := range page.Entries {
		if _, err := trust.DecodeHistoryEntryV2(entry); err != nil {
			t.Fatalf("served entry: %v", err)
		}
	}
	verifier := trust.NewChainV2()
	for _, raw := range page.Entries {
		entry, _ := trust.DecodeHistoryEntryV2(raw)
		if _, err := verifier.Append(entry.State); err != nil {
			t.Fatalf("served chain does not verify: %v", err)
		}
	}
}

func TestWatchReportsHeadChangesMadeElsewhere(t *testing.T) {
	w := newWorld(t)
	var removed atomic.Value
	var changed atomic.Int32
	authority, err := NewLocalAuthority(LocalAuthorityConfig{Store: w.store, Account: w.accountID, Keys: w.node, Clock: w.clock.Now, OnRemoved: func(id identity.DeviceID) { removed.Store(id) }, OnChanged: func() { changed.Add(1) }})
	if err != nil {
		t.Fatal(err)
	}
	w.seedGenesis()
	w.join(w.a, w.b, "iPhone")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := authority.StartWatch(ctx, 10*time.Millisecond, nil)
	time.Sleep(30 * time.Millisecond)
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.b.ID}}))
	authority.Nudge()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && removed.Load() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	if id, _ := removed.Load().(identity.DeviceID); id != w.b.ID || changed.Load() == 0 {
		t.Fatalf("removed = %v, changed = %d", removed.Load(), changed.Load())
	}
	cancel()
	<-done
}
