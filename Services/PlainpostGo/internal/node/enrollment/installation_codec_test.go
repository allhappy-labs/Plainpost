package enrollment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestInstallationStateCodecRoundTripsCanonicalBootstrapBinding(t *testing.T) {
	local, err := GenerateIdentity(bytes.NewReader(bytes.Repeat([]byte{13}, 256)))
	if err != nil {
		t.Fatal(err)
	}
	binding := BootstrapState{CapabilityID: BootstrapCapabilityID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, NodeDeviceID: local.NodeID, SigningKeyDigest: sha256.Sum256(local.Public().SigningPublic)}
	state := InstallationState{Revision: 7, Identity: local, Bootstrap: &binding}
	wire, err := encodeInstallationState(state)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeInstallationState(state.Revision, wire)
	if err != nil || !reflect.DeepEqual(decoded.Bootstrap, state.Bootstrap) {
		t.Fatalf("bootstrap installation round trip failed: %v", err)
	}
	if !bytes.Contains(wire, []byte(`"bootstrap":{"capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","nodeDeviceID":"`)) || !bytes.Contains(wire, []byte(`"consumed":false`)) {
		t.Fatal("bootstrap installation wire omitted its canonical explicit state")
	}

	idText := base64.RawURLEncoding.EncodeToString(binding.CapabilityID[:])
	zeroID := base64.RawURLEncoding.EncodeToString(make([]byte, 16))
	otherNode := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	badDigest := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	for _, corrupted := range [][]byte{
		bytes.Replace(wire, []byte(`"consumed":false`), []byte(`"unknown":false,"consumed":false`), 1),
		bytes.Replace(wire, []byte(`"consumed":false`), []byte(`"consumed":false,"consumed":false`), 1),
		bytes.Replace(wire, []byte(idText), []byte(idText+"=="), 1),
		bytes.Replace(wire, []byte(idText), []byte(zeroID), 1),
		bytes.Replace(wire, []byte(local.NodeID.String()), []byte(otherNode), 1),
		bytes.Replace(wire, []byte(base64.RawURLEncoding.EncodeToString(binding.SigningKeyDigest[:])), []byte(badDigest), 1),
		bytes.Replace(wire, []byte(`"consumed":false`), []byte(`"consumed":true`), 1),
		append(append([]byte(nil), wire...), '\n'),
	} {
		if _, err := decodeInstallationState(state.Revision, corrupted); !errors.Is(err, errInstallationCorrupt) {
			t.Fatal("corrupt bootstrap installation document accepted")
		}
	}
}

func TestBindBootstrapTransitionIsIdempotentAndExclusive(t *testing.T) {
	local, err := GenerateIdentity(bytes.NewReader(bytes.Repeat([]byte{14}, 256)))
	if err != nil {
		t.Fatal(err)
	}
	current := InstallationState{Revision: 4, Identity: local}
	binding := BootstrapState{CapabilityID: BootstrapCapabilityID{1}, NodeDeviceID: local.NodeID, SigningKeyDigest: sha256.Sum256(local.Public().SigningPublic)}
	next, changed, err := bindBootstrapInstallationState(current, current.Revision, binding)
	if err != nil || !changed || next.Revision != current.Revision+1 || !reflect.DeepEqual(next.Bootstrap, &binding) {
		t.Fatalf("bind transition: changed=%t err=%v", changed, err)
	}
	replayed, changed, err := bindBootstrapInstallationState(next, next.Revision, binding)
	if err != nil || changed || !reflect.DeepEqual(replayed, next) {
		t.Fatalf("exact bootstrap retry was not idempotent: changed=%t err=%v", changed, err)
	}
	different := binding
	different.CapabilityID[0] = 2
	if _, _, err := bindBootstrapInstallationState(next, next.Revision, different); !errors.Is(err, ErrConflict) {
		t.Fatal("different bootstrap binding did not conflict")
	}
}

