package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresRestore invokes the image's supported-major pg_restore directly; it accepts the
// custom archive on stdin, so no dump/archive is ever written to disk.
type PostgresRestore struct {
	URL            string
	Binary         string
	CommandPrefix  []string
	commandFactory func(context.Context, string, ...string) *exec.Cmd
}

// PostgresRestoreStep is a closed, privacy-safe vocabulary for the direct
// pg_restore boundary. It carries no URL, stderr, object name, or SQL detail.
type PostgresRestoreStep string

const (
	PostgresRestoreStepClient       PostgresRestoreStep = "client"
	PostgresRestoreStepConnection   PostgresRestoreStep = "connection"
	PostgresRestoreStepArchiveInput PostgresRestoreStep = "archive-input"
	PostgresRestoreStepSQLExecution PostgresRestoreStep = "sql-execution"
	PostgresRestoreStepProcess      PostgresRestoreStep = "process"
	PostgresRestoreStepContext      PostgresRestoreStep = "context"
)

// PostgresRestoreFailure preserves the existing operational error while
// exposing only a fixed process classification to the restore diagnostics.
type PostgresRestoreFailure struct {
	Step  PostgresRestoreStep
	cause error
}

// restoreGenerationStatement moves the restored database to a generation no timeline had before: one more than the
// backup's, and never below the restore's wall-clock time in milliseconds.
const restoreGenerationStatement = "UPDATE node_restore_generation SET generation = GREATEST(generation + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint)"

func (failure *PostgresRestoreFailure) Error() string {
	if failure == nil || failure.cause == nil {
		return "PostgreSQL restore failed"
	}
	return failure.cause.Error()
}

func (failure *PostgresRestoreFailure) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.cause
}

func wrapPostgresRestoreFailure(step PostgresRestoreStep, cause error) error {
	if cause == nil {
		cause = errors.New("PostgreSQL restore failed")
	}
	return &PostgresRestoreFailure{Step: step, cause: cause}
}

func classifyPostgresRestoreRunFailure(ctx context.Context, runErr error, stderr []byte) PostgresRestoreStep {
	if ctx == nil || ctx.Err() != nil || errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
		return PostgresRestoreStepContext
	}
	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) || exitErr.ProcessState == nil {
		return PostgresRestoreStepProcess
	}
	if !exitErr.ProcessState.Exited() || exitErr.ProcessState.ExitCode() < 0 {
		return PostgresRestoreStepProcess
	}
	for _, line := range strings.Split(strings.ToLower(string(stderr)), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "pg_restore: error:") {
			continue
		}
		for _, marker := range []string{
			"pg_restore: error: connection to server",
			"pg_restore: error: could not connect",
			"pg_restore: error: connection refused",
			"pg_restore: error: password authentication failed",
			"pg_restore: error: no pg_hba.conf entry",
		} {
			if strings.HasPrefix(line, marker) {
				return PostgresRestoreStepConnection
			}
		}
		for _, marker := range []string{
			"pg_restore: error: input file",
			"pg_restore: error: could not read from input file",
			"pg_restore: error: did not find magic string",
			"pg_restore: error: unsupported version",
			"pg_restore: error: archive",
		} {
			if strings.HasPrefix(line, marker) {
				return PostgresRestoreStepArchiveInput
			}
		}
		return PostgresRestoreStepSQLExecution
	}
	return PostgresRestoreStepSQLExecution
}

func (restore PostgresRestore) Restore(ctx context.Context, source io.Reader) error {
	if ctx == nil || source == nil {
		return wrapPostgresRestoreFailure(PostgresRestoreStepContext, errors.New("PostgreSQL restore is unavailable"))
	}
	authority, err := newPostgresAuthority(restore.URL, restore.CommandPrefix)
	if err != nil {
		return wrapPostgresRestoreFailure(PostgresRestoreStepContext, errors.New("PostgreSQL restore URL is invalid"))
	}
	binary := restore.Binary
	if binary == "" {
		binary = "pg_restore"
	}
	version, err := authority.command(ctx, restore.commandFactory, binary, "--version")
	if err != nil {
		return wrapPostgresRestoreFailure(PostgresRestoreStepClient, errors.New("PostgreSQL restore binary is invalid"))
	}
	versionOutput := &boundedCollector{remaining: postgresVersionOutputLimit}
	version.Env, version.Stdout, version.Stderr = authority.childEnv(false), versionOutput, &boundedDiscard{remaining: postgresStderrLimit}
	versionErr := version.Run()
	if ctx.Err() != nil {
		return wrapPostgresRestoreFailure(PostgresRestoreStepContext, fmt.Errorf("PostgreSQL restore client major is not %d", SupportedPostgreSQLMajor))
	}
	if versionErr != nil || versionOutput.exceeded || !postgresClientVersionMatches("pg_restore", versionOutput.Bytes()) {
		return wrapPostgresRestoreFailure(PostgresRestoreStepClient, fmt.Errorf("PostgreSQL restore client major is not %d", SupportedPostgreSQLMajor))
	}
	command, err := authority.command(ctx, restore.commandFactory, binary, "--exit-on-error", "--single-transaction", "--no-owner", "--no-privileges", "--dbname="+authority.commandURL.String())
	if err != nil {
		return wrapPostgresRestoreFailure(PostgresRestoreStepContext, errors.New("PostgreSQL restore binary is invalid"))
	}
	restoreStderr := &boundedCollector{remaining: postgresStderrLimit}
	command.Env, command.Stdin, command.Stderr = authority.childEnv(true), source, restoreStderr
	if err := command.Run(); err != nil {
		step := classifyPostgresRestoreRunFailure(ctx, err, restoreStderr.Bytes())
		return wrapPostgresRestoreFailure(step, fmt.Errorf("pg_restore %d failed: %w", SupportedPostgreSQLMajor, err))
	}
	return nil
}

// PostgresDatabaseStage couples one opaque created database to the direct
// restore runner. Its verifier must compare the complete migration ledger,
// not merely a maximum version.
type PostgresDatabaseStage struct {
	StageID         string
	Runner          PostgresRestore
	ValidateLedger  func(context.Context, SchemaAuthority) error
	CleanupStage    func(context.Context) error
	GrantNodeAccess func(context.Context) error
}

func (stage PostgresDatabaseStage) ID() string { return stage.StageID }
func (stage PostgresDatabaseStage) Restore(ctx context.Context, source io.Reader) error {
	return stage.Runner.Restore(ctx, source)
}
func (stage PostgresDatabaseStage) Validate(ctx context.Context, authority SchemaAuthority) error {
	if stage.ValidateLedger == nil {
		return errors.New("PostgreSQL restore ledger validator is unavailable")
	}
	if err := stage.ValidateLedger(ctx, authority); err != nil {
		return err
	}
	if stage.GrantNodeAccess != nil {
		if err := stage.GrantNodeAccess(ctx); err != nil {
			return errors.New("PostgreSQL restore object grants are unavailable")
		}
	}
	return nil
}
func (stage PostgresDatabaseStage) Cleanup(ctx context.Context) error {
	if stage.CleanupStage == nil {
		return errors.New("PostgreSQL restore cleanup is unavailable")
	}
	return stage.CleanupStage(ctx)
}

