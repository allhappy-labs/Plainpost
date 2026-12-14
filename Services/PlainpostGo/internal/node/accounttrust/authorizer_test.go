package accounttrust

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// TestAuthorizerAcceptsOnlyDevicesWithAuthority: a device of the head with a
// role and suite the Node knows signs requests, and its principal carries its
// person and role; a recovery key, a record of an unknown kind, role or suite,
// and a stranger do not.
func TestAuthorizerAcceptsOnlyDevicesWithAuthority(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	authorizer := w.authorizer(w.store)
	principal, err := authorizer.Authorize(ctx, w.candidate(w.a, 1))
	if err != nil {
		t.Fatal(err)
	}
	if principal.ClientID != w.a.ID || principal.PersonID != w.a.PersonID || principal.Role != account.RoleAdmin || !principal.IsAdmin() {
		t.Fatalf("principal = %#v", principal)
	}
	if _, err := authorizer.Authorize(ctx, w.candidate(w.c, 1)); !errors.Is(err, ErrRejected) {
		t.Fatalf("stranger = %v", err)
	}
	recovery := trusttest.NewRecoveryKey(w.a.PersonID, account.RoleAdmin)
	unknownKind := trusttest.NewDevice(trusttest.NewPerson(), "", account.RoleMember)
	unknownKind.Kind = "terminal"
	unknownRole := trusttest.NewDevice(trusttest.NewPerson(), "ios", "auditor")
	unknownSuite := trusttest.NewDevice(trusttest.NewPerson(), "ios", account.RoleMember)
	unknownSuite.Suite = "ml-dsa-v1"
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.c}}))
	for _, device := range []trusttest.Device{recovery, unknownKind, unknownRole, unknownSuite} {
		w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{device}}))
	}
	member, err := authorizer.Authorize(ctx, w.candidate(w.c, 1))
	if err != nil || member.Role != account.RoleMember || member.PersonID != w.c.PersonID || member.IsAdmin() {
		t.Fatalf("member = %#v/%v", member, err)
	}
	for name, device := range map[string]trusttest.Device{"recovery key": recovery, "unknown kind": unknownKind, "unknown role": unknownRole, "unknown suite": unknownSuite} {
		if _, err := authorizer.Authorize(ctx, w.candidate(device, 1)); !errors.Is(err, ErrRejected) {
			t.Errorf("%s = %v", name, err)
		}
	}
}

func TestAuthorizerTakesTheEpochFromTheHead(t *testing.T) {
	w := newWorld(t)
	w.seedGenesis()
	authorizer := w.authorizer(w.store)
	two, _ := identity.NewTrustEpoch(2)
	if _, err := authorizer.Authorize(context.Background(), w.candidateAt(w.a, 1, two)); !errors.Is(err, ErrRejected) {
		t.Fatalf("another epoch = %v", err)
	}
}

func TestAuthorizerRefusesHeadsWithoutThisNode(t *testing.T) {
	w := newWorld(t)
	w.seedGenesis()
	other := newWorld(t)
	authorizer, err := NewAuthorizer(AuthorizerConfig{Store: w.store, Account: w.accountID, NodeID: other.node.NodeID, Audience: w.audience, NodeSigningPublic: other.node.SigningPublic(), NodeAgreementPublic: other.node.AgreementPublic()})
	if err != nil {
		t.Fatal(err)
	}
	candidate := w.candidate(w.a, 1)
	candidate.Signed.NodeID = other.node.NodeID
	if _, err := authorizer.Authorize(context.Background(), candidate); !errors.Is(err, ErrRejected) {
		t.Fatalf("head without this Node = %v", err)
	}
}

// TestRoleChangeReachesTheNextPrincipal: a role change re-signs the person's
// records and the next request carries the new role on the same stream.
func TestRoleChangeReachesTheNextPrincipal(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	authorizer := w.authorizer(w.store)
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.c}}))
	before, err := authorizer.Authorize(ctx, w.candidate(w.c, 1))
	if err != nil || before.Role != account.RoleMember {
		t.Fatalf("before = %#v/%v", before, err)
	}
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2RoleChange, Resign: map[identity.DeviceID]string{w.c.ID: account.RoleAdmin}}))
	after, err := authorizer.Authorize(ctx, w.candidate(w.c, 2))
	if err != nil || after.Role != account.RoleAdmin || after.Stream() != before.Stream() {
		t.Fatalf("after = %#v/%v", after, err)
	}
}

