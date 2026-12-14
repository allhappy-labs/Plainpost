package attachment

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestRepositoryStartMaintenanceInitializesRootAndReconcilesBeforeReady(t *testing.T) {
	ref := testAttachmentRef(t, "8.10")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	roots := &countingAttachmentRootProvider{root: fixedRootKey()}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{descriptor: descriptor, completeDigest: true}, blobs: newMemoryBlobStore(), roots: roots,
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	if err := repository.Ready(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Ready() before initial reconciliation = %v, want unavailable", err)
	}
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatalf("StartMaintenance() = %v", err)
	}
	if err := repository.Ready(context.Background()); err != nil {
		t.Fatalf("Ready() after initial reconciliation = %v", err)
	}
	if roots.calls != 1 {
		t.Fatalf("root initialization calls = %d, want one", roots.calls)
	}
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydration depended on a post-start root read")
	}
	reader, err := repository.Open(context.Background(), ref)
	if err != nil {
		t.Fatal("open depended on a post-start root read")
	}
	if err := reader.Close(); err != nil {
		t.Fatal("close hydrated reader")
	}
	if roots.calls != 1 {
		t.Fatalf("post-start root reads = %d, want one startup read total", roots.calls)
	}
	if err := repository.Close(); err != nil {
		t.Fatal("close repository after root ownership test")
	}
	if repository.keys != (attachmentSubkeys{}) || repository.keysReady || !repository.rootAccount.IsZero() {
		t.Fatal("repository close retained attachment root or derived subkeys")
	}
}

// TestRepositoryMaintenanceProbesBackendOutsideReady proves a failed bounded
// backend capability check latches lifecycle readiness false, while the next
// successful periodic pass recovers it. The injected tick channel avoids a
// wall-clock wait and makes Ready itself a pure cached-state check.
func TestRepositoryMaintenanceProbesBackendOutsideReady(t *testing.T) {
	ref := testAttachmentRef(t, "8.73")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	ticks := make(chan time.Time, 3)
	observed := make(chan struct{}, 3)
	store := &periodicReadinessBlobStore{BlobStore: newMemoryBlobStore()}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{descriptor: descriptor, completeDigest: true}, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
		maintenanceTicks: ticks, maintenanceObserved: func() { observed <- struct{}{} },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("initial backend probe failed")
	}
	if calls := store.callCount(); calls != 1 {
		t.Fatalf("initial backend probes = %d, want one", calls)
	}
	store.setError(ErrUnavailable)
	ticks <- time.Now()
	<-observed
	if err := repository.Ready(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Ready() after periodic probe failure = %v, want unavailable", err)
	}
	store.setError(nil)
	ticks <- time.Now()
	<-observed
	if err := repository.Ready(context.Background()); err != nil {
		t.Fatalf("Ready() did not recover after successful periodic probe = %v", err)
	}
	if calls := store.callCount(); calls != 3 {
		t.Fatalf("backend probes = %d, want initial plus two periodic", calls)
	}
	if err := repository.Close(); err != nil {
		t.Fatal("Close() failed")
	}
	if err := repository.Close(); err != nil {
		t.Fatal("repeated Close() failed")
	}
	// The now-stopped loop cannot consume a later injected tick.
	ticks <- time.Now()
	if calls := store.callCount(); calls != 3 {
		t.Fatalf("closed repository accepted another maintenance probe: %d", calls)
	}
}