func TestInstallationStateCodecRejectsNonCanonicalAndSemanticDocuments(t *testing.T) {
	identity, err := GenerateIdentity(bytes.NewReader(bytes.Repeat([]byte{3}, 256)))
	if err != nil {
		t.Fatal(err)
	}
	state := InstallationState{Revision: 1, Identity: identity}
	wire, err := encodeInstallationState(state)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decodeInstallationState(1, wire); err != nil || got.Identity != identity || got.Active != nil {
		t.Fatalf("decode canonical identity state = %#v, %v", got, err)
	}
	for _, document := range [][]byte{
		append(append([]byte(nil), wire...), '\n'),
		[]byte(`{"kind":"identity_ready","kind":"identity_ready"}`),
		[]byte(`{"kind":"identity_ready"}`),
		[]byte(`{"kind":"unknown","identity":null}`),
	} {
		if _, err := decodeInstallationState(1, document); !errors.Is(err, errInstallationCorrupt) {
			t.Fatalf("decode noncanonical or semantic-invalid document = %v", err)
		}
	}
}

func TestCloneActiveCopiesCleanupCapabilityWire(t *testing.T) {
	active := &ActiveState{CleanupCapabilityWire: []byte{1, 2, 3}}
	copy := cloneActive(active)
	copy.CleanupCapabilityWire[0] = 9
	if active.CleanupCapabilityWire[0] != 1 {
		t.Fatal("cleanup capability aliases the active-state caller")
	}
}

func TestWipeRecoveryInstallationStateClearsEveryActiveWire(t *testing.T) {
	binding := &BootstrapState{CapabilityID: BootstrapCapabilityID{1}, NodeDeviceID: identity.DeviceID{1}, SigningKeyDigest: [32]byte{1}, Consumed: true}
	state := InstallationState{Identity: Identity{NodeID: identity.DeviceID{1}}, Bootstrap: binding, Active: &ActiveState{
		TrustCommitWire: []byte{4}, EvidenceWire: []byte{5}, CleanupCapabilityWire: []byte{6},
	}}
	wires := [][]byte{state.Active.TrustCommitWire, state.Active.EvidenceWire, state.Active.CleanupCapabilityWire}
	wipeRecoveryInstallationState(&state)
	if state.Active != nil || state.Bootstrap != nil || state.Identity != (Identity{}) || *binding != (BootstrapState{}) {
		t.Fatal("state retained recovery material")
	}
	for _, wire := range wires {
		if wire[0] != 0 {
			t.Fatal("active wire was not wiped")
		}
	}
}

func TestErasureRecoveryOwnerLeaseFailsClosedOnContentionAndCancellation(t *testing.T) {
	owner := &ErasureRecoveryOwner{operation: make(chan struct{}, 1)}
	if err := owner.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := owner.acquire(context.Background()); !errors.Is(err, secrets.ErrConflict) {
		t.Fatalf("busy lease = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := owner.acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled lease = %v", err)
	}
	owner.release()
}

func TestInstallationStateCodecRoundTripsTheNodeAccountAndRejectsCorruption(t *testing.T) {
	fixture := newNodeAccountFixture(t, BootstrapPurposeGenesis)
	if err := fixture.activate(fixture.genesisBody(fixture.descriptor.CapabilityID, "Olha's iPhone")); err != nil {
		t.Fatal(err)
	}
	state := fixture.store.state
	wire, err := encodeInstallationState(state)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeInstallationState(state.Revision, wire)
	if err != nil || decoded.Active == nil || !bytes.Equal(decoded.Active.CleanupCapabilityWire, state.Active.CleanupCapabilityWire) {
		t.Fatalf("restart state = %#v, %v", decoded.Active, err)
	}
	for name, corrupted := range map[string][]byte{
		"capability": bytes.Replace(wire, []byte(b64(state.Active.CleanupCapabilityWire)), []byte(b64([]byte("corrupt-capability"))), 1),
		"evidence":   bytes.Replace(wire, []byte(b64(state.Active.EvidenceWire)), []byte(b64([]byte("corrupt-evidence"))), 1),
		"commit":     bytes.Replace(wire, []byte(b64(state.Active.TrustCommitWire)), []byte(b64([]byte("corrupt-commit"))), 1),
	} {
		if _, err := decodeInstallationState(state.Revision, corrupted); !errors.Is(err, errInstallationCorrupt) {
			t.Fatalf("corrupted %s = %v, want corruption", name, err)
		}
	}
}
