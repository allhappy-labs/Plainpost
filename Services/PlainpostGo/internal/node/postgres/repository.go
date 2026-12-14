// Package postgres owns the Sync Node's local PostgreSQL projection.
package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/policy/searchrank"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	nodeconfig "github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantdb"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

//go:embed migrations/*.sql
var embeddedNodeMigrations embed.FS

const (
	ProductionNodeDatabase     = nodeconfig.ProductionNodeDatabase
	ProductionNodeRole         = nodeconfig.ProductionNodeDatabaseRole
	ProductionNodeMigratorRole = nodeconfig.ProductionNodeMigratorDatabaseRole
	productionNodeSearchPath   = "public"
	nodeMigrationLockID        = int64(0x504c41494e4f4445)
	// nodeRuntimeLockID is deliberately distinct from the short migration lock.
	// It is held by one dedicated connection for the complete account-runtime
	// lifetime, including provider I/O, and is never reused as a row lock.
	nodeRuntimeLockID = int64(0x504c4e52554e544d)
)

var ErrRuntimeLockHeld = errors.New("node runtime lock is already held")

var (
	errRuntimeLockConnectionLost = errors.New("node runtime advisory lock connection was lost")
	errRuntimeLockNotHeld        = errors.New("node runtime advisory lock is no longer held by its connection")
	errRuntimeLockReleased       = errors.New("node runtime advisory lock was released")
)

const (
	// defaultRuntimeLockCheckInterval is how often the dedicated lock
	// connection proves it still holds the runtime advisory lock.
	defaultRuntimeLockCheckInterval = 5 * time.Second
	// runtimeLockCheckTimeout bounds one proof. A check that cannot finish in
	// time (for example over a half-open TCP connection) is a loss: pgx closes
	// the connection when the query's context ends, which also releases the
	// lock on the server if the session was still alive. It is generous
	// because a loss stops the Node: a briefly stalled database on Unraid-class
	// storage must not look like a lost lock.
	runtimeLockCheckTimeout = 15 * time.Second
)

// runtimeLockHeldQuery reports whether the current backend holds the
// session-level advisory lock on a bigint key. PostgreSQL shows such a key's
// high 32 bits as classid, its low 32 bits as objid, and objsubid 1.
const runtimeLockHeldQuery = "SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_locks WHERE locktype = 'advisory' AND pid = pg_catalog.pg_backend_pid() AND classid = $1::pg_catalog.int8::pg_catalog.oid AND objid = $2::pg_catalog.int8::pg_catalog.oid AND objsubid = 1 AND granted)"

type nodeMigration struct {
	version  int
	name     string
	contents []byte
	checksum [sha256.Size]byte
	// expand marks a migration that only adds schema an older binary can
	// ignore (a "-- plainpost:expand" header line).
	expand bool
	// noTransaction marks a migration whose statements run one by one,
	// outside a transaction (a "-- plainpost:no-transaction" header line),
	// for CREATE INDEX CONCURRENTLY and VALIDATE CONSTRAINT
	// (migrationStatements).
	noTransaction bool
}

// MigrationAuthorityEntry is the immutable version/name/checksum tuple a
// restored database must reproduce exactly before it may become active.
type MigrationAuthorityEntry struct {
	Version  uint32
	Name     string
	Checksum [32]byte
}

func CurrentMigrationAuthority() ([]MigrationAuthorityEntry, error) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		return nil, err
	}
	result := make([]MigrationAuthorityEntry, len(migrations))
	for i, migration := range migrations {
		result[i] = MigrationAuthorityEntry{Version: uint32(migration.version), Name: migration.name, Checksum: migration.checksum}
	}
	return result, nil
}

type Repository struct {
	// pool sets the resolved tenant on every statement; all tenant data goes
	// through it.
	pool tenantdb.DB
	// raw skips the tenant setting. It is used only by the admin functions
	// and directory files TestRawPoolConfinedToAdminFiles lists: migrating
	// and reading the migration ledger (Ready), the installation-wide runtime
	// lock, single mode's installation-tenant lookup, the production
	// authority check, Close, and the tenant-less queries on node_tenants and
	// node_tenant_runtime_leases (the tenant directory, runtime leases and
	// DueJobTenants).
	raw *pgxpool.Pool
	// projectionSchemaCurrent is set once the schema was seen to hold what projectionSchemaExpressions reads.
	projectionSchemaCurrent atomic.Bool
	// poolStat reads raw's statistics for PoolMetrics; nil without a pool.
	poolStat func() *pgxpool.Stat
	// mode selects how the tenant is resolved (resolveTenant).
	mode tenant.Mode
	// installation caches the single-mode installation tenant once found.
	installation  atomic.Pointer[tenant.ID]
	sequenceStore clientSequenceStore
	// secretNotices is what the secret stores this repository opens follow
	// (FollowSecretNotices).
	secretNotices *secrets.StateNotices
	// admissionReadyUntil is when AdmissionReady's last passed check
	// expires (Unix nanoseconds; zero: none).
	admissionReadyUntil atomic.Int64
	// unstartedHeads is process-local: it measures how long this process has
	// observed a never-started receipt as its mailbox head.
	unstartedHeads unstartedHeadObservations
	// publications orders one account's projection publications in this
	// process (CommitProjectionDelta, ResetMailboxCheckpointWithPublication).
	publications accountLocks
	// bulkPublications bounds the large page commits (bulkPublicationRows or
	// more rows: a first sync's pages) in flight across every tenant.
	bulkPublications chan struct{}
	// firstSyncPages bounds the first-sync pages in flight, from before their
	// fetch to the end of their commit, across every tenant.
	firstSyncPages chan struct{}
	// beforeCommit is a test hook. When set, transact calls it after an
	// attempt's work succeeded, in place of a commit that fails with its
	// error.
	beforeCommit func() error
	// betweenTenantWrites is a test hook for SetTenantLifecycleAndSchedule:
	// it runs after the lifecycle write, and an error fails the write there.
	betweenTenantWrites func() error
	// restoreCommit is a test hook for RestoreTenant: it commits the
	// import's transaction in place of tx.Commit, so a test can fail the
	// COMMIT after or without the server's commit.
	restoreCommit func(ctx context.Context, tx pgx.Tx) error
	// runtimeLockKey and runtimeLockCheckInterval are test hooks for
	// AcquireRuntimeLock. Zero values select nodeRuntimeLockID and
	// defaultRuntimeLockCheckInterval.
	runtimeLockKey           int64
	runtimeLockCheckInterval time.Duration
	// ingestHooks run inside CommitProjectionDelta for newly arrived mail.
	ingestHooks *ingest.Registry
	// projectionCommitted is told each committed projection publication
	// (OnProjectionCommitted).
	projectionCommitted atomic.Pointer[func(tenant.ID, identity.AccountID)]
	// ingestHookRetried is told each committed page that left an ingest hook
	// retry (OnIngestHookRetry).
	ingestHookRetried atomic.Pointer[func(tenant.ID, identity.AccountID)]
	// sealer seals and opens content columns (SetContentSealer). Unset, every
	// seal and open is refused with tenantkeys.ErrUnavailable.
	sealer atomic.Pointer[contentseal.Sealer]
	// segmentsOpened counts the draft segments openSegments has opened, so a
	// test can see that a range read opens only the segments it covers.
	segmentsOpened atomic.Int64
	// contentBackfillHook is a test hook. When set, SealContentBatch calls it
	// once a batch's rows are locked and read, before it updates them, with
	// the rows locked and the plaintext bytes the batch (re)seals.
	contentBackfillHook func(ctx context.Context, family contentseal.Family, rows int, plaintextBytes int64)
	// searchBodyIndexOn is the cell's PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT.
	// The zero value is off, so an unconfigured repository fails closed
	// (SetSearchBodyIndexDefault).
	searchBodyIndexOn atomic.Bool
	// mailboxesPerTenant is PLAINPOST_NODE_MAILBOXES_PER_TENANT; zero is no
	// cap (SetMailboxesPerTenant).
	mailboxesPerTenant atomic.Int64
	// searchRebuildWakes holds each running Rebuilder's wake by tenant
	// and account; PutSearchSettings calls it after it commits.
	searchRebuildWakes searchRebuildWakes
	// searchRebuildHook is a test hook. When set, RebuildSearchBatch calls it
	// once a mailbox's batch rows are locked and read, before it rewrites
	// them; an error fails that mailbox's batch.
	searchRebuildHook func(ctx context.Context, logical identity.LogicalMailboxID) error
	// searchReconcileScanHook is a test hook, told each mail account whose
	// rows ReconcileSearchScopes read.
	searchReconcileScanHook func(logical identity.LogicalMailboxID)
}

func validTenancy(mode tenant.Mode) error {
	if mode != tenant.Single && mode != tenant.Multi {
		return fmt.Errorf("node tenancy %q is not single or multi", mode)
	}
	return nil
}

func newRepository(pool *pgxpool.Pool, mode tenant.Mode) *Repository {
	if mode == "" {
		mode = tenant.Single
	}
	repository := &Repository{raw: pool, mode: mode, secretNotices: secrets.NewStateNotices(), bulkPublications: make(chan struct{}, bulkPublicationSlots(pool)), firstSyncPages: make(chan struct{}, firstSyncPageSlots(pool))}
	repository.pool = tenantdb.New(pool, repository.resolveTenant)
	if pool != nil {
		repository.poolStat = pool.Stat
		trackRepository(repository)
	}
	return repository
}

// Tenancy reports whether the repository serves one installation tenant
// (single) or the context's tenant (multi).
func (r *Repository) Tenancy() tenant.Mode {
	if r == nil || r.mode == "" {
		return tenant.Single
	}
	return r.mode
}

// resolveTenant is the tenantdb resolver. Multi mode takes the context's
// tenant and refuses without one. Single mode uses the installation tenant;
// before the tenant schema exists it reports ok=false, so statements run
// without the setting.
func (r *Repository) resolveTenant(ctx context.Context) (tenant.ID, bool, error) {
	contextID, hasContextID := tenant.IDFrom(ctx)
	if r.Tenancy() == tenant.Multi {
		if !hasContextID {
			return tenant.ID{}, false, tenant.ErrNoTenant
		}
		return contextID, true, nil
	}
	installation, found, err := r.installationTenant(ctx)
	if err != nil || !found {
		return tenant.ID{}, false, err
	}
	if hasContextID && contextID != installation {
		return tenant.ID{}, false, tenant.ErrTenantMismatch
	}
	return installation, true, nil
}

// installationTenant looks the single-mode tenant up through the raw pool.
// The lookup only reads, so a read-only replica or standby can serve; the
// tenant is created by Migrate and InstallationTenant. Only a found tenant is
// cached: a repository opened before Migrate picks the tenant up once the
// schema has it. A missing tenant table means "no tenant yet" only while
// 0070 is not in the ledger; after that it is a broken database.
func (r *Repository) installationTenant(ctx context.Context) (tenant.ID, bool, error) {
	if cached := r.installation.Load(); cached != nil {
		return *cached, true, nil
	}
	if r.raw == nil {
		return tenant.ID{}, false, nil
	}
	var value string
	if err := r.raw.QueryRow(ctx, "SELECT tenant_id::text FROM node_tenants WHERE installation").Scan(&value); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return tenant.ID{}, false, nil
		}
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "42P01" {
			migrated, ledgerErr := r.tenancyMigrated(ctx)
			if ledgerErr != nil {
				return tenant.ID{}, false, fmt.Errorf("installation tenant: %w", ledgerErr)
			}
			if !migrated {
				return tenant.ID{}, false, nil
			}
		}
		return tenant.ID{}, false, fmt.Errorf("installation tenant: %w", err)
	}
	id, err := tenant.ParseID(value)
	if err != nil {
		return tenant.ID{}, false, fmt.Errorf("installation tenant: %w", err)
	}
	r.installation.Store(&id)
	return id, true, nil
}

// tenancyMigrated reports whether the ledger records the tenant migration.
func (r *Repository) tenancyMigrated(ctx context.Context) (bool, error) {
	var ledger bool
	if err := r.raw.QueryRow(ctx, "SELECT to_regclass('node_schema_migrations') IS NOT NULL").Scan(&ledger); err != nil || !ledger {
		return false, err
	}
	var migrated bool
	err := r.raw.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM node_schema_migrations WHERE version = $1)", tenantMigrationVersion).Scan(&migrated)
	return migrated, err
}

// TenantOf is the tenant ctx's statements run as: the installation tenant
// (single mode) or the context's tenant (multi mode). Without one it returns
// tenant.ErrNoTenant. It is the content sealer's tenant source.
func (r *Repository) TenantOf(ctx context.Context) (tenant.ID, error) {
	id, ok, err := r.resolveTenant(ctx)
	if err != nil {
		return tenant.ID{}, err
	}
	if !ok {
		return tenant.ID{}, tenant.ErrNoTenant
	}
	return id, nil
}

// SetContentSealer installs the process's one content sealer. It is called
// once per process, before the repository serves any tenant; a repository
// without one refuses every seal and open with tenantkeys.ErrUnavailable.
func (r *Repository) SetContentSealer(s *contentseal.Sealer) {
	r.sealer.Store(s)
}

// ContentSealer is the sealer SetContentSealer installed, or nil. Features
// that write sealed columns in their own statements (notification events)
// seal with it.
func (r *Repository) ContentSealer() *contentseal.Sealer {
	if r == nil {
		return nil
	}
	return r.sealer.Load()
}

// warmContentKey looks the context tenant's data key up before a write
// transaction begins, so a cache miss (an OpenBao unwrap, bounded at 5 s)
// never runs while the transaction holds row locks: the seals and opens
// inside it then hit the cache. It is best effort. A key that cannot be had
// is reported by the statements that need it, and a transaction that seals
// nothing is not refused for it.
func (r *Repository) warmContentKey(ctx context.Context) {
	if sealer := r.ContentSealer(); sealer != nil {
		_, _ = sealer.CurrentVersion(ctx)
	}
}

// tenantOf names the tenant of ctx for process-local state; it is the zero ID
// when no tenant applies (no tenant schema yet) or none can be resolved.
func (r *Repository) tenantOf(ctx context.Context) tenant.ID {
	id, ok, err := r.resolveTenant(ctx)
	if err != nil || !ok {
		return tenant.ID{}
	}
	return id
}

// runtimeLockLease owns the dedicated PostgreSQL connection which carries the
// process-wide advisory lock. Its loss channel is intentionally separate from
// ordinary pool health: a replacement pooled connection cannot inherit a
// session-scoped advisory lock, so a supervisor must fail closed instead of
// continuing after this connection disappears.
//
// pgx notices that a connection died only when an operation on it fails, and
// pgxpool never health-checks an acquired connection, so an idle lock
// connection would never report a server-side termination. The lease therefore
// supervises its connection: every check interval it proves, on that
// connection, that the backend still holds the advisory lock. A failed or
// timed-out proof, or a lock that is no longer held, reports a loss.
//
// PostgreSQL releases the lock as soon as the session ends, so another process
// can acquire it before this lease notices. That window is at most one check
// interval plus runtimeLockCheckTimeout (5 s + 15 s by default); callers that
// rely on single-process ownership must tolerate it.
//
// The type stays package-private because only the sync supervisor may hold a
// runtime lease. Its exported methods allow that supervisor to consume the
// lease without exposing construction or database connection details.
type runtimeLockLease struct {
	connection *pgxpool.Conn
	key        int64
	done       chan struct{}
	lost       chan error
	release    sync.Once
	// connectionSlot (capacity 1) serializes every use of connection after
	// acquisition: the supervisor's checks, Check, and Release's unlock and
	// return to the pool. It is a channel so Check can stop waiting when its
	// context ends.
	connectionSlot chan struct{}
}

func newRuntimeLockLease(connection *pgxpool.Conn, key int64, interval time.Duration) *runtimeLockLease {
	// pgxpool.Conn becomes invalid concurrently with Release. Capture the
	// PgConn cleanup channel while the lease still owns the pooled connection;
	// the watcher dereferences connection only while holding connectionSlot and only
	// before Release has begun.
	cleanupDone := connection.Conn().PgConn().CleanupDone()
	lease := &runtimeLockLease{
		connection:     connection,
		key:            key,
		done:           make(chan struct{}),
		lost:           make(chan error, 1),
		connectionSlot: make(chan struct{}, 1),
	}
	go lease.supervise(cleanupDone, interval)
	return lease
}

// supervise is the only goroutine that writes to or closes lost.
func (lease *runtimeLockLease) supervise(cleanupDone <-chan struct{}, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-lease.done:
			close(lease.lost)
			return
		case <-cleanupDone:
			lease.report(errRuntimeLockConnectionLost)
			return
		case <-ticker.C:
			if err := lease.check(); err != nil {
				lease.report(err)
				return
			}
		}
	}
}

// report publishes a loss unless Release has begun. A caller may be releasing
// normally while pgx finishes cleanup; shutdown then already owns the outcome
// and must not see a spurious lock-loss fatality.
func (lease *runtimeLockLease) report(err error) {
	select {
	case <-lease.done:
	default:
		lease.lost <- err
	}
	close(lease.lost)
}

func (lease *runtimeLockLease) lockConnection()   { lease.connectionSlot <- struct{}{} }
func (lease *runtimeLockLease) unlockConnection() { <-lease.connectionSlot }

// check proves on the lock connection that its backend still holds the lock.
// It returns nil without touching the connection once Release has begun.
func (lease *runtimeLockLease) check() error {
	lease.lockConnection()
	defer lease.unlockConnection()
	select {
	case <-lease.done:
		return nil
	default:
	}
	return lease.proveHeld(context.Background())
}

// Check proves once, now, on the lock connection that its backend still holds
// the lock. It returns nil only for that proof. It returns
// errRuntimeLockConnectionLost when the query fails or does not finish,
// errRuntimeLockNotHeld when the lock is gone from a live session,
// errRuntimeLockReleased once Release has begun, and ctx's error when ctx ends
// while a periodic check still holds the connection. Unlike Lost, it does not
// wait for the next check interval, so a caller that sees another database
// failure can ask whether the same outage ended the lock session.
func (lease *runtimeLockLease) Check(ctx context.Context) error {
	if lease == nil || ctx == nil {
		return errRuntimeLockReleased
	}
	select {
	case lease.connectionSlot <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("check node runtime advisory lock: %w", ctx.Err())
	}
	defer lease.unlockConnection()
	select {
	case <-lease.done:
		return errRuntimeLockReleased
	default:
	}
	return lease.proveHeld(ctx)
}

// proveHeld runs the pg_locks proof on connection, bounded by ctx and
// runtimeLockCheckTimeout. The caller holds connectionSlot.
func (lease *runtimeLockLease) proveHeld(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, runtimeLockCheckTimeout)
	defer cancel()
	classID, objectID := advisoryLockKeyParts(lease.key)
	held := false
	if err := lease.connection.QueryRow(ctx, runtimeLockHeldQuery, classID, objectID).Scan(&held); err != nil {
		return errRuntimeLockConnectionLost
	}
	if !held {
		return errRuntimeLockNotHeld
	}
	return nil
}

// advisoryLockKeyParts splits a bigint advisory-lock key into the unsigned
// classid and objid values pg_locks shows for it.
func advisoryLockKeyParts(key int64) (int64, int64) {
	unsigned := uint64(key)
	return int64(unsigned >> 32), int64(unsigned & 0xffffffff)
}

// Lost closes without a value after normal Release and yields exactly one
// error if the lock connection fails its supervision (it closed, a check
// failed or timed out, or the lock is no longer held) before Release.
func (lease *runtimeLockLease) Lost() <-chan error {
	if lease == nil {
		return nil
	}
	return lease.lost
}

// Release relinquishes the session-scoped advisory lock and returns its
// dedicated connection to the pool. Runtime cancellation reaches this through
// sync.Runtime's deferred lifecycle cleanup. It waits for a check in progress.
func (lease *runtimeLockLease) Release() {
	if lease == nil {
		return
	}
	lease.release.Do(func() {
		close(lease.done)
		lease.lockConnection()
		defer lease.unlockConnection()
		unlockCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = lease.connection.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", lease.key)
		lease.connection.Release()
	})
}

func Open(ctx context.Context, url string) (*Repository, error) {
	return OpenTenancy(ctx, url, tenant.Single)
}

// OpenTenancy opens a development or acceptance repository in mode.
func OpenTenancy(ctx context.Context, url string, mode tenant.Mode) (*Repository, error) {
	if err := validTenancy(mode); err != nil {
		return nil, err
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse node database URL: %w", err)
	}
	configurePool(cfg)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return newRepository(pool, mode), nil
}

// OpenProduction opens the Node's one permitted production authority and
// proves the connected PostgreSQL identity before callers may migrate. Generic
// Open remains for development and disposable acceptance topologies.
func OpenProduction(ctx context.Context, rawURL string) (*Repository, error) {
	return OpenProductionTenancy(ctx, rawURL, tenant.Single)
}

// OpenProductionTenancy is OpenProduction in mode.
func OpenProductionTenancy(ctx context.Context, rawURL string, mode tenant.Mode) (*Repository, error) {
	if err := validTenancy(mode); err != nil {
		return nil, err
	}
	if err := ValidateProductionURL(rawURL); err != nil {
		return nil, err
	}
	return openProductionAuthority(ctx, rawURL, mode, false)
}

// OpenProductionMigration opens the authority of
// PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE's readers (operations migrate
// and the tenant archive commands): the Node role, as a single Node migrates
// itself, or in multi mode the hosted migrator, which bypasses row-level
// security and owns the Node database. The serving openers never accept the
// migrator.
func OpenProductionMigration(ctx context.Context, rawURL string, mode tenant.Mode) (*Repository, error) {
	if err := validTenancy(mode); err != nil {
		return nil, err
	}
	if ValidateProductionURL(rawURL) == nil {
		return openProductionAuthority(ctx, rawURL, mode, false)
	}
	if mode != tenant.Multi || ValidateProductionMigratorURL(rawURL) != nil {
		return nil, errors.New("production Node database URL is unavailable")
	}
	return openProductionAuthority(ctx, rawURL, mode, true)
}

// OpenProductionRestored opens only an opaque coordinator-selected restore
// database under the ordinary Node role.
func OpenProductionRestored(ctx context.Context, rawURL string) (*Repository, error) {
	if err := ValidateProductionRestoredURL(rawURL); err != nil {
		return nil, err
	}
	return openProductionAuthority(ctx, rawURL, tenant.Single, false)
}

func openProductionAuthority(ctx context.Context, rawURL string, mode tenant.Mode, migrator bool) (*Repository, error) {
	poolConfig, err := pgxpool.ParseConfig(rawURL)
	if err != nil {
		return nil, errors.New("production Node database URL is unavailable")
	}
	poolConfig.ConnConfig.RuntimeParams = map[string]string{"search_path": productionNodeSearchPath}
	configurePool(poolConfig)
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("open production Node database pool: %w", err)
	}
	repository := newRepository(pool, mode)
	if err := repository.validateProductionAuthority(ctx, poolConfig.ConnConfig.Database, migrator); err != nil {
		repository.Close()
		return nil, errors.New("production Node database authority is unavailable")
	}
	return repository, nil
}

// ValidateProductionURL rejects every authority other than the one Node
// database and role, before pgx can attempt a connection.
func ValidateProductionURL(rawURL string) error {
	return validateProductionURL(rawURL, nodeconfig.ValidateProductionDatabaseURL, ProductionNodeRole, false)
}

func ValidateProductionRestoredURL(rawURL string) error {
	return validateProductionURL(rawURL, nodeconfig.ValidateProductionRestoreDatabaseURL, ProductionNodeRole, true)
}

// ValidateProductionMigratorURL is ValidateProductionURL for the hosted
// migrator role, which only OpenProductionMigration accepts.
func ValidateProductionMigratorURL(rawURL string) error {
	return validateProductionURL(rawURL, nodeconfig.ValidateProductionMigratorDatabaseURL, ProductionNodeMigratorRole, false)
}

func validateProductionURL(rawURL string, validate func(string) error, role string, restored bool) error {
	if err := validate(rawURL); err != nil {
		return errors.New("production Node database URL is unavailable")
	}
	poolConfig, err := pgxpool.ParseConfig(rawURL)
	validDatabase := poolConfig.ConnConfig.Database == ProductionNodeDatabase
	if restored {
		validDatabase = strings.HasPrefix(poolConfig.ConnConfig.Database, "restore_") && len(poolConfig.ConnConfig.Database) == len("restore_")+32
		if validDatabase {
			for _, c := range poolConfig.ConnConfig.Database[len("restore_"):] {
				if !((c >= 'a' && c <= 'f') || (c >= '0' && c <= '9')) {
					validDatabase = false
					break
				}
			}
		}
	}
	if err != nil || poolConfig.ConnConfig.User != role || !validDatabase || poolConfig.ConnConfig.TLSConfig == nil || len(poolConfig.ConnConfig.Fallbacks) != 0 {
		return errors.New("production Node database URL is unavailable")
	}
	return nil
}

// validateProductionAuthority proves the connected role. The Node role owns
// nothing, inherits nothing and bypasses no row-level security. The hosted
// cell's migrator bypasses row-level security and owns the Node database
// and no other; it belongs to no role, so its INHERIT default reaches
// nothing. Neither may be elevated, hold memberships or connect to another
// database.
func (r *Repository) validateProductionAuthority(ctx context.Context, expectedDatabase string, migrator bool) error {
	if r == nil || r.raw == nil {
		return errors.New("production Node database pool is unavailable")
	}
	var database, currentRole, sessionRole, searchPath string
	var superuser, createDatabase, createRole, inherit, replication, bypassRLS, databaseOwner, noMembership, ownsNoDatabase, ownsNoOtherDatabase, onlyNodeConnect bool
	err := r.raw.QueryRow(ctx, `SELECT current_database(), current_user, session_user,
		current_setting('search_path'), role.rolsuper, role.rolcreatedb,
		role.rolcreaterole, role.rolinherit, role.rolreplication,
		role.rolbypassrls, database.datdba = role.oid,
		NOT EXISTS (SELECT 1 FROM pg_auth_members AS membership WHERE membership.member = role.oid),
		NOT EXISTS (SELECT 1 FROM pg_database AS owned WHERE owned.datdba = role.oid),
		NOT EXISTS (SELECT 1 FROM pg_database AS owned WHERE owned.datdba = role.oid AND owned.datname <> current_database()),
		NOT EXISTS (
			SELECT 1 FROM pg_database AS candidate
			WHERE candidate.datallowconn AND NOT candidate.datistemplate
				AND candidate.datname NOT IN ($1, $2)
				AND has_database_privilege(role.oid, candidate.oid, 'CONNECT')
		)
		FROM pg_roles AS role
		JOIN pg_database AS database ON database.datname = current_database()
		WHERE role.rolname = current_user`, expectedDatabase, ProductionNodeDatabase).Scan(
		&database, &currentRole, &sessionRole, &searchPath, &superuser,
		&createDatabase, &createRole, &inherit, &replication, &bypassRLS,
		&databaseOwner, &noMembership, &ownsNoDatabase, &ownsNoOtherDatabase, &onlyNodeConnect,
	)
	if err != nil || database != expectedDatabase || searchPath != productionNodeSearchPath || superuser || createDatabase || createRole || replication || !noMembership || !onlyNodeConnect {
		return errors.New("production Node database authority is unavailable")
	}
	if migrator {
		if expectedDatabase != ProductionNodeDatabase || currentRole != ProductionNodeMigratorRole || sessionRole != ProductionNodeMigratorRole || !bypassRLS || !databaseOwner || !ownsNoOtherDatabase {
			return errors.New("production Node database authority is unavailable")
		}
		return nil
	}
	if currentRole != ProductionNodeRole || sessionRole != ProductionNodeRole || inherit || bypassRLS || databaseOwner || !ownsNoDatabase {
		return errors.New("production Node database authority is unavailable")
	}
	return nil
}
func openSchema(ctx context.Context, url, schema string) (*Repository, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse node database URL: %w", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	configurePool(cfg)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return newRepository(pool, tenant.Single), nil
}
func (r *Repository) Close() {
	untrackRepository(r)
	r.raw.Close()
}

// configurePool applies the process's pool size (SetPoolSize) and session
// timeouts (SetDatabaseTimeouts) to cfg, replacing whatever the URL set. The
// timeouts are startup parameters, so every connection starts with them, the
// migration connection included (Migrate lifts them for itself), and a role's
// own settings never loosen them.
func configurePool(cfg *pgxpool.Config) {
	size := processPoolSize()
	cfg.MaxConns = size.MaxConns
	cfg.MinConns = min(size.MinConns, size.MaxConns)
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	for name, value := range sessionTimeoutParams() {
		cfg.ConnConfig.RuntimeParams[name] = value
	}
}

// AcquireRuntimeLock establishes the one cross-process ownership token for a
// node projection.  PostgreSQL advisory locks are connection-scoped, so the
// returned lease owns both the exact locked connection and its cleanup;
// callers must retain it until every provider session has closed and must fail
// closed when Lost reports a loss. The lease checks its connection
// periodically, so a loss is reported within one check interval plus the
// check timeout even while the connection is otherwise idle.
func (r *Repository) AcquireRuntimeLock(ctx context.Context) (*runtimeLockLease, error) {
	if r == nil || r.raw == nil {
		return nil, errors.New("node runtime repository is unavailable")
	}
	connection, err := r.raw.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire node runtime lock connection: %w", err)
	}
	key := r.runtimeLockKey
	if key == 0 {
		key = nodeRuntimeLockID
	}
	interval := r.runtimeLockCheckInterval
	if interval <= 0 {
		interval = defaultRuntimeLockCheckInterval
	}
	locked := false
	if err := connection.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&locked); err != nil {
		connection.Release()
		return nil, fmt.Errorf("acquire node runtime lock: %w", err)
	}
	if !locked {
		connection.Release()
		return nil, ErrRuntimeLockHeld
	}
	return newRuntimeLockLease(connection, key, interval), nil
}

func (r *Repository) EnsureAccount(ctx context.Context, id identity.AccountID) error {
	if id.IsZero() {
		return mail.ErrConflict
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1) ON CONFLICT(tenant_id,id) DO NOTHING", id.String()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO node_projection_heads(account_id) VALUES($1) ON CONFLICT DO NOTHING", id.String())
		return err
	})
}

