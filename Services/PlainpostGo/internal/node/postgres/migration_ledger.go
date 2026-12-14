package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantdb"
)

func (r *Repository) Migrate(ctx context.Context) error {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		return fmt.Errorf("node migrations: %w", err)
	}
	return r.migrateNodeSet(ctx, migrations)
}

// migrationLockPoll is how often a migrator asks again for the migration lock another one holds.
const migrationLockPoll = 100 * time.Millisecond

func (r *Repository) migrateNodeSet(ctx context.Context, migrations []nodeMigration) error {
	if _, err := nextContiguousMigrationVersion(migrations); err != nil {
		return fmt.Errorf("node migration authority: %w", err)
	}
	connection, err := r.raw.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire node migration connection: %w", err)
	}
	defer connection.Release()
	// The migration session runs without the pool's statement and lock
	// timeouts: a migration may take long, and waiting for another
	// migrator's advisory lock is bounded by ctx. Each migration bounds its
	// own lock waits (migrationLockTimeout). The connection goes back to the
	// pool with its timeouts restored, or closed.
	if _, err := connection.Exec(ctx, "SET statement_timeout = 0; SET lock_timeout = 0"); err != nil {
		return fmt.Errorf("prepare node migration session: %w", err)
	}
	defer restoreMigrationSession(ctx, connection)
	// The lock is asked for again and again, never waited for in one statement. A migrator blocked inside
	// pg_advisory_lock holds that statement's snapshot for as long as it waits, and CREATE INDEX CONCURRENTLY
	// (a no-transaction migration, run by the migrator that holds the lock) waits for every snapshot older
	// than its own: each would wait for the other, and PostgreSQL would end one of them as a deadlock.
	for {
		var locked bool
		if err := connection.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", nodeMigrationLockID).Scan(&locked); err != nil {
			return fmt.Errorf("lock node migrations: %w", err)
		}
		if locked {
			break
		}
		timer := time.NewTimer(migrationLockPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("lock node migrations: %w", ctx.Err())
		case <-timer.C:
		}
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = connection.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", nodeMigrationLockID)
	}()

	mode := r.Tenancy()
	if mode == tenant.Multi {
		// The multi-mode migrator must bypass row-level security: migrations
		// there see every tenant's rows and set no tenant.
		var bypass bool
		if err := connection.QueryRow(ctx, "SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user").Scan(&bypass); err != nil {
			return fmt.Errorf("read node migration role: %w", err)
		}
		if !bypass {
			return ErrMigratorWithoutBypassRLS
		}
	}

	var exists bool
	if err := connection.QueryRow(ctx, "SELECT to_regclass('node_schema_migrations') IS NOT NULL").Scan(&exists); err != nil {
		return fmt.Errorf("find node migration ledger: %w", err)
	}
	if exists {
		if err := checkMigrationTenancy(ctx, connection, mode); err != nil {
			return err
		}
	}
	if !exists {
		if err := initializeNodeLedger(ctx, connection, migrations[0]); err != nil {
			return err
		}
	} else if err := upgradeLegacyNodeLedger(ctx, connection, migrations); err != nil {
		return err
	}
	if err := applyNodeMigrationsInMode(ctx, connection, migrations, mode); err != nil {
		return err
	}
	// Single mode ends with the installation tenant (Decision 1), so a row
	// written right after Migrate gets a valid tenant_id default. Multi mode
	// never creates it: the first tenant comes from CreateTenant.
	if r.Tenancy() == tenant.Single && len(migrations) >= tenantMigrationVersion {
		id, err := ensureInstallationTenant(ctx, connection)
		if err != nil {
			return err
		}
		r.installation.Store(&id)
	}
	return nil
}

func (r *Repository) Ready(ctx context.Context) error {
	migrations, err := embeddedMigrationSet()
	if err != nil {
		return fmt.Errorf("node migrations: %w", err)
	}
	if _, err := nextContiguousMigrationVersion(migrations); err != nil {
		return errors.New("node migration authority is unavailable")
	}
	if err := validateNodeMigrations(ctx, r.raw, migrations); err != nil {
		return err
	}
	return r.raw.Ping(ctx)
}

