package tenantexport_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantexport"
)

const sharedAccount = "a0000000-0000-4000-8000-00000000000a"

// directoryRows is tenant id's rows in the tables outside the archive, read as
// the superuser.
func (f *fixture) directoryRows(t *testing.T, c *cell, id tenant.ID) map[string]int64 {
	t.Helper()
	return f.counts(t, c, []string{"node_tenants", "node_tenant_runtime_leases", "node_tenant_erase_schedules", "node_tenant_erasures"}, id)
}

// Two tenants may hold one account ID and one blob ID: the attachment triggers
// must tell them apart themselves, because the migrator's cascade bypasses RLS.
// B's blob is made to hold A's ID with no binding of its own (written with
// triggers off), the one shape node_schedule_unreferenced_attachment_blob's
// UPDATE would reach: A's unbinding must not mark it deleting.
func TestLiveRemoveMovedOfASharedAccountAndBlobTakesOnlyTheMovedTenant(t *testing.T) {
	f := newFixture(t)
	source := f.newCellAs(t, true)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", sharedAccount, 0xa1)
	b := f.seed(t, source, "b-host.tail0000.ts.net", sharedAccount, 0xb1)
	shareAvailableBlob(t, f, source, a, b)
	tables := tableNames(t, source.runtime)
	digestB := f.digests(t, source, tables, b.record.ID)
	directoryB := f.directoryRows(t, source, b.record.ID)
	if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Suspended); err != nil {
		t.Fatal(err)
	}
	removed, err := source.migratorExporter().RemoveMoved(ctx, a.record.ID, originOf(t, source, a.record.ID), receiptOf(t, export(t, source.exporter(), a.record.ID)), 200*time.Millisecond)
	if err != nil || !removed {
		t.Fatalf("RemoveMoved = %t, %v", removed, err)
	}
	for table, count := range f.counts(t, source, tables, a.record.ID) {
		if count != 0 {
			t.Errorf("%s holds %d of A's rows after the removal", table, count)
		}
	}
	for table, count := range f.directoryRows(t, source, a.record.ID) {
		if count != 0 {
			t.Errorf("%s holds %d of A's rows after the removal", table, count)
		}
	}
	for table, digest := range digestB {
		if f.digest(t, source, table, b.record.ID) != digest {
			t.Errorf("%s: B's rows changed", table)
		}
	}
	if got := f.directoryRows(t, source, b.record.ID); !equalCounts(got, directoryB) {
		t.Fatalf("B's directory rows:\n got %v\nwant %v", got, directoryB)
	}
	if namespaceEmpty(t, source, b.record.ID) {
		t.Fatal("the removal took B's objects")
	}
	if !namespaceEmpty(t, source, a.record.ID) {
		t.Fatal("the removal left A's objects")
	}
}