func (r *Repository) EnsureProviderMailbox(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, provider string, epoch uint64) error {
	mailbox := mail.ProviderMailbox{ID: provider, Epoch: epoch}
	if err := mailbox.Validate(); err != nil {
		return err
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		var accountExists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_accounts WHERE id=$1)", account.String()).Scan(&accountExists); err != nil {
			return err
		}
		if !accountExists {
			return mail.ErrNotFound
		}
		if _, err := tx.Exec(ctx, insertLogicalMailboxSQL, account.String(), logical.Bytes()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_search_revisions(account_id,logical_mailbox) VALUES($1,$2) ON CONFLICT DO NOTHING", account.String(), logical.Bytes()); err != nil {
			return err
		}
		var active uint64
		err := tx.QueryRow(ctx, "SELECT epoch FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND active FOR NO KEY UPDATE", account.String(), logical.Bytes(), provider).Scan(&active)
		if errors.Is(err, pgx.ErrNoRows) {
			_, err = tx.Exec(ctx, "INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,active) VALUES($1,$2,$3,$4,true)", account.String(), logical.Bytes(), provider, epoch)
			return err
		}
		if err != nil {
			return err
		}
		if active == epoch {
			return nil
		}
		if active > epoch {
			return mail.ErrStaleEpoch
		}
		var specialUse string
		err = tx.QueryRow(ctx, "SELECT special_use FROM node_provider_mailbox_roles WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND provider_epoch=$4", account.String(), logical.Bytes(), provider, active).Scan(&specialUse)
		hasRole := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err = tx.Exec(ctx, "UPDATE node_provider_mailboxes SET active=false WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4 AND active", account.String(), logical.Bytes(), provider, active); err != nil {
			return err
		}
		// Role metadata describes active membership only. Remove the inactive
		// epoch before creating its replacement so the unique named-role
		// invariant remains true through provider UIDVALIDITY rollover.
		if hasRole {
			if _, err = tx.Exec(ctx, "DELETE FROM node_provider_mailbox_roles WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND provider_epoch=$4", account.String(), logical.Bytes(), provider, active); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, "INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,active) VALUES($1,$2,$3,$4,true)", account.String(), logical.Bytes(), provider, epoch)
		if err != nil {
			return err
		}
		if !hasRole {
			return nil
		}
		// Task 3's role metadata decorates the existing active provider source.
		// Provider UIDVALIDITY advancement preserves the role while keeping the
		// logical authority_epoch independent from provider epoch.
		_, err = tx.Exec(ctx, "INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,$3,$4,$5)", account.String(), logical.Bytes(), provider, epoch, specialUse)
		return err
	})
}

// EnsureProviderMailboxRole decorates one active provider generation with a
// stable special-use role. Repeating the exact assignment is idempotent;
// changing an existing role or assigning a role to a second mailbox fails
// closed rather than silently rewriting the provider catalog.
func (r *Repository) EnsureProviderMailboxRole(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerMailbox string, epoch uint64, specialUse provider.SpecialUse) error {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return mail.ErrConflict
	}
	if (&mail.ProviderMailbox{ID: providerMailbox, Epoch: epoch}).Validate() != nil || !acceptedProviderMailboxRole(specialUse) {
		return mail.ErrConflict
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		var activeEpoch uint64
		err := tx.QueryRow(ctx, `SELECT epoch FROM node_provider_mailboxes
			WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND active
			FOR NO KEY UPDATE`, account.String(), logical.Bytes(), providerMailbox).Scan(&activeEpoch)
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.ErrNotFound
		}
		if err != nil {
			return err
		}
		if activeEpoch != epoch {
			if activeEpoch > epoch {
				return mail.ErrStaleEpoch
			}
			return mail.ErrConflict
		}

		var otherMailbox string
		var otherEpoch uint64
		err = tx.QueryRow(ctx, `SELECT provider_mailbox_id,provider_epoch
			FROM node_provider_mailbox_roles
			WHERE account_id=$1 AND logical_mailbox=$2 AND special_use=$3
			FOR UPDATE`, account.String(), logical.Bytes(), string(specialUse)).Scan(&otherMailbox, &otherEpoch)
		if err == nil {
			if otherMailbox != providerMailbox || otherEpoch != epoch {
				return mail.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		var existingRole string
		err = tx.QueryRow(ctx, `SELECT special_use FROM node_provider_mailbox_roles
			WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND provider_epoch=$4
			FOR UPDATE`, account.String(), logical.Bytes(), providerMailbox, epoch).Scan(&existingRole)
		if err == nil {
			if existingRole != string(specialUse) {
				return mail.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use)
			VALUES($1,$2,$3,$4,$5)`, account.String(), logical.Bytes(), providerMailbox, epoch, string(specialUse))
		return err
	})
}

func acceptedProviderMailboxRole(role provider.SpecialUse) bool {
	switch role {
	case provider.SpecialUseInbox, provider.SpecialUseSent, provider.SpecialUseDrafts, provider.SpecialUseTrash, provider.SpecialUseJunk, provider.SpecialUseArchive, provider.SpecialUseAll:
		return true
	default:
		return false
	}
}

// EnsureGenericProviderSession durably assigns one generic provider mailbox
// and its non-secret transport profile. The mailbox credential is deliberately
// separate and must be written through SecretStore by the acceptance/operator
// owner; this method never accepts or persists credential bytes.
func (r *Repository) EnsureGenericProviderSession(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerMailbox string, epoch uint64, config provider.SessionConfig) error {
	if err := r.EnsureProviderMailbox(ctx, account, logical, providerMailbox, epoch); err != nil {
		return err
	}
	return r.SaveGenericProviderSession(ctx, account, logical, config)
}

// SaveGenericProviderSession persists a validated non-secret generic profile
// after its logical mailbox has been reserved. An existing row must be
// semantically identical; PostgreSQL normalizes JSONB whitespace, so a byte
// comparison would incorrectly reject an idempotent rerun. Acceptance setup
// never silently rewrites a live provider owner.
func (r *Repository) SaveGenericProviderSession(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, config provider.SessionConfig) error {
	if config.Account != account || config.Logical != logical || config.Provider != provider.ProviderGeneric || config.Generic == nil {
		return provider.ErrInvalid
	}
	if err := provider.ValidateSessionConfig(config); err != nil {
		return provider.ErrInvalid
	}
	profile, err := json.Marshal(config.Generic)
	if err != nil {
		return provider.ErrInvalid
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		if err := r.checkMailboxCap(ctx, tx, account, logical); err != nil {
			return err
		}
		result, err := tx.Exec(ctx, `INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,generic_profile,enabled)
			VALUES($1,$2,'generic',$3,$4,$5,true) ON CONFLICT(tenant_id,account_id,logical_mailbox) DO NOTHING`,
			account.String(), logical.Bytes(), config.IMAPUsername, config.SMTPUsername, profile)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 1 {
			return claimConfiguredLogicalMailbox(ctx, tx, account, logical, true)
		}
		var existingKind, existingIMAP, existingSMTP string
		var sameProfile bool
		var enabled bool
		if err := tx.QueryRow(ctx, `SELECT provider_kind,imap_username,smtp_username,generic_profile = $3::jsonb,enabled
			FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2`, account.String(), logical.Bytes(), profile).Scan(&existingKind, &existingIMAP, &existingSMTP, &sameProfile, &enabled); err != nil {
			return err
		}
		if existingKind != string(provider.ProviderGeneric) || existingIMAP != config.IMAPUsername || existingSMTP != config.SMTPUsername || !enabled || !sameProfile {
			return provider.ErrConflict
		}
		return claimConfiguredLogicalMailbox(ctx, tx, account, logical, false)
	})
}

// RuntimeProviderMailboxView is one enabled provider view paired with its
// durable session configuration. It contains no credential,
// endpoint override, raw secret reference, or caller-selected transport.
type RuntimeProviderMailboxView struct {
	Account         identity.AccountID
	ProviderMailbox provider.MailboxRef
	Session         provider.SessionConfig
	// RawProviderIDs is the logical mailbox's sticky identifier namespace:
	// true keeps raw Gmail X-GM-MSGID/X-GM-THRID values, false namespaces them
	// per logical mailbox. It never follows primary promotion.
	RawProviderIDs bool
}

// LoadRuntimeAccount returns the node's single enrolled account independently
// of enabled provider views. Runtime bootstrap needs this identity even when
// configuration intentionally enables zero views, so account-scoped outbox
// replay and durable recovery cannot disappear with the worker set.
func (r *Repository) LoadRuntimeAccount(ctx context.Context) (identity.AccountID, error) {
	if r == nil || r.pool == nil {
		return identity.AccountID{}, mail.ErrConflict
	}
	accounts, err := r.pool.Query(ctx, "SELECT id::text FROM node_accounts ORDER BY id LIMIT 2")
	if err != nil {
		return identity.AccountID{}, normalizeNodeError(err)
	}
	defer accounts.Close()
	var account identity.AccountID
	count := 0
	for accounts.Next() {
		var raw string
		if err := accounts.Scan(&raw); err != nil {
			return identity.AccountID{}, normalizeNodeError(err)
		}
		parsed, err := identity.ParseAccountID(raw)
		if err != nil {
			return identity.AccountID{}, mail.ErrConflict
		}
		account = parsed
		count++
	}
	if err := accounts.Err(); err != nil {
		return identity.AccountID{}, normalizeNodeError(err)
	}
	if count == 0 {
		return identity.AccountID{}, mail.ErrNotFound
	}
	if count != 1 {
		return identity.AccountID{}, mail.ErrConflict
	}
	return account, nil
}

// LoadRuntimeProviderMailboxViewsForAccount returns only enabled provider
// views for the supplied singleton account. It never infers account
// identity from those rows: an empty result remains a valid enrolled account
// configuration.
func (r *Repository) LoadRuntimeProviderMailboxViewsForAccount(ctx context.Context, account identity.AccountID, maxLogicalMailboxes, maxProviderMailboxes int) ([]RuntimeProviderMailboxView, error) {
	if r == nil || r.pool == nil || account.IsZero() || maxLogicalMailboxes < 1 || maxProviderMailboxes < 1 || maxProviderMailboxes > 4096 {
		return nil, mail.ErrConflict
	}

	rows, err := r.pool.Query(ctx, `SELECT config.logical_mailbox,provider.provider_mailbox_id,provider.epoch,config.provider_kind,config.imap_username,config.smtp_username,config.generic_profile,config.oauth_client,config.gmail_authentication,logical.raw_provider_ids,
			COALESCE((SELECT imports.generation FROM node_provider_imports AS imports WHERE imports.account_id=config.account_id AND imports.logical_mailbox=config.logical_mailbox),0)
		FROM node_provider_session_configs AS config
		JOIN node_logical_mailboxes AS logical
		  ON logical.account_id=config.account_id
		 AND logical.id=config.logical_mailbox
		JOIN node_provider_mailboxes AS provider
		  ON provider.account_id=config.account_id
		 AND provider.logical_mailbox=config.logical_mailbox
		 AND provider.active
		WHERE config.account_id=$1 AND config.enabled
		ORDER BY config.logical_mailbox,provider.provider_mailbox_id,provider.epoch
		LIMIT $2`, account.String(), maxProviderMailboxes+1)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	mailboxes := make([]RuntimeProviderMailboxView, 0, maxProviderMailboxes)
	logical := make(map[identity.LogicalMailboxID]struct{})
	for rows.Next() {
		var rawLogical []byte
		var providerMailbox string
		var epoch uint64
		var providerKind string
		var imapUsername, smtpUsername string
		var rawProfile []byte
		var oauthClient, gmailAuthentication string
		var rawProviderIDs bool
		var credentialGeneration uint64
		if err := rows.Scan(&rawLogical, &providerMailbox, &epoch, &providerKind, &imapUsername, &smtpUsername, &rawProfile, &oauthClient, &gmailAuthentication, &rawProviderIDs, &credentialGeneration); err != nil {
			return nil, normalizeNodeError(err)
		}
		logicalMailbox, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil || providerMailbox == "" || epoch == 0 || imapUsername == "" || smtpUsername == "" {
			return nil, mail.ErrConflict
		}
		if len(mailboxes) == maxProviderMailboxes {
			return nil, mail.ErrConflict
		}
		logical[logicalMailbox] = struct{}{}
		if len(logical) > maxLogicalMailboxes {
			return nil, mail.ErrConflict
		}
		ref := provider.MailboxRef{Logical: logicalMailbox, Provider: mail.ProviderMailbox{ID: providerMailbox, Epoch: epoch}}
		if err := ref.Validate(); err != nil {
			return nil, mail.ErrConflict
		}
		// An imported credential's generation makes a replaced credential a
		// changed configuration, so reconfiguration reopens its session owner.
		config := provider.SessionConfig{Account: account, Logical: logicalMailbox, IMAPUsername: imapUsername, SMTPUsername: smtpUsername, CredentialGeneration: credentialGeneration}
		if config.GoogleOAuthClient, err = sessionOAuthClient(oauthClient); err != nil {
			return nil, mail.ErrConflict
		}
		if config.GmailAuthentication, err = sessionGmailAuthentication(gmailAuthentication); err != nil {
			return nil, mail.ErrConflict
		}
		switch providerKind {
		case string(provider.ProviderGmail):
			config.Provider = provider.ProviderGmail
		case string(provider.ProviderGeneric):
			if len(rawProfile) == 0 || json.Unmarshal(rawProfile, &config.Generic) != nil {
				return nil, mail.ErrConflict
			}
			config.Provider = provider.ProviderGeneric
		default:
			return nil, mail.ErrConflict
		}
		if err := provider.ValidateSessionConfig(config); err != nil {
			return nil, mail.ErrConflict
		}
		included, err := syncProviderMailboxIncluded(providerKind, rawProfile, providerMailbox)
		if err != nil {
			return nil, mail.ErrConflict
		}
		if !included {
			continue
		}
		mailboxes = append(mailboxes, RuntimeProviderMailboxView{
			Account:         account,
			ProviderMailbox: ref,
			Session:         config,
			RawProviderIDs:  rawProviderIDs,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return mailboxes, nil
}

// syncProviderMailboxIncluded is the one durable provider-view selection rule
// shared by Runtime mailbox loading and client projection scope. Mutation-only
// generic mailboxes remain active for role resolution, but do not participate
// in the synchronized projection when the profile explicitly excludes them.
func syncProviderMailboxIncluded(providerKind string, rawProfile []byte, providerMailbox string) (bool, error) {
	switch providerKind {
	case string(provider.ProviderGmail):
		return true, nil
	case string(provider.ProviderGeneric):
		if len(rawProfile) == 0 {
			return false, mail.ErrConflict
		}
		var profile provider.GenericProfile
		if err := json.Unmarshal(rawProfile, &profile); err != nil {
			return false, mail.ErrConflict
		}
		return profile.SyncsMailbox(providerMailbox), nil
	default:
		return false, mail.ErrConflict
	}
}

// LoadMailboxCheckpoint reads the active mailbox checkpoint. It carries no
// membership: a caught-up mailbox's poll loads its checkpoint far more often
// than it needs its members, so a reconcile that does reads them with
// LoadKnownRawIDs.
func (r *Repository) LoadMailboxCheckpoint(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, provider string) (mail.MailboxCheckpoint, error) {
	if provider == "" || len(provider) > 512 || strings.IndexByte(provider, 0) >= 0 {
		return mail.MailboxCheckpoint{}, mail.ErrConflict
	}
	state := mail.MailboxCheckpoint{LogicalMailbox: logical}
	var observedUIDValidity *uint32
	state.Provider.ID = provider
	var nextAttempt *time.Time
	var lastSuccess *time.Time
	var blockedTag *string
	if err := r.pool.QueryRow(ctx, "SELECT epoch,cursor,projection_revision,observed_uid_validity,baseline_state='complete',failure_count,next_attempt_at,last_success_at,blocked_error_tag FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND active", account.String(), logical.Bytes(), provider).Scan(&state.Provider.Epoch, &state.Cursor, &state.Revision, &observedUIDValidity, &state.BaselineComplete, &state.FailureCount, &nextAttempt, &lastSuccess, &blockedTag); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.MailboxCheckpoint{}, mail.ErrNotFound
		}
		return mail.MailboxCheckpoint{}, normalizeNodeError(err)
	}
	if observedUIDValidity != nil {
		state.ObservedUIDValidity = *observedUIDValidity
	}
	if nextAttempt != nil {
		copy := nextAttempt.UTC()
		state.NextAttemptAt = &copy
	}
	if lastSuccess != nil {
		copy := lastSuccess.UTC()
		state.LastSuccessAt = &copy
	}
	if blockedTag != nil {
		state.BlockedErrorTag = vocabulary.ErrorTag(*blockedTag)
	}
	return state, nil
}

// LoadProviderSyncState is the previous Task 2 repository spelling. Keeping a
// forwarding method avoids breaking accepted callers while all Task 5 runtime
// paths use the canonical MailboxCheckpoint name.
// Deprecated: use LoadMailboxCheckpoint.
func (r *Repository) LoadProviderSyncState(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, provider string) (mail.MailboxCheckpoint, error) {
	return r.LoadMailboxCheckpoint(ctx, account, logical, provider)
}

// ResetMailboxCheckpoint retires exactly one active provider epoch after Task 4
// reports a changed UIDVALIDITY. It preserves canonical messages and old
// memberships as inactive history; only the successor's fresh baseline may
// determine its current memberships.
func (r *Repository) ResetMailboxCheckpoint(ctx context.Context, account identity.AccountID, expected mail.MailboxCheckpoint, observedUIDValidity uint32) (mail.MailboxCheckpoint, error) {
	successor, _, err := r.ResetMailboxCheckpointWithPublication(ctx, account, expected, observedUIDValidity)
	return successor, err
}

// ResetProviderMailboxWithPublication atomically retires one provider epoch
// and records its durable epoch-invalidation wake. The caller must still drain
// the publication outbox; returning this value never grants permission to
// publish from memory alone.
func (r *Repository) ResetMailboxCheckpointWithPublication(ctx context.Context, account identity.AccountID, expected mail.MailboxCheckpoint, observedUIDValidity uint32) (mail.MailboxCheckpoint, mail.CommittedProjection, error) {
	if expected.LogicalMailbox == (identity.LogicalMailboxID{}) || expected.Provider.Validate() != nil || observedUIDValidity == 0 {
		return mail.MailboxCheckpoint{}, mail.CommittedProjection{}, mail.ErrConflict
	}
	if expected.Provider.Epoch >= mail.MaxCounter {
		return mail.MailboxCheckpoint{}, mail.CommittedProjection{}, mail.ErrConflict
	}
	logical := expected.LogicalMailbox
	release, err := r.publications.acquire(ctx, account)
	if err != nil {
		return mail.MailboxCheckpoint{}, mail.CommittedProjection{}, err
	}
	defer release()
	var successor mail.MailboxCheckpoint
	var committed mail.CommittedProjection
	err = r.transact(ctx, func(tx pgx.Tx) error {
		var active struct {
			epoch            uint64
			cursor           string
			revision         uint64
			baselineComplete bool
		}
		err := tx.QueryRow(ctx, "SELECT epoch,cursor,projection_revision,baseline_state='complete' FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND active FOR NO KEY UPDATE", account.String(), logical.Bytes(), expected.Provider.ID).Scan(&active.epoch, &active.cursor, &active.revision, &active.baselineComplete)
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.ErrNotFound
		}
		if err != nil {
			return err
		}
		if active.epoch != expected.Provider.Epoch || active.cursor != expected.Cursor || active.revision != expected.Revision || active.baselineComplete != expected.BaselineComplete {
			return mail.ErrRevisionMismatch
		}
		var specialUse string
		roleErr := tx.QueryRow(ctx, "SELECT special_use FROM node_provider_mailbox_roles WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND provider_epoch=$4", account.String(), logical.Bytes(), expected.Provider.ID, active.epoch).Scan(&specialUse)
		hasRole := roleErr == nil
		if roleErr != nil && !errors.Is(roleErr, pgx.ErrNoRows) {
			return roleErr
		}
		if active.epoch >= mail.MaxCounter {
			return mail.ErrConflict
		}
		if tag, err := tx.Exec(ctx, "UPDATE node_provider_mailboxes SET active=false WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4 AND active", account.String(), logical.Bytes(), expected.Provider.ID, active.epoch); err != nil {
			return err
		} else if tag.RowsAffected() != 1 {
			return mail.ErrRevisionMismatch
		}
		next := active.epoch + 1
		if _, err := tx.Exec(ctx, "INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,active,observed_uid_validity,baseline_state) VALUES($1,$2,$3,$4,true,$5,'pending')", account.String(), logical.Bytes(), expected.Provider.ID, next, observedUIDValidity); err != nil {
			return err
		}
		if hasRole {
			if _, err := tx.Exec(ctx, "DELETE FROM node_provider_mailbox_roles WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND provider_epoch=$4", account.String(), logical.Bytes(), expected.Provider.ID, active.epoch); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,$3,$4,$5)", account.String(), logical.Bytes(), expected.Provider.ID, next, specialUse); err != nil {
				return err
			}
		}
		successor = mail.MailboxCheckpoint{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: expected.Provider.ID, Epoch: next}, ObservedUIDValidity: observedUIDValidity}
		// Epoch replacement changes which provider membership is authoritative.
		// Commit its reset/invalidation record with the successor checkpoint, the
		// account publication revision, and the logical search revision so a
		// restarted publisher and every outstanding search cursor observe one
		// indivisible boundary rather than a transient mixture of epochs.
		reset := mail.ProjectionChange{LogicalMailbox: logical, Provider: successor.Provider, Kind: mail.ProjectionEpochReset}
		if err := persistProjectionPublication(ctx, tx, account, mail.ProviderDelta{LogicalMailbox: logical, Provider: successor.Provider}, []mail.ProjectionChange{reset}, true, true, &committed); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return mail.MailboxCheckpoint{}, mail.CommittedProjection{}, err
	}
	r.projectionPublished(ctx, account, committed.Revision)
	return successor, committed, nil
}

// ResetProviderMailbox is a compatibility forwarder for callers that still
// pass mailbox identity beside the checkpoint.
// Deprecated: use ResetMailboxCheckpoint.
func (r *Repository) ResetProviderMailbox(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, expected mail.MailboxCheckpoint, observedUIDValidity uint32) (mail.MailboxCheckpoint, error) {
	if expected.LogicalMailbox != (identity.LogicalMailboxID{}) && expected.LogicalMailbox != logical {
		return mail.MailboxCheckpoint{}, mail.ErrConflict
	}
	expected.LogicalMailbox = logical
	return r.ResetMailboxCheckpoint(ctx, account, expected, observedUIDValidity)
}

// ResetProviderMailboxWithPublication is the compatibility spelling of the
// same canonical reset transaction.
// Deprecated: use ResetMailboxCheckpointWithPublication.
func (r *Repository) ResetProviderMailboxWithPublication(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, expected mail.MailboxCheckpoint, observedUIDValidity uint32) (mail.MailboxCheckpoint, mail.CommittedProjection, error) {
	if expected.LogicalMailbox != (identity.LogicalMailboxID{}) && expected.LogicalMailbox != logical {
		return mail.MailboxCheckpoint{}, mail.CommittedProjection{}, mail.ErrConflict
	}
	expected.LogicalMailbox = logical
	return r.ResetMailboxCheckpointWithPublication(ctx, account, expected, observedUIDValidity)
}

// RecordMailboxFailure commits a bounded retry or stable blocked state
// against the exact checkpoint that observed it. It is intentionally adjacent
// to CommitProviderDelta: a successful projection page clears this state in
// the same transaction as its cursor/revision advance, while a restart reads
// the durable schedule before issuing another provider command.
//
// lastErrorTag names the failure's closed error tag for both a retry schedule
// and a block, so status and logs can say why a mailbox is behind; an empty
// tag records the failure without one. A later successful page resets
// failure_count and keeps the tag, as the latest failure's for diagnosis.
func (r *Repository) RecordMailboxFailure(ctx context.Context, account identity.AccountID, expected mail.MailboxCheckpoint, failureCount uint32, nextAttemptAt *time.Time, blockedErrorTag, lastErrorTag vocabulary.ErrorTag) error {
	if account.IsZero() || expected.LogicalMailbox == (identity.LogicalMailboxID{}) || expected.Provider.Validate() != nil || failureCount == 0 || (nextAttemptAt == nil && blockedErrorTag == "") || (nextAttemptAt != nil && blockedErrorTag != "") || !validNodeProviderErrorTag(blockedErrorTag) || !validNodeProviderErrorTag(lastErrorTag) {
		return mail.ErrConflict
	}
	logical := expected.LogicalMailbox
	if nextAttemptAt != nil && nextAttemptAt.IsZero() {
		return mail.ErrConflict
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		var current struct {
			epoch            uint64
			cursor           string
			revision         uint64
			baselineComplete bool
			failureCount     uint32
			nextAttemptAt    *time.Time
			blockedErrorTag  *string
		}
		err := tx.QueryRow(ctx, "SELECT epoch,cursor,projection_revision,baseline_state='complete',failure_count,next_attempt_at,blocked_error_tag FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND active FOR NO KEY UPDATE", account.String(), logical.Bytes(), expected.Provider.ID).Scan(&current.epoch, &current.cursor, &current.revision, &current.baselineComplete, &current.failureCount, &current.nextAttemptAt, &current.blockedErrorTag)
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.ErrNotFound
		}
		if err != nil {
			return err
		}
		if current.epoch != expected.Provider.Epoch || current.cursor != expected.Cursor || current.revision != expected.Revision || current.baselineComplete != expected.BaselineComplete || current.failureCount != expected.FailureCount || !sameOptionalTime(current.nextAttemptAt, expected.NextAttemptAt) || !sameOptionalString(current.blockedErrorTag, expected.BlockedErrorTag) {
			return mail.ErrRevisionMismatch
		}
		tag, err := tx.Exec(ctx, "UPDATE node_provider_mailboxes SET failure_count=$5,next_attempt_at=$6,blocked_error_tag=$7,last_error_tag=$8 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4 AND active", account.String(), logical.Bytes(), expected.Provider.ID, expected.Provider.Epoch, failureCount, nextAttemptAt, nullableProviderErrorTag(blockedErrorTag), nullableProviderErrorTag(lastErrorTag))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrRevisionMismatch
		}
		return nil
	})
}

// RecordProviderFailure is the compatibility spelling for callers that still
// pass the logical mailbox beside the checkpoint.
// Deprecated: use RecordMailboxFailure.
func (r *Repository) RecordProviderFailure(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, expected mail.MailboxCheckpoint, failureCount uint32, nextAttemptAt *time.Time, blockedErrorTag vocabulary.ErrorTag) error {
	if expected.LogicalMailbox != (identity.LogicalMailboxID{}) && expected.LogicalMailbox != logical {
		return mail.ErrConflict
	}
	expected.LogicalMailbox = logical
	return r.RecordMailboxFailure(ctx, account, expected, failureCount, nextAttemptAt, blockedErrorTag, blockedErrorTag)
}

func validNodeProviderErrorTag(value vocabulary.ErrorTag) bool {
	return value == "" || value.Valid()
}

func nullableProviderErrorTag(value vocabulary.ErrorTag) *string {
	if value == "" {
		return nil
	}
	encoded := string(value)
	return &encoded
}

func sameOptionalTime(actual, expected *time.Time) bool {
	if actual == nil || expected == nil {
		return actual == nil && expected == nil
	}
	return actual.Equal(*expected)
}

func sameOptionalString(actual *string, expected vocabulary.ErrorTag) bool {
	if actual == nil {
		return expected == ""
	}
	return *actual == string(expected)
}

// CommitProviderDelta remains the narrow compatibility entry for earlier
// internal callers. New runtime code consumes CommitProjectionDelta so an
// in-memory wake can only be formed from the revision/change rows committed
// with the provider checkpoint.
func (r *Repository) CommitProviderDelta(ctx context.Context, account identity.AccountID, delta mail.ProviderDelta) error {
	_, err := r.CommitProjectionDelta(ctx, account, delta)
	return err
}

// CommitProjectionDelta atomically persists one complete provider page, its
// checkpoint, account publication revision, logical search revision, and
// bounded ordered durable change rows. The returned value does not exist until
// the serializable transaction commits.
func (r *Repository) CommitProjectionDelta(ctx context.Context, account identity.AccountID, delta mail.ProviderDelta) (mail.CommittedProjection, error) {
	if err := delta.Validate(); err != nil {
		return mail.CommittedProjection{}, err
	}
	changes, searchable, err := projectionChanges(delta)
	if err != nil {
		return mail.CommittedProjection{}, err
	}
	if r.bulkPublications != nil && bulkPublication(delta) {
		select {
		case r.bulkPublications <- struct{}{}:
			defer func() { <-r.bulkPublications }()
		case <-ctx.Done():
			return mail.CommittedProjection{}, ctx.Err()
		}
	}
	release, err := r.publications.acquire(ctx, account)
	if err != nil {
		return mail.CommittedProjection{}, err
	}
	defer release()
	var committed mail.CommittedProjection
	visible, hookRetried := false, false
	err = r.transact(ctx, func(tx pgx.Tx) error {
		hookRetried = false
		var active struct {
			epoch            uint64
			baselineComplete bool
		}
		// Row locks on node_logical_mailboxes and node_provider_mailboxes are FOR NO KEY
		// UPDATE throughout: they order their writers but leave the FOR KEY SHARE a
		// foreign key check takes. This commit holds its provider row and then inserts
		// change and binding rows that reference the logical mailbox, while a journal
		// transaction holds the logical mailbox and then waits for the provider row: with
		// FOR UPDATE the two deadlocked until the detector broke one a second later.
		err := tx.QueryRow(ctx, "SELECT epoch,baseline_state='complete' FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND active FOR NO KEY UPDATE", account.String(), delta.LogicalMailbox.Bytes(), delta.Provider.ID).Scan(&active.epoch, &active.baselineComplete)
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.ErrNotFound
		}
		if err != nil {
			return err
		}
		if active.epoch != delta.Provider.Epoch {
			return mail.ErrStaleEpoch
		}
		// The setting in force for the page's mail account decides what its
		// search documents hold; PutSearchSettings takes the same rows FOR
		// UPDATE, so a flip cannot interleave with this commit.
		scope, err := commitSearchScope(ctx, tx, account, delta.LogicalMailbox, r.searchBodyIndexDefault())
		if err != nil {
			return err
		}
		// The page's rows hold scope: an applied scope that says otherwise
		// no longer holds (ReconcileSearchScopes). Invalidating only the
		// page's own mail account is enough because a message belongs to
		// exactly one mail account (logical mailbox): IMAP message IDs hash
		// in the logical mailbox and Gmail's are namespaced per logical
		// mailbox (mail.ScopedProviderIdentity), so no other mail account
		// has a membership on a row this page writes.
		if _, err := tx.Exec(ctx, "DELETE FROM node_search_applied WHERE account_id=$1 AND logical_mailbox=$2 AND scope<>$3", account.String(), delta.LogicalMailbox.Bytes(), scope); err != nil {
			return err
		}
		written := make(map[mail.MessageID]struct{}, len(delta.Messages))
		for _, m := range delta.Messages {
			written[m.ID] = struct{}{}
		}
		var scopeMismatch []string
		var arrived []string
		threadsToClean := map[string]struct{}{}
		// What the page needs to know of the rows it touches, read once for the page (NA-7). The commit used
		// to ask per message (is it tombstoned, which thread held it, which attachments it has) and per
		// membership (which message held this raw ID, which setting wrote that message), and sent every write
		// as a round trip of its own: about eleven per message, 2,219 statements for a page of 200. The reads
		// are now a handful of statements for the page, and the writes that depend on nothing go to the server
		// in batches, in the order they always had.
		page, err := loadCommitPage(ctx, tx, account, delta, written)
		if err != nil {
			return err
		}
		if page.tombstoned {
			return mail.ErrConflict
		}
		// The page's threads in one statement, before the messages that name them.
		if len(delta.Messages) != 0 {
			threadIDs := make([]string, 0, len(delta.Messages))
			for _, m := range delta.Messages {
				threadIDs = append(threadIDs, string(m.ThreadID))
			}
			if _, err := tx.Exec(ctx, "INSERT INTO node_threads(account_id,id) SELECT $1,thread FROM unnest($2::text[]) AS thread ON CONFLICT DO NOTHING", account.String(), threadIDs); err != nil {
				return err
			}
		}
		writes := &pgx.Batch{}
		for _, m := range delta.Messages {
			searchFields := m.SearchFieldsFor(mailSearchScope(scope))
			fields, err := durableMessageFields(m)
			if err != nil {
				return err
			}
			previousThreadID, known := page.threads[string(m.ID)]
			if !known {
				arrived = append(arrived, string(m.ID))
			}
			if known && previousThreadID != string(m.ThreadID) {
				threadsToClean[previousThreadID] = struct{}{}
			}
			page.threads[string(m.ID)] = string(m.ThreadID)
			recipients := m.Recipients
			if recipients == nil {
				recipients = []string{}
			}
			writes.Queue("INSERT INTO node_messages(account_id,id,thread_id,sender,recipients,subject,body,received_at,search_document,rfc_message_id,in_reply_to,message_references,from_addresses,sender_address,reply_to_addresses,to_addresses,cc_addresses,bcc_addresses,sent_at,search_scope,auto_submitted,conversation_key) VALUES($1,$2,$3,$4,$5,$6,'',$7,"+searchVectorSQL("$22", "$23", "$24", "$8")+",$9,$10::jsonb,$11::jsonb,$12::jsonb,$13::jsonb,$14::jsonb,$15::jsonb,$16::jsonb,$17::jsonb,$18,$19,$20,$21) ON CONFLICT(tenant_id,account_id,id) DO UPDATE SET auto_submitted=node_messages.auto_submitted OR excluded.auto_submitted, conversation_key=excluded.conversation_key, thread_id=excluded.thread_id,sender=excluded.sender,recipients=excluded.recipients,subject=excluded.subject,body='',received_at=excluded.received_at,search_document=excluded.search_document,search_scope=excluded.search_scope,rfc_message_id=excluded.rfc_message_id,in_reply_to=excluded.in_reply_to,message_references=excluded.message_references,from_addresses=excluded.from_addresses,sender_address=excluded.sender_address,reply_to_addresses=excluded.reply_to_addresses,to_addresses=excluded.to_addresses,cc_addresses=excluded.cc_addresses,bcc_addresses=excluded.bcc_addresses,sent_at=excluded.sent_at", account.String(), string(m.ID), string(m.ThreadID), m.Sender, recipients, m.Subject, m.ReceivedAt, searchFields.Body, nullableString(m.RFCMessageID), fields.inReplyTo, fields.references, fields.from, fields.sender, fields.replyTo, fields.to, fields.cc, fields.bcc, m.SentAt, scope, m.AutoSubmitted,
				messageConversationKey(account.String(), m.ID, m.RFCMessageID, m.InReplyTo, m.References, m.SentAt, m.From, m.Subject),
				searchFields.Subject, searchFields.Sender, searchFields.Recipients)
			bodyRow := messageBodyRow(account.String(), string(m.ID))
			textBody, textSealed, err := r.sealText(ctx, contentseal.BodyText, bodyRow, fields.text.Value)
			if err != nil {
				return err
			}
			var htmlSealed []byte
			if fields.html.State == mail.BodyComplete {
				if htmlSealed, err = r.sealBytes(ctx, contentseal.BodyHTML, bodyRow, []byte(fields.html.Value)); err != nil {
					return err
				}
			}
			// A complete but empty HTML body has no envelope: it stays ''.
			var htmlBody any
			if fields.html.State == mail.BodyComplete && htmlSealed == nil {
				htmlBody = ""
			}
			writes.Queue("INSERT INTO node_message_bodies(account_id,message_id,body,text_state,html_state,html_body,body_sealed,html_body_sealed) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(tenant_id,account_id,message_id) DO UPDATE SET body=excluded.body,text_state=excluded.text_state,html_state=excluded.html_state,html_body=excluded.html_body,body_sealed=excluded.body_sealed,html_body_sealed=excluded.html_body_sealed", account.String(), string(m.ID), textBody, fields.text.State, fields.html.State, htmlBody, textSealed, htmlSealed)
			if err := r.queueListUnsubscribe(ctx, writes, account.String(), string(m.ID), bodyRow, m.ListUnsubscribe, m.ListUnsubscribePost); err != nil {
				return err
			}
			if writes.Len() >= commitBatchStatements {
				if err := sendCommitBatch(ctx, tx, writes); err != nil {
					return err
				}
				writes = &pgx.Batch{}
			}
		}
		if err := sendCommitBatch(ctx, tx, writes); err != nil {
			return err
		}
		if len(delta.Messages) != 0 {
			// Calendar leaves were classified during this sync: never rediscover.
			discovered := make([]string, 0, len(delta.Messages))
			for _, m := range delta.Messages {
				discovered = append(discovered, string(m.ID))
			}
			if _, err := tx.Exec(ctx, "INSERT INTO node_mail_calendar_discovery(account_id,message_id,state) SELECT $1,message,'described' FROM unnest($2::text[]) AS message ON CONFLICT DO NOTHING", account.String(), discovered); err != nil {
				return err
			}
		}
		for _, m := range delta.Messages {
			if err := persistCalendarParts(ctx, tx, account, string(m.ID), m.CalendarParts); err != nil {
				return err
			}
			// A message with no attachment, stored or arriving, has nothing to replay.
			if len(m.Attachments) == 0 && !page.attachments[string(m.ID)] {
				continue
			}
			if err := replayProjectionAttachments(ctx, tx, account, m); err != nil {
				return err
			}
			page.attachments[string(m.ID)] = len(m.Attachments) != 0
		}
		memberWrites := &pgx.Batch{}
		// A provider can correct a raw-ID mapping in a later page. The previous canonical message of each
		// raw ID was locked and read with the page (loadCommitPage), so its final logical-mailbox
		// authorization is revoked after the upserts, rather than leaving an orphaned binding behind.
		var replaced []mail.MessageID
		for _, m := range delta.Memberships {
			previousMessageID, known := page.members[m.RawID]
			if !known {
				arrived = append(arrived, string(m.MessageID))
			}
			page.members[m.RawID] = string(m.MessageID)
			flags, err := durableJSON(m.Flags)
			if err != nil {
				return err
			}
			labels, err := durableJSON(m.Labels)
			if err != nil {
				return err
			}
			memberWrites.Queue("INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id,provider_stable_id,provider_thread_id,flags,labels,mod_sequence) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10::jsonb,$11) ON CONFLICT(tenant_id,account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id) DO UPDATE SET message_id=excluded.message_id,provider_stable_id=excluded.provider_stable_id,provider_thread_id=excluded.provider_thread_id,flags=excluded.flags,labels=excluded.labels,mod_sequence=excluded.mod_sequence", account.String(), m.LogicalMailbox.Bytes(), m.Provider.ID, m.Provider.Epoch, m.RawID, string(m.MessageID), nullableString(m.ProviderStableID), nullableString(m.ProviderThreadID), flags, labels, m.ModSequence)
			// Only a message with attachments has bindings to ensure.
			if page.attachments[string(m.MessageID)] {
				memberWrites.Queue(ensureProjectionAttachmentBindingsSQL, account.String(), m.LogicalMailbox.Bytes(), string(m.MessageID))
			}
			// A membership of a message this page did not write may bring in
			// a row written under another setting (an orphan rewritten
			// headers-only, then found again).
			if _, ok := written[m.MessageID]; !ok {
				if existing, found := page.scopes[string(m.MessageID)]; found && existing != scope {
					scopeMismatch = append(scopeMismatch, string(m.MessageID))
				}
			}
			if known && previousMessageID != string(m.MessageID) {
				replaced = append(replaced, mail.MessageID(previousMessageID))
			}
			if memberWrites.Len() >= commitBatchStatements {
				if err := sendCommitBatch(ctx, tx, memberWrites); err != nil {
					return err
				}
				memberWrites = &pgx.Batch{}
			}
		}
		if err := sendCommitBatch(ctx, tx, memberWrites); err != nil {
			return err
		}
		for _, previous := range replaced {
			if err := revokeProjectionAttachmentBindings(ctx, tx, account, delta.LogicalMailbox, previous); err != nil {
				return err
			}
		}
		// A flags or labels update publishes only when it changes the member:
		// a steady-state flag sweep reports every member it reads, and the
		// Node's own flag mutations come back through it unchanged.
		var updated []mail.ProjectionChange
		// Each update answers with the member it changed, or with no row; a batch keeps their order.
		changed := func(row pgx.Row) error {
			var messageID, threadID string
			err := row.Scan(&messageID, &threadID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			updated = append(updated, mail.ProjectionChange{LogicalMailbox: delta.LogicalMailbox, Provider: delta.Provider, Kind: mail.ProjectionUpsert, MessageID: mail.MessageID(messageID), ThreadID: mail.ThreadID(threadID), FlagsOnly: true})
			return nil
		}
		updates := &pgx.Batch{}
		for _, update := range delta.MembershipUpdates {
			flags, err := durableJSON(update.Flags)
			if err != nil {
				return err
			}
			labels, err := durableJSON(update.Labels)
			if err != nil {
				return err
			}
			updates.Queue(`UPDATE node_memberships AS membership SET flags=$6::jsonb,labels=$7::jsonb
				WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4 AND raw_id=$5
				  AND (flags IS DISTINCT FROM $6::jsonb OR labels IS DISTINCT FROM $7::jsonb)
				RETURNING message_id,COALESCE((SELECT thread_id FROM node_messages WHERE account_id=membership.account_id AND id=membership.message_id),'')`,
				account.String(), update.LogicalMailbox.Bytes(), update.Provider.ID, update.Provider.Epoch, update.RawID, flags, labels)
			if updates.Len() >= commitBatchStatements {
				if err := queryCommitBatch(ctx, tx, updates, changed); err != nil {
					return err
				}
				updates = &pgx.Batch{}
			}
		}
		if err := queryCommitBatch(ctx, tx, updates, changed); err != nil {
			return err
		}
		// removed are the messages of the removals that found a membership, in the page's order: each published
		// removal names its message (NA-4). A removal that found none is stale: the provider reported again what
		// an earlier page already took (a reconcile after an incremental page, a retried page).
		var removed []mail.MessageID
		for _, removal := range delta.MembershipRemovals {
			var removedMessageID string
			err := tx.QueryRow(ctx, `DELETE FROM node_memberships
				WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4 AND raw_id=$5
				RETURNING message_id`, account.String(), removal.LogicalMailbox.Bytes(), removal.Provider.ID, removal.Provider.Epoch, removal.RawID).Scan(&removedMessageID)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			removed = append(removed, mail.MessageID(removedMessageID))
			if err := revokeProjectionAttachmentBindings(ctx, tx, account, removal.LogicalMailbox, mail.MessageID(removedMessageID)); err != nil {
				return err
			}
			if err := rewriteOrphanHeadersOnly(ctx, tx, account, removedMessageID); err != nil {
				return err
			}
		}
		if len(scopeMismatch) != 0 {
			if err := noteSearchScopeMismatch(ctx, tx, account, delta.LogicalMailbox, scope, scopeMismatch); err != nil {
				return err
			}
		}
		for _, t := range delta.Tombstones {
			_, err = tx.Exec(ctx, "INSERT INTO node_tombstones(account_id,message_id,purge_at,provider_confirmed,retained_until,confirmed_at) VALUES($1,$2,$3,$4,$5,CASE WHEN $4 THEN clock_timestamp() ELSE NULL END) ON CONFLICT(tenant_id,account_id,message_id) DO UPDATE SET purge_at=CASE WHEN node_tombstones.provider_confirmed OR excluded.provider_confirmed THEN LEAST(node_tombstones.purge_at,excluded.purge_at) ELSE excluded.purge_at END,provider_confirmed=node_tombstones.provider_confirmed OR excluded.provider_confirmed,retained_until=CASE WHEN node_tombstones.provider_confirmed OR excluded.provider_confirmed THEN LEAST(node_tombstones.retained_until,excluded.retained_until) ELSE excluded.retained_until END,confirmed_at=CASE WHEN node_tombstones.provider_confirmed THEN node_tombstones.confirmed_at WHEN excluded.provider_confirmed THEN excluded.confirmed_at ELSE NULL END", account.String(), string(t.MessageID), t.PurgeAt, t.ProviderConfirmed, t.RetainedUntil)
			if err != nil {
				return err
			}
			if t.ProviderConfirmed {
				// The retired per-reference object catalog deliberately has no
				// projection-time mutation path.  The Task 6 binding/blob lifecycle
				// owns zero-reference deletion, its immediate exact-version attempt,
				// and the confirmation+24h proof deadline outside this provider page
				// transaction.
				var deletedThreadID string
				err := tx.QueryRow(ctx, "DELETE FROM node_messages WHERE account_id=$1 AND id=$2 RETURNING thread_id", account.String(), string(t.MessageID)).Scan(&deletedThreadID)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if err == nil {
					threadsToClean[deletedThreadID] = struct{}{}
				}
			}
		}
		for threadID := range threadsToClean {
			if _, err := tx.Exec(ctx, "DELETE FROM node_threads AS thread WHERE account_id=$1 AND id=$2 AND NOT EXISTS (SELECT 1 FROM node_messages AS message WHERE message.account_id=thread.account_id AND message.thread_id=thread.id)", account.String(), threadID); err != nil {
				return err
			}
		}
		if err := recordSkippedMessages(ctx, tx, account, delta); err != nil {
			return err
		}
		baselineState := "running"
		if delta.BaselineComplete {
			baselineState = "complete"
		}
		tag, err := tx.Exec(ctx, "UPDATE node_provider_mailboxes SET cursor=$5,projection_revision=$6,observed_uid_validity=COALESCE(NULLIF($9,0),observed_uid_validity),baseline_state=CASE WHEN baseline_state='complete' OR $10 THEN 'complete' ELSE $11 END,last_success_at=clock_timestamp(),failure_count=0,next_attempt_at=NULL,blocked_error_tag=NULL WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4 AND cursor=$7 AND projection_revision=$8", account.String(), delta.LogicalMailbox.Bytes(), delta.Provider.ID, delta.Provider.Epoch, delta.Cursor, delta.Revision, delta.ExpectedCursor, delta.ExpectedRevision, delta.ObservedUIDValidity, delta.BaselineComplete, baselineState)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrRevisionMismatch
		}
		if active.baselineComplete && r.ingestHooks != nil {
			retried, err := runIngestHooks(ctx, tx, r.ingestHooks, account, delta.LogicalMailbox, uniqueStrings(arrived))
			if err != nil {
				return err
			}
			hookRetried = retried
		}
		// A removal that removed nothing is not published (NA-4): the devices already heard of it. One that
		// removed a membership names its message, so a device re-coordinates that message alone. It used to name
		// none, and every device answered each one by auditing every message it had linked.
		publicationChanges := make([]mail.ProjectionChange, 0, len(changes)+len(updated))
		for _, change := range changes {
			if change.Kind == mail.ProjectionMembershipRemoved {
				if len(removed) == 0 {
					continue
				}
				change.MessageID, removed = removed[0], removed[1:]
			}
			publicationChanges = append(publicationChanges, change)
		}
		publicationChanges = append(publicationChanges, updated...)
		if len(publicationChanges) > 500 {
			return mail.ErrConflict
		}
		if !active.baselineComplete {
			for index := range publicationChanges {
				publicationChanges[index].BaselineSuppressed = true
			}
		}
		if !active.baselineComplete && delta.BaselineComplete && len(publicationChanges) == 0 {
			publicationChanges = append(publicationChanges, mail.ProjectionChange{LogicalMailbox: delta.LogicalMailbox, Provider: delta.Provider, Kind: mail.ProjectionBaselineComplete, BaselineSuppressed: true})
		}
		if len(publicationChanges) == 0 {
			committed = mail.CommittedProjection{Account: account}
			return nil
		}
		// A flags or labels update does not move the search revision. The revision makes search cursors stale,
		// and neither the search document nor the page order (rank, received time, ID) depends on flags: opening
		// a hit marks it read, the sync brings the flag back, and "load more" then failed with a stale cursor
		// and started the search over (NA-9). New, removed and deleted mail still moves it.
		// A page of a first import publishes only suppressed changes, which no delta read returns: it wakes no
		// held read. The page that completes the import does, since it changes what devices may read.
		visible = active.baselineComplete || delta.BaselineComplete
		if err := persistProjectionPublication(ctx, tx, account, delta, publicationChanges, searchable, active.baselineComplete, &committed); err != nil {
			return err
		}
		if !active.baselineComplete && delta.BaselineComplete {
			return r.markFirstImportCompleted(ctx, tx, account, delta.LogicalMailbox)
		}
		return nil
	})
	if err != nil {
		return mail.CommittedProjection{}, err
	}
	// The listener answers held delta reads. Told of every publication, a 100,000-message first import woke
	// each of the account's devices some 500 times for an empty page, and each re-armed with a full signed
	// request (NA-10).
	if visible {
		r.projectionPublished(ctx, account, committed.Revision)
	}
	if hookRetried {
		r.ingestHookRetryRecorded(ctx, account)
	}
	return committed, nil
}

// markFirstImportCompleted records, in the commit that completed a folder's baseline, that the account's first
// import is done, once none of the folders devices are served is incomplete any more (the scope's own rule,
// clientProjectionScope). It is only ever set. A failure to tell leaves it for the next completing commit.
func (r *Repository) markFirstImportCompleted(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) error {
	if _, firstImportDone, err := r.projectionSchemaExpressions(ctx, tx); err != nil || firstImportDone == "false" {
		return err
	}
	_, _, _, waiting, _, err := r.clientProjectionScope(ctx, tx, account, [][]byte{logical.Bytes()}, true)
	if err != nil {
		if errors.Is(err, ErrProjectionUnavailable) || errors.Is(err, mail.ErrConflict) {
			return nil
		}
		return err
	}
	if containsLogicalMailbox(waiting, logical) {
		return nil
	}
	_, err = tx.Exec(ctx, "UPDATE node_provider_session_configs SET first_import_completed_at=clock_timestamp() WHERE account_id=$1 AND logical_mailbox=$2 AND first_import_completed_at IS NULL", account.String(), logical.Bytes())
	return err
}

// DeactivateProviderMailbox retires the active view of a mailbox the
// provider no longer lists. Its role row goes with it, as on an epoch change;
// its memberships stay with the inactive epoch. The checkpoint must still be
// the active one.
func (r *Repository) DeactivateProviderMailbox(ctx context.Context, account identity.AccountID, expected mail.MailboxCheckpoint) error {
	if account.IsZero() || expected.LogicalMailbox == (identity.LogicalMailboxID{}) || expected.Provider.Validate() != nil {
		return mail.ErrConflict
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE node_provider_mailboxes SET active=false WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4 AND active", account.String(), expected.LogicalMailbox.Bytes(), expected.Provider.ID, expected.Provider.Epoch)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrRevisionMismatch
		}
		_, err = tx.Exec(ctx, "DELETE FROM node_provider_mailbox_roles WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND provider_epoch=$4", account.String(), expected.LogicalMailbox.Bytes(), expected.Provider.ID, expected.Provider.Epoch)
		return err
	})
}

// LoadKnownRawIDs reads up to limit raw IDs of one provider mailbox epoch
// that the Node has read, in ascending UID order, for a reconcile against
// UID SEARCH: its committed members and the messages it recorded as skipped.
// A skipped message is read already; counting it keeps a reconcile from
// taking it for missing mail and reading it again on every poll.
func (r *Repository) LoadKnownRawIDs(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, mailbox mail.ProviderMailbox, limit int) ([]string, error) {
	if account.IsZero() || mailbox.Validate() != nil || limit < 1 {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT raw_id FROM (
			SELECT raw_id FROM node_memberships WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4
			UNION
			SELECT raw_id FROM node_skipped_messages WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4
		) AS held ORDER BY length(raw_id),raw_id LIMIT $5`, account.String(), logical.Bytes(), mailbox.ID, mailbox.Epoch, limit)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	result := make([]string, 0, 512)
	for rows.Next() {
		var rawID string
		if err := rows.Scan(&rawID); err != nil {
			return nil, normalizeNodeError(err)
		}
		result = append(result, rawID)
	}
	return result, normalizeNodeError(rows.Err())
}

