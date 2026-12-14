package postgres

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// tenantMigrationVersion is the migration that creates the tenant directory
// (0070_tenants.sql).
const tenantMigrationVersion = 70

// ErrMultiTenantDatabase reports a single-mode Node opened on a database that
// holds hosted tenants.
var ErrMultiTenantDatabase = errors.New("node database holds hosted tenants")

const hostedTenantsMessage = "plainpost: database holds hosted tenants"

type tenantRowQueryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ensureInstallationTenant creates the installation tenant if it is missing and
// returns its ID. It writes, so only Migrate and InstallationTenant call it;
// the statement resolver only reads.
func ensureInstallationTenant(ctx context.Context, queryer tenantRowQueryer) (tenant.ID, error) {
	var value string
	if err := queryer.QueryRow(ctx, "SELECT plainpost_installation_tenant()::text").Scan(&value); err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "P0001" && pgError.Message == hostedTenantsMessage {
			return tenant.ID{}, ErrMultiTenantDatabase
		}
		return tenant.ID{}, fmt.Errorf("installation tenant: %w", err)
	}
	id, err := tenant.ParseID(value)
	if err != nil {
		return tenant.ID{}, fmt.Errorf("installation tenant: %w", err)
	}
	return id, nil
}

// InstallationTenant returns the single-mode installation tenant, creating it
// on first call. It refuses a multi-mode repository, and returns
// ErrMultiTenantDatabase on a database that holds hosted tenants.
func (r *Repository) InstallationTenant(ctx context.Context) (tenant.Record, error) {
	if r.Tenancy() != tenant.Single {
		return tenant.Record{}, errors.New("installation tenant: repository is not single-tenant")
	}
	id, err := ensureInstallationTenant(ctx, r.raw)
	if err != nil {
		return tenant.Record{}, err
	}
	record := tenant.Record{ID: id}
	var origin *string
	var lifecycle string
	if err := r.raw.QueryRow(ctx, "SELECT origin, lifecycle, installation, created_at FROM node_tenants WHERE tenant_id = $1", id.String()).
		Scan(&origin, &lifecycle, &record.Installation, &record.CreatedAt); err != nil {
		return tenant.Record{}, fmt.Errorf("installation tenant: %w", err)
	}
	if origin != nil {
		record.Origin = *origin
	}
	record.Lifecycle = tenant.Lifecycle(lifecycle)
	if !record.Lifecycle.Valid() {
		return tenant.Record{}, fmt.Errorf("installation tenant: unknown lifecycle %q", lifecycle)
	}
	r.installation.Store(&id)
	return record, nil
}

// ErrTenantExists reports a tenant origin, or a tenant ID, that the
// directory already holds.
var ErrTenantExists = errors.New("tenant already exists")

// ErrInstallationDatabase reports a multi-mode operation on a database that
// holds a self-hosted installation tenant (a single-mode database).
var ErrInstallationDatabase = errors.New("node database belongs to a self-hosted installation")

// ErrUnsafeRuntimeRole reports a multi-mode runtime role that could escape
// row-level security: a superuser or BYPASSRLS role or a member of one, an
// owner of the schema or its relations, a role with CREATE on the schema, or
// a session that is not logged in as the role.
var ErrUnsafeRuntimeRole = errors.New("the multi-mode runtime role must log in as itself, own nothing in the schema, have no CREATE on it, and be neither a superuser nor BYPASSRLS, nor a member of one")

// ErrUnsafeDefinerOwner reports a multi-mode database whose cross-tenant
// dispatch functions, plainpost_due_job_tenants and plainpost_due_work_tenants,
// are missing or owned by a role under row-level security: they read the work
// tables with no tenant set, so under RLS they would silently find nothing due
// and no tenant's workers would be woken.
var ErrUnsafeDefinerOwner = errors.New("the owner of the node's due-work dispatch functions must be a superuser or BYPASSRLS")

// ErrMigratorWithoutBypassRLS reports a multi-mode migrator under row-level
// security.
var ErrMigratorWithoutBypassRLS = errors.New("node migration in multi mode requires a role with BYPASSRLS")

// ErrTenantNotFound reports a tenant ID the directory does not hold.
var ErrTenantNotFound = errors.New("tenant not found")

// ErrDatabaseUnavailable replaces a database refusal whose text must not reach
// callers, such as a privilege failure (42501).
var ErrDatabaseUnavailable = errors.New("node database is unavailable")

const installationDatabaseMessage = "plainpost: installation database"

// erasingTenantMessage is plainpost_set_tenant_lifecycle's refusal to move an
// erasing tenant.
const erasingTenantMessage = "plainpost: erasing tenant"

// ErrTenantErasing refuses a lifecycle change of an erasing tenant: erasing
// is terminal.
var ErrTenantErasing = errors.New("tenant is erasing")

// installationTenantMessage is the directory functions' refusal to change
// the installation tenant of a self-hosted Node.
const installationTenantMessage = "plainpost: installation tenant"

// ErrInstallationTenant refuses a lifecycle or schedule change of the
// installation tenant (plainpost_set_tenant_lifecycle,
// plainpost_set_tenant_schedule).
var ErrInstallationTenant = errors.New("tenant is the installation tenant")

// tenantNotErasingMessage is plainpost_delete_tenant's refusal.
const tenantNotErasingMessage = "plainpost: tenant not erasing"

// ErrTenantNotErasing refuses to delete a tenant that is not erasing (the
// installation tenant never is).
var ErrTenantNotErasing = errors.New("tenant is not erasing")

// originNotCanonicalMessage is plainpost_create_tenant's refusal of an origin
// without the public-origin shape.
const originNotCanonicalMessage = "plainpost: origin is not canonical"

// tenantOriginConstraint is the unique constraint on node_tenants.origin.
const tenantOriginConstraint = "node_tenants_origin_key"

// tenantIDConstraint is the primary key of node_tenants.
const tenantIDConstraint = "node_tenants_pkey"