// postgresAdminExecutor is deliberately small so database creation and forced
// cleanup have deterministic owners without exposing connection strings in
// command arguments or tests.
type postgresAdminExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Close()
}

// postgresPinnedExecutor is the narrow test/production seam for reserving one
// backend session. Session-scoped advisory locks must never be acquired on a
// pool and then released by a different pool checkout.
type postgresPinnedExecutor interface {
	Acquire(context.Context) (postgresAdminExecutor, error)
}

type postgresRowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type postgresTxBeginner interface {
	Begin(context.Context) (pgx.Tx, error)
}

type postgresAdminExecutorFunc func(context.Context, string, ...any) (pgconn.CommandTag, error)

func (fn postgresAdminExecutorFunc) Exec(ctx context.Context, query string, arguments ...any) (pgconn.CommandTag, error) {
	return fn(ctx, query, arguments...)
}
func (postgresAdminExecutorFunc) Close() {}

func openPostgresAdmin(ctx context.Context, value string) (postgresAdminExecutor, error) {
	return pgxpool.New(ctx, value)
}

func pinPostgresSession(ctx context.Context, owner postgresAdminExecutor) (postgresAdminExecutor, func(), error) {
	if owner == nil {
		return nil, nil, errors.New("PostgreSQL session is unavailable")
	}
	if pinned, ok := owner.(postgresPinnedExecutor); ok {
		session, err := pinned.Acquire(ctx)
		if err != nil || session == nil {
			return nil, nil, errors.New("PostgreSQL session is unavailable")
		}
		return session, session.Close, nil
	}
	if pool, ok := owner.(*pgxpool.Pool); ok {
		connection, err := pool.Acquire(ctx)
		if err != nil {
			return nil, nil, errors.New("PostgreSQL session is unavailable")
		}
		return pgxPoolConnectionExecutor{connection}, connection.Release, nil
	}
	// Deterministic single-session fakes and direct connections already own
	// their session; retaining the owner preserves backwards-compatible tests.
	return owner, func() {}, nil
}

type pgxPoolConnectionExecutor struct{ connection *pgxpool.Conn }

func (executor pgxPoolConnectionExecutor) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	return executor.connection.Exec(ctx, query, args...)
}
func (executor pgxPoolConnectionExecutor) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	return executor.connection.QueryRow(ctx, query, args...)
}
func (executor pgxPoolConnectionExecutor) Begin(ctx context.Context) (pgx.Tx, error) {
	return executor.connection.Begin(ctx)
}
func (executor pgxPoolConnectionExecutor) Close() { executor.connection.Release() }

// PostgresStageFactory creates a new opaque PostgreSQL database for every
// Prepare. The caller supplies distinct maintenance and node-role URLs; neither
// URL nor its password is persisted in the restore journal. The full validated
// URLs remain private to pgx; the direct restore child receives its password
// only through PGPASSWORD.
type PostgresStageFactory struct {
	AdminURL, StageURL string
	NodeURL            string
	// NodeRole is granted CONNECT on each opaque restore database. It is
	// intentionally separate from the stage role, which owns and restores the
	// database, and from the admin role, which creates and drops it.
	NodeRole      string
	Binary        string
	CommandPrefix []string
	// PurgeDatabaseStepHook is a deterministic crash-injection seam used by
	// tests. Production leaves it nil; a hook error means the caller must
	// replay the idempotent reset from its durable action state.
	PurgeDatabaseStepHook func(index int, query string) error
	adminOpen             func(context.Context, string) (postgresAdminExecutor, error)
}

func (factory PostgresStageFactory) configuration() (admin, stage postgresAuthority, stageUser string, err error) {
	admin, err = newPostgresAuthority(factory.AdminURL, factory.CommandPrefix)
	if err != nil {
		return postgresAuthority{}, postgresAuthority{}, "", errors.New("PostgreSQL restore admin URL is invalid")
	}
	stage, err = newPostgresAuthority(factory.StageURL, factory.CommandPrefix)
	if err != nil {
		return postgresAuthority{}, postgresAuthority{}, "", errors.New("PostgreSQL restore stage URL is invalid")
	}
	nodeRole := factory.NodeRole
	if nodeRole == "" {
		nodeRole = "plainpost_sync_node"
	}
	if admin.commandURL.User.Username() == stage.commandURL.User.Username() || admin.commandURL.User.Username() == nodeRole || stage.commandURL.User.Username() == nodeRole || !validPostgresRole(nodeRole) || !admin.sameCluster(stage) {
		return postgresAuthority{}, postgresAuthority{}, "", errors.New("PostgreSQL restore roles are invalid")
	}
	return admin, stage, stage.commandURL.User.Username(), nil
}

func postgresStageURL(value, database string) (string, error) {
	authority, err := newPostgresAuthority(value, nil)
	if err != nil {
		return "", errors.New("PostgreSQL restore stage URL is invalid")
	}
	stageURL, err := authority.stageURL(database)
	if err != nil {
		return "", errors.New("PostgreSQL restore stage URL is invalid")
	}
	return stageURL, nil
}

// StageURL derives the private connection URL for one validated restore stage.
// It is used by the command assembler's verifier without exposing authority
// internals or allowing caller-selected database names.
func (factory PostgresStageFactory) ConnectionURL(database string) (string, error) {
	return postgresStageURL(factory.StageURL, database)
}

func (factory PostgresStageFactory) openAdmin(ctx context.Context, value string) (postgresAdminExecutor, error) {
	if factory.adminOpen != nil {
		return factory.adminOpen(ctx, value)
	}
	return openPostgresAdmin(ctx, value)
}

func forceDropPostgresStage(ctx context.Context, executor postgresAdminExecutor, id, adminUser, stageUser string) error {
	if executor == nil || !validPostgresStageID(id) || !validPostgresRole(adminUser) || !validPostgresRole(stageUser) {
		return errors.New("PostgreSQL restore stage identity is invalid")
	}
	session, release, err := pinPostgresSession(ctx, executor)
	if err != nil {
		return err
	}
	defer release()
	querier, ok := session.(postgresRowQuerier)
	if !ok {
		return errors.New("PostgreSQL restore stage owner is unavailable")
	}
	var owner string
	err = querier.QueryRow(ctx, "SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname=$1", id).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		owner = adminUser
	} else if err != nil {
		return err
	}
	roleChanged := false
	switch owner {
	case stageUser:
		if _, err := session.Exec(ctx, "SET ROLE "+pgx.Identifier{stageUser}.Sanitize()); err != nil {
			return err
		}
		roleChanged = true
	case adminUser:
		// The maintenance role already owns activated databases.
	default:
		return errors.New("PostgreSQL restore stage owner is invalid")
	}
	_, dropErr := session.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{id}.Sanitize()+" WITH (FORCE)")
	if roleChanged {
		_, resetErr := session.Exec(ctx, "RESET ROLE")
		if resetErr != nil {
			return resetErr
		}
	}
	return dropErr
}