// recordSkippedMessages keeps node_skipped_messages in step with one page: a
// message the page skipped is recorded (or its record refreshed), and a
// message the page kept or removed loses any earlier skip record.
func recordSkippedMessages(ctx context.Context, tx pgx.Tx, account identity.AccountID, delta mail.ProviderDelta) error {
	cleared := make([]string, 0, len(delta.Memberships)+len(delta.MembershipRemovals))
	for _, membership := range delta.Memberships {
		cleared = append(cleared, membership.RawID)
	}
	for _, removal := range delta.MembershipRemovals {
		cleared = append(cleared, removal.RawID)
	}
	if len(cleared) != 0 && len(delta.Skipped) == 0 {
		// A schema still before migration 0059 has no skip records to clear;
		// the same commit path serves the pre-0059 upgrade fixtures.
		var present bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass('node_skipped_messages') IS NOT NULL").Scan(&present); err != nil {
			return err
		}
		if !present {
			return nil
		}
	}
	if len(cleared) != 0 {
		if _, err := tx.Exec(ctx, "DELETE FROM node_skipped_messages WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4 AND raw_id=ANY($5)", account.String(), delta.LogicalMailbox.Bytes(), delta.Provider.ID, delta.Provider.Epoch, cleared); err != nil {
			return err
		}
	}
	for _, skipped := range delta.Skipped {
		if _, err := tx.Exec(ctx, `INSERT INTO node_skipped_messages(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,error_tag)
			VALUES($1,$2,$3,$4,$5,$6)
			ON CONFLICT(tenant_id,account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id) DO UPDATE SET error_tag=excluded.error_tag,last_seen_at=clock_timestamp()`,
			account.String(), skipped.LogicalMailbox.Bytes(), skipped.Provider.ID, skipped.Provider.Epoch, skipped.RawID, skipped.ErrorTag); err != nil {
			return err
		}
	}
	return nil
}

// ensureProjectionAttachmentBindingsSQL creates exactly one remote binding for
// every current descriptor under a logical mailbox/message authorization. A
// provider may have multiple current raw memberships in that logical mailbox;
// they deliberately do not duplicate per-part wrappers or quota state.
// It takes the account, the logical mailbox and the message.
const ensureProjectionAttachmentBindingsSQL = `INSERT INTO node_attachment_bindings(
		account_id,logical_mailbox,message_id,part_id,descriptor_generation,state
	)
	SELECT attachment.account_id,$2,attachment.message_id,attachment.part_id,attachment.descriptor_generation,'remote'
	FROM node_attachments AS attachment
	WHERE attachment.account_id=$1 AND attachment.message_id=$3
		AND EXISTS (
			SELECT 1 FROM node_memberships AS membership
			JOIN node_provider_mailboxes AS provider
				ON provider.account_id=membership.account_id AND provider.logical_mailbox=membership.logical_mailbox
				AND provider.provider_mailbox_id=membership.provider_mailbox_id AND provider.epoch=membership.epoch AND provider.active
			WHERE membership.account_id=attachment.account_id AND membership.logical_mailbox=$2 AND membership.message_id=attachment.message_id
		)
	ON CONFLICT(tenant_id,account_id,logical_mailbox,message_id,part_id) DO NOTHING`

func ensureProjectionAttachmentBindings(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, messageID mail.MessageID) error {
	_, err := tx.Exec(ctx, ensureProjectionAttachmentBindingsSQL, account.String(), logical.Bytes(), string(messageID))
	return err
}

// revokeProjectionAttachmentBindings drops a logical-mailbox authorization
// only after its final active membership for the canonical message disappears.
// Hydrating/publishing rows remain fenced: projection must retry rather than
// erase recovery evidence. For an available final binding, the migration's
// ordinary zero-reference transition atomically moves its blob to deleting;
// only an actual provider-confirmed tombstone supplies deletion provenance.
func revokeProjectionAttachmentBindings(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, messageID mail.MessageID) error {
	var stillCurrent bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM node_memberships AS membership
		JOIN node_provider_mailboxes AS provider
			ON provider.account_id=membership.account_id AND provider.logical_mailbox=membership.logical_mailbox
			AND provider.provider_mailbox_id=membership.provider_mailbox_id AND provider.epoch=membership.epoch AND provider.active
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.message_id=$3
	)`, account.String(), logical.Bytes(), string(messageID)).Scan(&stillCurrent); err != nil {
		return err
	}
	if stillCurrent {
		return nil
	}
	var unsafe bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM node_attachment_bindings AS binding
		LEFT JOIN node_attachment_blobs AS blob ON blob.account_id=binding.account_id AND blob.stage_id=binding.stage_id AND blob.state='publishing'
		WHERE binding.account_id=$1 AND binding.logical_mailbox=$2 AND binding.message_id=$3
			AND (binding.state='hydrating' OR blob.blob_id IS NOT NULL)
	)`, account.String(), logical.Bytes(), string(messageID)).Scan(&unsafe); err != nil {
		return err
	}
	if unsafe {
		return mail.ErrConflict
	}
	_, err := tx.Exec(ctx, `DELETE FROM node_attachment_bindings
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3`, account.String(), logical.Bytes(), string(messageID))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE node_attachments AS attachment
		SET hydrated=false,content_digest=NULL,actual_size=NULL,blob_id=NULL
		WHERE attachment.account_id=$1 AND attachment.message_id=$2
			AND NOT EXISTS (
				SELECT 1 FROM node_attachment_bindings AS binding
				WHERE binding.account_id=attachment.account_id AND binding.message_id=attachment.message_id
					AND binding.part_id=attachment.part_id AND binding.descriptor_generation=attachment.descriptor_generation
					AND binding.state='available'
			)`, account.String(), string(messageID))
	return err
}

// replayProjectionAttachments keeps provider descriptor replay separate from
// Task 6's hydration lifecycle. Stable normalized descriptors are deliberately
// not touched. A semantic change advances the descriptor generation and resets
// its existing logical-mailbox binding rows in place; an available blob loses
// its last reference only through the catalog trigger, which safely moves it
// into physical deletion after every current binding has retired.
func replayProjectionAttachments(ctx context.Context, tx pgx.Tx, account identity.AccountID, message mail.Message) error {
	type projectedAttachment struct {
		partID      string
		filename    string
		mime        string
		size        uint64
		disposition mail.AttachmentDisposition
		contentID   string
	}
	type storedAttachment struct {
		partID      string
		filename    string
		mime        string
		size        uint64
		disposition mail.AttachmentDisposition
		contentID   string
		generation  int64
	}
	type bindingState struct {
		generation int64
		state      string
		reserved   int64
		stage      []byte
		publishing bool
	}

	incoming := make(map[string]projectedAttachment, len(message.Attachments))
	for _, attachment := range message.Attachments {
		disposition := attachment.Disposition
		if disposition == "" {
			disposition = mail.DispositionNone
		}
		incoming[attachment.PartID] = projectedAttachment{
			partID: attachment.PartID, filename: attachment.Filename, mime: attachment.MIME,
			size: attachment.Size, disposition: disposition, contentID: attachment.ContentID,
		}
	}

	rows, err := tx.Query(ctx, `SELECT part_id,filename,mime,size,disposition,content_id,descriptor_generation
		FROM node_attachments WHERE account_id=$1 AND message_id=$2 FOR UPDATE`, account.String(), string(message.ID))
	if err != nil {
		return err
	}
	stored := make(map[string]storedAttachment, len(incoming))
	for rows.Next() {
		var attachment storedAttachment
		if err := rows.Scan(&attachment.partID, &attachment.filename, &attachment.mime, &attachment.size, &attachment.disposition, &attachment.contentID, &attachment.generation); err != nil {
			rows.Close()
			return err
		}
		if attachment.generation < 1 || attachment.size > uint64(math.MaxInt64) {
			rows.Close()
			return mail.ErrConflict
		}
		stored[attachment.partID] = attachment
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for partID, next := range incoming {
		current, found := stored[partID]
		if !found {
			// Projection metadata never imports a caller-provided hydration
			// aggregate. The attachment repository is the sole writer of those
			// facts after a complete authenticated publish/read-back.
			if _, err := tx.Exec(ctx, `INSERT INTO node_attachments(
				account_id,message_id,part_id,filename,mime,size,hydrated,content_digest,disposition,content_id
			) VALUES($1,$2,$3,$4,$5,$6,false,NULL,$7,$8)`,
				account.String(), string(message.ID), next.partID, next.filename, next.mime, next.size, next.disposition, next.contentID); err != nil {
				return err
			}
			continue
		}
		delete(stored, partID)
		if current.filename == next.filename && current.mime == next.mime && current.size == next.size && current.disposition == next.disposition && current.contentID == next.contentID {
			// Repeated provider pages must preserve generation, aggregate facts,
			// bindings, wrappers, and the referenced blob unchanged.
			continue
		}
		if current.generation == math.MaxInt64 {
			return mail.ErrConflict
		}

		bindingRows, err := tx.Query(ctx, `SELECT binding.descriptor_generation,binding.state,binding.reserved_bytes,binding.stage_id,
			EXISTS(SELECT 1 FROM node_attachment_blobs AS blob
				WHERE blob.account_id=binding.account_id AND blob.stage_id=binding.stage_id AND blob.state='publishing')
			FROM node_attachment_bindings AS binding
			WHERE binding.account_id=$1 AND binding.message_id=$2 AND binding.part_id=$3 FOR UPDATE`, account.String(), string(message.ID), partID)
		if err != nil {
			return err
		}
		var reserved int64
		for bindingRows.Next() {
			var binding bindingState
			if err := bindingRows.Scan(&binding.generation, &binding.state, &binding.reserved, &binding.stage, &binding.publishing); err != nil {
				bindingRows.Close()
				return err
			}
			if binding.generation != current.generation || binding.reserved < 0 {
				bindingRows.Close()
				return mail.ErrConflict
			}
			if binding.state == "hydrating" && binding.publishing {
				bindingRows.Close()
				// A sealed publication intent is a durable lifecycle operation.
				// Do not discard it during provider projection replay; its
				// reconciler/hard deadline resolves it before this page retries.
				return mail.ErrConflict
			}
			if binding.reserved > math.MaxInt64-reserved {
				bindingRows.Close()
				return mail.ErrConflict
			}
			reserved += binding.reserved
		}
		if err := bindingRows.Err(); err != nil {
			bindingRows.Close()
			return err
		}
		bindingRows.Close()
		if reserved > 0 {
			tag, err := tx.Exec(ctx, `UPDATE node_attachment_quota
				SET reserved_bytes=reserved_bytes-$2,updated_at=clock_timestamp()
				WHERE account_id=$1 AND reserved_bytes >= $2`, account.String(), reserved)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return mail.ErrConflict
			}
		}
		nextGeneration := current.generation + 1
		if _, err := tx.Exec(ctx, `UPDATE node_attachment_bindings
			SET descriptor_generation=$4,state='remote',blob_id=NULL,ref_wrap_nonce=NULL,ref_wrapped_data_key=NULL,
				publishing_ref_wrap_nonce=NULL,publishing_ref_wrapped_data_key=NULL,claim_token=NULL,claim_started_at=NULL,
				lease_expires_at=NULL,reserved_bytes=0,stage_id=NULL,captured_provider_mailbox_id=NULL,
				captured_provider_epoch=NULL,captured_provider_raw_id=NULL,captured_projection_revision=NULL,updated_at=clock_timestamp()
			WHERE account_id=$1 AND message_id=$2 AND part_id=$3`, account.String(), string(message.ID), partID, nextGeneration); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE node_attachments
			SET filename=$4,mime=$5,size=$6,disposition=$7,content_id=$8,descriptor_generation=$9,
				hydrated=false,content_digest=NULL,actual_size=NULL,blob_id=NULL
			WHERE account_id=$1 AND message_id=$2 AND part_id=$3`,
			account.String(), string(message.ID), partID, next.filename, next.mime, next.size, next.disposition, next.contentID, nextGeneration); err != nil {
			return err
		}
	}
	for _, removed := range stored {
		// A MIME path is identity. Its disappearance is provider deletion
		// truth, so this is intentionally a descriptor removal rather than a
		// metadata rewrite; the binding FK and zero-reference trigger retire
		// any old blob safely.
		if _, err := tx.Exec(ctx, `DELETE FROM node_attachments
			WHERE account_id=$1 AND message_id=$2 AND part_id=$3`, account.String(), string(message.ID), removed.partID); err != nil {
			return err
		}
	}
	return nil
}

