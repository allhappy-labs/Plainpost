package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPurgeDatabaseUsesReplaySafeResetSteps(t *testing.T) {
	var calls []string
	factory := PostgresStageFactory{
		AdminURL: "postgres://admin:admin-secret@example.test:5432/postgres",
		StageURL: "postgres://plainpost_restore_stage:stage-secret@example.test:5432/plainpost_sync_node",
		NodeRole: "plainpost_sync_node",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
			return postgresAdminExecutorFunc(func(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
				calls = append(calls, query)
				return pgconn.CommandTag{}, nil
			}), nil
		},
	}
	if err := factory.PurgeDatabase(context.Background(), "plainpost_sync_node"); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(calls, "\n")
	for _, want := range []string{
		"DROP SCHEMA IF EXISTS public CASCADE",
		"CREATE SCHEMA IF NOT EXISTS public",
		"REVOKE ALL ON SCHEMA public FROM PUBLIC",
		`GRANT USAGE, CREATE ON SCHEMA public TO "plainpost_sync_node"`,
		`ALTER DEFAULT PRIVILEGES FOR ROLE "plainpost_sync_node" IN SCHEMA public REVOKE ALL ON TABLES FROM PUBLIC`,
		"pg_default_acl",
		"grantee.rolname",
		"defaclobjtype",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("reset SQL missing %q:\n%s", want, joined)
		}
	}
}

func TestFixedDatabaseResetRunsNodeDefaultACLsUnderRoleBoundary(t *testing.T) {
	queries := fixedDatabaseResetQueries("admin", "plainpost_sync_node", "plainpost_restore_stage", `"plainpost_sync_node"`)
	setRole, resetRole := -1, -1
	for index, query := range queries {
		if query == `SET ROLE "plainpost_sync_node"` {
			setRole = index
		}
		if query == "RESET ROLE" && resetRole == -1 {
			resetRole = index
		}
	}
	if setRole < 0 || resetRole <= setRole {
		t.Fatalf("node default ACL role boundary = set:%d reset:%d, want SET ROLE before RESET ROLE", setRole, resetRole)
	}
	for index, query := range queries {
		if strings.Contains(query, `ALTER DEFAULT PRIVILEGES FOR ROLE "plainpost_sync_node"`) && (index <= setRole || index >= resetRole) {
			t.Fatalf("node default ACL query %d escaped role boundary: %s", index, query)
		}
	}
}

func TestFixedDatabaseResetPreservesAdminDatabaseReconnect(t *testing.T) {
	queries := fixedDatabaseResetQueries("admin", "plainpost_sync_node", "plainpost_restore_stage", `"plainpost_sync_node"`)
	for _, query := range queries {
		if query == `REVOKE ALL PRIVILEGES ON DATABASE "plainpost_sync_node" FROM "admin"` {
			t.Fatal("fixed database reset revokes the maintenance admin's reconnect privilege")
		}
	}
}

func TestFixedDatabaseResetRevokesImplicitPublicFunctionDefaults(t *testing.T) {
	queries := fixedDatabaseResetQueries("admin", "plainpost_sync_node", "plainpost_restore_stage", `"plainpost_sync_node"`)
	for _, pair := range [][2]string{
		{
			`ALTER DEFAULT PRIVILEGES FOR ROLE "plainpost_sync_node" GRANT EXECUTE ON FUNCTIONS TO "plainpost_sync_node"`,
			`ALTER DEFAULT PRIVILEGES FOR ROLE "plainpost_sync_node" REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC`,
		},
		{
			`ALTER DEFAULT PRIVILEGES FOR ROLE "admin" GRANT EXECUTE ON FUNCTIONS TO "plainpost_sync_node"`,
			`ALTER DEFAULT PRIVILEGES FOR ROLE "admin" REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC`,
		},
	} {
		grantIndex := -1
		for index, query := range queries {
			if query == pair[0] {
				grantIndex = index
				break
			}
		}
		if grantIndex < 0 {
			t.Fatalf("missing global function grant %q", pair[0])
		}
		if grantIndex+1 >= len(queries) || queries[grantIndex+1] != pair[1] {
			t.Fatalf("global function grant %q is not immediately followed by PUBLIC revoke %q", pair[0], pair[1])
		}
	}
}

func TestPurgeDatabaseReplaysAfterEveryStatementBoundary(t *testing.T) {
	resetCount := len(fixedDatabaseResetQueries("admin", "plainpost_sync_node", "plainpost_restore_stage", pgx.Identifier{"plainpost_sync_node"}.Sanitize()))
	for failIndex := 0; failIndex < resetCount; failIndex++ {
		t.Run(fmt.Sprintf("statement_%d", failIndex), func(t *testing.T) {
			var calls int
			factory := PostgresStageFactory{
				AdminURL: "postgres://admin:admin-secret@example.test:5432/postgres",
				StageURL: "postgres://plainpost_restore_stage:stage-secret@example.test:5432/plainpost_sync_node",
				NodeRole: "plainpost_sync_node",
				adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
					return postgresAdminExecutorFunc(func(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
						calls++
						return pgconn.CommandTag{}, nil
					}), nil
				},
			}
			factory.PurgeDatabaseStepHook = func(index int, _ string) error {
				if index == failIndex {
					return errors.New("simulated SQL crash")
				}
				return nil
			}
			if err := factory.PurgeDatabase(context.Background(), "plainpost_sync_node"); err == nil {
				t.Fatal("reset survived injected statement crash")
			}
			factory.PurgeDatabaseStepHook = nil
			if err := factory.PurgeDatabase(context.Background(), "plainpost_sync_node"); err != nil {
				t.Fatalf("replay after statement %d: %v", failIndex, err)
			}
		})
	}
}

func TestPurgeDatabasePinsAdvisoryLockAndResetToOneSession(t *testing.T) {
	pool := &pinnedResetPool{}
	factory := PostgresStageFactory{
		AdminURL:  "postgres://admin:admin-secret@example.test:5432/postgres",
		StageURL:  "postgres://plainpost_restore_stage:stage-secret@example.test:5432/plainpost_sync_node",
		NodeRole:  "plainpost_sync_node",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) { return pool, nil },
	}
	if err := factory.PurgeDatabase(context.Background(), "plainpost_sync_node"); err != nil {
		t.Fatal(err)
	}
	if pool.acquireCalls != 1 || pool.session.execCalls == 0 || pool.session.unlockCalls != 1 {
		t.Fatalf("pinned reset calls = acquire:%d exec:%d unlock:%d", pool.acquireCalls, pool.session.execCalls, pool.session.unlockCalls)
	}
	if pool.session.crossSession {
		t.Fatal("reset used more than one PostgreSQL session")
	}
}