// TestRepositoryPostPublicationCancellationWakesMaintenance proves that a
// caller canceled at the exact post-publication object check does not wait
// for the five-minute fallback before its durable publishing evidence is
// reconciled. The maintenance goroutine remains the only reconciliation
// executor; the hydrate path only requests its bounded wake-up.
func TestRepositoryPostPublicationCancellationWakesMaintenance(t *testing.T) {
	ref := testAttachmentRef(t, "8.731")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := &postPublicationCheckFailureBlobStore{
		BlobStore: newMemoryBlobStore(), entered: make(chan struct{}), release: make(chan struct{}), fail: true,
	}
	observed := make(chan struct{}, 1)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &lockedPartSource{payload: []byte("post-publication wake"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, maintenanceObserved: func() {
			select {
			case observed <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	defer repository.Close()
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("initial maintenance failed")
	}
	hydrateDone := make(chan error, 1)
	go func() {
		_, hydrateErr := repository.Hydrate(context.Background(), ref)
		hydrateDone <- hydrateErr
	}()
	select {
	case <-store.entered:
	case <-time.After(time.Second):
		t.Fatal("hydrate did not reach the exact post-publication check")
	}
	store.mu.Lock()
	store.fail = false
	store.mu.Unlock()
	close(store.release)
	select {
	case hydrateErr := <-hydrateDone:
		if !errors.Is(hydrateErr, context.Canceled) {
			t.Fatalf("post-publication check cancellation = %v, want context canceled", hydrateErr)
		}
	case <-time.After(time.Second):
		t.Fatal("hydrate remained blocked at the post-publication check")
	}
	freshContext, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	info, hydrateErr := repository.Hydrate(freshContext, ref)
	if hydrateErr != nil || info.State() != AttachmentAvailable {
		t.Fatalf("fresh hydrate after post-publication cancellation = state %v, err %v", info.State(), hydrateErr)
	}
	select {
	case <-observed:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not observe the automatic reconciliation wake")
	}
}

func TestRepositoryMaintenanceWakeCoalescesBeforeLoop(t *testing.T) {
	ref := testAttachmentRef(t, "8.732")
	store := &periodicReadinessBlobStore{BlobStore: newMemoryBlobStore()}
	observed := make(chan struct{}, 1)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{descriptor: testPartDescriptor(ref), completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, maintenanceObserved: func() { observed <- struct{}{} },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	repository.requestMaintenanceWake()
	repository.requestMaintenanceWake()
	if got := len(repository.maintenanceWake); got != 1 {
		t.Fatalf("pre-loop maintenance wake slots = %d, want one coalesced signal", got)
	}
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("initial maintenance failed")
	}
	defer repository.Close()
	select {
	case <-observed:
	case <-time.After(time.Second):
		t.Fatal("pre-loop maintenance wake was lost")
	}
	if calls := store.callCount(); calls != 2 {
		t.Fatalf("maintenance probes after pre-loop wake = %d, want startup plus wake", calls)
	}
}

func TestRepositoryMaintenanceWakeInitializesDirectLiteral(t *testing.T) {
	repository := &Repository{}
	repository.requestMaintenanceWake()
	repository.requestMaintenanceWake()
	if got := len(repository.maintenanceWake); got != 1 {
		t.Fatalf("direct-literal maintenance wake slots = %d, want one coalesced signal", got)
	}
	if err := repository.Close(); err != nil {
		t.Fatal("Close() failed")
	}
	repository.requestMaintenanceWake()
	if got := len(repository.maintenanceWake); got != 1 {
		t.Fatalf("closed direct literal changed wake slots = %d, want one retained signal", got)
	}
}

func TestRepositoryMaintenanceWakeCoalescesDuringRunAndIsCloseSafe(t *testing.T) {
	ref := testAttachmentRef(t, "8.733")
	store := &periodicReadinessBlobStore{BlobStore: newMemoryBlobStore(), entered: make(chan struct{}, 1)}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{descriptor: testPartDescriptor(ref), completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("initial maintenance failed")
	}
	store.setBlocking(true)
	repository.requestMaintenanceWake()
	select {
	case <-store.entered:
	case <-time.After(time.Second):
		t.Fatal("maintenance wake did not begin a refresh")
	}
	repository.requestMaintenanceWake()
	repository.requestMaintenanceWake()
	if got := len(repository.maintenanceWake); got != 1 {
		t.Fatalf("in-run maintenance wake slots = %d, want one coalesced signal", got)
	}
	repository.mu.Lock()
	generationBeforeClose := repository.maintenanceWakeGen
	repository.mu.Unlock()
	if err := repository.Close(); err != nil {
		t.Fatal("Close() failed while maintenance wake was pending")
	}
	repository.requestMaintenanceWake()
	repository.mu.Lock()
	generationAfterClose := repository.maintenanceWakeGen
	repository.mu.Unlock()
	if generationAfterClose != generationBeforeClose {
		t.Fatalf("closed repository accepted a maintenance wake: before %d after %d", generationBeforeClose, generationAfterClose)
	}
	if got := store.maxConcurrent(); got != 1 {
		t.Fatalf("concurrent maintenance Ready calls = %d, want one owner", got)
	}
}

func TestRepositoryMaintenanceWakeDuringRunSchedulesNextPass(t *testing.T) {
	ref := testAttachmentRef(t, "8.7331")
	store := &periodicReadinessBlobStore{
		BlobStore: newMemoryBlobStore(), entered: make(chan struct{}, 1), release: make(chan struct{}),
	}
	observed := make(chan struct{}, 2)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{descriptor: testPartDescriptor(ref), completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, maintenanceObserved: func() { observed <- struct{}{} },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	defer repository.Close()
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("initial maintenance failed")
	}
	store.setBlocking(true)
	repository.requestMaintenanceWake()
	select {
	case <-store.entered:
	case <-time.After(time.Second):
		t.Fatal("maintenance wake did not begin a refresh")
	}
	repository.requestMaintenanceWake()
	repository.requestMaintenanceWake()
	close(store.release)
	for pass := 0; pass < 2; pass++ {
		select {
		case <-observed:
		case <-time.After(time.Second):
			t.Fatalf("maintenance wake pass %d did not complete", pass+1)
		}
	}
	if got := len(repository.maintenanceWake); got != 0 {
		t.Fatalf("maintenance wake remained queued after serialized passes: %d", got)
	}
	if got := store.maxConcurrent(); got != 1 {
		t.Fatalf("concurrent maintenance Ready calls = %d, want one owner", got)
	}
}

func TestRepositoryMaintenanceWakeConsumedDuringQuiesceReplaysAfterRelease(t *testing.T) {
	ref := testAttachmentRef(t, "8.734")
	store := &periodicReadinessBlobStore{BlobStore: newMemoryBlobStore()}
	observed := make(chan struct{}, 2)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{descriptor: testPartDescriptor(ref), completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, maintenanceObserved: func() { observed <- struct{}{} },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	defer repository.Close()
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("initial maintenance failed")
	}
	releaseQuiesce, err := repository.QuiesceAccount(context.Background(), ref.account)
	if err != nil {
		t.Fatal("quiesce failed")
	}
	repository.requestMaintenanceWake()
	select {
	case <-observed:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not consume wake while account was quiesced")
	}
	if calls := store.callCount(); calls != 1 {
		t.Fatalf("fenced maintenance backend probes = %d, want startup-only probe", calls)
	}
	releaseQuiesce()
	select {
	case <-observed:
	case <-time.After(time.Second):
		t.Fatal("quiesced maintenance wake was not replayed after release")
	}
	if calls := store.callCount(); calls != 2 {
		t.Fatalf("maintenance backend probes after quiesce release = %d, want exactly one replay", calls)
	}
}

func TestRepositoryQuiesceTimeoutDoesNotReplayWakeBeforeExplicitRequest(t *testing.T) {
	ref := testAttachmentRef(t, "8.735")
	store := &periodicReadinessBlobStore{BlobStore: newMemoryBlobStore(), entered: make(chan struct{}, 1)}
	observed := make(chan struct{}, 2)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{descriptor: testPartDescriptor(ref), completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, maintenanceObserved: func() { observed <- struct{}{} },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	defer repository.Close()
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("initial maintenance failed")
	}
	store.setBlocking(true)
	repository.requestMaintenanceWake()
	select {
	case <-store.entered:
	case <-time.After(time.Second):
		t.Fatal("maintenance wake did not begin a refresh")
	}
	_, finishWork, err := repository.beginAccountWork(context.Background(), ref.account)
	if err != nil {
		t.Fatal("begin held attachment work")
	}
	quiesceContext, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if release, quiesceErr := repository.QuiesceAccount(quiesceContext, ref.account); quiesceErr == nil || release != nil || !errors.Is(quiesceErr, context.DeadlineExceeded) {
		t.Fatalf("timed-out quiesce = release %v, err %v; want no release and deadline", release != nil, quiesceErr)
	}
	select {
	case <-observed:
	case <-time.After(time.Second):
		t.Fatal("canceled maintenance refresh did not finish")
	}
	if calls := store.callCount(); calls != 2 {
		t.Fatalf("backend probes after timed-out quiesce = %d, want startup plus canceled wake", calls)
	}
	if got := store.maxConcurrent(); got != 1 {
		t.Fatalf("concurrent backend probes after timed-out quiesce = %d, want one owner", got)
	}
	if got := len(repository.maintenanceWake); got != 0 {
		t.Fatalf("timed-out quiesce replayed a pending wake: %d", got)
	}
	select {
	case <-observed:
		t.Fatal("maintenance probed again before held work was finished")
	case <-time.After(25 * time.Millisecond):
	}
	finishWork()
	store.setBlocking(false)
	repository.requestMaintenanceWake()
	select {
	case <-observed:
	case <-time.After(time.Second):
		t.Fatal("explicit wake after held work finished did not refresh maintenance")
	}
	if calls := store.callCount(); calls != 3 {
		t.Fatalf("backend probes after explicit post-timeout wake = %d, want exactly one additional probe", calls)
	}
	if got := store.maxConcurrent(); got != 1 {
		t.Fatalf("concurrent backend probes after explicit wake = %d, want one owner", got)
	}
}

// TestRepositoryCloseCancelsAndWaitsForMaintenanceProbe ensures backend
// teardown cannot race an in-flight periodic probe.
func TestRepositoryCloseCancelsAndWaitsForMaintenanceProbe(t *testing.T) {
	ref := testAttachmentRef(t, "8.74")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	ticks := make(chan time.Time, 1)
	store := &periodicReadinessBlobStore{BlobStore: newMemoryBlobStore(), entered: make(chan struct{}, 1)}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{descriptor: descriptor, completeDigest: true}, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, maintenanceTicks: ticks,
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("initial backend probe failed")
	}
	store.setBlocking(true)
	ticks <- time.Now()
	select {
	case <-store.entered:
	case <-time.After(time.Second):
		t.Fatal("periodic backend probe did not begin")
	}
	closed := make(chan error, 1)
	go func() { closed <- repository.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close() = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close() returned before or hung behind periodic probe cancellation")
	}
}

type periodicReadinessBlobStore struct {
	BlobStore

	mu      sync.Mutex
	err     error
	calls   uint64
	block   bool
	entered chan struct{}
	release chan struct{}
	active  uint64
	max     uint64
}

type postPublicationCheckFailureBlobStore struct {
	BlobStore
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	fail    bool
}

func (store *postPublicationCheckFailureBlobStore) Check(ctx context.Context, object StoredObject) (ObjectInfo, error) {
	store.mu.Lock()
	fail := store.fail
	store.mu.Unlock()
	if fail {
		select {
		case <-store.entered:
		default:
			close(store.entered)
		}
		<-store.release
		return ObjectInfo{}, context.Canceled
	}
	return store.BlobStore.Check(ctx, object)
}

func (store *periodicReadinessBlobStore) Ready(ctx context.Context) error {
	store.mu.Lock()
	store.calls++
	store.active++
	if store.active > store.max {
		store.max = store.active
	}
	err, block, entered, release := store.err, store.block, store.entered, store.release
	store.mu.Unlock()
	defer func() {
		store.mu.Lock()
		store.active--
		store.mu.Unlock()
	}()
	if block {
		if entered != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		if release == nil {
			<-ctx.Done()
			return ctx.Err()
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (store *periodicReadinessBlobStore) setError(err error) {
	store.mu.Lock()
	store.err = err
	store.mu.Unlock()
}

func (store *periodicReadinessBlobStore) setBlocking(value bool) {
	store.mu.Lock()
	store.block = value
	store.mu.Unlock()
}

func (store *periodicReadinessBlobStore) callCount() uint64 {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.calls
}

func (store *periodicReadinessBlobStore) maxConcurrent() uint64 {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.max
}

// TestRepositoryStartMaintenanceRefusesConfiguredQuotaBelowUsage keeps a
// lowered deployment quota from evicting stored attachments. Startup adopts a
// changed limit that still covers the stored bytes, but one below them fails
// closed with its own category and never claims provider bytes.
func TestRepositoryStartMaintenanceRefusesConfiguredQuotaBelowUsage(t *testing.T) {
	ref := testAttachmentRef(t, "8.11")
	ledger := newMemoryAttachmentLedger(100 << 20)
	ledger.quotaRow = true
	ledger.storedQuotaLimit = 150 << 20
	ledger.used = 120 << 20
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	source := &testPartSource{payload: []byte("must not fetch"), descriptor: descriptor, completeDigest: true}
	roots := &countingAttachmentRootProvider{root: fixedRootKey()}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: newMemoryBlobStore(), roots: roots,
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	defer repository.Close()

	if err := repository.StartMaintenance(context.Background(), ref.account); !errors.Is(err, ErrQuotaBelowUsage) {
		t.Fatalf("quota below usage startup = %v, want ErrQuotaBelowUsage", err)
	}
	if err := repository.Ready(context.Background()); !errors.Is(err, ErrQuotaBelowUsage) {
		t.Fatalf("quota below usage readiness = %v, want ErrQuotaBelowUsage", err)
	}
	if roots.calls != 0 {
		t.Fatal("quota below usage reached root initialization before failing closed")
	}
	if _, err := repository.Hydrate(context.Background(), ref); err == nil {
		t.Fatal("quota below usage did not reject a direct hydration claim")
	}
	if source.calls != 0 || ledger.reservedBytes() != 0 {
		t.Fatal("quota below usage reached provider I/O or retained a reservation")
	}
	if ledger.storedQuotaLimit != 150<<20 {
		t.Fatal("refused quota change rewrote the durable limit")
	}
}

type countingAttachmentRootProvider struct {
	root  [32]byte
	calls int
}

func (provider *countingAttachmentRootProvider) rootFor(context.Context, identity.AccountID) (attachmentRoots, error) {
	provider.calls++
	if provider.calls > 1 {
		return attachmentRoots{}, errors.New("post-start root read")
	}
	return testRoots(provider.root), nil
}

// TestReconcilerDeletesDueObjectBeforeQuotaRelease makes the delete ordering
// explicit: the exact ciphertext object must be absent before the durable blob
// row and its unique-byte quota charge disappear.
func TestReconcilerDeletesDueObjectBeforeQuotaRelease(t *testing.T) {
	ref := testAttachmentRef(t, "8.1")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := newMemoryBlobStore()
	now := time.Now().UTC().Truncate(time.Microsecond)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("purge-me"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydration failed")
	}
	job, err := ledger.scheduleProviderConfirmedDeletion(ref, now)
	if err != nil {
		t.Fatal("provider-confirmed deletion was not scheduled")
	}
	if ledger.usedBytes() == 0 {
		t.Fatal("deleting transition released quota before object deletion")
	}
	result, err := repository.reconcile(context.Background())
	if err != nil || result.Deleted != 1 {
		t.Fatal("due deleting object did not reconcile")
	}
	if _, err := store.Check(context.Background(), job.object); !errors.Is(err, ErrNotFound) {
		t.Fatal("reconciler retained the exact due ciphertext object")
	}
	if ledger.usedBytes() != 0 || ledger.hasDeletion(job.blob) {
		t.Fatal("quota/blob record remained after exact absence proof")
	}
}

// TestReconcilerRecordsCleanupRequiredAtHardDeadline prevents a backend outage
// from becoming a false purge claim. The row and its used-byte charge remain
// durable until an exact absence proof eventually succeeds.
func TestReconcilerRecordsCleanupRequiredAtHardDeadline(t *testing.T) {
	ref := testAttachmentRef(t, "8.2")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := newMemoryBlobStore()
	clock := time.Now().UTC().Truncate(time.Microsecond)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("deadline"), descriptor: descriptor, completeDigest: true},
		blobs: &deleteFailingBlobStore{BlobStore: store}, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydration failed")
	}
	job, err := ledger.scheduleProviderConfirmedDeletion(ref, clock)
	if err != nil {
		t.Fatal("provider-confirmed deletion was not scheduled")
	}
	clock = job.hardDeadline.Add(time.Second)
	result, err := repository.reconcile(context.Background())
	if !errors.Is(err, ErrCleanupRequired) || result.CleanupRequired != 1 {
		t.Fatal("missed hard deadline did not become durable cleanup-required evidence")
	}
	if ledger.usedBytes() == 0 || ledger.deletionState(job.blob) != "cleanup_required" {
		t.Fatal("cleanup-required outcome released quota or lost its durable state")
	}
}

// TestReconcilerAuthenticatesLostCommitSuccess proves a caller-visible lost
// Commit response does not turn a successful create-only publication into an
// orphan. The already-durable publishing intent must resume the sealed stage,
// record its exact object, authenticate it, and make the original binding
// available without a second provider fetch.
func TestReconcilerAuthenticatesLostCommitSuccess(t *testing.T) {
	ref := testAttachmentRef(t, "8.25")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	source := &testPartSource{payload: []byte("lost-commit-response-fixture"), descriptor: descriptor, completeDigest: true}
	store := &lostCommitResponseBlobStore{BlobStore: newMemoryBlobStore(), loseNext: true}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTestWithMaintenanceStopped(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("lost commit response = %v, want unavailable", err)
	}
	if source.calls != 1 {
		t.Fatal("lost commit response repeated provider fetch before reconciliation")
	}
	if _, err := repository.reconcile(context.Background()); err != nil {
		t.Fatalf("lost commit reconciliation error %v", err)
	}
	reader, err := repository.Open(context.Background(), ref)
	if err != nil {
		t.Fatalf("reconciled exact object did not become available: %v", err)
	}
	_, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil {
		t.Fatal("reconciled attachment did not complete an authenticated read")
	}
	if source.calls != 1 {
		t.Fatal("reconciliation fetched provider bytes instead of exact committed ciphertext")
	}
}

// TestReconcilerRetriesSealedStageAfterFailedCommit proves an unavailable
// create-only Commit response before object creation remains resumable from
// the sealed ciphertext stage. Reconciliation must not fetch provider bytes a
// second time or abandon the durable publishing evidence early.
func TestReconcilerRetriesSealedStageAfterFailedCommit(t *testing.T) {
	ref := testAttachmentRef(t, "8.26")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	source := &testPartSource{payload: []byte("failed-commit-stage-retry"), descriptor: descriptor, completeDigest: true}
	store := &failedCommitBlobStore{BlobStore: newMemoryBlobStore(), failNext: true}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTestWithMaintenanceStopped(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("failed commit hydration = %v, want unavailable", err)
	}
	if _, err := repository.reconcile(context.Background()); err != nil {
		t.Fatalf("sealed failed commit did not reconcile: %v", err)
	}
	reader, err := repository.Open(context.Background(), ref)
	if err != nil {
		t.Fatalf("reconciled sealed stage did not become available: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal("close reconciled attachment reader")
	}
	if source.calls != 1 {
		t.Fatal("reconciler refetched provider bytes instead of resuming sealed stage")
	}
}

// TestRepositoryNormalStartupRecoversPublishingIntent ensures the restore
// quarantine validator is not applied to an ordinary process restart. A
// durable publishing intent is expected crash-recovery work, not evidence of
// a restored snapshot that must be rejected before reconciliation.
func TestRepositoryNormalStartupRecoversPublishingIntent(t *testing.T) {
	ref := testAttachmentRef(t, "8.261")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	source := &testPartSource{payload: []byte("ordinary-restart-publishing"), descriptor: descriptor, completeDigest: true}
	store := &failedCommitBlobStore{BlobStore: newMemoryBlobStore(), failNext: true}
	beforeRestart, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("construct pre-restart repository")
	}
	startAttachmentRepositoryForTest(t, beforeRestart, ref.account)
	if _, err := beforeRestart.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
		t.Fatal("fixture did not retain a publishing intent")
	}
	if err := beforeRestart.Close(); err != nil {
		t.Fatal("close pre-restart repository")
	}

	restarted, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("construct restarted repository")
	}
	defer restarted.Close()
	if err := restarted.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatalf("ordinary startup rejected recoverable publishing intent: %v", err)
	}
	reader, err := restarted.Open(context.Background(), ref)
	if err != nil {
		t.Fatal("ordinary startup did not reconcile publishing intent")
	}
	if err := reader.Close(); err != nil {
		t.Fatal("close reconciled reader")
	}
	if source.calls != 1 {
		t.Fatal("ordinary startup refetched provider bytes")
	}
}