const (
	maxProjectionChangeRows    = 100000
	maxProjectionChangeHistory = 30 * 24 * time.Hour
	// projectionRowCapCheckEvery is how many revisions apart a publication
	// counts the retained rows against maxProjectionChangeRows. Between
	// checks the log may run past the cap by that many revisions' rows.
	projectionRowCapCheckEvery = 64
	// maxProjectionChangesPerRevision bounds one revision's rows
	// (persistProjectionPublication, the ordinal CHECK).
	maxProjectionChangesPerRevision = 500
)

// projectionChangeRowCap and projectionRowCapInterval are the row cap and its
// check interval pruneProjectionChanges uses; tests lower them.
var (
	projectionChangeRowCap   uint64 = maxProjectionChangeRows
	projectionRowCapInterval uint64 = projectionRowCapCheckEvery
)

type durableMessage struct {
	inReplyTo  string
	references string
	from       string
	sender     any
	replyTo    string
	to         string
	cc         string
	bcc        string
	text       mail.BodyValue
	html       mail.BodyValue
}

func durableMessageFields(message mail.Message) (durableMessage, error) {
	inReplyTo, err := durableJSON(message.InReplyTo)
	if err != nil {
		return durableMessage{}, err
	}
	references, err := durableJSON(message.References)
	if err != nil {
		return durableMessage{}, err
	}
	from, err := durableJSON(message.From)
	if err != nil {
		return durableMessage{}, err
	}
	replyTo, err := durableJSON(message.ReplyTo)
	if err != nil {
		return durableMessage{}, err
	}
	to, err := durableJSON(message.To)
	if err != nil {
		return durableMessage{}, err
	}
	cc, err := durableJSON(message.CC)
	if err != nil {
		return durableMessage{}, err
	}
	bcc, err := durableJSON(message.BCC)
	if err != nil {
		return durableMessage{}, err
	}
	var sender any
	if message.SenderAddress != nil {
		encoded, err := json.Marshal(message.SenderAddress)
		if err != nil {
			return durableMessage{}, err
		}
		sender = string(encoded)
	}
	text, html := message.ProjectionBodies()
	if err := text.Validate(); err != nil {
		return durableMessage{}, err
	}
	if err := html.Validate(); err != nil {
		return durableMessage{}, err
	}
	return durableMessage{inReplyTo: inReplyTo, references: references, from: from, sender: sender, replyTo: replyTo, to: to, cc: cc, bcc: bcc, text: text, html: html}, nil
}

func durableJSON[T any](values []T) (string, error) {
	if values == nil {
		values = []T{}
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullableEvidenceString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableEvidenceUint64(value *uint64) any {
	if value == nil {
		return nil
	}
	return *value
}

func projectionChanges(delta mail.ProviderDelta) ([]mail.ProjectionChange, bool, error) {
	changes := make([]mail.ProjectionChange, 0, len(delta.Messages)+len(delta.MembershipRemovals)+len(delta.Tombstones))
	for _, message := range delta.Messages {
		changes = append(changes, mail.ProjectionChange{LogicalMailbox: delta.LogicalMailbox, Provider: delta.Provider, Kind: mail.ProjectionUpsert, MessageID: message.ID, ThreadID: message.ThreadID})
	}
	for range delta.MembershipRemovals {
		changes = append(changes, mail.ProjectionChange{LogicalMailbox: delta.LogicalMailbox, Provider: delta.Provider, Kind: mail.ProjectionMembershipRemoved})
	}
	for _, tombstone := range delta.Tombstones {
		changes = append(changes, mail.ProjectionChange{LogicalMailbox: delta.LogicalMailbox, Provider: delta.Provider, Kind: mail.ProjectionTombstoned, MessageID: tombstone.MessageID})
	}
	if len(changes) > 500 {
		return nil, false, mail.ErrConflict
	}
	for _, change := range changes {
		if err := change.Validate(); err != nil {
			return nil, false, err
		}
	}
	return changes, len(changes) != 0, nil
}

// bumpSearchRevision advances the logical mailbox's search revision, so a
// search cursor issued before this transaction goes stale.
func bumpSearchRevision(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) error {
	if _, err := tx.Exec(ctx, "INSERT INTO node_search_revisions(account_id,logical_mailbox) VALUES($1,$2) ON CONFLICT DO NOTHING", account.String(), logical.Bytes()); err != nil {
		return err
	}
	var searchRevision uint64
	if err := tx.QueryRow(ctx, "SELECT revision FROM node_search_revisions WHERE account_id=$1 AND logical_mailbox=$2 FOR UPDATE", account.String(), logical.Bytes()).Scan(&searchRevision); err != nil {
		return err
	}
	if searchRevision >= mail.MaxCounter {
		return mail.ErrConflict
	}
	_, err := tx.Exec(ctx, "UPDATE node_search_revisions SET revision=$3,updated_at=clock_timestamp() WHERE account_id=$1 AND logical_mailbox=$2", account.String(), logical.Bytes(), searchRevision+1)
	return err
}

func persistProjectionPublication(ctx context.Context, tx pgx.Tx, account identity.AccountID, delta mail.ProviderDelta, changes []mail.ProjectionChange, searchable, wake bool, committed *mail.CommittedProjection) error {
	if len(changes) == 0 || len(changes) > 500 || committed == nil {
		return mail.ErrConflict
	}
	if _, err := tx.Exec(ctx, "INSERT INTO node_projection_heads(account_id) VALUES($1) ON CONFLICT DO NOTHING", account.String()); err != nil {
		return err
	}
	var revision, earliest uint64
	if err := tx.QueryRow(ctx, "SELECT revision,earliest_retained_revision FROM node_projection_heads WHERE account_id=$1 FOR UPDATE", account.String()).Scan(&revision, &earliest); err != nil {
		return err
	}
	if revision >= mail.MaxCounter {
		return mail.ErrConflict
	}
	nextRevision := revision + 1
	if searchable {
		if err := bumpSearchRevision(ctx, tx, account, delta.LogicalMailbox); err != nil {
			return err
		}
	}
	// At most 500 changes (checked above), sent together: one round trip, not one per change (NA-7).
	published := &pgx.Batch{}
	for ordinal, change := range changes {
		published.Queue("INSERT INTO node_projection_changes(account_id,revision,ordinal,logical_mailbox,provider_mailbox_id,provider_epoch,change_kind,message_id,thread_id,baseline_suppressed,flags_only) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)", account.String(), nextRevision, ordinal, change.LogicalMailbox.Bytes(), change.Provider.ID, change.Provider.Epoch, string(change.Kind), nullableString(string(change.MessageID)), nullableString(string(change.ThreadID)), change.BaselineSuppressed, change.FlagsOnly)
	}
	if err := sendCommitBatch(ctx, tx, published); err != nil {
		return err
	}
	// Prune first, so the head's earliest_retained_revision is the oldest
	// revision that is really left: a cursor in the pruned range must read
	// ErrProjectionStale, never a delta with the pruned revisions missing.
	if err := pruneProjectionChanges(ctx, tx, account, nextRevision, earliest); err != nil {
		return err
	}
	var nextEarliest uint64
	if err := tx.QueryRow(ctx, "SELECT COALESCE(min(revision),$2) FROM node_projection_changes WHERE account_id=$1", account.String(), nextRevision).Scan(&nextEarliest); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE node_projection_heads SET revision=$2,earliest_retained_revision=$3,updated_at=clock_timestamp() WHERE account_id=$1", account.String(), nextRevision, nextEarliest); err != nil {
		return err
	}
	if !wake {
		// Baseline publications are committed silently. Establishing the
		// mailbox watermark in this same transaction prevents a crash or an
		// offline producer from later replaying historical Inbox rows as new.
		if _, err := tx.Exec(ctx, "INSERT INTO node_mail_notification_watermarks(account_id,logical_mailbox,revision) VALUES($1,$2,$3) ON CONFLICT(tenant_id,account_id,logical_mailbox) DO UPDATE SET revision=GREATEST(node_mail_notification_watermarks.revision,EXCLUDED.revision),updated_at=clock_timestamp()", account.String(), delta.LogicalMailbox.Bytes(), nextRevision); err != nil {
			return err
		}
	}
	*committed = mail.CommittedProjection{Account: account, Revision: nextRevision, EarliestRetainedRevision: nextEarliest, Cursor: delta.Cursor, Changes: append([]mail.ProjectionChange(nil), changes...)}
	if wake {
		if _, err := tx.Exec(ctx, "INSERT INTO node_projection_outbox(account_id,revision,cursor) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", account.String(), nextRevision, delta.Cursor); err != nil {
			return err
		}
	} else {
		// Baseline-suppressed revisions do not wake the client publisher, but
		// their provider cursor remains part of the durable committed record.
		// Mark the outbox row already published so LoadCommittedProjection can
		// recover that exact cursor without creating a pending wake.
		if _, err := tx.Exec(ctx, "INSERT INTO node_projection_outbox(account_id,revision,cursor,published_at) VALUES($1,$2,$3,clock_timestamp()) ON CONFLICT DO NOTHING", account.String(), nextRevision, delta.Cursor); err != nil {
			return err
		}
	}
	return committed.Validate()
}

// pruneProjectionChanges deletes the oldest revisions of account's change
// log, in the publication of revision (whose rows are written already), and
// earliest, the head's earliest retained revision before it. It deletes only
// a prefix, every revision below one bound, through the primary key, so the
// log never has a hole and min(revision) is the new earliest. A revision is
// discarded once its rows are older than maxProjectionChangeHistory, or once
// more than projectionChangeRowCap newer rows follow it, but never while it
// or an older revision waits for the publisher (an unpublished outbox row),
// and never the revision being published.
//
// Each step is an index probe except the row count, which reads up to the
// cap's index entries and so runs only every projectionRowCapInterval
// revisions, and only once the log could hold more than the cap.
// projectionAgedRevisionSQL finds the newest revision older than the history
// bound. The cutoff is now(), the transaction's start: a stable value, so it
// is an index condition on (account_id, created_at). clock_timestamp() is
// volatile and was applied as a filter to every retained row of the account
// on every publication (NA-5).
const projectionAgedRevisionSQL = `SELECT revision FROM node_projection_changes
		WHERE account_id=$1 AND created_at < now()-make_interval(secs => $2)
		ORDER BY created_at DESC, revision DESC LIMIT 1`

func pruneProjectionChanges(ctx context.Context, tx pgx.Tx, account identity.AccountID, revision, earliest uint64) error {
	// A head that never published has earliest 0; its log starts at 1.
	earliest = max(earliest, 1)
	var bound uint64
	var aged *int64
	if err := tx.QueryRow(ctx, projectionAgedRevisionSQL, account.String(), maxProjectionChangeHistory.Seconds()).Scan(&aged); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if aged != nil {
		bound = uint64(*aged) + 1
	}
	if revision >= earliest && revision%projectionRowCapInterval == 0 && (revision-earliest+1)*maxProjectionChangesPerRevision > projectionChangeRowCap {
		var capped *int64
		if err := tx.QueryRow(ctx, `SELECT revision FROM node_projection_changes
			WHERE account_id=$1 ORDER BY revision DESC, ordinal DESC OFFSET $2 LIMIT 1`, account.String(), int64(projectionChangeRowCap)).Scan(&capped); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if capped != nil {
			bound = max(bound, uint64(*capped)+1)
		}
	}
	if bound <= earliest {
		return nil
	}
	var pending *int64
	if err := tx.QueryRow(ctx, "SELECT min(revision) FROM node_projection_outbox WHERE account_id=$1 AND published_at IS NULL", account.String()).Scan(&pending); err != nil {
		return err
	}
	if pending != nil {
		bound = min(bound, uint64(*pending))
	}
	bound = min(bound, revision)
	if bound <= earliest {
		return nil
	}
	_, err := tx.Exec(ctx, "DELETE FROM node_projection_changes WHERE account_id=$1 AND revision < $2", account.String(), int64(bound))
	return err
}

// LoadCommittedProjection reads the identity-only publication record from the
// durable ledger after commit. A runtime may use this to wake a publisher, but
// never manufactures a client delta from a provider page held in memory.
func (r *Repository) LoadCommittedProjection(ctx context.Context, account identity.AccountID, revision uint64) (mail.CommittedProjection, error) {
	if r == nil || r.pool == nil || account.IsZero() || revision == 0 {
		return mail.CommittedProjection{}, mail.ErrConflict
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return mail.CommittedProjection{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	var head, earliest uint64
	if err := tx.QueryRow(ctx, "SELECT head.revision,GREATEST(head.earliest_retained_revision,COALESCE((SELECT min(change.revision) FROM node_projection_changes AS change WHERE change.account_id=head.account_id),head.earliest_retained_revision)) FROM node_projection_heads AS head WHERE head.account_id=$1", account.String()).Scan(&head, &earliest); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.CommittedProjection{}, mail.ErrNotFound
		}
		return mail.CommittedProjection{}, normalizeNodeError(err)
	}
	if revision > head || revision < earliest {
		return mail.CommittedProjection{}, mail.ErrNotFound
	}
	var cursor *string
	if err := tx.QueryRow(ctx, "SELECT cursor FROM node_projection_outbox WHERE account_id=$1 AND revision=$2", account.String(), revision).Scan(&cursor); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return mail.CommittedProjection{}, normalizeNodeError(err)
	}
	rows, err := tx.Query(ctx, "SELECT ordinal,logical_mailbox,provider_mailbox_id,provider_epoch,change_kind,message_id,thread_id,baseline_suppressed,flags_only FROM node_projection_changes WHERE account_id=$1 AND revision=$2 ORDER BY ordinal", account.String(), revision)
	if err != nil {
		return mail.CommittedProjection{}, normalizeNodeError(err)
	}
	defer rows.Close()
	projection := mail.CommittedProjection{Account: account, Revision: revision, EarliestRetainedRevision: earliest}
	if cursor != nil {
		projection.Cursor = *cursor
	}
	wantOrdinal := 0
	for rows.Next() {
		var ordinal int
		var rawLogical []byte
		var providerID string
		var epoch uint64
		var kind string
		var messageID, threadID *string
		var change mail.ProjectionChange
		if err := rows.Scan(&ordinal, &rawLogical, &providerID, &epoch, &kind, &messageID, &threadID, &change.BaselineSuppressed, &change.FlagsOnly); err != nil {
			return mail.CommittedProjection{}, normalizeNodeError(err)
		}
		if ordinal != wantOrdinal {
			return mail.CommittedProjection{}, mail.ErrConflict
		}
		wantOrdinal++
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil {
			return mail.CommittedProjection{}, mail.ErrConflict
		}
		change.LogicalMailbox = logical
		change.Provider = mail.ProviderMailbox{ID: providerID, Epoch: epoch}
		change.Kind = mail.ProjectionChangeKind(kind)
		if messageID != nil {
			change.MessageID = mail.MessageID(*messageID)
		}
		if threadID != nil {
			change.ThreadID = mail.ThreadID(*threadID)
		}
		if err := change.Validate(); err != nil {
			return mail.CommittedProjection{}, mail.ErrConflict
		}
		projection.Changes = append(projection.Changes, change)
	}
	if err := rows.Err(); err != nil {
		return mail.CommittedProjection{}, normalizeNodeError(err)
	}
	if len(projection.Changes) == 0 {
		return mail.CommittedProjection{}, mail.ErrNotFound
	}
	if err := projection.Validate(); err != nil {
		return mail.CommittedProjection{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return mail.CommittedProjection{}, normalizeNodeError(err)
	}
	return projection, nil
}

// LoadPendingProjectionPublications returns the oldest durable wakes that a
// publisher has not acknowledged. Projection change retention deliberately
// cannot discard these rows, so returning a revision here is proof that its
// complete identity-only record remains readable.
func (r *Repository) LoadPendingProjectionPublications(ctx context.Context, account identity.AccountID, limit int) ([]mail.CommittedProjection, error) {
	if r == nil || r.pool == nil || account.IsZero() || limit < 1 || limit > 500 {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, "SELECT revision FROM node_projection_outbox WHERE account_id=$1 AND published_at IS NULL ORDER BY revision LIMIT $2", account.String(), limit)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	revisions := make([]uint64, 0, limit)
	for rows.Next() {
		var revision uint64
		if err := rows.Scan(&revision); err != nil {
			return nil, normalizeNodeError(err)
		}
		revisions = append(revisions, revision)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	publications := make([]mail.CommittedProjection, 0, len(revisions))
	for _, revision := range revisions {
		publication, err := r.LoadCommittedProjection(ctx, account, revision)
		if err != nil {
			return nil, err
		}
		publications = append(publications, publication)
	}
	return publications, nil
}

// AcknowledgeProjectionPublication advances only the oldest pending outbox
// row. The CAS makes duplicate publisher acknowledgements harmless while
// preventing a later revision from overtaking a failed earlier wake.
func (r *Repository) AcknowledgeProjectionPublication(ctx context.Context, account identity.AccountID, revision uint64) error {
	if r == nil || r.pool == nil || account.IsZero() || revision == 0 {
		return mail.ErrConflict
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		var publishedAt *time.Time
		err := tx.QueryRow(ctx, "SELECT published_at FROM node_projection_outbox WHERE account_id=$1 AND revision=$2 FOR UPDATE", account.String(), revision).Scan(&publishedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.ErrNotFound
		}
		if err != nil {
			return err
		}
		if publishedAt != nil {
			return nil
		}
		tag, err := tx.Exec(ctx, "UPDATE node_projection_outbox SET published_at=clock_timestamp() WHERE account_id=$1 AND revision=$2 AND published_at IS NULL AND NOT EXISTS (SELECT 1 FROM node_projection_outbox WHERE account_id=$1 AND revision<$2 AND published_at IS NULL)", account.String(), revision)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrConflict
		}
		return nil
	})
}
func (r *Repository) Search(ctx context.Context, account identity.AccountID, query string, limit int) ([]mail.SearchResult, error) {
	page, err := r.SearchPage(ctx, account, true, nil, query, nil, limit)
	if err != nil {
		return nil, err
	}
	return page.Results, nil
}