func TestMutationFreshnessDropsOnATrustChange(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	authorizer := w.authorizer(w.store)
	principal, err := authorizer.Authorize(ctx, w.candidate(w.a, 1))
	if err != nil {
		t.Fatal(err)
	}
	transcript := []byte("mutation")
	signature := trusttest.Sign(w.a.Signing, transcript)
	if err := authorizer.VerifyNodeSyncMutation(ctx, principal, transcript, signature); err != nil {
		t.Fatalf("fresh mutation = %v", err)
	}
	// The stream, not the record facts, keys the freshness.
	stream := principal.Stream()
	if err := authorizer.VerifyNodeSyncMutation(ctx, stream, transcript, signature); err != nil {
		t.Fatalf("mutation by stream = %v", err)
	}
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.b}}))
	if err := authorizer.VerifyNodeSyncMutation(ctx, principal, transcript, signature); !errors.Is(err, ErrRejected) {
		t.Fatalf("mutation after a trust change = %v", err)
	}
}

func TestCurrentMutationSignerDropsARevokedDevice(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	authorizer := w.authorizer(w.store)
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.b}}))
	principal := w.principal(w.b)
	if current, err := authorizer.CurrentMutationSigner(ctx, principal); err != nil || !current {
		t.Fatalf("b = %v/%v", current, err)
	}
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.b.ID}}))
	if current, err := authorizer.CurrentMutationSigner(ctx, principal); err != nil || current {
		t.Fatalf("revoked b = %v/%v", current, err)
	}
}

// TestRemovedDeviceIsToldItWasRemoved: an authentic request of a device a
// stored state removed (a revocation, or a recovery use) is
// sessionauth.ErrDeviceRemoved; an impostor using its ID is a rejection.
func TestRemovedDeviceIsToldItWasRemoved(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	authorizer := w.authorizer(w.store)
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.b}}))
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.b.ID}}))
	if _, err := authorizer.Authorize(ctx, w.candidate(w.b, 1)); !errors.Is(err, sessionauth.ErrDeviceRemoved) {
		t.Fatalf("removed b = %v", err)
	}
	impostor := w.b
	impostor.Signing = trusttest.NewKey()
	if _, err := authorizer.Authorize(ctx, w.candidate(impostor, 1)); errors.Is(err, sessionauth.ErrDeviceRemoved) || !errors.Is(err, ErrRejected) {
		t.Fatalf("impostor = %v", err)
	}
	// A recovery use removes too.
	key := trusttest.NewRecoveryKey(w.a.PersonID, account.RoleAdmin)
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{key}}))
	replacement := trusttest.NewDevice(w.a.PersonID, "macos", account.RoleAdmin)
	evidence := trusttest.RecoveryUseEvidence(w.accountID, key.ID, replacement.ID, w.clock.Now())
	use := w.next(key, trusttest.Change{Kind: account.TransitionV2Recovery, Add: []trusttest.Device{replacement}, Remove: []identity.DeviceID{key.ID, w.a.ID}, Evidence: evidence})
	if _, err := trust.DecodeHistoryEntryV2(w.wire(use)); err != nil {
		t.Fatal(err)
	}
	w.writeNext(w.store, use)
	if _, err := authorizer.Authorize(ctx, w.candidate(w.a, 1)); !errors.Is(err, sessionauth.ErrDeviceRemoved) {
		t.Fatalf("device a recovery use removed = %v", err)
	}
	if _, err := authorizer.Authorize(ctx, w.candidate(replacement, 1)); err != nil {
		t.Fatalf("recovered device = %v", err)
	}
}

// TestRemovedDeviceRequestsReadTheChainOncePerHead: a request naming a
// removed device's ID, authentic or not, is answered from the removed set the
// Authorizer built once for the stored head; it never reloads the chain.
func TestRemovedDeviceRequestsReadTheChainOncePerHead(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedGenesis()
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.b}}))
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.b.ID}}))
	counting := &countingStore{LocalStore: w.store}
	authorizer := w.authorizer(counting)
	impostor := w.b
	impostor.Signing = trusttest.NewKey()
	for range 20 {
		if _, err := authorizer.Authorize(ctx, w.candidate(impostor, 1)); errors.Is(err, sessionauth.ErrDeviceRemoved) || !errors.Is(err, ErrRejected) {
			t.Fatalf("impostor = %v", err)
		}
		if _, err := authorizer.Authorize(ctx, w.candidate(w.b, 1)); !errors.Is(err, sessionauth.ErrDeviceRemoved) {
			t.Fatalf("removed b = %v", err)
		}
	}
	if counting.chainReads != 1 {
		t.Fatalf("chain reads for one head = %d, want 1", counting.chainReads)
	}
	// A new head rebuilds the set once.
	c := trusttest.NewDevice(w.a.PersonID, "ios", account.RoleAdmin)
	w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{c}}))
	for range 5 {
		if _, err := authorizer.Authorize(ctx, w.candidate(w.b, 1)); !errors.Is(err, sessionauth.ErrDeviceRemoved) {
			t.Fatalf("removed b after a new head = %v", err)
		}
	}
	if counting.chainReads != 2 {
		t.Fatalf("chain reads after one new head = %d, want 2", counting.chainReads)
	}
}