// TestReconcilerReleasesPublishingClaimOnlyAfterProvenAbsence proves a
// missing stage does not retain quota forever once the exact object check has
// also proved absence. The binding becomes remote, not falsely available or
// indefinitely hydrating, and the reservation is released exactly once.
func TestReconcilerReleasesPublishingClaimOnlyAfterProvenAbsence(t *testing.T) {
	ref := testAttachmentRef(t, "8.27")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := &failedCommitBlobStore{BlobStore: newMemoryBlobStore(), failNext: true}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("missing-stage-proven-absent"), descriptor: descriptor, completeDigest: true}, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTestWithMaintenanceStopped(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
		t.Fatal("fixture did not stop at failed publication")
	}
	var stage ManagedEntry
	if err := store.VisitManaged(context.Background(), func(entry ManagedEntry) error {
		if entry.kind == managedStage {
			stage = entry
		}
		return nil
	}); err != nil || stage == (ManagedEntry{}) {
		t.Fatal("fixture could not locate sealed publishing stage")
	}
	if err := store.Discard(context.Background(), stage); err != nil {
		t.Fatal("fixture could not remove sealed publishing stage")
	}
	if _, err := repository.reconcile(context.Background()); err != nil {
		t.Fatalf("proven-absent publishing recovery failed: %v", err)
	}
	info, _, err := ledger.status(context.Background(), ref)
	if err != nil || info.State() != AttachmentRemote {
		t.Fatalf("proven-absent publishing state = %q, %v; want remote", info.State(), err)
	}
	if ledger.reservedBytes() != 0 {
		t.Fatal("proven-absent publishing recovery retained quota reservation")
	}
}

