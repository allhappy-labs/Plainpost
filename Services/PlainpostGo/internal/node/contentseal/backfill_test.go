package contentseal

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// fakeBackfillStore serves batches from a per-family script. A family with no
// script entries left answers done with nothing sealed.
type fakeBackfillStore struct {
	mu       sync.Mutex
	scripts  map[Family][]fakeBatch
	calls    []fakeCall
	complete bool
	marked   []uint64
	pending  []int64 // successive PendingContentSeal answers; then 0
	onBatch  func(Family)
}

type fakeBatch struct {
	next   []byte
	sealed int
	done   bool
	err    error
}

type fakeCall struct {
	family   Family
	after    string
	limit    int
	maxBytes int64
}

func (s *fakeBackfillStore) SealContentBatch(_ context.Context, family Family, after []byte, limit int, maxBytes int64) ([]byte, int, bool, error) {
	if s.onBatch != nil {
		s.onBatch(family)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, fakeCall{family: family, after: string(after), limit: limit, maxBytes: maxBytes})
	script := s.scripts[family]
	if len(script) == 0 {
		return after, 0, true, nil
	}
	batch := script[0]
	s.scripts[family] = script[1:]
	return batch.next, batch.sealed, batch.done, batch.err
}

func (s *fakeBackfillStore) ContentSealComplete(context.Context, uint64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.complete, nil
}

func (s *fakeBackfillStore) MarkContentSealComplete(_ context.Context, version uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marked = append(s.marked, version)
	return nil
}

func (s *fakeBackfillStore) PendingContentSeal(context.Context, uint64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return 0, nil
	}
	n := s.pending[0]
	s.pending = s.pending[1:]
	return n, nil
}

func (s *fakeBackfillStore) familiesCalled() []Family {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Family
	for _, call := range s.calls {
		if len(out) == 0 || out[len(out)-1] != call.family {
			out = append(out, call.family)
		}
	}
	return out
}

// recordSleep is a Backfill.Sleep that records each duration and returns at once.
type recordSleep struct {
	mu    sync.Mutex
	slept []time.Duration
}

func (r *recordSleep) sleep(ctx context.Context, d time.Duration) error {
	r.mu.Lock()
	r.slept = append(r.slept, d)
	r.mu.Unlock()
	return ctx.Err()
}

func (r *recordSleep) count(d time.Duration) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, s := range r.slept {
		if s == d {
			n++
		}
	}
	return n
}

func testSealer(t *testing.T) *Sealer {
	t.Helper()
	return New(newProvider(t), fixedTenant(tenant.NewID()))
}

func TestFamiliesOrder(t *testing.T) {
	want := []Family{"message_bodies", "drafts", "draft_upload_chunks", "operations", "user_records", "tenant_records", "conversation_objects", "notification_events"}
	if !reflect.DeepEqual(Families, want) {
		t.Fatalf("Families = %v, want %v", Families, want)
	}
}

func TestBackfillWalksEveryFamilyThenMarks(t *testing.T) {
	store := &fakeBackfillStore{scripts: map[Family][]fakeBatch{
		FamilyMessageBodies: {{next: []byte("b1"), sealed: 200}, {next: []byte("b2"), sealed: 7, done: true}},
		FamilyDrafts:        {{next: []byte("d1"), sealed: 1}, {next: []byte("d2"), sealed: 1}, {next: []byte("d3"), sealed: 0, done: true}},
		FamilyOperations:    {{next: []byte("o1"), sealed: 3, done: true}},
	}}
	sleep := &recordSleep{}
	b := &Backfill{Store: store, Sealer: testSealer(t), Sleep: sleep.sleep}
	if err := b.Run(context.Background()); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got := store.familiesCalled(); !reflect.DeepEqual(got, Families) {
		t.Fatalf("families visited = %v, want %v", got, Families)
	}
	if !reflect.DeepEqual(store.marked, []uint64{1}) {
		t.Fatalf("MarkContentSealComplete calls = %v, want [1]", store.marked)
	}
	// Each batch continues from the previous batch's cursor, with the defaults.
	var drafts []string
	for _, call := range store.calls {
		if call.limit != 200 || call.maxBytes != 32<<20 {
			t.Fatalf("batch limit=%d maxBytes=%d, want 200 and 32 MiB", call.limit, call.maxBytes)
		}
		if call.family == FamilyDrafts {
			drafts = append(drafts, call.after)
		}
	}
	if !reflect.DeepEqual(drafts, []string{"", "d1", "d2"}) {
		t.Fatalf("draft cursors = %q", drafts)
	}
	// It pauses 20 ms between batches of a family.
	if sleep.count(20*time.Millisecond) == 0 {
		t.Fatalf("no 20 ms pause between batches: %v", sleep.slept)
	}
}

