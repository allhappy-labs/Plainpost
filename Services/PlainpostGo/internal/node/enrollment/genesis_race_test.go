package enrollment

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// API-5: two geneses with different bodies ran at once. The second found
// the first's seeded head, discarded it and seeded its own while the first
// committed the installation, so the Node went active for one genesis with
// the other's head. Now the second waits for the first, then finds the Node
// active: it is refused and seeds nothing.
func TestConcurrentGenesesActivateOneAndRefuseTheOther(t *testing.T) {
	fixture := newNodeAccountFixture(t, BootstrapPurposeGenesis)
	first, err := DecodeGenesisRequest(fixture.genesisBody(fixture.descriptor.CapabilityID, "First"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := DecodeGenesisRequest(fixture.genesisBody(fixture.descriptor.CapabilityID, "Second"))
	if err != nil {
		t.Fatal(err)
	}
	var seeds atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() {
		firstDone <- fixture.service.ActivateGenesis(context.Background(), fixture.descriptor, fixture.credential, first, func(context.Context, identity.AccountID, GenesisRequest) error {
			seeds.Add(1)
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	go func() {
		secondDone <- fixture.service.ActivateGenesis(context.Background(), fixture.descriptor, fixture.credential, second, func(context.Context, identity.AccountID, GenesisRequest) error {
			seeds.Add(1)
			return nil
		})
	}()
	time.Sleep(100 * time.Millisecond)
	if got := seeds.Load(); got != 1 {
		t.Fatalf("seeds while the first genesis was in flight = %d, want 1", got)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first genesis = %v", err)
	}
	if err := <-secondDone; !errors.Is(err, ErrConflict) {
		t.Fatalf("second genesis = %v, want ErrConflict", err)
	}
	state, _ := fixture.store.Load(context.Background())
	if state.Active == nil || state.Active.ActivationTranscriptDigest != first.Digest || seeds.Load() != 1 {
		t.Fatalf("active = %+v seeds=%d", state.Active, seeds.Load())
	}
}

// A genesis waiting for the installation gives up with its context.
func TestGenesisWaitingForTheInstallationEndsWithItsContext(t *testing.T) {
	fixture := newNodeAccountFixture(t, BootstrapPurposeGenesis)
	unlock, err := lockGenesis(context.Background(), genesisLockKey(fixture.service, fixture.descriptor))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	request, err := DecodeGenesisRequest(fixture.genesisBody(fixture.descriptor.CapabilityID, "Phone"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := fixture.service.ActivateGenesis(ctx, fixture.descriptor, fixture.credential, request, func(context.Context, identity.AccountID, GenesisRequest) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ActivateGenesis = %v, want the context's error", err)
	}
}

// The database lock holds across stores (processes): while one holds it,
// another store of the same installation waits, and gets it once released.
func TestLiveGenesisLockHoldsAcrossProcesses(t *testing.T) {
	pool := liveActivationPool(t)
	open := func() *secrets.PostgresSecretStore {
		store, err := secrets.NewPostgresSecretStore(context.Background(), pool, liveActivationKeySource{keys: liveActivationKeys()}, secrets.StoreOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(store.Close)
		return store
	}
	first, second := open(), open()
	adapter, err := NewPostgresInstallationStateStore(first)
	if err != nil {
		t.Fatal(err)
	}
	release, err := adapter.HoldGenesisLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	waiting, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := second.HoldGenesisLock(waiting); err == nil {
		t.Fatal("a second process took the genesis lock while the first held it")
	}
	release()
	again, err := second.HoldGenesisLock(context.Background())
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	again()
	// A whole genesis still activates under the lock.
	activateLiveGenesis(t, adapter)
}
