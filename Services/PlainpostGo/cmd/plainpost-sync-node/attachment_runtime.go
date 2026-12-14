package main

import (
	"context"
	"errors"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// nodeAttachmentLifecycle owns Task 6 production assembly after the Sync
// Runtime has acquired its lifetime lock and constructed provider-session
// owners. This keeps the root-key first-use and backend reconciliation inside
// the same single-process ownership boundary as its PartSource.
type nodeAttachmentLifecycle interface {
	readinessCheck
	Start(context.Context, identity.AccountID, attachment.PartSource) (attachment.AttachmentRepository, error)
	Stop() error
	Close() error
}

// nodeAttachmentPurger is deliberately kept separate from the ordinary
// lifecycle interface.  The normal client assembly only needs Start/Stop;
// erasure is the one account-bound physical operation and must be invoked
// through this narrower, concrete-owner seam.
type nodeAttachmentPurger interface {
	PurgeAccount(context.Context, identity.AccountID) error
}

// attachmentQuiescer is intentionally narrower than AttachmentRepository: the
// backup coordinator may obtain a lifecycle lease but cannot perform any
// attachment operation through this adapter seam.
type attachmentQuiescer interface {
	QuiesceAccount(context.Context, identity.AccountID) (func(), error)
}

type nodeAttachmentPolicy interface {
	attachment.AttachmentRepository
	attachmentQuiescer
	// SetDueWork makes maintenance wake-driven (attachment.Repository.SetDueWork).
	SetDueWork(*duework.Signal)
	StartMaintenance(context.Context, identity.AccountID) error
	Ready(context.Context) error
	Close() error
}

type nodeAttachments struct {
	repository  *nodepostgres.Repository
	secretStore secrets.SecretStore
	config      config.Config
	// tenant is zero in single mode. bindTenant sets it in multi mode: Start
	// and PurgeAccount then accept only contexts of that tenant, since the
	// attachment ledger keeps the context Start receives as its base.
	tenant tenant.ID
	// dueWake is the tenant's duework.Attachments wake (multi mode): the
	// policy's maintenance then waits for it instead of passing every few
	// minutes. Nil in single mode.
	dueWake *duework.Signal

	mu       sync.Mutex
	closed   bool
	closing  bool
	started  bool
	stopping bool
	startErr error
	backend  nodeAttachmentBackend
	policy   nodeAttachmentPolicy
	quiescer attachmentQuiescer
	account  identity.AccountID

	quiesceActive bool
	quiesceDone   chan struct{}
	purgeActive   bool
	purgeDone     chan struct{}

	initializing   bool
	initDone       chan struct{}
	backendFactory func(context.Context, config.Config) (nodeAttachmentBackend, error)
	policyFactory  func(context.Context, *nodepostgres.Repository, secrets.SecretStore, attachment.PartSource, attachment.BlobStore, uint64) (nodeAttachmentPolicy, error)
}

// installationAttachmentBackend is the single-mode backend factory: the
// installation namespace keeps today's object layout.
func installationAttachmentBackend(ctx context.Context, cfg config.Config) (nodeAttachmentBackend, error) {
	return openNodeAttachmentBackend(ctx, cfg, attachment.InstallationNamespace)
}

// bindTenant makes the lifecycle one tenant's (multi mode): its backend
// opens inside attachment.TenantNamespace(id), so the tenant's reconcile and
// orphan cleanup never list or delete another tenant's objects, and Start and
// PurgeAccount refuse a context of another tenant or none.
func (lifecycle *nodeAttachments) bindTenant(id tenant.ID) {
	lifecycle.tenant = id
	lifecycle.backendFactory = func(ctx context.Context, cfg config.Config) (nodeAttachmentBackend, error) {
		return openNodeAttachmentBackend(ctx, cfg, attachment.TenantNamespace(id))
	}
}

// requireTenant accepts ctx only when its tenant is the lifecycle's: none in
// single mode, the bound tenant in multi mode.
func (lifecycle *nodeAttachments) requireTenant(ctx context.Context) error {
	id, _ := tenant.IDFrom(ctx)
	if id != lifecycle.tenant {
		return tenant.ErrTenantMismatch
	}
	return nil
}

func newNodeAttachments(repository *nodepostgres.Repository, store secrets.SecretStore, cfg config.Config) *nodeAttachments {
	return &nodeAttachments{repository: repository, secretStore: store, config: cfg, backendFactory: installationAttachmentBackend, policyFactory: func(ctx context.Context, repository *nodepostgres.Repository, store secrets.SecretStore, source attachment.PartSource, blobs attachment.BlobStore, quota uint64) (nodeAttachmentPolicy, error) {
		return repository.NewAttachmentRepository(ctx, store, source, blobs, quota)
	}}
}

func (lifecycle *nodeAttachments) Start(ctx context.Context, account identity.AccountID, source attachment.PartSource) (attachment.AttachmentRepository, error) {
	if lifecycle == nil || ctx == nil || account.IsZero() || source == nil {
		return nil, errors.New("node attachment lifecycle is unavailable")
	}
	if err := lifecycle.requireTenant(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lifecycle.mu.Lock()
	if lifecycle.closed || lifecycle.closing || lifecycle.stopping {
		lifecycle.mu.Unlock()
		return nil, errors.New("node attachment lifecycle is closed")
	}
	if lifecycle.started || lifecycle.initializing {
		lifecycle.mu.Unlock()
		return nil, errors.New("node attachment lifecycle is already started")
	}
	lifecycle.initializing = true
	initDone := make(chan struct{})
	lifecycle.initDone = initDone
	lifecycle.mu.Unlock()

	backendFactory := lifecycle.backendFactory
	if backendFactory == nil {
		backendFactory = installationAttachmentBackend
	}
	backend, err := backendFactory(ctx, lifecycle.config)
	if err != nil {
		lifecycle.finishStart(initDone)
		lifecycle.recordStartFailure(err)
		return nil, err
	}
	policyFactory := lifecycle.policyFactory
	if policyFactory == nil {
		policyFactory = func(ctx context.Context, repository *nodepostgres.Repository, store secrets.SecretStore, source attachment.PartSource, blobs attachment.BlobStore, quota uint64) (nodeAttachmentPolicy, error) {
			return repository.NewAttachmentRepository(ctx, store, source, blobs, quota)
		}
	}
	policy, err := policyFactory(ctx, lifecycle.repository, lifecycle.secretStore, source, backend.store, lifecycle.config.AttachmentQuotaBytes)
	if err == nil {
		policy.SetDueWork(lifecycle.dueWake)
		err = policy.StartMaintenance(ctx, account)
	}
	if err != nil {
		if policy != nil {
			_ = policy.Close()
		}
		if backend.close != nil {
			_ = backend.close.Close()
		}
		lifecycle.finishStart(initDone)
		lifecycle.recordStartFailure(err)
		return nil, err
	}

	lifecycle.mu.Lock()
	if lifecycle.closed || lifecycle.closing || lifecycle.stopping {
		lifecycle.finishStartLocked(initDone)
		lifecycle.mu.Unlock()
		_ = policy.Close()
		if backend.close != nil {
			_ = backend.close.Close()
		}
		return nil, errors.New("node attachment lifecycle is closed")
	}
	lifecycle.started = true
	lifecycle.backend = backend
	lifecycle.policy = policy
	lifecycle.quiescer = policy
	lifecycle.account = account
	lifecycle.startErr = nil
	lifecycle.finishStartLocked(initDone)
	lifecycle.mu.Unlock()
	return policy, nil
}

func (lifecycle *nodeAttachments) finishStart(done chan struct{}) {
	lifecycle.mu.Lock()
	lifecycle.finishStartLocked(done)
	lifecycle.mu.Unlock()
}
func (lifecycle *nodeAttachments) finishStartLocked(done chan struct{}) {
	if lifecycle.initDone == done {
		lifecycle.initializing = false
		lifecycle.initDone = nil
		close(done)
	}
}

// Quiesce exposes only the started account's attachment ownership lease for a
// later backup coordinator; main deliberately does not assemble that path.
func (lifecycle *nodeAttachments) Quiesce(ctx context.Context) (func(), error) {
	if lifecycle == nil || ctx == nil {
		return nil, errors.New("node attachment lifecycle is unavailable")
	}
	lifecycle.mu.Lock()
	closed, closing, stopping, started, quiescing, policy, account := lifecycle.closed, lifecycle.closing, lifecycle.stopping, lifecycle.started, lifecycle.quiesceActive, lifecycle.quiescer, lifecycle.account
	if closed || closing || stopping || !started || quiescing || policy == nil || account.IsZero() {
		lifecycle.mu.Unlock()
		return nil, errors.New("node attachment lifecycle is not initialized")
	}
	done := make(chan struct{})
	lifecycle.quiesceActive, lifecycle.quiesceDone = true, done
	lifecycle.mu.Unlock()
	release, err := policy.QuiesceAccount(ctx, account)
	if err != nil || release == nil {
		lifecycle.finishQuiesce(done)
		if err != nil {
			return nil, err
		}
		return nil, errors.New("node attachment lifecycle returned an invalid lease")
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			release()
			lifecycle.finishQuiesce(done)
		})
	}, nil
}

