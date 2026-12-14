// Package tenanterase is the multi-mode Node's per-tenant erase saga. A
// tenant's erase receipt (node_tenant_erasures, written by
// Repository.RequestTenantErase with the tenant's move to erasing) moves
// through five phases, each reached only once its work is done:
//
//	requested         the receipt exists; the tenant is erasing
//	workers_stopped   no process holds the tenant's runtime lease
//	provider_drained  snoozed mail is back in the Inbox, pending scheduled
//	                  sends are saved to Drafts, the queued provider actions
//	                  ran and every Calendar refresh token is revoked (or the
//	                  provider deadline passed)
//	key_destroyed     the tenant's data key is destroyed (the destroyer says
//	                  so)
//	purged            the tenant's objects and every database row are gone
//
// The receipt stays as the tenant's tombstone. One process works on one
// erase at a time, under a fenced claim, so a process that lost its claim
// never destroys or purges after another took over: the purge renews the
// claim on a heartbeat while it runs and stops as soon as a renewal finds the
// claim gone, and its last, database step runs only right after a renewal. The saga never logs a
// tenant ID at Info or above.
package tenanterase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

const (
	// DefaultEvery is how often Run ticks.
	DefaultEvery = 5 * time.Second
	// DefaultClaimTTL is how long one claim lasts; every tick renews it.
	DefaultClaimTTL = 2 * time.Minute
	// KeyOverdueAfter is how long after the provider deadline a destroyer
	// that is still not done raises the overdue gauge (stage "key").
	KeyOverdueAfter = time.Hour
)

// KeyDestroyer destroys a tenant's data key for the saga. done is true only
// once the key is gone for good; until then the saga retries every tick.
type KeyDestroyer interface {
	DestroyTenantKey(ctx context.Context, id tenant.ID) (done bool, err error)
}

// NodeKeyDestroyer destroys the key through the Node's own provider: done
// once Destroy returns nil (it then also drops the cached copy). Any error
// is not done and is retried at the next tick; tenantkeys.ErrDestroyed (from
// any call) is never taken as proof the key is gone.
func NodeKeyDestroyer(keys tenantkeys.Provider) KeyDestroyer {
	return nodeKeyDestroyer{keys: keys}
}

type nodeKeyDestroyer struct{ keys tenantkeys.Provider }

func (d nodeKeyDestroyer) DestroyTenantKey(ctx context.Context, id tenant.ID) (bool, error) {
	if d.keys == nil {
		return false, errors.New("tenant key destroyer: no key provider")
	}
	if err := d.keys.Destroy(ctx, id); err != nil {
		return false, err
	}
	d.keys.Forget(id)
	return true, nil
}

// transitKeyChecker is the OpenBao provider's Transit key existence check.
type transitKeyChecker interface {
	TransitKeyExists(ctx context.Context, id tenant.ID) (bool, error)
}

// ExternalKeyDestroyer is PLAINPOST_NODE_TENANT_KEY_DESTROYER=external: an
// operator-side destroyer deletes the tenant's Transit key, and Sync Control
// confirms it (POST …/key-destroyed). It is done only when the receipt holds
// that confirmation AND the provider's TransitKeyExists answers (false, nil);
// then it marks the tenant's key row destroyed (every process drops its
// cached copy within tenantkeys.DestroyedRecheck) and forgets the key here.
// A missing Transit key alone (a wrong mount answers 404 too) never counts,
// nor does tenantkeys.ErrDestroyed from a DataKey; a confirmation while the
// key still exists is not done, logged with a fixed code.
func ExternalKeyDestroyer(keys tenantkeys.Provider, repository *nodepostgres.Repository) KeyDestroyer {
	return externalKeyDestroyer{keys: keys, repository: repository, now: time.Now}
}

type externalKeyDestroyer struct {
	keys       tenantkeys.Provider
	repository *nodepostgres.Repository
	now        func() time.Time
}

func (d externalKeyDestroyer) DestroyTenantKey(ctx context.Context, id tenant.ID) (bool, error) {
	if d.keys == nil || d.repository == nil {
		return false, errors.New("tenant key destroyer: not configured")
	}
	erasure, found, err := d.repository.TenantErasure(ctx, id)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nodepostgres.ErrTenantNotFound
	}
	if erasure.KeyDestroyConfirmedAt == nil {
		return false, nil
	}
	checker, ok := d.keys.(transitKeyChecker)
	if !ok {
		return false, fmt.Errorf("tenant key destroyer: the key provider cannot check Transit keys: %w", tenantkeys.ErrUnsupported)
	}
	exists, err := checker.TransitKeyExists(ctx, id)
	if err != nil {
		return false, err
	}
	if exists {
		slog.Warn("tenant erase: key destruction confirmed while the Transit key still exists", "code", "tenant_erase_key_still_exists")
		return false, nil
	}
	if err := d.repository.MarkTenantKeyDestroyed(tenant.WithID(ctx, id), d.now()); err != nil {
		return false, err
	}
	d.keys.Forget(id)
	return true, nil
}