// maxBootstrapVerifierBytes bounds a stored bootstrap verifier descriptor
// (node_bootstrap_verifiers.descriptor).
const maxBootstrapVerifierBytes = 4096

// directoryNegativeTTL is how long a directory miss is cached.
const directoryNegativeTTL = 2 * time.Second

// CreateTenant adds a hosted tenant with origin, which must equal
// tenant.CanonicalOrigin of its host and pass enrollment.CanonicalEndpoint
// (plainpost_create_tenant checks the same shape). It is multi-mode only,
// and refuses a database that holds an installation tenant
// (ErrInstallationDatabase), an origin the directory already holds
// (ErrTenantExists) and, should a new ID collide with one, an erased
// tenant's ID (ErrTenantErased: plainpost_create_tenant refuses any ID with
// an erasure receipt).
func (r *Repository) CreateTenant(ctx context.Context, origin string) (tenant.Record, error) {
	return r.CreateTenantWithID(ctx, tenant.NewID(), origin)
}

// CreateTenantWithID is CreateTenant under a given ID: an import keeps the
// archive's (package tenantexport). It also refuses an ID the directory
// already holds (ErrTenantExists).
func (r *Repository) CreateTenantWithID(ctx context.Context, id tenant.ID, origin string) (tenant.Record, error) {
	if r.Tenancy() != tenant.Multi {
		return tenant.Record{}, errors.New("create tenant: repository is not multi-tenant")
	}
	if id.IsZero() {
		return tenant.Record{}, errors.New("create tenant: invalid tenant")
	}
	if err := validCanonicalOrigin(origin); err != nil {
		return tenant.Record{}, err
	}
	record := tenant.Record{ID: id, Origin: origin, Lifecycle: tenant.Active}
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_create_tenant($1, $2)", record.ID.String(), origin).Scan(&record.CreatedAt); err != nil {
		return tenant.Record{}, createTenantError(err)
	}
	return record, nil
}

// createTenantError maps plainpost_create_tenant's refusals.
func createTenantError(err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		switch {
		case pgError.Code == "P0001" && strings.HasPrefix(pgError.Message, installationDatabaseMessage):
			return ErrInstallationDatabase
		case pgError.Code == "23505" && (pgError.ConstraintName == tenantOriginConstraint || pgError.ConstraintName == tenantIDConstraint):
			return ErrTenantExists
		case pgError.Code == "P0001" && pgError.Message == originNotCanonicalMessage:
			return errors.New("create tenant: origin is not canonical")
		case isTenantErased(err):
			return ErrTenantErased
		}
	}
	return fmt.Errorf("create tenant: %w", normalizeNodeError(err))
}

// validCanonicalOrigin accepts only "https://host:port" exactly as
// tenant.CanonicalOrigin renders it, with the public-origin shape of
// enrollment.CanonicalEndpoint (no IP literal, no local name).
func validCanonicalOrigin(origin string) error {
	host, ok := strings.CutPrefix(origin, "https://")
	if !ok {
		return errors.New("create tenant: origin is not canonical")
	}
	canonical, err := tenant.CanonicalOrigin(host)
	if err != nil || canonical != origin {
		return errors.New("create tenant: origin is not canonical")
	}
	if endpoint, err := enrollment.CanonicalEndpoint(origin); err != nil || endpoint != origin {
		return errors.New("create tenant: origin is not canonical")
	}
	return nil
}

// SetTenantLifecycle moves tenant id to lifecycle to. It returns
// ErrTenantNotFound for an unknown tenant, ErrInstallationTenant for the
// installation tenant, and ErrTenantErasing for an erasing one moved to any
// other lifecycle (erasing is terminal). Callers holding a TenantDirectory
// Forget the tenant afterwards.
func (r *Repository) SetTenantLifecycle(ctx context.Context, id tenant.ID, to tenant.Lifecycle) error {
	if id.IsZero() || !to.Valid() {
		return errors.New("set tenant lifecycle: invalid tenant or lifecycle")
	}
	var found bool
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_set_tenant_lifecycle($1, $2)", id.String(), string(to)).Scan(&found); err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "P0001" {
			switch pgError.Message {
			case erasingTenantMessage:
				return ErrTenantErasing
			case movingTenantMessage:
				return ErrTenantMoving
			case installationTenantMessage:
				return ErrInstallationTenant
			}
		}
		return fmt.Errorf("set tenant lifecycle: %w", normalizeNodeError(err))
	}
	if !found {
		return ErrTenantNotFound
	}
	return nil
}

