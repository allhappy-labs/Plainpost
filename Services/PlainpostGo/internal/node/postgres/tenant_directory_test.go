package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// fakeDirectoryLookup knows one tenant and counts its lookups.
type fakeDirectoryLookup struct {
	known   tenant.Record
	lookups int
}

func (f *fakeDirectoryLookup) lookup(_ context.Context, query string, argument string) (tenant.Record, bool, error) {
	f.lookups++
	if (strings.Contains(query, "by_host") && argument == f.known.Origin) || (strings.Contains(query, "by_id") && argument == f.known.ID.String()) {
		return f.known, true, nil
	}
	return tenant.Record{}, false, nil
}

func directorySize(d *TenantDirectory) (int, int, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.byHost), len(d.byID), d.misses
}

// TestTenantDirectoryBoundsMisses: made-up hosts cannot grow the cache past
// its miss cap, expired misses are swept, and hits stay cached and correct.
func TestTenantDirectoryBoundsMisses(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	known := tenant.Record{ID: tenant.NewID(), Origin: "https://a.tail0000.ts.net:443", Lifecycle: tenant.Active}
	fake := &fakeDirectoryLookup{known: known}
	directory := newTenantDirectory(fake.lookup, time.Hour, func() time.Time { return now })
	ctx := context.Background()

	if record, found, err := directory.ByHost(ctx, known.Origin); err != nil || !found || record.ID != known.ID {
		t.Fatalf("ByHost(known) = %+v, %t, %v", record, found, err)
	}
	for index := 0; index < 3*directoryMaxMisses; index++ {
		if _, found, err := directory.ByHost(ctx, fmt.Sprintf("https://random-%d.example.test:443", index)); err != nil || found {
			t.Fatalf("ByHost(random %d) = %t, %v", index, found, err)
		}
		if index%7 == 0 {
			if _, found, err := directory.ByID(ctx, tenant.NewID()); err != nil || found {
				t.Fatalf("ByID(random) = %t, %v", found, err)
			}
		}
	}
	hosts, ids, misses := directorySize(directory)
	if misses > directoryMaxMisses || hosts+ids > directoryMaxMisses+1 {
		t.Fatalf("cache holds %d hosts, %d ids, %d misses; want at most %d misses plus the hit", hosts, ids, misses, directoryMaxMisses)
	}
	// The hit survives the flood and is served from the cache.
	before := fake.lookups
	if record, found, err := directory.ByHost(ctx, known.Origin); err != nil || !found || record.ID != known.ID || fake.lookups != before {
		t.Fatalf("ByHost(known) after the flood = %+v, %t, %v, lookups %d→%d; want a cached hit", record, found, err, before, fake.lookups)
	}
	// A cached miss is served from the cache while it is fresh.
	before = fake.lookups
	if _, found, _ := directory.ByHost(ctx, "https://random-0.example.test:443"); found || fake.lookups != before {
		t.Fatalf("cached miss: found %t, lookups %d→%d; want a cached miss", found, before, fake.lookups)
	}
	// Once the misses expire, the next miss sweeps them.
	now = now.Add(directoryNegativeTTL + time.Second)
	if _, found, err := directory.ByHost(ctx, "https://after.example.test:443"); err != nil || found {
		t.Fatalf("ByHost(after) = %t, %v", found, err)
	}
	if _, _, misses := directorySize(directory); misses > directoryMaxMisses {
		t.Fatalf("misses = %d after expiry, want at most %d", misses, directoryMaxMisses)
	}
	for index := 0; index < directoryMaxMisses; index++ {
		_, _, _ = directory.ByHost(ctx, fmt.Sprintf("https://second-%d.example.test:443", index))
	}
	hosts, ids, misses = directorySize(directory)
	if misses > directoryMaxMisses || hosts+ids > directoryMaxMisses+1 {
		t.Fatalf("after a second flood: %d hosts, %d ids, %d misses; want at most %d misses plus the hit", hosts, ids, misses, directoryMaxMisses)
	}
	// The hit, still within its TTL, is kept by every sweep.
	before = fake.lookups
	if _, found, _ := directory.ByHost(ctx, known.Origin); !found || fake.lookups != before {
		t.Fatalf("hit after sweeps: found %t, lookups %d→%d; want a cached hit", found, before, fake.lookups)
	}
	// Forget drops the hit, and the miss count stays consistent.
	directory.Forget(known.ID)
	if hostsAfter, _, missesAfter := directorySize(directory); hostsAfter != hosts-1 || missesAfter != misses {
		t.Fatalf("Forget: hosts %d→%d, misses %d→%d; want only the hit removed", hosts, hostsAfter, misses, missesAfter)
	}
}

// TestDirectoryForgetHostDropsACachedMiss: a tenant created after a miss
// for its origin was cached is found at once once the host is forgotten
// (Forget(id) keeps misses: it cannot know the host).
func TestDirectoryForgetHostDropsACachedMiss(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	created := tenant.Record{ID: tenant.NewID(), Origin: "https://abcdefghijklmnop.eu.sync.plainpost.dev:443", Lifecycle: tenant.Active}
	fake := &fakeDirectoryLookup{}
	directory := newTenantDirectory(fake.lookup, time.Hour, func() time.Time { return now })
	ctx := context.Background()
	if _, found, err := directory.ByHost(ctx, created.Origin); err != nil || found {
		t.Fatalf("ByHost before create = %t, %v", found, err)
	}
	fake.known = created
	before := fake.lookups
	if _, found, _ := directory.ByHost(ctx, created.Origin); found || fake.lookups != before {
		t.Fatalf("cached miss: found %t, lookups %d→%d", found, before, fake.lookups)
	}
	directory.Forget(created.ID)
	if _, found, _ := directory.ByHost(ctx, created.Origin); found {
		t.Fatal("Forget(id) dropped the cached miss; the test premise changed")
	}
	directory.ForgetHost(created.Origin)
	if _, _, misses := directorySize(directory); misses != 0 {
		t.Fatalf("misses after ForgetHost = %d, want 0", misses)
	}
	before = fake.lookups
	record, found, err := directory.ByHost(ctx, created.Origin)
	if err != nil || !found || record.ID != created.ID || fake.lookups != before+1 {
		t.Fatalf("ByHost after ForgetHost = %+v, %t, %v, lookups %d→%d; want the new tenant read from the directory", record, found, err, before, fake.lookups)
	}
	// ForgetHost also drops a cached hit and its ID entry.
	if _, found, _ := directory.ByID(ctx, created.ID); !found {
		t.Fatal("ByID of the created tenant")
	}
	directory.ForgetHost(created.Origin)
	if hosts, ids, _ := directorySize(directory); hosts != 0 || ids != 0 {
		t.Fatalf("cache after ForgetHost of a hit = %d hosts, %d ids; want empty", hosts, ids)
	}
}