// SearchPage runs scope resolution and keyset full-text search in one
// repeatable-read transaction. A caller gets all active projection revisions
// that affected the result page, allowing the search module to reject a stale
// opaque cursor without exposing provider state or issuing arbitrary SQL.
func (r *Repository) SearchPage(ctx context.Context, account identity.AccountID, allCurrent bool, selected []identity.LogicalMailboxID, query string, after *mail.SearchBoundary, limit int) (mail.SearchPage, error) {
	selectedBytes, err := validSearchPageRequest(account, allCurrent, selected, query, after, limit)
	if err != nil {
		return mail.SearchPage{}, err
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return mail.SearchPage{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	page, err := searchPageTx(ctx, tx, account, allCurrent, selected, selectedBytes, query, after, limit)
	if err != nil {
		return mail.SearchPage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return mail.SearchPage{}, normalizeNodeError(err)
	}
	return page, nil
}

// validSearchPageRequest checks a SearchPage request and returns the
// selected mailboxes' bytes.
func validSearchPageRequest(account identity.AccountID, allCurrent bool, selected []identity.LogicalMailboxID, query string, after *mail.SearchBoundary, limit int) ([][]byte, error) {
	if account.IsZero() || limit < 1 || limit > 201 || (allCurrent && len(selected) != 0) || (!allCurrent && len(selected) == 0) {
		return nil, mail.ErrConflict
	}
	if err := mail.ValidateSearchQuery(query); err != nil {
		return nil, err
	}
	if after != nil && (after.MessageID.Validate() != nil || after.ReceivedAt.IsZero() || math.IsNaN(after.Rank) || math.IsInf(after.Rank, 0) || after.Rank < 0 ||
		math.IsNaN(after.BestRank) || math.IsInf(after.BestRank, 0) || after.BestRank < 0 || after.NewestAt.IsZero()) {
		return nil, mail.ErrConflict
	}
	selectedBytes := make([][]byte, 0, len(selected))
	for index, logical := range selected {
		if logical == (identity.LogicalMailboxID{}) || index > 0 && string(selected[index-1].Bytes()) >= string(logical.Bytes()) {
			return nil, mail.ErrConflict
		}
		selectedBytes = append(selectedBytes, logical.Bytes())
	}
	return selectedBytes, nil
}

func searchPageTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, allCurrent bool, selected []identity.LogicalMailboxID, selectedBytes [][]byte, query string, after *mail.SearchBoundary, limit int) (mail.SearchPage, error) {
	var page mail.SearchPage
	rows, err := tx.Query(ctx, "SELECT revision.logical_mailbox,revision.revision FROM node_search_revisions AS revision WHERE revision.account_id=$1 AND ($2::boolean OR revision.logical_mailbox=ANY($3::bytea[])) AND EXISTS (SELECT 1 FROM node_provider_mailboxes AS provider WHERE provider.account_id=revision.account_id AND provider.logical_mailbox=revision.logical_mailbox AND provider.active) ORDER BY revision.logical_mailbox", account.String(), allCurrent, selectedBytes)
	if err != nil {
		return mail.SearchPage{}, normalizeNodeError(err)
	}
	defer rows.Close()
	seenSelected := make(map[identity.LogicalMailboxID]struct{}, len(selected))
	for rows.Next() {
		var rawLogical []byte
		var revision mail.SearchScopeRevision
		if err := rows.Scan(&rawLogical, &revision.Revision); err != nil {
			return mail.SearchPage{}, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil {
			return mail.SearchPage{}, mail.ErrConflict
		}
		revision.LogicalMailbox = logical
		page.ScopeRevisions = append(page.ScopeRevisions, revision)
		seenSelected[logical] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return mail.SearchPage{}, normalizeNodeError(err)
	}
	if !allCurrent && len(seenSelected) != len(selected) {
		return mail.SearchPage{}, mail.ErrNotFound
	}
	compiled, err := compileNodeSearch(ctx, tx, query, time.Now().UTC(), searchPageFixedArgs+1)
	if errors.Is(err, errNodeSearchUnsupported) {
		return page, nil
	}
	if err != nil {
		return mail.SearchPage{}, err
	}
	if !compiled.hasText {
		return page, nil
	}
	var afterRank, afterBest *float64
	var afterReceived, afterNewest *time.Time
	afterID := ""
	if after != nil {
		afterRank, afterBest = &after.Rank, &after.BestRank
		afterReceived, afterNewest = &after.ReceivedAt, &after.NewestAt
		afterID = string(after.MessageID)
	}
	args := append([]any{account.String(), allCurrent, selectedBytes, compiled.score, afterRank, compiled.proximity,
		afterReceived, afterID, afterBest, afterNewest, limit}, compiled.args...)
	rows, err = tx.Query(ctx, searchPageRankedSQL(compiled), args...)
	if err != nil {
		return mail.SearchPage{}, normalizeNodeError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var result mail.SearchResult
		if err := rows.Scan(&result.MessageID, &result.Rank, &result.ReceivedAt, &result.BestRank, &result.NewestAt); err != nil {
			return mail.SearchPage{}, normalizeNodeError(err)
		}
		page.Results = append(page.Results, result)
	}
	if err := rows.Err(); err != nil {
		return mail.SearchPage{}, normalizeNodeError(err)
	}
	return page, nil
}

// searchPageFixedArgs is how many placeholders searchPageRankedSQL takes before the compiled query's.
const searchPageFixedArgs = 11

// searchPageRankedSQL is a page of the compiled query's matches, ranked as the device ranks (core/policy/searchrank):
// the exact tier (compiledNodeSearch.tier), then the rank score. The score is a message's text rank (ts_rank_cd with
// the classes' weights, searchrank.ClassWeights: a subject or sender match over a body mention; cover density
// without length normalization, so copies of one template tie whatever their length and the query's words close
// together rank above the same words scattered) over the best text rank among the search's matches, in tenths,
// anything within a tenth of the best counting as the best; recency, 1 / (1 + age / 60 days), the age taken at the
// newest match; and proximity, the query's plain words side by side. The best and the newest are the first page's:
// a later page binds them from the cursor ($9, $10), so every page ranks alike. $4 is the text rank's query, $6 the
// words in sequence ("" for fewer than two); the compiled predicate's and tier's arguments follow $11.
func searchPageRankedSQL(compiled compiledNodeSearch) string {
	return `WITH active AS (
  SELECT logical_mailbox,provider_mailbox_id,epoch
  FROM node_provider_mailboxes
  WHERE account_id=$1 AND active AND ($2::boolean OR logical_mailbox=ANY($3::bytea[]))
), matched AS (
  SELECT message.id,message.received_at,
    ts_rank_cd(` + searchClassWeights + `,message.search_document,$4::tsquery)::float8 AS text_rank,
    CASE WHEN $6::text<>'' AND message.search_document @@ $6::tsquery THEN 1.0::float8 ELSE 0.0::float8 END AS is_near,
    (` + compiled.tier + `)::float8 AS tier
  FROM node_messages AS message
  WHERE message.account_id=$1
    AND (` + compiled.predicate + `)
    AND EXISTS (
      SELECT 1 FROM node_memberships AS membership
      JOIN active ON active.logical_mailbox=membership.logical_mailbox
        AND active.provider_mailbox_id=membership.provider_mailbox_id
        AND active.epoch=membership.epoch
      WHERE membership.account_id=message.account_id AND membership.message_id=message.id
    )
    AND NOT EXISTS (
      SELECT 1 FROM node_tombstones AS tombstone
      WHERE tombstone.account_id=message.account_id
        AND tombstone.message_id=message.id
        AND tombstone.provider_confirmed
    )
), normalized AS (
  SELECT matched.*,
    COALESCE($9::float8,MAX(text_rank) OVER ()) AS best_rank,
    COALESCE($10::timestamptz,MAX(received_at) OVER ()) AS newest_at
  FROM matched
), ranked AS (
  SELECT id,received_at,best_rank,newest_at,tier+LEAST(1.0::float8,
    ` + searchRankRelevanceWeight + `*(CASE WHEN best_rank>0 AND text_rank>0
      THEN floor(LEAST(1.0::float8,text_rank/best_rank/` + searchRankRelevanceTop + `)*10.0+0.5)/10.0 ELSE 0.0 END)
    + ` + searchRankRecencyWeight + `*(1.0/(1.0+GREATEST(0.0::float8,EXTRACT(EPOCH FROM (newest_at-received_at))::float8)/` + searchRankRecencyHalfLife + `))
    + ` + searchRankProximityWeight + `*is_near) AS rank
  FROM normalized
)
SELECT id,rank,received_at,best_rank,newest_at FROM ranked
WHERE $5::float8 IS NULL OR rank<$5 OR (rank=$5 AND received_at<$7) OR (rank=$5 AND received_at=$7 AND id>$8)
ORDER BY rank DESC,received_at DESC,id ASC LIMIT $11`
}

// searchClassWeights is searchrank.ClassWeights as ts_rank_cd's weights array ({D, C, B, A}).
var searchClassWeights = fmt.Sprintf("'{%g,%g,%g,%g}'::float4[]", searchrank.ClassWeights[0], searchrank.ClassWeights[1],
	searchrank.ClassWeights[2], searchrank.ClassWeights[3])

// The rank score's constants, as SQL literals.
var (
	searchRankRelevanceWeight = sqlFloat(searchrank.RelevanceWeight)
	searchRankRecencyWeight   = sqlFloat(searchrank.RecencyWeight)
	searchRankProximityWeight = sqlFloat(searchrank.ProximityWeight)
	searchRankRelevanceTop    = sqlFloat(searchrank.RelevanceTop)
	searchRankRecencyHalfLife = sqlFloat(searchrank.RecencyHalfLife)
)

func sqlFloat(value float64) string { return strconv.FormatFloat(value, 'f', -1, 64) + "::float8" }

// ReadMessage returns only a committed message that remains in an active
// provider epoch. Search/read never acquire provider or mutation locks.
func (r *Repository) ReadMessage(ctx context.Context, account identity.AccountID, id mail.MessageID) (mail.Message, error) {
	if r == nil || r.pool == nil || account.IsZero() || id.Validate() != nil {
		return mail.Message{}, mail.ErrConflict
	}
	return r.readMessageWithQuerier(ctx, r.pool, account, id)
}

// readMessageWithQuerier reads one message through source; r opens its
// sealed bodies.
func (r *Repository) readMessageWithQuerier(ctx context.Context, source projectionQueryer, account identity.AccountID, id mail.MessageID) (mail.Message, error) {
	return r.readMessageRow(ctx, source, account, id, true)
}

const (
	readMessageColumns = "SELECT message.id,message.thread_id,message.sender,message.recipients,message.subject,COALESCE(body.body,''),message.received_at,COALESCE(message.rfc_message_id,''),message.in_reply_to::text,message.message_references::text,message.from_addresses::text,message.sender_address::text,message.reply_to_addresses::text,message.to_addresses::text,message.cc_addresses::text,message.bcc_addresses::text,message.sent_at,body.text_state,body.html_state,body.html_body,body.body_sealed,body.html_body_sealed,body.list_unsubscribe_sealed,body.list_unsubscribe_post_sealed,message.conversation_key FROM node_messages AS message LEFT JOIN node_message_bodies AS body ON body.account_id=message.account_id AND body.message_id=message.id WHERE message.account_id=$1 AND message.id=$2"
	readMessageVisible = " AND EXISTS (SELECT 1 FROM node_memberships AS membership JOIN node_provider_mailboxes AS provider ON provider.account_id=membership.account_id AND provider.logical_mailbox=membership.logical_mailbox AND provider.provider_mailbox_id=membership.provider_mailbox_id AND provider.epoch=membership.epoch AND provider.active WHERE membership.account_id=message.account_id AND membership.message_id=message.id) AND NOT EXISTS (SELECT 1 FROM node_tombstones AS tombstone WHERE tombstone.account_id=message.account_id AND tombstone.message_id=message.id AND tombstone.provider_confirmed)"
)

// readMessageRow is readMessageWithQuerier; visibleOnly false also reads a
// row outside every active epoch or tombstoned (the search rebuild rewrites
// every row of a mailbox).
func (r *Repository) readMessageRow(ctx context.Context, source projectionQueryer, account identity.AccountID, id mail.MessageID, visibleOnly bool) (mail.Message, error) {
	message, _, err := r.readMessageRowKeyed(ctx, source, account, id, visibleOnly)
	return message, err
}

// readMessageRowKeyed is readMessageRow and the row's node_messages.conversation_key ("" while it has none).
func (r *Repository) readMessageRowKeyed(ctx context.Context, source projectionQueryer, account identity.AccountID, id mail.MessageID, visibleOnly bool) (mail.Message, string, error) {
	if source == nil || account.IsZero() || id.Validate() != nil {
		return mail.Message{}, "", mail.ErrConflict
	}
	query := readMessageColumns
	if visibleOnly {
		query += readMessageVisible
	}
	var read messageRowRead
	if err := read.scan(source.QueryRow(ctx, query, account.String(), string(id))); err != nil {
		return mail.Message{}, "", err
	}
	rows, err := source.Query(ctx, readMessageAttachmentsSQL, account.String(), string(id))
	if err != nil {
		return mail.Message{}, "", normalizeNodeError(err)
	}
	if read.attachments, err = scanMessageAttachments(rows); err != nil {
		return mail.Message{}, "", err
	}
	message, err := r.finishMessageRow(ctx, account, id, &read)
	return message, read.storedConversationKey(), err
}

const readMessageAttachmentsSQL = "SELECT part_id,filename,mime,size,hydrated,content_digest,disposition,content_id FROM node_attachments WHERE account_id=$1 AND message_id=$2 ORDER BY part_id"

// messageRowRead is one message row as read (readMessageColumns) and its
// attachments, before finishMessageRow decodes and opens it. Reading and
// finishing apart lets a page queue every message's reads in one batch.
type messageRowRead struct {
	message                                                         mail.Message
	rfcMessageID, inReplyTo, references, from, replyTo, to, cc, bcc string
	sender                                                          *string
	sentAt                                                          *time.Time
	textState, htmlState                                            string
	htmlBody                                                        *string
	bodySealed, htmlSealed                                          []byte
	listUnsubscribeSealed, listUnsubscribePostSealed                []byte
	conversationKey                                                 *string
	attachments                                                     []mail.Attachment
}

// storedConversationKey is the row's node_messages.conversation_key, "" while it has none (stored before 0106 and
// not yet backfilled).
func (read *messageRowRead) storedConversationKey() string {
	if read.conversationKey == nil {
		return ""
	}
	return *read.conversationKey
}

// scan reads row (readMessageColumns); no row is mail.ErrNotFound.
func (read *messageRowRead) scan(row pgx.Row) error {
	message := &read.message
	err := row.Scan(&message.ID, &message.ThreadID, &message.Sender, &message.Recipients, &message.Subject, &message.Body, &message.ReceivedAt, &read.rfcMessageID, &read.inReplyTo, &read.references, &read.from, &read.sender, &read.replyTo, &read.to, &read.cc, &read.bcc, &read.sentAt, &read.textState, &read.htmlState, &read.htmlBody, &read.bodySealed, &read.htmlSealed, &read.listUnsubscribeSealed, &read.listUnsubscribePostSealed, &read.conversationKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return mail.ErrNotFound
	}
	if err != nil {
		return normalizeNodeError(err)
	}
	return nil
}

// scanMessageAttachments reads and closes rows (readMessageAttachmentsSQL).
func scanMessageAttachments(rows pgx.Rows) ([]mail.Attachment, error) {
	defer rows.Close()
	var attachments []mail.Attachment
	for rows.Next() {
		var attachment mail.Attachment
		if err := rows.Scan(&attachment.PartID, &attachment.Filename, &attachment.MIME, &attachment.Size, &attachment.Hydrated, &attachment.ContentDigest, &attachment.Disposition, &attachment.ContentID); err != nil {
			return nil, normalizeNodeError(err)
		}
		attachments = append(attachments, attachment)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return attachments, nil
}

// finishMessageRow decodes read's JSON columns and opens its sealed bodies.
func (r *Repository) finishMessageRow(ctx context.Context, account identity.AccountID, id mail.MessageID, read *messageRowRead) (mail.Message, error) {
	message := read.message
	message.RFCMessageID = read.rfcMessageID
	if err := decodeProjectionJSON(read.inReplyTo, &message.InReplyTo); err != nil {
		return mail.Message{}, mail.ErrConflict
	}
	if err := decodeProjectionJSON(read.references, &message.References); err != nil {
		return mail.Message{}, mail.ErrConflict
	}
	if err := decodeProjectionJSON(read.from, &message.From); err != nil {
		return mail.Message{}, mail.ErrConflict
	}
	if read.sender != nil {
		var value mail.Address
		if err := decodeProjectionJSON(*read.sender, &value); err != nil {
			return mail.Message{}, mail.ErrConflict
		}
		message.SenderAddress = &value
	}
	for _, value := range []struct {
		encoded string
		target  *[]mail.Address
	}{{read.replyTo, &message.ReplyTo}, {read.to, &message.To}, {read.cc, &message.CC}, {read.bcc, &message.BCC}} {
		if err := decodeProjectionJSON(value.encoded, value.target); err != nil {
			return mail.Message{}, mail.ErrConflict
		}
	}
	if read.sentAt != nil {
		copy := read.sentAt.UTC()
		message.SentAt = &copy
	}
	bodyRow := messageBodyRow(account.String(), string(id))
	var err error
	if message.Body, err = r.openText(ctx, contentseal.BodyText, bodyRow, message.Body, read.bodySealed); err != nil {
		return mail.Message{}, err
	}
	message.TextBody = mail.BodyValue{State: mail.BodyState(read.textState), Value: message.Body}
	message.HTMLBody = mail.BodyValue{State: mail.BodyState(read.htmlState)}
	var htmlPlain string
	if read.htmlBody != nil {
		htmlPlain = *read.htmlBody
	}
	if message.HTMLBody.Value, err = r.openText(ctx, contentseal.BodyHTML, bodyRow, htmlPlain, read.htmlSealed); err != nil {
		return mail.Message{}, err
	}
	if message.ListUnsubscribe, err = r.openText(ctx, contentseal.ListUnsubscribe, bodyRow, "", read.listUnsubscribeSealed); err != nil {
		return mail.Message{}, err
	}
	if message.ListUnsubscribePost, err = r.openText(ctx, contentseal.ListUnsubscribePost, bodyRow, "", read.listUnsubscribePostSealed); err != nil {
		return mail.Message{}, err
	}
	message.Attachments = read.attachments
	if err := message.Validate(); err != nil {
		return mail.Message{}, mail.ErrConflict
	}
	return message, nil
}

func decodeProjectionJSON[T any](encoded string, target *T) error {
	if encoded == "" || target == nil {
		return errors.New("projection JSON is unavailable")
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(encoded)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("projection JSON contains trailing data")
	}
	return nil
}

func (r *Repository) SaveDraft(ctx context.Context, account identity.AccountID, draft mail.Draft, expected uint64) error {
	if account.IsZero() || draft.Validate(expected) != nil {
		return mail.ErrConflict
	}
	record, err := draftRecordFor(draft)
	if err != nil {
		return mail.ErrConflict
	}
	// Seal before the transaction, so a key lookup holds no row lock.
	if err := r.sealDraftRecord(ctx, account, &record); err != nil {
		return err
	}
	arguments := record.arguments(account)
	return r.transact(ctx, func(tx pgx.Tx) error {
		var tag pgconn.CommandTag
		var err error
		if expected == 0 {
			tag, err = tx.Exec(ctx, "INSERT INTO node_drafts(account_id,id,revision,subject,body,updated_at,logical_mailbox,from_addresses,to_addresses,cc_addresses,bcc_addresses,markdown_body,rfc_message_id,rfc5322,content_digest,source_thread_id,in_reply_to,message_references,provider_mailbox_id,provider_epoch,provider_raw_id,previous_provider_mailbox_id,previous_provider_epoch,previous_provider_raw_id,provider_sync_state,deleted_at,attachments,body_sealed,markdown_body_sealed,rfc5322_sealed,rfc5322_bytes) VALUES($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9::jsonb,$10::jsonb,$11::jsonb,$12,$13,$14,$15,$16,$17::jsonb,$18::jsonb,$19,$20,$21,$22,$23,$24,$25,$26,$27::jsonb,$28,$29,$30,$31) ON CONFLICT DO NOTHING", arguments...)
		} else {
			updateArguments := append(append([]any(nil), arguments...), expected)
			// A durable draft tombstone is one-way through the generic repository
			// surface. Signed child finalization performs its tightly fenced
			// provider-rejection reversal inside its own transaction below.
			tag, err = tx.Exec(ctx, "UPDATE node_drafts SET revision=$3,subject=$4,body=$5,updated_at=$6,logical_mailbox=$7,from_addresses=$8::jsonb,to_addresses=$9::jsonb,cc_addresses=$10::jsonb,bcc_addresses=$11::jsonb,markdown_body=$12,rfc_message_id=$13,rfc5322=$14,content_digest=$15,source_thread_id=$16,in_reply_to=$17::jsonb,message_references=$18::jsonb,provider_mailbox_id=$19,provider_epoch=$20,provider_raw_id=$21,previous_provider_mailbox_id=$22,previous_provider_epoch=$23,previous_provider_raw_id=$24,provider_sync_state=$25,deleted_at=$26,attachments=$27::jsonb,body_sealed=$28,markdown_body_sealed=$29,rfc5322_sealed=$30,rfc5322_bytes=$31 WHERE account_id=$1 AND id=$2 AND revision=$32 AND (deleted_at IS NULL OR $26::timestamptz IS NOT NULL)", updateArguments...)
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrRevisionMismatch
		}
		if err := deleteUsedDraftUploadTx(ctx, tx, account, draft.RFC5322, draft.ContentDigest); err != nil {
			return err
		}
		return persistDraftAttachmentProjection(ctx, tx, account, draft)
	})
}

// persistDraftAttachmentProjection gives a provider-backed draft bindings only
// after Task 5 has already projected its exact provider raw membership. The
// RFC Message-ID is descriptive metadata, never the canonical message identity
// or authority to write node_messages/node_memberships.
func persistDraftAttachmentProjection(ctx context.Context, tx pgx.Tx, account identity.AccountID, draft mail.Draft) error {
	if draft.ProviderRef == nil || draft.DeletedAt != nil || len(draft.Attachments) == 0 {
		return nil
	}
	if draft.LogicalMailbox == (identity.LogicalMailboxID{}) || draft.ProviderRef.Mailbox.Validate() != nil || draft.ProviderRef.RawID == "" {
		return mail.ErrConflict
	}
	var messageID mail.MessageID
	err := tx.QueryRow(ctx, `SELECT membership.message_id
		FROM node_memberships AS membership
		JOIN node_provider_mailboxes AS provider
			ON provider.account_id=membership.account_id
			AND provider.logical_mailbox=membership.logical_mailbox
			AND provider.provider_mailbox_id=membership.provider_mailbox_id
			AND provider.epoch=membership.epoch
			AND provider.active
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2
			AND membership.provider_mailbox_id=$3 AND membership.epoch=$4 AND membership.raw_id=$5
		FOR KEY SHARE`, account.String(), draft.LogicalMailbox.Bytes(), draft.ProviderRef.Mailbox.ID, draft.ProviderRef.Mailbox.Epoch, draft.ProviderRef.RawID).Scan(&messageID)
	if errors.Is(err, pgx.ErrNoRows) {
		// The provider append is not canonical projection evidence. Leave Task 6
		// attachment facts pending until an authoritative Task 5 sync observes it.
		return mail.ErrConflict
	}
	if err != nil {
		return err
	}
	return ensureProjectionAttachmentBindings(ctx, tx, account, draft.LogicalMailbox, messageID)
}

// ReadDraft returns the complete account-local draft projection. It is the
// only repository read used to construct a provider append or SMTP submit, so
// those side effects never rebuild a message from lossy subject/body fields.
func (r *Repository) ReadDraft(ctx context.Context, account identity.AccountID, id mail.DraftID) (mail.Draft, error) {
	if account.IsZero() || id.Validate() != nil {
		return mail.Draft{}, mail.ErrConflict
	}
	var record draftRecord
	err := r.pool.QueryRow(ctx, "SELECT "+draftColumns+" FROM node_drafts WHERE account_id=$1 AND id=$2", account.String(), string(id)).Scan(record.scanTargets()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return mail.Draft{}, mail.ErrNotFound
	}
	if err != nil {
		return mail.Draft{}, normalizeNodeError(err)
	}
	if err := r.openDraftRecord(ctx, account, &record); err != nil {
		return mail.Draft{}, err
	}
	draft, err := record.Draft()
	if err != nil {
		return mail.Draft{}, mail.ErrConflict
	}
	return draft, nil
}

// DraftHead is a stored draft read without loading its RFC 5322 bytes, for a reader that
// needs only its state (a send's draft-state check, a held draft's read by reference).
// Draft is complete except RFC5322, which is present only when the content fits the
// read's inline bound; ContentDigest is always the content's SHA-256 and RFC5322Bytes its
// size.
type DraftHead struct {
	Draft        mail.Draft
	RFC5322Bytes int64
}

// ReadDraftHead reads a draft like ReadDraft but carries its RFC 5322 bytes only when they
// and its Markdown source together are at most inlineBytes (0: never), so a 35 MiB draft
// is neither transferred nor hashed for a state read. Its content checks are those of the
// stored row (0067's caps, SaveDraft's digest).
func (r *Repository) ReadDraftHead(ctx context.Context, account identity.AccountID, id mail.DraftID, inlineBytes int64) (DraftHead, error) {
	if account.IsZero() || id.Validate() != nil {
		return DraftHead{}, mail.ErrConflict
	}
	var record draftRecord
	var size int64
	// The content (plaintext or sealed) is selected only when it and the
	// Markdown source fit inlineBytes; sizes come from the readable columns.
	inline := draftContentBytesSQL + "+COALESCE(octet_length(markdown_body),octet_length(markdown_body_sealed)-" + sealOverheadSQL + ",0)<=$3"
	err := r.pool.QueryRow(ctx, "SELECT id,revision,subject,body,updated_at,logical_mailbox,from_addresses::text,to_addresses::text,cc_addresses::text,bcc_addresses::text,markdown_body,rfc_message_id,CASE WHEN "+inline+" THEN rfc5322 END,content_digest,source_thread_id,in_reply_to::text,message_references::text,provider_mailbox_id,provider_epoch,provider_raw_id,previous_provider_mailbox_id,previous_provider_epoch,previous_provider_raw_id,provider_sync_state,deleted_at,attachments::text,body_sealed,markdown_body_sealed,CASE WHEN "+inline+" THEN rfc5322_sealed END,rfc5322_bytes,COALESCE("+draftContentBytesSQL+",0) FROM node_drafts WHERE account_id=$1 AND id=$2", account.String(), string(id), inlineBytes).Scan(append(record.scanTargets(), &size)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return DraftHead{}, mail.ErrNotFound
	}
	if err != nil {
		return DraftHead{}, normalizeNodeError(err)
	}
	if err := r.openDraftRecord(ctx, account, &record); err != nil {
		return DraftHead{}, err
	}
	digest := record.ContentDigest
	if record.RFC5322 == nil {
		// Draft validation pairs a digest with its bytes; the omitted bytes' digest is
		// put back after it.
		record.ContentDigest = nil
	}
	draft, err := record.Draft()
	if err != nil {
		return DraftHead{}, mail.ErrConflict
	}
	draft.ContentDigest = digest
	return DraftHead{Draft: draft, RFC5322Bytes: size}, nil
}

func (r *Repository) readDraftTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, id mail.DraftID, lock bool) (mail.Draft, error) {
	if account.IsZero() || id.Validate() != nil {
		return mail.Draft{}, mail.ErrConflict
	}
	query := "SELECT " + draftColumns + " FROM node_drafts WHERE account_id=$1 AND id=$2"
	if lock {
		query += " FOR UPDATE"
	}
	var record draftRecord
	err := tx.QueryRow(ctx, query, account.String(), string(id)).Scan(record.scanTargets()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return mail.Draft{}, mail.ErrNotFound
	}
	if err != nil {
		return mail.Draft{}, err
	}
	if err := r.openDraftRecord(ctx, account, &record); err != nil {
		return mail.Draft{}, err
	}
	draft, err := record.Draft()
	if err != nil {
		return mail.Draft{}, mail.ErrConflict
	}
	return draft, nil
}

// updateDraftTx is private to coupled child finalization. Unlike SaveDraft it
// can clear a delete tombstone only after FinalizeDraftChild has established
// the exact signed delete rejection transition while holding both receipts.
// current is the stored draft the caller read in tx with readDraftTx(lock);
// draft replaces it at revision current.Revision+1.
func (r *Repository) updateDraftTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, draft mail.Draft, current mail.Draft) error {
	expected := current.Revision
	if account.IsZero() || draft.Validate(expected) != nil {
		return mail.ErrConflict
	}
	record, err := draftRecordFor(draft)
	if err != nil {
		return mail.ErrConflict
	}
	var tag pgconn.CommandTag
	if draft.Body == current.Body && draft.MarkdownBody == current.MarkdownBody && bytes.Equal(draft.RFC5322, current.RFC5322) {
		// A state-only transition (current is the row read under FOR UPDATE):
		// the stored content columns, sealed or not, stay as they are. The
		// envelopes bind no revision or state, so they remain valid, and a
		// 35 MiB draft is neither resealed nor rewritten.
		a := record.arguments(account)
		arguments := append(append(append(append(append([]any(nil), a[0:4]...), a[5:11]...), a[12]), a[14:27]...), expected)
		tag, err = tx.Exec(ctx, "UPDATE node_drafts SET revision=$3,subject=$4,updated_at=$5,logical_mailbox=$6,from_addresses=$7::jsonb,to_addresses=$8::jsonb,cc_addresses=$9::jsonb,bcc_addresses=$10::jsonb,rfc_message_id=$11,content_digest=$12,source_thread_id=$13,in_reply_to=$14::jsonb,message_references=$15::jsonb,provider_mailbox_id=$16,provider_epoch=$17,provider_raw_id=$18,previous_provider_mailbox_id=$19,previous_provider_epoch=$20,previous_provider_raw_id=$21,provider_sync_state=$22,deleted_at=$23,attachments=$24::jsonb WHERE account_id=$1 AND id=$2 AND revision=$25", arguments...)
	} else {
		if err := r.sealDraftRecord(ctx, account, &record); err != nil {
			return err
		}
		arguments := append(record.arguments(account), expected)
		tag, err = tx.Exec(ctx, "UPDATE node_drafts SET revision=$3,subject=$4,body=$5,updated_at=$6,logical_mailbox=$7,from_addresses=$8::jsonb,to_addresses=$9::jsonb,cc_addresses=$10::jsonb,bcc_addresses=$11::jsonb,markdown_body=$12,rfc_message_id=$13,rfc5322=$14,content_digest=$15,source_thread_id=$16,in_reply_to=$17::jsonb,message_references=$18::jsonb,provider_mailbox_id=$19,provider_epoch=$20,provider_raw_id=$21,previous_provider_mailbox_id=$22,previous_provider_epoch=$23,previous_provider_raw_id=$24,provider_sync_state=$25,deleted_at=$26,attachments=$27::jsonb,body_sealed=$28,markdown_body_sealed=$29,rfc5322_sealed=$30,rfc5322_bytes=$31 WHERE account_id=$1 AND id=$2 AND revision=$32", arguments...)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return mail.ErrRevisionMismatch
	}
	if err := persistDraftAttachmentProjection(ctx, tx, account, draft); err != nil {
		return err
	}
	return nil
}

func (r *Repository) RecordOperation(ctx context.Context, account identity.AccountID, op mail.Operation) (mail.Operation, error) {
	if err := op.ValidateForRecord(); err != nil {
		return mail.Operation{}, err
	}
	var digest []byte
	var old mail.Operation
	var signerDeviceID *string
	var signerTrustEpoch *uint64
	var proposedSignerDeviceID *string
	var proposedSignerTrustEpoch *uint64
	if !op.SignerDeviceID.IsZero() {
		value := op.SignerDeviceID.String()
		proposedSignerDeviceID = &value
		epoch := op.SignerTrustEpoch.Uint64()
		proposedSignerTrustEpoch = &epoch
	}
	err := r.pool.QueryRow(ctx, "INSERT INTO node_operations(account_id,id,digest,state,result,reconciled,signer_device_id,signer_trust_epoch) VALUES($1,$2,$3,'pending','',false,$4,$5) ON CONFLICT(tenant_id,account_id,id) DO UPDATE SET id=excluded.id RETURNING digest,state,result,reconciled,signer_device_id,signer_trust_epoch", account.String(), op.ID, op.Digest[:], proposedSignerDeviceID, proposedSignerTrustEpoch).Scan(&digest, &old.State, &old.Result, &old.Reconciled, &signerDeviceID, &signerTrustEpoch)
	if err != nil {
		return mail.Operation{}, normalizeNodeError(err)
	}
	if string(digest) != string(op.Digest[:]) {
		return mail.Operation{}, mail.ErrConflict
	}
	old.ID = op.ID
	copy(old.Digest[:], digest)
	if err := hydrateOperationSigner(&old, signerDeviceID, signerTrustEpoch); err != nil || old.SignerDeviceID != op.SignerDeviceID || old.SignerTrustEpoch != op.SignerTrustEpoch {
		return mail.Operation{}, mail.ErrConflict
	}
	return old, nil
}

func (r *Repository) TransitionOperation(ctx context.Context, account identity.AccountID, id string, state mail.OperationState, result []byte, reconciled bool) error {
	if err := (mail.Operation{ID: id}).ValidateForRecord(); err != nil {
		return err
	}
	if result == nil {
		result = []byte{}
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		var current mail.OperationState
		if err := tx.QueryRow(ctx, "SELECT state FROM node_operations WHERE account_id=$1 AND id=$2 FOR UPDATE", account.String(), id).Scan(&current); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return mail.ErrConflict
			}
			return err
		}
		if err := current.ValidateTransition(state, reconciled, result); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "UPDATE node_operations SET state=$3,result=$4,reconciled=$5 WHERE account_id=$1 AND id=$2 AND state=$6", account.String(), id, string(state), result, reconciled, string(current))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrConflict
		}
		return nil
	})
}

const (
	maxNonterminalMailboxOperations = 256
	// This must match mail.OperationJournal and the unified migration's
	// canonical_bytes CHECK. Keeping the admission bound identical prevents a
	// surprising late SQL rejection after a caller has already authenticated a
	// large operation.
	maxMailboxOperationCanonicalBytes = 256 << 10
	maximumOperationRetryBackoff      = 5 * time.Minute
)

// RecordDurableOperation persists the exact already-verified canonical operation
// before a mutation lane may claim provider execution. Equal operation IDs are
// replayed only when every identity coordinate and byte matches exactly.
func (r *Repository) RecordDurableOperation(ctx context.Context, account identity.AccountID, entry mail.OperationJournal) (mail.OperationJournal, error) {
	if account.IsZero() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	if err := entry.ValidateForJournalRecord(); err != nil {
		return mail.OperationJournal{}, err
	}
	evidence, err := mail.EncodeRecoveryEvidence(entry.RecoveryEvidence)
	if err != nil {
		return mail.OperationJournal{}, err
	}
	// Sealed before the transaction, so a key lookup holds no row lock. A
	// replay of a stored receipt compares the opened bytes and drops this.
	canonicalSealed, err := r.sealBytes(ctx, contentseal.OperationCanonical, operationRow(account.String(), entry.ID), entry.Canonical)
	if err != nil {
		return mail.OperationJournal{}, err
	}
	var result mail.OperationJournal
	err = r.transact(ctx, func(tx pgx.Tx) error {
		var authorityEpoch uint64
		if err := tx.QueryRow(ctx, "SELECT authority_epoch FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2 FOR NO KEY UPDATE", account.String(), entry.LogicalMailbox.Bytes()).Scan(&authorityEpoch); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return mail.ErrNotFound
			}
			return err
		}
		// Resolution's repeatable-read authority proof is only a snapshot. The
		// child admission lock closes a writer-epoch rotation between resolution
		// and Record, before a stale signed command can reach provider start.
		if authorityEpoch != entry.AuthorityEpoch {
			return mail.ErrStaleEpoch
		}
		// Keep the durable lock order everywhere provider work can begin:
		// logical mailbox -> child receipt -> active provider generation rows.
		existing, found, err := r.durableOperationTx(ctx, tx, account, entry.ID, true)
		if err != nil {
			return err
		}
		if found {
			if !sameDurableOperation(existing, entry) {
				return mail.ErrConflict
			}
			result = existing
			return nil
		}
		if err := validateOperationProviderGenerationsTx(ctx, tx, account, entry); err != nil {
			return err
		}
		var count int
		var bytesUsed int64
		// Keep admission identical to ListDurableRecoveryHeadPage: an
		// unreconciled delivery-uncertain receipt is terminal to its caller but
		// still consumes bounded recovery work. Reconciled terminal receipts do
		// not consume this mailbox budget.
		if err := tx.QueryRow(ctx, "SELECT count(*),COALESCE(sum(COALESCE(octet_length(canonical_bytes),octet_length(canonical_sealed)-"+sealOverheadSQL+")),0) FROM node_operations WHERE account_id=$1 AND logical_mailbox=$2 AND (state IN ('pending','executing','reconciling') OR (state='delivery_uncertain' AND reconciled=false))", account.String(), entry.LogicalMailbox.Bytes()).Scan(&count, &bytesUsed); err != nil {
			return err
		}
		if count >= maxNonterminalMailboxOperations || bytesUsed > maxMailboxOperationCanonicalBytes-int64(len(entry.Canonical)) {
			return mail.ErrConflict
		}
		var signerDeviceID *string
		var signerTrustEpoch *uint64
		if !entry.SignerDeviceID.IsZero() {
			value := entry.SignerDeviceID.String()
			signerDeviceID = &value
			epoch := entry.SignerTrustEpoch.Uint64()
			signerTrustEpoch = &epoch
		}
		draftID, draftAction, draftExpected, draftAppendMailbox, draftAppendEpoch := draftChildEvidenceColumns(entry.DraftChild)
		moveTargetID, moveTargetEpoch := moveDestinationColumns(entry.MoveDestination)
		canonicalPlain := entry.Canonical
		if canonicalSealed != nil {
			canonicalPlain = nil
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_operations(account_id,id,digest,state,result,reconciled,logical_mailbox,authority_epoch,operation_kind,canonical_bytes,attempt,available_at,created_at,lease_owner,lease_expires_at,provider_started_at,reconciliation_started_at,evidence_kind,message_id,provider_mailbox_id,provider_epoch,raw_id,move_target_provider_mailbox_id,move_target_provider_epoch,provider_reference,sent_copy_state,signer_device_id,signer_trust_epoch,draft_id,draft_action,draft_expected_revision,draft_append_provider_mailbox_id,draft_append_provider_epoch,canonical_sealed) VALUES($1,$2,$3,'pending','',false,$4,$5,$6,$7,0,clock_timestamp(),clock_timestamp(),NULL,NULL,NULL,NULL,$8,$9,$10,$11,$12,$13,$14,NULL,NULL,$15,$16,$17,$18,$19,$20,$21,$22)", account.String(), entry.ID, entry.Digest[:], entry.LogicalMailbox.Bytes(), entry.AuthorityEpoch, string(entry.Kind), canonicalPlain, string(evidence.Kind), nullableEvidenceString(evidence.MessageID), nullableEvidenceString(evidence.ProviderMailboxID), nullableEvidenceUint64(evidence.ProviderEpoch), nullableEvidenceString(evidence.RawID), moveTargetID, moveTargetEpoch, signerDeviceID, signerTrustEpoch, draftID, draftAction, draftExpected, draftAppendMailbox, draftAppendEpoch, canonicalSealed); err != nil {
			return err
		}
		stored, found, err := r.durableOperationTx(ctx, tx, account, entry.ID, false)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return mail.ErrConflict
		}
		result = stored
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return result, nil
}