// MarkMovedSourceErasing is the first step of removing a moved tenant's
// source copy: in one transaction it locks the tenant's node_tenants row
// (SELECT ... FOR UPDATE, so a concurrent end of the move either finishes
// first and is seen, or waits), and writes erasing only when the tenant is
// under a move's hold (ErrTenantNotMoving otherwise) and has no erase
// schedule in force (ErrEraseScheduled). The hold ends in the same write:
// an erasing tenant is never claimed either, and its row must change once
// more. A tenant already erasing (a run that stopped part-way) is left as it
// is. It returns the lifecycle the tenant has now: a caller proceeds only on
// erasing. It runs as the migrator, which owns the table. The installation
// tenant is refused with ErrInstallationTenant and an unknown one with
// ErrTenantNotFound. Callers holding a TenantDirectory Forget the tenant
// afterwards.
func (r *Repository) MarkMovedSourceErasing(ctx context.Context, id tenant.ID) (tenant.Lifecycle, error) {
	if id.IsZero() {
		return "", errors.New("mark moved source erasing: invalid tenant")
	}
	tx, err := r.raw.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("mark moved source erasing: %w", normalizeNodeError(err))
	}
	defer tx.Rollback(ctx)
	var lifecycle string
	var installation bool
	var movingSince *time.Time
	err = tx.QueryRow(ctx, "SELECT lifecycle, installation, moving_since FROM node_tenants WHERE tenant_id = $1 FOR UPDATE", id.String()).Scan(&lifecycle, &installation, &movingSince)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", ErrTenantNotFound
	case err != nil:
		return "", fmt.Errorf("mark moved source erasing: %w", normalizeNodeError(err))
	case installation:
		return "", ErrInstallationTenant
	}
	found := tenant.Lifecycle(lifecycle)
	if found == tenant.Erasing {
		return found, nil
	}
	if movingSince == nil {
		return found, ErrTenantNotMoving
	}
	// A schedule in force would be dropped with the row and the destination
	// has none; read under the row lock so a concurrent set is seen.
	var scheduled bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM node_tenant_erase_schedules WHERE tenant_id = $1 AND state = $2)", id.String(), EraseScheduleScheduled).Scan(&scheduled); err != nil {
		return "", fmt.Errorf("mark moved source erasing: %w", normalizeNodeError(err))
	}
	if scheduled {
		return "", ErrEraseScheduled
	}
	if _, err := tx.Exec(ctx, "UPDATE node_tenants SET moving_since = NULL WHERE tenant_id = $1", id.String()); err != nil {
		return "", fmt.Errorf("mark moved source erasing: %w", normalizeNodeError(err))
	}
	if _, err := tx.Exec(ctx, "SELECT plainpost_set_tenant_lifecycle($1, $2)", id.String(), string(tenant.Erasing)); err != nil {
		return "", tenantDirectoryWriteError("mark moved source erasing", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("mark moved source erasing: %w", normalizeNodeError(err))
	}
	return tenant.Erasing, nil
}

// SetTenantSchedule sets tenant id's scheduled pause and erase (nil clears
// one). It returns ErrTenantNotFound for an unknown tenant,
// ErrInstallationTenant for the installation tenant and ErrTenantErasing for
// an erasing one. Callers holding a TenantDirectory Forget the tenant
// afterwards.
func (r *Repository) SetTenantSchedule(ctx context.Context, id tenant.ID, pausesAt, erasesAt *time.Time) error {
	if id.IsZero() {
		return errors.New("set tenant schedule: invalid tenant")
	}
	var found bool
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_set_tenant_schedule($1, $2, $3)", id.String(), pausesAt, erasesAt).Scan(&found); err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "P0001" {
			switch pgError.Message {
			case erasingTenantMessage:
				return ErrTenantErasing
			case movingTenantMessage:
				return ErrTenantMoving
			case installationTenantMessage:
				return ErrInstallationTenant
			}
		}
		return fmt.Errorf("set tenant schedule: %w", normalizeNodeError(err))
	}
	if !found {
		return ErrTenantNotFound
	}
	return nil
}

// SetTenantLifecycleAndSchedule moves tenant id to lifecycle to and sets its
// scheduled pause and erase (nil clears one) in one transaction: either
// both change or neither does. Errors are SetTenantLifecycle's and
// SetTenantSchedule's. Callers holding a TenantDirectory Forget the tenant
// afterwards.
func (r *Repository) SetTenantLifecycleAndSchedule(ctx context.Context, id tenant.ID, to tenant.Lifecycle, pausesAt, erasesAt *time.Time) error {
	return r.setTenantLifecycleAndSchedule(ctx, id, to, pausesAt, erasesAt, false)
}

// SetTenantLifecycleAndScheduleUnlessSuspended is SetTenantLifecycleAndSchedule
// that changes nothing on a tenant suspended by then, decided under the row lock.
func (r *Repository) SetTenantLifecycleAndScheduleUnlessSuspended(ctx context.Context, id tenant.ID, to tenant.Lifecycle, pausesAt, erasesAt *time.Time) error {
	return r.setTenantLifecycleAndSchedule(ctx, id, to, pausesAt, erasesAt, true)
}

func (r *Repository) setTenantLifecycleAndSchedule(ctx context.Context, id tenant.ID, to tenant.Lifecycle, pausesAt, erasesAt *time.Time, unlessSuspended bool) error {
	if id.IsZero() || !to.Valid() {
		return errors.New("set tenant lifecycle: invalid tenant or lifecycle")
	}
	tx, err := r.raw.Begin(ctx)
	if err != nil {
		return fmt.Errorf("set tenant lifecycle: %w", normalizeNodeError(err))
	}
	defer tx.Rollback(ctx)
	if unlessSuspended {
		var suspended *bool
		if err := tx.QueryRow(ctx, "SELECT plainpost_tenant_suspended_for_update($1)", id.String()).Scan(&suspended); err != nil {
			return tenantDirectoryWriteError("read tenant lifecycle", err)
		}
		if suspended != nil && *suspended {
			return nil
		}
	}
	var found bool
	if err := tx.QueryRow(ctx, "SELECT plainpost_set_tenant_lifecycle($1, $2)", id.String(), string(to)).Scan(&found); err != nil {
		return tenantDirectoryWriteError("set tenant lifecycle", err)
	}
	if !found {
		return ErrTenantNotFound
	}
	if r.betweenTenantWrites != nil {
		if err := r.betweenTenantWrites(); err != nil {
			return err
		}
	}
	if err := tx.QueryRow(ctx, "SELECT plainpost_set_tenant_schedule($1, $2, $3)", id.String(), pausesAt, erasesAt).Scan(&found); err != nil {
		return tenantDirectoryWriteError("set tenant schedule", err)
	}
	if !found {
		return ErrTenantNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("set tenant lifecycle: %w", normalizeNodeError(err))
	}
	return nil
}

// HeldSendReason is the last_error of a send a pause held past its due time
// (plainpost_fail_held_sends, which spells the same text).
const HeldSendReason = "Plainpost Sync was paused."

