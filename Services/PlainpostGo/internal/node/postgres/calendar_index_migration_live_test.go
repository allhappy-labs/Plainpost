package postgres

import (
	"context"
	"testing"
)

// Migration 0041 resets every stored sync checkpoint and leaves UID index
// completeness unset, so each collection's next synchronization is a full
// enumeration that builds a complete index.
func TestCalendarLiveUIDIndexCompletenessMigrationResetsCheckpoints(t *testing.T) {
	repo, _ := liveSchema(t)
	ctx := context.Background()
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version > 40 {
			break
		}
		if _, err = repo.pool.Exec(ctx, string(m.contents)); err != nil {
			t.Fatal(err)
		}
		if m.version == 1 {
			if err = ensureNodeLedgerColumns(ctx, repo.pool); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = repo.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES($1,$2,$3)", m.version, m.name, m.checksum[:]); err != nil {
			t.Fatal(err)
		}
	}
	if err = sealNodeLedgerColumns(ctx, repo.pool); err != nil {
		t.Fatal(err)
	}
	// Current write paths need tenant-leading conflict targets (0071).
	unshim := shimTenantConflictTargets(t, ctx, repo)
	if err = repo.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	conn := calendarLiveConnection(liveAccount)
	conn.Kind, conn.Delivery, conn.Endpoint, conn.Username = "google", "google", "", ""
	if err = repo.PutConnection(ctx, conn, 0); err != nil {
		t.Fatal(err)
	}
	for _, col := range []struct {
		id   string
		sync bool
	}{{"readable", true}, {"free-busy", false}} {
		if _, err = repo.pool.Exec(ctx, `INSERT INTO node_calendar_collections(account_id,connection_id,id,resource_url,name,color,timezone,writable,scheduling,sync_collection) VALUES($1,$2,$3,$3,'','','',false,false,$4)`, liveAccount.String(), string(conn.ID), col.id, col.sync); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = repo.pool.Exec(ctx, `INSERT INTO node_calendar_sync_generations(account_id,connection_id,calendar_id,connection_generation,revision,checkpoint,completed_at) VALUES($1,$2,'readable',1,3,'sync-token-7',now())`, liveAccount.String(), string(conn.ID)); err != nil {
		t.Fatal(err)
	}
	unshim()
	if err = repo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var checkpoint string
	var indexed bool
	if err = repo.pool.QueryRow(ctx, "SELECT checkpoint,uid_indexed FROM node_calendar_sync_generations WHERE account_id=$1 AND calendar_id='readable'", liveAccount.String()).Scan(&checkpoint, &indexed); err != nil {
		t.Fatal(err)
	}
	if checkpoint != "" || indexed {
		t.Fatalf("after migration checkpoint=%q indexed=%v, want a full rebuild", checkpoint, indexed)
	}
	var unreadable bool
	if err = repo.pool.QueryRow(ctx, "SELECT unreadable FROM node_calendar_collections WHERE account_id=$1 AND id='free-busy'", liveAccount.String()).Scan(&unreadable); err != nil || !unreadable {
		t.Fatalf("Google free/busy calendar not backfilled as unreadable: %v %v", unreadable, err)
	}
}