// directoryCache is the process's tenant directory cache.
type directoryCache interface {
	Forget(id tenant.ID)
}

// Saga runs tenant erases (multi mode).
type Saga struct {
	Repository *nodepostgres.Repository
	Keys       tenantkeys.Provider
	Destroyer  KeyDestroyer
	// Opener opens the erase's provider sessions (a *provider.Opener).
	Opener SessionOpener
	// SecretStore opens a tenant's secret store under its data key.
	SecretStore func(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error)
	// Blobs opens a tenant's attachment store in its own namespace
	// (attachment.TenantNamespace(id)); the saga closes it when it is an
	// io.Closer.
	Blobs func(ctx context.Context, id tenant.ID) (attachment.BlobStore, error)
	// HTTP is the client Calendar token revocation uses.
	HTTP *http.Client
	// Holder names this process in the erase claims.
	Holder string
	Now    func() time.Time
	// Directory, when set, drops a tenant's cached directory entries after
	// its purge, so a cached record never outlives its rows here.
	Directory directoryCache
	// Every and ClaimTTL default to DefaultEvery and DefaultClaimTTL.
	Every    time.Duration
	ClaimTTL time.Duration

	mu    sync.Mutex
	drain *drain

	keyOverdue   atomic.Int64
	purgeOverdue atomic.Int64
}

func (s *Saga) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Saga) claimTTL() time.Duration {
	if s.ClaimTTL > 0 {
		return s.ClaimTTL
	}
	return DefaultClaimTTL
}

func (s *Saga) openSecretStore(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error) {
	if s.SecretStore == nil {
		return nil, errors.New("tenant erase: no secret store")
	}
	return s.SecretStore(ctx, id)
}

// Run ticks every Every until ctx ends: one erase at a time per process.
func (s *Saga) Run(ctx context.Context) error {
	every := s.Every
	if every <= 0 {
		every = DefaultEvery
	}
	defer s.closeDrain()
	for {
		if _, err := s.RunOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("tenant erase tick failed", "code", "tenant_erase_tick_failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(every):
		}
	}
}

func (s *Saga) closeDrain() {
	s.mu.Lock()
	d := s.drain
	s.drain = nil
	s.mu.Unlock()
	d.close()
}

// RunOnce claims an erase (the one worked least recently) and runs it from
// its stored phase as far as it goes this tick, advancing each phase whose
// work is done, then releases the claim, so erases take turns: one that
// cannot move on never blocks the others. worked reports whether there was
// an erase to work on.
func (s *Saga) RunOnce(ctx context.Context) (bool, error) {
	if s.Repository == nil || s.Destroyer == nil || s.Holder == "" {
		return false, errors.New("tenant erase saga is not configured")
	}
	defer s.refreshOverdue(ctx)
	erasure, claimed, err := s.Repository.ClaimTenantErase(ctx, s.Holder, s.claimTTL())
	if err != nil {
		return false, err
	}
	if !claimed {
		s.closeDrain()
		return false, nil
	}
	s.mu.Lock()
	if s.drain != nil && s.drain.tenant != erasure.Tenant {
		previous := s.drain
		s.drain = nil
		s.mu.Unlock()
		previous.close()
		s.mu.Lock()
	}
	s.mu.Unlock()
	err = s.run(ctx, &erasure)
	if erasure.Phase != nodepostgres.TenantErasePurged {
		// The purge ends the claim itself; any other tick gives it back.
		if releaseErr := s.Repository.ReleaseTenantErase(context.WithoutCancel(ctx), s.Holder, erasure); releaseErr != nil {
			slog.Warn("tenant erase: the claim was not released; it lapses", "code", "tenant_erase_release_failed")
		}
	}
	if errors.Is(err, nodepostgres.ErrEraseClaimLost) {
		// Another holder took the erase over: nothing more here.
		s.closeDrain()
		return true, nil
	}
	return true, err
}

// renew stores e's report and extends the claim; ErrEraseClaimLost when it
// moved on.
func (s *Saga) renew(ctx context.Context, e *nodepostgres.TenantErasure, report nodepostgres.EraseReport) error {
	if err := s.advance(ctx, e, e.Phase, report); err != nil {
		return err
	}
	return s.Repository.RenewTenantErase(ctx, s.Holder, *e, s.claimTTL())
}