func (factory PostgresStageFactory) Create(ctx context.Context, id string) (DatabaseStage, error) {
	if ctx == nil || ctx.Err() != nil || !validPostgresStageID(id) {
		return nil, errors.New("PostgreSQL restore stage is unavailable")
	}
	admin, stage, stageUser, err := factory.configuration()
	if err != nil {
		return nil, err
	}
	stageConnectionURL, err := stage.stageURL(id)
	if err != nil {
		return nil, err
	}
	pool, err := factory.openAdmin(ctx, admin.connectionURL.String())
	if err != nil {
		return nil, errors.New("open PostgreSQL restore administration connection")
	}
	defer pool.Close()
	database := pgx.Identifier{id}.Sanitize()
	if _, err := pool.Exec(ctx, "CREATE DATABASE "+database+" OWNER "+pgx.Identifier{stageUser}.Sanitize()); err != nil {
		// CREATE DATABASE is atomic in PostgreSQL, but a transport failure can
		// make its outcome unknown. The generated opaque namespace is owned by
		// this operation, so force cleanup before reporting the failed create.
		_ = forceDropPostgresStage(ctx, pool, id, admin.commandURL.User.Username(), stageUser)
		return nil, errors.New("create PostgreSQL restore stage")
	}
	nodeRole := factory.NodeRole
	if nodeRole == "" {
		nodeRole = "plainpost_sync_node"
	}
	// PostgreSQL grants CONNECT to PUBLIC by default. Remove that broad
	// default and grant the ordinary Node role only the restored database
	// connection it needs for post-recovery assembly.
	if _, err := pool.Exec(ctx, "REVOKE CONNECT ON DATABASE "+database+" FROM PUBLIC"); err != nil {
		_ = forceDropPostgresStage(ctx, pool, id, admin.commandURL.User.Username(), stageUser)
		return nil, errors.New("restrict PostgreSQL restore stage access")
	}
	if _, err := pool.Exec(ctx, "GRANT CONNECT ON DATABASE "+database+" TO "+pgx.Identifier{nodeRole}.Sanitize()); err != nil {
		_ = forceDropPostgresStage(ctx, pool, id, admin.commandURL.User.Username(), stageUser)
		return nil, errors.New("grant PostgreSQL restore stage access")
	}
	if _, err := pool.Exec(ctx, "GRANT CONNECT ON DATABASE "+database+" TO "+pgx.Identifier{stageUser}.Sanitize()); err != nil {
		_ = forceDropPostgresStage(ctx, pool, id, admin.commandURL.User.Username(), stageUser)
		return nil, errors.New("grant PostgreSQL restore stage access")
	}
	if _, err := pool.Exec(ctx, "GRANT CONNECT ON DATABASE "+database+" TO "+pgx.Identifier{admin.commandURL.User.Username()}.Sanitize()); err != nil {
		_ = forceDropPostgresStage(ctx, pool, id, admin.commandURL.User.Username(), stageUser)
		return nil, errors.New("grant PostgreSQL restore administration access")
	}
	// pg_restore runs as the stage owner, while the ordinary Node role gets
	// only the privileges it needs after activation. Revoke PUBLIC defaults
	// first, then grant the exact schema/object classes. Node-role default ACLs
	// are installed during activation through the restore-admin authority.
	privileges := []string{
		"GRANT USAGE ON SCHEMA public TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON ALL TABLES IN SCHEMA public TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA public TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO " + pgx.Identifier{nodeRole}.Sanitize(),
	}
	grantNodeAccess := func(ctx context.Context) error {
		grantPool, err := factory.openAdmin(ctx, stageConnectionURL)
		if err != nil {
			return err
		}
		defer grantPool.Close()
		for _, query := range privileges {
			if _, err := grantPool.Exec(ctx, query); err != nil {
				return err
			}
		}
		return nil
	}
	return PostgresDatabaseStage{StageID: id, Runner: PostgresRestore{URL: stageConnectionURL, Binary: factory.Binary, CommandPrefix: append([]string(nil), factory.CommandPrefix...)}, ValidateLedger: func(ctx context.Context, authority SchemaAuthority) error {
		return ValidatePostgresMigrationAuthority(ctx, stageConnectionURL, authority)
	}, CleanupStage: func(ctx context.Context) error {
		return factory.Cleanup(ctx, id)
	}, GrantNodeAccess: grantNodeAccess}, nil
}

func validPostgresRole(value string) bool {
	if value == "" || len(value) > 63 {
		return false
	}
	for index, character := range value {
		if !((character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (index > 0 && character >= '0' && character <= '9') || (index > 0 && character == '_')) {
			return false
		}
	}
	return true
}

func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
func (factory PostgresStageFactory) Verify(ctx context.Context, id string, authority SchemaAuthority) error {
	if ctx == nil || ctx.Err() != nil || !validPostgresStageID(id) || !validAuthority(authority) {
		return errors.New("PostgreSQL restore stage identity is invalid")
	}
	_, stage, _, err := factory.configuration()
	if err != nil {
		return err
	}
	stageConnectionURL, err := stage.stageURL(id)
	if err != nil {
		return err
	}
	return ValidatePostgresMigrationAuthority(ctx, stageConnectionURL, authority)
}

func (factory PostgresStageFactory) VerifyActive(ctx context.Context, id string, authority SchemaAuthority) error {
	if ctx == nil || ctx.Err() != nil || !validPostgresStageID(id) || factory.NodeURL == "" {
		return errors.New("PostgreSQL active restore authority is unavailable")
	}
	authorityURL, err := postgresNodeStageURL(factory.NodeURL, id)
	if err != nil {
		return err
	}
	if err := ValidatePostgresMigrationAuthority(ctx, authorityURL, authority); err != nil {
		return err
	}
	nodeRole := factory.NodeRole
	if nodeRole == "" {
		nodeRole = "plainpost_sync_node"
	}
	admin, _, stageRole, err := factory.configuration()
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, authorityURL)
	if err != nil {
		return errors.New("open PostgreSQL active restore authority")
	}
	defer pool.Close()
	var databaseOwner string
	adminRole := admin.commandURL.User.Username()
	if err := pool.QueryRow(ctx, "SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname=current_database()").Scan(&databaseOwner); err != nil || databaseOwner != adminRole {
		return errors.New("active restore database ownership is not retained by restore admin")
	}
	var stageConnect bool
	if err := pool.QueryRow(ctx, "SELECT has_database_privilege($1,current_database(),'CONNECT')", stageRole).Scan(&stageConnect); err != nil || stageConnect {
		return errors.New("active restore stage access remains enabled")
	}
	var relationOwnersMatch bool
	if err := pool.QueryRow(ctx, `SELECT COALESCE(bool_and(pg_get_userbyid(c.relowner) = $1), TRUE)
		FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
	        WHERE n.nspname='public' AND c.relkind IN ('r','p','S','f')`, nodeRole).Scan(&relationOwnersMatch); err != nil || !relationOwnersMatch {
		return errors.New("active restore relation ownership is not transferred to runtime node")
	}
	var functionOwnersMatch bool
	if err := pool.QueryRow(ctx, `SELECT COALESCE(bool_and(pg_get_userbyid(p.proowner) = $1), TRUE)
	        FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='public'`, nodeRole).Scan(&functionOwnersMatch); err != nil || !functionOwnersMatch {
		return errors.New("active restore function ownership is not transferred to runtime node")
	}
	return nil
}