func TestPurgeAndVerifyFixedDatabaseKeepsResetAndPostconditionsOnPinnedSession(t *testing.T) {
	pool := &pinnedResetPool{}
	factory := PostgresStageFactory{
		AdminURL:  "postgres://admin:admin-secret@example.test:5432/postgres",
		StageURL:  "postgres://plainpost_restore_stage:stage-secret@example.test:5432/plainpost_sync_node",
		NodeRole:  "plainpost_sync_node",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) { return pool, nil },
	}
	if err := factory.PurgeAndVerifyFixedDatabase(context.Background(), "plainpost_sync_node"); err != nil {
		t.Fatal(err)
	}
	if pool.acquireCalls != 1 || pool.session.unlockCalls != 1 || pool.session.queryCalls == 0 {
		t.Fatalf("pinned reset+verify calls = acquire:%d queries:%d unlock:%d", pool.acquireCalls, pool.session.queryCalls, pool.session.unlockCalls)
	}
	if pool.session.crossSession {
		t.Fatal("reset and verification used more than one PostgreSQL session")
	}
}

func TestVerifyFixedDatabaseExpectsPersistedDefaultACLs(t *testing.T) {
	session := &pinnedResetSession{}
	factory := PostgresStageFactory{
		AdminURL:  "postgres://admin:admin-secret@example.test:5432/postgres",
		StageURL:  "postgres://plainpost_restore_stage:stage-secret@example.test:5432/plainpost_sync_node",
		NodeRole:  "plainpost_sync_node",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) { return session, nil },
	}
	if err := factory.VerifyFixedDatabase(context.Background(), "plainpost_sync_node"); err != nil {
		t.Fatal(err)
	}
	var defaultACLQuery string
	for _, query := range session.queries {
		if strings.Contains(query, "WITH specs(owner_name") {
			defaultACLQuery = query
			break
		}
	}
	if defaultACLQuery == "" {
		t.Fatal("VerifyFixedDatabase did not query expected default ACLs")
	}
	for _, want := range []string{
		`expected AS`,
		`owner_name AS grantor_name`,
		`false AS is_grantable`,
		`grantor.rolname::text`,
		`x.is_grantable`,
		`LEFT JOIN pg_roles grantor ON grantor.oid=x.grantor`,
		`VALUES ($1,'r','',$2,ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER']::text[])`,
		`owner.rolname::text`,
		`d.defaclobjtype::text`,
		`x.privilege_type::text`,
		`($1,'S','',$2,ARRAY['USAGE','SELECT','UPDATE']::text[])`,
		`($1,'f','',$2,ARRAY['EXECUTE']::text[])`,
		`($2,'f','',$2,ARRAY['EXECUTE']::text[])`,
		`($1,'r','',$1,ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER','MAINTAIN']::text[])`,
		`($1,'S','',$1,ARRAY['USAGE','SELECT','UPDATE']::text[])`,
		`($1,'f','',$1,ARRAY['EXECUTE']::text[])`,
	} {
		if !strings.Contains(defaultACLQuery, want) {
			t.Fatalf("default ACL query missing persisted grant %q:\n%s", want, defaultACLQuery)
		}
	}
	var databaseACLQuery, schemaACLQuery string
	for _, query := range session.queries {
		if strings.Contains(query, "SELECT d.datdba, d.datdba, privilege_type, false") {
			databaseACLQuery = query
		}
		if strings.Contains(query, "SELECT grantee.oid, owner.oid, privilege_type, false") {
			schemaACLQuery = query
		}
	}
	for _, want := range []string{
		`WITH expected(grantee, grantor, privilege_type, is_grantable) AS`,
		`SELECT d.datdba, d.datdba, privilege_type, false`,
		`x.grantee, x.grantor, x.privilege_type, x.is_grantable`,
	} {
		if !strings.Contains(databaseACLQuery, want) {
			t.Fatalf("database ACL query missing exact tuple field %q:\n%s", want, databaseACLQuery)
		}
	}
	for _, want := range []string{
		`WITH expected(grantee, grantor, privilege_type, is_grantable) AS`,
		`SELECT grantee.oid, owner.oid, privilege_type, false`,
		`WHERE grantee.rolname=$2 AND owner.rolname=$1`,
		`x.grantee, x.grantor, x.privilege_type, x.is_grantable`,
	} {
		if !strings.Contains(schemaACLQuery, want) {
			t.Fatalf("schema ACL query missing exact tuple field %q:\n%s", want, schemaACLQuery)
		}
	}
	for _, unexpected := range []string{
		`($2,'r','',$2,`,
		`($2,'S','',$2,`,
	} {
		if strings.Contains(defaultACLQuery, unexpected) {
			t.Fatalf("default ACL query expects optimized-away node owner grant %q:\n%s", unexpected, defaultACLQuery)
		}
	}
}

type pinnedResetPool struct {
	acquireCalls int
	session      pinnedResetSession
}

func (pool *pinnedResetPool) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (pool *pinnedResetPool) Close() {}
func (pool *pinnedResetPool) Acquire(context.Context) (postgresAdminExecutor, error) {
	pool.acquireCalls++
	return &pool.session, nil
}

type pinnedResetSession struct {
	execCalls    int
	queryCalls   int
	queries      []string
	unlockCalls  int
	locked       bool
	crossSession bool
}

func (session *pinnedResetSession) Exec(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
	session.execCalls++
	if strings.Contains(query, "pg_advisory_lock") {
		session.locked = true
	}
	if strings.Contains(query, "pg_advisory_unlock") {
		if !session.locked {
			session.crossSession = true
		}
		session.unlockCalls++
		session.locked = false
	}
	return pgconn.CommandTag{}, nil
}

func (session *pinnedResetSession) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	session.queryCalls++
	session.queries = append(session.queries, query)
	return pinnedResetRow{query: query}
}

