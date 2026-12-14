package retention

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeStore deletes from per-kind backlogs and records every call.
type fakeStore struct {
	mu      sync.Mutex
	backlog map[Kind]int
	fail    map[Kind]error
	calls   []call
	passes  chan struct{}
}

type call struct {
	kind   Kind
	cutoff time.Time
	limit  int
}

func (s *fakeStore) PruneFinished(_ context.Context, kind Kind, cutoff time.Time, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call{kind: kind, cutoff: cutoff, limit: limit})
	if err := s.fail[kind]; err != nil {
		return 0, err
	}
	deleted := min(limit, s.backlog[kind])
	s.backlog[kind] -= deleted
	if kind == Kinds[len(Kinds)-1] && s.passes != nil {
		select {
		case s.passes <- struct{}{}:
		default:
		}
	}
	return deleted, nil
}

func (s *fakeStore) callsFor(kind Kind) []call {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []call
	for _, c := range s.calls {
		if c.kind == kind {
			result = append(result, c)
		}
	}
	return result
}

func TestRetentionDefaultsToSevenDays(t *testing.T) {
	if DefaultRetention != 7*24*time.Hour {
		t.Fatalf("DefaultRetention = %v, want 7 days", DefaultRetention)
	}
	worker := &Worker{Store: &fakeStore{}}
	if got := worker.retention(); got != DefaultRetention {
		t.Fatalf("unset retention = %v, want %v", got, DefaultRetention)
	}
	worker.Retention = 3 * 24 * time.Hour
	if got := worker.retention(); got != 3*24*time.Hour {
		t.Fatalf("configured retention = %v, want 3 days", got)
	}
}

func TestValidRetentionBounds(t *testing.T) {
	for _, tc := range []struct {
		value time.Duration
		ok    bool
	}{
		{MinRetention - time.Second, false},
		{MinRetention, true},
		{DefaultRetention, true},
		{MaxRetention, true},
		{MaxRetention + time.Second, false},
		{0, false},
		{-time.Hour, false},
	} {
		if got := ValidRetention(tc.value); got != tc.ok {
			t.Errorf("ValidRetention(%v) = %v, want %v", tc.value, got, tc.ok)
		}
	}
}

func TestRunOncePrunesEveryKindAtItsCutoff(t *testing.T) {
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{backlog: map[Kind]int{}}
	worker := &Worker{Store: store, Now: func() time.Time { return now }}
	if _, err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := now.Add(-DefaultRetention)
	for _, kind := range Kinds {
		calls := store.callsFor(kind)
		if len(calls) != 1 {
			t.Fatalf("%s: %d calls, want 1 for an empty backlog", kind, len(calls))
		}
		kindWant := want
		if kind == KindDraftUploads {
			// Expired draft uploads go at once: their own expiry is the finish.
			kindWant = now
		}
		if kind == KindReminderRecords {
			kindWant = now.Add(-ReminderRecordRetention)
		}
		if kind == KindActivity {
			kindWant = now.Add(-ActivityRetention)
		}
		if !calls[0].cutoff.Equal(kindWant) {
			t.Fatalf("%s: cutoff %v, want %v", kind, calls[0].cutoff, kindWant)
		}
	}
	if store.calls[0].kind != Kinds[0] || store.calls[len(store.calls)-1].kind != Kinds[len(Kinds)-1] {
		t.Fatalf("kinds ran out of order: %#v", store.calls)
	}
}

func TestRunOnceDeletesABacklogInBoundedBatches(t *testing.T) {
	store := &fakeStore{backlog: map[Kind]int{KindScheduledJobs: 25}}
	worker := &Worker{Store: store, batch: 10}
	result, err := worker.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	calls := store.callsFor(KindScheduledJobs)
	// 10 + 10 + 5: a short batch means the backlog is drained.
	if len(calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(calls))
	}
	for _, c := range calls {
		if c.limit != 10 {
			t.Fatalf("batch limit = %d, want 10", c.limit)
		}
	}
	if result.Deleted[KindScheduledJobs] != 25 || result.Total() != 25 {
		t.Fatalf("result = %#v", result)
	}
}

func TestRunOnceStopsAKindAfterItsBatchBudget(t *testing.T) {
	store := &fakeStore{backlog: map[Kind]int{KindRuleActions: 1000}}
	worker := &Worker{Store: store, batch: 10, maxBatches: 4}
	result, err := worker.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := len(store.callsFor(KindRuleActions)); got != 4 {
		t.Fatalf("calls = %d, want the budget of 4", got)
	}
	if result.Deleted[KindRuleActions] != 40 || store.backlog[KindRuleActions] != 960 {
		t.Fatalf("deleted %d, left %d", result.Deleted[KindRuleActions], store.backlog[KindRuleActions])
	}
	// The other kinds still ran in the same pass.
	if len(store.callsFor(Kinds[len(Kinds)-1])) != 1 {
		t.Fatal("a kind with a backlog must not starve the others")
	}
}