// FailHeldSends fails tenant id's scheduled sends already due at now, whatever
// its lifecycle, and reports how many (plainpost_fail_held_sends). A resume
// does this itself; a planned move's prepare calls it alone.
func (r *Repository) FailHeldSends(ctx context.Context, id tenant.ID, now time.Time) (int, error) {
	if id.IsZero() || now.IsZero() {
		return 0, errors.New("fail held sends: invalid tenant or time")
	}
	var failed int
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_fail_held_sends($1, $2)", id.String(), now.UTC()).Scan(&failed); err != nil {
		return 0, fmt.Errorf("fail held sends: %w", normalizeNodeError(err))
	}
	return failed, nil
}

// ServiceNoticeAccounts is every account in tx's tenant, mailbox or not: a
// notice concerns the account.
func (r *Repository) ServiceNoticeAccounts(ctx context.Context, tx pgx.Tx) ([]identity.AccountID, error) {
	rows, err := tx.Query(ctx, "SELECT id::text FROM node_accounts ORDER BY id")
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var accounts []identity.AccountID
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, normalizeNodeError(err)
		}
		account, err := identity.ParseAccountID(text)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, account)
	}
	return accounts, rows.Err()
}

// tenantDirectoryWriteError maps the directory functions' refusals.
func tenantDirectoryWriteError(operation string, err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "P0001" {
		switch pgError.Message {
		case erasingTenantMessage:
			return ErrTenantErasing
		case movingTenantMessage:
			return ErrTenantMoving
		case installationTenantMessage:
			return ErrInstallationTenant
		}
	}
	return fmt.Errorf("%s: %w", operation, normalizeNodeError(err))
}

// DeleteTenant deletes an erasing hosted tenant and every row it owns
// (plainpost_delete_tenant), with no statement timeout: a large tenant's
// cascade may take long. A tenant that does not exist is already gone: nil.
// Any other tenant, the installation tenant included, is refused with
// ErrTenantNotErasing. Callers holding a TenantDirectory Forget the tenant
// and its host afterwards.
func (r *Repository) DeleteTenant(ctx context.Context, id tenant.ID) error {
	if id.IsZero() {
		return errors.New("delete tenant: invalid tenant")
	}
	tx, err := r.raw.Begin(ctx)
	if err != nil {
		return fmt.Errorf("delete tenant: %w", normalizeNodeError(err))
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return fmt.Errorf("delete tenant: %w", normalizeNodeError(err))
	}
	var deleted bool
	if err := tx.QueryRow(ctx, "SELECT plainpost_delete_tenant($1)", id.String()).Scan(&deleted); err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "P0001" && pgError.Message == tenantNotErasingMessage {
			return ErrTenantNotErasing
		}
		return fmt.Errorf("delete tenant: %w", normalizeNodeError(err))
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("delete tenant: %w", normalizeNodeError(err))
	}
	return nil
}

// TenantDirectory resolves tenants through the SECURITY DEFINER directory
// functions, caching hits for ttl and misses for two seconds. Errors are not
// cached. While FollowTenantDirectory follows the directory's change
// notices, hits are cached for the longer follow TTL instead.
func (r *Repository) TenantDirectory(ttl time.Duration) *TenantDirectory {
	return newTenantDirectory(r.lookupTenant, ttl, time.Now)
}

func newTenantDirectory(lookup tenantLookup, ttl time.Duration, now func() time.Time) *TenantDirectory {
	return &TenantDirectory{lookup: lookup, ttl: ttl, negativeTTL: directoryNegativeTTL, maxMisses: directoryMaxMisses, now: now, byHost: map[string]directoryEntry{}, byID: map[tenant.ID]directoryEntry{}}
}

// directoryMaxMisses caps the cached misses. ByHost takes any canonical
// origin, so unauthenticated requests with made-up Host headers produce
// misses without bound; past the cap a miss is not cached.
const directoryMaxMisses = 4096

type tenantLookup func(ctx context.Context, query string, argument string) (tenant.Record, bool, error)

// TenantDirectory is the cached tenant directory (tenant.Directory).
type TenantDirectory struct {
	lookup      tenantLookup
	ttl         time.Duration
	negativeTTL time.Duration
	maxMisses   int
	now         func() time.Time

	mu     sync.Mutex
	byHost map[string]directoryEntry
	byID   map[tenant.ID]directoryEntry
	// misses counts the miss entries in both maps.
	misses int
	// followTTL is the hit TTL (drawn per entry in [3/4, 5/4) of it) while
	// following is set: every committed
	// change of a cached record drops it at once (FollowTenantDirectory).
	followTTL time.Duration
	following bool
	// generation counts invalidations (Forget, ForgetHost, a notice, a
	// follow starting or ending). A lookup that raced one is not cached: it
	// may have read the record before the change it was told about.
	generation uint64
}

type directoryEntry struct {
	record  tenant.Record
	found   bool
	expires time.Time
}

var _ tenant.Directory = (*TenantDirectory)(nil)

// ByHost resolves host, which is already tenant.CanonicalOrigin(Host); it is
// not canonicalized again.
func (d *TenantDirectory) ByHost(ctx context.Context, host string) (tenant.Record, bool, error) {
	d.mu.Lock()
	entry, ok := d.byHost[host]
	generation := d.generation
	d.mu.Unlock()
	if ok && d.now().Before(entry.expires) {
		return entry.record, entry.found, nil
	}
	record, found, err := d.lookup(ctx, tenantRecordQuery("plainpost_tenant_record_by_host"), host)
	if err != nil {
		return tenant.Record{}, false, err
	}
	d.store(generation, found, func(entry directoryEntry) { putEntry(d, d.byHost, host, entry) }, directoryEntry{record: record, found: found})
	return record, found, nil
}

// ByID resolves a tenant by its ID.
func (d *TenantDirectory) ByID(ctx context.Context, id tenant.ID) (tenant.Record, bool, error) {
	d.mu.Lock()
	entry, ok := d.byID[id]
	generation := d.generation
	d.mu.Unlock()
	if ok && d.now().Before(entry.expires) {
		return entry.record, entry.found, nil
	}
	record, found, err := d.lookup(ctx, tenantRecordQuery("plainpost_tenant_record_by_id"), id.String())
	if err != nil {
		return tenant.Record{}, false, err
	}
	d.store(generation, found, func(entry directoryEntry) { putEntry(d, d.byID, id, entry) }, directoryEntry{record: record, found: found})
	return record, found, nil
}