type pinnedResetRow struct{ query string }

func (row pinnedResetRow) Scan(dest ...any) error {
	switch {
	case strings.Contains(row.query, "pg_get_userbyid(datdba)") || strings.Contains(row.query, "pg_get_userbyid(nspowner)"):
		*dest[0].(*string) = "admin"
	case strings.Contains(row.query, "has_schema_privilege"):
		*dest[0].(*bool) = true
		*dest[1].(*bool) = false
		*dest[2].(*bool) = false
		*dest[3].(*bool) = false
	case strings.Contains(row.query, "has_database_privilege"):
		*dest[0].(*bool) = false
		*dest[1].(*bool) = true
		*dest[2].(*bool) = true
	default:
		for _, value := range dest {
			switch pointer := value.(type) {
			case *int:
				*pointer = 0
			case *bool:
				*pointer = false
			case *string:
				*pointer = "admin"
			}
		}
	}
	return nil
}
func (session *pinnedResetSession) Close() {}

// TestPostgresFixedResetLivePostgres18 is intentionally gated: it requires a
// disposable PostgreSQL 18 database and distinct admin/stage roles supplied by
// the caller, and never falls back to a developer database.
func TestPostgresFixedResetLivePostgres18(t *testing.T) {
	adminURL := os.Getenv("TEST_POSTGRES_RESET_ADMIN_URL")
	stageURL := os.Getenv("TEST_POSTGRES_RESET_STAGE_URL")
	database := os.Getenv("TEST_POSTGRES_RESET_DATABASE")
	require := os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1"
	if adminURL == "" || stageURL == "" || database == "" {
		if require {
			t.Fatal("TEST_POSTGRES_RESET_ADMIN_URL, TEST_POSTGRES_RESET_STAGE_URL, and TEST_POSTGRES_RESET_DATABASE are required")
		}
		t.Skip("PostgreSQL 18 fixed reset URLs are not configured")
	}
	factory := PostgresStageFactory{AdminURL: adminURL, StageURL: stageURL, NodeRole: "plainpost_sync_node"}
	if err := factory.PurgeDatabase(context.Background(), database); err != nil {
		t.Fatalf("fixed reset: %v", err)
	}
	if err := factory.VerifyFixedDatabase(context.Background(), database); err != nil {
		t.Fatalf("fixed reset verification: %v", err)
	}
	admin, _, _, err := factory.configuration()
	if err != nil {
		t.Fatalf("fixed reset admin configuration: %v", err)
	}
	databaseURL, err := admin.databaseURL(database)
	if err != nil {
		t.Fatalf("fixed reset database URL: %v", err)
	}
	mutator, err := pgxpool.New(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open fixed reset ACL mutator: %v", err)
	}
	defer mutator.Close()
	grantConnect := fmt.Sprintf(`GRANT CONNECT ON DATABASE %s TO "plainpost_sync_node" WITH GRANT OPTION`, pgx.Identifier{database}.Sanitize())
	if _, err := mutator.Exec(context.Background(), grantConnect); err != nil {
		t.Fatalf("inject grant option database privilege: %v", err)
	}
	if err := factory.VerifyFixedDatabase(context.Background(), database); err == nil {
		t.Fatal("fixed reset verification accepted database CONNECT with grant option")
	}
	if err := factory.PurgeDatabase(context.Background(), database); err != nil {
		t.Fatalf("fixed reset database ACL replay: %v", err)
	}
	if err := factory.VerifyFixedDatabase(context.Background(), database); err != nil {
		t.Fatalf("fixed reset verification after database ACL replay: %v", err)
	}
	if _, err := mutator.Exec(context.Background(), `GRANT USAGE, CREATE ON SCHEMA public TO "plainpost_sync_node" WITH GRANT OPTION`); err != nil {
		t.Fatalf("inject grant option schema privileges: %v", err)
	}
	if err := factory.VerifyFixedDatabase(context.Background(), database); err == nil {
		t.Fatal("fixed reset verification accepted schema privileges with grant option")
	}
	if err := factory.PurgeDatabase(context.Background(), database); err != nil {
		t.Fatalf("fixed reset schema ACL replay: %v", err)
	}
	if err := factory.VerifyFixedDatabase(context.Background(), database); err != nil {
		t.Fatalf("fixed reset verification after schema ACL replay: %v", err)
	}
	if _, err := mutator.Exec(context.Background(), `ALTER DEFAULT PRIVILEGES FOR ROLE "plainpost_restore_admin" GRANT SELECT ON TABLES TO "plainpost_sync_node" WITH GRANT OPTION`); err != nil {
		t.Fatalf("inject grant option default privilege: %v", err)
	}
	if err := factory.VerifyFixedDatabase(context.Background(), database); err == nil {
		t.Fatal("fixed reset verification accepted a matching default privilege with grant option")
	}
	if err := factory.PurgeDatabase(context.Background(), database); err != nil {
		t.Fatalf("fixed reset ACL replay: %v", err)
	}
	if err := factory.VerifyFixedDatabase(context.Background(), database); err != nil {
		t.Fatalf("fixed reset verification after ACL replay: %v", err)
	}
}

func TestPostgresRestoreUsesDirectBoundedCommand(t *testing.T) {
	t.Setenv("GO_WANT_PG_RESTORE_HELPER", "1")
	runner := PostgresRestore{URL: "postgres://restore:secret@localhost:5432/plainpost", CommandPrefix: []string{os.Args[0], "-test.run=TestPostgresRestoreHelper"}}
	if err := runner.Restore(context.Background(), bytes.NewBufferString("PGDMP")); err != nil {
		t.Fatalf("Restore() = %v", err)
	}
}