// shareAvailableBlob gives B's available blob of message-1 the ID of A's and
// takes away its binding and descriptor link.
func shareAvailableBlob(t *testing.T, f *fixture, c *cell, a, b seeded) {
	t.Helper()
	ctx := context.Background()
	tx, err := c.sql.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var blobA, blobB []byte
	read := func(id tenant.ID, into *[]byte) {
		t.Helper()
		if err := tx.QueryRow(ctx, "SELECT blob_id FROM node_attachments WHERE tenant_id = $1 AND message_id = 'message-1'", id.String()).Scan(into); err != nil {
			t.Fatalf("message-1's blob: %v", err)
		}
	}
	read(a.record.ID, &blobA)
	read(b.record.ID, &blobB)
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{"SET LOCAL session_replication_role = replica", nil},
		{"UPDATE node_attachments SET hydrated = false, content_digest = NULL, actual_size = NULL, blob_id = NULL WHERE tenant_id = $1 AND message_id = 'message-1'", []any{b.record.ID.String()}},
		{"DELETE FROM node_attachment_bindings WHERE tenant_id = $1 AND blob_id = $2", []any{b.record.ID.String(), blobB}},
		{"UPDATE node_attachment_blobs SET blob_id = $2 WHERE tenant_id = $1 AND blob_id = $3", []any{b.record.ID.String(), blobA, blobB}},
	} {
		if _, err := tx.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatalf("%s: %v", statement.sql, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// An account ID another tenant holds is no reason to refuse an import: account
// IDs are unique per tenant only. The migrator's import succeeds, with nothing
// read or changed across tenants.
func TestLiveImportAsMigratorOfAVictimsAccountSucceedsAndLeavesTheVictimUntouched(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCellAs(t, true)
	victim := f.seed(t, destination, "victim-host.tail0000.ts.net", sharedAccount, 0xb1)
	incoming := f.seed(t, source, "incoming-host.tail0000.ts.net", sharedAccount, 0xa1)
	archive := export(t, source.exporter(), incoming.record.ID)
	tables := tableNames(t, destination.runtime)
	digests := f.digests(t, destination, tables, victim.record.ID)
	want := f.digests(t, source, tables, incoming.record.ID)
	if _, err := destination.migratorExporter().Import(context.Background(), bytes.NewReader(archive)); err != nil {
		t.Fatalf("migrator Import of a shared account ID = %v", err)
	}
	for table, digest := range digests {
		if f.digest(t, destination, table, victim.record.ID) != digest {
			t.Errorf("%s: the victim's rows changed", table)
		}
	}
	for table, digest := range want {
		if f.digest(t, destination, table, incoming.record.ID) != digest {
			t.Errorf("%s: the imported rows differ", table)
		}
	}
}

// The admin route, as the runtime role: RLS confines the triggers, so the
// import succeeds and the victim's rows stay as they were.
func TestLiveImportAsRuntimeRoleOfAVictimsAccountLeavesTheVictimUntouched(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCellAs(t, true)
	victim := f.seed(t, destination, "victim-host.tail0000.ts.net", sharedAccount, 0xb1)
	forged := f.seed(t, source, "forged-host.tail0000.ts.net", sharedAccount, 0xa1)
	archive := export(t, source.exporter(), forged.record.ID)
	tables := tableNames(t, destination.runtime)
	digests := f.digests(t, destination, tables, victim.record.ID)
	response := serve(destination.adminHandler(destination.keys, destination.exporter()), http.MethodPost, "/admin/v1/tenants/import", "application/vnd.plainpost.tenant-archive", archive)
	if response.Code != http.StatusCreated {
		t.Fatalf("admin import = %d %s", response.Code, response.Body)
	}
	for table, digest := range digests {
		if f.digest(t, destination, table, victim.record.ID) != digest {
			t.Errorf("%s: the victim's rows changed", table)
		}
	}
}

// A forged archive whose rows name a victim's tenant_id is refused whichever
// role imports, though the manifest is the forger's own: nothing checks a
// signature (an archive has none), every row is checked against the manifest.
func TestLiveForgedRowsOfAVictimTenantAreRefused(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCellAs(t, true)
	ctx := context.Background()
	// The victim exists in the destination under the same ID as the rows.
	a := f.seed(t, source, "a-host.tail0000.ts.net", sharedAccount, 0xa1)
	archive := export(t, source.exporter(), a.record.ID)
	if _, err := destination.runtime.CreateTenantWithID(ctx, a.record.ID, "https://victim-host.tail0000.ts.net:443"); err != nil {
		t.Fatal(err)
	}
	forged := editManifest(t, archive, func(manifest map[string]any) {
		manifest["tenant"] = tenant.NewID().String()
		manifest["origin"] = "https://forger-host.tail0000.ts.net:443"
	})
	for name, check := range map[string]struct {
		exporter *tenantexport.Exporter
		reason   string
	}{
		"migrator": {destination.migratorExporter(), "rows of another tenant"},
		"runtime":  {destination.exporter(), "row-level security"},
	} {
		_, err := check.exporter.Import(ctx, bytes.NewReader(forged))
		if !errors.Is(err, tenantexport.ErrInvalidArchive) || !strings.Contains(err.Error(), check.reason) {
			t.Fatalf("%s Import of rows of another tenant = %v, want ErrInvalidArchive for %q", name, err, check.reason)
		}
	}
	var count int64
	if err := f.base.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{destination.schema, "node_accounts"}.Sanitize()+" WHERE tenant_id = $1", a.record.ID.String()).Scan(&count); err != nil || count != 0 {
		t.Fatalf("the victim's node_accounts rows = %d, %v; want none", count, err)
	}
	if rows := f.tenantRows(t, destination); rows != 1 {
		t.Fatalf("tenants after the refusals = %d, want the victim alone", rows)
	}
}