func postgresNodeStageURL(raw, database string) (string, error) {
	authority, err := newPostgresAuthority(raw, nil)
	if err != nil || !validPostgresStageID(database) {
		return "", errors.New("PostgreSQL active restore URL is invalid")
	}
	// VerifyActive opens this URL through pgx, not through a child PostgreSQL
	// client. Keep the private password-bearing connection authority here;
	// commandURL intentionally strips credentials for subprocess arguments.
	u := authority.connectionURL
	u.Path = "/" + database
	u.RawPath = ""
	return u.String(), nil
}

// Activate retains database ownership with the dedicated restore-admin role,
// transfers restored schema/object ownership to the runtime Node role, and
// removes restore-stage access. Restore-admin is a member of the Node role so
// it can assume that role while changing Node-owned default privileges; the
// runtime role is never a member of restore-admin and never owns a database.
// It is intentionally performed through the maintenance authority, never via
// a connection to the database being activated; replay is therefore safe even
// when the previous process died after the reference switch.
func (factory PostgresStageFactory) Activate(ctx context.Context, id string) error {
	if ctx == nil || ctx.Err() != nil || !validPostgresStageID(id) {
		return errors.New("PostgreSQL restore activation is unavailable")
	}
	admin, _, stageUser, err := factory.configuration()
	if err != nil {
		return err
	}
	nodeRole := factory.NodeRole
	if nodeRole == "" {
		nodeRole = "plainpost_sync_node"
	}
	adminRole := admin.commandURL.User.Username()
	executor, err := factory.openAdmin(ctx, admin.connectionURL.String())
	if err != nil {
		return errors.New("open PostgreSQL restore activation authority")
	}
	defer executor.Close()
	database := pgx.Identifier{id}.Sanitize()
	// Transfer every object and schema/default-privilege authority while the
	// stage role is still usable. The admin assumes the Node role for the
	// Node-owned default ACL changes, then resets to the database owner before
	// revoking stage access and verifying the handoff.
	adminDatabaseURL, err := admin.stageURL(id)
	if err != nil {
		return err
	}
	databaseOwner, err := factory.openAdmin(ctx, adminDatabaseURL)
	if err != nil {
		return errors.New("open PostgreSQL restore ownership authority")
	}
	databaseExecutor, releaseDatabaseSession, err := pinPostgresSession(ctx, databaseOwner)
	if err != nil {
		databaseOwner.Close()
		return errors.New("open PostgreSQL restore ownership authority")
	}
	defer func() {
		releaseDatabaseSession()
		databaseOwner.Close()
	}()
	for _, query := range []string{
		// REASSIGN OWNED requires the target role to have CREATE on each
		// containing schema. The restored archive may have removed PUBLIC
		// CREATE, so establish the narrow target capability before transfer.
		"SET ROLE " + pgx.Identifier{stageUser}.Sanitize(),
		"GRANT USAGE, CREATE ON SCHEMA public TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"RESET ROLE",
		"REASSIGN OWNED BY " + pgx.Identifier{stageUser}.Sanitize() + " TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER SCHEMA public OWNER TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"SET ROLE " + pgx.Identifier{nodeRole}.Sanitize(),
		// This data is older than whatever a recovery key did since: the recovery routes wait
		// until a member device confirms the head. The generation also tells devices their cursors
		// are from another timeline (NA-3, issue #84), so it must never repeat: restoring a backup
		// older than the last restore would count up to a generation already seen. It counts up
		// and is at least the restore's time in milliseconds, so each restore's is new.
		restoreGenerationStatement,
		"GRANT USAGE ON SCHEMA public TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON ALL TABLES IN SCHEMA public TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA public TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON TABLES TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " IN SCHEMA public GRANT USAGE, SELECT, UPDATE ON SEQUENCES TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"RESET ROLE",
		"REVOKE CONNECT ON DATABASE " + database + " FROM " + pgx.Identifier{stageUser}.Sanitize(),
		"REVOKE USAGE ON SCHEMA public FROM " + pgx.Identifier{stageUser}.Sanitize(),
		"REVOKE ALL PRIVILEGES ON ALL TABLES IN SCHEMA public FROM " + pgx.Identifier{stageUser}.Sanitize(),
		"REVOKE ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA public FROM " + pgx.Identifier{stageUser}.Sanitize(),
		"REVOKE ALL PRIVILEGES ON ALL FUNCTIONS IN SCHEMA public FROM " + pgx.Identifier{stageUser}.Sanitize(),
	} {
		if _, err := databaseExecutor.Exec(ctx, query); err != nil {
			return errors.New("transfer PostgreSQL restore object ownership")
		}
	}
	databaseQuerier, ok := databaseExecutor.(postgresRowQuerier)
	if !ok {
		return errors.New("verify PostgreSQL restore object ownership")
	}
	var schemaOwner string
	if err := databaseQuerier.QueryRow(ctx, "SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname='public'").Scan(&schemaOwner); err != nil || schemaOwner != nodeRole {
		return errors.New("verify PostgreSQL restore object ownership")
	}
	var relationOwnersMatch bool
	if err := databaseQuerier.QueryRow(ctx, `SELECT COALESCE(bool_and(pg_get_userbyid(c.relowner) = $1), TRUE)
	        FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
	        WHERE n.nspname='public' AND c.relkind IN ('r','p','S','f')`, nodeRole).Scan(&relationOwnersMatch); err != nil || !relationOwnersMatch {
		return errors.New("verify PostgreSQL restore relation ownership")
	}
	var functionOwnersMatch bool
	if err := databaseQuerier.QueryRow(ctx, `SELECT COALESCE(bool_and(pg_get_userbyid(p.proowner) = $1), TRUE)
	        FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='public'`, nodeRole).Scan(&functionOwnersMatch); err != nil || !functionOwnersMatch {
		return errors.New("verify PostgreSQL restore function ownership")
	}
	// The database was created under the stage role. Retain the maintenance
	// owner explicitly; the runtime Node role must not own a database.
	if _, err := executor.Exec(ctx, "ALTER DATABASE "+database+" OWNER TO "+pgx.Identifier{adminRole}.Sanitize()); err != nil {
		return errors.New("retain PostgreSQL restore database ownership")
	}
	querier, ok := executor.(postgresRowQuerier)
	if !ok {
		return errors.New("verify PostgreSQL restore database ownership")
	}
	var owner string
	if err := querier.QueryRow(ctx, "SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname=$1", id).Scan(&owner); err != nil || owner != adminRole {
		return errors.New("verify PostgreSQL restore database ownership")
	}
	if _, err := executor.Exec(ctx, "REVOKE CONNECT ON DATABASE "+database+" FROM "+pgx.Identifier{stageUser}.Sanitize()); err != nil {
		return errors.New("revoke PostgreSQL restore maintenance access")
	}
	if _, err := executor.Exec(ctx, "GRANT CONNECT ON DATABASE "+database+" TO "+pgx.Identifier{nodeRole}.Sanitize()); err != nil {
		return errors.New("grant PostgreSQL restore runtime access")
	}
	return nil
}