func TestPostgresRestoreVersionAcceptsOnlyPostgreSQL18Client(t *testing.T) {
	tests := []struct {
		name    string
		mode    string
		wantErr bool
	}{
		{name: "supported-major", mode: "policy-supported", wantErr: false},
		{name: "previous-major", mode: "policy-previous", wantErr: true},
		{name: "future-major", mode: "policy-future", wantErr: true},
		{name: "malformed", mode: "policy-malformed", wantErr: true},
		{name: "empty", mode: "policy-empty", wantErr: true},
		{name: "command-failure", mode: "policy-failure", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			restore := PostgresRestore{URL: "postgres://restore@example.test/plainpost", commandFactory: func(_ context.Context, _ string, args ...string) *exec.Cmd {
				phase := "run"
				if len(args) == 1 && args[0] == "--version" {
					phase = "version"
				}
				return exec.Command(os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", test.mode, phase)
			}}
			err := restore.Restore(context.Background(), bytes.NewBufferString("PGDMP"))
			if (err != nil) != test.wantErr {
				t.Fatalf("Restore() error = %v, wantErr %t", err, test.wantErr)
			}
		})
	}
}

func TestPostgresRestoreVersionAcceptsProductionAbsoluteBinaryPath(t *testing.T) {
	restore := PostgresRestore{
		URL:    "postgres://restore@example.test/plainpost",
		Binary: "/usr/bin/pg_restore",
		commandFactory: func(_ context.Context, _ string, args ...string) *exec.Cmd {
			phase := "run"
			if len(args) == 1 && args[0] == "--version" {
				phase = "version"
			}
			return exec.Command(os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", "policy-supported", phase)
		},
	}
	if err := restore.Restore(context.Background(), bytes.NewBufferString("PGDMP")); err != nil {
		t.Fatalf("Restore() with production binary path = %v", err)
	}
}

func TestPostgresRestoreVersionRejectsMismatchedToolBanner(t *testing.T) {
	restore := PostgresRestore{
		URL:    "postgres://restore@example.test/plainpost",
		Binary: "/usr/bin/pg_dump",
		commandFactory: func(_ context.Context, _ string, args ...string) *exec.Cmd {
			phase := "run"
			if len(args) == 1 && args[0] == "--version" {
				phase = "version"
			}
			return exec.Command(os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", "policy-spoof", phase)
		},
	}
	if err := restore.Restore(context.Background(), bytes.NewBufferString("PGDMP")); err == nil {
		t.Fatal("Restore() accepted a pg_dump banner for a pg_restore operation")
	}
}

func TestPostgresRestoreClassifiesFixedFailureSteps(t *testing.T) {
	tests := []struct {
		name string
		step PostgresRestoreStep
		mode string
	}{
		{name: "client-version", step: PostgresRestoreStepClient, mode: "policy-previous"},
		{name: "connection-auth", step: PostgresRestoreStepConnection, mode: "connection-fail"},
		{name: "archive-input", step: PostgresRestoreStepArchiveInput, mode: "archive-fail"},
		{name: "sql-execution", step: PostgresRestoreStepSQLExecution, mode: "sql-fail"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := PostgresRestore{URL: "postgres://restore@example.test/plainpost", commandFactory: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				if len(args) == 1 && args[0] == "--version" {
					return exec.Command(os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", test.mode, "version")
				}
				return exec.CommandContext(ctx, os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", test.mode)
			}}
			err := runner.Restore(context.Background(), bytes.NewBufferString("PGDMP"))
			if err == nil {
				t.Fatal("Restore() succeeded, want fixed failure")
			}
			var failure *PostgresRestoreFailure
			if !errors.As(err, &failure) || failure.Step != test.step {
				t.Fatalf("Restore() failure = %v, step = %v, want %v", err, failure, test.step)
			}
			if strings.Contains(err.Error(), "postgres://") || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private-object") {
				t.Fatalf("Restore() exposed private details: %v", err)
			}
		})
	}
}

func TestPostgresRestoreClassifiesContextAndProcessFailures(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runner := PostgresRestore{URL: "postgres://restore@example.test/plainpost"}
		err := runner.Restore(ctx, bytes.NewBufferString("PGDMP"))
		var failure *PostgresRestoreFailure
		if !errors.As(err, &failure) || failure.Step != PostgresRestoreStepContext {
			t.Fatalf("Restore() failure = %v, step = %v, want context", err, failure)
		}
	})
	t.Run("process-start", func(t *testing.T) {
		runner := PostgresRestore{URL: "postgres://restore@example.test/plainpost", commandFactory: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			if len(args) == 1 && args[0] == "--version" {
				return exec.Command(os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", "version")
			}
			return exec.CommandContext(ctx, "/private/tmp/plainpost-no-such-pg-restore", args...)
		}}
		err := runner.Restore(context.Background(), bytes.NewBufferString("PGDMP"))
		var failure *PostgresRestoreFailure
		if !errors.As(err, &failure) || failure.Step != PostgresRestoreStepProcess {
			t.Fatalf("Restore() failure = %v, step = %v, want process", err, failure)
		}
	})
	t.Run("signal-termination", func(t *testing.T) {
		runner := PostgresRestore{URL: "postgres://restore@example.test/plainpost", commandFactory: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			if len(args) == 1 && args[0] == "--version" {
				return exec.Command(os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", "version")
			}
			return exec.CommandContext(ctx, os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", "signal-fail")
		}}
		err := runner.Restore(context.Background(), bytes.NewBufferString("PGDMP"))
		var failure *PostgresRestoreFailure
		if !errors.As(err, &failure) || failure.Step != PostgresRestoreStepProcess {
			t.Fatalf("Restore() failure = %v, step = %v, want process", err, failure)
		}
	})
}

