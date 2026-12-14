package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

func directoryFollowing(d *TenantDirectory) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.following
}

// TestTenantDirectoryNoticesDropEntriesAndRacingLookups: while following, a
// hit outlives the short TTL; a notice drops its tenant's entries and its
// host's cached miss; a lookup that raced a notice is not cached; a payload
// it cannot read, and the end of following, drop everything.
func TestTenantDirectoryNoticesDropEntriesAndRacingLookups(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	known := tenant.Record{ID: tenant.NewID(), Origin: "https://a.tail0000.ts.net:443", Lifecycle: tenant.Active}
	fake := &fakeDirectoryLookup{known: known}
	directory := newTenantDirectory(fake.lookup, 2*time.Second, func() time.Time { return now })
	ctx := context.Background()
	directory.startFollowing(time.Hour)

	if _, found, _ := directory.ByID(ctx, known.ID); !found {
		t.Fatal("ByID(known) not found")
	}
	now = now.Add(time.Minute)
	before := fake.lookups
	if _, found, _ := directory.ByID(ctx, known.ID); !found || fake.lookups != before {
		t.Fatalf("followed hit after a minute: lookups %d→%d, want cached", before, fake.lookups)
	}
	fake.known.Lifecycle = tenant.Paused
	directory.notice(known.ID.String() + " " + known.Origin)
	if record, _, _ := directory.ByID(ctx, known.ID); record.Lifecycle != tenant.Paused {
		t.Fatalf("ByID after a notice = %s, want paused", record.Lifecycle)
	}

	// A created tenant's notice carries its origin and drops the cached miss.
	created := tenant.Record{ID: tenant.NewID(), Origin: "https://b.tail0000.ts.net:443", Lifecycle: tenant.Active}
	if _, found, _ := directory.ByHost(ctx, created.Origin); found {
		t.Fatal("ByHost before create found")
	}
	fake.known = created
	directory.notice(created.ID.String() + " " + created.Origin)
	if record, found, _ := directory.ByHost(ctx, created.Origin); !found || record.ID != created.ID {
		t.Fatal("ByHost after the create notice did not read the directory")
	}

	// A lookup that a notice raced is answered but not cached.
	racing := &fakeDirectoryLookup{known: created}
	var raced *TenantDirectory
	raced = newTenantDirectory(func(ctx context.Context, query, argument string) (tenant.Record, bool, error) {
		record, found, err := racing.lookup(ctx, query, argument)
		if racing.lookups == 1 {
			raced.notice(created.ID.String())
		}
		return record, found, err
	}, time.Hour, func() time.Time { return now })
	raced.startFollowing(time.Hour)
	if _, found, _ := raced.ByID(ctx, created.ID); !found {
		t.Fatal("raced ByID not found")
	}
	if _, found, _ := raced.ByID(ctx, created.ID); !found || racing.lookups != 2 {
		t.Fatalf("lookups after a raced read = %d, want 2 (the raced read was not cached)", racing.lookups)
	}
	if _, _, _ = raced.ByID(ctx, created.ID); racing.lookups != 2 {
		t.Fatalf("lookups = %d, want the clean read cached", racing.lookups)
	}

	directory.notice("not a tenant")
	if hosts, ids, misses := directorySize(directory); hosts+ids+misses != 0 {
		t.Fatalf("an unreadable notice kept %d hosts, %d ids, %d misses", hosts, ids, misses)
	}
	_, _, _ = directory.ByID(ctx, created.ID)
	directory.stopFollowing()
	if hosts, ids, _ := directorySize(directory); hosts+ids != 0 || directoryFollowing(directory) {
		t.Fatal("stopFollowing kept entries cached for the follow TTL")
	}
	_, _, _ = directory.ByID(ctx, created.ID)
	now = now.Add(3 * time.Second)
	before = fake.lookups
	if _, _, _ = directory.ByID(ctx, created.ID); fake.lookups != before+1 {
		t.Fatal("after following ended a hit outlived the short TTL")
	}
}

// TestLiveTenantDirectoryFollowsEveryDirectoryWrite: with entries cached for
// an hour, a following directory still sees every write another process
// makes (no Forget here): lifecycle, schedule, erase schedule, a create
// after a cached miss, and a delete.
func TestLiveTenantDirectoryFollowsEveryDirectoryWrite(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	record, err := f.runtime.CreateTenant(ctx, "https://abcdefghijklmnop.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	directory := f.runtime.TenantDirectory(time.Hour)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.runtime.FollowTenantDirectory(ctx, directory, time.Hour)
	}()
	defer func() { cancel(); <-done }()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: not seen within 5 s", what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor("following", func() bool { return directoryFollowing(directory) })
	byID := func() tenant.Record {
		got, found, err := directory.ByID(ctx, record.ID)
		if err != nil || !found {
			t.Fatalf("ByID = %t, %v", found, err)
		}
		return got
	}
	byHost := func() tenant.Record {
		got, found, err := directory.ByHost(ctx, record.Origin)
		if err != nil || !found {
			t.Fatalf("ByHost = %t, %v", found, err)
		}
		return got
	}
	if byID().Lifecycle != tenant.Active || byHost().Lifecycle != tenant.Active {
		t.Fatal("tenant not active")
	}
	if err := f.runtime.SetTenantLifecycle(ctx, record.ID, tenant.Paused); err != nil {
		t.Fatal(err)
	}
	waitFor("pause by ID", func() bool { return byID().Lifecycle == tenant.Paused })
	waitFor("pause by host", func() bool { return byHost().Lifecycle == tenant.Paused })
	if err := f.runtime.SetTenantLifecycle(ctx, record.ID, tenant.Active); err != nil {
		t.Fatal(err)
	}
	waitFor("resume", func() bool { return byID().Lifecycle == tenant.Active })
	pauses := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	if err := f.runtime.SetTenantSchedule(ctx, record.ID, &pauses, nil); err != nil {
		t.Fatal(err)
	}
	waitFor("schedule", func() bool { return byHost().PausesAt != nil })
	erases := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second)
	if _, _, err := f.runtime.SetTenantEraseSchedule(ctx, record.ID, uuid.New(), EraseScheduleReasonStartOver, erases, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor("erase schedule", func() bool { return byID().EraseScheduledAt != nil })
	if _, _, err := f.runtime.CancelTenantEraseSchedule(ctx, record.ID, EraseScheduleByDevice, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor("erase schedule cancelled", func() bool { return byID().EraseScheduledAt == nil })

	late := "https://qrstuvwxyzabcdef.eu.sync.plainpost.dev:443"
	if _, found, _ := directory.ByHost(ctx, late); found {
		t.Fatal("late tenant found before it exists")
	}
	created, err := f.runtime.CreateTenant(ctx, late)
	if err != nil {
		t.Fatal(err)
	}
	waitFor("create after a cached miss", func() bool {
		got, found, _ := directory.ByHost(ctx, late)
		return found && got.ID == created.ID
	})
	if err := f.runtime.SetTenantLifecycle(ctx, created.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.DeleteTenant(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	waitFor("delete", func() bool {
		_, found, _ := directory.ByHost(ctx, late)
		return !found
	})
	// Updates that change no record column send nothing: the hit stays.
	byID()
	if _, err := f.owner.raw.Exec(ctx, "UPDATE node_tenants SET updated_at=clock_timestamp() WHERE tenant_id=$1", record.ID.String()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, ids, _ := directorySize(directory); ids == 0 {
		t.Fatal("an update of no record column dropped the entry")
	}
}