type lostCommitResponseBlobStore struct {
	BlobStore
	loseNext bool
}

type failedCommitBlobStore struct {
	BlobStore
	failNext bool
}

func (s *failedCommitBlobStore) Begin(ctx context.Context, limit StageLimit) (BlobStage, error) {
	stage, err := s.BlobStore.Begin(ctx, limit)
	if err != nil {
		return nil, err
	}
	return failedCommitStage{BlobStage: stage, store: s}, nil
}

func (s *failedCommitBlobStore) Resume(ctx context.Context, id StageID) (BlobStage, error) {
	stage, err := s.BlobStore.Resume(ctx, id)
	if err != nil {
		return nil, err
	}
	return failedCommitStage{BlobStage: stage, store: s}, nil
}

type failedCommitStage struct {
	BlobStage
	store *failedCommitBlobStore
}

func (s failedCommitStage) Commit(ctx context.Context, key BlobKey) (StoredObject, error) {
	if s.store.failNext {
		s.store.failNext = false
		return StoredObject{}, ErrUnavailable
	}
	return s.BlobStage.Commit(ctx, key)
}

func (s *lostCommitResponseBlobStore) Begin(ctx context.Context, limit StageLimit) (BlobStage, error) {
	stage, err := s.BlobStore.Begin(ctx, limit)
	if err != nil {
		return nil, err
	}
	return lostCommitResponseStage{BlobStage: stage, store: s}, nil
}

func (s *lostCommitResponseBlobStore) Resume(ctx context.Context, id StageID) (BlobStage, error) {
	stage, err := s.BlobStore.Resume(ctx, id)
	if err != nil {
		return nil, err
	}
	return lostCommitResponseStage{BlobStage: stage, store: s}, nil
}

type lostCommitResponseStage struct {
	BlobStage
	store *lostCommitResponseBlobStore
}

func (s lostCommitResponseStage) Commit(ctx context.Context, key BlobKey) (StoredObject, error) {
	object, err := s.BlobStage.Commit(ctx, key)
	if err != nil {
		return StoredObject{}, err
	}
	if s.store.loseNext {
		s.store.loseNext = false
		return StoredObject{}, ErrUnavailable
	}
	return object, nil
}

// TestReconcilerReleasesExpiredClaimAndUnownedCiphertextStage proves a crashed
// pre-publication hydration loses both its quota reservation and its
// ciphertext-only stage after the same 15-minute lease boundary.
func TestReconcilerReleasesExpiredClaimAndUnownedCiphertextStage(t *testing.T) {
	ref := testAttachmentRef(t, "8.3")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := newMemoryBlobStore()
	started := time.Now().UTC().Add(-attachmentClaimLease - time.Second).Truncate(time.Microsecond)
	store.now = func() time.Time { return started }
	claim, err := ledger.claim(context.Background(), ref, started)
	if err != nil {
		t.Fatal("fixture claim failed")
	}
	stage, err := store.Begin(context.Background(), mustStageLimit())
	if err != nil {
		t.Fatal("fixture stage failed")
	}
	if err := ledger.attachStage(ref, claim.token, stage.ID()); err != nil {
		t.Fatal("fixture stage ownership failed")
	}
	now := started.Add(attachmentClaimLease + time.Second)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	result, err := repository.reconcile(context.Background())
	if err != nil || result.ReleasedClaims != 1 || result.DiscardedStages != 1 {
		t.Fatal("expired claim/stage did not converge at the lease boundary")
	}
	if ledger.reservedBytes() != 0 {
		t.Fatal("expired hydration retained its quota reservation")
	}
	if _, err := store.Resume(context.Background(), stage.ID()); !errors.Is(err, ErrNotFound) {
		t.Fatal("unowned expired ciphertext stage was retained")
	}
}

// TestReconcilerMarksMissingAvailableObjectCorrupt proves an absence or exact
// object substitution never remains servable merely because its old binding
// says available. The exact stale receipt and quota charge remain until the
// lifecycle owner performs a separate Delete+Check purge.
func TestReconcilerMarksMissingAvailableObjectCorrupt(t *testing.T) {
	ref := testAttachmentRef(t, "8.4")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := newMemoryBlobStore()
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("lost object"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydration failed")
	}
	opened, err := ledger.open(context.Background(), ref)
	if err != nil {
		t.Fatal("fixture open failed")
	}
	if err := store.Delete(context.Background(), opened.object); err != nil {
		t.Fatal("fixture object removal failed")
	}
	result, err := repository.reconcile(context.Background())
	if !errors.Is(err, ErrCorrupt) || result.Corrupt != 1 {
		t.Fatalf("missing available object reconciliation = %v/%d, want corrupt/1", err, result.Corrupt)
	}
	if _, err := repository.Open(context.Background(), ref); !errors.Is(err, ErrCorrupt) {
		t.Fatal("missing available object remained openable")
	}
	if ledger.usedBytes() == 0 {
		t.Fatal("corrupt missing object released quota before lifecycle purge")
	}
	// A restarted coordinator must not turn durable corruption into a healthy
	// readiness result, nor retry a destructive/read-back operation for a row
	// that is no longer available for verification.
	restartedStore := &countingOpenBlobStore{BlobStore: store}
	restarted, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{descriptor: descriptor, completeDigest: true},
		blobs: restartedStore, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("restart repository construction failed")
	}
	defer restarted.Close()
	if err := restarted.StartMaintenance(context.Background(), ref.account); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("restart maintenance = %v, want corrupt", err)
	}
	if err := restarted.Ready(context.Background()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("restart readiness = %v, want corrupt", err)
	}
	if restartedStore.opens != 0 {
		t.Fatalf("restart reopened durable corrupt object %d times", restartedStore.opens)
	}
}

// TestAccountPurgeDeletesCorruptExactObjectBeforeQuotaRelease proves that a
// corrupt binding is diagnosis evidence, not permission to forget its exact
// backend receipt. Purge must use that receipt for Delete+Check before it
// drops the unique-byte charge.
func TestAccountPurgeDeletesCorruptExactObjectBeforeQuotaRelease(t *testing.T) {
	ref := testAttachmentRef(t, "8.41")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := newMemoryBlobStore()
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("corrupt purge receipt"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydration failed")
	}
	verification, err := ledger.availableForVerification(context.Background(), 1)
	if err != nil || len(verification) != 1 {
		t.Fatal("available verification fixture missing")
	}
	job := verification[0]
	if err := ledger.markCorrupt(context.Background(), job); err != nil {
		t.Fatal("fixture corruption transition failed")
	}
	if ledger.usedBytes() == 0 {
		t.Fatal("corrupt transition released quota before exact purge")
	}
	if _, err := store.Check(context.Background(), job.value.object); err != nil {
		t.Fatal("corrupt transition lost its exact backend receipt")
	}
	result, err := repository.purgeAccount(context.Background(), ref.account)
	if err != nil || result.Deleted != 1 || result.Remaining != 0 {
		t.Fatal("account purge did not delete the corrupt exact receipt")
	}
	if _, err := store.Check(context.Background(), job.value.object); !errors.Is(err, ErrNotFound) {
		t.Fatal("account purge retained corrupt ciphertext after absence proof")
	}
	if ledger.usedBytes() != 0 {
		t.Fatal("account purge retained corrupt quota after exact absence proof")
	}
}

// TestAccountPurgeReconcilesUnattributedManagedEvidence keeps account erasure
// honest when the immutable object namespace contains a managed entry whose
// account cannot be derived from the key. The owned receipt may be purged, but
// an unknown-age global orphan must remain durable cleanup evidence and fence
// readiness rather than letting the account purge claim a clean backend.
func TestAccountPurgeReconcilesUnattributedManagedEvidence(t *testing.T) {
	ref := testAttachmentRef(t, "8.42")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	base := newMemoryBlobStore()
	store := &managedEntriesBlobStore{BlobStore: base}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("purge global evidence"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("maintenance startup failed")
	}
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydration failed")
	}
	unknown := commitManagedCiphertext(t, base, testBlobKey(142))
	store.entries = []ManagedEntry{{kind: managedObject, obj: unknown}}
	result, err := repository.purgeAccount(context.Background(), ref.account)
	if !errors.Is(err, ErrCleanupRequired) || result.Deleted != 1 || result.Remaining == 0 {
		t.Fatal("account purge did not preserve global cleanup evidence")
	}
	if err := repository.Ready(context.Background()); !errors.Is(err, ErrCleanupRequired) {
		t.Fatal("unattributed managed cleanup evidence did not fence readiness")
	}
}

