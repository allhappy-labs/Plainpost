package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const (
	// SupportedPostgreSQLMajor is the sole PostgreSQL major accepted by the
	// Node's backup and restore clients and encoded in backup manifests.
	SupportedPostgreSQLMajor   uint16 = 18
	postgresVersionOutputLimit        = 4 * 1024
	postgresStderrLimit               = 64 * 1024
)

func postgresClientVersionMatches(expectedBinary string, output []byte) bool {
	pattern := fmt.Sprintf(`^%s \(PostgreSQL\) %d(?:\.[0-9]+){0,2}(?: [^\r\n]+)?\r?\n?$`, regexp.QuoteMeta(expectedBinary), SupportedPostgreSQLMajor)
	return regexp.MustCompile(pattern).Match(output)
}

// PostgresDump invokes only the supported PostgreSQL client directly. CommandPrefix
// is a test-only direct-exec wrapper; no value is ever shell interpreted.
//
// Tenant is the tenant whose rows the dump reads. The Node role owns tables with
// FORCE ROW LEVEL SECURITY, so pg_dump must run with --enable-row-security and
// the tenant set. pg_dump is a separate process with its own session and no hook
// to run set_config in its transaction, so the setting travels in PGOPTIONS: the
// one session-level tenant setting. This connection goes straight to PostgreSQL;
// PgBouncer may reject the options startup parameter.
//
// Under row security a dump that misses the setting does not fail: pg_dump
// exits 0 with empty tenant tables, and the directory tables still make the
// archive look whole. So a Tenant dump first proves, over the same URL and
// startup parameter, that the server applies the setting and knows the tenant
// (verifyDumpTenant), and refuses otherwise.
type PostgresDump struct {
	URL            string
	Binary         string
	CommandPrefix  []string
	Tenant         tenant.ID
	commandFactory func(context.Context, string, ...string) *exec.Cmd
	// preflight replaces verifyDumpTenant in tests.
	preflight func(context.Context, *pgx.ConnConfig, tenant.ID) error
}

var (
	// ErrPostgresDumpTenantUnverified is a Tenant dump refused because the
	// server did not apply the tenant setting or does not hold the tenant.
	ErrPostgresDumpTenantUnverified = errors.New("PostgreSQL dump tenant setting is not in effect")
	// ErrPostgresDumpRowSecurity is pg_dump refusing a table that row-level
	// security would filter: a dump without Tenant of a forced-RLS schema.
	ErrPostgresDumpRowSecurity = errors.New("PostgreSQL dump was refused by row-level security")
)

// dumpTenantOptions is the startup option that carries the tenant, as
// PGOPTIONS for pg_dump and as the options runtime parameter for pgx.
func dumpTenantOptions(id tenant.ID) string {
	return "-c plainpost.tenant_id=" + id.String()
}

// verifyDumpTenant connects with config and requires that the session's tenant
// setting equals id and that the tenant directory holds id. A dropped options
// parameter leaves the setting empty; a wrong tenant is not in node_tenants.
func verifyDumpTenant(ctx context.Context, config *pgx.ConnConfig, id tenant.ID) error {
	connection, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return errors.New("PostgreSQL dump tenant preflight is unavailable")
	}
	defer connection.Close(context.Background())
	var applied, known bool
	err = connection.QueryRow(ctx, `SELECT coalesce(current_setting('plainpost.tenant_id', true), '') = $1,
  EXISTS (SELECT 1 FROM node_tenants WHERE tenant_id = plainpost_current_tenant())`, id.String()).Scan(&applied, &known)
	if err != nil {
		return fmt.Errorf("%w: preflight query failed", ErrPostgresDumpTenantUnverified)
	}
	if !applied {
		return fmt.Errorf("%w: the server did not apply the startup option", ErrPostgresDumpTenantUnverified)
	}
	if !known {
		return fmt.Errorf("%w: the database does not hold the tenant", ErrPostgresDumpTenantUnverified)
	}
	return nil
}

func (dump PostgresDump) Dump(ctx context.Context, writer io.Writer) error {
	if ctx == nil || writer == nil {
		return errors.New("PostgreSQL dump runner is unavailable")
	}
	authority, err := newPostgresAuthority(dump.URL, dump.CommandPrefix)
	if err != nil {
		return errors.New("PostgreSQL dump URL is invalid")
	}
	binary := dump.Binary
	if binary == "" {
		binary = "pg_dump"
	}
	version, err := authority.command(ctx, dump.commandFactory, binary, "--version")
	if err != nil {
		return errors.New("PostgreSQL dump binary is invalid")
	}
	versionOutput := &boundedCollector{remaining: postgresVersionOutputLimit}
	version.Env, version.Stdout, version.Stderr = authority.childEnv(false), versionOutput, &boundedDiscard{remaining: postgresStderrLimit}
	versionErr := version.Run()
	if versionOutput.exceeded || versionErr != nil || !postgresClientVersionMatches("pg_dump", versionOutput.Bytes()) {
		return fmt.Errorf("PostgreSQL dump client major is not %d", SupportedPostgreSQLMajor)
	}
	if !dump.Tenant.IsZero() {
		config, err := pgx.ParseConfig(authority.connectionURL.String())
		if err != nil {
			return errors.New("PostgreSQL dump URL is invalid")
		}
		config.RuntimeParams["options"] = dumpTenantOptions(dump.Tenant)
		preflight := dump.preflight
		if preflight == nil {
			preflight = verifyDumpTenant
		}
		if err := preflight(ctx, config, dump.Tenant); err != nil {
			return err
		}
	}
	arguments := []string{"--format=custom", "--no-owner", "--no-privileges"}
	if !dump.Tenant.IsZero() {
		arguments = append(arguments, "--enable-row-security")
	}
	arguments = append(arguments, "--dbname="+authority.commandURL.String())
	command, err := authority.command(ctx, dump.commandFactory, binary, arguments...)
	if err != nil {
		return errors.New("PostgreSQL dump binary is invalid")
	}
	command.Env = authority.childEnv(true)
	if !dump.Tenant.IsZero() {
		command.Env = append(command.Env, "PGOPTIONS="+dumpTenantOptions(dump.Tenant))
	}
	// stderr is kept only to classify the row-security refusal; it is never
	// returned or logged.
	stderr := &boundedCollector{remaining: postgresStderrLimit}
	command.Stdout, command.Stderr = writer, stderr
	if err := command.Run(); err != nil {
		if bytes.Contains(stderr.Bytes(), []byte("query would be affected by row-level security policy")) {
			return fmt.Errorf("pg_dump %d failed: %w", SupportedPostgreSQLMajor, ErrPostgresDumpRowSecurity)
		}
		return fmt.Errorf("pg_dump %d failed: %w", SupportedPostgreSQLMajor, err)
	}
	return nil
}

type boundedCollector struct {
	remaining int
	bytes.Buffer
	exceeded bool
}

func (collector *boundedCollector) Write(value []byte) (int, error) {
	original := len(value)
	if collector.remaining <= 0 {
		if len(value) > 0 {
			collector.exceeded = true
		}
		return original, nil
	}
	if len(value) > collector.remaining {
		_, _ = collector.Buffer.Write(value[:collector.remaining])
		collector.remaining = 0
		collector.exceeded = true
		return original, nil
	}
	collector.remaining -= len(value)
	_, _ = collector.Buffer.Write(value)
	return original, nil
}

type boundedDiscard struct{ remaining int }

func (discard *boundedDiscard) Write(value []byte) (int, error) {
	if len(value) > discard.remaining {
		discard.remaining = 0
	} else {
		discard.remaining -= len(value)
	}
	return len(value), nil
}
