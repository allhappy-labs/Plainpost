package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/activity"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	wire "github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func liveActivityRecord(t *testing.T, operationID, messageID string, at time.Time) activity.Record {
	t.Helper()
	device, err := identity.ParseDeviceID("22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := wire.DeviceActor(device, [16]byte{4, 4}, wire.OperationActor{Origin: wire.OriginAgent, RunID: "run-1", Surface: "agent_chat"})
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	return activity.Record{At: at, Actor: actor, Action: "mail.archive", Target: wire.Target{Kind: "message", ID: messageID, LogicalMailboxID: logical},
		Result: wire.ResultApplied, OperationID: operationID}
}

// The activity log is append-only in the database, not only in code: an append is
// idempotent per (operation, action, target), and UPDATE, DELETE and TRUNCATE are
// refused (0108's trigger) except the retention purge and the account's erase.
func TestLiveActivityIsAppendOnly(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-activity.Retention - time.Hour)
	records := []activity.Record{liveActivityRecord(t, "op-1", "m1", old), liveActivityRecord(t, "op-1", "m2", now)}
	if err := repository.AppendActivity(ctx, liveAccount, records); err != nil {
		t.Fatal(err)
	}
	// A replay of the same operation's entries appends nothing.
	if err := repository.AppendActivity(ctx, liveAccount, records); err != nil {
		t.Fatal(err)
	}
	entries, err := repository.ReadActivity(ctx, liveAccount, 0, 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries %+v, %v", entries, err)
	}
	if entries[0].Seq >= entries[1].Seq || entries[1].Target.ID != "m2" || entries[1].Actor != records[1].Actor || !entries[1].At.Equal(now) || entries[1].OperationID != "op-1" {
		t.Fatalf("read back %+v", entries)
	}
	if _, err := wire.Encode(entries[1]); err != nil {
		t.Fatalf("a stored entry is not activity.v1: %v", err)
	}
	if after, err := repository.ReadActivity(ctx, liveAccount, entries[0].Seq, 10); err != nil || len(after) != 1 || after[0].Seq != entries[1].Seq {
		t.Fatalf("after seq: %+v, %v", after, err)
	}
	for _, statement := range []string{
		"UPDATE node_activity SET result='rejected'",
		"DELETE FROM node_activity",
		"TRUNCATE node_activity",
	} {
		if _, err := repository.pool.Exec(ctx, statement); err == nil {
			t.Fatalf("%s succeeded", statement)
		}
	}
	if count := liveTableCount(t, repository, "node_activity"); count != 2 {
		t.Fatalf("%d entries after the refused changes", count)
	}
	// The retention purge takes only what is past the window.
	if deleted, err := repository.ExpireActivity(ctx, now.Add(-activity.Retention), 100); err != nil || deleted != 1 {
		t.Fatalf("expired %d, %v", deleted, err)
	}
	if count := liveTableCount(t, repository, "node_activity"); count != 1 {
		t.Fatalf("%d entries after the purge", count)
	}
	// A purge's setting is its transaction's only.
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_activity"); err == nil {
		t.Fatal("a delete after the purge succeeded")
	}
	// The account's erase takes the rest.
	if _, err := repository.PurgeAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	if count := liveTableCount(t, repository, "node_activity"); count != 0 {
		t.Fatalf("%d entries after the erase", count)
	}
}

// A hosted tenant's erase deletes its node_tenants row; the cascade takes its activity
// log through the append-only trigger, and another tenant's log stays.
func TestLiveActivityGoesWithAnErasedTenant(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	erased, err := f.runtime.CreateTenant(ctx, "https://abcdefghijklmnop.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	kept, err := f.runtime.CreateTenant(ctx, "https://qrstuvwxyz234567.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, id := range []tenant.ID{erased.ID, kept.ID} {
		if err := f.runtime.AppendActivity(tenant.WithID(ctx, id), liveAccount, []activity.Record{liveActivityRecord(t, "op-1", "m1", now)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.runtime.SetTenantLifecycle(ctx, erased.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.DeleteTenant(ctx, erased.ID); err != nil {
		t.Fatalf("DeleteTenant: %v", err)
	}
	count := func(id tenant.ID) int {
		var n int
		if err := f.owner.raw.QueryRow(ctx, "SELECT count(*) FROM node_activity WHERE tenant_id=$1", id.String()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count(erased.ID) != 0 || count(kept.ID) != 1 {
		t.Fatalf("after the erase: erased %d, kept %d", count(erased.ID), count(kept.ID))
	}
	// The kept tenant's runtime role still cannot change its log.
	if _, err := f.runtime.pool.Exec(tenant.WithID(ctx, kept.ID), "DELETE FROM node_activity"); err == nil {
		t.Fatal("the runtime role deleted an entry")
	}
}