// Forget drops every cached entry of tenant id, so the next lookup reads the
// directory again (after a lifecycle change, for example). A cached miss
// for the tenant's host stays: ForgetHost drops that.
func (d *TenantDirectory) Forget(id tenant.ID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forgetLocked(id)
}

func (d *TenantDirectory) forgetLocked(id tenant.ID) {
	d.generation++
	deleteEntry(d, d.byID, id)
	for host, entry := range d.byHost {
		if entry.found && entry.record.ID == id {
			deleteEntry(d, d.byHost, host)
		}
	}
}

// ForgetHost drops the cached entry of origin, a hit or a miss, and the ID
// entry of a cached hit, so the next lookup of origin reads the directory
// again (after creating its tenant, for example).
func (d *TenantDirectory) ForgetHost(origin string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forgetHostLocked(origin)
}

func (d *TenantDirectory) forgetHostLocked(origin string) {
	d.generation++
	if entry, ok := d.byHost[origin]; ok && entry.found {
		deleteEntry(d, d.byID, entry.record.ID)
	}
	deleteEntry(d, d.byHost, origin)
}

// store caches entry, read by a lookup that began at generation; nothing
// when an invalidation came since. Before caching a miss at the cap it
// sweeps every expired entry; if the cap still holds, the miss is not
// cached. Hits are bounded by the tenants that exist, so they are always
// cached.
func (d *TenantDirectory) store(generation uint64, found bool, put func(directoryEntry), entry directoryEntry) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ttl := d.negativeTTL
	if found {
		ttl = d.ttl
		if d.following && d.followTTL > ttl {
			// Drawn in [3/4, 5/4) followTTL, so the hosts a process cached
			// together (every tenant's first request after a start) do
			// not all expire and read again in the same second.
			ttl = d.followTTL*3/4 + rand.N(d.followTTL/2)
		}
	}
	if ttl <= 0 || generation != d.generation {
		return
	}
	now := d.now()
	if !found && d.misses >= d.maxMisses {
		sweepExpired(d, d.byHost, now)
		sweepExpired(d, d.byID, now)
		if d.misses >= d.maxMisses {
			return
		}
	}
	entry.expires = now.Add(ttl)
	put(entry)
}

func putEntry[K comparable](d *TenantDirectory, entries map[K]directoryEntry, key K, entry directoryEntry) {
	deleteEntry(d, entries, key)
	entries[key] = entry
	if !entry.found {
		d.misses++
	}
}

func deleteEntry[K comparable](d *TenantDirectory, entries map[K]directoryEntry, key K) {
	if existing, ok := entries[key]; ok {
		if !existing.found {
			d.misses--
		}
		delete(entries, key)
	}
}

func sweepExpired[K comparable](d *TenantDirectory, entries map[K]directoryEntry, now time.Time) {
	for key, entry := range entries {
		if !now.Before(entry.expires) {
			deleteEntry(d, entries, key)
		}
	}
}

// TenantLifecycle reads id's directory lifecycle on a fresh connection, outside any snapshot; found false when the row is gone.
// It is the directory read (plainpost_tenant_record_by_id) on the raw pool,
// uncached, so it sees a lifecycle change a running snapshot cannot.
func (r *Repository) TenantLifecycle(ctx context.Context, id tenant.ID) (tenant.Lifecycle, bool, error) {
	if r == nil || r.raw == nil || id.IsZero() {
		return "", false, errors.New("tenant lifecycle: invalid tenant or repository")
	}
	record, found, err := r.lookupTenant(ctx, tenantRecordQuery("plainpost_tenant_record_by_id"), id.String())
	if err != nil || !found {
		return "", false, err
	}
	return record.Lifecycle, true, nil
}

// tenantRecordQuery reads one directory record function (0079) with the
// tenant's erase schedule in force (0084), so the cached record carries it
// and a Forget drops both.
func tenantRecordQuery(function string) string {
	return "SELECT r.tenant_id::text, r.origin, r.lifecycle, r.installation, r.created_at, r.pauses_at, r.erases_at, s.erases_at, s.reason FROM " + function +
		"($1) r LEFT JOIN LATERAL plainpost_tenant_erase_schedule(r.tenant_id) s ON s.state = 'scheduled'"
}

// tenantRecordFallback is query's 0079 form without the erase schedule, for
// a schema that lacks plainpost_tenant_erase_schedule; false when query is
// not a tenantRecordQuery.
func tenantRecordFallback(query string) (string, bool) {
	for _, function := range []string{"plainpost_tenant_record_by_host", "plainpost_tenant_record_by_id"} {
		if query == tenantRecordQuery(function) {
			return "SELECT tenant_id::text, origin, lifecycle, installation, created_at, pauses_at, erases_at FROM " + function + "($1)", true
		}
	}
	return "", false
}

// isUndefinedFunction reports SQLSTATE 42883 for the erase schedule function
// the schema lacks; any other undefined function is a real error.
func isUndefinedFunction(err error) bool {
	var pgError *pgconn.PgError
	return errors.As(err, &pgError) && pgError.Code == "42883" && strings.Contains(pgError.Message, "plainpost_tenant_erase_schedule")
}