func TestAccountPurgeDoesNotDeleteAnotherAccountManagedObject(t *testing.T) {
	clock := time.Now().UTC().Truncate(time.Microsecond)
	store := newMemoryBlobStore()
	object := commitManagedCiphertext(t, store, testBlobKey(143))
	store.mu.Lock()
	value := store.objects[object.key]
	value.created = clock.Add(-attachmentObjectGrace - time.Second)
	store.objects[object.key] = value
	store.mu.Unlock()
	ledger := &crossAccountManagedLedger{memoryAttachmentLedger: newMemoryAttachmentLedger(100 << 20), retained: object}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{}, blobs: store,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal("construct account-isolation purge repository")
	}
	account := testAttachmentRef(t, "8.423").account
	startAttachmentRepositoryForTest(t, repository, account)
	result, purgeErr := repository.purgeAccount(context.Background(), account)
	if purgeErr != nil || result.DeletedOrphans != 0 {
		t.Fatal("account purge classified another account object as an orphan")
	}
	if _, err := store.Check(context.Background(), object); err != nil {
		t.Fatal("account purge deleted another account managed object")
	}
}

type crossAccountManagedLedger struct {
	*memoryAttachmentLedger
	retained StoredObject
}

func (ledger *crossAccountManagedLedger) managedObjectOwned(ctx context.Context, object StoredObject) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if sameStoredObject(object, ledger.retained) {
		return true, nil
	}
	return ledger.memoryAttachmentLedger.managedObjectOwned(ctx, object)
}

func TestAttachmentProviderDeletePurgesFilesystemWithinPolicy(t *testing.T) {
	ref := testAttachmentRef(t, "8.420")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("construct descriptor-safe filesystem store")
	}
	t.Cleanup(func() { _ = store.Close() })
	clock := time.Now().UTC().Truncate(time.Microsecond)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("filesystem provider purge"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal("construct provider-delete repository")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydrate filesystem provider-delete fixture")
	}
	job, err := ledger.scheduleProviderConfirmedDeletion(ref, clock)
	if err != nil {
		t.Fatal("schedule provider-confirmed deletion")
	}
	path := filesystemTestObjectPath(root, job.object.key)
	if _, err := os.Stat(path); err != nil {
		t.Fatal("hydrated ciphertext object is absent before provider deletion")
	}
	result, err := repository.reconcile(context.Background())
	if err != nil || result.Deleted != 1 {
		t.Fatal("provider deletion did not complete exact filesystem purge")
	}
	if _, err := store.Check(context.Background(), job.object); !errors.Is(err, ErrNotFound) {
		t.Fatal("descriptor-safe store retained exact provider-deleted object")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("provider deletion left the filesystem ciphertext path present")
	}
	if ledger.usedBytes() != 0 || ledger.hasDeletion(job.blob) {
		t.Fatal("provider deletion retained quota or durable deletion work after exact absence")
	}
}

func TestAccountPurgeExhaustsManagedPagesAfterRestart(t *testing.T) {
	clock := time.Now().UTC().Truncate(time.Microsecond)
	entries := make([]ManagedEntry, 0, attachmentReconcileBatch*2+1)
	for index := uint64(0); index < attachmentReconcileBatch*2+1; index++ {
		value := index + 1
		var id StageID
		var receipt [16]byte
		id.bytes[0] = byte(value)
		id.bytes[1] = byte(value >> 8)
		receipt[0] = byte(value)
		receipt[1] = byte(value >> 8)
		entries = append(entries, ManagedEntry{kind: managedStage, id: id, receipt: receipt, createdAt: clock.Add(-attachmentStageGrace - time.Second)})
	}
	ledger := newMemoryAttachmentLedger(100 << 20)
	store := &managedEntriesBlobStore{BlobStore: newMemoryBlobStore(), entries: entries}
	deps := repositoryDependencies{ledger: ledger, source: &testPartSource{}, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return clock }}
	beforeRestart, err := newAttachmentRepository(deps)
	if err != nil {
		t.Fatal("construct pre-restart repository")
	}
	if _, err := beforeRestart.reconcile(context.Background()); err != nil {
		t.Fatal("seed durable managed cursor")
	}
	if err := beforeRestart.Close(); err != nil {
		t.Fatal("close pre-restart repository")
	}
	restarted, err := newAttachmentRepository(deps)
	if err != nil {
		t.Fatal("construct restarted repository")
	}
	account := testAttachmentRef(t, "8.421").account
	startAttachmentRepositoryForTest(t, restarted, account)
	result, err := restarted.purgeAccount(context.Background(), account)
	if err != nil {
		t.Fatalf("purge after restart = %v", err)
	}
	if len(store.entries) != 0 || len(store.discarded) != int(attachmentReconcileBatch*2+1) || result.DiscardedStages != 1 {
		t.Fatalf("restart lifecycle did not exhaust managed pages: entries=%d total-discarded=%d purge-discarded=%d", len(store.entries), len(store.discarded), result.DiscardedStages)
	}
}

func TestAccountPurgeReturnsCleanupRequiredAfterExhaustingGracePages(t *testing.T) {
	clock := time.Now().UTC().Truncate(time.Microsecond)
	entries := make([]ManagedEntry, 0, attachmentReconcileBatch+1)
	for index := uint64(0); index < attachmentReconcileBatch+1; index++ {
		value := index + 1
		var id StageID
		var receipt [16]byte
		id.bytes[0] = byte(value)
		id.bytes[1] = byte(value >> 8)
		receipt[0] = byte(value)
		receipt[1] = byte(value >> 8)
		entries = append(entries, ManagedEntry{kind: managedStage, id: id, receipt: receipt, createdAt: clock})
	}
	store := &managedEntriesBlobStore{BlobStore: newMemoryBlobStore(), entries: entries}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{}, blobs: store,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal("construct purge repository")
	}
	account := testAttachmentRef(t, "8.422").account
	startAttachmentRepositoryForTest(t, repository, account)
	result, err := repository.purgeAccount(context.Background(), account)
	if !errors.Is(err, ErrCleanupRequired) || result.Remaining == 0 {
		t.Fatalf("fresh managed evidence purge = %v/%d, want cleanup-required", err, result.Remaining)
	}
	// Startup consumes one bounded readiness page before erasure begins. The
	// purge must retain the fresh final page as a durable cleanup obligation
	// rather than treating the startup cursor as absence proof.
	if store.visited != attachmentReconcileBatch*2+1 || len(store.entries) != int(attachmentReconcileBatch+1) {
		t.Fatalf("purge did not exhaust and retain grace pages: visited=%d entries=%d", store.visited, len(store.entries))
	}
	if err := repository.Ready(context.Background()); !errors.Is(err, ErrCleanupRequired) {
		t.Fatal("fresh managed evidence did not fence readiness")
	}
}

// TestAccountPurgeFencesNewWorkAndDeletesBoundedOwnedObjects validates the
// private lifecycle primitive that Task 9 will orchestrate: it exposes only
// aggregate counts, deletes the exact ciphertext object, and leaves the
// account unavailable for future Hydrate/Open calls.
func TestAccountPurgeFencesNewWorkAndDeletesBoundedOwnedObjects(t *testing.T) {
	ref := testAttachmentRef(t, "8.5")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := newMemoryBlobStore()
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("purge account"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydration failed")
	}
	result, err := repository.purgeAccount(context.Background(), ref.account)
	if err != nil || result.Deleted != 1 || result.CleanupRequired != 0 || result.Remaining != 0 {
		t.Fatal("account purge did not complete its one bounded owned object")
	}
	if ledger.usedBytes() != 0 {
		t.Fatal("account purge retained unique-byte quota after absence proof")
	}
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrClosed) {
		t.Fatal("account purge allowed new hydration work")
	}
	if _, err := repository.Open(context.Background(), ref); !errors.Is(err, ErrClosed) {
		t.Fatal("account purge allowed a new attachment read")
	}
}

// TestAttachmentAccountPurgeStopsReadsAndEnumeratesAllManagedData owns the
// brief's lifecycle lane. The constituent tests retain focused diagnostics;
// this exact name prevents the live harness regex from becoming vacuous.
func TestAttachmentAccountPurgeStopsReadsAndEnumeratesAllManagedData(t *testing.T) {
	t.Run("active reader", TestAccountPurgeCancelsActiveReader)
	t.Run("active hydration", TestAccountPurgeCancelsAndWaitsForActiveHydration)
	t.Run("owned object", TestAccountPurgeFencesNewWorkAndDeletesBoundedOwnedObjects)
	t.Run("managed pages", TestAccountPurgeExhaustsManagedPagesAfterRestart)
}

