package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

func TestCalendarLiveEditRecoveryMigrationBackfillsAndFreezesIdentity(t *testing.T) {
	repo, _ := liveSchema(t)
	ctx := context.Background()
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version > 30 {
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
	if err = repo.PutConnection(ctx, conn, 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "cal", Connection: conn.ID, ProviderID: "https://calendar.example.test/private/", Writable: true}
	// The pre-0031 collection columns (current writes include later columns).
	if _, err = repo.pool.Exec(ctx, "INSERT INTO node_calendar_collections(account_id,connection_id,id,resource_url,name,color,timezone,writable,scheduling,sync_collection) VALUES($1,$2,$3,$4,'','','',true,false,false)", liveAccount.String(), string(conn.ID), string(col.ID), col.ProviderID); err != nil {
		t.Fatal(err)
	}
	e := calendar.Event{ID: "event-1", Key: calendar.EventKey{Account: liveAccount, Connection: conn.ID, Calendar: col.ID, ProviderID: col.ProviderID + "event.ics", UID: "uid"}, Revision: "v2", Title: "Do not retain title", Notes: "Do not retain notes", Start: calendar.CalendarTime{Kind: "date", Value: "2026-11-15", Timezone: "UTC"}, End: calendar.CalendarTime{Kind: "date", Value: "2026-11-16", Timezone: "UTC"}}
	r := calendar.Resource{Account: liveAccount, Connection: conn.ID, Calendar: col.ID, ProviderID: e.Key.ProviderID, Kind: "caldav", Revision: e.Revision, Data: []byte("retained resource")}
	oversized := e
	oversized.ID = "oversized-event"
	oversized.Key.UID = strings.Repeat("u", 70000)
	// Rows as the pre-0031 schema stored them (later publication also maintains
	// tables this legacy schema does not have yet).
	if _, err = repo.pool.Exec(ctx, "INSERT INTO node_calendar_resources(account_id,connection_id,calendar_id,provider_id,provider_kind,original_bytes,etag,schedule_tag,tombstone) VALUES($1,$2,$3,$4,'caldav',$5,$6,'',false)", liveAccount.String(), string(conn.ID), string(col.ID), r.ProviderID, r.Data, r.Revision); err != nil {
		t.Fatal(err)
	}
	for _, event := range []calendar.Event{e, oversized} {
		data, _ := json.Marshal(event)
		if _, err = repo.pool.Exec(ctx, "INSERT INTO node_calendar_events(account_id,connection_id,calendar_id,event_id,provider_id,recurrence_id,event) VALUES($1,$2,$3,$4,$5,'',$6)", liveAccount.String(), string(conn.ID), string(col.ID), string(event.ID), r.ProviderID, data); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"op-1", "op-missing", "op-stale", "op-oversized"} {
		op := calendarLiveOperation()
		op.Command.OperationID = id
		gen := uint64(1)
		if id == "op-missing" {
			op.Command.Event = "missing"
		}
		if id == "op-oversized" {
			op.Command.Event = "oversized-event"
		}
		if id == "op-stale" {
			gen = 2
			op.Command.Generation = gen
		}
		body, _ := json.Marshal(op.Command)
		digest := sha256.Sum256(body)
		if _, err = repo.pool.Exec(ctx, `INSERT INTO node_calendar_operations(account_id,operation_id,connection_id,connection_generation,request_digest,command,request_body,delivery_owner,calendar_state,delivery_state,event_id,revision) VALUES($1,$2,$3,$4,$5,$6,$6,'email','confirmed','not_needed',$7,'v2')`, liveAccount.String(), id, string(conn.ID), gen, digest[:], body, string(op.Command.Event)); err != nil {
			t.Fatal(err)
		}
	}
	unshim()
	if err = repo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err = repo.pool.QueryRow(ctx, "SELECT resolved_event FROM node_calendar_operations WHERE operation_id='op-1'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var snapshot calendar.Event
	if json.Unmarshal(raw, &snapshot) != nil || snapshot.Key.ProviderID != e.Key.ProviderID || snapshot.Revision != "etag-1" || snapshot.Start.Value != "2026-11-15" || snapshot.Title != "" || snapshot.Notes != "" {
		t.Fatalf("invalid legacy recovery snapshot: %s", raw)
	}
	for _, id := range []string{"op-missing", "op-stale", "op-oversized"} {
		var absent bool
		if err = repo.pool.QueryRow(ctx, "SELECT resolved_event IS NULL FROM node_calendar_operations WHERE operation_id=$1", id).Scan(&absent); err != nil || !absent {
			t.Fatal("unsafe legacy identity manufactured", id, err)
		}
	}
	if _, err = repo.pool.Exec(ctx, "UPDATE node_calendar_operations SET resolved_event=$1 WHERE operation_id='op-1'", []byte("{}")); err == nil {
		t.Fatal("immutable recovery identity replaced")
	}
	if _, err = repo.pool.Exec(ctx, "UPDATE node_calendar_operations SET resolved_event=$1 WHERE operation_id='op-missing'", raw); err == nil {
		t.Fatal("legacy identity attached after admission")
	}
}