// ReadDurableOperation returns one immutable child receipt for replay
// inspection. It does not resolve provider routing and is deliberately scoped
// to the account owning the receipt.
func (r *Repository) ReadDurableOperation(ctx context.Context, account identity.AccountID, id string) (mail.OperationJournal, error) {
	if account.IsZero() || id == "" {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var result mail.OperationJournal
	err := r.transact(ctx, func(tx pgx.Tx) error {
		entry, found, err := r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil {
			return err
		}
		if !found {
			return mail.ErrNotFound
		}
		result = entry
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, normalizeNodeError(err)
	}
	return result, nil
}

// A mailbox's head is its oldest unfinished receipt, by admission (created_at, id). The
// head used to be ordered by available_at first, so a retry's backoff moved a receipt
// behind one admitted after it: the later action ran first and the retried one ran after
// it and won (mark read, then unread, ended read). available_at only says when the head
// may run again; while it backs off, the mailbox's later receipts wait (NS-1).
//
// UnfinishedDurableOperations are the account's receipts the Node can drive now: each
// logical mailbox's head (the row ClaimMailboxOperation would take, in its order) when it
// never reached the provider (pending, or executing without a provider-start mark) and is
// due (a retry's backoff has passed), oldest first, at most limit. A receipt behind its
// mailbox's head, or waiting out a backoff, would only answer "not yet": it is listed once
// the head ends or the backoff passes.
func (r *Repository) UnfinishedDurableOperations(ctx context.Context, account identity.AccountID, limit int) ([]mail.OperationJournal, error) {
	if account.IsZero() || limit <= 0 {
		return nil, mail.ErrConflict
	}
	var result []mail.OperationJournal
	err := r.transact(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM (
			SELECT DISTINCT ON (logical_mailbox) id,state,provider_started_at,available_at,created_at
			FROM node_operations
			WHERE account_id=$1 AND logical_mailbox IS NOT NULL AND state IN ('pending','executing','reconciling')
			ORDER BY logical_mailbox,created_at,id
		) heads
		WHERE state IN ('pending','executing') AND provider_started_at IS NULL AND available_at<=clock_timestamp()
		ORDER BY available_at,created_at,id LIMIT $2`, account.String(), limit)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		result = make([]mail.OperationJournal, 0, len(ids))
		for _, id := range ids {
			entry, found, err := r.durableOperationTx(ctx, tx, account, id, false)
			if err != nil {
				return err
			}
			if found {
				result = append(result, entry)
			}
		}
		return nil
	})
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	return result, nil
}

// ClaimMailboxOperation claims only the oldest nonterminal operation in one
// logical mailbox. The logical-mailbox row is locked before the head is
// selected, matching RecordDurableOperation's lock and making the journal's
// ordering durable across processes. No provider I/O occurs in this
// transaction.
func (r *Repository) ClaimMailboxOperation(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, owner string, now, expiresAt time.Time) (mail.OperationJournal, bool, error) {
	if account.IsZero() || logical == (identity.LogicalMailboxID{}) || owner == "" || len(owner) > 64 || now.IsZero() || expiresAt.IsZero() || !expiresAt.After(now) {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	// Known before any lease it writes can be read by recovery.
	processOperationLeaseOwners.add(owner)
	var result mail.OperationJournal
	acquired := false
	err := r.transactObservingHeads(ctx, func(tx pgx.Tx, heads *unstartedHeadAttempt) error {
		var authorityEpoch uint64
		if err := tx.QueryRow(ctx, "SELECT authority_epoch FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2 FOR NO KEY UPDATE", account.String(), logical.Bytes()).Scan(&authorityEpoch); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return mail.ErrNotFound
			}
			return err
		}
		// A reconciling head whose window has elapsed is resolved here and the
		// next head is examined, so an unobservable receipt cannot hold the lane
		// forever. Each pass terminalizes one row, so the loop is bounded by the
		// lane's non-terminal rows.
		var lastExpired *mail.OperationJournal
		for pass := 0; ; pass++ {
			if pass > maxNonterminalMailboxOperations {
				return mail.ErrConflict
			}
			var id string
			err := tx.QueryRow(ctx, "SELECT id FROM node_operations WHERE account_id=$1 AND logical_mailbox=$2 AND state IN ('pending','executing','reconciling') ORDER BY created_at,id LIMIT 1 FOR UPDATE", account.String(), logical.Bytes()).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				heads.forgetMailbox(account, logical)
				if lastExpired != nil {
					result = *lastExpired
					return nil
				}
				return mail.ErrConflict
			}
			if err != nil {
				return err
			}
			entry, found, err := r.durableOperationTx(ctx, tx, account, id, false)
			if err != nil || !found {
				if err != nil {
					return err
				}
				return mail.ErrConflict
			}
			providerGenerationErr := validateOperationProviderGenerationsTx(ctx, tx, account, entry)
			if providerGenerationErr != nil && !errors.Is(providerGenerationErr, mail.ErrStaleEpoch) {
				return providerGenerationErr
			}
			if entry.AuthorityEpoch != authorityEpoch || errors.Is(providerGenerationErr, mail.ErrStaleEpoch) {
				// A committed provider-start boundary remains authoritative even if a
				// newer logical writer epoch exists. It may have produced an effect,
				// so recovery must observe/reconcile it rather than manufacture a
				// no-effect conflict receipt.
				if entry.ProviderStartedAt != nil || entry.State == mail.OperationReconciling {
					stored := entry
					if entry.State == mail.OperationExecuting && entry.ProviderStartedAt != nil {
						if err := transitionOperationToReconciliation(ctx, tx, account, entry.ID, entry.Digest, now.UTC()); err != nil {
							return err
						}
						stored, found, err = r.durableOperationTx(ctx, tx, account, entry.ID, false)
						if err != nil {
							return err
						}
						if !found {
							return mail.ErrConflict
						}
					}
					expired, didExpire, err := r.expireReconciliationTx(ctx, tx, account, stored, now.UTC())
					if err != nil {
						return err
					}
					if didExpire {
						lastExpired = &expired
						continue
					}
					result = stored
					return nil
				}
				reason := unstartedConflictSemantic
				if errors.Is(providerGenerationErr, mail.ErrStaleEpoch) {
					reason = unstartedConflictProviderEpoch
				}
				result, err = r.finalizeUnstartedOperationConflictTx(ctx, tx, account, entry, owner, now.UTC(), true, reason)
				return err
			}
			// A head that can no longer hold the lane (an expired reconciling
			// receipt, or a never-started receipt this process has observed as
			// the head for mail.UnstartedHeadWindow) is resolved here and the
			// next head is examined with a fresh observation.
			var expiredHead mail.OperationJournal
			var didExpireHead bool
			if entry.State == mail.OperationReconciling {
				heads.forgetMailbox(account, logical)
				expiredHead, didExpireHead, err = r.expireReconciliationTx(ctx, tx, account, entry, now.UTC())
			} else {
				expiredHead, didExpireHead, err = r.expireAbandonedHeadTx(ctx, tx, heads, account, entry, owner, now.UTC())
			}
			if err != nil {
				return err
			}
			if didExpireHead {
				lastExpired = &expiredHead
				continue
			}
			switch entry.State {
			case mail.OperationPending:
				// A newly recorded entry has Attempt 0 and an available_at assigned
				// by PostgreSQL. Claim it immediately even if the process clock is
				// microscopically behind that database timestamp. Only a prior
				// RetrySafe attempt may use a future available_at as a backoff fence.
				if entry.Attempt != 0 && now.Before(entry.AvailableAt) {
					result = entry
					return nil
				}
				if err := updateOperationClaim(ctx, tx, account, entry.ID, entry.Digest, owner, expiresAt, false); err != nil {
					return err
				}
				acquired = true
			case mail.OperationExecuting:
				if entry.ProviderStartedAt != nil {
					if err := transitionOperationToReconciliation(ctx, tx, account, entry.ID, entry.Digest, now); err != nil {
						return err
					}
				} else if entry.LeaseExpiresAt == nil || !now.Before(*entry.LeaseExpiresAt) || entry.LeaseOwner == owner {
					if err := updateOperationClaim(ctx, tx, account, entry.ID, entry.Digest, owner, expiresAt, true); err != nil {
						return err
					}
					acquired = true
				}
			case mail.OperationReconciling:
				// An observed provider truth path owns this durable barrier until
				// its reconciliation window elapses (checked below).
			default:
				return mail.ErrConflict
			}
			stored, found, err := r.durableOperationTx(ctx, tx, account, entry.ID, false)
			if err != nil || !found {
				if err != nil {
					return err
				}
				return mail.ErrConflict
			}
			if !acquired {
				expired, didExpire, err := r.expireReconciliationTx(ctx, tx, account, stored, now.UTC())
				if err != nil {
					return err
				}
				if didExpire {
					lastExpired = &expired
					continue
				}
			}
			result = stored
			return nil
		}
	})
	if err != nil {
		return mail.OperationJournal{}, false, err
	}
	return result, acquired, nil
}

// ListDurableRecoveryHeadPage returns one oldest recovery head per logical
// mailbox in keyset order. A full page is never silently treated as a complete
// account scan: Exhausted is explicit and the caller must continue from Next
// before runtime readiness can advance.
func (r *Repository) ListDurableRecoveryHeadPage(ctx context.Context, account identity.AccountID, after *mail.RecoveryHeadCursor, limit int) (mail.OperationRecoveryHeadPage, error) {
	if r == nil || r.pool == nil || account.IsZero() || limit < 1 || limit > maxNonterminalMailboxOperations {
		return mail.OperationRecoveryHeadPage{}, mail.ErrConflict
	}
	var afterLogical []byte
	if after != nil {
		if err := after.Validate(); err != nil {
			return mail.OperationRecoveryHeadPage{}, err
		}
		afterLogical = after.LogicalMailbox.Bytes()
	}
	rows, err := r.pool.Query(ctx, `WITH mailbox_heads AS (
		SELECT DISTINCT ON (logical_mailbox) id,logical_mailbox
		FROM node_operations
		WHERE account_id=$1
		  AND logical_mailbox IS NOT NULL
		  AND (state IN ('pending','executing','reconciling') OR (state='delivery_uncertain' AND reconciled=false))
		ORDER BY logical_mailbox,
		  CASE WHEN state IN ('pending','executing','reconciling') THEN 0 ELSE 1 END,
		  created_at,id
	)
	SELECT id,logical_mailbox
	FROM mailbox_heads
	WHERE $2::bytea IS NULL OR logical_mailbox > $2
	ORDER BY logical_mailbox
	LIMIT $3`, account.String(), afterLogical, limit+1)
	if err != nil {
		return mail.OperationRecoveryHeadPage{}, normalizeNodeError(err)
	}
	defer rows.Close()
	type row struct {
		id      string
		logical identity.LogicalMailboxID
	}
	selected := make([]row, 0, limit+1)
	for rows.Next() {
		var rawLogical []byte
		var current row
		if err := rows.Scan(&current.id, &rawLogical); err != nil {
			return mail.OperationRecoveryHeadPage{}, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil {
			return mail.OperationRecoveryHeadPage{}, mail.ErrConflict
		}
		current.logical = logical
		selected = append(selected, current)
	}
	if err := rows.Err(); err != nil {
		return mail.OperationRecoveryHeadPage{}, normalizeNodeError(err)
	}
	page := mail.OperationRecoveryHeadPage{Exhausted: len(selected) <= limit}
	if len(selected) > limit {
		selected = selected[:limit]
	}
	page.Heads = make([]mail.OperationJournal, 0, len(selected))
	for _, selectedHead := range selected {
		entry, found, err := r.readDurableOperation(ctx, account, selectedHead.id)
		if err != nil {
			return mail.OperationRecoveryHeadPage{}, err
		}
		if !found || entry.LogicalMailbox != selectedHead.logical {
			return mail.OperationRecoveryHeadPage{}, mail.ErrConflict
		}
		page.Heads = append(page.Heads, entry)
	}
	if !page.Exhausted {
		next := mail.RecoveryHeadCursor{LogicalMailbox: page.Heads[len(page.Heads)-1].LogicalMailbox}
		page.Next = &next
	}
	if err := page.Validate(); err != nil {
		return mail.OperationRecoveryHeadPage{}, err
	}
	return page, nil
}

func (r *Repository) readDurableOperation(ctx context.Context, account identity.AccountID, id string) (mail.OperationJournal, bool, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return mail.OperationJournal{}, false, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	entry, found, err := r.durableOperationTx(ctx, tx, account, id, false)
	if err != nil {
		return mail.OperationJournal{}, false, normalizeNodeError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return mail.OperationJournal{}, false, normalizeNodeError(err)
	}
	return entry, found, nil
}

// RecoverDurableOperation performs only local, provably safe restart state
// repair. A pre-I/O executing row becomes safe pending; any provider-started
// row becomes reconciling. If current durable writer authority proves a
// pending/pre-provider receipt stale, it atomically releases that no-effect
// child (and any owned prepared draft) rather than requiring an impossible old
// authenticated retry. It never issues a provider command or treats absence
// from observation as permission to retry.
func (r *Repository) RecoverDurableOperation(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, now time.Time) (mail.OperationJournal, error) {
	if r == nil || r.pool == nil || account.IsZero() || id == "" || now.IsZero() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var result mail.OperationJournal
	err := r.transactObservingHeads(ctx, func(tx pgx.Tx, heads *unstartedHeadAttempt) error {
		// Match Claim/Mark lock order: establish immutable mailbox coordinates
		// without locking the child, lock the mailbox, then lock/re-read child.
		entry, found, err := r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest || entry.LogicalMailbox == (identity.LogicalMailboxID{}) {
			return mail.ErrConflict
		}
		var authorityEpoch uint64
		if err := tx.QueryRow(ctx, "SELECT authority_epoch FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2 FOR NO KEY UPDATE", account.String(), entry.LogicalMailbox.Bytes()).Scan(&authorityEpoch); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return mail.ErrNotFound
			}
			return err
		}
		entry, found, err = r.durableOperationTx(ctx, tx, account, id, true)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest {
			return mail.ErrConflict
		}
		providerGenerationErr := validateOperationProviderGenerationsTx(ctx, tx, account, entry)
		if providerGenerationErr != nil && !errors.Is(providerGenerationErr, mail.ErrStaleEpoch) {
			return providerGenerationErr
		}
		if (entry.AuthorityEpoch != authorityEpoch || errors.Is(providerGenerationErr, mail.ErrStaleEpoch)) && entry.ProviderStartedAt == nil && entry.State != mail.OperationReconciling && !entry.State.Terminal() {
			reason := unstartedConflictSemantic
			if errors.Is(providerGenerationErr, mail.ErrStaleEpoch) {
				reason = unstartedConflictProviderEpoch
			}
			result, err = r.finalizeUnstartedOperationConflictTx(ctx, tx, account, entry, "recovery", now.UTC(), true, reason)
			return err
		}
		// A never-started receipt that this process has observed as its
		// mailbox head for mail.UnstartedHeadWindow resolves to the no-effect
		// conflict. Only the queue head is observed: a receipt waiting behind
		// another could not run. Recovery never expires a reconciling receipt
		// here: the observer gets its chance first.
		headID, hasHead, err := mailboxQueueHeadIDTx(ctx, tx, account, entry.LogicalMailbox)
		if err != nil {
			return err
		}
		switch {
		case !hasHead:
			heads.forgetMailbox(account, entry.LogicalMailbox)
		case headID == entry.ID && entry.State != mail.OperationReconciling:
			if expired, didExpire, err := r.expireAbandonedHeadTx(ctx, tx, heads, account, entry, "recovery", now.UTC()); err != nil {
				return err
			} else if didExpire {
				result = expired
				return nil
			}
		case headID == entry.ID:
			heads.forgetMailbox(account, entry.LogicalMailbox)
		}
		if entry.State == mail.OperationExecuting && entry.LeaseExpiresAt != nil && now.Before(*entry.LeaseExpiresAt) && processOperationLeaseOwners.contains(entry.LeaseOwner) {
			// A live execution lease taken in this process means an executor
			// may be between its claim and provider start, or inside the
			// provider call. Repairing the row would fail that executor's
			// completion (a send the provider accepted would end
			// delivery_uncertain), so it stays a barrier until the executor
			// finishes or its lease expires. A lease taken by another process
			// is treated as dead: recovery runs under the runtime's ownership
			// lease (the advisory lock in single mode, the tenant's runtime
			// lease in multi mode) that process no longer holds. With the
			// advisory lock that process stops once its lock check reports the
			// loss, which can lag the loss by up to one check interval plus the
			// check timeout; a tenant lease reports Lost before it expires, but
			// the runtime's stop after Lost can outlast the expiry (see
			// processOperationLeaseOwners).
			result = entry
			return nil
		}
		switch entry.State {
		case mail.OperationExecuting:
			if entry.ProviderStartedAt == nil {
				tag, err := tx.Exec(ctx, "UPDATE node_operations SET state='pending',available_at=$4,lease_owner=NULL,lease_expires_at=NULL,reconciliation_started_at=NULL,retry_disposition='safe' WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='executing' AND provider_started_at IS NULL", account.String(), id, digest[:], now.UTC())
				if err != nil {
					return err
				}
				if tag.RowsAffected() != 1 {
					return mail.ErrConflict
				}
				// The repaired row rejoins the queue behind any receipt admitted
				// before now, so it may no longer be the head.
				heads.forgetOperation(account, entry.LogicalMailbox, id)
			} else if err := transitionOperationToReconciliation(ctx, tx, account, id, digest, now.UTC()); err != nil {
				return err
			}
		case mail.OperationPending, mail.OperationReconciling, mail.OperationDeliveryUncertain:
			// Already durable. The observer decides whether it can resolve truth.
		default:
			return mail.ErrConflict
		}
		stored, found, err := r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return mail.ErrConflict
		}
		result = stored
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return result, nil
}

// ListDurableDraftRecoveryHeadPage applies the same keyset/exhaustion
// contract to provider-backed draft lifecycle state. It deliberately returns
// one oldest head per logical mailbox so one busy Drafts lane cannot hide the
// rest of an account behind an account-wide LIMIT.
func (r *Repository) ListDurableDraftRecoveryHeadPage(ctx context.Context, account identity.AccountID, after *mail.RecoveryHeadCursor, limit int) (mail.DraftRecoveryHeadPage, error) {
	if r == nil || r.pool == nil || account.IsZero() || limit < 1 || limit > maxNonterminalMailboxOperations {
		return mail.DraftRecoveryHeadPage{}, mail.ErrConflict
	}
	var afterLogical []byte
	if after != nil {
		if err := after.Validate(); err != nil {
			return mail.DraftRecoveryHeadPage{}, err
		}
		afterLogical = after.LogicalMailbox.Bytes()
	}
	var malformed int
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_drafts WHERE account_id=$1 AND logical_mailbox IS NULL AND provider_sync_state IN ('append_pending','delete_pending','reconciling') AND NOT EXISTS (SELECT 1 FROM node_operations WHERE node_operations.account_id=node_drafts.account_id AND node_operations.draft_id=node_drafts.id AND (node_operations.state IN ('pending','executing','reconciling') OR (node_operations.state='delivery_uncertain' AND node_operations.reconciled=false)))", account.String()).Scan(&malformed); err != nil {
		return mail.DraftRecoveryHeadPage{}, normalizeNodeError(err)
	}
	if malformed != 0 {
		return mail.DraftRecoveryHeadPage{}, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `WITH mailbox_heads AS (
		SELECT DISTINCT ON (logical_mailbox) id,logical_mailbox
		FROM node_drafts
		WHERE account_id=$1
		  AND logical_mailbox IS NOT NULL
		  AND provider_sync_state IN ('append_pending','delete_pending','reconciling')
		  AND NOT EXISTS (
			SELECT 1 FROM node_operations
			WHERE node_operations.account_id=node_drafts.account_id
			  AND node_operations.draft_id=node_drafts.id
			  AND (node_operations.state IN ('pending','executing','reconciling') OR (node_operations.state='delivery_uncertain' AND node_operations.reconciled=false))
		  )
		ORDER BY logical_mailbox,updated_at,id
	)
	SELECT id,logical_mailbox
	FROM mailbox_heads
	WHERE $2::bytea IS NULL OR logical_mailbox > $2
	ORDER BY logical_mailbox
	LIMIT $3`, account.String(), afterLogical, limit+1)
	if err != nil {
		return mail.DraftRecoveryHeadPage{}, normalizeNodeError(err)
	}
	defer rows.Close()
	type row struct {
		id      mail.DraftID
		logical identity.LogicalMailboxID
	}
	selected := make([]row, 0, limit+1)
	for rows.Next() {
		var rawLogical []byte
		var current row
		if err := rows.Scan(&current.id, &rawLogical); err != nil {
			return mail.DraftRecoveryHeadPage{}, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil {
			return mail.DraftRecoveryHeadPage{}, mail.ErrConflict
		}
		current.logical = logical
		selected = append(selected, current)
	}
	if err := rows.Err(); err != nil {
		return mail.DraftRecoveryHeadPage{}, normalizeNodeError(err)
	}
	page := mail.DraftRecoveryHeadPage{Exhausted: len(selected) <= limit}
	if len(selected) > limit {
		selected = selected[:limit]
	}
	page.Heads = make([]mail.Draft, 0, len(selected))
	for _, selectedHead := range selected {
		draft, err := r.ReadDraft(ctx, account, selectedHead.id)
		if err != nil {
			return mail.DraftRecoveryHeadPage{}, err
		}
		if draft.LogicalMailbox != selectedHead.logical {
			return mail.DraftRecoveryHeadPage{}, mail.ErrConflict
		}
		page.Heads = append(page.Heads, draft)
	}
	if !page.Exhausted {
		next := mail.RecoveryHeadCursor{LogicalMailbox: page.Heads[len(page.Heads)-1].LogicalMailbox}
		page.Next = &next
	}
	if err := page.Validate(); err != nil {
		return mail.DraftRecoveryHeadPage{}, err
	}
	return page, nil
}

// ReadDurableDraftRecoveryHead admits one exact generic draft lifecycle only
// when it is the FIFO head for its logical mailbox and no active signed child
// still owns that draft. It is intentionally narrower than the startup page
// scan so mutation cleanup cannot repair unrelated operation heads.
func (r *Repository) ReadDurableDraftRecoveryHead(ctx context.Context, account identity.AccountID, id mail.DraftID) (mail.Draft, bool, error) {
	if r == nil || r.pool == nil || account.IsZero() || id.Validate() != nil {
		return mail.Draft{}, false, mail.ErrConflict
	}
	var result mail.Draft
	var ready bool
	err := r.transact(ctx, func(tx pgx.Tx) error {
		draft, err := r.readDraftTx(ctx, tx, account, id, true)
		if err != nil {
			return err
		}
		result = draft
		if draft.LogicalMailbox == (identity.LogicalMailboxID{}) || (draft.SyncState != mail.DraftAppendPending && draft.SyncState != mail.DraftDeletePending && draft.SyncState != mail.DraftReconciling) {
			return nil
		}
		var activeChild bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_operations WHERE account_id=$1 AND draft_id=$2 AND (state IN ('pending','executing','reconciling') OR (state='delivery_uncertain' AND reconciled=false)))", account.String(), string(id)).Scan(&activeChild); err != nil {
			return err
		}
		if activeChild {
			return nil
		}
		var earlier bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM node_drafts AS candidate
			WHERE candidate.account_id=$1
			  AND candidate.logical_mailbox=$2
			  AND candidate.provider_sync_state IN ('append_pending','delete_pending','reconciling')
			  AND NOT EXISTS (
				SELECT 1 FROM node_operations
				WHERE node_operations.account_id=candidate.account_id
				  AND node_operations.draft_id=candidate.id
				  AND (node_operations.state IN ('pending','executing','reconciling') OR (node_operations.state='delivery_uncertain' AND node_operations.reconciled=false))
			  )
			  AND (candidate.updated_at,candidate.id) < ($3,$4)
		)`, account.String(), draft.LogicalMailbox.Bytes(), draft.UpdatedAt, string(draft.ID)).Scan(&earlier); err != nil {
			return err
		}
		ready = !earlier
		return nil
	})
	if err != nil {
		return mail.Draft{}, false, err
	}
	return result, ready, nil
}

// FindAuthoritativeProviderMessage looks up one exact RFC Message-ID only in
// an active, caller-selected Gmail view. Callers synchronize that view first;
// this query intentionally cannot treat a message observed in Inbox as proof
// of a required Sent or Drafts copy.
func (r *Repository) FindAuthoritativeProviderMessage(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, mailbox mail.ProviderMailbox, rfcMessageID string) (mail.DraftProviderReference, bool, error) {
	if r == nil || r.pool == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || mailbox.Validate() != nil || rfcMessageID == "" || len(rfcMessageID) > 998 {
		return mail.DraftProviderReference{}, false, mail.ErrConflict
	}
	var rawID string
	err := r.pool.QueryRow(ctx, "SELECT membership.raw_id FROM node_memberships AS membership JOIN node_provider_mailboxes AS active ON active.account_id=membership.account_id AND active.logical_mailbox=membership.logical_mailbox AND active.provider_mailbox_id=membership.provider_mailbox_id AND active.epoch=membership.epoch AND active.active JOIN node_messages AS message ON message.account_id=membership.account_id AND message.id=membership.message_id WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.provider_mailbox_id=$3 AND membership.epoch=$4 AND message.rfc_message_id=$5 ORDER BY membership.raw_id LIMIT 1", account.String(), logical.Bytes(), mailbox.ID, mailbox.Epoch, rfcMessageID).Scan(&rawID)
	if errors.Is(err, pgx.ErrNoRows) {
		return mail.DraftProviderReference{}, false, nil
	}
	if err != nil {
		return mail.DraftProviderReference{}, false, normalizeNodeError(err)
	}
	return mail.DraftProviderReference{Mailbox: mailbox, RawID: rawID}, true, nil
}

// HasAuthoritativeProviderMembership checks exact active-provider membership
// after its view has been synchronized. It is useful for a draft tombstone:
// absence proves only that an explicitly targeted provider draft disappeared,
// never that an SMTP submission was not accepted elsewhere.
func (r *Repository) HasAuthoritativeProviderMembership(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, reference mail.DraftProviderReference) (bool, error) {
	if r == nil || r.pool == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || reference.Mailbox.Validate() != nil || reference.RawID == "" || len(reference.RawID) > 512 {
		return false, mail.ErrConflict
	}
	var exists bool
	err := r.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_memberships AS membership JOIN node_provider_mailboxes AS active ON active.account_id=membership.account_id AND active.logical_mailbox=membership.logical_mailbox AND active.provider_mailbox_id=membership.provider_mailbox_id AND active.epoch=membership.epoch AND active.active WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.provider_mailbox_id=$3 AND membership.epoch=$4 AND membership.raw_id=$5)", account.String(), logical.Bytes(), reference.Mailbox.ID, reference.Mailbox.Epoch, reference.RawID).Scan(&exists)
	if err != nil {
		return false, normalizeNodeError(err)
	}
	return exists, nil
}