// Cleanup removes only a generated opaque restore database. It is idempotent
// and intentionally independent of a successfully returned DatabaseStage, so
// journal recovery can clean an uncertain Create outcome.
func (factory PostgresStageFactory) Cleanup(ctx context.Context, id string) error {
	if ctx == nil || ctx.Err() != nil || !validPostgresStageID(id) {
		return errors.New("PostgreSQL restore stage identity is invalid")
	}
	admin, _, stageUser, err := factory.configuration()
	if err != nil {
		return err
	}
	executor, err := factory.openAdmin(ctx, admin.connectionURL.String())
	if err != nil {
		return errors.New("open PostgreSQL restore administration connection")
	}
	defer executor.Close()
	if err := forceDropPostgresStage(ctx, executor, id, admin.commandURL.User.Username(), stageUser); err != nil {
		return errors.New("drop PostgreSQL restore stage")
	}
	return nil
}

// PurgeDatabase clears the exact fixed production database while retaining its
// database identity. The caller supplies that identity from the authenticated
// registry; no active alias or operator-selected path is accepted.
func (factory PostgresStageFactory) PurgeDatabase(ctx context.Context, database string) error {
	return factory.purgeFixedDatabase(ctx, database, false)
}

func (factory PostgresStageFactory) purgeFixedDatabase(ctx context.Context, database string, verify bool) error {
	if ctx == nil || ctx.Err() != nil || !validPostgresRole(database) || database == "active" {
		return errors.New("PostgreSQL fixed database identity is invalid")
	}
	admin, _, stageUser, err := factory.configuration()
	if err != nil {
		return err
	}
	databaseURL, err := admin.databaseURL(database)
	if err != nil {
		return err
	}
	owner, err := factory.openAdmin(ctx, databaseURL)
	if err != nil {
		return errors.New("open PostgreSQL fixed database purge authority")
	}
	defer owner.Close()
	executor, release, err := pinPostgresSession(ctx, owner)
	if err != nil {
		return errors.New("open PostgreSQL fixed database purge authority")
	}
	defer release()
	adminRole := admin.commandURL.User.Username()
	nodeRole := factory.NodeRole
	if nodeRole == "" {
		nodeRole = "plainpost_sync_node"
	}
	quotedDatabase := pgx.Identifier{database}.Sanitize()
	queries := fixedDatabaseResetQueries(adminRole, nodeRole, stageUser, quotedDatabase)
	defer executor.Exec(ctx, "SELECT pg_advisory_unlock(hashtextextended('Plainpost.SyncNodeFixedDatabaseReset.v1', 0))")
	for index, query := range queries {
		if _, err := executor.Exec(ctx, query); err != nil {
			return errors.New("purge PostgreSQL fixed database")
		}
		if factory.PurgeDatabaseStepHook != nil {
			if err := factory.PurgeDatabaseStepHook(index, query); err != nil {
				return errors.New("purge PostgreSQL fixed database")
			}
		}
	}
	if verify {
		if err := factory.verifyFixedDatabaseSession(ctx, executor, adminRole, nodeRole, stageUser); err != nil {
			return err
		}
	}
	return nil
}

