package attachment

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// attachmentRootProvider keeps the Task 3 secret boundary behind the
// repository. Its only implementation in production reads the closed
// attachment_blob_locator_key and attachment_blob_wrap_root kinds; tests use a
// fixed in-package provider.
type attachmentRootProvider interface {
	rootFor(context.Context, identity.AccountID) (attachmentRoots, error)
}

type repositoryDependencies struct {
	ledger  attachmentLedger
	source  PartSource
	blobs   BlobStore
	roots   attachmentRootProvider
	entropy io.Reader
	now     func() time.Time

	// startupMode is set only by the quarantined restore startup path.
	// Ordinary process startup must reconcile durable publishing/deleting
	// lifecycle state instead of treating it as an incoherent archive.
	startupMode repositoryStartupMode

	// Test-only maintenance injection keeps periodic readiness coverage
	// deterministic; production leaves both fields at their safe defaults.
	maintenanceTicks    <-chan time.Time
	maintenanceObserved func()
}

// Repository is the concrete deep module behind AttachmentRepository. Caller
// code receives only the frozen interface and cannot reach its claim, SQL,
// provider, crypto, or backend dependencies.
type Repository struct {
	ledger      attachmentLedger
	source      PartSource
	blobs       BlobStore
	roots       attachmentRootProvider
	entropy     io.Reader
	now         func() time.Time
	startupMode repositoryStartupMode
	rootAccount identity.AccountID
	keys        attachmentSubkeys
	keysReady   bool
	// wrapMu is held shared from making a wrapper to recording it
	// (writeWrappers), and exclusively by a wrap-root rotation while it
	// installs a generation or drops one, so no wrapper is recorded under a
	// generation that was dropped.
	wrapMu sync.RWMutex

	maintenanceTicks    <-chan time.Time
	maintenanceObserved func()

	// dueWake, when set (SetDueWork, multi mode), wakes maintenance when the
	// dispatcher finds its timed work due; it then passes on those wakes and
	// at attachmentMaintenanceSafety instead of every attachmentReconcileEvery.
	dueWake *duework.Signal
	// maintenanceLastStart is the last maintenance pass's start (Unix ns).
	maintenanceLastStart atomic.Int64

	mu        sync.Mutex
	closed    bool
	purging   map[identity.AccountID]bool
	active    map[identity.AccountID]map[uint64]attachmentWork
	quiescing map[identity.AccountID]bool
	nextID    uint64

	maintenanceStarted bool
	maintenanceReady   bool
	maintenanceErr     error
	maintenanceCancel  context.CancelFunc
	maintenanceDone    <-chan struct{}
	// maintenanceTask runs the periodic refresh and each wake's (nil until
	// StartMaintenance): a timer between passes, not a parked goroutine.
	maintenanceTask      *duework.Task
	maintenanceRunCancel context.CancelFunc
	maintenanceRunDone   chan struct{}
	maintenanceWake      chan struct{}
	maintenanceWakeGen   uint64
	maintenanceWakeDone  uint64
}

// attachmentWork is the lifecycle fence for one Hydrate call or one returned
// AttachmentReader. Cancellation asks the work to stop; done closes only once
// it has released every borrowed stage/object reader. Keeping those two facts
// distinct prevents repository shutdown from racing backend teardown.
type attachmentWork struct {
	cancel context.CancelFunc
	done   <-chan struct{}
}

const (
	attachmentReconcileBatch           = uint64(128)
	attachmentPurgeMaximumManagedPages = attachmentRestoreMaximumRecords / attachmentReconcileBatch
	attachmentStageGrace               = attachmentClaimLease
	attachmentObjectGrace              = 24 * time.Hour
	// attachmentReconcileEvery is the maintenance pass interval without a
	// due-work wake (single mode), and the least time between the starts of
	// two passes a wake asks for.
	attachmentReconcileEvery = 5 * time.Minute
	// attachmentMaintenanceSafety is the longest wait (jittered) for a
	// due-work wake (multi mode). The timed work (an expired claim or publish
	// lease, a delete whose time came) is the dispatcher's question
	// (duework.Attachments); what it cannot ask the database (verifying
	// available blobs against the backend, the backend inventory scan for
	// orphans, the backend probe) runs at this pace.
	attachmentMaintenanceSafety = duework.DefaultSafety
)

type repositoryStartupMode uint8

const (
	repositoryStartupNormal repositoryStartupMode = iota
	repositoryStartupRestoreCandidate
)

var (
	errManagedReconcileLimit = errors.New("attachment managed reconciliation limit")
	errManagedStageFound     = errors.New("attachment managed stage found")
)

// attachmentDiagnosticFailure emits only fixed vocabulary. Dependency error
// text, identifiers, paths, sizes, and digests must never cross this boundary.
func attachmentDiagnosticFailure(category, stage string, err error) {
	validCategory := category == "hydrate" || category == "open"
	validStage := false
	switch stage {
	case "ref-validate", "work-admission", "quota-config", "claim", "claim-status", "claim-wait", "claim-config", "provider-fetch", "encrypt-read", "descriptor-match", "digest", "canonical-identity", "seal", "available-adoption", "publish", "commit", "record", "check", "open", "capability-resolve", "capability-validate", "capability-ref", "capability-hydrate-handoff", "capability-hydrate-result", "capability-refresh", "capability-open-handoff", "capability-reader-size":
		validStage = true
	}
	if !validCategory || !validStage {
		return
	}
	errorClass := "unknown"
	switch {
	case err == nil:
		errorClass = "none"
	case errors.Is(err, context.Canceled):
		errorClass = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		errorClass = "deadline"
	case errors.Is(err, ErrInvalid):
		errorClass = "invalid"
	case errors.Is(err, ErrNotHydrated):
		errorClass = "not_hydrated"
	case errors.Is(err, ErrQuotaExceeded):
		errorClass = "quota_exceeded"
	case errors.Is(err, ErrQuotaBelowUsage):
		errorClass = "quota_below_usage"
	case errors.Is(err, ErrConflict):
		errorClass = "conflict"
	case errors.Is(err, ErrBusy):
		errorClass = "busy"
	case errors.Is(err, ErrCorrupt):
		errorClass = "corrupt"
	case errors.Is(err, ErrUnavailable):
		errorClass = "unavailable"
	case errors.Is(err, ErrCleanupRequired):
		errorClass = "cleanup_required"
	case errors.Is(err, ErrClosed):
		errorClass = "closed"
	case errors.Is(err, ErrNotFound):
		errorClass = "not_found"
	}
	slog.Error("[DEBUG-sync-node-attachment]", "category", category, "stage", stage, "outcome", "failed", "ok", false, "count_class", "one", "error_class", errorClass)
}

// reconcileResult carries only bounded aggregate facts suitable for readiness
// and lifecycle status. It deliberately contains no object, account, stage,
// provider, or cryptographic identifier.
type reconcileResult struct {
	ReleasedClaims    uint64
	Published         uint64
	Deleted           uint64
	DeletedOrphans    uint64
	DiscardedStages   uint64
	DiscardedMPUs     uint64
	CleanupRequired   uint64
	Corrupt           uint64
	ManagedRemaining  uint64
	ManagedIncomplete bool
}

// accountPurgeResult is an internal lifecycle receipt. Counts are deliberately
// aggregate-only; Task 9 owns the external acknowledgement and any account
// identity mapping. A nonzero Remaining means the caller must invoke the
// bounded primitive again or surface its cleanup-required outcome.
type accountPurgeResult struct {
	Deleted         uint64
	DeletedOrphans  uint64
	DiscardedStages uint64
	DiscardedMPUs   uint64
	CleanupRequired uint64
	Remaining       uint64
}

func newAttachmentRepository(deps repositoryDependencies) (*Repository, error) {
	if deps.ledger == nil || deps.source == nil || deps.blobs == nil || deps.roots == nil {
		return nil, ErrUnavailable
	}
	if deps.entropy == nil {
		deps.entropy = rand.Reader
	}
	if deps.now == nil {
		deps.now = func() time.Time { return time.Now().UTC() }
	}
	return &Repository{
		ledger: deps.ledger, source: deps.source, blobs: deps.blobs, roots: deps.roots, entropy: deps.entropy, now: deps.now,
		startupMode:      deps.startupMode,
		maintenanceTicks: deps.maintenanceTicks, maintenanceObserved: deps.maintenanceObserved,
		maintenanceWake: make(chan struct{}, 1),
		purging:         make(map[identity.AccountID]bool), active: make(map[identity.AccountID]map[uint64]attachmentWork), quiescing: make(map[identity.AccountID]bool),
	}, nil
}

// Close stops new attachment work. It never closes borrowed PartSource,
// BlobStore, SecretStore, or PostgreSQL dependencies; their owners control
// those lifetimes. Repeated close is safe.
func (r *Repository) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.closed = true
	r.maintenanceReady = false
	maintenanceCancel := r.maintenanceCancel
	r.maintenanceCancel = nil
	maintenanceDone := r.maintenanceDone
	r.maintenanceDone = nil
	works := r.takeActiveLocked()
	r.mu.Unlock()
	if maintenanceCancel != nil {
		maintenanceCancel()
	}
	if maintenanceDone != nil {
		<-maintenanceDone
	}
	cancelAttachmentWork(works)
	// Close has no caller context. It is the terminal owner operation, so it
	// does not release the surrounding BlobStore/ledger lifetime until every
	// returned reader has observed cancellation and closed itself.
	if err := waitAttachmentWork(context.Background(), works); err != nil {
		return err
	}
	r.clearKeyMaterial()
	return nil
}

func (r *Repository) installKeyMaterial(account identity.AccountID, keys attachmentSubkeys) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrClosed
	}
	if r.keysReady {
		return ErrConflict
	}
	r.rootAccount = account
	r.keys = keys
	r.keysReady = true
	return nil
}

func (r *Repository) ownedSubkeys(account identity.AccountID) (attachmentSubkeys, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || !r.maintenanceStarted || r.rootAccount != account {
		return attachmentSubkeys{}, ErrClosed
	}
	if !r.keysReady || r.rootAccount != account {
		return attachmentSubkeys{}, ErrUnavailable
	}
	return r.keys, nil
}