func TestPublicationBatchesAreSmallerBecauseTheyCascade(t *testing.T) {
	store := &fakeStore{backlog: map[Kind]int{}}
	worker := &Worker{Store: store}
	if _, err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.callsFor(KindNotificationPublications)[0].limit; got >= DefaultBatch || got < 1 {
		t.Fatalf("publication batch = %d, want smaller than %d", got, DefaultBatch)
	}
	if got := store.callsFor(KindScheduledJobs)[0].limit; got != DefaultBatch {
		t.Fatalf("job batch = %d, want %d", got, DefaultBatch)
	}
}

func TestRunOnceKeepsGoingAfterOneKindFails(t *testing.T) {
	broken := errors.New("broken")
	store := &fakeStore{backlog: map[Kind]int{KindNotificationEvents: 3}, fail: map[Kind]error{KindSnoozes: broken}}
	worker := &Worker{Store: store}
	result, err := worker.RunOnce(context.Background())
	if !errors.Is(err, broken) {
		t.Fatalf("err = %v, want the failing kind's error", err)
	}
	if result.Deleted[KindNotificationEvents] != 3 {
		t.Fatalf("later kinds must still run: %#v", result)
	}
}

func TestRunOnceStopsWhenTheContextEnds(t *testing.T) {
	store := &fakeStore{backlog: map[Kind]int{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&Worker{Store: store}).RunOnce(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(store.calls) != 0 {
		t.Fatalf("calls after cancel = %d", len(store.calls))
	}
}

func TestRunOnceRefusesAnInvalidRetention(t *testing.T) {
	store := &fakeStore{backlog: map[Kind]int{}}
	if _, err := (&Worker{Store: store, Retention: time.Hour}).RunOnce(context.Background()); err == nil {
		t.Fatal("a retention below the floor must not delete anything")
	}
	if len(store.calls) != 0 {
		t.Fatalf("calls = %d, want none", len(store.calls))
	}
	if _, err := (&Worker{}).RunOnce(context.Background()); err == nil {
		t.Fatal("a worker without a store must fail")
	}
}

func TestScheduleIsHourlyAfterAShortStartDelay(t *testing.T) {
	if Interval != time.Hour {
		t.Fatalf("Interval = %v, want hourly", Interval)
	}
	if StartDelay <= 0 || StartDelay > 10*time.Minute {
		t.Fatalf("StartDelay = %v, want a short delay after start", StartDelay)
	}
}

func TestRunPassesOnScheduleUntilTheContextEnds(t *testing.T) {
	store := &fakeStore{backlog: map[Kind]int{}, passes: make(chan struct{}, 8)}
	worker := &Worker{Store: store, interval: 5 * time.Millisecond, startDelay: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { worker.Run(ctx); close(done) }()
	for range 3 {
		select {
		case <-store.passes:
		case <-time.After(5 * time.Second):
			t.Fatal("the worker did not pass on its schedule")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the context ended")
	}
}

func TestRunWaitsForTheStartDelay(t *testing.T) {
	store := &fakeStore{backlog: map[Kind]int{}, passes: make(chan struct{}, 1)}
	worker := &Worker{Store: store, interval: time.Hour, startDelay: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { worker.Run(ctx); close(done) }()
	select {
	case <-store.passes:
		t.Fatal("the first pass ran before the start delay")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	<-done
	if len(store.calls) != 0 {
		t.Fatalf("calls = %d, want none before the start delay", len(store.calls))
	}
}

// Reminder records have their own month, whatever the operator set for finished rows.
func TestRetentionTombstonesReminderRecordsAfterThirtyDays(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{backlog: map[Kind]int{KindReminderRecords: 2}}
	worker := &Worker{Store: store, Retention: MinRetention, Now: func() time.Time { return now }}
	result, err := worker.RunOnce(context.Background())
	if err != nil || result.Deleted[KindReminderRecords] != 2 {
		t.Fatalf("result = %+v, %v", result, err)
	}
	calls := store.callsFor(KindReminderRecords)
	if len(calls) != 1 || !calls[0].cutoff.Equal(now.Add(-30*24*time.Hour)) {
		t.Fatalf("calls = %+v", calls)
	}
}