func TestBackfillSkipsWhenComplete(t *testing.T) {
	store := &fakeBackfillStore{complete: true}
	b := &Backfill{Store: store, Sealer: testSealer(t), Sleep: (&recordSleep{}).sleep}
	if err := b.Run(context.Background()); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if len(store.calls) != 0 || len(store.marked) != 0 {
		t.Fatalf("a complete tenant ran %d batches and %d marks", len(store.calls), len(store.marked))
	}
}

func TestBackfillWaitsOutUnavailable(t *testing.T) {
	unavailable := fmt.Errorf("data key: %w", tenantkeys.ErrUnavailable)
	store := &fakeBackfillStore{scripts: map[Family][]fakeBatch{
		FamilyDrafts: {{err: unavailable}, {err: unavailable}, {next: []byte("d1"), sealed: 2, done: true}},
	}}
	sleep := &recordSleep{}
	b := &Backfill{Store: store, Sealer: testSealer(t), Sleep: sleep.sleep}
	if err := b.Run(context.Background()); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if n := sleep.count(time.Minute); n != 2 {
		t.Fatalf("1 min waits = %d (%v), want 2", n, sleep.slept)
	}
	// The failed batch is retried from the same cursor.
	var drafts []string
	for _, call := range store.calls {
		if call.family == FamilyDrafts {
			drafts = append(drafts, call.after)
		}
	}
	if !reflect.DeepEqual(drafts, []string{"", "", ""}) {
		t.Fatalf("draft cursors = %q, want the first batch three times", drafts)
	}
	if !reflect.DeepEqual(store.marked, []uint64{1}) {
		t.Fatalf("marked = %v", store.marked)
	}
}