// lookupTenant runs one tenantRecordQuery that returns at most one tenant
// row of nine columns (seven on a schema before 0084).
func (r *Repository) lookupTenant(ctx context.Context, query string, argument string) (tenant.Record, bool, error) {
	var id string
	var origin, scheduleReason *string
	var lifecycle string
	record := tenant.Record{}
	err := r.raw.QueryRow(ctx, query, argument).Scan(&id, &origin, &lifecycle, &record.Installation, &record.CreatedAt, &record.PausesAt, &record.ErasesAt, &record.EraseScheduledAt, &scheduleReason)
	if fallback, ok := tenantRecordFallback(query); ok && isUndefinedFunction(err) {
		// A schema before 0084 (this binary started before operations
		// migrate ran): Ready refuses it, but the client listener still
		// resolves Hosts to proxy to the holders, which have no schedule.
		record = tenant.Record{}
		scheduleReason = nil
		err = r.raw.QueryRow(ctx, fallback, argument).Scan(&id, &origin, &lifecycle, &record.Installation, &record.CreatedAt, &record.PausesAt, &record.ErasesAt)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return tenant.Record{}, false, nil
	}
	if err != nil {
		return tenant.Record{}, false, fmt.Errorf("tenant directory: %w", normalizeNodeError(err))
	}
	if record.ID, err = tenant.ParseID(id); err != nil {
		return tenant.Record{}, false, fmt.Errorf("tenant directory: %w", err)
	}
	if origin != nil {
		record.Origin = *origin
	}
	if (record.EraseScheduledAt == nil) != (scheduleReason == nil) {
		return tenant.Record{}, false, errors.New("tenant directory: partial erase schedule")
	}
	if scheduleReason != nil {
		record.EraseScheduleReason = *scheduleReason
	}
	record.Lifecycle = tenant.Lifecycle(lifecycle)
	if !record.Lifecycle.Valid() {
		return tenant.Record{}, false, errors.New("tenant directory: unknown lifecycle")
	}
	return record, true, nil
}

// PutBootstrapVerifier stores the bootstrap verifier descriptor of the
// context's tenant (1 to 4096 bytes), replacing any earlier one.
func (r *Repository) PutBootstrapVerifier(ctx context.Context, wire []byte) error {
	if len(wire) == 0 || len(wire) > maxBootstrapVerifierBytes {
		return errors.New("bootstrap verifier must be 1 to 4096 bytes")
	}
	_, err := r.pool.Exec(ctx, `INSERT INTO node_bootstrap_verifiers (descriptor) VALUES ($1)
ON CONFLICT (tenant_id) DO UPDATE SET descriptor = EXCLUDED.descriptor, created_at = clock_timestamp()`, wire)
	if err != nil {
		return fmt.Errorf("store bootstrap verifier: %w", normalizeNodeError(err))
	}
	return nil
}

// BootstrapVerifier returns the context's tenant's bootstrap verifier
// descriptor, and false when none is stored.
func (r *Repository) BootstrapVerifier(ctx context.Context) ([]byte, bool, error) {
	var wire []byte
	err := r.pool.QueryRow(ctx, "SELECT descriptor FROM node_bootstrap_verifiers").Scan(&wire)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read bootstrap verifier: %w", normalizeNodeError(err))
	}
	return wire, true, nil
}

// CheckTenancy proves the database and the session role fit the repository's
// mode before it serves. Single mode refuses a database that holds hosted
// tenants (ErrMultiTenantDatabase). Multi mode refuses a session role that
// could escape row-level security (ErrUnsafeRuntimeRole): one that is not the
// login role (session_user must equal current_user, so no RESET ROLE leads
// elsewhere), that is or can become (directly or through membership) a
// superuser or BYPASSRLS role, that owns the schema or one of its relations
// (directly or through membership), that may CREATE in the schema, or that
// holds any privilege on a directory table (directoryTables), itself,
// through membership or through PUBLIC. It
// refuses a due-job or due-work dispatch function that is missing or whose
// owner is neither a superuser nor BYPASSRLS (ErrUnsafeDefinerOwner). It then
// refuses a database that holds an installation tenant
// (ErrInstallationDatabase: a self-hosted database, even a converted one).
func (r *Repository) CheckTenancy(ctx context.Context) error {
	if r.Tenancy() == tenant.Single {
		var hosted bool
		if err := r.raw.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM node_tenants WHERE NOT installation)").Scan(&hosted); err != nil {
			return fmt.Errorf("check tenancy: %w", normalizeNodeError(err))
		}
		if hosted {
			return ErrMultiTenantDatabase
		}
		return nil
	}
	var login, privileged, ownsRelation, ownsSchema, create bool
	if err := r.raw.QueryRow(ctx, `SELECT session_user = current_user,
  EXISTS (SELECT 1 FROM pg_roles role WHERE (role.rolsuper OR role.rolbypassrls) AND pg_has_role(current_user, role.oid, 'MEMBER')),
  EXISTS (SELECT 1 FROM pg_class c WHERE c.relnamespace = current_schema()::regnamespace AND pg_has_role(current_user, c.relowner, 'MEMBER')),
  coalesce((SELECT pg_has_role(current_user, n.nspowner, 'MEMBER') FROM pg_namespace n WHERE n.oid = current_schema()::regnamespace), true),
  coalesce(has_schema_privilege(current_user, current_schema(), 'CREATE'), true)`).Scan(&login, &privileged, &ownsRelation, &ownsSchema, &create); err != nil {
		return fmt.Errorf("check tenancy: %w", normalizeNodeError(err))
	}
	if !login || privileged || ownsRelation || ownsSchema || create {
		return ErrUnsafeRuntimeRole
	}
	// The directory tables are reached only through their SECURITY DEFINER
	// functions: the restore gate's provenance and the erase fencing rely on
	// the runtime role holding no privilege on them, which only
	// GrantRuntimeRole's REVOKE ensures, and a later GRANT (to the role, a
	// role it belongs to, or PUBLIC) would undo silently. A missing table
	// counts as unsafe.
	var directoryPrivileged bool
	if err := r.raw.QueryRow(ctx, `SELECT coalesce(bool_or(c.oid IS NULL
    OR has_table_privilege(current_user, c.oid, 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')
    OR has_any_column_privilege(current_user, c.oid, 'SELECT,INSERT,UPDATE,REFERENCES')), true)
FROM unnest($1::text[]) AS name(table_name)
LEFT JOIN pg_class c ON c.oid = to_regclass(format('%I.%I', current_schema(), name.table_name))`, directoryTables).Scan(&directoryPrivileged); err != nil {
		return fmt.Errorf("check tenancy: %w", normalizeNodeError(err))
	}
	if directoryPrivileged {
		return ErrUnsafeRuntimeRole
	}
	// The cross-tenant dispatch functions read the work tables under forced
	// RLS with no tenant set: they see the work only while their owner
	// bypasses RLS, and would otherwise report nothing due, silently.
	var dispatchOwnerBypasses bool
	if err := r.raw.QueryRow(ctx, `SELECT count(*) = 2 FROM pg_proc p JOIN pg_roles role ON role.oid = p.proowner
WHERE p.pronamespace = current_schema()::regnamespace AND (role.rolsuper OR role.rolbypassrls)
  AND ((p.proname = 'plainpost_due_job_tenants' AND p.proargtypes = '25 1184 23'::oidvector)
    OR (p.proname = 'plainpost_due_work_tenants' AND p.proargtypes = '25 1184 1184 23 2950 23'::oidvector))`).Scan(&dispatchOwnerBypasses); err != nil {
		return fmt.Errorf("check tenancy: %w", normalizeNodeError(err))
	}
	if !dispatchOwnerBypasses {
		return ErrUnsafeDefinerOwner
	}
	// plainpost_tenant_default() falls back to the installation tenant when
	// no tenant is set; this raw statement sets none.
	var installation bool
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_tenant_default() IS NOT NULL").Scan(&installation); err != nil {
		return fmt.Errorf("check tenancy: %w", normalizeNodeError(err))
	}
	if installation {
		return ErrInstallationDatabase
	}
	return nil
}