// embeddedMigrationSet is the binary's migration set, read and hashed once:
// the embedded files never change while the process runs.
var embeddedMigrationSet = sync.OnceValues(func() ([]nodeMigration, error) {
	return loadNodeMigrations(embeddedNodeMigrations, "migrations")
})

// admissionReadyReuse is how long AdmissionReady reuses a passed Ready. A
// schema another binary migrated, or a database that went away, is seen by
// request admission within it; every statement a request runs still fails on
// its own when the database is gone.
const admissionReadyReuse = 10 * time.Second

// AdmissionReady is Ready for request admission: one passed check is reused
// process-wide for admissionReadyReuse, so a request does not read the
// migration ledger (and its pg_attribute probe) and ping the database each
// time. A failure is never reused; /readyz and startup call Ready itself.
func (r *Repository) AdmissionReady(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now()
	if until := r.admissionReadyUntil.Load(); until != 0 && now.UnixNano() < until {
		return nil
	}
	if err := r.Ready(ctx); err != nil {
		r.admissionReadyUntil.Store(0)
		return err
	}
	r.admissionReadyUntil.Store(now.Add(admissionReadyReuse).UnixNano())
	return nil
}

func loadNodeMigrations(fsys fs.FS, directory string) ([]nodeMigration, error) {
	entries, err := fs.ReadDir(fsys, directory)
	if err != nil {
		return nil, fmt.Errorf("read migration set: %w", err)
	}
	result := make([]nodeMigration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" {
			continue
		}
		parts := strings.SplitN(entry.Name(), "_", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid migration filename %q", entry.Name())
		}
		version, err := strconv.Atoi(parts[0])
		if err != nil || version < 1 {
			return nil, fmt.Errorf("invalid migration version in %q", entry.Name())
		}
		contents, err := fs.ReadFile(fsys, directory+"/"+entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", entry.Name(), err)
		}
		header, err := readMigrationHeader(contents)
		if err != nil {
			return nil, fmt.Errorf("migration %q: %w", entry.Name(), err)
		}
		migration := nodeMigration{version: version, name: entry.Name(), contents: contents, checksum: sha256.Sum256(contents), expand: header.expand, noTransaction: header.noTransaction}
		if migration.noTransaction {
			if _, err := migrationStatements(contents); err != nil {
				return nil, fmt.Errorf("migration %q: %w", entry.Name(), err)
			}
		}
		result = append(result, migration)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].version < result[right].version })
	if _, err := nextContiguousMigrationVersion(result); err != nil {
		return nil, err
	}
	return result, nil
}

// A migration's header is its leading lines that start with
// migrationHeaderPrefix; each is one of the markers below.
const (
	migrationHeaderPrefix = "-- plainpost:"
	// expandMigrationHeader marks a migration as expand-only: it adds schema
	// that the previous binary can ignore, so a Node one version behind may
	// keep serving a database that already applied it.
	expandMigrationHeader = "-- plainpost:expand"
	// noTransactionMigrationHeader marks a migration that runs outside a
	// transaction, one statement at a time (migrationStatements): CREATE
	// INDEX CONCURRENTLY and VALIDATE CONSTRAINT, which must not hold a
	// transaction's locks for the length of a table scan. Every statement
	// must be safe to run again: a failure or a crash part-way leaves the
	// earlier statements applied and the migration unrecorded, so the next
	// Migrate runs it from the top.
	noTransactionMigrationHeader = "-- plainpost:no-transaction"
)

type migrationHeader struct{ expand, noTransaction bool }

func readMigrationHeader(contents []byte) (migrationHeader, error) {
	var header migrationHeader
	for _, line := range strings.Split(string(contents), "\n") {
		if !strings.HasPrefix(line, migrationHeaderPrefix) {
			break
		}
		switch line {
		case expandMigrationHeader:
			header.expand = true
		case noTransactionMigrationHeader:
			header.noTransaction = true
		default:
			return migrationHeader{}, fmt.Errorf("unknown migration header %q", line)
		}
	}
	return header, nil
}