// ActiveProviderMailboxIDsWithRole lists the active provider mailboxes the
// stored catalog assigns one special-use role for a logical mailbox. A
// generic account's roles come from its import or setup, not from the
// server's special-use flags, which servers such as Purelymail do not send.
func (r *Repository) ActiveProviderMailboxIDsWithRole(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, role provider.SpecialUse) ([]string, error) {
	if r == nil || r.pool == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || !clientMutationSpecialUse(role) {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT active.provider_mailbox_id
		FROM node_provider_mailbox_roles AS role
		JOIN node_provider_mailboxes AS active
			ON active.account_id=role.account_id
			AND active.logical_mailbox=role.logical_mailbox
			AND active.provider_mailbox_id=role.provider_mailbox_id
			AND active.epoch=role.provider_epoch
			AND active.active
		WHERE role.account_id=$1 AND role.logical_mailbox=$2 AND role.special_use=$3
		ORDER BY active.provider_mailbox_id
		LIMIT 16`, account.String(), logical.Bytes(), string(role))
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, normalizeNodeError(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return ids, nil
}

func updateOperationClaim(ctx context.Context, tx pgx.Tx, account identity.AccountID, id string, digest [sha256.Size]byte, owner string, expiresAt time.Time, reclaim bool) error {
	query := "UPDATE node_operations SET state='executing',attempt=attempt+1,lease_owner=$4,lease_expires_at=$5,reconciliation_started_at=NULL,retry_disposition=NULL WHERE account_id=$1 AND id=$2 AND digest=$3"
	if reclaim {
		query += " AND state='executing' AND provider_started_at IS NULL"
	} else {
		query += " AND state='pending'"
	}
	tag, err := tx.Exec(ctx, query, account.String(), id, digest[:], owner, expiresAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return mail.ErrConflict
	}
	return nil
}

// RequeueUnapplied is the only reconciling-to-pending transition (NS-2). A move or a delete
// whose answer was lost may have reached the provider, so it waits in reconciling; when
// the caller has read, from the projection at an authoritative checkpoint, that the
// message is still in its source (and, for a move, not in the destination), the change
// did not happen and repeating it cannot duplicate anything. The row goes back to pending
// with its ambiguity boundary cleared, and the next claim sets a fresh one. It is
// ErrConflict for any other row: another kind, another state, a digest that differs.
func (r *Repository) RequeueUnapplied(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, now time.Time) (mail.OperationJournal, error) {
	if account.IsZero() || id == "" || now.IsZero() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var result mail.OperationJournal
	err := r.transact(ctx, func(tx pgx.Tx) error {
		entry, found, err := r.durableOperationTx(ctx, tx, account, id, true)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest || entry.State != mail.OperationReconciling || (entry.Kind != vocabulary.OperationMove && entry.Kind != vocabulary.OperationDelete) || entry.ProviderStartedAt == nil {
			return mail.ErrConflict
		}
		tag, err := tx.Exec(ctx, "UPDATE node_operations SET state='pending',available_at=$4,lease_owner=NULL,lease_expires_at=NULL,provider_started_at=NULL,reconciliation_started_at=NULL,retry_disposition='safe' WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='reconciling' AND operation_kind IN ('move','delete')", account.String(), id, digest[:], now.UTC())
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrConflict
		}
		result, found, err = r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return mail.ErrConflict
		}
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return result, nil
}

// RetryDurableOperation is the only executing-to-pending transition. The
// provider has already classified the exact semantic command RetrySafe, so it
// is safe to clear the prior attempt's ambiguity boundary and retain only the
// bounded deadline. The next claim must establish a fresh boundary before a
// second provider call. A generic transport failure never calls this method.
func (r *Repository) RetryDurableOperation(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, owner string, now, availableAt time.Time) (mail.OperationJournal, error) {
	if account.IsZero() || id == "" || owner == "" || now.IsZero() || !availableAt.After(now) || availableAt.Sub(now) > maximumOperationRetryBackoff {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var result mail.OperationJournal
	err := r.transact(ctx, func(tx pgx.Tx) error {
		entry, found, err := r.durableOperationTx(ctx, tx, account, id, true)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest || entry.State != mail.OperationExecuting || entry.ProviderStartedAt == nil || entry.LeaseOwner != owner {
			return mail.ErrConflict
		}
		tag, err := tx.Exec(ctx, "UPDATE node_operations SET state='pending',available_at=$5,lease_owner=NULL,lease_expires_at=NULL,provider_started_at=NULL,reconciliation_started_at=NULL,retry_disposition='safe' WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='executing' AND lease_owner=$4 AND provider_started_at IS NOT NULL", account.String(), id, digest[:], owner, availableAt.UTC())
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrConflict
		}
		result, found, err = r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return mail.ErrConflict
		}
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return result, nil
}

// MarkOperationProviderStarted is the committed ambiguity boundary. A
// crash before it leaves a reclaimable pre-side-effect executing row; a crash
// after it is never reissued by a mailbox-head claim and enters reconciliation.
func (r *Repository) MarkOperationProviderStarted(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, owner string, now time.Time) (mail.OperationJournal, error) {
	if account.IsZero() || id == "" || owner == "" || now.IsZero() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var result mail.OperationJournal
	err := r.transactObservingHeads(ctx, func(tx pgx.Tx, heads *unstartedHeadAttempt) error {
		// Claim takes the mailbox lock before its head row. Read only enough of
		// this immutable receipt to identify that same mailbox, then retain the
		// ordering (mailbox -> child) here to avoid a claim/mark deadlock.
		entry, found, err := r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest || entry.LogicalMailbox == (identity.LogicalMailboxID{}) {
			return mail.ErrConflict
		}
		var authorityEpoch uint64
		if err := tx.QueryRow(ctx, "SELECT authority_epoch FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2 FOR NO KEY UPDATE", account.String(), entry.LogicalMailbox.Bytes()).Scan(&authorityEpoch); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return mail.ErrNotFound
			}
			return err
		}
		entry, found, err = r.durableOperationTx(ctx, tx, account, id, true)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest || entry.State != mail.OperationExecuting || entry.ProviderStartedAt != nil || entry.LeaseOwner != owner || entry.LeaseExpiresAt == nil || !now.Before(*entry.LeaseExpiresAt) {
			return mail.ErrConflict
		}
		providerGenerationErr := validateOperationProviderGenerationsTx(ctx, tx, account, entry)
		if providerGenerationErr != nil && !errors.Is(providerGenerationErr, mail.ErrStaleEpoch) {
			return providerGenerationErr
		}
		if entry.AuthorityEpoch != authorityEpoch || errors.Is(providerGenerationErr, mail.ErrStaleEpoch) {
			reason := unstartedConflictSemantic
			if errors.Is(providerGenerationErr, mail.ErrStaleEpoch) {
				reason = unstartedConflictProviderEpoch
			}
			result, err = r.finalizeUnstartedOperationConflictTx(ctx, tx, account, entry, owner, now.UTC(), true, reason)
			return err
		}
		// The same statement extends the lease to cover the provider call from
		// its start (mail.ProviderCallLeaseFor): the claim-time lease was partly
		// spent waiting for the command lane. A draft child's call carries the
		// draft's bytes (its save's APPEND, its send's submission), so its lease
		// grows with them; the prepared draft row holds exactly those bytes.
		messageBytes := 0
		if !entry.DraftChild.Empty() {
			if err := tx.QueryRow(ctx, "SELECT COALESCE("+draftContentBytesSQL+",0) FROM node_drafts WHERE account_id=$1 AND id=$2", account.String(), string(entry.DraftChild.DraftID)).Scan(&messageBytes); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		lease := mail.ProviderCallLeaseFor(entry.Kind, messageBytes)
		tag, err := tx.Exec(ctx, "UPDATE node_operations SET provider_started_at=$5,lease_expires_at=$6 WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='executing' AND lease_owner=$4 AND provider_started_at IS NULL", account.String(), id, digest[:], owner, now, now.Add(lease))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrConflict
		}
		heads.forgetOperation(account, entry.LogicalMailbox, id)
		result, found, err = r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return mail.ErrConflict
		}
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return result, nil
}

type unstartedConflictReason uint8

const (
	unstartedConflictSemantic unstartedConflictReason = iota
	// unstartedConflictProviderEpoch is constructed only after the repository
	// locks and rejects the active durable provider generation retained by the
	// child. It is never derived from client or provider response text.
	unstartedConflictProviderEpoch
)

func unstartedConflictOutcome(reason unstartedConflictReason) provider.OperationOutcome {
	code := provider.CodePreconditionFailed
	if reason == unstartedConflictProviderEpoch {
		code = provider.CodeProviderEpochChanged
	}
	return provider.OperationOutcome{State: provider.OutcomeConflicted, Code: code, SentCopy: provider.SentCopyNotApplicable}
}

// finalizeUnstartedOperationConflictTx atomically terminalizes a receipt whose
// exact authenticated semantics are now deterministically impossible before
// provider start. Callers already hold logical-mailbox then child locks. It
// deliberately refuses provider-started/reconciling rows. Ordinary semantic
// rejection also preserves another process's live pre-provider lease; only a
// current writer-epoch fence or restart recovery may break that lease because
// MarkProviderStarted rechecks the same mailbox lock before provider I/O.
func (r *Repository) finalizeUnstartedOperationConflictTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, entry mail.OperationJournal, owner string, now time.Time, mayBreakForeignLease bool, reason unstartedConflictReason) (mail.OperationJournal, error) {
	if entry.ProviderStartedAt != nil || entry.State == mail.OperationReconciling || entry.State.Terminal() || owner == "" || now.IsZero() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	if entry.State == mail.OperationPending {
		expires := now.Add(2 * time.Minute)
		tag, err := tx.Exec(ctx, "UPDATE node_operations SET state='executing',attempt=attempt+1,lease_owner=$4,lease_expires_at=$5 WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='pending' AND provider_started_at IS NULL", account.String(), entry.ID, entry.Digest[:], owner, expires)
		if err != nil {
			return mail.OperationJournal{}, err
		}
		if tag.RowsAffected() != 1 {
			return mail.OperationJournal{}, mail.ErrConflict
		}
		stored, found, err := r.durableOperationTx(ctx, tx, account, entry.ID, false)
		if err != nil {
			return mail.OperationJournal{}, err
		}
		if !found {
			return mail.OperationJournal{}, mail.ErrConflict
		}
		entry = stored
	}
	if entry.State != mail.OperationExecuting || entry.ProviderStartedAt != nil {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	if !mayBreakForeignLease && entry.LeaseOwner != "" && entry.LeaseOwner != owner && entry.LeaseExpiresAt != nil && now.Before(*entry.LeaseExpiresAt) {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	if !entry.DraftChild.Empty() {
		current, err := r.readDraftTx(ctx, tx, account, entry.DraftChild.DraftID, true)
		unprepared := false
		switch {
		case errors.Is(err, mail.ErrNotFound) && entry.DraftChild.Action == mail.DraftMutationSave && entry.DraftChild.ExpectedRevision == 0:
			// A new-draft save journaled before its prepare created the draft.
			unprepared = true
		case err != nil:
			return mail.OperationJournal{}, err
		case current.LogicalMailbox != entry.LogicalMailbox:
			return mail.OperationJournal{}, mail.ErrConflict
		case current.Revision == entry.DraftChild.ExpectedRevision:
			// Journaled before its prepare CAS: the draft was never touched.
			unprepared = true
		}
		if !unprepared {
			next, changed, err := finalizeDraftChildTransition(current, entry.DraftChild, unstartedConflictOutcome(reason), now)
			if err != nil {
				return mail.OperationJournal{}, err
			}
			if changed {
				if err := r.updateDraftTx(ctx, tx, account, next, current); err != nil {
					return mail.OperationJournal{}, err
				}
			}
		}
	}
	outcome := unstartedConflictOutcome(reason)
	result, err := provider.EncodeOperationOutcomeV1(outcome)
	if err != nil {
		return mail.OperationJournal{}, err
	}
	tag, err := tx.Exec(ctx, "UPDATE node_operations SET state='conflicted',result=$4,reconciled=false,lease_owner=NULL,lease_expires_at=NULL,provider_reference=NULL,sent_copy_state='not_applicable' WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='executing' AND provider_started_at IS NULL", account.String(), entry.ID, entry.Digest[:], result)
	if err != nil {
		return mail.OperationJournal{}, err
	}
	if tag.RowsAffected() != 1 {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	stored, found, err := r.durableOperationTx(ctx, tx, account, entry.ID, false)
	if err != nil {
		return mail.OperationJournal{}, err
	}
	if !found {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	return stored, nil
}

// RejectUnstartedOperation records the deterministic no-effect conflict path
// after an exact authenticated child was already journaled but lazy semantic
// resolution can no longer recreate that same provider command. It cannot
// touch provider-started, reconciling, or another owner's live lease; those
// rows retain their recovery barrier. Draft state is finalized in the same
// mailbox->child transaction before its child becomes terminal.
func (r *Repository) RejectUnstartedOperation(ctx context.Context, account identity.AccountID, expected mail.OperationJournal, owner string, now time.Time) (mail.OperationJournal, error) {
	if r == nil || r.pool == nil || account.IsZero() || expected.ValidateForJournalRecord() != nil || owner == "" || len(owner) > 64 || now.IsZero() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var result mail.OperationJournal
	err := r.transact(ctx, func(tx pgx.Tx) error {
		var authorityEpoch uint64
		if err := tx.QueryRow(ctx, "SELECT authority_epoch FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2 FOR NO KEY UPDATE", account.String(), expected.LogicalMailbox.Bytes()).Scan(&authorityEpoch); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return mail.ErrNotFound
			}
			return err
		}
		_ = authorityEpoch // the row lock, not this epoch, is this seam's fence.
		entry, found, err := r.durableOperationTx(ctx, tx, account, expected.ID, true)
		if err != nil {
			return err
		}
		if !found || !sameDurableOperation(entry, expected) {
			return mail.ErrConflict
		}
		providerGenerationErr := validateOperationProviderGenerationsTx(ctx, tx, account, entry)
		if providerGenerationErr != nil && !errors.Is(providerGenerationErr, mail.ErrStaleEpoch) {
			return providerGenerationErr
		}
		reason := unstartedConflictSemantic
		mayBreakForeignLease := false
		if errors.Is(providerGenerationErr, mail.ErrStaleEpoch) {
			reason = unstartedConflictProviderEpoch
			mayBreakForeignLease = true
		}
		result, err = r.finalizeUnstartedOperationConflictTx(ctx, tx, account, entry, owner, now.UTC(), mayBreakForeignLease, reason)
		return err
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return result, nil
}

// BeginOperationReconciliation makes provider ambiguity explicit and clears its
// execution lease. This method itself never invokes a provider command.
func (r *Repository) BeginOperationReconciliation(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, owner string, now time.Time) (mail.OperationJournal, error) {
	if account.IsZero() || id == "" || owner == "" || now.IsZero() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var result mail.OperationJournal
	err := r.transact(ctx, func(tx pgx.Tx) error {
		entry, found, err := r.durableOperationTx(ctx, tx, account, id, true)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest {
			return mail.ErrConflict
		}
		if entry.State == mail.OperationReconciling || entry.State.Terminal() {
			result = entry
			return nil
		}
		if entry.State != mail.OperationExecuting || entry.ProviderStartedAt == nil || entry.LeaseOwner != owner {
			return mail.ErrConflict
		}
		if err := transitionOperationToReconciliation(ctx, tx, account, id, digest, now); err != nil {
			return err
		}
		result, found, err = r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return mail.ErrConflict
		}
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return result, nil
}

// ExpireUnresolvedOperation resolves one reconciling receipt whose
// mail.OperationReconciliationWindow has elapsed without authoritative
// observation. It returns the current row: terminal when it expired (or was
// already terminal), unchanged otherwise. It never resolves a never-started
// receipt: only the claim loop and restart recovery do that, for the queue
// head, once this process has observed it there for mail.UnstartedHeadWindow.
// It never issues a provider command. Lock order matches Claim/Recover:
// logical mailbox, then child, then draft.
func (r *Repository) ExpireUnresolvedOperation(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, now time.Time) (mail.OperationJournal, error) {
	if r == nil || r.pool == nil || account.IsZero() || id == "" || now.IsZero() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var result mail.OperationJournal
	err := r.transact(ctx, func(tx pgx.Tx) error {
		entry, found, err := r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest || entry.LogicalMailbox == (identity.LogicalMailboxID{}) {
			return mail.ErrConflict
		}
		if err := tx.QueryRow(ctx, "SELECT 1 FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2 FOR NO KEY UPDATE", account.String(), entry.LogicalMailbox.Bytes()).Scan(new(int)); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return mail.ErrNotFound
			}
			return err
		}
		entry, found, err = r.durableOperationTx(ctx, tx, account, id, true)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest {
			return mail.ErrConflict
		}
		result, _, err = r.expireReconciliationTx(ctx, tx, account, entry, now.UTC())
		return err
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return result, nil
}

// expireReconciliationTx terminalizes a locked reconciling receipt whose
// window has elapsed, with provider.UnobservedReconciliationOutcome: a
// submission becomes unreconciled delivery_uncertain (a later Sent observation
// may still resolve it), every other kind the no-effect conflict. A signed
// draft child moves its draft in the same transaction, exactly as an observed
// outcome would. Any other row is returned unchanged with expired=false. The
// caller holds the logical mailbox and child row locks.
func (r *Repository) expireReconciliationTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, entry mail.OperationJournal, now time.Time) (mail.OperationJournal, bool, error) {
	if !entry.ReconciliationExpired(now) {
		return entry, false, nil
	}
	outcome := provider.UnobservedReconciliationOutcome(entry.Kind)
	if err := outcome.ValidateForOperation(entry.Kind); err != nil {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	state, err := durableOutcomeState(outcome.State)
	if err != nil {
		return mail.OperationJournal{}, false, err
	}
	result, err := provider.EncodeOperationOutcomeV1(outcome)
	if err != nil {
		return mail.OperationJournal{}, false, err
	}
	if !entry.DraftChild.Empty() {
		current, err := r.readDraftTx(ctx, tx, account, entry.DraftChild.DraftID, true)
		if err != nil {
			return mail.OperationJournal{}, false, err
		}
		if current.LogicalMailbox != entry.LogicalMailbox {
			return mail.OperationJournal{}, false, mail.ErrConflict
		}
		next, changed, err := finalizeDraftChildTransition(current, entry.DraftChild, outcome, now)
		if err != nil {
			return mail.OperationJournal{}, false, err
		}
		if changed {
			if err := r.updateDraftTx(ctx, tx, account, next, current); err != nil {
				return mail.OperationJournal{}, false, err
			}
		}
	}
	tag, err := tx.Exec(ctx, "UPDATE node_operations SET state=$4,result=$5,reconciled=false,lease_owner=NULL,lease_expires_at=NULL,provider_reference=NULL,sent_copy_state=$6 WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='reconciling' AND provider_started_at IS NOT NULL", account.String(), entry.ID, entry.Digest[:], string(state), result, string(outcome.SentCopy))
	if err != nil {
		return mail.OperationJournal{}, false, err
	}
	if tag.RowsAffected() != 1 {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	stored, found, err := r.durableOperationTx(ctx, tx, account, entry.ID, false)
	if err != nil {
		return mail.OperationJournal{}, false, err
	}
	if !found {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	return stored, true, nil
}

func transitionOperationToReconciliation(ctx context.Context, tx pgx.Tx, account identity.AccountID, id string, digest [sha256.Size]byte, now time.Time) error {
	tag, err := tx.Exec(ctx, "UPDATE node_operations SET state='reconciling',lease_owner=NULL,lease_expires_at=NULL,reconciliation_started_at=COALESCE(reconciliation_started_at,$4),retry_disposition='reconcile_first' WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='executing' AND provider_started_at IS NOT NULL", account.String(), id, digest[:], now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return mail.ErrConflict
	}
	return nil
}

// CompleteDurableOperation records the exact Task 4 semantic outcome after
// provider I/O. Terminal rows are immutable except the accepted explicit
// delivery-uncertain reconciliation path, which is not performed here.
func (r *Repository) CompleteDurableOperation(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, owner string, state mail.OperationState, result []byte, providerReference string, sentCopyState vocabulary.SentCopyState) (mail.OperationJournal, error) {
	if account.IsZero() || id == "" || owner == "" || !state.Terminal() || len(result) > 1<<20 || len(providerReference) > 256 || !sentCopyState.Valid() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var operation mail.OperationJournal
	err := r.transact(ctx, func(tx pgx.Tx) error {
		entry, found, err := r.durableOperationTx(ctx, tx, account, id, true)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest {
			return mail.ErrConflict
		}
		// A signed draft child owns the coupled draft/result transition. Generic
		// operation reconciliation must never terminalize it independently.
		if !entry.DraftChild.Empty() {
			return mail.ErrConflict
		}
		if entry.State.Terminal() {
			if entry.State == state && bytes.Equal(entry.Result, result) && entry.ProviderReference == providerReference && entry.SentCopyState == sentCopyState {
				operation = entry
				return nil
			}
			return mail.ErrConflict
		}
		if entry.State != mail.OperationExecuting || entry.ProviderStartedAt == nil || entry.LeaseOwner != owner {
			return mail.ErrConflict
		}
		tag, err := tx.Exec(ctx, "UPDATE node_operations SET state=$5,result=$6,reconciled=false,lease_owner=NULL,lease_expires_at=NULL,provider_reference=$7,sent_copy_state=$8 WHERE account_id=$1 AND id=$2 AND digest=$3 AND lease_owner=$4 AND state='executing'", account.String(), id, digest[:], owner, string(state), result, providerReference, string(sentCopyState))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrConflict
		}
		operation, found, err = r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return mail.ErrConflict
		}
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return operation, nil
}

// RejectPreparedDraftChild terminalizes a child whose deterministic draft
// preparation failed after the receipt was recorded but before any provider
// start. The transition deliberately passes through executing inside one
// transaction because the historical continuous-sync guard permits terminal
// outcomes only from that state. No provider-start marker is written.
func (r *Repository) RejectPreparedDraftChild(ctx context.Context, account identity.AccountID, expected mail.OperationJournal, owner string, result []byte, now time.Time) (mail.OperationJournal, error) {
	if account.IsZero() || expected.ValidateForJournalRecord() != nil || expected.DraftChild.Empty() || owner == "" || len(owner) > 64 || len(result) > 1<<20 || now.IsZero() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var operation mail.OperationJournal
	err := r.transact(ctx, func(tx pgx.Tx) error {
		entry, found, err := r.durableOperationTx(ctx, tx, account, expected.ID, true)
		if err != nil {
			return err
		}
		if !found || !sameDurableOperation(entry, expected) {
			return mail.ErrConflict
		}
		if entry.State.Terminal() {
			if entry.State == mail.OperationConflicted && bytes.Equal(entry.Result, result) {
				operation = entry
				return nil
			}
			return mail.ErrConflict
		}
		if entry.State != mail.OperationPending {
			return mail.ErrConflict
		}
		expires := now.UTC().Add(2 * time.Minute)
		tag, err := tx.Exec(ctx, "UPDATE node_operations SET state='executing',attempt=attempt+1,lease_owner=$4,lease_expires_at=$5 WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='pending'", account.String(), expected.ID, expected.Digest[:], owner, expires)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrConflict
		}
		tag, err = tx.Exec(ctx, "UPDATE node_operations SET state='conflicted',result=$5,reconciled=false,lease_owner=NULL,lease_expires_at=NULL,provider_reference=NULL,sent_copy_state='not_applicable' WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='executing' AND lease_owner=$4 AND provider_started_at IS NULL", account.String(), expected.ID, expected.Digest[:], owner, result)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrConflict
		}
		operation, found, err = r.durableOperationTx(ctx, tx, account, expected.ID, false)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return mail.ErrConflict
		}
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return operation, nil
}

// FinalizeDraftChild is the sole coupled completion boundary for a signed
// draft child. It validates the full immutable child identity, makes (or
// recognizes) the exact durable draft transition, and terminalizes the child
// in one transaction. A generic draft lifecycle can therefore see a pending
// cleanup only after the child is terminal, never in the child ambiguity gap.
// An empty owner is the read-only recovery path for an already reconciling
// provider-started child; a non-empty owner is the direct provider result.
func (r *Repository) FinalizeDraftChild(ctx context.Context, account identity.AccountID, expected mail.OperationJournal, owner string, outcome provider.OperationOutcome, result []byte, now time.Time) (mail.OperationJournal, error) {
	// Provider-generation conflict evidence is created only by the repository's
	// locked active-generation admission check below. A caller/provider outcome
	// may not claim it through this general completion seam.
	if account.IsZero() || expected.ValidateForJournalRecord() != nil || expected.DraftChild.Empty() || len(result) > 1<<20 || now.IsZero() || outcome.Code == provider.CodeProviderEpochChanged || outcome.ValidateForOperation(expected.Kind) != nil {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	state, err := durableOutcomeState(outcome.State)
	if err != nil {
		return mail.OperationJournal{}, err
	}
	var operation mail.OperationJournal
	err = r.transact(ctx, func(tx pgx.Tx) error {
		entry, found, err := r.durableOperationTx(ctx, tx, account, expected.ID, true)
		if err != nil {
			return err
		}
		if !found || !sameDurableOperation(entry, expected) {
			return mail.ErrConflict
		}
		resolvingSendUncertainty := entry.State == mail.OperationDeliveryUncertain && !entry.Reconciled && entry.DraftChild.Action == mail.DraftMutationSend && owner == "" && outcome.State != provider.OutcomeDeliveryUncertain
		if entry.State.Terminal() {
			if entry.State == state && bytes.Equal(entry.Result, result) && entry.ProviderReference == outcome.ProviderReference && entry.SentCopyState == outcome.SentCopy {
				operation = entry
				return nil
			}
			if !resolvingSendUncertainty {
				return mail.ErrConflict
			}
		}
		if owner == "" && !resolvingSendUncertainty {
			if entry.State != mail.OperationReconciling || entry.ProviderStartedAt == nil {
				return mail.ErrConflict
			}
		} else if owner != "" && (entry.State != mail.OperationExecuting || entry.ProviderStartedAt == nil || entry.LeaseOwner != owner) {
			return mail.ErrConflict
		}
		current, err := r.readDraftTx(ctx, tx, account, expected.DraftChild.DraftID, true)
		if err != nil {
			return err
		}
		if current.LogicalMailbox != expected.LogicalMailbox {
			return mail.ErrConflict
		}
		next, changed, err := finalizeDraftChildTransition(current, expected.DraftChild, outcome, now.UTC())
		if err != nil {
			return err
		}
		if changed {
			if err := r.updateDraftTx(ctx, tx, account, next, current); err != nil {
				return err
			}
		}
		if owner == "" {
			reconciled := state != mail.OperationDeliveryUncertain
			tag, err := tx.Exec(ctx, "UPDATE node_operations SET state=$4,result=$5,reconciled=$6,lease_owner=NULL,lease_expires_at=NULL,provider_reference=$7,sent_copy_state=$8 WHERE account_id=$1 AND id=$2 AND digest=$3 AND ((state='reconciling' AND provider_started_at IS NOT NULL) OR (state='delivery_uncertain' AND reconciled=false))", account.String(), expected.ID, expected.Digest[:], string(state), result, reconciled, outcome.ProviderReference, string(outcome.SentCopy))
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return mail.ErrConflict
			}
		} else {
			tag, err := tx.Exec(ctx, "UPDATE node_operations SET state=$5,result=$6,reconciled=false,lease_owner=NULL,lease_expires_at=NULL,provider_reference=$7,sent_copy_state=$8 WHERE account_id=$1 AND id=$2 AND digest=$3 AND lease_owner=$4 AND state='executing' AND provider_started_at IS NOT NULL", account.String(), expected.ID, expected.Digest[:], owner, string(state), result, outcome.ProviderReference, string(outcome.SentCopy))
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return mail.ErrConflict
			}
		}
		operation, found, err = r.durableOperationTx(ctx, tx, account, expected.ID, false)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return mail.ErrConflict
		}
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return operation, nil
}

func durableOutcomeState(state provider.OperationState) (mail.OperationState, error) {
	switch state {
	case provider.OutcomeApplied:
		return mail.OperationApplied, nil
	case provider.OutcomeRejected:
		return mail.OperationRejected, nil
	case provider.OutcomeConflicted:
		return mail.OperationConflicted, nil
	case provider.OutcomeDeliveryUncertain:
		return mail.OperationDeliveryUncertain, nil
	default:
		return "", mail.ErrConflict
	}
}

func finalizeDraftChildTransition(current mail.Draft, evidence mail.DraftChildEvidence, outcome provider.OperationOutcome, now time.Time) (mail.Draft, bool, error) {
	if current.ID != evidence.DraftID || current.Revision < evidence.ExpectedRevision+1 {
		return mail.Draft{}, false, mail.ErrConflict
	}
	if current.Revision == evidence.ExpectedRevision+2 && finalDraftChildStateMatches(current, evidence, outcome) {
		return current, false, nil
	}
	// SMTP ambiguity is terminal for Apply but not for authoritative recovery.
	// The consumed persisted revision is advanced again before the child moves
	// from unreconciled delivery_uncertain to a definitive reconciled result.
	if evidence.Action == mail.DraftMutationSend && current.Revision == evidence.ExpectedRevision+2 && current.SyncState == mail.DraftSendUncertain {
		if finalDraftChildUncertainResolutionMatches(current, evidence, outcome) {
			return current, false, nil
		}
		if outcome.State != provider.OutcomeApplied && outcome.State != provider.OutcomeRejected && outcome.State != provider.OutcomeConflicted {
			return mail.Draft{}, false, mail.ErrConflict
		}
		next := current.Clone()
		next.Revision++
		next.UpdatedAt = now
		if outcome.State == provider.OutcomeApplied {
			next.SyncState = mail.DraftDeletePending
			deletedAt := now
			next.DeletedAt = &deletedAt
		} else {
			next.SyncState = mail.DraftAppended
			next.DeletedAt = nil
		}
		if err := next.Validate(current.Revision); err != nil {
			return mail.Draft{}, false, err
		}
		return next, true, nil
	}
	if current.Revision != evidence.ExpectedRevision+1 {
		return mail.Draft{}, false, mail.ErrConflict
	}
	next := current.Clone()
	next.Revision++
	next.UpdatedAt = now
	switch evidence.Action {
	case mail.DraftMutationSave:
		if current.SyncState != mail.DraftAppendPending || current.ProviderRef != nil || outcome.State == provider.OutcomeDeliveryUncertain {
			return mail.Draft{}, false, mail.ErrConflict
		}
		switch outcome.State {
		case provider.OutcomeApplied:
			if outcome.DestinationRawID == "" {
				return mail.Draft{}, false, mail.ErrConflict
			}
			next.ProviderRef = &mail.DraftProviderReference{Mailbox: evidence.AppendDestination, RawID: outcome.DestinationRawID}
			if next.PreviousProviderRef == nil {
				next.SyncState = mail.DraftAppended
			} else {
				next.SyncState = mail.DraftDeletePending
			}
		case provider.OutcomeRejected, provider.OutcomeConflicted:
			if outcome.Code == provider.CodeProviderEpochChanged && next.PreviousProviderRef != nil {
				// The old raw UID belongs to a rolled local generation. Do not
				// reinstall it as an appended draft: retain it only as evidence
				// for authoritative current-generation observation.
				next.SyncState, next.ProviderRef = mail.DraftReconciling, nil
			} else if next.PreviousProviderRef == nil {
				next.SyncState, next.ProviderRef = mail.DraftLocal, nil
			} else {
				// A definitive append rejection proves the replacement bytes never
				// reached the provider. Restore the old exact provider reference so
				// this draft is immediately usable; a generic reconciler cannot
				// discover a message that the provider definitively rejected.
				next.SyncState = mail.DraftAppended
				next.ProviderRef = next.PreviousProviderRef
				next.PreviousProviderRef = nil
			}
		default:
			return mail.Draft{}, false, mail.ErrConflict
		}
	case mail.DraftMutationDelete:
		if current.SyncState != mail.DraftDeletePending || current.ProviderRef == nil || current.PreviousProviderRef != nil || current.DeletedAt == nil || outcome.State == provider.OutcomeDeliveryUncertain {
			return mail.Draft{}, false, mail.ErrConflict
		}
		switch outcome.State {
		case provider.OutcomeApplied:
			next.SyncState = mail.DraftDeleted
		case provider.OutcomeRejected, provider.OutcomeConflicted:
			if outcome.Code == provider.CodeProviderEpochChanged {
				next.PreviousProviderRef = next.ProviderRef
				next.ProviderRef, next.DeletedAt, next.SyncState = nil, nil, mail.DraftReconciling
			} else {
				next.SyncState, next.DeletedAt = mail.DraftAppended, nil
			}
		default:
			return mail.Draft{}, false, mail.ErrConflict
		}
	case mail.DraftMutationSend:
		if current.SyncState != mail.DraftSendPending || current.ProviderRef == nil || current.PreviousProviderRef != nil || current.DeletedAt != nil {
			return mail.Draft{}, false, mail.ErrConflict
		}
		switch outcome.State {
		case provider.OutcomeApplied:
			next.SyncState = mail.DraftDeletePending
			deletedAt := now
			next.DeletedAt = &deletedAt
		case provider.OutcomeDeliveryUncertain:
			next.SyncState, next.DeletedAt = mail.DraftSendUncertain, nil
		case provider.OutcomeRejected, provider.OutcomeConflicted:
			next.SyncState, next.DeletedAt = mail.DraftAppended, nil
		default:
			return mail.Draft{}, false, mail.ErrConflict
		}
	default:
		return mail.Draft{}, false, mail.ErrConflict
	}
	if err := next.Validate(current.Revision); err != nil {
		return mail.Draft{}, false, err
	}
	return next, true, nil
}

func finalDraftChildUncertainResolutionMatches(draft mail.Draft, evidence mail.DraftChildEvidence, outcome provider.OperationOutcome) bool {
	if evidence.Action != mail.DraftMutationSend || draft.ID != evidence.DraftID || draft.Revision != evidence.ExpectedRevision+3 {
		return false
	}
	if outcome.State == provider.OutcomeApplied {
		return draft.SyncState == mail.DraftDeletePending && draft.DeletedAt != nil
	}
	return (outcome.State == provider.OutcomeRejected || outcome.State == provider.OutcomeConflicted) && draft.SyncState == mail.DraftAppended && draft.DeletedAt == nil
}

func finalDraftChildStateMatches(draft mail.Draft, evidence mail.DraftChildEvidence, outcome provider.OperationOutcome) bool {
	if draft.ID != evidence.DraftID || draft.Revision != evidence.ExpectedRevision+2 {
		return false
	}
	switch evidence.Action {
	case mail.DraftMutationSave:
		switch outcome.State {
		case provider.OutcomeApplied:
			return (draft.SyncState == mail.DraftAppended || draft.SyncState == mail.DraftDeletePending) && draft.ProviderRef != nil && draft.ProviderRef.Mailbox == evidence.AppendDestination && draft.ProviderRef.RawID == outcome.DestinationRawID
		case provider.OutcomeRejected, provider.OutcomeConflicted:
			if outcome.Code == provider.CodeProviderEpochChanged {
				if draft.PreviousProviderRef == nil {
					return draft.SyncState == mail.DraftLocal && draft.ProviderRef == nil && draft.DeletedAt == nil
				}
				return draft.SyncState == mail.DraftReconciling && draft.ProviderRef == nil && draft.PreviousProviderRef != nil && draft.DeletedAt == nil
			}
			if draft.PreviousProviderRef != nil {
				return false
			}
			return draft.SyncState == mail.DraftLocal || draft.SyncState == mail.DraftAppended && draft.ProviderRef != nil
		}
	case mail.DraftMutationDelete:
		if outcome.State == provider.OutcomeApplied {
			return draft.SyncState == mail.DraftDeleted && draft.DeletedAt != nil
		}
		if outcome.Code == provider.CodeProviderEpochChanged {
			return (outcome.State == provider.OutcomeRejected || outcome.State == provider.OutcomeConflicted) && draft.SyncState == mail.DraftReconciling && draft.ProviderRef == nil && draft.PreviousProviderRef != nil && draft.DeletedAt == nil
		}
		return (outcome.State == provider.OutcomeRejected || outcome.State == provider.OutcomeConflicted) && draft.SyncState == mail.DraftAppended && draft.DeletedAt == nil
	case mail.DraftMutationSend:
		switch outcome.State {
		case provider.OutcomeApplied:
			return draft.SyncState == mail.DraftDeletePending && draft.DeletedAt != nil
		case provider.OutcomeDeliveryUncertain:
			return draft.SyncState == mail.DraftSendUncertain && draft.DeletedAt == nil
		case provider.OutcomeRejected, provider.OutcomeConflicted:
			return draft.SyncState == mail.DraftAppended && draft.DeletedAt == nil
		}
	}
	return false
}

// ResolveDurableOperation is the only durable way an authoritative sync/Sent
// observation may finish a provider-started operation. It never issues a
// provider command: reconciling rows are resolved from already-observed
// provider truth, and delivery-uncertain rows may only move to a definitive
// reconciled terminal result.
func (r *Repository) ResolveDurableOperation(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, state mail.OperationState, result []byte, providerReference string, sentCopyState vocabulary.SentCopyState) (mail.OperationJournal, error) {
	if account.IsZero() || id == "" || !state.Terminal() || len(result) > 1<<20 || len(providerReference) > 256 || !sentCopyState.Valid() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	var operation mail.OperationJournal
	err := r.transact(ctx, func(tx pgx.Tx) error {
		entry, found, err := r.durableOperationTx(ctx, tx, account, id, true)
		if err != nil {
			return err
		}
		if !found || entry.Digest != digest {
			return mail.ErrConflict
		}
		// Draft-child completion is a coupled state transition. Even an
		// authoritative observer must enter through FinalizeDraftChild so the
		// draft cannot remain prepared when its child becomes terminal.
		if !entry.DraftChild.Empty() {
			return mail.ErrConflict
		}
		if entry.State.Terminal() {
			if entry.State == state && bytes.Equal(entry.Result, result) && entry.ProviderReference == providerReference && entry.SentCopyState == sentCopyState {
				operation = entry
				return nil
			}
			if entry.State != mail.OperationDeliveryUncertain || entry.Reconciled || state == mail.OperationDeliveryUncertain {
				return mail.ErrConflict
			}
		} else if entry.State != mail.OperationReconciling || entry.ProviderStartedAt == nil {
			return mail.ErrConflict
		}

		// A definitive result recovered from a prior provider command is marked
		// reconciled. Delivery uncertainty is itself the terminal proof that
		// acceptance cannot yet be established, so it remains unreconciled.
		reconciled := state != mail.OperationDeliveryUncertain
		tag, err := tx.Exec(ctx, "UPDATE node_operations SET state=$4,result=$5,reconciled=$6,lease_owner=NULL,lease_expires_at=NULL,provider_reference=$7,sent_copy_state=$8 WHERE account_id=$1 AND id=$2 AND digest=$3 AND ((state='reconciling' AND provider_started_at IS NOT NULL) OR (state='delivery_uncertain' AND reconciled=false))", account.String(), id, digest[:], string(state), result, reconciled, providerReference, string(sentCopyState))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return mail.ErrConflict
		}
		operation, found, err = r.durableOperationTx(ctx, tx, account, id, false)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return mail.ErrConflict
		}
		return nil
	})
	if err != nil {
		return mail.OperationJournal{}, err
	}
	return operation, nil
}

func (r *Repository) durableOperationTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, id string, lock bool) (mail.OperationJournal, bool, error) {
	query := "SELECT id,digest,logical_mailbox,authority_epoch,operation_kind,canonical_bytes,canonical_sealed,state,result,reconciled,attempt,available_at,lease_owner,lease_expires_at,provider_started_at,evidence_kind,message_id,provider_mailbox_id,provider_epoch,raw_id,move_target_provider_mailbox_id,move_target_provider_epoch,provider_reference,sent_copy_state,signer_device_id,signer_trust_epoch,draft_id,draft_action,draft_expected_revision,draft_append_provider_mailbox_id,draft_append_provider_epoch FROM node_operations WHERE account_id=$1 AND id=$2"
	if lock {
		query += " FOR UPDATE"
	}
	var entry mail.OperationJournal
	var digest []byte
	var rawLogical []byte
	var authorityEpoch *uint64
	var kind *string
	var canonical, canonicalSealed []byte
	var state string
	var attempt uint32
	var leaseOwner *string
	var recoveryEvidenceKind *string
	var recoveryMessageID *string
	var recoveryProviderMailboxID *string
	var recoveryProviderEpoch *uint64
	var recoveryRawID *string
	var moveTargetProviderMailboxID *string
	var moveTargetProviderEpoch *uint64
	var providerReference *string
	var sentCopy *string
	var signerDeviceID *string
	var signerTrustEpoch *uint64
	var draftID *string
	var draftAction *string
	var draftExpected *uint64
	var draftAppendMailbox *string
	var draftAppendEpoch *uint64
	err := tx.QueryRow(ctx, query, account.String(), id).Scan(&entry.ID, &digest, &rawLogical, &authorityEpoch, &kind, &canonical, &canonicalSealed, &state, &entry.Result, &entry.Reconciled, &attempt, &entry.AvailableAt, &leaseOwner, &entry.LeaseExpiresAt, &entry.ProviderStartedAt, &recoveryEvidenceKind, &recoveryMessageID, &recoveryProviderMailboxID, &recoveryProviderEpoch, &recoveryRawID, &moveTargetProviderMailboxID, &moveTargetProviderEpoch, &providerReference, &sentCopy, &signerDeviceID, &signerTrustEpoch, &draftID, &draftAction, &draftExpected, &draftAppendMailbox, &draftAppendEpoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return mail.OperationJournal{}, false, nil
	}
	if err != nil {
		return mail.OperationJournal{}, false, err
	}
	if canonicalSealed != nil {
		if canonical != nil {
			return mail.OperationJournal{}, false, contentseal.ErrCorrupt
		}
		if canonical, err = r.openBytes(ctx, contentseal.OperationCanonical, operationRow(account.String(), id), nil, canonicalSealed); err != nil {
			return mail.OperationJournal{}, false, err
		}
	}
	if len(digest) != sha256.Size {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	copy(entry.Digest[:], digest)
	if err := hydrateJournalSigner(&entry, signerDeviceID, signerTrustEpoch); err != nil {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	entry.State = mail.OperationState(state)
	entry.Attempt = attempt
	if leaseOwner != nil {
		entry.LeaseOwner = *leaseOwner
	}
	if providerReference != nil {
		entry.ProviderReference = *providerReference
	}
	if sentCopy != nil {
		entry.SentCopyState = vocabulary.SentCopyState(*sentCopy)
	}
	entry.Canonical = append([]byte(nil), canonical...)
	if len(rawLogical) == 0 && authorityEpoch == nil && kind == nil && canonical == nil {
		if recoveryEvidenceKind != nil || recoveryMessageID != nil || recoveryProviderMailboxID != nil || recoveryProviderEpoch != nil || recoveryRawID != nil || moveTargetProviderMailboxID != nil || moveTargetProviderEpoch != nil || draftID != nil || draftAction != nil || draftExpected != nil || draftAppendMailbox != nil || draftAppendEpoch != nil {
			return mail.OperationJournal{}, false, mail.ErrConflict
		}
		return entry, true, nil
	}
	logical, err := identity.NewLogicalMailboxID(rawLogical)
	if err != nil || authorityEpoch == nil || kind == nil || len(canonical) == 0 || !entry.State.Valid() || recoveryEvidenceKind == nil {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	entry.LogicalMailbox = logical
	entry.AuthorityEpoch = *authorityEpoch
	entry.Kind = vocabulary.OperationKind(*kind)
	if (moveTargetProviderMailboxID == nil) != (moveTargetProviderEpoch == nil) {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	legacyGenerationUnfenced := legacyGenerationUnfencedStorageShape(entry, recoveryEvidenceKind, recoveryMessageID, recoveryProviderMailboxID, recoveryProviderEpoch, recoveryRawID, moveTargetProviderMailboxID, moveTargetProviderEpoch, draftID, draftAction, draftExpected, draftAppendMailbox, draftAppendEpoch)
	recoveryFields := mail.RecoveryEvidenceFields{
		Kind:              mail.RecoveryEvidenceKind(*recoveryEvidenceKind),
		MessageID:         recoveryMessageID,
		ProviderMailboxID: recoveryProviderMailboxID,
		ProviderEpoch:     recoveryProviderEpoch,
		RawID:             recoveryRawID,
	}
	var evidence mail.RecoveryEvidence
	if legacyGenerationUnfenced && recoveryFields.Kind == mail.RecoveryEvidenceKindMembership && recoveryProviderEpoch == nil {
		evidence, err = mail.DecodeLegacyGenerationUnfencedRecoveryEvidence(recoveryFields)
	} else {
		evidence, err = mail.DecodeRecoveryEvidence(recoveryFields)
	}
	if err != nil {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	entry.RecoveryEvidence = evidence
	if moveTargetProviderMailboxID != nil {
		entry.MoveDestination = mail.ProviderMailbox{ID: *moveTargetProviderMailboxID, Epoch: *moveTargetProviderEpoch}
	}
	draftChild, err := decodeDraftChildEvidence(draftID, draftAction, draftExpected, draftAppendMailbox, draftAppendEpoch, entry.Kind)
	if err != nil {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	entry.DraftChild = draftChild
	entry.LegacyGenerationUnfenced = legacyGenerationUnfenced
	if entry.LegacyGenerationUnfenced && entry.ValidateLegacyGenerationUnfencedHydration() != nil {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	return entry, true, nil
}

// legacyGenerationUnfencedStorageShape recognizes only the sealed 0018
// compatibility row: a formerly settled, unsigned receipt with no draft child
// that cannot retain a provider generation. It is evaluated before strict
// recovery decoding so missing historical evidence is never mistaken for a
// current epoch-zero provider route.
func legacyGenerationUnfencedStorageShape(entry mail.OperationJournal, evidenceKind, messageID, providerMailboxID *string, providerEpoch *uint64, rawID, moveTargetProviderMailboxID *string, moveTargetProviderEpoch *uint64, draftID, draftAction *string, draftExpected *uint64, draftAppendMailbox *string, draftAppendEpoch *uint64) bool {
	if !entry.State.Terminal() || (entry.State == mail.OperationDeliveryUncertain && !entry.Reconciled) || (entry.State != mail.OperationDeliveryUncertain && entry.Reconciled) || !entry.SignerDeviceID.IsZero() || entry.SignerTrustEpoch.Uint64() != 0 || draftID != nil || draftAction != nil || draftExpected != nil || draftAppendMailbox != nil || draftAppendEpoch != nil || (moveTargetProviderMailboxID == nil) != (moveTargetProviderEpoch == nil) || evidenceKind == nil {
		return false
	}
	missingMembershipGeneration := *evidenceKind == string(mail.RecoveryEvidenceKindMembership) && messageID == nil && providerMailboxID != nil && providerEpoch == nil && rawID != nil
	missingMoveTargetGeneration := entry.Kind == vocabulary.OperationMove && moveTargetProviderMailboxID == nil && moveTargetProviderEpoch == nil
	return missingMembershipGeneration || missingMoveTargetGeneration
}

func sameDurableOperation(stored, proposed mail.OperationJournal) bool {
	return stored.Digest == proposed.Digest && stored.LogicalMailbox == proposed.LogicalMailbox && stored.AuthorityEpoch == proposed.AuthorityEpoch && stored.Kind == proposed.Kind && stored.RecoveryEvidence == proposed.RecoveryEvidence && stored.MoveDestination == proposed.MoveDestination && stored.SignerDeviceID == proposed.SignerDeviceID && stored.SignerTrustEpoch == proposed.SignerTrustEpoch && stored.DraftChild == proposed.DraftChild && stored.LegacyGenerationUnfenced == proposed.LegacyGenerationUnfenced && bytes.Equal(stored.Canonical, proposed.Canonical)
}

// validateOperationProviderGenerationsTx checks every durable local provider
// generation retained by a pre-I/O receipt. Callers already hold the logical
// mailbox and child locks; this helper locks active provider rows last, in
// lexical ID order, so Record/Claim/Mark/Recover share one non-inverting
// admission boundary. A missing or changed local generation is stale before
// provider start, never an invitation to target a recycled raw UID.
func validateOperationProviderGenerationsTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, entry mail.OperationJournal) error {
	if entry.LegacyGenerationUnfenced {
		return mail.ErrConflict
	}
	type generation struct {
		id    string
		epoch uint64
	}
	generations := make([]generation, 0, 3)
	if entry.RecoveryEvidence.Kind == mail.RecoveryEvidenceKindMembership {
		generations = append(generations, generation{id: entry.RecoveryEvidence.ProviderMailboxID, epoch: entry.RecoveryEvidence.ProviderEpoch})
	}
	if entry.MoveDestination != (mail.ProviderMailbox{}) {
		generations = append(generations, generation{id: entry.MoveDestination.ID, epoch: entry.MoveDestination.Epoch})
	}
	if entry.DraftChild.Action == mail.DraftMutationSave {
		generations = append(generations, generation{id: entry.DraftChild.AppendDestination.ID, epoch: entry.DraftChild.AppendDestination.Epoch})
	}
	sort.Slice(generations, func(left, right int) bool { return generations[left].id < generations[right].id })
	seen := make(map[string]uint64, len(generations))
	for _, retained := range generations {
		if retained.id == "" || retained.epoch == 0 {
			return mail.ErrStaleEpoch
		}
		if prior, duplicate := seen[retained.id]; duplicate {
			if prior != retained.epoch {
				return mail.ErrStaleEpoch
			}
			continue
		}
		seen[retained.id] = retained.epoch
		var activeEpoch uint64
		err := tx.QueryRow(ctx, "SELECT epoch FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND active FOR NO KEY UPDATE", account.String(), entry.LogicalMailbox.Bytes(), retained.id).Scan(&activeEpoch)
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.ErrStaleEpoch
		}
		if err != nil {
			return err
		}
		if activeEpoch != retained.epoch {
			return mail.ErrStaleEpoch
		}
	}
	return nil
}

func moveDestinationColumns(destination mail.ProviderMailbox) (*string, *uint64) {
	if destination == (mail.ProviderMailbox{}) {
		return nil, nil
	}
	id, epoch := destination.ID, destination.Epoch
	return &id, &epoch
}

func draftChildEvidenceColumns(evidence mail.DraftChildEvidence) (*string, *string, *uint64, *string, *uint64) {
	if evidence.Empty() {
		return nil, nil, nil, nil, nil
	}
	draftID := string(evidence.DraftID)
	action := string(evidence.Action)
	expected := evidence.ExpectedRevision
	if evidence.Action != mail.DraftMutationSave {
		return &draftID, &action, &expected, nil, nil
	}
	mailbox := evidence.AppendDestination.ID
	epoch := evidence.AppendDestination.Epoch
	return &draftID, &action, &expected, &mailbox, &epoch
}

func decodeDraftChildEvidence(draftID, action *string, expected *uint64, appendMailbox *string, appendEpoch *uint64, kind vocabulary.OperationKind) (mail.DraftChildEvidence, error) {
	if draftID == nil && action == nil && expected == nil && appendMailbox == nil && appendEpoch == nil {
		return mail.DraftChildEvidence{}, nil
	}
	if draftID == nil || action == nil || expected == nil {
		return mail.DraftChildEvidence{}, mail.ErrConflict
	}
	evidence := mail.DraftChildEvidence{DraftID: mail.DraftID(*draftID), Action: mail.DraftMutationAction(*action), ExpectedRevision: *expected}
	if appendMailbox != nil || appendEpoch != nil {
		if appendMailbox == nil || appendEpoch == nil {
			return mail.DraftChildEvidence{}, mail.ErrConflict
		}
		evidence.AppendDestination = mail.ProviderMailbox{ID: *appendMailbox, Epoch: *appendEpoch}
	}
	if err := evidence.ValidateForOperation(kind); err != nil {
		return mail.DraftChildEvidence{}, err
	}
	return evidence, nil
}

func hydrateOperationSigner(operation *mail.Operation, deviceID *string, trustEpoch *uint64) error {
	if operation == nil || (deviceID == nil) != (trustEpoch == nil) {
		return mail.ErrConflict
	}
	if deviceID == nil {
		return nil
	}
	device, err := identity.ParseDeviceID(*deviceID)
	if err != nil {
		return mail.ErrConflict
	}
	epoch, err := identity.NewTrustEpoch(*trustEpoch)
	if err != nil {
		return mail.ErrConflict
	}
	operation.SignerDeviceID, operation.SignerTrustEpoch = device, epoch
	return nil
}

func hydrateJournalSigner(entry *mail.OperationJournal, deviceID *string, trustEpoch *uint64) error {
	if entry == nil || (deviceID == nil) != (trustEpoch == nil) {
		return mail.ErrConflict
	}
	if deviceID == nil {
		return nil
	}
	device, err := identity.ParseDeviceID(*deviceID)
	if err != nil {
		return mail.ErrConflict
	}
	epoch, err := identity.NewTrustEpoch(*trustEpoch)
	if err != nil {
		return mail.ErrConflict
	}
	entry.SignerDeviceID, entry.SignerTrustEpoch = device, epoch
	return nil
}

func (r *Repository) CompareAndSetWatermark(ctx context.Context, account identity.AccountID, client mail.ClientID, logical identity.LogicalMailboxID, provider mail.ProviderMailbox, expected, next uint64) error {
	if err := provider.Validate(); err != nil {
		return err
	}
	if err := client.Validate(); err != nil || expected >= mail.MaxCounter || next != expected+1 {
		return mail.ErrConflict
	}
	var tag pgconn.CommandTag
	var err error
	if expected == 0 {
		tag, err = r.pool.Exec(ctx, "INSERT INTO node_notification_watermarks(account_id,client_id,logical_mailbox,provider_mailbox_id,epoch,watermark) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING", account.String(), string(client), logical.Bytes(), provider.ID, provider.Epoch, next)
	} else {
		tag, err = r.pool.Exec(ctx, "UPDATE node_notification_watermarks SET watermark=$6 WHERE account_id=$1 AND client_id=$2 AND logical_mailbox=$3 AND provider_mailbox_id=$4 AND epoch=$5 AND watermark=$7", account.String(), string(client), logical.Bytes(), provider.ID, provider.Epoch, next, expected)
	}
	if err != nil {
		return normalizeNodeError(err)
	}
	if tag.RowsAffected() != 1 {
		return mail.ErrRevisionMismatch
	}
	return nil
}

func (r *Repository) CompareAndSetClient(ctx context.Context, account identity.AccountID, client mail.ClientID, expected, next uint64) error {
	if err := (mail.Client{ID: client, Revision: next}).ValidateCAS(expected); err != nil {
		return err
	}
	var tag pgconn.CommandTag
	var err error
	if expected == 0 {
		tag, err = r.pool.Exec(ctx, "INSERT INTO node_clients(account_id,id,revision) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", account.String(), string(client), next)
	} else {
		tag, err = r.pool.Exec(ctx, "UPDATE node_clients SET revision=$4 WHERE account_id=$1 AND id=$2 AND revision=$3", account.String(), string(client), expected, next)
	}
	if err != nil {
		return normalizeNodeError(err)
	}
	if tag.RowsAffected() != 1 {
		return mail.ErrRevisionMismatch
	}
	return nil
}

func (r *Repository) PurgeEligible(ctx context.Context, account identity.AccountID, now time.Time, limit int) error {
	if now.IsZero() || limit < 1 || limit > 1024 {
		return mail.ErrConflict
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM node_messages WHERE account_id=$1 AND id IN (SELECT message_id FROM node_tombstones WHERE account_id=$1 AND provider_confirmed AND purge_at<=$2 ORDER BY purge_at LIMIT $3)", account.String(), now, limit); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM node_tombstones WHERE account_id=$1 AND message_id IN (SELECT message_id FROM node_tombstones WHERE account_id=$1 AND retained_until<=$2 ORDER BY retained_until,message_id LIMIT $3)", account.String(), now, limit)
		return err
	})
}

// bulkPublicationRows is the size from which a page commit is bulk: a first
// sync's pages are hundreds of rows, new mail and flag changes a few.
const bulkPublicationRows = 16

func bulkPublication(delta mail.ProviderDelta) bool {
	return len(delta.Messages)+len(delta.Memberships)+len(delta.MembershipUpdates)+len(delta.MembershipRemovals)+len(delta.Tombstones) >= bulkPublicationRows
}

// bulkPublicationSlots is how many bulk page commits run at once: a quarter
// of the pool, at least 2. Every tenant's first sync commits large
// SERIALIZABLE pages into the same shared tables; with tens in flight,
// PostgreSQL cancelled most of them as serialization pivots (2,500 failures
// while 50 tenants synced, each a whole page to redo) and the CPU went to
// the retries. Fewer at once lose fewer, and leave the pool and the database
// to the requests and small commits (new mail), which do not queue here.
func bulkPublicationSlots(pool *pgxpool.Pool) int {
	slots := 4
	if pool != nil {
		slots = int(pool.Config().MaxConns) / 4
	}
	return max(slots, 2)
}

// firstSyncPageSlots is how many first-sync pages may be fetched and not yet
// committed at once: four per bulk commit slot, so the commits always have
// pages ready while a slow provider fetches. A page is taken before its
// fetch: with 2,000 tenants on their first sync, pages fetched first and
// then queued for a commit slot held 2.7 MiB per tenant (Node RSS 5.4 GiB).
func firstSyncPageSlots(pool *pgxpool.Pool) int {
	return 4 * bulkPublicationSlots(pool)
}

// AcquireFirstSyncPage takes one of the Node's first-sync page slots, to be
// held from before a first-sync page is fetched until its commit ends.
// New mail and steady-state pages do not take one.
func (r *Repository) AcquireFirstSyncPage(ctx context.Context) (func(), error) {
	if r == nil || r.firstSyncPages == nil {
		return func() {}, nil
	}
	select {
	case r.firstSyncPages <- struct{}{}:
		return func() { <-r.firstSyncPages }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// accountLocks are per-account locks held across a transaction's attempts.
// One account's mailboxes sync side by side (INBOX, Sent, Archive), and each
// page commit takes the account's projection head FOR UPDATE: under
// SERIALIZABLE the second commit waited for the first and then failed with a
// serialization error (the head moved after its snapshot), and a first sync
// redid whole pages over and over. Taking turns before BEGIN, each commit
// starts after the previous one has committed. The zero value is ready.
type accountLocks struct {
	mu    sync.Mutex
	locks map[identity.AccountID]*accountLock
}

type accountLock struct {
	turn  chan struct{}
	users int // holders and waiters; the entry goes when it drops to 0
}

// acquire waits for account's turn (or ctx) and returns its release.
func (l *accountLocks) acquire(ctx context.Context, account identity.AccountID) (func(), error) {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = make(map[identity.AccountID]*accountLock)
	}
	lock := l.locks[account]
	if lock == nil {
		lock = &accountLock{turn: make(chan struct{}, 1)}
		l.locks[account] = lock
	}
	lock.users++
	l.mu.Unlock()
	leave := func() {
		l.mu.Lock()
		if lock.users--; lock.users == 0 {
			delete(l.locks, account)
		}
		l.mu.Unlock()
	}
	select {
	case lock.turn <- struct{}{}:
		return func() {
			<-lock.turn
			leave()
		}, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

func (r *Repository) transact(ctx context.Context, f func(pgx.Tx) error) error {
	return r.transactObservingHeads(ctx, func(tx pgx.Tx, _ *unstartedHeadAttempt) error { return f(tx) })
}

// transactObservingHeads runs f in a serializable transaction, retrying
// serialization failures. Each attempt gets its own buffer of unstarted-head
// observation changes: it is applied only after that attempt commits and is
// discarded when the attempt rolls back or is retried. If the commit outcome
// is unknown, every mailbox the attempt changed loses its observation.
func (r *Repository) transactObservingHeads(ctx context.Context, f func(pgx.Tx, *unstartedHeadAttempt) error) error {
	for i := 0; i < 8; i++ {
		tenantID, resolved, err := r.resolveTenant(ctx)
		if err != nil {
			return err
		}
		if resolved {
			r.warmContentKey(ctx)
		}
		tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
		if err != nil {
			return err
		}
		heads := r.unstartedHeads.beginTenant(tenantID)
		err = runTransactionBody(ctx, tx, heads, f)
		if err != nil {
			_ = tx.Rollback(ctx)
		} else if err = r.commit(ctx, tx); err == nil {
			heads.apply()
		} else if !retryable(err) {
			heads.discardUncertain()
		}
		if !retryable(err) || i == 7 {
			return normalizeNodeError(err)
		}
		if err := waitNodeTransactionRetry(ctx, i); err != nil {
			return err
		}
	}
	return errors.New("node serializable retry exhausted")
}

// commit commits tx. The beforeCommit test hook can fail it instead: the
// transaction is then rolled back and the hook's error is the commit error.
func (r *Repository) commit(ctx context.Context, tx pgx.Tx) error {
	if r.beforeCommit != nil {
		if err := r.beforeCommit(); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
	}
	return tx.Commit(ctx)
}

func waitNodeTransactionRetry(ctx context.Context, attempt int) error {
	delay := time.Duration(attempt+1) * 5 * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func retryable(err error) bool {
	var p *pgconn.PgError
	return errors.As(err, &p) && (p.Code == "40001" || p.Code == "40P01")
}

// IsRetryableTransactionError exposes the database's transient serialization
// boundary to lifecycle owners. A serializable transaction that loses a
// concurrent update has not applied any of its writes and may be retried by
// the owning supervisor; it must not be promoted to a fatal provider outage.
func IsRetryableTransactionError(err error) bool {
	return retryable(err)
}

// IsTransientError reports a database failure that commits nothing and may
// pass on its own: a serialization or deadlock retry, a dropped or refused
// connection, a server shutting down or restarting, too many connections, or
// a statement timeout. A key provider outage (tenantkeys.ErrUnavailable) is
// transient too: the seal or open that needed the key committed nothing.
// Constraint and data errors, and a destroyed or corrupt key, are not
// transient.
func IsTransientError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, tenantkeys.ErrUnavailable) || retryable(err) || pgconn.SafeToRetry(err) || pgconn.Timeout(err) {
		return true
	}
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		switch {
		case strings.HasPrefix(pgError.Code, "08"), // connection exception
			pgError.Code == "57P01", pgError.Code == "57P02", pgError.Code == "57P03", // shutdown, crash, cannot connect now
			pgError.Code == "53300", // too many connections
			pgError.Code == "57014": // statement timeout / query canceled
			return true
		}
		return false
	}
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
}

// IsDataError reports a commit the database refused for the values it was
// given (a CHECK, a value too long or malformed), as opposed to a checkpoint
// race, a lost connection or a missing row. Retrying the same data fails the
// same way; different data may succeed.
func IsDataError(err error) bool {
	if err == nil || errors.Is(err, mail.ErrRevisionMismatch) || errors.Is(err, mail.ErrStaleEpoch) || errors.Is(err, mail.ErrNotFound) {
		return false
	}
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		return strings.HasPrefix(pgError.Code, "22") || pgError.Code == "23514" || pgError.Code == "23502" || pgError.Code == "54000"
	}
	return errors.Is(err, mail.ErrConflict)
}

func normalizeNodeError(err error) error {
	if err == nil || errors.Is(err, mail.ErrConflict) || errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrStaleEpoch) || errors.Is(err, mail.ErrRevisionMismatch) {
		return err
	}
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) {
		return err
	}
	switch pgError.Code {
	case "23503":
		return mail.ErrNotFound
	case "23505", "23514", "22001", "22003", "22021", "22P02", "54000":
		return mail.ErrConflict
	case "42501":
		// A privilege refusal names the table or function; callers get only
		// the generic error.
		return ErrDatabaseUnavailable
	default:
		return err
	}
}
