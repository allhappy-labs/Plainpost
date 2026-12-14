package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const operationsMigrateUsage = "usage: operations migrate"

// runLocalMigrate is `plainpost-sync-node operations migrate`: the reader of
// PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE, with one stated exception:
// tenant-export, tenant-import and tenant-remove-moved run as the migrator
// too (operations_tenant_export.go, pre-flight F17).
func runLocalMigrate(ctx context.Context, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	nodepostgres.SetDatabaseTimeouts(cfg.DatabaseTimeouts)
	return runOperationsMigrate(ctx, cfg, stdout)
}

// runOperationsMigrate migrates the Node schema. Multi mode migrates only as
// the migrator of PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE, a role other
// than the runtime user of PLAINPOST_NODE_DATABASE_URL_FILE that bypasses
// row-level security, and then grants the runtime user what serving needs.
// Single mode migrates with the migration URL when one is set, else the main
// URL. Errors never carry a URL.
func runOperationsMigrate(ctx context.Context, cfg config.Config, stdout io.Writer) error {
	if ctx == nil || stdout == nil {
		return errors.New("operations migrate is unavailable")
	}
	mode := cfg.Tenancy
	if mode == "" {
		mode = tenant.Single
	}
	if mode == tenant.Multi && cfg.MigrationDatabaseURLFile == "" {
		return errors.New("PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE is required when PLAINPOST_NODE_TENANCY=multi")
	}
	migrationFile, migrationSetting := cfg.MigrationDatabaseURLFile, "PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE"
	if migrationFile == "" {
		migrationFile, migrationSetting = cfg.DatabaseURLFile, "PLAINPOST_NODE_DATABASE_URL_FILE"
	}
	migrationURL, err := readOperationsDatabaseURL(migrationFile, migrationSetting)
	if err != nil {
		return err
	}
	runtimeRole := ""
	if mode == tenant.Multi {
		runtimeURL, err := readOperationsDatabaseURL(cfg.DatabaseURLFile, "PLAINPOST_NODE_DATABASE_URL_FILE")
		if err != nil {
			return err
		}
		migrator, err := operationsDatabaseUser(migrationURL, "PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE")
		if err != nil {
			return err
		}
		if runtimeRole, err = operationsDatabaseUser(runtimeURL, "PLAINPOST_NODE_DATABASE_URL_FILE"); err != nil {
			return err
		}
		if migrator == runtimeRole {
			return errors.New("the migrator user of PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE must differ from the runtime user of PLAINPOST_NODE_DATABASE_URL_FILE")
		}
	}
	var repository *nodepostgres.Repository
	if cfg.Production {
		repository, err = nodepostgres.OpenProductionMigration(ctx, migrationURL, mode)
	} else {
		repository, err = nodepostgres.OpenTenancy(ctx, migrationURL, mode)
	}
	if err != nil {
		return errors.New("node migration database is unavailable")
	}
	defer repository.Close()
	if err := repository.Migrate(ctx); err != nil {
		return operationsMigrateFailure(err)
	}
	authority, err := nodepostgres.CurrentMigrationAuthority()
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if mode != tenant.Multi {
		_, err = fmt.Fprintf(stdout, "migrated %d\n", len(authority))
		return err
	}
	if err := repository.GrantRuntimeRole(ctx, runtimeRole); err != nil {
		return operationsMigrateFailure(err)
	}
	_, err = fmt.Fprintf(stdout, "migrated %d grants %s\n", len(authority), runtimeRole)
	return err
}

func readOperationsDatabaseURL(path, setting string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("%s is unset", setting)
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s is unreadable", setting)
	}
	defer wipeBytes(value)
	url := strings.TrimSpace(string(value))
	if url == "" {
		return "", fmt.Errorf("%s is empty", setting)
	}
	return url, nil
}

// operationsDatabaseUser is the role a database URL logs in as.
func operationsDatabaseUser(url, setting string) (string, error) {
	parsed, err := pgconn.ParseConfig(url)
	if err != nil || parsed.User == "" {
		return "", fmt.Errorf("%s is not a valid database URL", setting)
	}
	return parsed.User, nil
}

// operationsMigrateFailure turns a migration or grant failure into one of a
// fixed set of name-free messages: the tenancy refusals keep their sentinel,
// a connection failure becomes "node migration database is unavailable", a
// database refusal keeps only its SQLSTATE, and anything else is "node
// migration failed". Database and driver texts can name the host, user,
// database or relations, so they never reach the diagnostic.
func operationsMigrateFailure(err error) error {
	for _, sentinel := range []error{
		nodepostgres.ErrMultiTenantDatabase,
		nodepostgres.ErrInstallationDatabase,
		nodepostgres.ErrMigratorWithoutBypassRLS,
		nodepostgres.ErrUnsafeRuntimeRole,
		nodepostgres.ErrUnsafeDefinerOwner,
	} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	if nodepostgres.IsTransientError(err) {
		return errors.New("node migration database is unavailable")
	}
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		return fmt.Errorf("node migration failed (SQLSTATE %s)", pgError.Code)
	}
	return errors.New("node migration failed")
}
