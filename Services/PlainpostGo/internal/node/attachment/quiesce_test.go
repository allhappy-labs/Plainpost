package attachment

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestRepositoryQuiesceAccountRefusesNewWorkAndDrainsActive(t *testing.T) {
	account := identity.AccountID{1}
	repository := &Repository{rootAccount: account, maintenanceStarted: true, active: make(map[identity.AccountID]map[uint64]attachmentWork), purging: make(map[identity.AccountID]bool), quiescing: make(map[identity.AccountID]bool)}
	workCtx, finish, err := repository.beginAccountWork(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan func(), 1)
	go func() {
		release, err := repository.QuiesceAccount(context.Background(), account)
		if err != nil {
			t.Errorf("QuiesceAccount: %v", err)
			return
		}
		done <- release
	}()
	select {
	case <-workCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("active work was not canceled")
	}
	if _, _, err := repository.beginAccountWork(context.Background(), account); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("new work err=%v want ErrUnavailable", err)
	}
	select {
	case <-done:
		t.Fatal("lease returned before work finished")
	default:
	}
	finish()
	var release func()
	select {
	case release = <-done:
	case <-time.After(time.Second):
		t.Fatal("lease did not drain")
	}
	release()
	ctx, later, err := repository.beginAccountWork(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	later()
	if ctx.Err() == nil {
		t.Fatal("finished work context remained live")
	}
}

func TestRepositoryQuiesceAccountRequiresStartedRootAndBlocksPurge(t *testing.T) {
	account := identity.AccountID{2}
	repository := &Repository{rootAccount: account, maintenanceStarted: true, active: make(map[identity.AccountID]map[uint64]attachmentWork), purging: make(map[identity.AccountID]bool), quiescing: make(map[identity.AccountID]bool)}
	if _, err := repository.QuiesceAccount(context.Background(), identity.AccountID{3}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("wrong account QuiesceAccount = %v, want ErrUnavailable", err)
	}
	lease, err := repository.QuiesceAccount(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	defer lease()
	if _, err := repository.purgeAccount(context.Background(), account); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("purge during lease = %v, want ErrUnavailable", err)
	}
}

// TestRepositoryPurgeAccountRequiresStartedExactRoot catches erasure becoming
// a generic BlobStore cleanup capability.  Only the repository that has
// installed the exact authenticated account root may start account erasure.
func TestRepositoryPurgeAccountRequiresStartedExactRoot(t *testing.T) {
	account := identity.AccountID{4}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{}, blobs: newMemoryBlobStore(), roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("construct purge-root repository")
	}
	if err := repository.PurgeAccount(context.Background(), account); !errors.Is(err, ErrClosed) {
		t.Fatalf("never-started PurgeAccount = %v, want ErrClosed", err)
	}
	startAttachmentRepositoryForTest(t, repository, account)
	if err := repository.PurgeAccount(context.Background(), identity.AccountID{5}); !errors.Is(err, ErrClosed) {
		t.Fatalf("wrong-account PurgeAccount = %v, want ErrClosed", err)
	}
}

func TestRepositoryQuiesceAccountCancelsMaintenanceWithoutPoisoningReadiness(t *testing.T) {
	ref := testAttachmentRef(t, "8.75")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	ticks := make(chan time.Time, 3)
	observed := make(chan struct{}, 3)
	observationEntered := make(chan struct{})
	allowObservation := make(chan struct{})
	var firstObservation, releaseObservationOnce sync.Once
	releaseObservation := func() { releaseObservationOnce.Do(func() { close(allowObservation) }) }
	store := &periodicReadinessBlobStore{BlobStore: newMemoryBlobStore(), entered: make(chan struct{}, 1)}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{descriptor: descriptor, completeDigest: true}, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
		maintenanceTicks: ticks, maintenanceObserved: func() {
			firstObservation.Do(func() {
				close(observationEntered)
				<-allowObservation
			})
			observed <- struct{}{}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Release the owned observer even if an assertion fails before acknowledgement.
		releaseObservation()
		if err := repository.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal(err)
	}
	store.setBlocking(true)
	ticks <- time.Now()
	select {
	case <-store.entered:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not enter backend probe")
	}
	release, err := repository.QuiesceAccount(context.Background(), ref.account)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// Quiesce drains borrowed backend work before returning its lease.
	store.mu.Lock()
	active := store.active
	store.mu.Unlock()
	if active != 0 {
		t.Fatalf("quiesce returned with %d active backend probes", active)
	}
	if err := repository.Ready(context.Background()); err != nil {
		t.Fatalf("quiesce cancellation poisoned readiness: %v", err)
	}
	// The loop's observation follows refresh completion; hold that later event.
	select {
	case <-observationEntered:
	case <-time.After(time.Second):
		t.Fatal("maintenance observation did not reach the held callback")
	}
	releaseObservation()
	select {
	case <-observed:
	case <-time.After(time.Second):
		t.Fatal("canceled maintenance pass was not observed")
	}
	calls := store.callCount()
	ticks <- time.Now()
	select {
	case <-observed:
	case <-time.After(time.Second):
		t.Fatal("maintenance tick was not observed")
	}
	if got := store.callCount(); got != calls {
		t.Fatalf("maintenance started backend work under lease: calls=%d want %d", got, calls)
	}
	release()
	store.setBlocking(false)
	ticks <- time.Now()
	select {
	case <-observed:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not resume after lease release")
	}
	if got := store.callCount(); got != calls+1 {
		t.Fatalf("maintenance calls after release=%d want %d", got, calls+1)
	}
	if err := repository.Close(); err != nil {
		t.Fatal(err)
	}
}