func TestPostgresRestoreHelper(t *testing.T) {
	if os.Getenv("GO_WANT_PG_RESTORE_HELPER") != "1" {
		return
	}
	if got := os.Args[len(os.Args)-2:]; fmt.Sprint(got) == fmt.Sprint([]string{"pg_restore", "--version"}) {
		_, _ = os.Stdout.WriteString("pg_restore (PostgreSQL) 18.6\n")
		os.Exit(0)
	}
	want := []string{"pg_restore", "--exit-on-error", "--single-transaction", "--no-owner", "--no-privileges", "--dbname=postgres://restore@localhost:5432/plainpost"}
	if got := os.Args[len(os.Args)-len(want):]; fmt.Sprint(got) != fmt.Sprint(want) {
		os.Exit(2)
	}
	if _, err := io.ReadAll(os.Stdin); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func TestPostgresStageFactoryCreatesDistinctRoleOwnedOpaqueDatabase(t *testing.T) {
	var commands []string
	var adminConnection string
	factory := PostgresStageFactory{
		AdminURL:      "postgres://admin:admin-secret@example.test:5432/postgres",
		StageURL:      "postgres://plainpost_restore_stage:stage-secret@example.test:5432/plainpost_sync_node",
		NodeRole:      "plainpost_sync_node",
		CommandPrefix: []string{"direct-wrapper"},
		adminOpen: func(_ context.Context, value string) (postgresAdminExecutor, error) {
			adminConnection = value
			return postgresAdminExecutorFunc(func(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
				commands = append(commands, query)
				return pgconn.CommandTag{}, nil
			}), nil
		},
	}
	stageID := "restore_0123456789abcdef0123456789abcdef"
	stage, err := factory.Create(context.Background(), stageID)
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	concrete, ok := stage.(PostgresDatabaseStage)
	if !ok || concrete.Runner.CommandPrefix[0] != "direct-wrapper" || !strings.Contains(adminConnection, "admin-secret") || !strings.Contains(concrete.Runner.URL, "stage-secret") {
		t.Fatal("Create() did not retain private pgx credentials and command prefix")
	}
	if got, want := commands, []string{`CREATE DATABASE "restore_0123456789abcdef0123456789abcdef" OWNER "plainpost_restore_stage"`, `REVOKE CONNECT ON DATABASE "restore_0123456789abcdef0123456789abcdef" FROM PUBLIC`, `GRANT CONNECT ON DATABASE "restore_0123456789abcdef0123456789abcdef" TO "plainpost_sync_node"`, `GRANT CONNECT ON DATABASE "restore_0123456789abcdef0123456789abcdef" TO "plainpost_restore_stage"`, `GRANT CONNECT ON DATABASE "restore_0123456789abcdef0123456789abcdef" TO "admin"`}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("admin commands = %v, want %v", got, want)
	}
}

func TestPostgresStageActivationTransfersNodeDefaultsAndRevokesStageAccess(t *testing.T) {
	var commands []string
	admin := &activationExecutor{commands: &commands, owner: "plainpost_restore_admin", schemaOwner: "plainpost_sync_node", databaseOwner: "plainpost_restore_admin"}
	factory := PostgresStageFactory{
		AdminURL:  "postgres://plainpost_restore_admin:admin-secret@example.test:5432/postgres",
		StageURL:  "postgres://plainpost_restore_stage:stage-secret@example.test:5432/plainpost_sync_node",
		NodeRole:  "plainpost_sync_node",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) { return admin, nil },
	}
	if err := factory.Activate(context.Background(), "restore_0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatalf("Activate() = %v", err)
	}
	joined := strings.Join(commands, "\n")
	if !strings.Contains(joined, "UPDATE node_restore_generation SET generation = GREATEST(generation + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint)") {
		t.Fatalf("activation doesn't hold the recovery routes: %s", joined)
	}
	if !strings.Contains(joined, `REASSIGN OWNED BY "plainpost_restore_stage" TO "plainpost_sync_node"`) {
		t.Fatal("activation did not assign restored objects to the runtime owner")
	}
	grantIndex, reassignIndex := -1, -1
	stageRoleIndex, stageResetIndex, nodeRoleIndex, nodeResetIndex := -1, -1, -1, -1
	for index, command := range commands {
		if command == `SET ROLE "plainpost_restore_stage"` {
			stageRoleIndex = index
		}
		if command == `RESET ROLE` && stageResetIndex < 0 {
			stageResetIndex = index
		}
		if command == `GRANT USAGE, CREATE ON SCHEMA public TO "plainpost_sync_node"` {
			grantIndex = index
		}
		if command == `REASSIGN OWNED BY "plainpost_restore_stage" TO "plainpost_sync_node"` {
			reassignIndex = index
		}
		if command == `SET ROLE "plainpost_sync_node"` {
			nodeRoleIndex = index
		}
		if command == `RESET ROLE` && stageResetIndex >= 0 && index > stageResetIndex {
			nodeResetIndex = index
		}
	}
	if grantIndex < 0 || reassignIndex < 0 || grantIndex > reassignIndex {
		t.Fatalf("activation must grant target schema CREATE before REASSIGN (grant=%d reassign=%d commands=%v)", grantIndex, reassignIndex, commands)
	}
	if stageRoleIndex < 0 || stageRoleIndex > grantIndex || stageResetIndex < grantIndex || stageResetIndex > reassignIndex {
		t.Fatalf("activation must grant schema capability as stage role before reassign (stage=%d grant=%d reset=%d reassign=%d commands=%v)", stageRoleIndex, grantIndex, stageResetIndex, reassignIndex, commands)
	}
	if nodeRoleIndex < reassignIndex || nodeResetIndex < nodeRoleIndex {
		t.Fatalf("activation must apply runtime ACLs under node role and reset before revocation (reassign=%d node=%d reset=%d commands=%v)", reassignIndex, nodeRoleIndex, nodeResetIndex, commands)
	}
	if strings.Contains(joined, `ALTER DATABASE "restore_0123456789abcdef0123456789abcdef" OWNER TO "plainpost_sync_node"`) {
		t.Fatal("activation transferred database ownership to the runtime Node role")
	}
	if !strings.Contains(joined, `ALTER SCHEMA public OWNER TO "plainpost_sync_node"`) {
		t.Fatal("activation did not transfer schema ownership to the runtime Node role")
	}
	if strings.Contains(joined, `ALTER DEFAULT PRIVILEGES FOR ROLE "plainpost_restore_stage"`) {
		t.Fatal("activation retained stage-role default privileges")
	}
	for _, required := range []string{
		`GRANT CONNECT ON DATABASE "restore_0123456789abcdef0123456789abcdef" TO "plainpost_sync_node"`,
		`REVOKE CONNECT ON DATABASE "restore_0123456789abcdef0123456789abcdef" FROM "plainpost_restore_stage"`,
		`REVOKE USAGE ON SCHEMA public FROM "plainpost_restore_stage"`,
		`REVOKE ALL PRIVILEGES ON ALL TABLES IN SCHEMA public FROM "plainpost_restore_stage"`,
		`REVOKE ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA public FROM "plainpost_restore_stage"`,
		`REVOKE ALL PRIVILEGES ON ALL FUNCTIONS IN SCHEMA public FROM "plainpost_restore_stage"`,
	} {
		if !strings.Contains(joined, required) {
			t.Fatalf("activation missing stage-access revocation %q; commands=%v", required, commands)
		}
	}
}

