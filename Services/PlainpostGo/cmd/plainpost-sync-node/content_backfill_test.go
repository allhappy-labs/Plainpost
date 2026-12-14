package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
)

// Single-mode activation starts the one content backfill initializeNode
// built, on the runtime context, and that same Backfill is in the backup
// quiescer group. Stopping the runtime waits for it to return.
func TestSingleModeStartsBackfill(t *testing.T) {
	cfg, _ := preparedStartupNode(t)
	ctx := context.Background()
	resources, err := initializeNode(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer resources.Close()
	job := resources.contentBackfill
	if job == nil || job.backfill == nil || job.backfill.Store != resources.repository || job.backfill.Sealer != resources.repository.ContentSealer() {
		t.Fatalf("single-mode resources content backfill = %#v; want one over the repository and its sealer", job)
	}
	operations := &productionNodeOperations{runtime: resources.runtime, attachments: resources.attachments, config: buildProductionOperationsConfig(cfg, resources, nil)}
	found := false
	for _, owner := range operations.backupQuiescers() {
		if owner == backup.Quiescer(job.backfill) {
			found = true
		}
	}
	if !found {
		t.Fatal("the backup quiescer group does not hold the single-mode backfill")
	}
	if _, err := backup.NewQuiescerGroup(operations.backupQuiescers()...); err != nil {
		t.Fatal(err)
	}

	version, err := resources.repository.ContentSealer().CurrentVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if complete, err := resources.repository.ContentSealComplete(ctx, version); err != nil || complete {
		t.Fatalf("complete before activation = %t, %v", complete, err)
	}
	resources.runtime = &recordingRuntime{}
	runtimeCtx, cancelRuntime := context.WithCancel(ctx)
	defer cancelRuntime()
	started, err := initializeActivatedNode(ctx, activatedNodeDependencies{
		Resources:   resources,
		Config:      cfg,
		RestoreGate: func(context.Context, nodeResources) restoreReadiness { return &activationTestGate{} },
		RuntimeCtx:  runtimeCtx,
		Startup:     newStartupReadiness(),
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		complete, err := resources.repository.ContentSealComplete(ctx, version)
		if err != nil {
			t.Fatal(err)
		}
		if complete {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("activation did not run the content backfill")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancelRuntime()
	select {
	case <-started.runtimeStopped:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not stop")
	}
	select {
	case <-job.done:
	default:
		t.Fatal("the runtime reported stopped before the backfill returned")
	}
}

// blockingBackfillStore holds its first ContentSealComplete until its
// context ends, so a test sees the backfill running across a stop.
type blockingBackfillStore struct {
	mu      sync.Mutex
	entered chan struct{}
	calls   int
}

func (s *blockingBackfillStore) SealContentBatch(context.Context, contentseal.Family, []byte, int, int64) ([]byte, int, bool, error) {
	return nil, 0, true, nil
}
func (s *blockingBackfillStore) ContentSealComplete(ctx context.Context, _ uint64) (bool, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	close(s.entered)
	<-ctx.Done()
	return false, ctx.Err()
}
func (s *blockingBackfillStore) MarkContentSealComplete(context.Context, uint64) error { return nil }
func (s *blockingBackfillStore) PendingContentSeal(context.Context, uint64) (int64, error) {
	return 0, nil
}

func testContentSealer() *contentseal.Sealer {
	id := tenant.NewID()
	return contentseal.New(tenantkeystest.NewEphemeral(), func(context.Context) (tenant.ID, error) { return id, nil })
}

// A second activation attempt never starts a second backfill, and the
// runtime's stop waits for the one that runs.
func TestContentBackfillJobStartsOnceAndStopsWithItsContext(t *testing.T) {
	store := &blockingBackfillStore{entered: make(chan struct{})}
	job := newContentBackfillJob(store, testContentSealer())
	ctx, cancel := context.WithCancel(context.Background())
	first := job.start(ctx)
	second := job.start(ctx)
	if first != second {
		t.Fatal("a second start returned another run")
	}
	<-store.entered
	select {
	case <-first:
		t.Fatal("the backfill returned before its context ended")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("the backfill did not stop with its context")
	}
	if store.calls != 1 {
		t.Fatalf("runs = %d, want 1", store.calls)
	}
	var nilJob *contentBackfillJob
	select {
	case <-nilJob.start(context.Background()):
	default:
		t.Fatal("a nil job's start must report done at once")
	}
}

// runContentBackfillLoop retries a store failure after a wait, and stops for
// good on completion or on skipped rows (which it reports).
func TestRunContentBackfillRetriesFailuresAndStopsOnSkippedRows(t *testing.T) {
	for _, tc := range []struct {
		results []error
		runs    int
		waits   int
	}{
		{[]error{nil}, 1, 0},
		{[]error{errors.New("database down"), fmt.Errorf("%w: 1 rows", contentseal.ErrRowsSkipped)}, 2, 1},
		{[]error{errors.New("database down"), errors.New("database down"), nil}, 3, 2},
	} {
		runs := 0
		var waits []time.Duration
		runContentBackfillLoop(context.Background(), func(context.Context) error {
			err := tc.results[runs]
			runs++
			return err
		}, func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			return nil
		}, func() []contentseal.SkippedRow { return []contentseal.SkippedRow{{Family: contentseal.FamilyDrafts}} })
		if runs != tc.runs || len(waits) != tc.waits {
			t.Fatalf("%v: runs = %d, waits = %v", tc.results, runs, waits)
		}
		for _, wait := range waits {
			if wait != contentBackfillRetryDelay {
				t.Fatalf("wait = %v, want %v", wait, contentBackfillRetryDelay)
			}
		}
	}
	// A cancelled context ends the loop without another run.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runs := 0
	runContentBackfillLoop(ctx, func(ctx context.Context) error { runs++; return ctx.Err() }, func(ctx context.Context, _ time.Duration) error { return ctx.Err() }, nil)
	if runs != 1 {
		t.Fatalf("runs after cancel = %d", runs)
	}
}

func TestOperationsStatusReportsContentSealing(t *testing.T) {
	cfg, pool := operationsStatusRepository(t)
	ctx := context.Background()
	cfg.KeyProvider, cfg.MasterKeyVersion = config.KeyProviderFile, 1
	var output strings.Builder
	if err := runLocalMailboxStatusWithConfig(ctx, cfg, &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "content sealing: complete\n") {
		t.Fatalf("status output lacks the complete sealing line:\n%s", output.String())
	}
	// A row written before 0077 is pending.
	if _, err := pool.Exec(ctx, "INSERT INTO node_user_records(account_id,kind,record_id,revision,payload,deleted,updated_by_device) VALUES($1,'template.v1','legacy',1,'{}'::bytea,false,$1)", "00000000-0000-4000-8000-000000000071"); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if err := runLocalMailboxStatusWithConfig(ctx, cfg, &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "content sealing: 1 rows pending\n") {
		t.Fatalf("status output lacks the pending sealing line:\n%s", output.String())
	}
}