// run advances e from its stored phase until a phase's work is not done.
func (s *Saga) run(ctx context.Context, e *nodepostgres.TenantErasure) error {
	for {
		switch e.Phase {
		case nodepostgres.TenantEraseRequested:
			_, held, err := s.Repository.TenantRuntimeHolder(ctx, e.Tenant)
			if err != nil {
				return err
			}
			if held {
				// A process still runs the tenant: its lease lapses, or it
				// releases it once its runtime stopped.
				return nil
			}
		case nodepostgres.TenantEraseWorkersStopped:
			done, err := s.provider(ctx, e)
			if err != nil || !done {
				return err
			}
		case nodepostgres.TenantEraseProviderDrained:
			// The key goes only while this holder still holds the erase.
			if err := s.renew(ctx, e, e.Report); err != nil {
				return err
			}
			done, err := s.Destroyer.DestroyTenantKey(ctx, e.Tenant)
			if err != nil {
				slog.Warn("tenant erase: the key is not destroyed yet; retrying", "code", "tenant_erase_key_destroy_pending")
				return nil
			}
			if !done {
				return nil
			}
		case nodepostgres.TenantEraseKeyDestroyed:
			// The purge too, and the claim is extended for it and kept on a
			// heartbeat while it runs.
			if err := s.renew(ctx, e, e.Report); err != nil {
				return err
			}
			if err := s.purgeHoldingClaim(ctx, e); err != nil {
				if errors.Is(err, nodepostgres.ErrEraseClaimLost) {
					return err
				}
				stage, class := purgeFailure(err)
				slog.Warn("tenant erase: the purge is not finished yet; retrying", "code", "tenant_erase_purge_pending", "stage", stage, "class", class)
				return nil
			}
		default:
			return nil
		}
		next, ok := e.Phase.Next()
		if !ok {
			return nil
		}
		if err := s.advance(ctx, e, next, e.Report); err != nil {
			return err
		}
	}
}

func (s *Saga) advance(ctx context.Context, e *nodepostgres.TenantErasure, to nodepostgres.TenantErasePhase, report nodepostgres.EraseReport) error {
	if err := s.Repository.AdvanceTenantErase(ctx, s.Holder, *e, to, report, s.now()); err != nil {
		return err
	}
	e.Phase, e.Report = to, report
	return nil
}

// provider runs one tick of the provider phase and reports whether it is
// over; e.Report is the report so far, stored.
func (s *Saga) provider(ctx context.Context, e *nodepostgres.TenantErasure) (bool, error) {
	s.mu.Lock()
	d := s.drain
	if d == nil || d.tenant != e.Tenant {
		d = newDrain(e.Tenant, e.Report)
		s.drain = d
	}
	// The stored report is the truth: another holder may have added to it.
	d.report = e.Report
	s.mu.Unlock()
	done, err := s.step(ctx, d, e.ProviderDeadline, func(report nodepostgres.EraseReport) error {
		return s.renew(ctx, e, report)
	})
	if err != nil {
		s.closeDrain()
		return false, err
	}
	if !done {
		if err := s.renew(ctx, e, d.report); err != nil {
			return false, err
		}
		return false, nil
	}
	e.Report = d.report
	s.closeDrain()
	return true, nil
}

// purgeHoldingClaim runs the purge while renewing e's claim every
// claimTTL/3, so a purge longer than one claim (a large S3 namespace) keeps it,
// and another process does not take the erase over and purge the same tenant
// in parallel. A renewal that finds the claim gone cancels the purge, which then
// returns ErrEraseClaimLost; the tenant row is deleted only right after one
// more renewal (fence).
func (s *Saga) purgeHoldingClaim(ctx context.Context, e *nodepostgres.TenantErasure) error {
	purgeCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	claim := *e
	renew := func(ctx context.Context) error {
		return s.Repository.RenewTenantErase(ctx, s.Holder, claim, s.claimTTL())
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(max(s.claimTTL()/3, time.Millisecond))
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-purgeCtx.Done():
				return
			case <-ticker.C:
			}
			err := renew(purgeCtx)
			switch {
			case errors.Is(err, nodepostgres.ErrEraseClaimLost):
				cancel(err)
				return
			case err != nil && purgeCtx.Err() == nil:
				slog.Warn("tenant erase: the purge's claim was not renewed; retrying", "code", "tenant_erase_renew_failed")
			}
		}
	}()
	err := s.purge(purgeCtx, e.Tenant, func(ctx context.Context) error {
		if err := renew(ctx); err != nil {
			cancel(err)
			return err
		}
		return nil
	})
	close(stop)
	<-stopped
	if cause := context.Cause(purgeCtx); errors.Is(cause, nodepostgres.ErrEraseClaimLost) {
		slog.Warn("tenant erase: the purge's claim was lost; another process took the erase over", "code", "tenant_erase_purge_claim_lost")
		return cause
	}
	return err
}