// writeWrappers runs record with the current wrap generation's keys while no
// rotation step runs. record makes its wrappers with them and records them.
func (r *Repository) writeWrappers(account identity.AccountID, record func(wrapKeys) error) error {
	r.wrapMu.RLock()
	defer r.wrapMu.RUnlock()
	keys, err := r.ownedSubkeys(account)
	if err != nil {
		return err
	}
	defer wipeAttachmentSubkeys(&keys)
	return record(keys.current)
}

// replaceKeyMaterial swaps in keys after a wrap-root rotation step. The
// caller holds wrapMu exclusively.
func (r *Repository) replaceKeyMaterial(account identity.AccountID, keys attachmentSubkeys) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || !r.keysReady || r.rootAccount != account {
		return ErrClosed
	}
	if keys.locator != r.keys.locator {
		return ErrCorrupt
	}
	wipeAttachmentSubkeys(&r.keys)
	r.keys = keys
	return nil
}

func (r *Repository) clearKeyMaterial() {
	if r == nil {
		return
	}
	r.mu.Lock()
	wipeAttachmentSubkeys(&r.keys)
	r.rootAccount = identity.AccountID{}
	r.keysReady = false
	r.mu.Unlock()
}

// StartMaintenance establishes the attachment root and completes one bounded
// durable/backend reconciliation before the node may report attachment
// readiness. It is called only by the Sync Runtime's lock-held bootstrap
// callback; subsequent reconciliation remains internal and periodic.
func (r *Repository) StartMaintenance(ctx context.Context, account identity.AccountID) error {
	if r == nil || ctx == nil || account.IsZero() {
		return ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return ErrClosed
	}
	if r.maintenanceStarted {
		r.mu.Unlock()
		return ErrConflict
	}
	maintenanceCtx, maintenanceCancel := context.WithCancel(ctx)
	r.maintenanceStarted = true
	r.maintenanceReady = false
	r.maintenanceErr = nil
	r.maintenanceCancel = maintenanceCancel
	r.mu.Unlock()

	if err := r.ledger.ensureConfiguredQuota(maintenanceCtx, account); err != nil {
		r.recordMaintenanceFailure(err)
		return err
	}
	roots, err := r.roots.rootFor(maintenanceCtx, account)
	if err != nil {
		r.recordMaintenanceFailure(sanitizeAttachmentDependency(ErrUnavailable, "root", err))
		return sanitizeAttachmentDependency(ErrUnavailable, "root", err)
	}
	keys, err := deriveAttachmentSubkeys(roots)
	roots.wipe()
	if err != nil {
		r.recordMaintenanceFailure(err)
		return err
	}
	if r.startupMode == repositoryStartupRestoreCandidate {
		if err := r.validateRestoreCandidate(maintenanceCtx, account, keys); err != nil {
			wipeAttachmentSubkeys(&keys)
			r.recordMaintenanceFailure(err)
			return err
		}
	}
	if err := r.installKeyMaterial(account, keys); err != nil {
		wipeAttachmentSubkeys(&keys)
		r.recordMaintenanceFailure(err)
		return err
	}
	wipeAttachmentSubkeys(&keys)
	r.maintenanceLastStart.Store(time.Now().UnixNano())
	if err := r.refreshMaintenance(maintenanceCtx); err != nil {
		r.clearKeyMaterial()
		return err
	}
	r.mu.Lock()
	if r.closed || maintenanceCtx.Err() != nil {
		r.mu.Unlock()
		r.clearKeyMaterial()
		if err := maintenanceCtx.Err(); err != nil {
			return err
		}
		return ErrClosed
	}
	task := r.newMaintenanceTask(maintenanceCtx)
	r.maintenanceDone, r.maintenanceTask = task.Done(), task
	pending := len(r.maintenanceWake) > 0
	r.mu.Unlock()
	every := r.maintenanceInterval()
	if r.maintenanceTicks != nil {
		// Tests drive the periodic passes themselves.
		every = 100 * 365 * 24 * time.Hour
		go forwardMaintenanceTicks(maintenanceCtx, r.maintenanceTicks, task)
	}
	if r.dueWake != nil {
		// Woken: pass no sooner than attachmentReconcileEvery after the last
		// pass started, so work that stays due costs no more than the
		// periodic pass did.
		context.AfterFunc(maintenanceCtx, r.dueWake.Listen(func() {
			task.DueBy(time.Unix(0, r.maintenanceLastStart.Load()).Add(attachmentReconcileEvery))
		}))
	}
	task.StartAt(time.Now().Add(every))
	if pending {
		task.Wake()
	}
	return nil
}

// Restore candidates do not have a frozen Task 6 row limit. These private
// conservative bounds keep a corrupt database or backend namespace from
// turning the pre-readiness gate into unbounded memory work. Task 9 can page a
// larger authenticated archive through its own quarantine orchestration.
const (
	attachmentRestoreMaximumRecords       = uint64(65536)
	attachmentRestoreMaximumSnapshotBytes = uint64(256 << 20)
)

func (r *Repository) validateRestoreCandidate(ctx context.Context, account identity.AccountID, keys attachmentSubkeys) error {
	ledger, supported := r.ledger.(attachmentRestoreLedger)
	if !supported {
		return ErrUnavailable
	}
	candidate, err := ledger.restoreCandidate(ctx, account, attachmentRestoreMaximumRecords)
	if err != nil {
		return err
	}
	if candidate.corruptStates != 0 {
		return ErrCorrupt
	}
	if candidate.limit != candidate.configuredLimit || candidate.used != candidate.calculatedUsed || candidate.reserved != candidate.calculatedReserved ||
		candidate.used > candidate.limit || candidate.reserved > candidate.limit-candidate.used || candidate.dueDeletes != 0 || candidate.unstableStates != 0 {
		return ErrConflict
	}
	blobs := make(map[BlobKey]storedBlob, len(candidate.blobs))
	var used uint64
	for _, job := range candidate.blobs {
		if job.account != account || job.value.blob == (BlobKey{}) || job.value.object.key != job.value.blob || !job.value.envelope.valid() || job.value.object.ciphertextSize != job.value.envelope.ciphertextSize {
			return ErrCorrupt
		}
		if _, duplicate := blobs[job.value.blob]; duplicate {
			return ErrCorrupt
		}
		if deriveBlobID(keys.locator, account, job.value.envelope.plaintextDigest, job.value.envelope.plaintextSize) != job.value.blob {
			return ErrCorrupt
		}
		storedBackend, knownBackend := managedObjectBackend(job.value.object)
		configuredBackend, knownConfiguredBackend := attachmentBackendFor(r.blobs).databaseValue()
		if !knownBackend || !knownConfiguredBackend || storedBackend != configuredBackend {
			return ErrConflict
		}
		if job.value.envelope.plaintextSize > candidate.limit-used {
			return ErrCorrupt
		}
		used += job.value.envelope.plaintextSize
		dataKey, unwrapErr := unwrapCanonicalDataKey(keys, account, job.value.blob, job.value.envelope, job.value.canonical)
		if unwrapErr != nil {
			return unwrapErr
		}
		value := blobCandidate{dataKey: dataKey, objectID: job.value.envelope.objectID, noncePrefix: job.value.envelope.noncePrefix}
		verifyErr := r.verifyObject(ctx, account, job.value.object, &value, job.value.envelope)
		value.wipe()
		if verifyErr != nil {
			return verifyErr
		}
		blobs[job.value.blob] = job.value
	}
	if used != candidate.calculatedUsed {
		return ErrConflict
	}
	for _, binding := range candidate.bindings {
		blob, found := blobs[binding.blob]
		if !found || binding.ref.account != account || binding.generation == 0 || binding.envelope != blob.envelope {
			return ErrCorrupt
		}
		canonicalKey, canonicalErr := unwrapCanonicalDataKey(keys, account, blob.blob, blob.envelope, blob.canonical)
		if canonicalErr != nil {
			return canonicalErr
		}
		referenceKey, referenceErr := unwrapReferenceDataKey(keys, binding.ref, binding.generation, binding.blob, binding.envelope, binding.reference)
		matching := referenceErr == nil && constantTimeEqual(canonicalKey[:], referenceKey[:])
		wipeBytes(canonicalKey[:])
		wipeBytes(referenceKey[:])
		if !matching {
			return ErrCorrupt
		}
	}
	if err := r.validateRestoreManagedInventory(ctx, blobs); err != nil {
		return err
	}
	return nil
}

func (r *Repository) validateRestoreManagedInventory(ctx context.Context, blobs map[BlobKey]storedBlob) error {
	seen := make(map[StoredObject]struct{}, len(blobs))
	visit := func(entry ManagedEntry) error {
		if entry.kind != managedObject || entry.obj.key == (BlobKey{}) {
			return ErrConflict
		}
		expected, found := blobs[entry.obj.key]
		if !found || !sameStoredObject(expected.object, entry.obj) {
			return ErrConflict
		}
		if _, duplicate := seen[entry.obj]; duplicate {
			return ErrCorrupt
		}
		if uint64(len(seen)) >= attachmentRestoreMaximumRecords {
			return ErrCorrupt
		}
		seen[entry.obj] = struct{}{}
		return nil
	}
	if pager, ok := r.blobs.(managedScanPager); ok {
		var cursor []byte
		for pages := uint64(0); ; pages++ {
			if pages >= attachmentRestoreMaximumRecords {
				return ErrCorrupt
			}
			next, err := pager.visitManagedPage(ctx, cursor, attachmentReconcileBatch, visit)
			if err != nil {
				return err
			}
			if len(next) == 0 {
				break
			}
			if constantTimeEqual(next, cursor) || !validManagedScanCursor(next) {
				return ErrCorrupt
			}
			cursor = append(cursor[:0], next...)
		}
	} else {
		if err := r.blobs.VisitManaged(ctx, visit); err != nil {
			return err
		}
	}
	if len(seen) != len(blobs) {
		return ErrCorrupt
	}
	return nil
}

