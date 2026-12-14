package postgres

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// emptyCopy is a COPY binary stream of no rows: the signature, flags and
// header extension, then the trailer.
var emptyCopy = append([]byte("PGCOPY\n\xff\r\n\x00"), 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff)

// restoreEmpty copies every tenant table with no rows.
func restoreEmpty(ctx context.Context) func(*TenantRestore) error {
	return func(restore *TenantRestore) error {
		for _, table := range restore.Tables() {
			if err := restore.CopyTable(ctx, table.Name, table.Columns, 0, bytes.NewReader(emptyCopy)); err != nil {
				return err
			}
		}
		return nil
	}
}

// A failed COMMIT is settled by a fresh read of the directory: a tenant
// that exists committed (no undo, its record returned); one that does not,
// did not (undo runs); and when the read fails as well, the outcome is
// unknown and undo does not run.
func TestLiveRestoreTenantSettlesAFailedCommit(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	target := func(host string) TenantRestoreTarget {
		version, err := f.runtime.TenantSchemaVersion(ctx, tenant.NewID())
		if err != nil {
			t.Fatal(err)
		}
		return TenantRestoreTarget{ID: tenant.NewID(), Origin: "https://" + host + ":443", Lifecycle: tenant.Active, SchemaVersion: version}
	}
	exists := func(id tenant.ID) bool {
		_, found, err := f.runtime.TenantDirectory(0).ByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	connectionLost := errors.New("connection reset during COMMIT")
	t.Cleanup(func() { f.runtime.restoreCommit = nil })

	// The server committed; the client saw an error.
	f.runtime.restoreCommit = func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return connectionLost
	}
	committed := target("committed.tail0000.ts.net")
	undone := false
	record, err := f.runtime.RestoreTenant(ctx, committed, restoreEmpty(ctx), func() { undone = true })
	if err != nil || record.ID != committed.ID || undone || !exists(committed.ID) {
		t.Fatalf("committed restore = %+v, %v, undo=%t; want the record, no undo", record, err, undone)
	}

	// The server aborted the transaction.
	f.runtime.restoreCommit = func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.Rollback(ctx); err != nil {
			return err
		}
		return connectionLost
	}
	aborted := target("aborted.tail0000.ts.net")
	undone = false
	if _, err := f.runtime.RestoreTenant(ctx, aborted, restoreEmpty(ctx), func() { undone = true }); err == nil || errors.Is(err, ErrTenantRestoreUnknown) || !undone || exists(aborted.ID) {
		t.Fatalf("aborted restore = %v, undo=%t; want an error and undo", err, undone)
	}

	// Still in progress when the status is read (a commit that may yet
	// land): keep the objects.
	f.runtime.restoreCommit = func(ctx context.Context, tx pgx.Tx) error { return connectionLost }
	pending := target("pending.tail0000.ts.net")
	undone = false
	if _, err := f.runtime.RestoreTenant(ctx, pending, restoreEmpty(ctx), func() { undone = true }); !errors.Is(err, ErrTenantRestoreUnknown) || undone {
		t.Fatalf("in-progress restore = %v, undo=%t; want ErrTenantRestoreUnknown and no undo", err, undone)
	}

	// The request goes away during COMMIT: the COMMIT does not see it.
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	f.runtime.restoreCommit = func(commitCtx context.Context, tx pgx.Tx) error {
		cancel()
		if commitCtx.Err() != nil {
			return errors.New("the COMMIT ran under the request's cancelled context")
		}
		return tx.Commit(commitCtx)
	}
	detached := target("detached.tail0000.ts.net")
	if _, err := f.runtime.RestoreTenant(cancelled, detached, restoreEmpty(cancelled), nil); err != nil || !exists(detached.ID) {
		t.Fatalf("restore whose request went away during COMMIT = %v; want it committed", err)
	}
}

// Every BEFORE INSERT or BEFORE UPDATE trigger on a tenant table is one of
// the known ones, and every insert guard among them admits an import's
// rows: a new guard must be reviewed for imports (plainpost_restore_tenant_rows).
func TestLiveTenantTableBeforeTriggersAreKnown(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"node_operations.node_operation_transition_guard":                    "INSERT UPDATE",
		"node_operations.node_operation_provider_generation_immutable_guard": "INSERT UPDATE",
		"node_operations.node_operation_draft_child_immutable_guard":         "INSERT UPDATE",
		"node_operations.node_operation_signer_immutable_guard":              "UPDATE",
		"node_calendar_operations.node_calendar_operation_immutable":         "UPDATE",
		// The activity log refuses every change (0124); it guards no insert.
		"node_activity.node_activity_append_only": "UPDATE",
	}
	rows, err := repository.raw.Query(ctx, `SELECT c.relname, tg.tgname, tg.tgtype::int & 4 <> 0, tg.tgtype::int & 16 <> 0, p.prosrc
FROM pg_trigger tg JOIN pg_class c ON c.oid = tg.tgrelid JOIN pg_proc p ON p.oid = tg.tgfoid
WHERE c.relnamespace = current_schema()::regnamespace AND c.relrowsecurity AND NOT tg.tgisinternal
  AND tg.tgtype::int & 2 <> 0 AND tg.tgtype::int & 20 <> 0`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var table, name, source string
		var insert, update bool
		if err := rows.Scan(&table, &name, &insert, &update, &source); err != nil {
			t.Fatal(err)
		}
		key := table + "." + name
		seen[key] = true
		var events []string
		if insert {
			events = append(events, "INSERT")
		}
		if update {
			events = append(events, "UPDATE")
		}
		if got := strings.Join(events, " "); want[key] != got {
			t.Errorf("BEFORE trigger %s on %s; want %q", key, got, want[key])
		}
		if insert && !strings.Contains(source, "plainpost.tenant_restore") {
			t.Errorf("insert guard %s does not admit an import's rows", key)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for key := range want {
		if !seen[key] {
			t.Errorf("BEFORE trigger %s is missing", key)
		}
	}
}