func TestBackfillQuiesceBlocksBatches(t *testing.T) {
	started := make(chan Family, 64)
	store := &fakeBackfillStore{scripts: map[Family][]fakeBatch{}, onBatch: func(f Family) { started <- f }}
	for _, f := range Families {
		store.scripts[f] = []fakeBatch{{next: []byte("x"), sealed: 1}, {next: []byte("y"), sealed: 1, done: true}}
	}
	b := &Backfill{Store: store, Sealer: testSealer(t), Sleep: (&recordSleep{}).sleep}
	ctx := context.Background()
	release, err := b.Quiesce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	select {
	case f := <-started:
		t.Fatalf("a %s batch started while quiesced", f)
	case err := <-done:
		t.Fatalf("Run returned %v while quiesced", err)
	case <-time.After(150 * time.Millisecond):
	}
	release()
	release() // idempotent
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no batch started after release")
	}
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
	// Quiesce waits for the batch in flight: a batch holds the backfill while it runs.
	inBatch, leave := make(chan struct{}), make(chan struct{})
	store2 := &fakeBackfillStore{scripts: map[Family][]fakeBatch{FamilyMessageBodies: {{next: []byte("x"), sealed: 1, done: true}}}}
	var once sync.Once
	store2.onBatch = func(Family) {
		once.Do(func() {
			close(inBatch)
			<-leave
		})
	}
	b2 := &Backfill{Store: store2, Sealer: testSealer(t), Sleep: (&recordSleep{}).sleep}
	done2 := make(chan error, 1)
	go func() { done2 <- b2.Run(ctx) }()
	<-inBatch
	quiesced := make(chan func(), 1)
	go func() {
		release, err := b2.Quiesce(ctx)
		if err != nil {
			t.Error(err)
		}
		quiesced <- release
	}()
	select {
	case <-quiesced:
		t.Fatal("Quiesce returned while a batch was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(leave)
	select {
	case release := <-quiesced:
		release()
	case <-time.After(5 * time.Second):
		t.Fatal("Quiesce did not return after the batch finished")
	}
	if err := <-done2; err != nil {
		t.Fatalf("Run = %v", err)
	}
	// A cancelled Quiesce gives up.
	cancelled, cancel := context.WithCancel(ctx)
	hold, err := b2.Quiesce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := b2.Quiesce(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Quiesce(cancelled) = %v", err)
	}
	hold()
}

// A row the job cannot open or update (tampered, unknown key version) is
// recorded and skipped; the walk goes on, every family is still visited, and
// Run reports the rows without marking the tenant complete.
func TestBackfillSkipsRowsItCannotSeal(t *testing.T) {
	store := &fakeBackfillStore{scripts: map[Family][]fakeBatch{
		FamilyMessageBodies: {{next: []byte("b1"), sealed: 199, err: &SkippedRows{Family: FamilyMessageBodies, Keys: [][]byte{[]byte("bad-1")}}}, {next: []byte("b2"), sealed: 5, done: true}},
		FamilyUserRecords:   {{next: []byte("u1"), sealed: 0, done: true, err: &SkippedRows{Family: FamilyUserRecords, Keys: [][]byte{[]byte("bad-2")}}}},
	}, pending: []int64{2}}
	b := &Backfill{Store: store, Sealer: testSealer(t), Sleep: (&recordSleep{}).sleep}
	err := b.Run(context.Background())
	if !errors.Is(err, ErrRowsSkipped) {
		t.Fatalf("Run = %v, want ErrRowsSkipped", err)
	}
	if got := store.familiesCalled(); !reflect.DeepEqual(got, Families) {
		t.Fatalf("families visited = %v", got)
	}
	if len(store.marked) != 0 {
		t.Fatalf("a tenant with skipped rows was marked complete: %v", store.marked)
	}
	want := []SkippedRow{{Family: FamilyMessageBodies, Key: []byte("bad-1")}, {Family: FamilyUserRecords, Key: []byte("bad-2")}}
	if got := b.Skipped(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Skipped = %v, want %v", got, want)
	}
	// The cursor moved past the skipped row.
	var bodies []string
	for _, call := range store.calls {
		if call.family == FamilyMessageBodies {
			bodies = append(bodies, call.after)
		}
	}
	if !reflect.DeepEqual(bodies, []string{"", "b1"}) {
		t.Fatalf("body cursors = %q", bodies)
	}
}

// A row a live writer held (SKIP LOCKED) and did not seal is still pending
// after the pass: the job waits and walks again before it marks.
func TestBackfillWalksAgainWhileRowsRemain(t *testing.T) {
	store := &fakeBackfillStore{scripts: map[Family][]fakeBatch{}, pending: []int64{1}}
	sleep := &recordSleep{}
	b := &Backfill{Store: store, Sealer: testSealer(t), Sleep: sleep.sleep}
	if err := b.Run(context.Background()); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if n := len(store.calls); n != 2*len(Families) {
		t.Fatalf("batches = %d, want two passes of %d", n, len(Families))
	}
	if sleep.count(BackfillPassRetryDelay) != 1 {
		t.Fatalf("pass retry waits = %v", sleep.slept)
	}
	if !reflect.DeepEqual(store.marked, []uint64{1}) {
		t.Fatalf("marked = %v", store.marked)
	}
}

func TestBackfillStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := &fakeBackfillStore{scripts: map[Family][]fakeBatch{FamilyMessageBodies: {{next: []byte("b1"), sealed: 1}}}}
	b := &Backfill{Store: store, Sealer: testSealer(t), Sleep: func(context.Context, time.Duration) error { cancel(); return context.Canceled }}
	if err := b.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want context.Canceled", err)
	}
	if len(store.marked) != 0 {
		t.Fatal("a cancelled run marked the tenant")
	}
}

func TestBackfillPassesOtherErrorsThrough(t *testing.T) {
	boom := errors.New("database down")
	store := &fakeBackfillStore{scripts: map[Family][]fakeBatch{FamilyDrafts: {{err: boom}}}}
	b := &Backfill{Store: store, Sealer: testSealer(t), Sleep: (&recordSleep{}).sleep}
	if err := b.Run(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want the store error", err)
	}
}

func TestEncodeBackfillCursor(t *testing.T) {
	parts := [][]byte{[]byte("00000000-0000-0000-0000-000000000001"), {}, []byte("id\x00x")}
	encoded := EncodeCursor(parts...)
	decoded, err := DecodeCursor(encoded, 3)
	if err != nil || !reflect.DeepEqual(decoded, parts) {
		t.Fatalf("DecodeCursor = %q, %v", decoded, err)
	}
	if _, err := DecodeCursor(encoded, 2); err == nil {
		t.Fatal("a cursor of three parts decoded as two")
	}
	if _, err := DecodeCursor(encoded[:len(encoded)-1], 3); err == nil {
		t.Fatal("a truncated cursor decoded")
	}
	if got, err := DecodeCursor(nil, 3); err != nil || got != nil {
		t.Fatalf("DecodeCursor(nil) = %q, %v; want the start", got, err)
	}
}