// directoryTables are the tables the runtime role reaches only through
// their SECURITY DEFINER functions (GrantRuntimeRole revokes everything on
// them; CheckTenancy proves it).
var directoryTables = []string{"node_tenants", "node_tenant_runtime_leases", "node_tenant_runtime_holders", "node_tenant_erasures", "node_tenant_erase_schedules"}

// GrantRuntimeRole gives the multi-mode runtime role exactly what serving
// needs, as the migrator that owns the schema: data privileges on every tenant
// table (the tables under row-level security), USAGE and SELECT on the
// sequences, SELECT on the migration ledger, USAGE on the schema, and EXECUTE
// on every function in the schema except plainpost_installation_tenant()
// (so the tenant admin API's directory functions, 0079, and the erase
// saga's, 0080, too). It revokes everything on the directory tables
// (node_tenants, node_tenant_runtime_leases, node_tenant_runtime_holders,
// node_tenant_erasures and node_tenant_erase_schedules), which the runtime
// role reaches only through
// their SECURITY DEFINER functions. It is idempotent.
func (r *Repository) GrantRuntimeRole(ctx context.Context, role string) error {
	if role == "" {
		return errors.New("grant runtime role: role is empty")
	}
	grantee := pgx.Identifier{role}.Sanitize()
	tx, err := r.raw.Begin(ctx)
	if err != nil {
		return fmt.Errorf("grant runtime role: %w", err)
	}
	defer tx.Rollback(ctx)
	var schema string
	var self bool
	if err := tx.QueryRow(ctx, "SELECT current_schema(), current_user = $1", role).Scan(&schema, &self); err != nil {
		return fmt.Errorf("grant runtime role: %w", err)
	}
	if self {
		return errors.New("grant runtime role: the runtime role must not be the migrator")
	}
	var privileged bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles role WHERE (role.rolsuper OR role.rolbypassrls) AND pg_has_role($1, role.oid, 'MEMBER'))", role).Scan(&privileged); err != nil {
		return fmt.Errorf("grant runtime role: %w", err)
	}
	if privileged {
		return ErrUnsafeRuntimeRole
	}
	tables, err := collectNames(ctx, tx, `SELECT c.oid::regclass::text FROM pg_class c
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('r','p') AND c.relrowsecurity ORDER BY 1`)
	if err != nil {
		return fmt.Errorf("grant runtime role: %w", err)
	}
	functions, err := collectNames(ctx, tx, `SELECT p.oid::regprocedure::text FROM pg_proc p
WHERE p.pronamespace = current_schema()::regnamespace AND p.prokind IN ('f','p') AND p.proname <> 'plainpost_installation_tenant' ORDER BY 1`)
	if err != nil {
		return fmt.Errorf("grant runtime role: %w", err)
	}
	statements := []string{
		"GRANT USAGE ON SCHEMA " + pgx.Identifier{schema}.Sanitize() + " TO " + grantee,
		"GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA " + pgx.Identifier{schema}.Sanitize() + " TO " + grantee,
		"GRANT SELECT ON TABLE node_schema_migrations TO " + grantee,
		"REVOKE ALL ON TABLE node_tenants FROM " + grantee,
		"REVOKE ALL ON TABLE node_tenant_runtime_leases FROM " + grantee,
		// The restore count: read to hold the recovery routes, written only by a restore's activation.
		"REVOKE ALL ON TABLE node_restore_generation FROM " + grantee,
		"GRANT SELECT ON TABLE node_restore_generation TO " + grantee,
		"REVOKE ALL ON TABLE node_tenant_runtime_holders FROM " + grantee,
		"REVOKE ALL ON TABLE node_tenant_erasures FROM " + grantee,
		"REVOKE ALL ON TABLE node_tenant_erase_schedules FROM " + grantee,
		"REVOKE EXECUTE ON FUNCTION plainpost_installation_tenant() FROM " + grantee,
	}
	for _, table := range tables {
		statements = append(statements, "GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE "+table+" TO "+grantee)
	}
	for _, function := range functions {
		statements = append(statements, "GRANT EXECUTE ON ROUTINE "+function+" TO "+grantee)
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return fmt.Errorf("grant runtime role: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("grant runtime role: %w", err)
	}
	return nil
}