func (lifecycle *nodeAttachments) finishQuiesce(done chan struct{}) {
	lifecycle.mu.Lock()
	if lifecycle.quiesceDone == done {
		lifecycle.quiesceActive, lifecycle.quiesceDone = false, nil
		close(done)
	}
	lifecycle.mu.Unlock()
}

func (lifecycle *nodeAttachments) recordStartFailure(err error) {
	if lifecycle == nil || err == nil {
		return
	}
	lifecycle.mu.Lock()
	if !lifecycle.closed {
		lifecycle.startErr = err
	}
	lifecycle.mu.Unlock()
}

func (lifecycle *nodeAttachments) Ready(ctx context.Context) error {
	if lifecycle == nil || ctx == nil {
		return errors.New("node attachment lifecycle is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	lifecycle.mu.Lock()
	closed, closing, started, stopping, startErr, backend, policy := lifecycle.closed, lifecycle.closing, lifecycle.started, lifecycle.stopping, lifecycle.startErr, lifecycle.backend, lifecycle.policy
	lifecycle.mu.Unlock()
	if closed || closing || stopping {
		return errors.New("node attachment lifecycle is closed")
	}
	if !started || policy == nil || backend.store == nil {
		if startErr != nil {
			return startErr
		}
		return errors.New("node attachment lifecycle is not initialized")
	}
	if err := backend.Ready(ctx); err != nil {
		return err
	}
	return policy.Ready(ctx)
}

func (lifecycle *nodeAttachments) Close() error {
	if lifecycle == nil {
		return nil
	}
	lifecycle.mu.Lock()
	if lifecycle.closed {
		lifecycle.mu.Unlock()
		return nil
	}
	if lifecycle.closing {
		lifecycle.mu.Unlock()
		return errors.New("node attachment lifecycle is closing")
	}
	lifecycle.closing = true
	lifecycle.mu.Unlock()
	result := lifecycle.Stop()
	if result != nil {
		lifecycle.mu.Lock()
		lifecycle.closing = false
		lifecycle.mu.Unlock()
		return result
	}
	lifecycle.mu.Lock()
	backend := lifecycle.backend
	lifecycle.mu.Unlock()
	if backend.close != nil {
		if err := backend.close.Close(); err != nil && result == nil {
			result = err
		}
	}
	lifecycle.mu.Lock()
	if result == nil {
		lifecycle.closed = true
		lifecycle.backend = nodeAttachmentBackend{}
	}
	lifecycle.closing = false
	lifecycle.mu.Unlock()
	return result
}

// Stop closes the policy first, which cancels tracked hydration/open-reader
// work while provider SessionOwners are still alive. The coordinator waits for
// Runtime.Run next, and only then Close releases the backend descriptors.
func (lifecycle *nodeAttachments) Stop() error {
	if lifecycle == nil {
		return nil
	}
	lifecycle.mu.Lock()
	lifecycle.stopping = true
	done := lifecycle.quiesceDone
	purgeDone := lifecycle.purgeDone
	initializing := lifecycle.initDone
	lifecycle.mu.Unlock()
	if done != nil {
		<-done
	}
	if initializing != nil {
		<-initializing
	}
	if purgeDone != nil {
		<-purgeDone
	}
	lifecycle.mu.Lock()
	policy := lifecycle.policy
	lifecycle.mu.Unlock()
	if policy != nil {
		if err := policy.Close(); err != nil {
			return err
		}
		lifecycle.mu.Lock()
		if lifecycle.policy == policy {
			lifecycle.policy = nil
			lifecycle.quiescer = nil
			lifecycle.account = identity.AccountID{}
		}
		lifecycle.mu.Unlock()
	}
	return nil
}

// PurgeAccount delegates only to the started account's attachment repository.
// It serializes with Stop/Close, rejects a caller-selected foreign account,
// and never exposes the backend or its object namespace to the caller.
func (lifecycle *nodeAttachments) PurgeAccount(ctx context.Context, account identity.AccountID) error {
	if lifecycle == nil || ctx == nil || account.IsZero() {
		return errors.New("node attachment purge is unavailable")
	}
	if err := lifecycle.requireTenant(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	lifecycle.mu.Lock()
	if lifecycle.closed || lifecycle.stopping || lifecycle.purgeActive || (lifecycle.started && lifecycle.account != account) {
		lifecycle.mu.Unlock()
		return errors.New("node attachment purge is unavailable")
	}
	policy, done := lifecycle.policy, make(chan struct{})
	lifecycle.purgeActive, lifecycle.purgeDone = true, done
	lifecycle.mu.Unlock()
	defer func() {
		lifecycle.mu.Lock()
		if lifecycle.purgeDone == done {
			lifecycle.purgeActive, lifecycle.purgeDone = false, nil
			close(done)
		}
		lifecycle.mu.Unlock()
	}()
	// Startup recovery may run before the provider runtime has acquired its
	// PartSource. The physical purge needs only the authenticated attachment
	// ledger and backend, so initialize the same policy in maintenance mode with
	// a source that can never fetch provider mail. A clean startup never takes
	// this path because the saga does not call Purge without an erase record.
	if policy == nil {
		var err error
		_, err = lifecycle.Start(ctx, account, maintenancePartSource{})
		if err != nil {
			return err
		}
		lifecycle.mu.Lock()
		policy = lifecycle.policy
		lifecycle.mu.Unlock()
	}
	lifecycle.mu.Lock()
	if lifecycle.account != account || policy == nil {
		lifecycle.mu.Unlock()
		return errors.New("node attachment purge is unavailable")
	}
	lifecycle.mu.Unlock()
	purger, ok := policy.(interface {
		PurgeAccount(context.Context, identity.AccountID) error
	})
	if !ok {
		return errors.New("node attachment purge owner is unavailable")
	}
	return purger.PurgeAccount(ctx, account)
}

// maintenancePartSource is intentionally incapable of reaching a provider.
// It exists only so the attachment repository can establish its account root
// and resume durable physical cleanup before normal runtime bootstrap.
type maintenancePartSource struct{}

func (maintenancePartSource) FetchPart(context.Context, identity.LogicalMailboxID, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("provider source is unavailable during maintenance")
}