// Ready is the attachment lifecycle coherence check consumed only by the
// process coordinator. The frozen AttachmentRepository caller interface does
// not include it, so normal callers cannot start maintenance or inspect it.
func (r *Repository) Ready(ctx context.Context) error {
	if r == nil || ctx == nil {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	closed, started, ready, maintenanceErr := r.closed, r.maintenanceStarted, r.maintenanceReady, r.maintenanceErr
	r.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if !started || !ready {
		if maintenanceErr != nil {
			return maintenanceErr
		}
		return ErrUnavailable
	}
	return nil
}

// newMaintenanceTask is the maintenance owner: each pass refreshes the
// backend's readiness, as a wake's (a pending maintenanceWake, whose
// generation it settles) or as the periodic one, then the next periodic pass
// is maintenanceInterval later.
func (r *Repository) newMaintenanceTask(ctx context.Context) *duework.Task {
	return duework.NewTask(ctx, func(ctx context.Context) time.Time {
		r.maintenanceLastStart.Store(time.Now().UnixNano())
		r.mu.Lock()
		wake := r.maintenanceWake
		r.mu.Unlock()
		select {
		case <-wake:
			r.mu.Lock()
			generation := r.maintenanceWakeGen
			r.mu.Unlock()
			_ = r.refreshMaintenance(ctx)
			r.finishMaintenanceWake(generation)
		default:
			_ = r.refreshMaintenance(ctx)
		}
		r.observeMaintenance()
		if r.maintenanceTicks != nil {
			return time.Time{}
		}
		return time.Now().Add(r.maintenanceInterval())
	})
}

// maintenanceInterval is the wait for the next periodic pass:
// attachmentReconcileEvery, or with a due-work wake its safety interval
// (jittered, so the passes of tenants a process started together do not stay
// in step).
func (r *Repository) maintenanceInterval() time.Duration {
	if r.dueWake != nil {
		return duework.Jitter(attachmentMaintenanceSafety)
	}
	return attachmentReconcileEvery
}

// SetDueWork makes maintenance wait for wake (the dispatcher's
// duework.Attachments, multi mode) instead of passing every
// attachmentReconcileEvery: it passes on each wake, no sooner than
// attachmentReconcileEvery after the last pass started, and otherwise every
// attachmentMaintenanceSafety (jittered). In-process wakes (a failed
// hydration's cleanup) still pass at once. Call it before StartMaintenance;
// nil keeps the periodic pass.
func (r *Repository) SetDueWork(wake *duework.Signal) {
	if r == nil {
		return
	}
	r.dueWake = wake
}

// forwardMaintenanceTicks turns the test seam's ticks into periodic passes.
func forwardMaintenanceTicks(ctx context.Context, ticks <-chan time.Time, task *duework.Task) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, open := <-ticks:
			if !open {
				return
			}
			task.Wake()
		}
	}
}

// wakeMaintenance runs a pass for the wake just queued, once maintenance
// started.
func (r *Repository) wakeMaintenance() {
	r.mu.Lock()
	task := r.maintenanceTask
	r.mu.Unlock()
	if task != nil {
		task.Wake()
	}
}

// requestMaintenanceWake asks the existing maintenance owner to run its
// bounded refresh promptly. The buffered slot coalesces bursts and is never
// closed, so late failure cleanup cannot race a send with repository Close.
func (r *Repository) requestMaintenanceWake() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if r.maintenanceWake == nil {
		r.maintenanceWake = make(chan struct{}, 1)
	}
	r.maintenanceWakeGen++
	wake := r.maintenanceWake
	r.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
	r.wakeMaintenance()
}

func (r *Repository) finishMaintenanceWake(generation uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if generation == r.maintenanceWakeGen && !r.closed && !r.quiescing[r.rootAccount] {
		r.maintenanceWakeDone = generation
	}
	r.mu.Unlock()
}

func (r *Repository) replayMaintenanceWakeAfterQuiesce() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed || r.maintenanceWakeGen <= r.maintenanceWakeDone {
		r.mu.Unlock()
		return
	}
	if r.maintenanceWake == nil {
		r.maintenanceWake = make(chan struct{}, 1)
	}
	wake := r.maintenanceWake
	r.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
	r.wakeMaintenance()
}

// refreshMaintenance performs the bounded backend capability check before
// durable reconciliation. It is deliberately called by startup and the
// periodic lifecycle loop, never by Ready, so health requests cannot issue
// network I/O or unbounded backend scans.
func (r *Repository) refreshMaintenance(ctx context.Context) error {
	r.mu.Lock()
	account := r.rootAccount
	if !account.IsZero() && r.quiescing[account] {
		r.mu.Unlock()
		return ErrUnavailable
	}
	maintenanceCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.maintenanceRunCancel, r.maintenanceRunDone = cancel, done
	r.mu.Unlock()
	defer func() {
		cancel()
		r.mu.Lock()
		if r.maintenanceRunDone == done {
			r.maintenanceRunCancel, r.maintenanceRunDone = nil, nil
		}
		close(done)
		r.mu.Unlock()
	}()
	if err := r.backendReady(maintenanceCtx); err != nil {
		if r.maintenanceCanceledForQuiesce(account, err) {
			return ErrUnavailable
		}
		r.recordMaintenanceFailure(err)
		return err
	}
	if _, err := r.reconcile(maintenanceCtx); err != nil {
		if r.maintenanceCanceledForQuiesce(account, err) {
			return ErrUnavailable
		}
		r.recordMaintenanceFailure(err)
		return err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return err
	}
	r.maintenanceReady = true
	r.maintenanceErr = nil
	r.mu.Unlock()
	return nil
}

// maintenanceCanceledForQuiesce distinguishes the temporary capture fence
// from a real backend failure. The readiness state remains the last coherent
// completed value while the lease is held.
func (r *Repository) maintenanceCanceledForQuiesce(account identity.AccountID, err error) bool {
	if !errors.Is(err, context.Canceled) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.quiescing[account]
}

type attachmentBackendReadiness interface {
	Ready(context.Context) error
}

func (r *Repository) backendReady(ctx context.Context) error {
	backend, supported := r.blobs.(attachmentBackendReadiness)
	if !supported {
		return nil
	}
	if err := backend.Ready(ctx); err != nil {
		return sanitizeAttachmentDependency(ErrUnavailable, "backend-probe", err)
	}
	return nil
}

func (r *Repository) observeMaintenance() {
	if r == nil || r.maintenanceObserved == nil {
		return
	}
	r.maintenanceObserved()
}

func (r *Repository) recordMaintenanceFailure(err error) {
	if r == nil || err == nil {
		return
	}
	r.mu.Lock()
	if !r.closed {
		r.maintenanceReady = false
		r.maintenanceErr = err
	}
	r.mu.Unlock()
}

func (r *Repository) available(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil {
		return ErrClosed
	}
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return ErrClosed
	}
	return nil
}

func (r *Repository) beginAccountWork(ctx context.Context, account identity.AccountID) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r == nil {
		return nil, nil, ErrClosed
	}
	if account.IsZero() {
		return nil, nil, ErrInvalid
	}
	r.mu.Lock()
	if r.closed || r.purging[account] {
		r.mu.Unlock()
		return nil, nil, ErrClosed
	}
	if r.quiescing[account] {
		r.mu.Unlock()
		return nil, nil, ErrUnavailable
	}
	child, cancel := context.WithCancel(ctx)
	r.nextID++
	id := r.nextID
	done := make(chan struct{})
	if r.active == nil {
		r.active = make(map[identity.AccountID]map[uint64]attachmentWork)
	}
	if r.active[account] == nil {
		r.active[account] = make(map[uint64]attachmentWork)
	}
	r.active[account][id] = attachmentWork{cancel: cancel, done: done}
	r.mu.Unlock()
	var once sync.Once
	finish := func() {
		once.Do(func() {
			cancel()
			r.mu.Lock()
			if work := r.active[account]; work != nil {
				delete(work, id)
				if len(work) == 0 {
					delete(r.active, account)
				}
			}
			r.mu.Unlock()
			close(done)
		})
	}
	return child, finish, nil
}

// QuiesceAccount refuses new attachment work before cancelling and draining
// work already borrowed for one account. It preserves terminal purge state.
func (r *Repository) QuiesceAccount(ctx context.Context, account identity.AccountID) (func(), error) {
	if r == nil || ctx == nil || account.IsZero() {
		return nil, ErrUnavailable
	}
	r.mu.Lock()
	if r.closed || !r.maintenanceStarted || r.rootAccount != account || r.purging[account] || r.quiescing[account] {
		r.mu.Unlock()
		return nil, ErrUnavailable
	}
	r.quiescing[account] = true
	works := r.takeAccountActiveLocked(account)
	cancelMaintenance, maintenanceDone := r.maintenanceRunCancel, r.maintenanceRunDone
	r.mu.Unlock()
	cancelAttachmentWork(works)
	if cancelMaintenance != nil {
		cancelMaintenance()
	}
	if err := waitAttachmentWork(ctx, works); err != nil {
		r.clearQuiesce(account)
		return nil, err
	}
	if maintenanceDone != nil {
		select {
		case <-maintenanceDone:
		case <-ctx.Done():
			r.clearQuiesce(account)
			return nil, ctx.Err()
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			r.clearQuiesce(account)
			r.replayMaintenanceWakeAfterQuiesce()
		})
	}, nil
}

func (r *Repository) clearQuiesce(account identity.AccountID) {
	r.mu.Lock()
	delete(r.quiescing, account)
	r.mu.Unlock()
}

func (r *Repository) takeActiveLocked() []attachmentWork {
	var works []attachmentWork
	for _, byID := range r.active {
		for _, work := range byID {
			works = append(works, work)
		}
	}
	return works
}

func (r *Repository) takeAccountActiveLocked(account identity.AccountID) []attachmentWork {
	var works []attachmentWork
	for _, work := range r.active[account] {
		works = append(works, work)
	}
	return works
}