func collectNames(ctx context.Context, tx pgx.Tx, query string) ([]string, error) {
	rows, err := tx.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// TenantTable is one tenant table as a tenant archive carries it (package
// tenantexport): its name and its columns in table order.
type TenantTable struct {
	Name    string
	Columns []string
	// primaryKey orders an export's rows.
	primaryKey []string
	// sequences are the columns whose default draws from a sequence: an
	// import advances each sequence past the archive's values
	// (plainpost_advance_tenant_sequence).
	sequences []tenantSequence
	// guarded tables carry a BEFORE INSERT row trigger: an import inserts
	// into them through plainpost_restore_tenant_rows, which the guards
	// admit.
	guarded bool
}

// tenantSequence is a tenant table's serial column and its sequence.
type tenantSequence struct {
	column, sequence string
}

// TenantTables returns the schema's tenant tables (every table under
// row-level security; the directory tables are not), ordered so that every
// table follows the tables its foreign keys reference, ties by name.
func (r *Repository) TenantTables(ctx context.Context) ([]string, error) {
	tables, err := r.tenantArchiveTables(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(tables))
	for index, table := range tables {
		names[index] = table.Name
	}
	return names, nil
}

// tenantArchiveTables reads the tenant tables from the catalog in
// TenantTables order, with their columns, primary keys and sequence
// columns. A tenant table an archive cannot carry faithfully (an identity
// or generated column, a sequence default not owned by its column, no
// primary key, a foreign-key cycle) is an error.
func (r *Repository) tenantArchiveTables(ctx context.Context) ([]TenantTable, error) {
	rows, err := r.raw.Query(ctx, `SELECT c.relname, a.attname, a.attidentity <> '' OR a.attgenerated <> '',
  coalesce(pg_get_expr(d.adbin, d.adrelid) LIKE '%nextval(%', false),
  coalesce(pg_get_serial_sequence(c.oid::regclass::text, a.attname), ''),
  coalesce((SELECT k.n FROM pg_index i, unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, n) WHERE i.indrelid = c.oid AND i.indisprimary AND k.attnum = a.attnum), 0)::int,
  EXISTS (SELECT 1 FROM pg_trigger tg WHERE tg.tgrelid = c.oid AND NOT tg.tgisinternal AND tg.tgtype::int & 7 = 7)
FROM pg_class c
JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('r','p') AND c.relrowsecurity
ORDER BY c.relname COLLATE "C", a.attnum`)
	if err != nil {
		return nil, fmt.Errorf("tenant tables: %w", normalizeNodeError(err))
	}
	byName := map[string]*TenantTable{}
	var names []string
	primaryKeys := map[string]map[int]string{}
	for rows.Next() {
		var table, column, sequence string
		var generated, nextval, guarded bool
		var keyPosition int
		if err := rows.Scan(&table, &column, &generated, &nextval, &sequence, &keyPosition, &guarded); err != nil {
			rows.Close()
			return nil, fmt.Errorf("tenant tables: %w", err)
		}
		entry, ok := byName[table]
		if !ok {
			entry = &TenantTable{Name: table, guarded: guarded}
			byName[table] = entry
			names = append(names, table)
			primaryKeys[table] = map[int]string{}
		}
		if generated || (nextval && sequence == "") {
			rows.Close()
			return nil, fmt.Errorf("tenant tables: %s.%s cannot be archived", table, column)
		}
		entry.Columns = append(entry.Columns, column)
		if sequence != "" && nextval {
			entry.sequences = append(entry.sequences, tenantSequence{column: column, sequence: sequence})
		}
		if keyPosition > 0 {
			primaryKeys[table][keyPosition] = column
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tenant tables: %w", normalizeNodeError(err))
	}
	for _, name := range names {
		keys := primaryKeys[name]
		if len(keys) == 0 {
			return nil, fmt.Errorf("tenant tables: %s has no primary key", name)
		}
		for position := 1; position <= len(keys); position++ {
			column, ok := keys[position]
			if !ok {
				return nil, fmt.Errorf("tenant tables: %s has an expression primary key", name)
			}
			byName[name].primaryKey = append(byName[name].primaryKey, column)
		}
	}
	edges, err := r.raw.Query(ctx, `SELECT child.relname, parent.relname FROM pg_constraint con
JOIN pg_class child ON child.oid = con.conrelid JOIN pg_class parent ON parent.oid = con.confrelid
WHERE con.contype = 'f' AND con.conrelid <> con.confrelid AND child.relnamespace = current_schema()::regnamespace`)
	if err != nil {
		return nil, fmt.Errorf("tenant tables: %w", normalizeNodeError(err))
	}
	references := map[string]map[string]bool{}
	for edges.Next() {
		var child, parent string
		if err := edges.Scan(&child, &parent); err != nil {
			edges.Close()
			return nil, fmt.Errorf("tenant tables: %w", err)
		}
		// Only references between tenant tables order the import; the
		// directory (node_tenants) exists before any of them.
		if byName[child] != nil && byName[parent] != nil {
			if references[child] == nil {
				references[child] = map[string]bool{}
			}
			references[child][parent] = true
		}
	}
	edges.Close()
	if err := edges.Err(); err != nil {
		return nil, fmt.Errorf("tenant tables: %w", normalizeNodeError(err))
	}
	ordered := make([]TenantTable, 0, len(names))
	placed := map[string]bool{}
	for len(ordered) < len(names) {
		progressed := false
		// names is sorted, so ties go by name.
		for _, name := range names {
			if placed[name] {
				continue
			}
			ready := true
			for parent := range references[name] {
				if !placed[parent] {
					ready = false
					break
				}
			}
			if ready {
				placed[name] = true
				ordered = append(ordered, *byName[name])
				progressed = true
				break
			}
		}
		if !progressed {
			return nil, errors.New("tenant tables: foreign keys form a cycle")
		}
	}
	return ordered, nil
}