// TestAccountPurgeCancelsActiveReader makes the lifecycle fence observable to
// an already-open stream. Backends may not interrupt a kernel read mid-call,
// but every subsequent reader boundary sees the repository cancellation.
func TestAccountPurgeCancelsActiveReader(t *testing.T) {
	ref := testAttachmentRef(t, "8.6")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := newMemoryBlobStore()
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("reader cancellation"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydration failed")
	}
	reader, err := repository.Open(context.Background(), ref)
	if err != nil {
		t.Fatal("open failed")
	}
	purgeDone := make(chan error, 1)
	go func() {
		_, purgeErr := repository.purgeAccount(context.Background(), ref.account)
		purgeDone <- purgeErr
	}()
	waitForAttachmentPurge(t, repository, ref.account)
	select {
	case <-purgeDone:
		t.Fatal("account purge completed before its active reader drained")
	default:
	}
	buffer := make([]byte, 1)
	if _, err := reader.Read(buffer); !errors.Is(err, context.Canceled) {
		t.Fatal("account purge did not cancel the active attachment reader")
	}
	if err := reader.Close(); err != nil {
		t.Fatal("close canceled attachment reader")
	}
	select {
	case purgeErr := <-purgeDone:
		if purgeErr != nil {
			t.Fatal("account purge failed after the active reader drained")
		}
	case <-time.After(time.Second):
		t.Fatal("account purge did not complete after its active reader drained")
	}
}

// TestAccountPurgeCancelsAndWaitsForActiveHydration covers the other half of
// the work registry: an in-flight provider fetch is not a returned reader,
// but it still owns claim/stage dependencies that purge may not race.
func TestAccountPurgeCancelsAndWaitsForActiveHydration(t *testing.T) {
	ref := testAttachmentRef(t, "8.6011")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	source := &blockingLifecyclePartSource{entered: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: newMemoryBlobStore(), roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	hydrateDone := make(chan error, 1)
	go func() {
		_, hydrateErr := repository.Hydrate(context.Background(), ref)
		hydrateDone <- hydrateErr
	}()
	select {
	case <-source.entered:
	case <-time.After(time.Second):
		t.Fatal("hydration did not reach provider fetch")
	}
	purgeDone := make(chan error, 1)
	go func() {
		_, purgeErr := repository.purgeAccount(context.Background(), ref.account)
		purgeDone <- purgeErr
	}()
	waitForAttachmentPurge(t, repository, ref.account)
	select {
	case <-source.canceled:
	case <-time.After(time.Second):
		t.Fatal("account purge did not cancel active hydration")
	}
	select {
	case <-purgeDone:
		t.Fatal("account purge completed before active hydration drained")
	default:
	}
	close(source.release)
	select {
	case hydrateErr := <-hydrateDone:
		if !errors.Is(hydrateErr, context.Canceled) {
			t.Fatal("active hydration did not return its cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("active hydration did not observe account purge cancellation")
	}
	select {
	case purgeErr := <-purgeDone:
		if purgeErr != nil {
			t.Fatal("account purge failed after active hydration drain")
		}
	case <-time.After(time.Second):
		t.Fatal("account purge did not complete after active hydration drain")
	}
}

// TestRepositoryCloseCancelsAndWaitsForActiveReader keeps the concrete
// repository from releasing its surrounding backend while an attachment
// reader still owns a live descriptor/context. The caller first sees
// cancellation, then closes the reader, and only then may Close return.
func TestRepositoryCloseCancelsAndWaitsForActiveReader(t *testing.T) {
	ref := testAttachmentRef(t, "8.60")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("repository close drain"), descriptor: descriptor, completeDigest: true},
		blobs: newMemoryBlobStore(), roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydration failed")
	}
	reader, err := repository.Open(context.Background(), ref)
	if err != nil {
		t.Fatal("open failed")
	}
	t.Cleanup(func() {
		if err := reader.Close(); err != nil {
			t.Errorf("cleanup canceled attachment reader: %v", err)
		}
	})
	trackedReader, ok := reader.(*trackedAttachmentReader)
	if !ok {
		t.Fatal("open did not return a tracked attachment reader")
	}
	internalReader, ok := trackedReader.AttachmentReader.(*ppabReader)
	if !ok {
		t.Fatal("tracked attachment reader did not retain its internal reader")
	}
	closeDone := make(chan error, 2)
	go func() { closeDone <- repository.Close() }()
	go func() { closeDone <- repository.Close() }()
	select {
	case <-internalReader.ctx.Done():
		if !errors.Is(internalReader.ctx.Err(), context.Canceled) {
			t.Fatal("repository Close did not cancel the active reader context")
		}
	case <-time.After(time.Second):
		t.Fatal("repository Close did not cancel the active reader context")
	}
	select {
	case <-closeDone:
		t.Fatal("repository Close returned before its active reader drained")
	default:
	}
	if _, err := reader.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Fatal("repository Close did not cancel the active attachment reader")
	}
	if err := reader.Close(); err != nil {
		t.Fatal("close canceled attachment reader")
	}
	for range 2 {
		select {
		case closeErr := <-closeDone:
			if closeErr != nil {
				t.Fatal("repository Close failed after active reader drain")
			}
		case <-time.After(time.Second):
			t.Fatal("repository Close did not wait for active reader drain")
		}
	}
	if err := repository.Close(); err != nil {
		t.Fatal("repeated repository Close was not idempotent")
	}
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrClosed) {
		t.Fatal("repository Close admitted new hydration work")
	}
	if _, err := repository.Open(context.Background(), ref); !errors.Is(err, ErrClosed) {
		t.Fatal("repository Close admitted a new attachment reader")
	}
}

// TestAccountPurgeDrainContextKeepsReadinessFalse proves a caller may bound
// its lifecycle wait. The fence remains in place and the coordinator stays
// unready until a later lifecycle pass can finish the drain.
func TestAccountPurgeDrainContextKeepsReadinessFalse(t *testing.T) {
	ref := testAttachmentRef(t, "8.601")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("purge drain deadline"), descriptor: descriptor, completeDigest: true},
		blobs: newMemoryBlobStore(), roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("maintenance startup failed")
	}
	reader, err := func() (AttachmentReader, error) {
		if _, hydrateErr := repository.Hydrate(context.Background(), ref); hydrateErr != nil {
			return nil, hydrateErr
		}
		return repository.Open(context.Background(), ref)
	}()
	if err != nil {
		t.Fatal("open failed")
	}
	purgeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if _, err := repository.purgeAccount(purgeCtx, ref.account); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("purge drain did not return its caller deadline")
	}
	if err := repository.Ready(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("timed-out purge drain did not fence readiness")
	}
	if err := reader.Close(); err != nil {
		t.Fatal("close canceled attachment reader")
	}
}

func waitForAttachmentPurge(t *testing.T, repository *Repository, account identity.AccountID) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		repository.mu.Lock()
		purging := repository.purging[account]
		repository.mu.Unlock()
		if purging {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("account purge did not establish its lifecycle fence")
}

type blockingLifecyclePartSource struct {
	entered  chan struct{}
	canceled chan struct{}
	release  chan struct{}
}

func (s *blockingLifecyclePartSource) FetchPart(ctx context.Context, _ identity.LogicalMailboxID, _ provider.PartRequest) (provider.FetchedPart, error) {
	close(s.entered)
	<-ctx.Done()
	close(s.canceled)
	<-s.release
	return nil, ctx.Err()
}

// TestAccountPurgeDiscardsAccountOwnedUnpublishedStage proves the lifecycle
// fence does not leave sealed or writing ciphertext stages behind merely
// because they never reached durable publication. The purge is allowed to
// discard this exact account-owned stage immediately; global reconciliation
// still applies its 15-minute grace to unowned stages it cannot attribute.
func TestAccountPurgeDiscardsAccountOwnedUnpublishedStage(t *testing.T) {
	ref := testAttachmentRef(t, "8.61")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := newMemoryBlobStore()
	claim, err := ledger.claim(context.Background(), ref, time.Now().UTC())
	if err != nil {
		t.Fatal("fixture claim failed")
	}
	stage, err := store.Begin(context.Background(), mustStageLimit())
	if err != nil {
		t.Fatal("fixture stage begin failed")
	}
	if err := ledger.attachStage(ref, claim.token, stage.ID()); err != nil {
		t.Fatal("fixture stage ownership failed")
	}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{descriptor: descriptor, completeDigest: true}, blobs: store,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	result, err := repository.purgeAccount(context.Background(), ref.account)
	if err != nil || result.DiscardedStages != 1 || result.Remaining != 0 {
		t.Fatal("account purge did not discard its exact unpublished ciphertext stage")
	}
	if _, err := store.Resume(context.Background(), stage.ID()); !errors.Is(err, ErrNotFound) {
		t.Fatal("account purge retained its unpublished ciphertext stage")
	}
}