// fixedDatabaseResetQueries is the complete, replay-safe reset program. Keep
// every statement in this returned slice so crash injection and recovery can
// cover the actual program rather than a guessed prefix of it.
func fixedDatabaseResetQueries(adminRole, nodeRole, stageUser, quotedDatabase string) []string {
	return []string{
		"SELECT pg_advisory_lock(hashtextextended('Plainpost.SyncNodeFixedDatabaseReset.v1', 0))",
		// Extensions and large objects are database-global metadata/data and
		// are not removed by dropping one schema.
		"DO $$ DECLARE extension_name text; BEGIN FOR extension_name IN SELECT extname FROM pg_extension WHERE extname <> 'plpgsql' LOOP EXECUTE format('DROP EXTENSION IF EXISTS %I CASCADE', extension_name); END LOOP; END $$",
		"DO $$ DECLARE large_object oid; BEGIN FOR large_object IN SELECT oid FROM pg_largeobject_metadata LOOP PERFORM lo_unlink(large_object); END LOOP; END $$",
		// Drop every user schema, not only public. System schemas are owned by
		// PostgreSQL and are intentionally outside the managed baseline.
		"DO $$ DECLARE schema_name text; BEGIN FOR schema_name IN SELECT nspname FROM pg_namespace WHERE nspname <> 'public' AND nspname <> 'information_schema' AND nspname NOT LIKE 'pg_%' LOOP EXECUTE format('DROP SCHEMA IF EXISTS %I CASCADE', schema_name); END LOOP; END $$",
		"DROP SCHEMA IF EXISTS public CASCADE",
		"CREATE SCHEMA IF NOT EXISTS public",
		"ALTER SCHEMA public OWNER TO " + pgx.Identifier{adminRole}.Sanitize(),
		"REVOKE ALL ON SCHEMA public FROM PUBLIC",
		"REVOKE ALL PRIVILEGES ON DATABASE " + quotedDatabase + " FROM PUBLIC",
		"REVOKE ALL PRIVILEGES ON DATABASE " + quotedDatabase + " FROM " + pgx.Identifier{nodeRole}.Sanitize(),
		// A restored database can carry explicit CONNECT grants for arbitrary
		// roles. Revoke every database ACL entry except the two roles in the
		// production baseline before granting their exact access below.
		"DO $$ DECLARE role_name text; BEGIN FOR role_name IN SELECT r.rolname FROM pg_database d CROSS JOIN LATERAL aclexplode(COALESCE(d.datacl, acldefault('d', d.datdba))) x JOIN pg_roles r ON r.oid=x.grantee WHERE d.datname=current_database() AND r.rolname NOT IN (" + quoteLiteral(adminRole) + "," + quoteLiteral(nodeRole) + ") LOOP EXECUTE format('REVOKE ALL PRIVILEGES ON DATABASE %I FROM %I', current_database(), role_name); END LOOP; END $$",
		"GRANT USAGE, CREATE ON SCHEMA public TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"REVOKE ALL ON SCHEMA public FROM " + pgx.Identifier{stageUser}.Sanitize(),
		"SET ROLE " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " IN SCHEMA public REVOKE ALL ON TABLES FROM PUBLIC",
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " IN SCHEMA public REVOKE ALL ON TABLES FROM " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " IN SCHEMA public REVOKE ALL ON SEQUENCES FROM PUBLIC",
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " IN SCHEMA public REVOKE ALL ON SEQUENCES FROM " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " IN SCHEMA public REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC",
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " IN SCHEMA public REVOKE ALL ON FUNCTIONS FROM " + pgx.Identifier{nodeRole}.Sanitize(),
		"DO $$ DECLARE item record; object_kind text; schema_clause text; grantee_name text; BEGIN FOR item IN SELECT owner.rolname AS owner_name, CASE d.defaclobjtype WHEN 'r' THEN 'TABLES' WHEN 'S' THEN 'SEQUENCES' WHEN 'f' THEN 'FUNCTIONS' WHEN 'T' THEN 'TYPES' WHEN 'n' THEN 'SCHEMAS' END AS object_kind, n.nspname AS schema_name, CASE WHEN x.grantee = 0 THEN 'PUBLIC' ELSE grantee.rolname END AS grantee_name FROM pg_default_acl d JOIN pg_roles owner ON owner.oid = d.defaclrole LEFT JOIN pg_namespace n ON n.oid = d.defaclnamespace CROSS JOIN LATERAL aclexplode(d.defaclacl) x LEFT JOIN pg_roles grantee ON grantee.oid = x.grantee WHERE owner.rolname = " + quoteLiteral(nodeRole) + " AND (d.defaclnamespace = 0 OR n.nspname = 'public') LOOP schema_clause := CASE WHEN item.schema_name IS NULL THEN '' ELSE format(' IN SCHEMA %I', item.schema_name) END; EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I%s REVOKE ALL ON %s FROM %s', item.owner_name, schema_clause, item.object_kind, CASE WHEN item.grantee_name = 'PUBLIC' THEN 'PUBLIC' ELSE format('%I', item.grantee_name) END); END LOOP; END $$",
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON TABLES TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " GRANT USAGE, SELECT, UPDATE ON SEQUENCES TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " GRANT EXECUTE ON FUNCTIONS TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{nodeRole}.Sanitize() + " REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC",
		"RESET ROLE",
		// Revoke every existing global and public-schema default ACL grantee for
		// each owner role/object type before installing the exact baseline. This
		// includes stale roles that are not part of the normal role topology.
		"DO $$ DECLARE item record; object_kind text; schema_clause text; grantee_name text; BEGIN FOR item IN SELECT owner.rolname AS owner_name, CASE d.defaclobjtype WHEN 'r' THEN 'TABLES' WHEN 'S' THEN 'SEQUENCES' WHEN 'f' THEN 'FUNCTIONS' WHEN 'T' THEN 'TYPES' WHEN 'n' THEN 'SCHEMAS' END AS object_kind, n.nspname AS schema_name, CASE WHEN x.grantee = 0 THEN 'PUBLIC' ELSE grantee.rolname END AS grantee_name FROM pg_default_acl d JOIN pg_roles owner ON owner.oid = d.defaclrole LEFT JOIN pg_namespace n ON n.oid = d.defaclnamespace CROSS JOIN LATERAL aclexplode(d.defaclacl) x LEFT JOIN pg_roles grantee ON grantee.oid = x.grantee WHERE owner.rolname IN (" + quoteLiteral(adminRole) + "," + quoteLiteral(stageUser) + ") AND (d.defaclnamespace = 0 OR n.nspname = 'public') LOOP schema_clause := CASE WHEN item.schema_name IS NULL THEN '' ELSE format(' IN SCHEMA %I', item.schema_name) END; EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I%s REVOKE ALL ON %s FROM %s', item.owner_name, schema_clause, item.object_kind, CASE WHEN item.grantee_name = 'PUBLIC' THEN 'PUBLIC' ELSE format('%I', item.grantee_name) END); END LOOP; END $$",
		// Global defaults are part of the authority boundary: a future schema
		// must not inherit a stale PUBLIC ACL or lose the runtime role's
		// migration access merely because it is outside schema public.
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{adminRole}.Sanitize() + " GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON TABLES TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{adminRole}.Sanitize() + " GRANT USAGE, SELECT, UPDATE ON SEQUENCES TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{adminRole}.Sanitize() + " GRANT EXECUTE ON FUNCTIONS TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"ALTER DEFAULT PRIVILEGES FOR ROLE " + pgx.Identifier{adminRole}.Sanitize() + " REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC",
		"REVOKE CONNECT ON DATABASE " + quotedDatabase + " FROM " + pgx.Identifier{stageUser}.Sanitize(),
		"GRANT CONNECT ON DATABASE " + quotedDatabase + " TO " + pgx.Identifier{nodeRole}.Sanitize(),
		"GRANT CONNECT ON DATABASE " + quotedDatabase + " TO " + pgx.Identifier{adminRole}.Sanitize(),
	}
}

// PurgeAndVerifyFixedDatabase is the atomic maintenance boundary used by the
// filesystem purge journal. The database reset and its postcondition must be
// completed by one caller before the logical action is marked complete. The
// legacy split methods remain available for crash recovery of an action that
// was already durably started.
func (factory PostgresStageFactory) PurgeAndVerifyFixedDatabase(ctx context.Context, database string) error {
	return factory.purgeFixedDatabase(ctx, database, true)
}

