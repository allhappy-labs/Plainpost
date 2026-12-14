package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantexport"
)

// tenant-export never writes over an existing file and leaves no file
// behind when the export fails; both commands refuse single mode and a
// missing migration URL, and their failures carry fixed messages.
func TestOperationsTenantArchiveFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.tar")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	unavailable := &tenantexport.Exporter{}
	if err := exportTenantToFile(ctx, unavailable, tenant.NewID(), existing, &strings.Builder{}); err == nil {
		t.Fatal("export over an existing file succeeded")
	}
	if body, err := os.ReadFile(existing); err != nil || string(body) != "keep" {
		t.Fatalf("existing file = %q, %v", body, err)
	}
	failed := filepath.Join(dir, "failed.tar")
	if err := exportTenantToFile(ctx, unavailable, tenant.NewID(), failed, &strings.Builder{}); err == nil || err.Error() != "tenant export failed" {
		t.Fatalf("failed export = %v", err)
	}
	if _, err := os.Stat(failed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed export left its file: %v", err)
	}
	if err := importTenantFromFile(ctx, unavailable, filepath.Join(dir, "missing.tar"), &strings.Builder{}); err == nil || err.Error() != "tenant import: the input file cannot be read" {
		t.Fatalf("import of a missing file = %v", err)
	}
	if _, _, err := openOperationsTenantArchive(ctx, config.Config{Tenancy: tenant.Single}); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_TENANCY=multi") {
		t.Fatalf("single mode = %v", err)
	}
	if _, _, err := openOperationsTenantArchive(ctx, config.Config{Tenancy: tenant.Multi}); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE") {
		t.Fatalf("no migration URL = %v", err)
	}
	if err := removeMovedTenant(ctx, unavailable, tenant.NewID(), "https://a-host.tail0000.ts.net", tenantRemoveConfirmation{importReceipt: "abc"}, &strings.Builder{}); err == nil || err.Error() != "tenant remove-moved failed" {
		t.Fatalf("remove-moved without a repository = %v", err)
	}
	if err := removeMovedTenant(ctx, unavailable, tenant.NewID(), "https://a-host.tail0000.ts.net", tenantRemoveConfirmation{restoreArchive: filepath.Join(dir, "missing.tar")}, &strings.Builder{}); err == nil || err.Error() != "tenant remove-moved: the restore archive cannot be read; nothing was changed" {
		t.Fatalf("remove-moved with a missing archive = %v", err)
	}
	for refusal, want := range map[error]string{
		nodepostgres.ErrTenantNotMoving:      "tenant remove-moved: the tenant is not being moved; begin the move (POST …/move/begin) before its export",
		nodepostgres.ErrTenantStillRunning:   "tenant remove-moved: a runtime still holds the tenant; it lets go within one lease term, run the command again",
		tenantexport.ErrTenantHeld:           "tenant remove-moved: a runtime still holds the tenant; run the command again",
		nodepostgres.ErrEraseScheduled:       "tenant remove-moved: an erase schedule is in force on the source; cancel it first, or the moved tenant loses it",
		nodepostgres.ErrTenantErased:         "tenant remove-moved: the tenant has an erase receipt; the erase saga owns it",
		nodepostgres.ErrInstallationTenant:   "tenant remove-moved: the installation tenant is never removed",
		tenantexport.ErrOriginMismatch:       "tenant remove-moved: --origin does not match the tenant's recorded origin; nothing was changed",
		tenantexport.ErrMoveUnconfirmed:      "tenant remove-moved: the confirmation does not match this cell's copy (another archive, or the tenant changed after its export); nothing was changed",
		errors.New("pq: tenant 1234 origin"): "tenant remove-moved failed",
	} {
		if got := operationsTenantRemoveFailure(refusal).Error(); got != want {
			t.Errorf("remove-moved failure for %v = %q, want %q", refusal, got, want)
		}
	}
	if got, want := operationsTenantArchiveFailure("tenant export", nodepostgres.ErrEraseScheduled).Error(), "tenant export: an erase schedule is in force; clear it first"; got != want {
		t.Errorf("erase schedule refusal = %q, want %q", got, want)
	}
	for _, refusal := range []error{nodepostgres.ErrTenantErased, nodepostgres.ErrTenantExists, tenantexport.ErrInvalidArchive, tenantexport.ErrSchemaVersion, errors.New("pq: tenant 1234 origin https://x")} {
		message := operationsTenantArchiveFailure("tenant import", refusal).Error()
		if strings.Contains(message, "1234") || strings.Contains(message, "https://") || !strings.HasPrefix(message, "tenant import") {
			t.Errorf("failure message %q", message)
		}
	}
}