func TestPostgresStageActivationPinsOneDatabaseSession(t *testing.T) {
	var commands []string
	admin := &activationExecutor{commands: &commands, owner: "plainpost_restore_admin", schemaOwner: "plainpost_sync_node", databaseOwner: "plainpost_restore_admin"}
	sessionClosed := 0
	session := &activationExecutor{commands: &commands, owner: "plainpost_restore_admin", schemaOwner: "plainpost_sync_node", databaseOwner: "plainpost_restore_admin", closeCalls: &sessionClosed}
	databaseOwner := &activationPinnedOwner{session: session}
	openCalls := 0
	factory := PostgresStageFactory{
		AdminURL: "postgres://plainpost_restore_admin:admin-secret@example.test:5432/postgres",
		StageURL: "postgres://plainpost_restore_stage:stage-secret@example.test:5432/plainpost_sync_node",
		NodeRole: "plainpost_sync_node",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
			openCalls++
			if openCalls == 1 {
				return admin, nil
			}
			return databaseOwner, nil
		},
	}
	if err := factory.Activate(context.Background(), "restore_0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatalf("Activate() = %v", err)
	}
	if databaseOwner.acquireCalls != 1 {
		t.Fatalf("database session acquisitions = %d, want 1", databaseOwner.acquireCalls)
	}
	if databaseOwner.directExecCalls != 0 {
		t.Fatalf("database owner received %d direct Exec calls; activation must use the acquired session", databaseOwner.directExecCalls)
	}
	if databaseOwner.closeCalls != 1 {
		t.Fatalf("database owner closes = %d, want 1", databaseOwner.closeCalls)
	}
	if sessionClosed != 1 {
		t.Fatalf("database session releases = %d, want 1", sessionClosed)
	}
}

type activationExecutor struct {
	commands      *[]string
	owner         string
	schemaOwner   string
	databaseOwner string
	closeCalls    *int
}

func (executor *activationExecutor) Exec(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
	*executor.commands = append(*executor.commands, query)
	return pgconn.CommandTag{}, nil
}
func (executor *activationExecutor) Close() {
	if executor.closeCalls != nil {
		*executor.closeCalls++
	}
}
func (executor *activationExecutor) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	if strings.Contains(query, "pg_class") || strings.Contains(query, "pg_proc") {
		return activationRow{values: []any{true}}
	}
	if strings.Contains(query, "pg_database") {
		return activationRow{values: []any{executor.databaseOwner}}
	}
	return activationRow{values: []any{executor.schemaOwner}}
}

type activationPinnedOwner struct {
	session         *activationExecutor
	acquireCalls    int
	directExecCalls int
	closeCalls      int
}

func (owner *activationPinnedOwner) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	owner.directExecCalls++
	return owner.session.Exec(ctx, query, args...)
}
func (owner *activationPinnedOwner) Close() { owner.closeCalls++ }
func (owner *activationPinnedOwner) Acquire(context.Context) (postgresAdminExecutor, error) {
	owner.acquireCalls++
	return owner.session, nil
}
func (owner *activationPinnedOwner) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	return owner.session.QueryRow(ctx, query, args...)
}

type activationRow struct{ values []any }

func (row activationRow) Scan(dest ...any) error {
	for index, value := range row.values {
		if index >= len(dest) {
			break
		}
		if pointer, ok := dest[index].(*string); ok {
			*pointer = value.(string)
		} else if pointer, ok := dest[index].(*bool); ok {
			*pointer = value.(bool)
		}
	}
	return nil
}

func TestPostgresStageFactoryVerifyRequiresCompleteAuthority(t *testing.T) {
	factory := PostgresStageFactory{AdminURL: "postgres://admin:admin-secret@example.test:5432/postgres", StageURL: "postgres://node:stage-secret@example.test:5432/plainpost_sync_node"}
	authority := SchemaAuthority{Version: 1, Entries: []Migration{{Version: 1, Name: "001_node", Checksum: [32]byte{1}}}}
	if err := factory.Verify(context.Background(), "restore_0123456789abcdef0123456789abcdef", authority); err == nil {
		t.Fatal("Verify() accepted an unreachable stage")
	}
}

func TestPostgresNodeStageURLRetainsPasswordForRuntimeAuthority(t *testing.T) {
	const stageID = "restore_0123456789abcdef0123456789abcdef"
	got, err := postgresNodeStageURL("postgres://plainpost_sync_node:node-secret@example.test:5432/plainpost_sync_node?sslmode=require", stageID)
	if err != nil {
		t.Fatalf("postgresNodeStageURL() = %v", err)
	}
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse derived URL: %v", err)
	}
	password, ok := parsed.User.Password()
	if !ok || password != "node-secret" {
		t.Fatalf("derived runtime authority password = %q/%t, want node-secret/true", password, ok)
	}
}

func TestPostgresStageFactoryRejectsDifferentClustersBeforeSQL(t *testing.T) {
	called := false
	factory := PostgresStageFactory{
		AdminURL: "postgres://admin:a@example.test:5432/postgres?sslmode=require",
		StageURL: "postgres://node:b@other.example.test:5432/plainpost_sync_node?sslmode=require",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
			called = true
			return nil, nil
		},
	}
	if _, err := factory.Create(context.Background(), "restore_0123456789abcdef0123456789abcdef"); err == nil {
		t.Fatal("Create() accepted different PostgreSQL clusters")
	}
	if called {
		t.Fatal("Create() opened an administration connection for invalid configuration")
	}
}

func TestPostgresStageFactoryRejectsSameRoleAndUnsafeIDBeforeSQL(t *testing.T) {
	for _, test := range []struct{ name, admin, stage, id string }{
		{"same-role", "postgres://node:a@example.test:5432/postgres", "postgres://node:b@example.test:5432/plainpost_sync_node", "restore_0123456789abcdef0123456789abcdef"},
		{"unsafe-id", "postgres://admin:a@example.test:5432/postgres", "postgres://node:b@example.test:5432/plainpost_sync_node", "plainpost_sync_node"},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			factory := PostgresStageFactory{AdminURL: test.admin, StageURL: test.stage, adminOpen: func(context.Context, string) (postgresAdminExecutor, error) { called = true; return nil, nil }}
			if _, err := factory.Create(context.Background(), test.id); err == nil {
				t.Fatal("Create() accepted unsafe factory input")
			}
			if called {
				t.Fatal("Create() opened SQL for unsafe factory input")
			}
		})
	}
}

