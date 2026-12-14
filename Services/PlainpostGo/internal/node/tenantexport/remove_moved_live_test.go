package tenantexport_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantexport"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/google/uuid"
)

// I1: after a move, the source copy is removed without an erase: no
// receipt, no provider drain, no key destruction. Only a tenant under the
// move's hold that no runtime holds is removed, as the migrator (NL-3).
func TestLiveRemoveMovedTenant(t *testing.T) {
	f := newFixture(t)
	source := f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	b := f.seed(t, source, "b-host.tail0000.ts.net", "b0000000-0000-4000-8000-00000000000b", 0xb1)
	tables := tableNames(t, source.runtime)
	wantA, wantB := f.counts(t, source, tables, a.record.ID), f.counts(t, source, tables, b.record.ID)
	remover := source.migratorExporter()
	const wait = 200 * time.Millisecond
	originA := originOf(t, source, a.record.ID)

	// A tenant that is not held for a move is refused whatever its lifecycle, suspended included (a suspended
	// tenant still syncs and serves), and nothing changes.
	for _, lifecycle := range []tenant.Lifecycle{tenant.Active, tenant.Paused, tenant.Suspended} {
		if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, lifecycle); err != nil {
			t.Fatal(err)
		}
		if removed, err := remover.RemoveMoved(ctx, a.record.ID, originA, tenantexport.MoveConfirmation{}, wait); !errors.Is(err, nodepostgres.ErrTenantNotMoving) || removed {
			t.Fatalf("RemoveMoved of a %s tenant without the hold = %t, %v; want ErrTenantNotMoving", lifecycle, removed, err)
		}
		if record, _, _ := source.runtime.TenantDirectory(0).ByID(ctx, a.record.ID); record.Lifecycle != lifecycle {
			t.Fatalf("lifecycle after the refusal = %s, want %s", record.Lifecycle, lifecycle)
		}
	}
	if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Suspended); err != nil {
		t.Fatal(err)
	}
	// N2: the origin must be given and must match the record exactly; a
	// refusal changes nothing.
	for _, wrong := range []string{"", "https://b-host.tail0000.ts.net", strings.ToUpper(originA), originA + "/"} {
		if removed, err := remover.RemoveMoved(ctx, a.record.ID, wrong, tenantexport.MoveConfirmation{}, wait); !errors.Is(err, tenantexport.ErrOriginMismatch) || removed {
			t.Fatalf("RemoveMoved with origin %q = %t, %v; want ErrOriginMismatch", wrong, removed, err)
		}
		if record, _, _ := source.runtime.TenantDirectory(0).ByID(ctx, a.record.ID); record.Lifecycle != tenant.Suspended {
			t.Fatalf("lifecycle after the origin refusal = %s, want suspended", record.Lifecycle)
		}
		if got := f.counts(t, source, tables, a.record.ID); !equalCounts(got, wantA) {
			t.Fatalf("A's rows after the origin refusal:\n got %v\nwant %v", got, wantA)
		}
	}
	// A runtime holds the tenant when its move begins: until that runtime lets go, the tenant is neither
	// exported nor removed, with every row and object kept, no receipt and its lifecycle as it was.
	claims, err := source.runtime.ClaimTenantRuntimes(ctx, "remove-test", "https://holder.invalid", time.Hour, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	var claim nodepostgres.TenantRuntimeClaim
	for _, held := range claims {
		if held.Tenant == a.record.ID {
			claim = held
		}
	}
	if claim.Tenant.IsZero() {
		t.Fatalf("the test runtime holds %v, not tenant A", claims)
	}
	beginMove(t, source, a.record.ID)
	if err := source.exporter().Export(ctx, a.record.ID, io.Discard); !errors.Is(err, nodepostgres.ErrTenantStillRunning) {
		t.Fatalf("Export of a held tenant a runtime still runs = %v; want ErrTenantStillRunning", err)
	}
	if removed, err := remover.RemoveMoved(ctx, a.record.ID, originA, tenantexport.MoveConfirmation{}, wait); !errors.Is(err, nodepostgres.ErrTenantStillRunning) || removed {
		t.Fatalf("RemoveMoved of a tenant a runtime still runs = %t, %v; want ErrTenantStillRunning", removed, err)
	}
	if got := f.counts(t, source, tables, a.record.ID); !equalCounts(got, wantA) {
		t.Fatalf("A's rows after the refusal:\n got %v\nwant %v", got, wantA)
	}
	if empty := namespaceEmpty(t, source, a.record.ID); empty {
		t.Fatal("A's objects are gone after the refusal")
	}
	if _, found, err := source.runtime.TenantErasure(ctx, a.record.ID); err != nil || found {
		t.Fatalf("receipt after the refusal = %t, %v", found, err)
	}
	if record, _, _ := source.runtime.TenantDirectory(0).ByID(ctx, a.record.ID); record.Lifecycle != tenant.Suspended {
		t.Fatalf("lifecycle after the refusal = %s, want suspended", record.Lifecycle)
	}
	// The hold takes the tenant out of every round: the holder's next one neither renews nor returns A, and no
	// other claim takes it.
	again, err := source.runtime.ClaimTenantRuntimes(ctx, "remove-test", "https://holder.invalid", time.Hour, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, held := range again {
		if held.Tenant == a.record.ID {
			t.Fatalf("the holder's next round renewed A: %v", again)
		}
	}
	if others, err := source.runtime.ClaimTenantRuntimes(ctx, "another-holder", "https://other.invalid", time.Hour, 10, nil); err != nil {
		t.Fatal(err)
	} else {
		for _, held := range others {
			if held.Tenant == a.record.ID {
				t.Fatalf("another holder claimed the held tenant: %v", others)
			}
		}
	}

	// The holder lets go (its node stops once the tenant leaves its rounds): the tenant is exported, and
	// removed with that export's receipt.
	if err := source.runtime.ReleaseTenantRuntime(ctx, "remove-test", claim); err != nil {
		t.Fatal(err)
	}
	archive := export(t, source.exporter(), a.record.ID)
	confirmed := receiptOf(t, archive)
	destroys := f.transit.Calls("delete")
	removed, err := remover.RemoveMoved(ctx, a.record.ID, originA, confirmed, wait)
	if err != nil || !removed {
		t.Fatalf("RemoveMoved = %t, %v", removed, err)
	}
	if rows := f.count(t, source, "node_tenant_keys", a.record.ID); rows != 0 {
		t.Fatalf("A's node_tenant_keys rows = %d after the removal", rows)
	}
	for table, count := range f.counts(t, source, tables, a.record.ID) {
		if count != 0 {
			t.Errorf("%s holds %d of A's rows after the removal", table, count)
		}
	}
	if empty := namespaceEmpty(t, source, a.record.ID); !empty {
		t.Fatal("A's namespace holds objects after the removal")
	}
	if _, found, err := source.runtime.TenantErasure(ctx, a.record.ID); err != nil || found {
		t.Fatalf("receipt after the removal = %t, %v; want none (the ID lives on elsewhere)", found, err)
	}
	// The key is untouched: no Transit delete, and the key still exists.
	if f.transit.Calls("delete") != destroys || !f.transit.KeyExists(tenantkeys.TransitKeyName(a.record.ID)) {
		t.Fatalf("Transit deletes %d -> %d, key exists %t; want the key untouched", destroys, f.transit.Calls("delete"), f.transit.KeyExists(tenantkeys.TransitKeyName(a.record.ID)))
	}
	// B is untouched.
	if got := f.counts(t, source, tables, b.record.ID); !equalCounts(got, wantB) {
		t.Fatalf("B's rows changed:\n got %v\nwant %v", got, wantB)
	}
	// Idempotent: a repeat finds nothing to remove.
	if removed, err := remover.RemoveMoved(ctx, a.record.ID, originA, confirmed, wait); err != nil || removed {
		t.Fatalf("repeated RemoveMoved = %t, %v; want nothing removed", removed, err)
	}

	// The same archive imports again (the move back), and reads under the
	// same Transit key.
	record, err := source.exporter().Import(ctx, bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("Import after the removal: %v", err)
	}
	if record.ID != a.record.ID || record.Lifecycle != tenant.Suspended {
		t.Fatalf("imported record = %+v", record)
	}
	if got := f.counts(t, source, tables, a.record.ID); !equalCounts(got, wantA) {
		t.Fatalf("re-imported counts:\n got %v\nwant %v", got, wantA)
	}
	if message, err := source.runtime.ReadMessage(a.ctx, a.account, "message-2"); err != nil || message.Body != "second body" {
		t.Fatalf("ReadMessage after the move back = %+v, %v", message, err)
	}
	reader, err := source.attachments(t, a).Open(a.ctx, a.ref(t, "message-1"))
	if err != nil {
		t.Fatalf("attachment Open after the move back: %v", err)
	}
	got, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || string(got) != partBody {
		t.Fatalf("attachment = %q, %v", got, err)
	}
}

// A crash between the namespace and the row deletion resumes: the tenant
// is left erasing with no receipt, and a second run finishes it. An erasing
// tenant with a receipt belongs to the erase saga, and the installation
// tenant and unknown IDs are never removed.
func TestLiveRemoveMovedResumesAndRefusesErasedTenants(t *testing.T) {
	f := newFixture(t)
	source := f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	b := f.seed(t, source, "b-host.tail0000.ts.net", "b0000000-0000-4000-8000-00000000000b", 0xb1)
	remover := source.migratorExporter()
	// The crash: lifecycle erasing written, namespace gone, row kept.
	if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	store, err := source.blobs(ctx, a.record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteNamespace(ctx, attachment.TenantNamespace(a.record.ID)); err != nil {
		t.Fatal(err)
	}
	if removed, err := remover.RemoveMoved(ctx, a.record.ID, originOf(t, source, a.record.ID), tenantexport.MoveConfirmation{}, time.Second); err != nil || !removed {
		t.Fatalf("resumed RemoveMoved = %t, %v", removed, err)
	}
	if rows := f.count(t, source, "node_accounts", a.record.ID); rows != 0 {
		t.Fatalf("A's accounts after the resume = %d", rows)
	}
	// B is erasing through the saga's receipt: refused, untouched.
	if _, err := source.runtime.RequestTenantErase(ctx, b.record.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if removed, err := remover.RemoveMoved(ctx, b.record.ID, originOf(t, source, b.record.ID), tenantexport.MoveConfirmation{}, time.Second); !errors.Is(err, nodepostgres.ErrTenantErased) || removed {
		t.Fatalf("RemoveMoved of a tenant with a receipt = %t, %v; want ErrTenantErased", removed, err)
	}
	if rows := f.count(t, source, "node_accounts", b.record.ID); rows == 0 {
		t.Fatal("B's rows are gone")
	}
	if removed, err := remover.RemoveMoved(ctx, tenant.NewID(), "https://x-host.tail0000.ts.net", tenantexport.MoveConfirmation{}, time.Second); err != nil || removed {
		t.Fatalf("RemoveMoved of an unknown tenant = %t, %v", removed, err)
	}
	installation, err := source.migrator.InstallationTenant(ctx)
	if err == nil {
		if removed, err := remover.RemoveMoved(ctx, installation.ID, "https://x-host.tail0000.ts.net", tenantexport.MoveConfirmation{}, time.Second); err == nil || removed {
			t.Fatalf("RemoveMoved of the installation tenant = %t, %v", removed, err)
		}
	}
}

// receiptOf is the confirmation carrying the receipt an import of archive answers.
func receiptOf(t *testing.T, archive []byte) tenantexport.MoveConfirmation {
	t.Helper()
	receipt, err := tenantexport.ImportReceiptOfArchiveForTest(context.Background(), archiveKeys, bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	return tenantexport.MoveConfirmation{ImportReceipt: receipt}
}

// A removal needs proof of the move: the destination's own receipt, equal to
// what an export of this copy would give now, or for a restore in place a
// complete archive of this tenant. Every refusal changes nothing.
func TestLiveRemoveMovedRefusesWithoutAMatchingConfirmation(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	b := f.seed(t, source, "b-host.tail0000.ts.net", "b0000000-0000-4000-8000-00000000000b", 0xb1)
	tables := tableNames(t, source.runtime)
	remover := source.migratorExporter()
	origin := originOf(t, source, a.record.ID)
	exportedActive := export(t, source.exporter(), a.record.ID)
	endMove(t, source, a.record.ID) // that move is called off; the tenant is suspended and moved again below
	for _, id := range []tenant.ID{a.record.ID, b.record.ID} {
		if err := source.runtime.SetTenantLifecycle(ctx, id, tenant.Suspended); err != nil {
			t.Fatal(err)
		}
	}
	archive := export(t, source.exporter(), a.record.ID)
	archiveB := export(t, source.exporter(), b.record.ID)
	want := f.counts(t, source, tables, a.record.ID)
	refused := map[string]tenantexport.MoveConfirmation{
		"none":                   {},
		"made up":                {ImportReceipt: strings.Repeat("0", 64)},
		"another tenant's":       receiptOf(t, archiveB),
		"exported while active":  receiptOf(t, exportedActive),
		"both":                   {ImportReceipt: receiptOf(t, archive).ImportReceipt, RestoreArchive: bytes.NewReader(archive)},
		"restore of another":     {RestoreArchive: bytes.NewReader(archiveB)},
		"restore cut short":      {RestoreArchive: bytes.NewReader(archive[:len(archive)/2])},
		"restore not an archive": {RestoreArchive: strings.NewReader("not an archive")},
	}
	for name, confirmation := range refused {
		if removed, err := remover.RemoveMoved(ctx, a.record.ID, origin, confirmation, 200*time.Millisecond); !errors.Is(err, tenantexport.ErrMoveUnconfirmed) || removed {
			t.Fatalf("RemoveMoved with %s = %t, %v; want ErrMoveUnconfirmed", name, removed, err)
		}
		if record, _, _ := source.runtime.TenantDirectory(0).ByID(ctx, a.record.ID); record.Lifecycle != tenant.Suspended {
			t.Fatalf("lifecycle after the %s refusal = %s, want suspended", name, record.Lifecycle)
		}
		if got := f.counts(t, source, tables, a.record.ID); !equalCounts(got, want) {
			t.Fatalf("rows after the %s refusal:\n got %v\nwant %v", name, got, want)
		}
	}
	if empty := namespaceEmpty(t, source, a.record.ID); empty {
		t.Fatal("A's objects are gone after the refusals")
	}

	// The real flow: the destination's import answers the receipt, and the
	// source accepts it because its copy has not changed since the export.
	_, receipt, err := destination.migratorExporter().ImportWithReceipt(ctx, bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("ImportWithReceipt: %v", err)
	}
	if want := receiptOf(t, archive).ImportReceipt; receipt != want {
		t.Fatalf("receipt = %q, want %q", receipt, want)
	}
	if removed, err := remover.RemoveMoved(ctx, a.record.ID, origin, tenantexport.MoveConfirmation{ImportReceipt: receipt}, 200*time.Millisecond); err != nil || !removed {
		t.Fatalf("RemoveMoved with the import's receipt = %t, %v", removed, err)
	}

	// A restore in place has no import before it: B's complete archive stands in.
	originB := originOf(t, source, b.record.ID)
	if removed, err := remover.RemoveMoved(ctx, b.record.ID, originB, tenantexport.MoveConfirmation{RestoreArchive: bytes.NewReader(archiveB)}, 200*time.Millisecond); err != nil || !removed {
		t.Fatalf("RemoveMoved with a restore archive = %t, %v", removed, err)
	}
	if _, err := source.migratorExporter().Import(ctx, bytes.NewReader(archiveB)); err != nil {
		t.Fatalf("restore import: %v", err)
	}
}

// A copy that changed after its export is not what the destination holds: the
// receipt no longer matches, whichever way the row counts moved, and also when
// they did not move at all. The receipt used to compare row counts only, so a
// row edited in place went unseen and the source was deleted while it held
// newer data (NL-3); it now covers each table's rows.
func TestLiveRemoveMovedRefusesACopyChangedAfterItsExport(t *testing.T) {
	f := newFixture(t)
	source := f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Suspended); err != nil {
		t.Fatal(err)
	}
	remover := source.migratorExporter()
	confirmed := receiptOf(t, export(t, source.exporter(), a.record.ID))
	origin := originOf(t, source, a.record.ID)
	tables := tableNames(t, source.runtime)
	before := f.counts(t, source, tables, a.record.ID)
	edited, err := source.sql.Exec(ctx, "UPDATE node_messages SET received_at = received_at + interval '1 second' WHERE tenant_id = $1", a.record.ID.String())
	if err != nil || edited.RowsAffected() == 0 {
		t.Fatalf("edit a message in place = %d rows, %v", edited.RowsAffected(), err)
	}
	if got := f.counts(t, source, tables, a.record.ID); !equalCounts(got, before) {
		t.Fatalf("the in-place edit moved a row count:\n got %v\nwant %v", got, before)
	}
	if removed, err := remover.RemoveMoved(ctx, a.record.ID, origin, confirmed, 200*time.Millisecond); !errors.Is(err, tenantexport.ErrMoveUnconfirmed) || removed {
		t.Fatalf("RemoveMoved of a copy edited in place = %t, %v; want ErrMoveUnconfirmed", removed, err)
	}
	// Put back, it is the exported copy again.
	if _, err := source.sql.Exec(ctx, "UPDATE node_messages SET received_at = received_at - interval '1 second' WHERE tenant_id = $1", a.record.ID.String()); err != nil {
		t.Fatal(err)
	}
	if again := receiptOf(t, export(t, source.exporter(), a.record.ID)); again.ImportReceipt != confirmed.ImportReceipt {
		t.Fatal("the same rows gave another receipt")
	}
	if rows := f.count(t, source, "node_google_discovery_generations", a.record.ID); rows == 0 {
		t.Fatal("the seed holds no row to change")
	}
	if _, err := source.sql.Exec(ctx, "DELETE FROM node_google_discovery_generations WHERE tenant_id = $1", a.record.ID.String()); err != nil {
		t.Fatal(err)
	}
	if removed, err := remover.RemoveMoved(ctx, a.record.ID, originOf(t, source, a.record.ID), confirmed, 200*time.Millisecond); !errors.Is(err, tenantexport.ErrMoveUnconfirmed) || removed {
		t.Fatalf("RemoveMoved of a changed copy = %t, %v; want ErrMoveUnconfirmed", removed, err)
	}
}

// originOf is tenant id's recorded origin.
func originOf(t *testing.T, c *cell, id tenant.ID) string {
	t.Helper()
	record, found, err := c.runtime.TenantDirectory(0).ByID(context.Background(), id)
	if err != nil || !found {
		t.Fatalf("tenant %s: %t, %v", id, found, err)
	}
	return record.Origin
}

// Concern 2: RemoveMoved locks the tenant's row before it checks the move's
// hold and writes erasing, so an end of the move that holds the row is not
// overwritten: the command waits, then sees a tenant that is no longer held
// and refuses.
func TestLiveRemoveMovedDoesNotOverwriteAConcurrentEndOfTheMove(t *testing.T) {
	f := newFixture(t)
	source := f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Suspended); err != nil {
		t.Fatal(err)
	}
	remover := source.migratorExporter()
	origin := originOf(t, source, a.record.ID)
	confirmed := receiptOf(t, export(t, source.exporter(), a.record.ID))
	tx, err := source.sql.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// The move is being called off: its write holds the row, not yet committed.
	if _, err := tx.Exec(ctx, "SELECT plainpost_end_tenant_move($1)", a.record.ID.String()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var removed bool
	var removeErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		removed, removeErr = remover.RemoveMoved(ctx, a.record.ID, origin, confirmed, time.Second)
	}()
	time.Sleep(500 * time.Millisecond)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if !errors.Is(removeErr, nodepostgres.ErrTenantNotMoving) || removed {
		t.Fatalf("RemoveMoved beside the end of the move = %t, %v; want ErrTenantNotMoving", removed, removeErr)
	}
	if record, _, _ := source.runtime.TenantDirectory(0).ByID(ctx, a.record.ID); record.Lifecycle != tenant.Suspended {
		t.Fatalf("lifecycle after the race = %s; the end of the move was overwritten", record.Lifecycle)
	}
	if move, _, err := source.runtime.TenantMove(ctx, a.record.ID); err != nil || move.Since != nil {
		t.Fatalf("hold after the race = %+v, %v; want none", move, err)
	}
}

// A tenant with an erase schedule in force is not removed: the delete would
// drop the schedule row and the destination has none. Cancelled, the removal
// goes through.
func TestLiveRemoveMovedRefusesAnEraseSchedule(t *testing.T) {
	f := newFixture(t)
	source := f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	remover := source.migratorExporter()
	origin := originOf(t, source, a.record.ID)
	if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Suspended); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, _, err := source.runtime.SetTenantEraseSchedule(ctx, a.record.ID, uuid.New(), nodepostgres.EraseScheduleReasonStartOver, now.Add(time.Hour), now); err != nil {
		t.Fatal(err)
	}
	if removed, err := remover.RemoveMoved(ctx, a.record.ID, origin, tenantexport.MoveConfirmation{}, 200*time.Millisecond); !errors.Is(err, nodepostgres.ErrEraseScheduled) || removed {
		t.Fatalf("RemoveMoved with a schedule = %t, %v; want ErrEraseScheduled", removed, err)
	}
	if record, _, _ := source.runtime.TenantDirectory(0).ByID(ctx, a.record.ID); record.Lifecycle != tenant.Suspended {
		t.Fatalf("lifecycle after the refusal = %s, want suspended", record.Lifecycle)
	}
	if _, _, err := source.runtime.CancelTenantEraseSchedule(ctx, a.record.ID, "operator", now); err != nil {
		t.Fatal(err)
	}
	if removed, err := remover.RemoveMoved(ctx, a.record.ID, origin, receiptOf(t, export(t, source.exporter(), a.record.ID)), 200*time.Millisecond); err != nil || !removed {
		t.Fatalf("RemoveMoved after the cancel = %t, %v", removed, err)
	}
}

// A tenant with an erase schedule in force is not held for a move (the
// schedule would not travel), and MarkMovedSourceErasing refuses a tenant
// that is not held, inside its own transaction, leaving the lifecycle
// unchanged.
func TestLiveMarkMovedSourceErasingNeedsTheMoveHold(t *testing.T) {
	f := newFixture(t)
	source := f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Suspended); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, _, err := source.runtime.SetTenantEraseSchedule(ctx, a.record.ID, uuid.New(), nodepostgres.EraseScheduleReasonStartOver, now.Add(time.Hour), now); err != nil {
		t.Fatal(err)
	}
	if err := source.runtime.BeginTenantMove(ctx, a.record.ID); !errors.Is(err, nodepostgres.ErrEraseScheduled) {
		t.Fatalf("BeginTenantMove with a schedule = %v; want ErrEraseScheduled", err)
	}
	if _, err := source.migrator.MarkMovedSourceErasing(ctx, a.record.ID); !errors.Is(err, nodepostgres.ErrTenantNotMoving) {
		t.Fatalf("MarkMovedSourceErasing without the hold = %v; want ErrTenantNotMoving", err)
	}
	if record, _, _ := source.runtime.TenantDirectory(0).ByID(ctx, a.record.ID); record.Lifecycle != tenant.Suspended {
		t.Fatalf("lifecycle after the refusal = %s, want suspended", record.Lifecycle)
	}
}
