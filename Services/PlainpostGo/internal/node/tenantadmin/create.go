// Package tenantadmin is the Sync Node's tenant admin API: Sync Control's
// mutual-TLS interface to a multi-mode Node. It creates tenants, reads
// their lifecycle state, pauses, suspends and resumes them, requests their
// erase (which the process's erase saga, package tenanterase, runs), sets,
// reads and clears their scheduled erase (erase_schedule.v1), sets their own
// limits under the cell's (node-admin.tenant-limits.v1), and exports and
// imports them (package tenantexport);
// it never returns mail content, provider identities or account IDs, and
// never logs a tenant ID at Info or above.
package tenantadmin

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantexport"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// Dependencies are the multi-mode process's shared parts the admin API
// works through.
type Dependencies struct {
	Repository *nodepostgres.Repository
	// Directory is the process's tenant directory: a create drops the cached
	// miss for the new origin, so this process serves the tenant at once.
	Directory *nodepostgres.TenantDirectory
	Keys      tenantkeys.Provider
	// SecretStore opens a tenant's secret store under its data key (the
	// process's keyedSecretStoreFactory).
	SecretStore func(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error)
	Now         func() time.Time
	// Exporter exports and imports tenants (the archive routes); without
	// it they answer 503. The erase routes only write the receipt: the
	// process's erase saga (tenanterase.Saga) does the rest.
	Exporter *tenantexport.Exporter
	// Created is told each tenant a create or an import finished (row, key
	// and verifier in place, so its runtime activates on the first try):
	// the process wakes its lease round to claim it now rather than a round
	// interval later. Nil does nothing.
	Created func(id tenant.ID)
	// CellLimits are the cell's configured caps: no tenant's own limits may
	// set a field above them (PUT …/{id}/limits).
	CellLimits tenant.Limits
}

// tenantStore is the directory side of Repository the handler uses.
type tenantStore interface {
	CreateTenant(ctx context.Context, origin string) (tenant.Record, error)
	SetTenantLifecycle(ctx context.Context, id tenant.ID, to tenant.Lifecycle) error
	SetTenantLifecycleAndSchedule(ctx context.Context, id tenant.ID, to tenant.Lifecycle, pausesAt, erasesAt *time.Time) error
	SetTenantLifecycleAndScheduleUnlessSuspended(ctx context.Context, id tenant.ID, to tenant.Lifecycle, pausesAt, erasesAt *time.Time) error
	PutBootstrapVerifier(ctx context.Context, wire []byte) error
	RequestTenantErase(ctx context.Context, id tenant.ID, now time.Time) (nodepostgres.TenantErasure, error)
	ConfirmTenantKeyDestroyed(ctx context.Context, id tenant.ID, now time.Time) (nodepostgres.TenantErasure, error)
	TenantErasure(ctx context.Context, id tenant.ID) (nodepostgres.TenantErasure, bool, error)
	TenantErasuresInPhase(ctx context.Context, phase nodepostgres.TenantErasePhase, limit int) ([]nodepostgres.TenantErasure, error)
}

// directoryCache is the cache side of TenantDirectory.
type directoryCache interface {
	Forget(id tenant.ID)
	ForgetHost(origin string)
}

type tenantReader interface {
	ByID(ctx context.Context, id tenant.ID) (tenant.Record, bool, error)
	// ByHost resolves a canonical origin.
	ByHost(ctx context.Context, host string) (tenant.Record, bool, error)
}

// installationLoader returns tenant id's installation state, initializing
// it (its Node ID and keys) when initialize is set.
type installationLoader func(ctx context.Context, id tenant.ID, initialize bool) (enrollment.InstallationState, error)

const (
	// defaultRollbackBound bounds a failed create's rollback, which runs
	// detached from the request so a client that went away cannot strand a
	// half-made tenant.
	defaultRollbackBound = 30 * time.Second
	// defaultRollbackRetry paces the erase request's retries within the
	// bound.
	defaultRollbackRetry = 500 * time.Millisecond
)

type handler struct {
	store tenantStore
	// schedules is the store's erase schedule side (erase_schedule.v1); nil
	// when the store has none.
	schedules       eraseScheduleStore
	directory       directoryCache
	directoryReader tenantReader
	keys            tenantkeys.Provider
	installation    installationLoader
	archiver        tenantArchiver
	now             func() time.Time
	random          io.Reader
	rollbackBound   time.Duration
	rollbackRetry   time.Duration
	// notices records service notices (nil: 503).
	notices noticeRecorder
	// created is Dependencies.Created (nil: nothing).
	created func(id tenant.ID)
	// limitsStore sets tenants' own limits (nil: 503), under cellLimits.
	limitsStore limitsStore
	cellLimits  tenant.Limits
}