func isExpandMigration(contents []byte) bool {
	header, err := readMigrationHeader(contents)
	return err == nil && header.expand
}

// migrationStatements splits a no-transaction migration into its statements:
// each ends with a line whose last character is ";". Comment lines and blank
// lines between statements are dropped. Such a migration is plain DDL: no
// dollar quoting (functions and DO blocks belong in a transactional
// migration), and no statement may have a line ending in ";" inside it.
func migrationStatements(contents []byte) ([]string, error) {
	text := string(contents)
	if strings.Contains(text, "$") {
		return nil, errors.New("a no-transaction migration must not use dollar quoting")
	}
	var statements []string
	var current []string
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(current) == 0 && (trimmed == "" || strings.HasPrefix(trimmed, "--")) {
			continue
		}
		current = append(current, line)
		if strings.HasSuffix(trimmed, ";") {
			statements = append(statements, strings.Join(current, "\n"))
			current = nil
		}
	}
	if len(current) != 0 {
		return nil, errors.New("a no-transaction migration's last statement must end with \";\"")
	}
	if len(statements) == 0 {
		return nil, errors.New("a no-transaction migration has no statements")
	}
	return statements, nil
}

// nextContiguousMigrationVersion is the migration-set authority shared by
// loader and tests. It derives the next version from accepted entries instead
// of assigning a Task-specific reserved number.
func nextContiguousMigrationVersion(entries []nodeMigration) (int, error) {
	for index, migration := range entries {
		if migration.version != index+1 {
			return 0, errors.New("node migration versions must be contiguous from 1")
		}
	}
	return len(entries) + 1, nil
}

func initializeNodeLedger(ctx context.Context, connection *pgxpool.Conn, first nodeMigration) error {
	tx, err := connection.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin node migration 1: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, string(first.contents)); err != nil {
		return fmt.Errorf("apply node migration 1: %w", err)
	}
	if err := ensureNodeLedgerColumns(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum,expand) VALUES($1,$2,$3,$4)", first.version, first.name, first.checksum[:], first.expand); err != nil {
		return fmt.Errorf("record node migration 1: %w", err)
	}
	if err := sealNodeLedgerColumns(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit node migration 1: %w", err)
	}
	return nil
}

func upgradeLegacyNodeLedger(ctx context.Context, connection *pgxpool.Conn, migrations []nodeMigration) error {
	if err := ensureNodeLedgerColumns(ctx, connection); err != nil {
		return err
	}
	versions, err := nodeLedgerVersions(ctx, connection)
	if err != nil {
		return err
	}
	if err := validateNodeLedgerVersions(versions, len(migrations)); err != nil {
		return err
	}
	for _, migration := range migrations {
		if _, ok := versions[migration.version]; !ok {
			continue
		}
		var name *string
		var checksum []byte
		if err := connection.QueryRow(ctx, "SELECT name,checksum FROM node_schema_migrations WHERE version=$1", migration.version).Scan(&name, &checksum); err != nil {
			return fmt.Errorf("read node migration %d: %w", migration.version, err)
		}
		if name == nil && checksum == nil {
			if _, err := connection.Exec(ctx, "UPDATE node_schema_migrations SET name=$2,checksum=$3 WHERE version=$1", migration.version, migration.name, migration.checksum[:]); err != nil {
				return fmt.Errorf("backfill node migration %d: %w", migration.version, err)
			}
			continue
		}
		if name == nil || checksum == nil {
			return fmt.Errorf("node migration drift at version %d", migration.version)
		}
	}
	return sealNodeLedgerColumns(ctx, connection)
}

type nodeLedgerExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func ensureNodeLedgerColumns(ctx context.Context, executor nodeLedgerExecutor) error {
	if _, err := executor.Exec(ctx, "ALTER TABLE node_schema_migrations ADD COLUMN IF NOT EXISTS name TEXT"); err != nil {
		return fmt.Errorf("add node migration name: %w", err)
	}
	if _, err := executor.Exec(ctx, "ALTER TABLE node_schema_migrations ADD COLUMN IF NOT EXISTS checksum BYTEA"); err != nil {
		return fmt.Errorf("add node migration checksum: %w", err)
	}
	if _, err := executor.Exec(ctx, "ALTER TABLE node_schema_migrations ADD COLUMN IF NOT EXISTS expand BOOLEAN NOT NULL DEFAULT false"); err != nil {
		return fmt.Errorf("add node migration expand flag: %w", err)
	}
	return nil
}

func sealNodeLedgerColumns(ctx context.Context, executor nodeLedgerExecutor) error {
	if _, err := executor.Exec(ctx, "ALTER TABLE node_schema_migrations ALTER COLUMN name SET NOT NULL"); err != nil {
		return fmt.Errorf("require node migration name: %w", err)
	}
	if _, err := executor.Exec(ctx, "ALTER TABLE node_schema_migrations ALTER COLUMN checksum SET NOT NULL"); err != nil {
		return fmt.Errorf("require node migration checksum: %w", err)
	}
	if _, err := executor.Exec(ctx, "CREATE UNIQUE INDEX IF NOT EXISTS node_schema_migrations_name_unique ON node_schema_migrations(name)"); err != nil {
		return fmt.Errorf("index node migration names: %w", err)
	}
	return nil
}

func nodeLedgerVersions(ctx context.Context, connection *pgxpool.Conn) (map[int]nodeLedgerVersion, error) {
	rows, err := connection.Query(ctx, "SELECT version,expand FROM node_schema_migrations ORDER BY version")
	if err != nil {
		return nil, fmt.Errorf("read node migration ledger: %w", err)
	}
	defer rows.Close()
	versions := map[int]nodeLedgerVersion{}
	for rows.Next() {
		var version int
		var value nodeLedgerVersion
		if err := rows.Scan(&version, &value.expand); err != nil {
			return nil, fmt.Errorf("scan node migration ledger: %w", err)
		}
		versions[version] = value
	}
	return versions, rows.Err()
}

type nodeLedgerVersion struct {
	expand bool
}

// validateNodeLedgerVersions accepts a ledger that matches the binary's head
// exactly or runs ahead of it only through expand-only migrations (schema N and
// N+1). Anything newer that is not marked expand is refused.
func validateNodeLedgerVersions(versions map[int]nodeLedgerVersion, head int) error {
	for version, value := range versions {
		if version > head && !value.expand {
			return errors.New("node database schema is ahead of embedded migrations")
		}
	}
	for version := 1; version <= len(versions); version++ {
		if _, ok := versions[version]; !ok {
			return errors.New("node applied migration history is non-contiguous")
		}
	}
	return nil
}

// checkMigrationTenancy refuses, before any migration is applied, a database
// whose tenants do not fit mode: once the ledger records the tenant migration,
// a single-mode Node refuses hosted tenants and a multi-mode migrator refuses
// an installation tenant (a self-hosted database).
func checkMigrationTenancy(ctx context.Context, connection *pgxpool.Conn, mode tenant.Mode) error {
	var tenancy bool
	if err := connection.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM node_schema_migrations WHERE version = $1)", tenantMigrationVersion).Scan(&tenancy); err != nil {
		return fmt.Errorf("read node migration ledger: %w", err)
	}
	if !tenancy {
		return nil
	}
	var hosted, installation bool
	if err := connection.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM node_tenants WHERE NOT installation), EXISTS (SELECT 1 FROM node_tenants WHERE installation)").Scan(&hosted, &installation); err != nil {
		return fmt.Errorf("read tenant directory: %w", err)
	}
	if mode == tenant.Multi && installation {
		return ErrInstallationDatabase
	}
	if mode != tenant.Multi && hosted {
		return ErrMultiTenantDatabase
	}
	return nil
}

