package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// A production Node process may migrate only its fixed logical database under
// its restricted application role. Changing any URL authority below must make
// this test fail before pgx can dial an attacker-controlled fallback.
func TestValidateProductionURLRejectsNonNodeAuthorityBeforeDialing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		url       string
		wantError bool
	}{
		{
			name: "canonical Node authority",
			url:  "postgres://plainpost_sync_node@127.0.0.1:1/plainpost_sync_node?sslmode=verify-full",
		},
		{
			name:      "Central authority",
			url:       "postgres://plainpost_central@127.0.0.1:1/plainpost_central?sslmode=verify-full",
			wantError: true,
		},
		{
			name:      "superuser authority",
			url:       "postgres://postgres@127.0.0.1:1/plainpost_sync_node?sslmode=verify-full",
			wantError: true,
		},
		{
			name:      "cross database Node role",
			url:       "postgres://plainpost_sync_node@127.0.0.1:1/plainpost_central?sslmode=verify-full",
			wantError: true,
		},
		{
			name:      "fallback hosts",
			url:       "postgres://plainpost_sync_node@one:5432,two:5432/plainpost_sync_node?sslmode=verify-full",
			wantError: true,
		},
		{
			name:      "runtime user override",
			url:       "postgres://plainpost_sync_node@127.0.0.1:1/plainpost_sync_node?sslmode=verify-full&user=postgres",
			wantError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateProductionURL(tc.url)
			if (err != nil) != tc.wantError {
				t.Fatalf("ValidateProductionURL() error = %v, wantError %v", err, tc.wantError)
			}
			if err != nil && strings.Contains(err.Error(), "plainpost_sync_node@") {
				t.Fatalf("ValidateProductionURL() leaked the database URL: %v", err)
			}
		})
	}
}

// The hosted migrator (plainpost_node_migrator, BYPASSRLS, owner of the Node
// database) has its own URL validator with the runtime role's rules; the
// runtime validator, which serving uses, keeps refusing it.
func TestValidateProductionMigratorURLAcceptsOnlyTheMigrator(t *testing.T) {
	const migrator = "postgres://plainpost_node_migrator@127.0.0.1:1/plainpost_sync_node?sslmode=verify-full"
	if err := ValidateProductionMigratorURL(migrator); err != nil {
		t.Fatalf("ValidateProductionMigratorURL(migrator) = %v", err)
	}
	if ValidateProductionURL(migrator) == nil {
		t.Fatal("ValidateProductionURL accepted the migrator")
	}
	for name, raw := range map[string]string{
		"runtime role":          strings.Replace(migrator, "plainpost_node_migrator@", "plainpost_sync_node@", 1),
		"cross database":        strings.Replace(migrator, "/plainpost_sync_node?", "/plainpost_central?", 1),
		"plaintext":             strings.Replace(migrator, "verify-full", "disable", 1),
		"fallback hosts":        strings.Replace(migrator, "127.0.0.1:1", "one:5432,two:5432", 1),
		"runtime user override": migrator + "&user=postgres",
	} {
		if ValidateProductionMigratorURL(raw) == nil {
			t.Errorf("ValidateProductionMigratorURL accepted %s", name)
		}
	}
}

// Only the migration opener takes the migrator, and only in multi mode;
// the serving openers refuse its URL before dialing. A URL that passes the
// URL check reaches the live-role check, which fails here on port 1 with a
// different message.
func TestOpenProductionMigrationAuthorities(t *testing.T) {
	const (
		migrator      = "postgres://plainpost_node_migrator@127.0.0.1:1/plainpost_sync_node?sslmode=verify-full"
		runtime       = "postgres://plainpost_sync_node@127.0.0.1:1/plainpost_sync_node?sslmode=verify-full"
		urlRefusal    = "production Node database URL is unavailable"
		liveRoleCheck = "production Node database authority is unavailable"
	)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		open func() (*Repository, error)
		want string
	}{
		{"migrate as the migrator, multi", func() (*Repository, error) { return OpenProductionMigration(ctx, migrator, tenant.Multi) }, liveRoleCheck},
		{"migrate as the migrator, single", func() (*Repository, error) { return OpenProductionMigration(ctx, migrator, tenant.Single) }, urlRefusal},
		{"migrate as the runtime role, single", func() (*Repository, error) { return OpenProductionMigration(ctx, runtime, tenant.Single) }, liveRoleCheck},
		{"serve as the migrator", func() (*Repository, error) { return OpenProduction(ctx, migrator) }, urlRefusal},
		{"serve multi as the migrator", func() (*Repository, error) { return OpenProductionTenancy(ctx, migrator, tenant.Multi) }, urlRefusal},
		{"restored as the migrator", func() (*Repository, error) { return OpenProductionRestored(ctx, migrator) }, urlRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository, err := tc.open()
			if repository != nil {
				repository.Close()
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("open = %v, want %q", err, tc.want)
			}
		})
	}
}