func (factory PostgresStageFactory) verifyFixedDatabaseSession(ctx context.Context, session postgresAdminExecutor, adminRole, nodeRole, stageUser string) error {
	querier, ok := session.(postgresRowQuerier)
	if !ok {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var owner string
	if err := querier.QueryRow(ctx, `SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname=current_database()`).Scan(&owner); err != nil || owner != adminRole {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var schemaOwner string
	if err := querier.QueryRow(ctx, `SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname='public'`).Scan(&schemaOwner); err != nil || schemaOwner != adminRole {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var objectCount int
	if err := querier.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public'`).Scan(&objectCount); err != nil || objectCount != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var userSchemaCount int
	if err := querier.QueryRow(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname <> 'public' AND nspname <> 'information_schema' AND nspname NOT LIKE 'pg_%'`).Scan(&userSchemaCount); err != nil || userSchemaCount != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var functionCount int
	if err := querier.QueryRow(ctx, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='public'`).Scan(&functionCount); err != nil || functionCount != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var typeCount int
	if err := querier.QueryRow(ctx, `SELECT count(*) FROM pg_type t JOIN pg_namespace n ON n.oid=t.typnamespace WHERE n.nspname='public'`).Scan(&typeCount); err != nil || typeCount != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var extensionCount int
	if err := querier.QueryRow(ctx, `SELECT count(*) FROM pg_extension WHERE extname <> 'plpgsql'`).Scan(&extensionCount); err != nil || extensionCount != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var largeObjectCount int
	if err := querier.QueryRow(ctx, `SELECT count(*) FROM pg_largeobject_metadata`).Scan(&largeObjectCount); err != nil || largeObjectCount != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var nodeCanMigrate, publicCanUse, stageCanUse, stageCanCreate bool
	if err := querier.QueryRow(ctx, `SELECT has_schema_privilege($1,'public','USAGE,CREATE'), has_schema_privilege(0,'public','USAGE'), has_schema_privilege($2,'public','USAGE'), has_schema_privilege($2,'public','CREATE')`, nodeRole, stageUser).Scan(&nodeCanMigrate, &publicCanUse, &stageCanUse, &stageCanCreate); err != nil || !nodeCanMigrate || publicCanUse || stageCanUse || stageCanCreate {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var stageCanConnect, nodeCanConnect, adminCanConnect bool
	if err := querier.QueryRow(ctx, `SELECT has_database_privilege($1,current_database(),'CONNECT'), has_database_privilege($2,current_database(),'CONNECT'), has_database_privilege($3,current_database(),'CONNECT')`, stageUser, nodeRole, adminRole).Scan(&stageCanConnect, &nodeCanConnect, &adminCanConnect); err != nil || stageCanConnect || !nodeCanConnect || !adminCanConnect {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var unexpectedDatabaseACLs int
	if err := querier.QueryRow(ctx, `WITH expected(grantee, grantor, privilege_type, is_grantable) AS (
		SELECT d.datdba, d.datdba, privilege_type, false
		FROM pg_database d CROSS JOIN (VALUES ('CONNECT'), ('CREATE'), ('TEMPORARY')) privileges(privilege_type)
		WHERE d.datname=current_database()
		UNION ALL SELECT r.oid, d.datdba, 'CONNECT', false
		FROM pg_database d JOIN pg_roles r ON r.rolname=$1
		WHERE d.datname=current_database()
	), actual AS (
		SELECT x.grantee, x.grantor, x.privilege_type, x.is_grantable
		FROM pg_database d CROSS JOIN LATERAL aclexplode(COALESCE(d.datacl, acldefault('d', d.datdba))) x
		WHERE d.datname=current_database()
	), differences AS (
		SELECT * FROM expected EXCEPT SELECT * FROM actual
		UNION ALL SELECT * FROM actual EXCEPT SELECT * FROM expected
	) SELECT count(*) FROM differences`, nodeRole).Scan(&unexpectedDatabaseACLs); err != nil || unexpectedDatabaseACLs != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var publicDefaultGrants, defaultACLCount, unexpectedSchemaACLs int
	if err := querier.QueryRow(ctx, `SELECT count(*) FROM pg_default_acl d CROSS JOIN LATERAL aclexplode(d.defaclacl) x WHERE d.defaclnamespace=(SELECT oid FROM pg_namespace WHERE nspname='public') AND x.grantee=0 AND x.privilege_type IN ('SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER','USAGE','CREATE','EXECUTE')`).Scan(&publicDefaultGrants); err != nil || publicDefaultGrants != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	if err := querier.QueryRow(ctx, `SELECT count(*) FROM pg_default_acl WHERE defaclnamespace=(SELECT oid FROM pg_namespace WHERE nspname='public')`).Scan(&defaultACLCount); err != nil || defaultACLCount != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	if err := querier.QueryRow(ctx, `WITH expected(grantee, grantor, privilege_type, is_grantable) AS (
		SELECT grantee.oid, owner.oid, privilege_type, false
		FROM pg_roles grantee CROSS JOIN pg_roles owner CROSS JOIN (VALUES ('USAGE'), ('CREATE')) privileges(privilege_type)
		WHERE grantee.rolname=$1 AND owner.rolname=$1
		UNION ALL SELECT grantee.oid, owner.oid, privilege_type, false
		FROM pg_roles grantee CROSS JOIN pg_roles owner CROSS JOIN (VALUES ('USAGE'), ('CREATE')) privileges(privilege_type)
		WHERE grantee.rolname=$2 AND owner.rolname=$1
	), actual AS (
		SELECT x.grantee, x.grantor, x.privilege_type, x.is_grantable
		FROM pg_namespace n CROSS JOIN LATERAL aclexplode(COALESCE(n.nspacl, acldefault('n', n.nspowner))) x
		WHERE n.nspname='public'
	), differences AS (
		SELECT * FROM expected EXCEPT SELECT * FROM actual
		UNION ALL SELECT * FROM actual EXCEPT SELECT * FROM expected
	) SELECT count(*) FROM differences`, adminRole, nodeRole).Scan(&unexpectedSchemaACLs); err != nil || unexpectedSchemaACLs != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	var unexpectedDefaultACLs int
	if err := querier.QueryRow(ctx, `WITH specs(owner_name, object_type, schema_name, grantee_name, privileges) AS (
		VALUES ($1,'r','',$2,ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER']::text[]),
		       ($1,'S','',$2,ARRAY['USAGE','SELECT','UPDATE']::text[]),
		       ($1,'f','',$2,ARRAY['EXECUTE']::text[]),
		       ($1,'r','',$1,ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER','MAINTAIN']::text[]),
		       ($1,'S','',$1,ARRAY['USAGE','SELECT','UPDATE']::text[]),
		       ($1,'f','',$1,ARRAY['EXECUTE']::text[]),
		       ($2,'f','',$2,ARRAY['EXECUTE']::text[])
	), expected AS (
		SELECT owner_name, object_type, schema_name, grantee_name, owner_name AS grantor_name, privilege_type, false AS is_grantable
		FROM specs CROSS JOIN LATERAL unnest(specs.privileges) privileges(privilege_type)
	), actual AS (
		SELECT owner.rolname::text, d.defaclobjtype::text, COALESCE(n.nspname,''::text), COALESCE(grantee.rolname,'PUBLIC'::name)::text, grantor.rolname::text, x.privilege_type::text, x.is_grantable
		FROM pg_default_acl d JOIN pg_roles owner ON owner.oid=d.defaclrole
		LEFT JOIN pg_namespace n ON n.oid=d.defaclnamespace
		CROSS JOIN LATERAL aclexplode(d.defaclacl) x LEFT JOIN pg_roles grantee ON grantee.oid=x.grantee LEFT JOIN pg_roles grantor ON grantor.oid=x.grantor
		WHERE owner.rolname IN ($1,$2,$3) AND (d.defaclnamespace=0 OR n.nspname='public')
	), differences AS (
		SELECT * FROM expected EXCEPT SELECT * FROM actual
		UNION ALL SELECT * FROM actual EXCEPT SELECT * FROM expected
	) SELECT count(*) FROM differences`, adminRole, nodeRole, stageUser).Scan(&unexpectedDefaultACLs); err != nil || unexpectedDefaultACLs != 0 {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	if beginner, ok := session.(postgresTxBeginner); ok {
		tx, err := beginner.Begin(ctx)
		if err != nil {
			return errors.New("PostgreSQL fixed database reset is incomplete")
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, "SET ROLE "+pgx.Identifier{nodeRole}.Sanitize()); err != nil {
			return errors.New("PostgreSQL fixed database reset is incomplete")
		}
		if _, err := tx.Exec(ctx, "CREATE TABLE public.__plainpost_reset_probe (id integer)"); err != nil {
			return errors.New("PostgreSQL fixed database reset is incomplete")
		}
		if _, err := tx.Exec(ctx, "DROP TABLE public.__plainpost_reset_probe"); err != nil {
			return errors.New("PostgreSQL fixed database reset is incomplete")
		}
	} else {
		for _, query := range []string{"SET ROLE " + pgx.Identifier{nodeRole}.Sanitize(), "CREATE TABLE public.__plainpost_reset_probe (id integer)", "DROP TABLE public.__plainpost_reset_probe", "RESET ROLE"} {
			if _, err := session.Exec(ctx, query); err != nil {
				return errors.New("PostgreSQL fixed database reset is incomplete")
			}
		}
	}
	return nil
}

// VerifyFixedDatabase proves the reset action's postcondition. In particular,
// a crash after DROP SCHEMA and before CREATE SCHEMA cannot be acknowledged as
// a completed purge.
func (factory PostgresStageFactory) VerifyFixedDatabase(ctx context.Context, database string) error {
	if ctx == nil || ctx.Err() != nil || !validPostgresRole(database) || database == "active" {
		return errors.New("PostgreSQL fixed database identity is invalid")
	}
	admin, _, stageUser, err := factory.configuration()
	if err != nil {
		return err
	}
	databaseURL, err := admin.databaseURL(database)
	if err != nil {
		return err
	}
	ownerExecutor, err := factory.openAdmin(ctx, databaseURL)
	if err != nil {
		return errors.New("open PostgreSQL fixed database verification")
	}
	defer ownerExecutor.Close()
	session, release, err := pinPostgresSession(ctx, ownerExecutor)
	if err != nil {
		return errors.New("open PostgreSQL fixed database verification")
	}
	defer release()
	if _, err := session.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended('Plainpost.SyncNodeFixedDatabaseReset.v1', 0))"); err != nil {
		return errors.New("PostgreSQL fixed database reset is incomplete")
	}
	defer session.Exec(ctx, "SELECT pg_advisory_unlock(hashtextextended('Plainpost.SyncNodeFixedDatabaseReset.v1', 0))")
	adminRole := admin.commandURL.User.Username()
	nodeRole := factory.NodeRole
	if nodeRole == "" {
		nodeRole = "plainpost_sync_node"
	}
	return factory.verifyFixedDatabaseSession(ctx, session, adminRole, nodeRole, stageUser)
}

// List returns the fixed production database and every generated restore
// database on the coordinator's cluster. Erase uses this complete set for a
// pure preflight before any registered resource is mutated.
func (factory PostgresStageFactory) List(ctx context.Context) ([]string, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errors.New("list PostgreSQL restore stages")
	}
	admin, _, _, err := factory.configuration()
	if err != nil {
		return nil, err
	}
	pool, err := factory.openAdmin(ctx, admin.connectionURL.String())
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	// postgresAdminExecutor intentionally has no Query method; production uses
	// the concrete pgx pool here while deterministic owners can inject a list
	// callback through FilesystemRestoreStages.
	concrete, ok := pool.(*pgxpool.Pool)
	if !ok {
		return nil, errors.New("list PostgreSQL restore stages")
	}
	nodeURL, err := url.Parse(factory.NodeURL)
	if err != nil {
		return nil, errors.New("list PostgreSQL restore stages")
	}
	fixedDatabase := strings.TrimPrefix(nodeURL.Path, "/")
	if !validReference(fixedDatabase) || fixedDatabase == "active" {
		return nil, errors.New("list PostgreSQL restore stages")
	}
	rows, err := concrete.Query(ctx, `SELECT datname FROM pg_database WHERE datname = $1 OR datname LIKE 'restore_%' ORDER BY datname LIMIT 4097`, fixedDatabase)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]string, 0, 16)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil || (name != fixedDatabase && !validPostgresStageID(name)) || len(result) >= 4096 {
			return nil, errors.New("list PostgreSQL restore stages")
		}
		result = append(result, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
func validPostgresStageID(value string) bool {
	if !strings.HasPrefix(value, "restore_") || len(value) != len("restore_")+32 {
		return false
	}
	for _, c := range value[len("restore_"):] {
		if !((c >= 'a' && c <= 'f') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

// ValidatePostgresMigrationAuthority checks the complete authoritative ledger:
// count, contiguous versions, immutable names, and exact checksums.
func ValidatePostgresMigrationAuthority(ctx context.Context, databaseURL string, authority SchemaAuthority) error {
	if ctx == nil || !validAuthority(authority) {
		return errors.New("node migration authority is unavailable")
	}
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return errors.New("open restored PostgreSQL stage")
	}
	defer pool.Close()
	// LIMIT is authority-count + 1 so an extra row is rejected without an
	// unbounded result allocation. The database may be attacker-controlled at
	// restore time, therefore name and checksum are bounded before pgx scans.
	rows, err := pool.Query(ctx, `SELECT version,
LEFT(name,$1),
CASE WHEN octet_length(checksum)=32 THEN checksum ELSE NULL END,
octet_length(name),octet_length(checksum)
FROM node_schema_migrations ORDER BY version LIMIT $2`, maxPostgresMigrationNameBytes, len(authority.Entries)+1)
	if err != nil {
		return errors.New("read restored node migration ledger")
	}
	defer rows.Close()
	actual := make([]Migration, 0, len(authority.Entries))
	for rows.Next() {
		var version uint32
		var name string
		var checksum []byte
		var nameLength, checksumLength int
		if err := rows.Scan(&version, &name, &checksum, &nameLength, &checksumLength); err != nil || nameLength <= 0 || nameLength > maxPostgresMigrationNameBytes || checksumLength != 32 || len(checksum) != 32 || len(actual) == len(authority.Entries) {
			return errors.New("restored node migration ledger is invalid")
		}
		var digest [32]byte
		copy(digest[:], checksum)
		actual = append(actual, Migration{Version: version, Name: name, Checksum: digest})
	}
	if rows.Err() != nil {
		return errors.New("restored node migration ledger is incomplete")
	}
	return validatePostgresMigrationRows(authority, actual)
}

const maxPostgresMigrationNameBytes = 1024

func validatePostgresMigrationRows(authority SchemaAuthority, actual []Migration) error {
	if !validAuthority(authority) || len(actual) != len(authority.Entries) {
		return errors.New("restored node migration ledger is incomplete")
	}
	for index, expected := range authority.Entries {
		got := actual[index]
		if got.Version != expected.Version || got.Name != expected.Name || !constantTimeBytes(got.Checksum[:], expected.Checksum[:]) {
			return errors.New("restored node migration authority mismatch")
		}
	}
	return nil
}
func constantTimeBytes(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	var diff byte
	for i := range left {
		diff |= left[i] ^ right[i]
	}
	return diff == 0
}