// TestAccountPurgeDeletesCommittedPublishingObject proves an account erasure
// does not leave the lost-acknowledgement publication window outside its
// physical purge. The publishing intent identifies the exact committed object
// even though normal hydration never received the commit response.
func TestAccountPurgeDeletesCommittedPublishingObject(t *testing.T) {
	ref := testAttachmentRef(t, "8.62")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := &lostCommitResponseBlobStore{BlobStore: newMemoryBlobStore(), loseNext: true}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("purge publishing committed"), descriptor: descriptor, completeDigest: true}, blobs: store,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTestWithMaintenanceStopped(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
		t.Fatal("fixture did not stop after committed publishing lost response")
	}
	result, err := repository.purgeAccount(context.Background(), ref.account)
	if err != nil || result.Deleted != 1 || result.Remaining != 0 {
		t.Fatal("account purge did not delete the committed receipt")
	}
	if ledger.usedBytes() != 0 || ledger.reservedBytes() != 0 {
		t.Fatal("account purge retained publishing quota after exact object deletion")
	}
}

// TestAccountPurgeAbandonsMissingPublishingStage proves a publishing intent
// with no object and a discarded sealed stage releases its reservation rather
// than remaining forever outside normal due-delete jobs.
func TestAccountPurgeAbandonsMissingPublishingStage(t *testing.T) {
	ref := testAttachmentRef(t, "8.63")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := &failedCommitBlobStore{BlobStore: newMemoryBlobStore(), failNext: true}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("purge publishing absent"), descriptor: descriptor, completeDigest: true}, blobs: store,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTestWithMaintenanceStopped(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
		t.Fatal("fixture did not stop before publishing object creation")
	}
	result, err := repository.purgeAccount(context.Background(), ref.account)
	if err != nil || result.DiscardedStages != 1 || result.Remaining != 0 {
		t.Fatal("account purge did not abandon the missing receipt")
	}
	if ledger.reservedBytes() != 0 {
		t.Fatal("account purge retained missing-publishing reservation")
	}
}

// TestAccountPurgeMarksUnauthenticatedPublishingReceiptCleanupRequired keeps
// an unknown commit result conservative: a listed exact receipt that fails
// PPABLOB1 authentication is preserved as durable cleanup-required evidence,
// not blindly deleted or released as though absence had been proven.
func TestAccountPurgeMarksUnauthenticatedPublishingReceiptCleanupRequired(t *testing.T) {
	ref := testAttachmentRef(t, "8.64")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := &tamperingReadBlobStore{BlobStore: &lostCommitResponseBlobStore{BlobStore: newMemoryBlobStore(), loseNext: true}}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("purge unauthenticated publishing"), descriptor: descriptor, completeDigest: true}, blobs: store,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
		t.Fatal("fixture did not stop after committed publishing lost response")
	}
	result, err := repository.purgeAccount(context.Background(), ref.account)
	if !errors.Is(err, ErrCleanupRequired) || result.CleanupRequired != 1 || result.Deleted != 0 || result.Remaining != 1 {
		t.Fatal("unauthenticated publishing receipt did not remain cleanup-required")
	}
	if ledger.usedBytes() == 0 || ledger.reservedBytes() != 0 {
		t.Fatal("cleanup-required publishing receipt did not retain its durable quota charge")
	}
}

// TestAccountPurgeMarksAmbiguousPublishingReceiptCleanupRequired keeps an
// uncertain listing/check result distinct from proven absence. The durable
// publishing intent and reservation must remain until a later pass can either
// authenticate one exact receipt or prove that none exists.
func TestAccountPurgeMarksAmbiguousPublishingReceiptCleanupRequired(t *testing.T) {
	ref := testAttachmentRef(t, "8.65")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := &ambiguousCheckBlobStore{BlobStore: &lostCommitResponseBlobStore{BlobStore: newMemoryBlobStore(), loseNext: true}}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("purge ambiguous publishing"), descriptor: descriptor, completeDigest: true}, blobs: store,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
		t.Fatal("fixture did not stop after committed publishing lost response")
	}
	result, err := repository.purgeAccount(context.Background(), ref.account)
	if !errors.Is(err, ErrCleanupRequired) || result.CleanupRequired != 1 || result.Deleted != 0 || result.Remaining != 1 {
		t.Fatal("ambiguous publishing receipt did not become durable cleanup-required")
	}
	if ledger.reservedBytes() == 0 || ledger.usedBytes() != 0 {
		t.Fatal("ambiguous publishing receipt released quota without absence proof")
	}
	cleanup, cleanupErr := ledger.managedCleanupRequired(context.Background())
	if cleanupErr != nil || cleanup != 1 {
		t.Fatal("ambiguous publishing receipt did not remain visible to readiness")
	}
}

// TestReconcilerRetainsRecentAndDeletesExpiredUnownedManagedObject keeps the
// lost-acknowledgement grace separate from due database deletion. A managed
// exact object without a durable owner must survive for 24 hours, then be
// deleted by its exact backend descriptor.
func TestReconcilerRetainsRecentAndDeletesExpiredUnownedManagedObject(t *testing.T) {
	clock := time.Now().UTC().Truncate(time.Microsecond)
	store := newMemoryBlobStore()
	created := clock.Add(-23 * time.Hour)
	store.now = func() time.Time { return created }
	object := commitManagedCiphertext(t, store, testBlobKey(111))
	managed := &managedEntriesBlobStore{
		BlobStore: store,
		entries:   []ManagedEntry{{kind: managedObject, obj: object, createdAt: created}},
	}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{}, blobs: managed,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	if _, err := repository.reconcile(context.Background()); err != nil {
		t.Fatalf("recent unowned object reconciliation = %v", err)
	}
	if _, err := managed.Check(context.Background(), object); err != nil {
		t.Fatal("reconciler deleted an object inside its 24-hour lost-acknowledgement grace")
	}
	clock = created.Add(24*time.Hour + time.Nanosecond)
	if _, err := repository.reconcile(context.Background()); err != nil {
		t.Fatalf("expired unowned object reconciliation = %v", err)
	}
	if _, err := managed.Check(context.Background(), object); !errors.Is(err, ErrNotFound) {
		t.Fatal("reconciler retained an expired unowned exact object")
	}
}

// TestReconcilerRequiresCleanupForManagedObjectWithoutCreationTime prevents a
// backend with untrustworthy age evidence from silently deleting a possibly
// lost-acknowledged object.
func TestReconcilerRequiresCleanupForManagedObjectWithoutCreationTime(t *testing.T) {
	store := newMemoryBlobStore()
	object := commitManagedCiphertext(t, store, testBlobKey(112))
	managed := &managedEntriesBlobStore{
		BlobStore: store,
		entries:   []ManagedEntry{{kind: managedObject, obj: object}},
	}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{}, blobs: managed,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	result, err := repository.reconcile(context.Background())
	if !errors.Is(err, ErrCleanupRequired) || result.CleanupRequired != 1 {
		t.Fatal("unknown managed-object age did not become cleanup-required")
	}
	if _, err := managed.Check(context.Background(), object); err != nil {
		t.Fatal("unknown-age managed object was deleted without operator action")
	}
}

// TestReconcilerDiscardsExpiredUnownedMultipartWithinBoundedBatch holds the
// S3 MPU cleanup policy to the same 15-minute lease and 128-entry bound as
// database reconciliation. A later pass owns the remaining entries.
func TestReconcilerDiscardsExpiredUnownedMultipartWithinBoundedBatch(t *testing.T) {
	clock := time.Now().UTC().Truncate(time.Microsecond)
	entries := make([]ManagedEntry, 0, attachmentReconcileBatch+1)
	for index := uint64(0); index <= attachmentReconcileBatch; index++ {
		var id StageID
		var receipt [16]byte
		id.bytes[0] = byte(index + 1)
		receipt[0] = byte(index + 1)
		entries = append(entries, ManagedEntry{kind: managedMultipart, id: id, blob: testBlobKey(byte(index + 1)), createdAt: clock.Add(-attachmentClaimLease - time.Nanosecond), receipt: receipt})
	}
	managed := &managedEntriesBlobStore{BlobStore: newMemoryBlobStore(), entries: entries}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{}, blobs: managed,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	if _, err := repository.reconcile(context.Background()); err != nil {
		t.Fatalf("expired multipart reconciliation = %v", err)
	}
	if got := len(managed.discarded); got != int(attachmentReconcileBatch) {
		t.Fatalf("discarded MPUs = %d, want bounded batch %d", got, attachmentReconcileBatch)
	}
	if managed.visited != attachmentReconcileBatch {
		t.Fatalf("managed MPU visits = %d, want bounded scan %d", managed.visited, attachmentReconcileBatch)
	}
	if got := len(managed.entries); got != 1 {
		t.Fatalf("managed MPU remainder = %d, want one for next pass", got)
	}
}