// applyNodeMigrations is the raw runner in single mode: it never creates the
// installation tenant, but sets it in each migration when one exists.
func applyNodeMigrations(ctx context.Context, connection *pgxpool.Conn, migrations []nodeMigration) error {
	return applyNodeMigrationsInMode(ctx, connection, migrations, tenant.Single)
}

func applyNodeMigrationsInMode(ctx context.Context, connection *pgxpool.Conn, migrations []nodeMigration, mode tenant.Mode) error {
	applied, err := readAppliedNodeMigrations(ctx, connection)
	if err != nil {
		return err
	}
	if err := validateNodeAppliedMigrations(applied, migrations); err != nil {
		return err
	}
	lockTimeout := processDatabaseTimeouts().MigrationLock
	for _, migration := range migrations {
		if _, ok := applied[migration.version]; ok {
			continue
		}
		for attempt := 1; ; attempt++ {
			err := applyNodeMigration(ctx, connection, migration, mode, lockTimeout)
			if err == nil {
				break
			}
			if !isLockTimeout(err) || attempt >= migrationLockAttempts {
				if isLockTimeout(err) {
					return fmt.Errorf("node migration %d: gave up after %d lock waits of %s each (a long transaction holds a lock it needs; see the rollout runbook): %w", migration.version, attempt, lockTimeout, err)
				}
				return err
			}
			backoff := migrationLockBackoff << (attempt - 1)
			slog.Warn("node migration waited too long for a lock; retrying", "version", migration.version, "attempt", attempt, "lock_timeout", lockTimeout, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return fmt.Errorf("node migration %d: %w", migration.version, ctx.Err())
			case <-time.After(backoff):
			}
		}
	}
	return validateNodeMigrations(ctx, connection, migrations)
}

// migrationLockAttempts is how often one migration is tried while its lock
// waits time out (55P03), and migrationLockBackoff the wait before the second
// try, doubled before each later one. Tests lower them.
var (
	migrationLockAttempts = 5
	migrationLockBackoff  = time.Second
)

// isLockTimeout reports a lock wait that lock_timeout ended (55P03).
func isLockTimeout(err error) bool {
	var pgError *pgconn.PgError
	return errors.As(err, &pgError) && pgError.Code == "55P03"
}

// restoreMigrationSession gives the migration connection back its pool
// timeouts, or closes it so the pool never hands out an unbounded session.
func restoreMigrationSession(parent context.Context, connection *pgxpool.Conn) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
	defer cancel()
	if _, err := connection.Exec(ctx, "RESET statement_timeout; RESET lock_timeout"); err != nil {
		_ = connection.Conn().Close(ctx)
	}
}

// applyNodeMigration applies one migration and records it in the ledger, with
// every lock wait bounded by lockTimeout (zero: unbounded). A transactional
// migration is one transaction, ledger row included. A no-transaction one
// runs its statements one by one under a session lock_timeout and records
// itself after the last.
func applyNodeMigration(ctx context.Context, connection *pgxpool.Conn, migration nodeMigration, mode tenant.Mode, lockTimeout time.Duration) error {
	if migration.noTransaction {
		return applyNodeMigrationWithoutTransaction(ctx, connection, migration, lockTimeout)
	}
	tx, err := connection.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin node migration %d: %w", migration.version, err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", postgresDuration(lockTimeout)); err != nil {
		return fmt.Errorf("node migration %d: %w", migration.version, err)
	}
	if mode != tenant.Multi {
		if err := setMigrationInstallationTenant(ctx, tx); err != nil {
			return fmt.Errorf("node migration %d: %w", migration.version, err)
		}
	}
	if migration.version == 2 {
		if err := prepareLegacyNodeProjection(ctx, tx); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, string(migration.contents)); err != nil {
		return fmt.Errorf("apply node migration %d: %w", migration.version, err)
	}
	if migration.version == 2 {
		if err := copyLegacyNodeMessageBodies(ctx, tx); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum,expand) VALUES($1,$2,$3,$4)", migration.version, migration.name, migration.checksum[:], migration.expand); err != nil {
		return fmt.Errorf("record node migration %d: %w", migration.version, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit node migration %d: %w", migration.version, err)
	}
	return nil
}