func TestPostgresStageFactoryCleanupForceDropsOpaqueStageIdempotently(t *testing.T) {
	var commands []string
	factory := PostgresStageFactory{
		AdminURL: "postgres://admin:a@example.test:5432/postgres",
		StageURL: "postgres://node:b@example.test:5432/plainpost_sync_node",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
			return &cleanupExecutor{commands: &commands, owner: "node"}, nil
		},
	}
	id := "restore_0123456789abcdef0123456789abcdef"
	if err := factory.Cleanup(context.Background(), id); err != nil {
		t.Fatalf("first Cleanup() = %v", err)
	}
	if err := factory.Cleanup(context.Background(), id); err != nil {
		t.Fatalf("second Cleanup() = %v", err)
	}
	want := []string{
		`SET ROLE "node"`,
		`DROP DATABASE IF EXISTS "restore_0123456789abcdef0123456789abcdef" WITH (FORCE)`,
		`RESET ROLE`,
	}
	want = append(append([]string(nil), want...), want...)
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("Cleanup queries = %q, want %q", commands, want)
	}
}

func TestPostgresStageFactoryCleanupDropsAdminOwnedDatabaseIdempotently(t *testing.T) {
	var commands []string
	factory := PostgresStageFactory{
		AdminURL: "postgres://admin:a@example.test:5432/postgres",
		StageURL: "postgres://node:b@example.test:5432/plainpost_sync_node",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
			return &cleanupExecutor{commands: &commands, owner: "admin"}, nil
		},
	}
	id := "restore_0123456789abcdef0123456789abcdef"
	if err := factory.Cleanup(context.Background(), id); err != nil {
		t.Fatalf("first Cleanup() = %v", err)
	}
	if err := factory.Cleanup(context.Background(), id); err != nil {
		t.Fatalf("second Cleanup() = %v", err)
	}
	want := []string{
		`DROP DATABASE IF EXISTS "restore_0123456789abcdef0123456789abcdef" WITH (FORCE)`,
		`DROP DATABASE IF EXISTS "restore_0123456789abcdef0123456789abcdef" WITH (FORCE)`,
	}
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("admin-owned cleanup queries = %q, want %q", commands, want)
	}
}

func TestPostgresStageFactoryCleanupRejectsUnexpectedDatabaseOwner(t *testing.T) {
	var commands []string
	factory := PostgresStageFactory{
		AdminURL: "postgres://admin:a@example.test:5432/postgres",
		StageURL: "postgres://node:b@example.test:5432/plainpost_sync_node",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
			return &cleanupExecutor{commands: &commands, owner: "intruder"}, nil
		},
	}
	if err := factory.Cleanup(context.Background(), "restore_0123456789abcdef0123456789abcdef"); err == nil {
		t.Fatal("Cleanup accepted a database owned by an unexpected role")
	}
	if len(commands) != 0 {
		t.Fatalf("unexpected-owner cleanup executed commands: %q", commands)
	}
}

type cleanupExecutor struct {
	commands   *[]string
	owner      string
	failCreate bool
}

func (executor *cleanupExecutor) Exec(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
	*executor.commands = append(*executor.commands, query)
	if executor.failCreate && strings.HasPrefix(query, "CREATE DATABASE") {
		return pgconn.CommandTag{}, errors.New("connection lost after create")
	}
	return pgconn.CommandTag{}, nil
}
func (executor *cleanupExecutor) Close() {}
func (executor *cleanupExecutor) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	return activationRow{values: []any{executor.owner}}
}

func TestPostgresStageFactoryCleansUncertainCreateOutcome(t *testing.T) {
	var commands []string
	factory := PostgresStageFactory{
		AdminURL: "postgres://admin:a@example.test:5432/postgres",
		StageURL: "postgres://node:b@example.test:5432/plainpost_sync_node",
		adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
			return &cleanupExecutor{commands: &commands, owner: "node", failCreate: true}, nil
		},
	}
	if _, err := factory.Create(context.Background(), "restore_0123456789abcdef0123456789abcdef"); err == nil {
		t.Fatal("Create() accepted an uncertain create outcome")
	}
	want := []string{
		`CREATE DATABASE "restore_0123456789abcdef0123456789abcdef" OWNER "node"`,
		`SET ROLE "node"`,
		`DROP DATABASE IF EXISTS "restore_0123456789abcdef0123456789abcdef" WITH (FORCE)`,
		`RESET ROLE`,
	}
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("uncertain create commands = %v, want create followed by role-scoped force cleanup", commands)
	}
}

func TestPostgresMigrationAuthorityRejectsEveryLedgerDrift(t *testing.T) {
	authority := SchemaAuthority{Version: 2, Entries: []Migration{{Version: 1, Name: "0001_node", Checksum: [32]byte{1}}, {Version: 2, Name: "0002_projection", Checksum: [32]byte{2}}}}
	for _, actual := range [][]Migration{
		{{Version: 1, Name: "0001_node", Checksum: [32]byte{1}}},
		{{Version: 1, Name: "0001_node", Checksum: [32]byte{1}}, {Version: 2, Name: "0002_projection", Checksum: [32]byte{2}}, {Version: 3, Name: "0003_extra", Checksum: [32]byte{3}}},
		{{Version: 2, Name: "0002_projection", Checksum: [32]byte{2}}, {Version: 1, Name: "0001_node", Checksum: [32]byte{1}}},
		{{Version: 1, Name: "renamed", Checksum: [32]byte{1}}, {Version: 2, Name: "0002_projection", Checksum: [32]byte{2}}},
		{{Version: 1, Name: "0001_node", Checksum: [32]byte{9}}, {Version: 2, Name: "0002_projection", Checksum: [32]byte{2}}},
		{{Version: 1, Name: "0001_node", Checksum: [32]byte{1}}, {Version: 3, Name: "0002_projection", Checksum: [32]byte{2}}},
	} {
		if err := validatePostgresMigrationRows(authority, actual); err == nil {
			t.Fatalf("accepted drifted migration ledger: %#v", actual)
		}
	}
	if err := validatePostgresMigrationRows(authority, authority.Entries); err != nil {
		t.Fatalf("rejected complete migration ledger: %v", err)
	}
}