// TestReconcilerManagedScanAdvancesPastStableEntries proves that the bounded
// managed-entry sweep is not permanently pinned to the first backend page.
// The second repository instance models a process restart: any cursor used to
// reach the actionable tail must be durable rather than an in-memory iterator.
func TestReconcilerManagedScanAdvancesPastStableEntriesAfterRestart(t *testing.T) {
	clock := time.Now().UTC().Truncate(time.Microsecond)
	entries := make([]ManagedEntry, 0, attachmentReconcileBatch+1)
	for index := uint64(0); index < attachmentReconcileBatch; index++ {
		var id StageID
		var receipt [16]byte
		id.bytes[0] = byte(index + 1)
		receipt[0] = byte(index + 1)
		entries = append(entries, ManagedEntry{
			kind: managedStage, id: id, receipt: receipt,
			createdAt: clock.Add(-attachmentClaimLease + time.Nanosecond),
		})
	}
	var staleID StageID
	var staleReceipt [16]byte
	staleID.bytes[0] = 129
	staleReceipt[0] = 129
	entries = append(entries, ManagedEntry{
		kind: managedStage, id: staleID, receipt: staleReceipt,
		createdAt: clock.Add(-attachmentClaimLease - time.Nanosecond),
	})
	ledger := newMemoryAttachmentLedger(100 << 20)
	managed := &managedEntriesBlobStore{BlobStore: newMemoryBlobStore(), entries: entries}
	dependencies := repositoryDependencies{
		ledger: ledger, source: &testPartSource{}, blobs: managed,
		roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return clock },
	}
	first, err := newAttachmentRepository(dependencies)
	if err != nil {
		t.Fatal("first repository construction failed")
	}
	if _, err := first.reconcile(context.Background()); err != nil {
		t.Fatalf("first bounded reconciliation = %v", err)
	}
	if got := len(managed.discarded); got != 0 {
		t.Fatalf("first scan discarded %d stable entry", got)
	}
	second, err := newAttachmentRepository(dependencies)
	if err != nil {
		t.Fatal("restart repository construction failed")
	}
	if _, err := second.reconcile(context.Background()); err != nil {
		t.Fatalf("restart bounded reconciliation = %v", err)
	}
	if got := len(managed.discarded); got != 1 || !sameManagedEntry(managed.discarded[0], entries[len(entries)-1]) {
		t.Fatal("restart scan did not reach the expired unowned stage after the stable first page")
	}
}

func commitManagedCiphertext(t *testing.T, store BlobStore, key BlobKey) StoredObject {
	t.Helper()
	limit, err := NewStageLimit(128)
	if err != nil {
		t.Fatal("test stage limit rejected")
	}
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("test stage begin failed")
	}
	if _, err := stage.Write([]byte("managed ciphertext")); err != nil {
		t.Fatal("test stage write failed")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("test stage seal failed")
	}
	object, err := stage.Commit(context.Background(), key)
	if err != nil {
		t.Fatal("test stage commit failed")
	}
	return object
}

// managedEntriesBlobStore lets the reconciliation tests model the backend's
// opaque managed listing without exposing paths, keys, or upload IDs to
// repository callers.
type managedEntriesBlobStore struct {
	BlobStore
	entries   []ManagedEntry
	discarded []ManagedEntry
	visited   uint64
}

func (s *managedEntriesBlobStore) VisitManaged(ctx context.Context, visit func(ManagedEntry) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if visit == nil {
		return ErrInvalid
	}
	entries := append([]ManagedEntry(nil), s.entries...)
	for _, entry := range entries {
		s.visited++
		if err := visit(entry); err != nil {
			return err
		}
	}
	return nil
}

func (*managedEntriesBlobStore) managedScanScope() [32]byte {
	return managedScannerScope("reconciliation-test")
}

func (s *managedEntriesBlobStore) visitManagedPage(ctx context.Context, after []byte, limit uint64, visit func(ManagedEntry) error) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if visit == nil || limit == 0 || limit > attachmentReconcileBatch || !validManagedEntryCursorOrEmpty(after) {
		return nil, ErrInvalid
	}
	entries := append([]ManagedEntry(nil), s.entries...)
	if err := sortManagedEntries(entries); err != nil {
		return nil, err
	}
	selected := make([]ManagedEntry, 0, limit)
	more := false
	for _, entry := range entries {
		cursor, err := managedEntryCursor(entry)
		if err != nil {
			return nil, err
		}
		if len(after) != 0 && bytes.Compare(cursor, after) <= 0 {
			continue
		}
		if uint64(len(selected)) == limit {
			more = true
			break
		}
		selected = append(selected, entry)
	}
	for _, entry := range selected {
		s.visited++
		if err := visit(entry); err != nil {
			return nil, err
		}
	}
	if len(selected) == 0 || !more {
		return nil, nil
	}
	return managedEntryCursor(selected[len(selected)-1])
}

func (s *managedEntriesBlobStore) Discard(ctx context.Context, entry ManagedEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for index, candidate := range s.entries {
		if !sameManagedEntry(candidate, entry) {
			continue
		}
		s.discarded = append(s.discarded, entry)
		s.entries = append(s.entries[:index], s.entries[index+1:]...)
		return nil
	}
	return ErrInvalid
}

type deleteFailingBlobStore struct{ BlobStore }

func (deleteFailingBlobStore) Delete(context.Context, StoredObject) error { return ErrUnavailable }

type ambiguousCheckBlobStore struct{ BlobStore }

func (ambiguousCheckBlobStore) Check(context.Context, StoredObject) (ObjectInfo, error) {
	return ObjectInfo{}, ErrConflict
}

type tamperingReadBlobStore struct{ BlobStore }

func (tamperingReadBlobStore) Open(context.Context, StoredObject) (io.ReadCloser, error) {
	return io.NopCloser(&tamperingReader{reader: []byte("tampered ciphertext")}), nil
}

type countingOpenBlobStore struct {
	BlobStore
	opens int
}

func (s *countingOpenBlobStore) Open(ctx context.Context, object StoredObject) (io.ReadCloser, error) {
	s.opens++
	return s.BlobStore.Open(ctx, object)
}

type tamperingReader struct{ reader []byte }

func (r *tamperingReader) Read(value []byte) (int, error) {
	if len(r.reader) == 0 {
		return 0, io.EOF
	}
	count := copy(value, r.reader)
	r.reader = r.reader[count:]
	return count, nil
}

func (*tamperingReader) Close() error { return nil }

// TestRepositoryMaintenanceWaitsForTheDueWake: with a due-work wake
// (multi mode) maintenance passes on a wake once attachmentReconcileEvery
// passed since the last pass started, not before, and not on its own until
// its safety interval.
func TestRepositoryMaintenanceWaitsForTheDueWake(t *testing.T) {
	ref := testAttachmentRef(t, "8.740")
	store := &periodicReadinessBlobStore{BlobStore: newMemoryBlobStore()}
	observed := make(chan struct{}, 4)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: newMemoryAttachmentLedger(100 << 20), source: &testPartSource{descriptor: testPartDescriptor(ref), completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, maintenanceObserved: func() { observed <- struct{}{} },
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	due := &duework.Signal{}
	repository.SetDueWork(due)
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("initial maintenance failed")
	}
	defer repository.Close()
	if calls := store.callCount(); calls != 1 {
		t.Fatalf("maintenance probes after start = %d, want 1", calls)
	}
	quiet := func(step string) {
		t.Helper()
		select {
		case <-observed:
			t.Fatalf("%s: maintenance passed", step)
		case <-time.After(200 * time.Millisecond):
		}
	}
	// Just after the start pass a wake waits for the gap.
	due.Notify()
	quiet("wake inside the gap")
	// Once the gap passed, a wake passes at once.
	repository.maintenanceLastStart.Store(time.Now().Add(-attachmentReconcileEvery).UnixNano())
	due.Notify()
	select {
	case <-observed:
	case <-time.After(time.Second):
		t.Fatal("a wake after the gap did not pass")
	}
	if calls := store.callCount(); calls != 2 {
		t.Fatalf("maintenance probes after the wake = %d, want 2", calls)
	}
	quiet("no wake")
	if next := repository.maintenanceInterval(); next < attachmentMaintenanceSafety*3/4 {
		t.Fatalf("periodic pass in %v with a due wake, want its safety interval", next)
	}
}