func cancelAttachmentWork(works []attachmentWork) {
	for _, work := range works {
		if work.cancel != nil {
			work.cancel()
		}
	}
}

func waitAttachmentWork(ctx context.Context, works []attachmentWork) error {
	if ctx == nil {
		return ErrInvalid
	}
	for _, work := range works {
		if work.done == nil {
			return ErrCorrupt
		}
		select {
		case <-work.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (r *Repository) Hydrate(ctx context.Context, ref AttachmentRef) (info AttachmentInfo, resultErr error) {
	diagnosticStage := "ref-validate"
	handedToClaim := false
	defer func() {
		if resultErr != nil && !handedToClaim {
			attachmentDiagnosticFailure("hydrate", diagnosticStage, resultErr)
		}
	}()
	if err := ref.validate(); err != nil {
		return AttachmentInfo{}, err
	}
	diagnosticStage = "work-admission"
	releaseSlot, err := processAttachmentWork.acquire(ctx)
	if err != nil {
		return AttachmentInfo{}, err
	}
	defer releaseSlot()
	work, finish, err := r.beginAccountWork(ctx, ref.account)
	if err != nil {
		return AttachmentInfo{}, err
	}
	defer finish()
	ctx = work
	// ErrConflict is also the ordinary lost-claim signal below. Fence the
	// immutable quota configuration before entering that retry loop, otherwise
	// a durable configured-limit mismatch would be mistaken for a competing
	// hydrator and wait until a lease that can never resolve it.
	diagnosticStage = "quota-config"
	if err := r.ledger.ensureConfiguredQuota(ctx, ref.account); err != nil {
		return AttachmentInfo{}, err
	}
	for {
		diagnosticStage = "claim"
		claim, err := r.ledger.claim(ctx, ref, r.now())
		if err == nil {
			if claim.available {
				return claim.info, nil
			}
			handedToClaim = true
			return r.hydrateClaim(ctx, ref, claim)
		}
		if !errors.Is(err, ErrConflict) {
			return AttachmentInfo{}, err
		}
		diagnosticStage = "claim-status"
		info, leaseUntil, statusErr := r.ledger.status(ctx, ref)
		if statusErr != nil && !errors.Is(statusErr, ErrCorrupt) {
			return AttachmentInfo{}, statusErr
		}
		if info.State() == AttachmentAvailable {
			return info, nil
		}
		if errors.Is(statusErr, ErrCorrupt) || info.State() == AttachmentCorrupt {
			return AttachmentInfo{}, ErrCorrupt
		}
		diagnosticStage = "claim-wait"
		if err := waitAttachmentClaim(ctx, leaseUntil, r.now); err != nil {
			return AttachmentInfo{}, err
		}
	}
}

func (r *Repository) hydrateClaim(ctx context.Context, ref AttachmentRef, claim hydrationClaim) (info AttachmentInfo, resultErr error) {
	diagnosticStage := "claim-config"
	defer func() {
		if resultErr != nil {
			attachmentDiagnosticFailure("hydrate", diagnosticStage, resultErr)
		}
	}()
	attempt, cancel := attachmentAttemptContext(ctx, claim.deadline)
	defer cancel()
	stopRenewal := r.renewClaim(attempt, ref, claim.token, cancel)
	defer stopRenewal()
	keys, err := r.ownedSubkeys(ref.account)
	if err != nil {
		_ = r.ledger.release(ref, claim.token)
		return AttachmentInfo{}, err
	}
	defer wipeAttachmentSubkeys(&keys)
	candidate, err := newBlobCandidate(r.entropy)
	if err != nil {
		_ = r.ledger.release(ref, claim.token)
		return AttachmentInfo{}, err
	}
	defer candidate.wipe()

	diagnosticStage = "provider-fetch"
	part, err := r.source.FetchPart(attempt, ref.logicalMailbox, claim.request)
	if err != nil {
		_ = r.ledger.release(ref, claim.token)
		return AttachmentInfo{}, sanitizeAttachmentDependency(ErrUnavailable, "fetch", err)
	}
	if part == nil {
		_ = r.ledger.release(ref, claim.token)
		return AttachmentInfo{}, ErrUnavailable
	}
	partOpen := true
	defer func() {
		if partOpen {
			_ = part.Close()
		}
	}()

	diagnosticStage = "encrypt-read"
	stage, err := r.blobs.Begin(attempt, mustStageLimit())
	if err != nil {
		_ = r.ledger.release(ref, claim.token)
		return AttachmentInfo{}, sanitizeAttachmentDependency(ErrUnavailable, "stage-begin", err)
	}
	published := false
	defer func() {
		if published {
			if resultErr != nil {
				r.requestMaintenanceWake()
			}
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cleanupCancel()
		_ = stage.Abort(cleanupCtx)
		_ = r.ledger.release(ref, claim.token)
	}()
	if err := r.ledger.attachStage(ref, claim.token, stage.ID()); err != nil {
		return AttachmentInfo{}, err
	}

	envelope, err := encryptPPABLOB1(attempt, blobStageWriter{stage: stage}, part, ref.account, &candidate)
	if err != nil {
		return AttachmentInfo{}, err
	}
	diagnosticStage = "descriptor-match"
	if part.Descriptor() != claim.descriptor || part.BytesRead() != envelope.plaintextSize {
		return AttachmentInfo{}, ErrConflict
	}
	diagnosticStage = "digest"
	fetchedDigest, complete := part.SHA256()
	if !complete || !constantTimeEqual(fetchedDigest[:], envelope.plaintextDigest[:]) {
		return AttachmentInfo{}, ErrCorrupt
	}
	diagnosticStage = "canonical-identity"
	if err := r.ledger.validateCanonicalIdentity(attempt, ref, envelope.plaintextDigest, envelope.plaintextSize); err != nil {
		return AttachmentInfo{}, err
	}
	if err := part.Close(); err != nil {
		return AttachmentInfo{}, sanitizeAttachmentDependency(ErrUnavailable, "fetch-close", err)
	}
	partOpen = false

	diagnosticStage = "seal"
	stageInfo, err := stage.Seal(attempt)
	if err != nil {
		return AttachmentInfo{}, sanitizeAttachmentDependency(ErrUnavailable, "stage-seal", err)
	}
	if stageInfo.ciphertextSize != envelope.ciphertextSize || !constantTimeEqual(stageInfo.ciphertextDigest[:], envelope.ciphertextDigest[:]) {
		return AttachmentInfo{}, ErrCorrupt
	}
	blob := deriveBlobID(keys.locator, ref.account, envelope.plaintextDigest, envelope.plaintextSize)
	// The content address is known only after the provider reached a clean EOF.
	// If another binding has already made this exact account-local blob
	// available, authenticate its canonical object before adopting it. The
	// duplicate stage remains ciphertext-only and is aborted by the claim
	// cleanup defer; it is never committed or charged as a second unique blob.
	diagnosticStage = "available-adoption"
	existing, existingErr := r.ledger.availableBlob(attempt, ref, claim.token, blob)
	if existingErr == nil {
		if err := r.adoptAvailableBlob(attempt, ref, claim, keys, blob, envelope, existing); err != nil {
			return AttachmentInfo{}, err
		}
		return newAttachmentInfo(AttachmentAvailable, existing.envelope.plaintextSize, true), nil
	}
	if !errors.Is(existingErr, ErrNotFound) {
		return AttachmentInfo{}, existingErr
	}
	publicationToken, err := randomPublicationToken(r.entropy)
	if err != nil {
		return AttachmentInfo{}, err
	}
	intentObject, err := newStoredObject(blob, "", envelope.ciphertextSize)
	if err != nil {
		return AttachmentInfo{}, err
	}
	value := publication{
		stage: stage.ID(), publishToken: publicationToken, blob: blob, backend: attachmentBackendFor(r.blobs), object: intentObject,
		envelope: envelope,
	}
	// Record all recovery evidence before the first operation that can create a
	// durable object. For S3, the exact version remains intentionally absent at
	// this point; recordPublished below CASes the version returned by Commit.
	// The wrappers are made under the current wrap generation and recorded
	// before a rotation can drop it (writeWrappers).
	diagnosticStage = "publish"
	if err := r.writeWrappers(ref.account, func(wrap wrapKeys) error {
		canonicalNonce, err := randomNonce(r.entropy)
		if err != nil {
			return err
		}
		if value.canonical, err = wrapCanonicalDataKey(wrap, ref.account, blob, envelope, &candidate, canonicalNonce); err != nil {
			return err
		}
		referenceNonce, err := randomNonce(r.entropy)
		if err != nil {
			return err
		}
		if value.reference, err = wrapReferenceDataKey(wrap, ref, claim.generation, blob, envelope, &candidate, referenceNonce); err != nil {
			return err
		}
		return r.ledger.publish(ref, claim.token, value)
	}); err != nil {
		return AttachmentInfo{}, err
	}
	published = true
	diagnosticStage = "commit"
	object, err := stage.Commit(attempt, blob)
	if err != nil {
		if errors.Is(err, ErrConflict) {
			existing, lookupErr := r.ledger.availableBlob(attempt, ref, claim.token, blob)
			if lookupErr == nil {
				if adoptErr := r.adoptAvailableBlob(attempt, ref, claim, keys, blob, envelope, existing); adoptErr != nil {
					return AttachmentInfo{}, adoptErr
				}
				return newAttachmentInfo(AttachmentAvailable, existing.envelope.plaintextSize, true), nil
			}
			if !errors.Is(lookupErr, ErrNotFound) {
				return AttachmentInfo{}, lookupErr
			}
			return AttachmentInfo{}, ErrConflict
		}
		return AttachmentInfo{}, sanitizeAttachmentDependency(ErrUnavailable, "stage-commit", err)
	}
	value.object = object
	// Preserve the exact commit receipt before Check/read-back. A crash or lost
	// database acknowledgement is reconciled from this exact version, not by a
	// new backend write.
	diagnosticStage = "record"
	if err := recordPublishedWithContext(attempt, r.ledger, ref, claim.token, value); err != nil {
		return AttachmentInfo{}, err
	}
	diagnosticStage = "check"
	checked, err := r.blobs.Check(attempt, object)
	if err != nil || checked.CiphertextSize() != envelope.ciphertextSize {
		return AttachmentInfo{}, sanitizeAttachmentDependency(ErrCorrupt, "object-check", err)
	}
	if err := r.verifyObject(attempt, ref.account, object, &candidate, envelope); err != nil {
		return AttachmentInfo{}, err
	}
	diagnosticStage = "available-adoption"
	if err := r.ledger.available(ref, claim.token, value); err != nil {
		return AttachmentInfo{}, err
	}
	r.discardPublishedStage(ctx, value.stage)
	return newAttachmentInfo(AttachmentAvailable, envelope.plaintextSize, true), nil
}

// attachmentBackendFor uses an intentionally private optional adapter marker.
// The frozen BlobStore interface remains unchanged; test wrappers and the
// filesystem adapter default to its deterministic empty-version backend.
func attachmentBackendFor(store BlobStore) attachmentBackendKind {
	if marked, ok := store.(interface{ attachmentBackendKind() attachmentBackendKind }); ok {
		if kind := marked.attachmentBackendKind(); kind == attachmentBackendS3 {
			return kind
		}
	}
	return attachmentBackendFilesystem
}

// committedStageReleaser is a private adapter lifecycle hook. BlobStore and
// BlobStage remain frozen: only the repository may release an S3-local sealed
// receipt, and only after the durable available transition has succeeded.
// Filesystem publication atomically renames its stage into the final object,
// so it intentionally does not implement this hook.
type committedStageReleaser interface {
	discardPublishedStage(context.Context, StageID) error
}

func (r *Repository) discardPublishedStage(ctx context.Context, stage StageID) {
	if r == nil || ctx == nil || stage == (StageID{}) {
		return
	}
	releaser, ok := r.blobs.(committedStageReleaser)
	if !ok {
		return
	}
	// Availability is already durable. A delayed/canceled caller must not turn
	// that success into a failed hydrate merely because its local receipt could
	// not be reclaimed immediately; the managed-stage reconciler will retry.
	// The cleanup detaches from the caller's cancellation, not its tenant.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_ = releaser.discardPublishedStage(cleanupCtx, stage)
}

func (r *Repository) renewClaim(ctx context.Context, ref AttachmentRef, token claimToken, cancel context.CancelFunc) func() {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(attachmentClaimRenew)
		defer ticker.Stop()
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := r.ledger.renew(ctx, ref, token, r.now()); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (r *Repository) Open(ctx context.Context, ref AttachmentRef) (result AttachmentReader, resultErr error) {
	diagnosticStage := "open"
	defer func() {
		if resultErr != nil {
			attachmentDiagnosticFailure("open", diagnosticStage, resultErr)
		}
	}()
	if err := ref.validate(); err != nil {
		return nil, err
	}
	diagnosticStage = "work-admission"
	// The slot is held until the reader closes: the reader owns its record buffer.
	releaseSlot, err := processAttachmentWork.acquire(ctx)
	if err != nil {
		return nil, err
	}
	work, finishWork, err := r.beginAccountWork(ctx, ref.account)
	if err != nil {
		releaseSlot()
		return nil, err
	}
	finish := func() {
		finishWork()
		releaseSlot()
	}
	diagnosticStage = "open"
	returned := false
	defer func() {
		if !returned {
			finish()
		}
	}()
	ctx = work
	opened, err := r.ledger.open(ctx, ref)
	if err != nil {
		return nil, err
	}
	keys, err := r.ownedSubkeys(ref.account)
	if err != nil {
		return nil, err
	}
	defer wipeAttachmentSubkeys(&keys)
	dataKey, err := unwrapReferenceDataKey(keys, ref, opened.generation, opened.object.key, opened.envelope, opened.reference)
	if err != nil {
		return nil, err
	}
	candidate := blobCandidate{dataKey: dataKey, objectID: opened.envelope.objectID, noncePrefix: opened.envelope.noncePrefix}
	defer candidate.wipe()
	source, err := r.blobs.Open(ctx, opened.object)
	if err != nil {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "object-open", err)
	}
	reader, err := newPPABLOB1Reader(ctx, source, ref.account, &candidate, opened.envelope)
	if err != nil {
		return nil, err
	}
	returned = true
	return &trackedAttachmentReader{AttachmentReader: reader, finish: finish}, nil
}

type trackedAttachmentReader struct {
	AttachmentReader
	finish func()
	once   sync.Once
}

func (r *trackedAttachmentReader) Close() error {
	if r == nil {
		return nil
	}
	var err error
	if r.AttachmentReader != nil {
		err = r.AttachmentReader.Close()
	}
	r.once.Do(func() {
		if r.finish != nil {
			r.finish()
		}
	})
	return err
}

func (r *Repository) verifyObject(ctx context.Context, account identity.AccountID, object StoredObject, candidate *blobCandidate, envelope blobEnvelope) error {
	source, err := r.blobs.Open(ctx, object)
	if err != nil {
		return sanitizeAttachmentDependency(ErrUnavailable, "readback-open", err)
	}
	reader, err := newPPABLOB1Reader(ctx, source, account, candidate, envelope)
	if err != nil {
		return err
	}
	_, readErr := io.Copy(io.Discard, reader)
	digest, complete := reader.SHA256()
	closeErr := reader.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil || !complete || !constantTimeEqual(digest[:], envelope.plaintextDigest[:]) {
		return ErrCorrupt
	}
	return nil
}

// reconcile converges only durable, fenced lifecycle work. It is called by the
// runtime before readiness and periodically thereafter; it is intentionally
// not part of AttachmentRepository. BlobStore operations happen outside every
// ledger transaction, and the quota/blob row is finalized only after exact
// absence has been checked.
func (r *Repository) reconcile(ctx context.Context) (reconcileResult, error) {
	if err := r.available(ctx); err != nil {
		return reconcileResult{}, err
	}
	maintenance, supported := r.ledger.(attachmentMaintenanceLedger)
	if !supported {
		return reconcileResult{}, ErrUnavailable
	}
	now := r.now().UTC()
	if now.IsZero() {
		return reconcileResult{}, ErrUnavailable
	}
	result := reconcileResult{}
	var outcome error
	publishing, err := maintenance.publishingForReconciliation(ctx, now, attachmentReconcileBatch)
	if err != nil {
		return result, err
	}
	for _, job := range publishing {
		if err := r.reconcilePublishing(ctx, maintenance, job); err != nil {
			return result, err
		}
		result.Published++
	}
	released, err := maintenance.releaseExpiredClaims(ctx, now)
	if err != nil {
		return result, err
	}
	result.ReleasedClaims = released
	verification, err := maintenance.availableForVerification(ctx, attachmentReconcileBatch)
	if err != nil {
		return result, err
	}
	for _, job := range verification {
		verifyErr := r.verifyAvailableBlob(ctx, job)
		if verifyErr == nil {
			continue
		}
		if errors.Is(verifyErr, ErrCorrupt) || errors.Is(verifyErr, ErrNotFound) || errors.Is(verifyErr, ErrConflict) {
			if markErr := maintenance.markCorrupt(ctx, job); markErr != nil {
				if errors.Is(markErr, ErrConflict) {
					continue
				}
				return result, markErr
			}
			result.Corrupt++
			continue
		}
		return result, verifyErr
	}
	corrupt, err := maintenance.hasCorruption(ctx)
	if err != nil {
		return result, err
	}
	if corrupt {
		// Corruption is durable lifecycle evidence, not a successful repair.
		// Available verification excludes already-corrupt rows on later passes,
		// so this check preserves the readiness fence after a restart without
		// repeatedly opening or reading the rejected backend object.
		if result.Corrupt == 0 {
			result.Corrupt = 1
		}
		outcome = preferReconcileError(outcome, ErrCorrupt)
	}
	jobs, err := maintenance.dueDeletes(ctx, now, attachmentReconcileBatch)
	if err != nil {
		return result, err
	}
	managedCleanup, err := maintenance.managedCleanupRequired(ctx)
	if err != nil {
		return result, err
	}
	if managedCleanup > 0 {
		result.CleanupRequired += managedCleanup
		outcome = ErrCleanupRequired
	}
	for _, job := range jobs {
		deleted, cleanup, deleteErr := r.reconcileDelete(ctx, maintenance, job, now)
		if deleted {
			result.Deleted++
		}
		if cleanup {
			result.CleanupRequired++
		}
		outcome = preferReconcileError(outcome, deleteErr)
	}
	managedVisit := func(entry ManagedEntry) error {
		switch entry.kind {
		case managedStage:
			if entry.id == (StageID{}) {
				return ErrCorrupt
			}
			owned, ownerErr := maintenance.stageOwned(ctx, entry.id)
			if ownerErr != nil {
				return ownerErr
			}
			if owned {
				return nil
			}
			if entry.createdAt.IsZero() || now.Before(entry.createdAt.Add(attachmentStageGrace)) {
				result.ManagedRemaining++
				return nil
			}
			if discardErr := r.blobs.Discard(ctx, entry); discardErr != nil {
				return sanitizeAttachmentDependency(ErrUnavailable, "stage-discard", discardErr)
			}
			result.DiscardedStages++
			return nil
		case managedMultipart:
			if entry.id == (StageID{}) || entry.blob == (BlobKey{}) {
				return ErrCorrupt
			}
			owned, ownerErr := maintenance.managedMultipartOwned(ctx, entry.id, entry.blob)
			if ownerErr != nil {
				return ownerErr
			}
			if owned {
				return nil
			}
			if entry.createdAt.IsZero() || now.Before(entry.createdAt.Add(attachmentStageGrace)) {
				result.ManagedRemaining++
				return nil
			}
			if discardErr := r.blobs.Discard(ctx, entry); discardErr != nil {
				return sanitizeAttachmentDependency(ErrUnavailable, "multipart-discard", discardErr)
			}
			result.DiscardedMPUs++
			return nil
		case managedObject:
			return r.reconcileManagedObject(ctx, maintenance, entry, now, &result)
		default:
			return ErrCorrupt
		}
	}
	var managedErr error
	if pager, paged := r.blobs.(managedScanPager); paged {
		scope := pager.managedScanScope()
		cursor, cursorErr := maintenance.managedScanCursor(ctx, scope)
		if cursorErr != nil {
			managedErr = cursorErr
		} else {
			next, pageErr := pager.visitManagedPage(ctx, cursor, attachmentReconcileBatch, managedVisit)
			if pageErr != nil {
				managedErr = pageErr
			} else {
				managedErr = maintenance.advanceManagedScanCursor(ctx, scope, cursor, next)
			}
		}
	} else {
		// BlobStore is frozen and test doubles may only implement its public
		// callback seam. Production adapters implement managedScanPager above;
		// retain a defensive bounded fallback for compatibility with those
		// opaque doubles, never as the production pagination policy.
		var scanned uint64
		managedErr = r.blobs.VisitManaged(ctx, func(entry ManagedEntry) error {
			if scanned >= attachmentReconcileBatch {
				return errManagedReconcileLimit
			}
			scanned++
			return managedVisit(entry)
		})
	}
	if errors.Is(managedErr, errManagedReconcileLimit) {
		result.ManagedIncomplete = true
		managedErr = nil
	}
	if managedErr != nil {
		outcome = preferReconcileError(outcome, managedErr)
	}
	return result, outcome
}

// reconcileManagedObject applies the lost-acknowledgement grace only after
// proving that the exact managed object has no durable lifecycle owner. A
// backend timestamp is never invented: unknown age becomes durable operator
// cleanup evidence, while an overdue exact delete verifies absence first.
func (r *Repository) reconcileManagedObject(ctx context.Context, maintenance attachmentMaintenanceLedger, entry ManagedEntry, now time.Time, result *reconcileResult) error {
	if result == nil {
		return ErrInvalid
	}
	if _, valid := managedObjectBackend(entry.obj); !valid {
		return ErrCorrupt
	}
	owned, err := maintenance.managedObjectOwned(ctx, entry.obj)
	if err != nil {
		return err
	}
	if owned {
		return nil
	}
	if entry.createdAt.IsZero() {
		result.ManagedRemaining++
		recorded, recordErr := maintenance.recordManagedCleanup(ctx, entry)
		if recordErr != nil {
			return recordErr
		}
		if recorded {
			result.CleanupRequired++
		}
		return ErrCleanupRequired
	}
	if now.Before(entry.createdAt.Add(attachmentObjectGrace)) {
		result.ManagedRemaining++
		return nil
	}
	deleteErr := r.blobs.Delete(ctx, entry.obj)
	if deleteErr != nil && !errors.Is(deleteErr, ErrNotFound) {
		if errors.Is(deleteErr, context.Canceled) || errors.Is(deleteErr, context.DeadlineExceeded) {
			return deleteErr
		}
		if errors.Is(deleteErr, ErrConflict) {
			return r.requireManagedObjectCleanup(ctx, maintenance, entry, result)
		}
		return sanitizeAttachmentDependency(ErrUnavailable, "orphan-object-delete", deleteErr)
	}
	_, checkErr := r.blobs.Check(ctx, entry.obj)
	switch {
	case errors.Is(checkErr, ErrNotFound):
		result.DeletedOrphans++
		return nil
	case checkErr == nil, errors.Is(checkErr, ErrConflict):
		return r.requireManagedObjectCleanup(ctx, maintenance, entry, result)
	case errors.Is(checkErr, context.Canceled), errors.Is(checkErr, context.DeadlineExceeded):
		return checkErr
	default:
		return sanitizeAttachmentDependency(ErrUnavailable, "orphan-object-check", checkErr)
	}
}

func (r *Repository) requireManagedObjectCleanup(ctx context.Context, maintenance attachmentMaintenanceLedger, entry ManagedEntry, result *reconcileResult) error {
	recorded, err := maintenance.recordManagedCleanup(ctx, entry)
	if err != nil {
		return err
	}
	if recorded {
		result.CleanupRequired++
	}
	return ErrCleanupRequired
}

// reconcilePublishing converges a durable pre-commit record without touching
// PartSource. It first adopts a deterministic/exact object that may exist
// after a lost response, then resumes a sealed stage only when no object can
// be found. Every candidate completes the same root/wrapper/read-back proof
// used by normal publication before it becomes available.
func (r *Repository) reconcilePublishing(ctx context.Context, maintenance attachmentMaintenanceLedger, job publishingJob) error {
	if job.ref.validate() != nil || job.token == (claimToken{}) || job.hardDeadline.IsZero() || !validPublishingIntent(job.value) {
		return ErrCorrupt
	}
	value := job.value
	object, found, err := r.findPublishedObject(ctx, value)
	if err != nil {
		return err
	}
	if !found {
		stage, resumeErr := r.blobs.Resume(ctx, value.stage)
		if resumeErr != nil {
			if errors.Is(resumeErr, ErrNotFound) {
				// findPublishedObject just proved the exact object absent. With its
				// sealed stage also absent, no backend state remains to authenticate
				// or retry; release the one claim reservation transactionally.
				return maintenance.abandonPublishing(ctx, job)
			}
			return sanitizeAttachmentDependency(ErrUnavailable, "publish-resume", resumeErr)
		}
		object, err = stage.Commit(ctx, value.blob)
		if err != nil {
			if !errors.Is(err, ErrConflict) {
				return sanitizeAttachmentDependency(ErrUnavailable, "publish-commit", err)
			}
			object, found, err = r.findPublishedObject(ctx, value)
			if err != nil {
				return err
			}
			if !found {
				return ErrConflict
			}
		}
	}
	value.object = object
	if !validPublishedObject(value) {
		return ErrCorrupt
	}
	if err := recordPublishedWithContext(ctx, r.ledger, job.ref, job.token, value); err != nil && !errors.Is(err, ErrConflict) {
		return err
	}
	return r.authenticatePublished(ctx, job.ref, job.token, value)
}

func recordPublishedWithContext(ctx context.Context, ledger attachmentLedger, ref AttachmentRef, token claimToken, value publication) error {
	if contextual, ok := ledger.(contextRecordPublishedLedger); ok {
		return contextual.recordPublishedContext(ctx, ref, token, value)
	}
	return ledger.recordPublished(ref, token, value)
}

func (r *Repository) authenticatePublished(ctx context.Context, ref AttachmentRef, token claimToken, value publication) error {
	if err := r.verifyPublishedObject(ctx, ref, value); err != nil {
		return err
	}
	if err := r.ledger.available(ref, token, value); err != nil {
		return err
	}
	r.discardPublishedStage(ctx, value.stage)
	return nil
}

// verifyPublishedObject proves the exact stored receipt matches the durable
// envelope before either normal availability or account-purge deletion can
// act on it. It deliberately performs no ledger transition itself.
func (r *Repository) verifyPublishedObject(ctx context.Context, ref AttachmentRef, value publication) error {
	if !validPublishedObject(value) {
		return ErrCorrupt
	}
	checked, err := r.blobs.Check(ctx, value.object)
	if err != nil {
		return err
	}
	if checked.CiphertextSize() != value.envelope.ciphertextSize {
		return ErrCorrupt
	}
	keys, err := r.ownedSubkeys(ref.account)
	if err != nil {
		return err
	}
	defer wipeAttachmentSubkeys(&keys)
	dataKey, err := unwrapCanonicalDataKey(keys, ref.account, value.blob, value.envelope, value.canonical)
	if err != nil {
		return err
	}
	candidate := blobCandidate{dataKey: dataKey, objectID: value.envelope.objectID, noncePrefix: value.envelope.noncePrefix}
	defer candidate.wipe()
	if err := r.verifyObject(ctx, ref.account, value.object, &candidate, value.envelope); err != nil {
		return err
	}
	return nil
}

func (r *Repository) findPublishedObject(ctx context.Context, value publication) (StoredObject, bool, error) {
	if !validPublishingIntent(value) {
		return StoredObject{}, false, ErrCorrupt
	}
	if value.backend == attachmentBackendFilesystem || value.object.version != "" {
		checked, err := r.blobs.Check(ctx, value.object)
		switch {
		case err == nil:
			if checked.CiphertextSize() != value.envelope.ciphertextSize {
				return StoredObject{}, false, ErrCorrupt
			}
			return value.object, true, nil
		case errors.Is(err, ErrNotFound):
			return StoredObject{}, false, nil
		default:
			return StoredObject{}, false, err
		}
	}
	var candidate StoredObject
	var count uint64
	var scanned uint64
	err := r.blobs.VisitManaged(ctx, func(entry ManagedEntry) error {
		if scanned >= attachmentReconcileBatch {
			return errManagedReconcileLimit
		}
		scanned++
		if entry.kind != managedObject || entry.obj.key != value.blob || entry.obj.ciphertextSize != value.envelope.ciphertextSize {
			return nil
		}
		count++
		if count > 1 {
			return ErrConflict
		}
		candidate = entry.obj
		return nil
	})
	if err != nil {
		if errors.Is(err, errManagedReconcileLimit) {
			return StoredObject{}, false, ErrUnavailable
		}
		return StoredObject{}, false, err
	}
	return candidate, count == 1, nil
}

// purgeAccount is Task 6's bounded physical-purge primitive for the lifecycle
// owner. It fences new reads and hydrations for the account, converts a single
// bounded page of durable owned objects to exact deleting jobs, and proves each
// absence before final quota/row removal. It neither deletes the attachment
// root nor emits an external erasure acknowledgement.
func (r *Repository) purgeAccount(ctx context.Context, account identity.AccountID) (accountPurgeResult, error) {
	if err := ctx.Err(); err != nil {
		return accountPurgeResult{}, err
	}
	if r == nil || account.IsZero() {
		return accountPurgeResult{}, ErrInvalid
	}
	r.mu.Lock()
	if r.closed || !r.maintenanceStarted || r.rootAccount != account {
		r.mu.Unlock()
		return accountPurgeResult{}, ErrClosed
	}
	if r.quiescing[account] {
		r.mu.Unlock()
		return accountPurgeResult{}, ErrUnavailable
	}
	if r.purging == nil {
		r.purging = make(map[identity.AccountID]bool)
	}
	r.purging[account] = true
	works := r.takeAccountActiveLocked(account)
	r.mu.Unlock()
	cancelAttachmentWork(works)
	if err := waitAttachmentWork(ctx, works); err != nil {
		r.recordMaintenanceFailure(err)
		return accountPurgeResult{}, err
	}
	maintenance, supported := r.ledger.(attachmentMaintenanceLedger)
	if !supported {
		return accountPurgeResult{}, ErrUnavailable
	}
	now := r.now().UTC()
	if now.IsZero() {
		return accountPurgeResult{}, ErrUnavailable
	}
	plan, err := maintenance.prepareAccountPurge(ctx, account, now, attachmentReconcileBatch)
	if err != nil {
		return accountPurgeResult{}, err
	}
	result := accountPurgeResult{Remaining: plan.remaining + uint64(len(plan.stages))}
	var outcome error
	publishing, publishingErr := maintenance.publishingForAccountPurge(ctx, account, attachmentReconcileBatch)
	if publishingErr != nil {
		return result, publishingErr
	}
	for _, job := range publishing {
		publishErr := r.purgePublishing(ctx, maintenance, job, now, &result)
		outcome = preferReconcileError(outcome, publishErr)
	}
	for _, job := range plan.jobs {
		deleted, cleanup, jobErr := r.reconcileDelete(ctx, maintenance, job, now)
		if deleted {
			result.Deleted++
			if result.Remaining > 0 {
				result.Remaining--
			}
		}
		if cleanup {
			result.CleanupRequired++
		}
		outcome = preferReconcileError(outcome, jobErr)
	}
	for _, stage := range plan.stages {
		entry, findErr := r.findManagedStage(ctx, stage)
		if findErr != nil {
			if errors.Is(findErr, ErrNotFound) {
				if result.Remaining > 0 {
					result.Remaining--
				}
				continue
			}
			outcome = preferReconcileError(outcome, findErr)
			continue
		}
		if discardErr := r.blobs.Discard(ctx, entry); discardErr != nil && !errors.Is(discardErr, ErrNotFound) {
			outcome = preferReconcileError(outcome, sanitizeAttachmentDependency(ErrUnavailable, "purge-stage-discard", discardErr))
			continue
		}
		result.DiscardedStages++
		if result.Remaining > 0 {
			result.Remaining--
		}
	}
	if outcome != nil {
		return result, outcome
	}
	// Managed object keys intentionally contain no account identity. Exhaust
	// the bounded backend pages from a known scan origin before reporting an
	// account purge result. Every individual adapter call remains capped at 128;
	// context cancellation and a conservative hard page bound stop damaged or
	// adversarial pagination from becoming unbounded work.
	managedResult, managedErr := r.reconcileAllManagedForPurge(ctx, maintenance)
	result.DeletedOrphans += managedResult.DeletedOrphans
	result.DiscardedStages += managedResult.DiscardedStages
	result.DiscardedMPUs += managedResult.DiscardedMPUs
	if managedResult.CleanupRequired > result.CleanupRequired {
		result.CleanupRequired = managedResult.CleanupRequired
	}
	result.Remaining += managedResult.ManagedRemaining
	if managedErr != nil {
		r.recordMaintenanceFailure(managedErr)
		outcome = preferReconcileError(outcome, managedErr)
	}
	return result, outcome
}

// PurgeAccount is the lifecycle-only account erasure seam. It deliberately
// returns closed unless the bounded physical pass proved every managed object,
// version, stage, multipart upload, and durable ledger residue absent. It
// never calls a provider-mail API.
func (r *Repository) PurgeAccount(ctx context.Context, account identity.AccountID) error {
	result, err := r.purgeAccount(ctx, account)
	if err != nil {
		return err
	}
	if result.Remaining != 0 || result.CleanupRequired != 0 {
		return ErrCleanupRequired
	}
	return nil
}

func (r *Repository) reconcileAllManagedForPurge(ctx context.Context, maintenance attachmentMaintenanceLedger) (reconcileResult, error) {
	pager, paged := r.blobs.(managedScanPager)
	if !paged {
		result, err := r.reconcile(ctx)
		if err != nil && !errors.Is(err, ErrCleanupRequired) && !errors.Is(err, ErrCorrupt) {
			return result, err
		}
		if result.ManagedIncomplete || result.ManagedRemaining > 0 {
			return result, ErrCleanupRequired
		}
		if errors.Is(err, ErrCorrupt) && result.Corrupt == 0 {
			return result, err
		}
		return result, errIfCleanupRequired(err)
	}
	scope := pager.managedScanScope()
	cursor, err := maintenance.managedScanCursor(ctx, scope)
	if err != nil {
		return reconcileResult{}, err
	}
	if len(cursor) != 0 {
		if err := maintenance.advanceManagedScanCursor(ctx, scope, cursor, nil); err != nil {
			return reconcileResult{}, err
		}
	}
	var total reconcileResult
	var outcome error
	for page := uint64(0); page < attachmentPurgeMaximumManagedPages; page++ {
		result, reconcileErr := r.reconcile(ctx)
		total.DeletedOrphans += result.DeletedOrphans
		total.DiscardedStages += result.DiscardedStages
		total.DiscardedMPUs += result.DiscardedMPUs
		total.ManagedRemaining += result.ManagedRemaining
		if result.CleanupRequired > total.CleanupRequired {
			total.CleanupRequired = result.CleanupRequired
		}
		if reconcileErr != nil {
			if errors.Is(reconcileErr, ErrCorrupt) && result.Corrupt != 0 {
				// Account-owned publication/deletion transitions may leave a
				// durable corrupt binding until their exact delete is finalized.
				// It is not managed-namespace pagination evidence.
			} else if !errors.Is(reconcileErr, ErrCleanupRequired) {
				return total, reconcileErr
			} else {
				outcome = preferReconcileError(outcome, reconcileErr)
			}
		}
		cursor, err = maintenance.managedScanCursor(ctx, scope)
		if err != nil {
			return total, err
		}
		if len(cursor) == 0 {
			if total.ManagedRemaining > 0 {
				outcome = preferReconcileError(outcome, ErrCleanupRequired)
			}
			return total, outcome
		}
	}
	total.ManagedRemaining++
	return total, ErrCleanupRequired
}

func errIfCleanupRequired(err error) error {
	if errors.Is(err, ErrCleanupRequired) {
		return ErrCleanupRequired
	}
	return nil
}

// purgePublishing gives account erasure a fenced path through the durable
// pre-availability state. It never guesses an S3 version: an exact managed
// receipt becomes an ordinary deleting job, while proven absence plus exact
// stage/MPU cleanup abandons the intent and releases its reservation.
func (r *Repository) purgePublishing(ctx context.Context, maintenance attachmentMaintenanceLedger, job publishingJob, now time.Time, result *accountPurgeResult) error {
	if result == nil || job.ref.validate() != nil || job.token == (claimToken{}) || !validPublishingIntent(job.value) {
		return ErrInvalid
	}
	object, found, err := r.findPublishedObject(ctx, job.value)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		// Any non-cancellation lookup failure is neither an authenticated
		// publication nor absence proof. Keep the publishing intent and
		// reservation fenced, and make the unresolved result visible to
		// readiness/operator cleanup rather than releasing either one.
		recorded, cleanupErr := maintenance.recordPublishingCleanup(ctx, job)
		if cleanupErr != nil {
			return cleanupErr
		}
		if recorded {
			result.CleanupRequired++
		}
		return ErrCleanupRequired
	}
	if found {
		job.value.object = object
		verifyErr := r.verifyPublishedObject(ctx, job.ref, job.value)
		if verifyErr != nil {
			if errors.Is(verifyErr, context.Canceled) || errors.Is(verifyErr, context.DeadlineExceeded) {
				return verifyErr
			}
			cleanupJob, transitionErr := maintenance.preparePurgePublished(ctx, job, now)
			if transitionErr != nil {
				return transitionErr
			}
			if cleanupErr := maintenance.requireCleanup(ctx, cleanupJob); cleanupErr != nil {
				return cleanupErr
			}
			result.CleanupRequired++
			return ErrCleanupRequired
		}
		discardedMPUs, discardErr := r.discardPublishingMPUs(ctx, job.value.blob)
		if discardErr != nil {
			return discardErr
		}
		result.DiscardedMPUs += discardedMPUs
		deleteJob, transitionErr := maintenance.preparePurgePublished(ctx, job, now)
		if transitionErr != nil {
			return transitionErr
		}
		deleted, cleanup, deleteErr := r.reconcileDelete(ctx, maintenance, deleteJob, now)
		if deleted {
			result.Deleted++
			if result.Remaining > 0 {
				result.Remaining--
			}
			// An S3 commit retains its sealed local stage until the exact object
			// has been durably removed and absence proven by reconcileDelete.
			// Never discard this receipt on a failed/ambiguous deletion path.
			if discarded, stageErr := r.discardPurgePublishedStage(ctx, job.value.stage); stageErr != nil {
				return stageErr
			} else if discarded {
				result.DiscardedStages++
			}
		}
		if cleanup {
			result.CleanupRequired++
		}
		return deleteErr
	}
	entry, stageErr := r.findManagedStage(ctx, job.value.stage)
	if stageErr == nil {
		if discardErr := r.blobs.Discard(ctx, entry); discardErr != nil && !errors.Is(discardErr, ErrNotFound) {
			return sanitizeAttachmentDependency(ErrUnavailable, "purge-publishing-stage", discardErr)
		}
		result.DiscardedStages++
	} else if !errors.Is(stageErr, ErrNotFound) {
		return stageErr
	}
	discardedMPUs, multipartErr := r.discardPublishingMPUs(ctx, job.value.blob)
	if multipartErr != nil {
		return multipartErr
	}
	result.DiscardedMPUs += discardedMPUs
	if abandonErr := maintenance.abandonPublishing(ctx, job); abandonErr != nil {
		return abandonErr
	}
	if result.Remaining > 0 {
		result.Remaining--
	}
	return nil
}

func (r *Repository) discardPurgePublishedStage(ctx context.Context, stage StageID) (bool, error) {
	entry, findErr := r.findManagedStage(ctx, stage)
	if errors.Is(findErr, ErrNotFound) {
		return false, nil
	}
	if findErr != nil {
		return false, findErr
	}
	if discardErr := r.blobs.Discard(ctx, entry); discardErr != nil && !errors.Is(discardErr, ErrNotFound) {
		return false, sanitizeAttachmentDependency(ErrUnavailable, "purge-published-stage", discardErr)
	}
	return true, nil
}

func (r *Repository) discardPublishingMPUs(ctx context.Context, blob BlobKey) (uint64, error) {
	if blob == (BlobKey{}) {
		return 0, ErrInvalid
	}
	var discarded uint64
	var scanned uint64
	err := r.blobs.VisitManaged(ctx, func(entry ManagedEntry) error {
		if scanned >= attachmentReconcileBatch {
			return errManagedReconcileLimit
		}
		scanned++
		if entry.kind != managedMultipart || entry.blob != blob {
			return nil
		}
		if err := r.blobs.Discard(ctx, entry); err != nil && !errors.Is(err, ErrNotFound) {
			return sanitizeAttachmentDependency(ErrUnavailable, "purge-multipart-discard", err)
		}
		discarded++
		return nil
	})
	if errors.Is(err, errManagedReconcileLimit) {
		return discarded, ErrUnavailable
	}
	return discarded, err
}

func (r *Repository) findManagedStage(ctx context.Context, stage StageID) (ManagedEntry, error) {
	if stage == (StageID{}) {
		return ManagedEntry{}, ErrInvalid
	}
	var found ManagedEntry
	var scanned uint64
	err := r.blobs.VisitManaged(ctx, func(entry ManagedEntry) error {
		if scanned >= attachmentReconcileBatch {
			return errManagedReconcileLimit
		}
		scanned++
		if entry.kind != managedStage || entry.id != stage {
			return nil
		}
		found = entry
		return errManagedStageFound
	})
	if errors.Is(err, errManagedStageFound) {
		return found, nil
	}
	if errors.Is(err, errManagedReconcileLimit) {
		return ManagedEntry{}, ErrUnavailable
	}
	if err != nil {
		return ManagedEntry{}, err
	}
	return ManagedEntry{}, ErrNotFound
}

func (r *Repository) verifyAvailableBlob(ctx context.Context, job verificationJob) error {
	if job.account.IsZero() || job.value.blob == (BlobKey{}) || job.value.object.key != job.value.blob || !job.value.envelope.valid() || job.value.object.ciphertextSize != job.value.envelope.ciphertextSize {
		return ErrCorrupt
	}
	keys, err := r.ownedSubkeys(job.account)
	if err != nil {
		return err
	}
	defer wipeAttachmentSubkeys(&keys)
	dataKey, err := unwrapCanonicalDataKey(keys, job.account, job.value.blob, job.value.envelope, job.value.canonical)
	if err != nil {
		return err
	}
	candidate := blobCandidate{dataKey: dataKey, objectID: job.value.envelope.objectID, noncePrefix: job.value.envelope.noncePrefix}
	defer candidate.wipe()
	checked, err := r.blobs.Check(ctx, job.value.object)
	if err != nil {
		return err
	}
	if checked.CiphertextSize() != job.value.envelope.ciphertextSize {
		return ErrCorrupt
	}
	return r.verifyObject(ctx, job.account, job.value.object, &candidate, job.value.envelope)
}

func (r *Repository) reconcileDelete(ctx context.Context, maintenance attachmentMaintenanceLedger, job deletionJob, now time.Time) (deleted bool, cleanup bool, resultErr error) {
	if job.account.IsZero() || job.blob == (BlobKey{}) || job.object.key != job.blob || job.plaintextSize > maxAttachmentBytes || job.deleteAfter.IsZero() || job.hardDeadline.IsZero() || job.deleteAfter.After(job.hardDeadline) {
		return false, false, ErrCorrupt
	}
	deleteErr := r.blobs.Delete(ctx, job.object)
	// A transport failure can arrive after an exact backend delete committed.
	// Probe the recorded receipt before retaining quota as though the object
	// still existed; only an exact absence proof may finalize the SQL receipt.
	if deleteErr != nil && !errors.Is(deleteErr, context.Canceled) && !errors.Is(deleteErr, context.DeadlineExceeded) && !errors.Is(deleteErr, ErrConflict) {
		if _, checkErr := r.blobs.Check(ctx, job.object); errors.Is(checkErr, ErrNotFound) {
			if finishErr := maintenance.finishDelete(ctx, job); finishErr != nil {
				return false, false, finishErr
			}
			return true, false, nil
		}
	}
	if deleteErr == nil {
		_, checkErr := r.blobs.Check(ctx, job.object)
		switch {
		case errors.Is(checkErr, ErrNotFound):
			if finishErr := maintenance.finishDelete(ctx, job); finishErr != nil {
				return false, false, finishErr
			}
			return true, false, nil
		case checkErr == nil:
			deleteErr = ErrUnavailable
		case errors.Is(checkErr, context.Canceled), errors.Is(checkErr, context.DeadlineExceeded):
			return false, false, checkErr
		default:
			deleteErr = checkErr
		}
	}
	if errors.Is(deleteErr, context.Canceled) || errors.Is(deleteErr, context.DeadlineExceeded) {
		return false, false, deleteErr
	}
	// A version mismatch is never safe to retry as a generic delete: the
	// backend cannot prove that this node still owns the exact object.
	if errors.Is(deleteErr, ErrConflict) || !now.Before(job.hardDeadline) {
		if cleanupErr := maintenance.requireCleanup(ctx, job); cleanupErr != nil {
			return false, false, cleanupErr
		}
		return false, true, ErrCleanupRequired
	}
	return false, false, sanitizeAttachmentDependency(ErrUnavailable, "object-delete", deleteErr)
}

func preferReconcileError(current, candidate error) error {
	if candidate == nil {
		return current
	}
	if current == nil || errors.Is(candidate, ErrCleanupRequired) || errors.Is(candidate, context.Canceled) || errors.Is(candidate, context.DeadlineExceeded) {
		return candidate
	}
	return current
}

func (r *Repository) adoptAvailableBlob(ctx context.Context, ref AttachmentRef, claim hydrationClaim, keys attachmentSubkeys, blob BlobKey, expected blobEnvelope, existing storedBlob) error {
	if existing.blob != blob || existing.object.key != blob || !existing.envelope.valid() || existing.object.ciphertextSize != existing.envelope.ciphertextSize ||
		existing.envelope.plaintextSize != expected.plaintextSize ||
		!constantTimeEqual(existing.envelope.plaintextDigest[:], expected.plaintextDigest[:]) {
		return ErrCorrupt
	}
	dataKey, err := unwrapCanonicalDataKey(keys, ref.account, blob, existing.envelope, existing.canonical)
	if err != nil {
		return err
	}
	candidate := blobCandidate{dataKey: dataKey, objectID: existing.envelope.objectID, noncePrefix: existing.envelope.noncePrefix}
	defer candidate.wipe()
	if err := r.verifyObject(ctx, ref.account, existing.object, &candidate, existing.envelope); err != nil {
		return err
	}
	return r.writeWrappers(ref.account, func(wrap wrapKeys) error {
		nonce, err := randomNonce(r.entropy)
		if err != nil {
			return err
		}
		reference, err := wrapReferenceDataKey(wrap, ref, claim.generation, blob, existing.envelope, &candidate, nonce)
		if err != nil {
			return err
		}
		return r.ledger.adopt(ref, claim.token, existing, reference)
	})
}

type blobStageWriter struct{ stage BlobStage }

func (w blobStageWriter) Write(value []byte) (int, error) {
	if w.stage == nil {
		return 0, ErrUnavailable
	}
	return w.stage.Write(value)
}

func mustStageLimit() StageLimit {
	limit, err := NewStageLimit(maxCiphertextBytes)
	if err != nil {
		panic("attachment ciphertext stage limit invariant")
	}
	return limit
}

func attachmentAttemptContext(parent context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return context.WithCancel(parent)
	}
	if callerDeadline, ok := parent.Deadline(); ok && callerDeadline.Before(deadline) {
		return context.WithCancel(parent)
	}
	return context.WithDeadline(parent, deadline)
}

func waitAttachmentClaim(ctx context.Context, leaseUntil time.Time, now func() time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	delay := 25 * time.Millisecond
	if !leaseUntil.IsZero() {
		remaining := leaseUntil.Sub(now())
		if remaining > 0 && remaining < delay {
			delay = remaining
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func randomNonce(entropy io.Reader) ([12]byte, error) {
	var nonce [12]byte
	if _, err := io.ReadFull(entropy, nonce[:]); err != nil {
		return [12]byte{}, ErrUnavailable
	}
	return nonce, nil
}

func randomPublicationToken(entropy io.Reader) ([16]byte, error) {
	var token [16]byte
	if _, err := io.ReadFull(entropy, token[:]); err != nil {
		return [16]byte{}, ErrUnavailable
	}
	return token, nil
}

func wipeAttachmentSubkeys(keys *attachmentSubkeys) {
	if keys == nil {
		return
	}
	wipeBytes(keys.locator[:])
	for _, wrap := range []*wrapKeys{&keys.current, &keys.previous} {
		wipeBytes(wrap.blobWrap[:])
		wipeBytes(wrap.refWrap[:])
		wrap.generation = 0
	}
}

func sanitizeAttachmentDependency(category error, code string, err error) error {
	if err == nil {
		return category
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return sanitized(category, code, err)
}

var _ AttachmentRepository = (*Repository)(nil)