// NewHandler is the admin API over deps. Missing dependencies answer every
// request 503.
func NewHandler(deps Dependencies) http.Handler {
	if deps.Repository == nil || deps.Directory == nil || deps.Keys == nil || deps.SecretStore == nil {
		return unavailableHandler{}
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	h := newHandler(deps.Repository, deps.Directory, deps.Keys, secretStoreInstallations(deps.SecretStore), now)
	if deps.Exporter != nil {
		h.archiver = deps.Exporter
	}
	h.created = deps.Created
	h.cellLimits = deps.CellLimits
	h.notices = repositoryNotices{repository: deps.Repository}
	return h
}

func newHandler(store tenantStore, directory directoryCache, keys tenantkeys.Provider, installation installationLoader, now func() time.Time) *handler {
	h := &handler{store: store, directory: directory, keys: keys, installation: installation, now: now, random: rand.Reader, rollbackBound: defaultRollbackBound, rollbackRetry: defaultRollbackRetry}
	if reader, ok := directory.(tenantReader); ok {
		h.directoryReader = reader
	} else if reader, ok := store.(tenantReader); ok {
		h.directoryReader = reader
	}
	if schedules, ok := store.(eraseScheduleStore); ok {
		h.schedules = schedules
	}
	if limits, ok := store.(limitsStore); ok {
		h.limitsStore = limits
	}
	return h
}

type unavailableHandler struct{}

func (unavailableHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
}

// secretStoreInstallations reads a tenant's installation state through its
// own secret store, opened and closed per call, in the tenant's context.
func secretStoreInstallations(open func(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error)) installationLoader {
	return func(ctx context.Context, id tenant.ID, initialize bool) (enrollment.InstallationState, error) {
		ctx = tenant.WithID(ctx, id)
		store, err := open(ctx, id)
		if err != nil {
			return enrollment.InstallationState{}, err
		}
		defer store.Close()
		installation, err := enrollment.NewPostgresInstallationStateStore(store)
		if err != nil {
			return enrollment.InstallationState{}, err
		}
		if initialize {
			return installation.LoadOrInitialize(ctx)
		}
		return installation.Load(ctx)
	}
}

const tenantsPath = "/admin/v1/tenants"

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == tenantsPath && r.Method == http.MethodPost:
		h.create(w, r)
	case path == tenantsPath && r.Method == http.MethodGet:
		h.lookup(w, r)
	case path == erasuresPath && r.Method == http.MethodGet:
		h.listErasures(w, r)
	case path == importPath && r.Method == http.MethodPost:
		h.importTenant(w, r)
	case strings.HasPrefix(path, tenantsPath+"/") && strings.HasSuffix(path, "/"+eraseScheduleRoute):
		// GET, POST and DELETE /admin/v1/tenants/{id}/erase-schedule.
		id, err := tenant.ParseID(strings.TrimSuffix(strings.TrimPrefix(path, tenantsPath+"/"), "/"+eraseScheduleRoute))
		if err != nil {
			writeProblem(w, http.StatusNotFound, codeNotFound)
			return
		}
		h.eraseSchedule(w, r, id)
	case strings.HasPrefix(path, tenantsPath+"/") && strings.HasSuffix(path, "/"+limitsRoute):
		// PUT /admin/v1/tenants/{id}/limits.
		id, err := tenant.ParseID(strings.TrimSuffix(strings.TrimPrefix(path, tenantsPath+"/"), "/"+limitsRoute))
		if err != nil {
			writeProblem(w, http.StatusNotFound, codeNotFound)
			return
		}
		h.limits(w, r, id)
	case strings.HasPrefix(path, tenantsPath+"/") && strings.HasSuffix(path, "/"+moveRoute) && r.Method == http.MethodGet:
		// GET /admin/v1/tenants/{id}/move.
		id, err := tenant.ParseID(strings.TrimSuffix(strings.TrimPrefix(path, tenantsPath+"/"), "/"+moveRoute))
		if err != nil {
			writeProblem(w, http.StatusNotFound, codeNotFound)
			return
		}
		h.move(w, r, id, moveRoute)
	case strings.HasPrefix(path, tenantsPath+"/") && r.Method == http.MethodGet:
		id, err := tenant.ParseID(strings.TrimPrefix(path, tenantsPath+"/"))
		if err != nil {
			writeProblem(w, http.StatusNotFound, codeNotFound)
			return
		}
		h.read(w, r, id)
	case strings.HasPrefix(path, tenantsPath+"/") && r.Method == http.MethodPost:
		rest := strings.TrimPrefix(path, tenantsPath+"/")
		idText, route, ok := strings.Cut(rest, "/")
		id, err := tenant.ParseID(idText)
		if !ok || err != nil {
			writeProblem(w, http.StatusNotFound, codeNotFound)
			return
		}
		switch route {
		case eraseRoute:
			h.erase(w, r, id)
			return
		case keyDestroyedRoute:
			h.keyDestroyed(w, r, id)
			return
		case exportRoute:
			h.export(w, r, id)
			return
		case noticeRoute:
			h.notice(w, r, id)
			return
		case moveBeginRoute, moveEndRoute:
			h.move(w, r, id, route)
			return
		}
		to, known := lifecycleRoutes[route]
		if !known {
			writeProblem(w, http.StatusNotFound, codeNotFound)
			return
		}
		h.lifecycle(w, r, id, to)
	default:
		writeProblem(w, http.StatusNotFound, codeNotFound)
	}
}