// applyNodeMigrationWithoutTransaction runs a no-transaction migration's
// statements one at a time. It sets no tenant: such a migration is DDL only.
func applyNodeMigrationWithoutTransaction(ctx context.Context, connection *pgxpool.Conn, migration nodeMigration, lockTimeout time.Duration) error {
	statements, err := migrationStatements(migration.contents)
	if err != nil {
		return fmt.Errorf("node migration %d: %w", migration.version, err)
	}
	if _, err := connection.Exec(ctx, "SELECT set_config('lock_timeout', $1, false)", postgresDuration(lockTimeout)); err != nil {
		return fmt.Errorf("node migration %d: %w", migration.version, err)
	}
	defer func() {
		resetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if _, err := connection.Exec(resetCtx, "SET lock_timeout = 0"); err != nil {
			_ = connection.Conn().Close(resetCtx)
		}
	}()
	for index, statement := range statements {
		if _, err := connection.Exec(ctx, statement); err != nil {
			return fmt.Errorf("apply node migration %d statement %d: %w", migration.version, index+1, err)
		}
	}
	if _, err := connection.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum,expand) VALUES($1,$2,$3,$4)", migration.version, migration.name, migration.checksum[:], migration.expand); err != nil {
		return fmt.Errorf("record node migration %d: %w", migration.version, err)
	}
	return nil
}

// setMigrationInstallationTenant sets the installation tenant in a migration
// transaction, transaction-locally, when one exists. A single-mode Node role
// owns the tables under FORCE ROW LEVEL SECURITY (0072), so a data migration
// sees and writes the installation tenant's rows only with the setting. It
// runs only in single mode: the multi-mode migrator bypasses RLS (Migrate
// checks it) and sets no tenant, so a data migration there joins on tenant_id
// and reaches every tenant; a multi-mode Migrate refuses a database that
// holds an installation tenant.
func setMigrationInstallationTenant(ctx context.Context, tx pgx.Tx) error {
	var directory bool
	if err := tx.QueryRow(ctx, "SELECT to_regclass('node_tenants') IS NOT NULL").Scan(&directory); err != nil {
		return fmt.Errorf("find tenant directory: %w", err)
	}
	if !directory {
		return nil
	}
	var installation string
	err := tx.QueryRow(ctx, "SELECT tenant_id::text FROM node_tenants WHERE installation").Scan(&installation)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read installation tenant: %w", err)
	}
	if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", tenantdb.Setting, installation); err != nil {
		return fmt.Errorf("set installation tenant: %w", err)
	}
	return nil
}

func prepareLegacyNodeProjection(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "DELETE FROM node_notification_watermarks"); err != nil {
		return fmt.Errorf("discard unscoped legacy notification watermarks: %w", err)
	}
	if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS node_threads (account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE, id TEXT NOT NULL CHECK(length(id) BETWEEN 1 AND 512), PRIMARY KEY(account_id,id))"); err != nil {
		return fmt.Errorf("create legacy node threads: %w", err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO node_threads(account_id,id) SELECT account_id,thread_id FROM node_messages ON CONFLICT DO NOTHING"); err != nil {
		return fmt.Errorf("backfill legacy node threads: %w", err)
	}
	var invalidMembership bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_memberships AS membership LEFT JOIN node_provider_mailboxes AS provider ON provider.account_id=membership.account_id AND provider.logical_mailbox=membership.logical_mailbox AND provider.provider_mailbox_id=membership.provider_mailbox_id AND provider.epoch=membership.epoch WHERE provider.account_id IS NULL)").Scan(&invalidMembership); err != nil {
		return fmt.Errorf("validate legacy membership providers: %w", err)
	}
	if invalidMembership {
		return errors.New("legacy node memberships reference missing provider mailboxes")
	}
	return nil
}