// purge deletes the tenant's attachment namespace, then its directory row
// (every tenant row cascades). Each step is idempotent, so a crash between
// them resumes. fence, when set, runs right before the directory row goes and
// stops the purge on an error (the claim was lost).
func (s *Saga) purge(ctx context.Context, id tenant.ID, fence func(context.Context) error) error {
	if s.Blobs == nil {
		return &purgeError{stage: purgeStageOpenStore, err: errors.New("tenant erase: no attachment store")}
	}
	store, err := s.Blobs(ctx, id)
	if err != nil {
		return &purgeError{stage: purgeStageOpenStore, err: err}
	}
	err = store.DeleteNamespace(ctx, attachment.TenantNamespace(id))
	if closer, ok := store.(io.Closer); ok {
		_ = closer.Close()
	}
	if err != nil {
		return &purgeError{stage: purgeStageDeleteNamespace, err: err}
	}
	if fence != nil {
		if err := fence(ctx); err != nil {
			return &purgeError{stage: purgeStageDeleteTenant, err: err}
		}
	}
	if err := s.Repository.DeleteTenant(ctx, id); err != nil {
		return &purgeError{stage: purgeStageDeleteTenant, err: err}
	}
	if s.Directory != nil {
		s.Directory.Forget(id)
	}
	if s.Keys != nil {
		s.Keys.Forget(id)
	}
	return nil
}

const (
	purgeStageOpenStore       = "open_store"
	purgeStageDeleteNamespace = "delete_namespace"
	purgeStageDeleteTenant    = "delete_tenant"
)

// purgeError is a purge failure and the step it failed at.
type purgeError struct {
	stage string
	err   error
}

func (e *purgeError) Error() string { return e.err.Error() }
func (e *purgeError) Unwrap() error { return e.err }

// purgeFailure is a failed purge's step and error class, both from a fixed
// vocabulary: never the error's text, which may name a path, a table or a
// tenant.
func purgeFailure(err error) (stage, class string) {
	stage = "unknown"
	var failure *purgeError
	if errors.As(err, &failure) {
		stage = failure.stage
	}
	var pgError *pgconn.PgError
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		class = "context"
	case errors.Is(err, nodepostgres.ErrTenantNotErasing):
		class = "tenant_not_erasing"
	case errors.Is(err, nodepostgres.ErrDatabaseUnavailable):
		class = "database_unavailable"
	case errors.As(err, &pgError):
		class = "sqlstate_" + sqlstateClass(pgError.Code)
	case errors.Is(err, attachment.ErrInvalid):
		class = "attachment_invalid"
	case errors.Is(err, attachment.ErrNotFound):
		class = "attachment_not_found"
	case errors.Is(err, attachment.ErrConflict):
		class = "attachment_conflict"
	case errors.Is(err, attachment.ErrCorrupt):
		class = "attachment_corrupt"
	case errors.Is(err, attachment.ErrClosed):
		class = "attachment_closed"
	case errors.Is(err, attachment.ErrUnavailable):
		class = "attachment_unavailable"
	default:
		class = "other"
	}
	return stage, class
}

// sqlstateClass is a SQLSTATE when it is five letters or digits, else
// "invalid".
func sqlstateClass(code string) string {
	if len(code) != 5 {
		return "invalid"
	}
	for _, c := range code {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
			return "invalid"
		}
	}
	return code
}

// refreshOverdue reads the overdue erases for the gauge.
func (s *Saga) refreshOverdue(ctx context.Context) {
	key, purge, err := s.Repository.OverdueTenantErasures(ctx, s.now(), KeyOverdueAfter)
	if err != nil {
		return
	}
	s.keyOverdue.Store(int64(key))
	s.purgeOverdue.Store(int64(purge))
}

// Overdue is the gauge plainpost_node_tenant_erase_overdue as of the last
// tick: stage "key", erases whose key is not destroyed KeyOverdueAfter past
// their provider deadline; stage "purge", erases not purged past their purge
// deadline. The counts are the cell's (every process reads the same
// receipts), so every process exports the same value: aggregate the gauge
// across processes with max, never sum.
func (s *Saga) Overdue() (key, purge int) {
	return int(s.keyOverdue.Load()), int(s.purgeOverdue.Load())
}

// Metrics renders the gauge in the Prometheus text format. Its only label
// is the stage, never a tenant.
func (s *Saga) Metrics() []byte {
	key, purge := s.Overdue()
	return fmt.Appendf(nil, "# HELP plainpost_node_tenant_erase_overdue Overdue tenant erases in the cell, by stage; every process reports the same count, so aggregate with max.\n# TYPE plainpost_node_tenant_erase_overdue gauge\nplainpost_node_tenant_erase_overdue{stage=\"key\"} %d\nplainpost_node_tenant_erase_overdue{stage=\"purge\"} %d\n", key, purge)
}