// read answers GET /admin/v1/tenants/{id}: the tenant's lifecycle state.
func (h *handler) read(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	if h.directoryReader == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	// Sync Control reads what the directory holds now, not a cached entry.
	h.directory.Forget(id)
	h.writeTenant(w, r, id, http.StatusOK)
}

// lookup answers GET /admin/v1/tenants?origin=<canonical origin>: the
// tenant the origin holds, as GET /admin/v1/tenants/{id} answers it (an
// erasing one with its erase), so Sync Control can name a tenant whose
// create response it lost, or one a failed create rolled back. The query
// is exactly one origin parameter, checked as a create checks it (else 400
// invalid_request). An origin the directory does not hold, a purged
// tenant's included (its row and origin are gone), is 404.
func (h *handler) lookup(w http.ResponseWriter, r *http.Request) {
	origin, err := decodeOriginQuery(r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.directoryReader == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	// Sync Control reads what the directory holds now: the origin's cached
	// hit or miss goes first.
	h.directory.ForgetHost(origin)
	record, found, err := h.directoryReader.ByHost(r.Context(), origin)
	switch {
	case err != nil:
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	case !found || record.Installation:
		writeProblem(w, http.StatusNotFound, codeNotFound)
		return
	}
	h.directory.Forget(record.ID)
	h.writeTenant(w, r, record.ID, http.StatusOK)
}

// erasedTenant reports whether tenant id, which has no directory row, has an
// erase receipt: it is purged (or between its row's deletion and the purged
// mark), and the per-tenant routes refuse it as erasing.
func (h *handler) erasedTenant(ctx context.Context, id tenant.ID) (bool, error) {
	if h.store == nil {
		return false, nil
	}
	_, erased, err := h.store.TenantErasure(ctx, id)
	return erased, err
}

// writeTenant answers status with tenant id's lifecycle state as the
// directory holds it (the caller dropped the cached entry), with its erase
// when it has a receipt. A tenant whose row is gone has only its receipt:
// it answers lifecycle "erased" once purged ("erasing" until the saga marks
// it so). No row and no receipt (and the installation tenant) is 404.
func (h *handler) writeTenant(w http.ResponseWriter, r *http.Request, id tenant.ID, status int) {
	record, found, err := h.directoryReader.ByID(r.Context(), id)
	if err != nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	if found && record.Installation {
		writeProblem(w, http.StatusNotFound, codeNotFound)
		return
	}
	var erasure nodepostgres.TenantErasure
	var erased bool
	if h.store != nil {
		if erasure, erased, err = h.store.TenantErasure(r.Context(), id); err != nil {
			writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
			return
		}
	}
	if !found {
		if erased {
			// Purged, or between its row's deletion and the purged mark (a
			// crash there resumes): only the receipt answers.
			writeJSON(w, status, newErasedTenantWire(erasure))
			return
		}
		writeProblem(w, http.StatusNotFound, codeNotFound)
		return
	}
	complete, err := h.genesisComplete(r.Context(), record)
	if err != nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	wire := newTenantWire(record, complete)
	if erased {
		wire.Erase = newEraseWire(erasure)
	}
	writeJSON(w, status, wire)
}

// genesisComplete reports whether genesis really ran: the tenant's
// installation state is active, whatever its lifecycle. A tenant whose key
// is gone (destroyed, or never provisioned) or that has no installation
// state (mid-create, or a rollback whose Destroy failed) has no readable
// state: not complete. Any other failure to read it is an error (503).
func (h *handler) genesisComplete(ctx context.Context, record tenant.Record) (bool, error) {
	if h.installation == nil {
		return false, errors.New("tenant installation state is unavailable")
	}
	id := record.ID
	state, err := h.installation(tenant.WithID(ctx, id), id, false)
	if errors.Is(err, tenantkeys.ErrDestroyed) || errors.Is(err, tenantkeys.ErrNotProvisioned) || errors.Is(err, secrets.ErrInstallationMissing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	active := state.Active != nil
	state.Identity = enrollment.Identity{}
	return active, nil
}

// create answers POST /admin/v1/tenants. In order: the directory row (and
// this process forgets the origin's cached miss), the tenant's key, its
// installation identity, its genesis capability, the stored verifier. A
// runtime may claim the tenant as soon as its row exists; until the key and
// verifier exist its activation fails and retries. Any failure after the
// row rolls the tenant back.
func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	origin, err := decodeCreateRequest(w, r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.store == nil || h.keys == nil || h.installation == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	ctx := r.Context()
	record, err := h.store.CreateTenant(ctx, origin)
	switch {
	case errors.Is(err, nodepostgres.ErrTenantExists):
		writeProblem(w, http.StatusConflict, codeTenantExists)
		return
	case errors.Is(err, nodepostgres.ErrTenantErased):
		// The new ID is an erased tenant's (never reused): nothing was
		// written and no key made; a retry draws another ID.
		slog.Warn("tenant admin create", "code", "tenant_create_erased_id")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	case err != nil:
		slog.Warn("tenant admin create", "code", "tenant_create_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	h.directory.ForgetHost(origin)
	if err := h.keys.Create(ctx, record.ID); err != nil {
		h.rollback(ctx, record)
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	issued, err := h.provision(ctx, record)
	if err != nil {
		h.rollback(ctx, record)
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	defer wipe(issued.ProfileWire)
	body, err := createdBody(issued.ProfileWire, newTenantWire(record, false))
	if err != nil {
		h.rollback(ctx, record)
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	defer wipe(body)
	h.notifyCreated(record.ID)
	writeHeaders(w, http.StatusCreated)
	_, _ = w.Write(body)
}

// provision initializes the tenant's installation identity, issues its
// genesis capability and stores the verifier.
func (h *handler) provision(ctx context.Context, record tenant.Record) (enrollment.IssuedBootstrap, error) {
	state, err := h.installation(tenant.WithID(ctx, record.ID), record.ID, true)
	if err != nil {
		return enrollment.IssuedBootstrap{}, err
	}
	public, err := enrollment.InstallationPublicIdentity(state)
	state.Identity = enrollment.Identity{}
	if err != nil {
		return enrollment.IssuedBootstrap{}, err
	}
	issued, err := enrollment.IssueGenesisBootstrap(public, record.Origin, h.random)
	if err != nil {
		return enrollment.IssuedBootstrap{}, err
	}
	if err := h.store.PutBootstrapVerifier(tenant.WithID(ctx, record.ID), issued.VerifierWire); err != nil {
		wipe(issued.ProfileWire)
		return enrollment.IssuedBootstrap{}, err
	}
	return issued, nil
}

// rollback undoes a failed create, detached from the request and bounded:
// it requests the tenant's erase (the receipt and the erasing lifecycle in
// one transaction, retried within the bound), and the process's erase saga
// does the rest: it destroys the key (a Keys.Create that failed half-way may
// have left a Transit key; Destroy deletes it by name) and purges every row.
// A request that cannot be written within the bound leaves the tenant as it
// is, logged with a fixed code: Sync Control erases it (POST …/erase).
func (h *handler) rollback(ctx context.Context, record tenant.Record) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.rollbackBound)
	defer cancel()
	defer h.directory.ForgetHost(record.Origin)
	defer h.directory.Forget(record.ID)
	for {
		_, err := h.store.RequestTenantErase(ctx, record.ID, h.now())
		if err == nil {
			// Sync Control never learned this tenant's ID (the create
			// answered 503): an operator reconciles an external destroyer
			// from this line. The ID is logged at Debug only (tenant IDs
			// never appear at Info or above); Warn carries the code.
			slog.Warn("tenant admin create rolled back through an erase", "code", "tenant_rollback_erase_requested")
			slog.Debug("tenant admin create rolled back through an erase", "code", "tenant_rollback_erase_requested", "tenant", record.ID.String())
			return
		}
		select {
		case <-ctx.Done():
			slog.Warn("tenant admin create rollback", "code", "tenant_rollback_erase_failed")
			return
		case <-time.After(h.rollbackRetry):
		}
	}
}

func wipe(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

// notifyCreated reports a finished create or import (Dependencies.Created).
func (h *handler) notifyCreated(id tenant.ID) {
	if h.created != nil {
		h.created(id)
	}
}