func copyLegacyNodeMessageBodies(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "INSERT INTO node_message_bodies(account_id,message_id,body) SELECT account_id,id,body FROM node_messages ON CONFLICT(account_id,message_id) DO NOTHING"); err != nil {
		return fmt.Errorf("copy legacy node message bodies: %w", err)
	}
	if _, err := tx.Exec(ctx, "UPDATE node_messages SET body='' WHERE body<>''"); err != nil {
		return fmt.Errorf("clear legacy node message bodies: %w", err)
	}
	return nil
}

type nodeMigrationQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type appliedNodeMigration struct {
	name     string
	checksum []byte
	expand   bool
}

// nodeLedgerIsCurrent reports, without writing, whether the migration ledger
// exists with every column this binary reads. A pre-tenancy binary's ledger
// has no expand column until Migrate adds it, and a fresh database has no
// ledger at all: both are behind.
func nodeLedgerIsCurrent(ctx context.Context, queryer nodeMigrationQueryer) (bool, error) {
	rows, err := queryer.Query(ctx, "SELECT count(*) FROM pg_attribute WHERE attrelid = to_regclass('node_schema_migrations') AND attname IN ('version','name','checksum','expand') AND NOT attisdropped")
	if err != nil {
		return false, fmt.Errorf("read node migration ledger: %w", err)
	}
	defer rows.Close()
	var columns int
	if rows.Next() {
		if err := rows.Scan(&columns); err != nil {
			return false, fmt.Errorf("read node migration ledger: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("read node migration ledger: %w", err)
	}
	return columns == 4, nil
}

func readAppliedNodeMigrations(ctx context.Context, queryer nodeMigrationQueryer) (map[int]appliedNodeMigration, error) {
	rows, err := queryer.Query(ctx, "SELECT version,name,checksum,expand FROM node_schema_migrations ORDER BY version")
	if err != nil {
		return nil, fmt.Errorf("read node migration ledger: %w", err)
	}
	defer rows.Close()
	applied := map[int]appliedNodeMigration{}
	for rows.Next() {
		var version int
		var value appliedNodeMigration
		if err := rows.Scan(&version, &value.name, &value.checksum, &value.expand); err != nil {
			return nil, fmt.Errorf("scan node migration ledger: %w", err)
		}
		applied[version] = value
	}
	return applied, rows.Err()
}

func validateNodeAppliedMigrations(applied map[int]appliedNodeMigration, migrations []nodeMigration) error {
	versions := map[int]nodeLedgerVersion{}
	for version, value := range applied {
		versions[version] = nodeLedgerVersion{expand: value.expand}
	}
	if err := validateNodeLedgerVersions(versions, len(migrations)); err != nil {
		return err
	}
	for version, existing := range applied {
		if version > len(migrations) {
			continue
		}
		expected := migrations[version-1]
		if existing.name != expected.name || !equalNodeBytes(existing.checksum, expected.checksum[:]) {
			return fmt.Errorf("node migration drift at version %d", version)
		}
	}
	return nil
}

// ErrSchemaBehind reports a database this binary has not migrated yet.
var ErrSchemaBehind = errors.New("node database schema is behind this binary; run operations migrate")

func validateNodeMigrations(ctx context.Context, queryer nodeMigrationQueryer, migrations []nodeMigration) error {
	current, err := nodeLedgerIsCurrent(ctx, queryer)
	if err != nil {
		return err
	}
	if !current {
		return ErrSchemaBehind
	}
	applied, err := readAppliedNodeMigrations(ctx, queryer)
	if err != nil {
		return err
	}
	if err := validateNodeAppliedMigrations(applied, migrations); err != nil {
		return err
	}
	if len(applied) < len(migrations) {
		return fmt.Errorf("node schema has %d migration entries; require %d", len(applied), len(migrations))
	}
	return nil
}

func equalNodeBytes(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	var difference byte
	for index := range left {
		difference |= left[index] ^ right[index]
	}
	return difference == 0
}
