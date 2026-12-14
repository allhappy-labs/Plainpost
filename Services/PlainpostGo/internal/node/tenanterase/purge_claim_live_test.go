package tenanterase

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// slowBlobs is a namespace delete that takes hold (a large S3 namespace):
// DeleteNamespace waits that long, or until its context ends, before deleting.
type slowBlobs struct {
	attachment.BlobStore
	hold     time.Duration
	entered  chan<- struct{}
	canceled *atomic.Bool
	calls    *atomic.Int32
}

func (b slowBlobs) DeleteNamespace(ctx context.Context, ns attachment.Namespace) error {
	b.calls.Add(1)
	if b.entered != nil {
		select {
		case b.entered <- struct{}{}:
		default:
		}
	}
	select {
	case <-time.After(b.hold):
	case <-ctx.Done():
		b.canceled.Store(true)
		return ctx.Err()
	}
	return b.BlobStore.DeleteNamespace(ctx, ns)
}

func (b slowBlobs) Close() error {
	if closer, ok := b.BlobStore.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}

func (f *eraseLive) slowBlobsFor(hold time.Duration, entered chan<- struct{}, canceled *atomic.Bool, calls *atomic.Int32) func(context.Context, tenant.ID) (attachment.BlobStore, error) {
	return func(ctx context.Context, id tenant.ID) (attachment.BlobStore, error) {
		store, err := f.blobs(ctx, id)
		return slowBlobs{BlobStore: store, hold: hold, entered: entered, canceled: canceled, calls: calls}, err
	}
}

// SEC-2: a purge that outlasts several claim TTLs keeps its claim on a
// heartbeat, so another process ticking meanwhile never claims the erase and
// never starts the same purge in parallel.
func TestLivePurgeLongerThanTheClaimKeepsItAgainstOtherProcesses(t *testing.T) {
	f := newEraseLive(t)
	record := f.createTenant(t, "erase-slow-purge.tail0000.ts.net")
	f.seedObject(t, record.ID)
	f.requestErase(t, record.ID)
	const ttl = 300 * time.Millisecond
	entered := make(chan struct{}, 1)
	var firstCanceled, secondCanceled atomic.Bool
	var firstCalls, secondCalls atomic.Int32
	first, second := f.saga("first"), f.saga("second")
	first.ClaimTTL, second.ClaimTTL = ttl, ttl
	first.Blobs = f.slowBlobsFor(5*ttl, entered, &firstCanceled, &firstCalls)
	second.Blobs = f.slowBlobsFor(0, nil, &secondCanceled, &secondCalls)
	done := make(chan error, 1)
	go func() {
		_, err := first.RunOnce(context.Background())
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first process never reached the purge")
	}
	deadline := time.Now().Add(4 * ttl)
	for time.Now().Before(deadline) {
		worked, err := second.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("second RunOnce: %v", err)
		}
		if worked {
			t.Fatal("the second process claimed an erase whose purge is still running under a live claim")
		}
		time.Sleep(ttl / 4)
	}
	if err := <-done; err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	if phase := f.phase(t, record.ID); phase != nodepostgres.TenantErasePurged {
		t.Fatalf("phase = %s, want purged by the first process", phase)
	}
	if firstCanceled.Load() || firstCalls.Load() != 1 || secondCalls.Load() != 0 {
		t.Fatalf("first purge canceled %t calls %d; second purge calls %d", firstCanceled.Load(), firstCalls.Load(), secondCalls.Load())
	}
	f.assertNamespaceGone(t, record.ID)
}

// SEC-2: when another process takes the erase over (the claim lapsed, for
// example over a database outage), the first process's heartbeat finds it gone
// and cancels its purge, which never reaches the tenant row's deletion.
func TestLivePurgeStopsWhenItsClaimIsTakenOver(t *testing.T) {
	f := newEraseLive(t)
	ctx := context.Background()
	record := f.createTenant(t, "erase-lost-purge.tail0000.ts.net")
	f.seedObject(t, record.ID)
	f.requestErase(t, record.ID)
	const ttl = 300 * time.Millisecond
	entered := make(chan struct{}, 1)
	var firstCanceled, secondCanceled atomic.Bool
	var firstCalls, secondCalls atomic.Int32
	first, second := f.saga("first"), f.saga("second")
	first.ClaimTTL, second.ClaimTTL = ttl, ttl
	first.Blobs = f.slowBlobsFor(time.Minute, entered, &firstCanceled, &firstCalls)
	second.Blobs = f.slowBlobsFor(0, nil, &secondCanceled, &secondCalls)
	done := make(chan error, 1)
	go func() {
		_, err := first.RunOnce(ctx)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first process never reached the purge")
	}
	// The claim lapses under the first process, and the second takes it over.
	if _, err := f.owner.Exec(ctx, "UPDATE node_tenant_erasures SET claim_expires_at = now() - interval '1 second' WHERE tenant_id = $1", record.ID.String()); err != nil {
		t.Fatal(err)
	}
	f.runUntil(t, second, record.ID, nodepostgres.TenantErasePurged, 3)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("first RunOnce: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first process's purge went on after its claim was taken over")
	}
	if !firstCanceled.Load() || secondCalls.Load() != 1 {
		t.Fatalf("first purge canceled %t; second purge calls %d", firstCanceled.Load(), secondCalls.Load())
	}
	f.assertNamespaceGone(t, record.ID)
}