func TestPostgresRestoreConfinesPasswordAndScrubsVersionProbe(t *testing.T) {
	t.Setenv("PGPASSWORD", "inherited-secret")
	var arguments [][]string
	var commands []*exec.Cmd
	runner := PostgresRestore{URL: "postgres://restore:restore-secret@example.test:5432/plainpost", commandFactory: func(_ context.Context, _ string, args ...string) *exec.Cmd {
		arguments = append(arguments, append([]string(nil), args...))
		mode := "restore"
		if len(args) == 1 && args[0] == "--version" {
			mode = "version"
		}
		command := exec.Command(os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", mode)
		commands = append(commands, command)
		return command
	}}
	if err := runner.Restore(context.Background(), bytes.NewBufferString("PGDMP")); err != nil {
		t.Fatalf("Restore() = %v", err)
	}
	if len(commands) != 2 || containsEnv(commands[0].Env, "PGPASSWORD=inherited-secret") || containsEnv(commands[0].Env, "PGPASSWORD=restore-secret") || !containsEnv(commands[1].Env, "PGPASSWORD=restore-secret") {
		t.Fatal("restore command password environment confinement failed")
	}
	if got := fmt.Sprint(arguments[1]); strings.Contains(got, "restore-secret") || !strings.Contains(got, "--dbname=postgres://restore@example.test:5432/plainpost") {
		t.Fatalf("restore argv = %s", got)
	}
}

func TestPostgresRestoreRejectsWrongMajorAndOversizedVersion(t *testing.T) {
	for _, mode := range []string{"wrong-major", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			runner := PostgresRestore{URL: "postgres://restore:secret@example.test:5432/plainpost", commandFactory: func(_ context.Context, _ string, _ ...string) *exec.Cmd {
				return exec.Command(os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", mode)
			}}
			if err := runner.Restore(context.Background(), bytes.NewBufferString("PGDMP")); err == nil {
				t.Fatalf("Restore() accepted %s version output", mode)
			}
		})
	}
}

func TestPostgresRestoreCancellationAndChildFailureStayRedacted(t *testing.T) {
	for _, canceled := range []bool{true, false} {
		t.Run(fmt.Sprintf("canceled=%t", canceled), func(t *testing.T) {
			ctx := context.Background()
			if canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			runner := PostgresRestore{URL: "postgres://restore:secret-not-in-error@example.test:5432/plainpost", commandFactory: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				mode := "restore-fail"
				if len(args) == 1 {
					mode = "version"
				}
				return exec.CommandContext(ctx, os.Args[0], "-test.run=TestPostgresRestoreEnvironmentHelper", "--", mode)
			}}
			err := runner.Restore(ctx, bytes.NewBufferString("PGDMP"))
			if err == nil || strings.Contains(err.Error(), "secret-not-in-error") {
				t.Fatalf("Restore() error = %v", err)
			}
		})
	}
}

func TestPostgresRestoreEnvironmentHelper(t *testing.T) {
	separator := -1
	for index := len(os.Args) - 1; index >= 0; index-- {
		if os.Args[index] == "--" {
			separator = index
			break
		}
	}
	if separator < 0 || len(os.Args) <= separator+1 {
		return
	}
	mode := os.Args[separator+1]
	phase := ""
	if len(os.Args) > separator+2 {
		phase = os.Args[separator+2]
	}
	if strings.HasPrefix(mode, "policy-") {
		if phase != "version" {
			if mode == "policy-supported" || mode == "policy-spoof" {
				_, _ = io.ReadAll(os.Stdin)
				os.Exit(0)
			}
			os.Exit(1)
		}
		switch mode {
		case "policy-supported":
			_, _ = os.Stdout.WriteString("pg_restore (PostgreSQL) 18.6\n")
		case "policy-previous":
			_, _ = os.Stdout.WriteString("pg_restore (PostgreSQL) 17.11\n")
		case "policy-future":
			_, _ = os.Stdout.WriteString("pg_restore (PostgreSQL) 19.0\n")
		case "policy-malformed":
			_, _ = os.Stdout.WriteString("not a pg_restore\n")
		case "policy-empty":
		case "policy-failure":
			_, _ = os.Stdout.WriteString("pg_restore (PostgreSQL) 18.6\n")
			os.Exit(1)
		case "policy-spoof":
			_, _ = os.Stdout.WriteString("pg_dump (PostgreSQL) 18.6\n")
		}
		os.Exit(0)
	}
	if phase == "version" {
		_, _ = os.Stdout.WriteString("pg_restore (PostgreSQL) 18.6\n")
		os.Exit(0)
	}
	switch mode {
	case "version":
		if os.Getenv("PGPASSWORD") != "" {
			os.Exit(2)
		}
		_, _ = os.Stdout.WriteString("pg_restore (PostgreSQL) 18.6\n")
	case "restore":
		if os.Getenv("PGPASSWORD") != "restore-secret" {
			os.Exit(2)
		}
		_, _ = io.ReadAll(os.Stdin)
	case "wrong-major":
		_, _ = os.Stdout.WriteString("pg_restore (PostgreSQL) 16.9\n")
	case "oversized":
		_, _ = os.Stdout.WriteString(strings.Repeat("x", postgresVersionOutputLimit+1))
	case "restore-fail":
		os.Exit(1)
	case "connection-fail":
		_, _ = os.Stderr.WriteString("pg_restore: error: connection to server failed: password authentication failed for role private-object\n")
		os.Exit(1)
	case "archive-fail":
		_, _ = os.Stderr.WriteString("pg_restore: error: input file is not a valid archive private-object\n")
		os.Exit(1)
	case "sql-fail":
		_, _ = os.Stderr.WriteString("pg_restore: error: relation private-object does not exist\n")
		os.Exit(1)
	case "signal-fail":
		_, _ = os.Stderr.WriteString("pg_restore: error: relation private-object does not exist\n")
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	}
	os.Exit(0)
}
