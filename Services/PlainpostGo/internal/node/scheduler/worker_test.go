package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

type fakeStore struct {
	mu        sync.Mutex
	due       []Claim
	completed []string
	retried   map[string]time.Time
	failed    map[string]string
	observed  []string
	// completeCtxErr is the ctx.Err() CompleteJob/RetryJob/FailJob saw.
	recordCtxErr []error
	renewed      []string
	renewedUntil map[string]time.Time
	renewErr     map[string]error
	released     []string
	deferred     map[string]time.Time
	held         map[string]time.Time
}

func newFakeStore(claims ...Claim) *fakeStore {
	return &fakeStore{due: claims, retried: map[string]time.Time{}, failed: map[string]string{}}
}

func (s *fakeStore) ClaimDueJobs(_ context.Context, owner string, _ time.Time, _ time.Duration, limit int) ([]Claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.due) > limit {
		out := s.due[:limit]
		s.due = s.due[limit:]
		return out, nil
	}
	out := s.due
	s.due = nil
	for i := range out {
		out[i].Owner = owner
	}
	return out, nil
}
func (s *fakeStore) RenewJobLease(_ context.Context, claim Claim, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renewed = append(s.renewed, claim.Job.ID)
	if s.renewedUntil == nil {
		s.renewedUntil = map[string]time.Time{}
	}
	s.renewedUntil[claim.Job.ID] = until
	return s.renewErr[claim.Job.ID]
}
func (s *fakeStore) DeferJob(_ context.Context, claim Claim, next time.Time, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deferred == nil {
		s.deferred = map[string]time.Time{}
	}
	s.deferred[claim.Job.ID] = next
	return nil
}
func (s *fakeStore) HoldExhaustedJob(_ context.Context, claim Claim, next time.Time, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		s.held = map[string]time.Time{}
	}
	s.held[claim.Job.ID] = next
	return nil
}
func (s *fakeStore) ReleaseJob(_ context.Context, claim Claim) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = append(s.released, claim.Job.ID)
	return nil
}
func (s *fakeStore) CompleteJob(ctx context.Context, claim Claim, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtxErr = append(s.recordCtxErr, ctx.Err())
	s.completed = append(s.completed, claim.Job.ID)
	return nil
}
func (s *fakeStore) RetryJob(ctx context.Context, claim Claim, next time.Time, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtxErr = append(s.recordCtxErr, ctx.Err())
	s.retried[claim.Job.ID] = next
	return nil
}
func (s *fakeStore) FailJob(ctx context.Context, claim Claim, _ time.Time, reason string, observe func(context.Context, Tx) error) error {
	s.mu.Lock()
	s.failed[claim.Job.ID] = reason
	s.mu.Unlock()
	if observe != nil {
		return observe(ctx, nil)
	}
	return nil
}

type fakeHandler struct {
	kind   string
	err    error
	sleep  time.Duration
	panics any
	onRun  func(ctx context.Context)
	seen   []Outcome
	failed []string
}

func (h *fakeHandler) Kind() string { return h.kind }
func (h *fakeHandler) Run(ctx context.Context, _ Job, outcome Outcome) error {
	h.seen = append(h.seen, outcome)
	if h.onRun != nil {
		h.onRun(ctx)
	}
	time.Sleep(h.sleep)
	if h.panics != nil {
		panic(h.panics)
	}
	return h.err
}
func (h *fakeHandler) OnFailed(_ context.Context, _ Tx, job Job, reason string) error {
	h.failed = append(h.failed, job.ID+":"+reason)
	return nil
}

var now = time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)

func worker(store Store, handlers ...Handler) *Worker {
	registry := NewRegistry()
	for _, h := range handlers {
		registry.Register(h)
	}
	return &Worker{Store: store, Registry: registry, Owner: "test", Now: func() time.Time { return now }}
}

func TestWorkerCompletesASuccessfulJobAndPassesLateness(t *testing.T) {
	handler := &fakeHandler{kind: KindFollowUp}
	store := newFakeStore(Claim{Job: Job{ID: "j1", Kind: KindFollowUp, DueAt: now.Add(-3 * time.Hour), Attempts: 1}, LateBy: 3 * time.Hour})
	if err := worker(store, handler).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.completed) != 1 || handler.seen[0].LateBy != 3*time.Hour {
		t.Fatalf("completed=%v seen=%v", store.completed, handler.seen)
	}
}

func TestWorkerRetriesWithBackoffUntilTheCap(t *testing.T) {
	handler := &fakeHandler{kind: KindSnoozeReturn, err: Retryable(errors.New("provider busy"))}
	store := newFakeStore(Claim{Job: Job{ID: "j1", Kind: KindSnoozeReturn, Attempts: 2}})
	if err := worker(store, handler).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.retried["j1"]; !got.Equal(now.Add(Backoff(2))) {
		t.Fatalf("next attempt = %v, want %v", got, now.Add(Backoff(2)))
	}
	exhausted := newFakeStore(Claim{Job: Job{ID: "j2", Kind: KindSnoozeReturn, Attempts: MaxAttempts}})
	if err := worker(exhausted, handler).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exhausted.failed["j2"] == "" || len(handler.failed) != 1 {
		t.Fatalf("sixth retryable failure must fail the job: %v %v", exhausted.failed, handler.failed)
	}
}

func TestWorkerFailsAPermanentErrorAndAnUnknownKind(t *testing.T) {
	handler := &fakeHandler{kind: KindScheduledSend, err: errors.New("draft gone")}
	store := newFakeStore(
		Claim{Job: Job{ID: "j1", Kind: KindScheduledSend, Attempts: 1}},
		Claim{Job: Job{ID: "j2", Kind: "mystery", Attempts: 1}},
	)
	if err := worker(store, handler).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.failed["j1"] != "draft gone" || store.failed["j2"] != "no handler for job kind" {
		t.Fatalf("failed = %v", store.failed)
	}
}

func TestWorkerFailsAnExhaustedLeaseWithoutRunningTheHandler(t *testing.T) {
	handler := &fakeHandler{kind: KindFollowUp}
	store := newFakeStore(Claim{Job: Job{ID: "j1", Kind: KindFollowUp, Attempts: MaxAttempts}, Exhausted: true})
	if err := worker(store, handler).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(handler.seen) != 0 || store.failed["j1"] != "lease expired after the last attempt" {
		t.Fatalf("seen=%v failed=%v", handler.seen, store.failed)
	}
}

func TestBackoffDoublesFromThirtySecondsAndCapsAtAnHour(t *testing.T) {
	if Backoff(1) != 30*time.Second || Backoff(2) != time.Minute || Backoff(20) != time.Hour {
		t.Fatalf("backoff = %v %v %v", Backoff(1), Backoff(2), Backoff(20))
	}
}

func TestRegistryRejectsDuplicates(t *testing.T) {
	registry := NewRegistry()
	registry.Register(&fakeHandler{kind: KindFollowUp})
	defer func() {
		if recover() == nil {
			t.Fatal("duplicate kind registered")
		}
	}()
	registry.Register(&fakeHandler{kind: KindFollowUp})
}

func TestValidation(t *testing.T) {
	if ValidJobID(".") || ValidJobID("..") || !ValidJobID("...") || !ValidJobID("a.b") {
		t.Fatal("job IDs \".\" and \"..\" must be refused")
	}
	if !ValidJobID("2f1c-job_1.a") || ValidJobID("a/b") || !ValidKind(KindScheduledSend) || ValidKind("Bad") {
		t.Fatal("identifier validation")
	}
	if !ValidPayload([]byte(`{"draft_id":"d"}`)) || ValidPayload([]byte(`[]`)) || ValidPayload([]byte(`{`)) {
		t.Fatal("payload validation")
	}
}

func leased(claim Claim) Claim {
	claim.LeaseUntil = now.Add(LeaseDuration)
	return claim
}

func TestWorkerRecordsAResultAfterAHandlerThatOutlastsTheRecordTimeout(t *testing.T) {
	handler := &fakeHandler{kind: KindScheduledSend, sleep: 60 * time.Millisecond}
	store := newFakeStore(leased(Claim{Job: Job{ID: "j1", Kind: KindScheduledSend, Attempts: 1}}))
	w := worker(store, handler)
	w.recordTimeout = 20 * time.Millisecond
	if err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.completed) != 1 || len(store.recordCtxErr) != 1 || store.recordCtxErr[0] != nil {
		t.Fatalf("completed=%v ctx errors=%v: the result must be recorded on a live context", store.completed, store.recordCtxErr)
	}
}

func TestWorkerTurnsAHandlerPanicIntoARetry(t *testing.T) {
	handler := &fakeHandler{kind: KindFollowUp, panics: "boom"}
	store := newFakeStore(leased(Claim{Job: Job{ID: "j1", Kind: KindFollowUp, Attempts: 1}}))
	if err := worker(store, handler).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, retried := store.retried["j1"]; !retried || len(store.failed) != 0 {
		t.Fatalf("retried=%v failed=%v", store.retried, store.failed)
	}
	last := newFakeStore(leased(Claim{Job: Job{ID: "j2", Kind: KindFollowUp, Attempts: MaxAttempts}}))
	if err := worker(last, handler).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reason := last.failed["j2"]; !strings.HasPrefix(reason, "handler panic: boom\n") || !strings.Contains(reason, "worker_test.go") {
		t.Fatalf("failed = %v", last.failed)
	}
}

func TestWorkerRenewsALeaseThatCannotCoverTheRunAndSkipsALostOne(t *testing.T) {
	handler := &fakeHandler{kind: KindFollowUp}
	healthy := leased(Claim{Job: Job{ID: "healthy", Kind: KindFollowUp, Attempts: 1}})
	nearlySpent := Claim{Job: Job{ID: "spent", Kind: KindFollowUp, Attempts: 1}, LeaseUntil: now.Add(20 * time.Second)}
	lost := Claim{Job: Job{ID: "lost", Kind: KindFollowUp, Attempts: 1}, LeaseUntil: now.Add(-time.Second)}
	store := newFakeStore(healthy, nearlySpent, lost)
	store.renewErr = map[string]error{"lost": ErrLeaseLost}
	if err := worker(store, handler).RunOnce(context.Background()); err != nil {
		t.Fatalf("a lost lease is skipped, not an error: %v", err)
	}
	if len(store.renewed) != 2 || store.renewed[0] != "spent" || store.renewed[1] != "lost" {
		t.Fatalf("renewed = %v", store.renewed)
	}
	if len(store.completed) != 2 || store.completed[0] != "healthy" || store.completed[1] != "spent" || len(handler.seen) != 2 {
		t.Fatalf("completed = %v (the lost job must not run)", store.completed)
	}
}

type limitedHandler struct {
	fakeHandler
	limit time.Duration
}

func (h *limitedHandler) RunLimit() time.Duration { return h.limit }

// A handler that declares a longer run limit (a large scheduled send) runs under it; one
// that doesn't keeps the 60-second default. Neither gets a lease sized to its run limit:
// a crash would leave the job claimed that long (OPS-1). The heartbeat holds it instead.
func TestWorkerRunsALongHandlerUnderItsOwnLimitAndLease(t *testing.T) {
	var deadline time.Time
	long := &limitedHandler{fakeHandler: fakeHandler{kind: KindScheduledSend, onRun: func(ctx context.Context) { deadline, _ = ctx.Deadline() }}, limit: 30 * time.Minute}
	store := newFakeStore(leased(Claim{Job: Job{ID: "large", Kind: KindScheduledSend, Attempts: 1}}))
	started := time.Now()
	if err := worker(store, long).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := deadline.Sub(started); got < 29*time.Minute || got > 31*time.Minute {
		t.Fatalf("run deadline %v after start, want the handler's 30 minutes", got)
	}
	if until, renewed := store.renewedUntil["large"]; renewed && until.Sub(now) > LeaseDuration {
		t.Fatalf("lease renewed until %v after now, want at most one LeaseDuration (%v), never the run limit", until.Sub(now), LeaseDuration)
	}
	if len(store.completed) != 1 {
		t.Fatalf("completed = %v", store.completed)
	}
	var shortDeadline time.Time
	short := &fakeHandler{kind: KindFollowUp, onRun: func(ctx context.Context) { shortDeadline, _ = ctx.Deadline() }}
	plain := newFakeStore(leased(Claim{Job: Job{ID: "small", Kind: KindFollowUp, Attempts: 1}}))
	started = time.Now()
	if err := worker(plain, short).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := shortDeadline.Sub(started); got > runTimeout+time.Second || len(plain.renewed) != 0 {
		t.Fatalf("default run deadline %v, renewed %v", got, plain.renewed)
	}
}

// A deferred run comes back after its own wait, without spending an attempt, even on
// the last one: it is neither retried with backoff nor failed.
func TestWorkerDefersAJobThatIsNotReadyWithoutSpendingAnAttempt(t *testing.T) {
	handler := &fakeHandler{kind: KindScheduledSend, err: Deferred(errors.New("still filing"), 10*time.Second)}
	store := newFakeStore(leased(Claim{Job: Job{ID: "j1", Kind: KindScheduledSend, Attempts: MaxAttempts}}))
	if err := worker(store, handler).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if next := store.deferred["j1"]; !next.Equal(now.Add(10*time.Second)) || len(store.retried) != 0 || len(store.failed) != 0 {
		t.Fatalf("deferred=%v retried=%v failed=%v", store.deferred, store.retried, store.failed)
	}
	if Deferred(errors.New("x"), 0).(*DeferredError).After != TickInterval {
		t.Fatal("a deferral shorter than a tick")
	}
}

func TestWorkerShutdownReleasesTheJobInsteadOfFailingIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The handler is interrupted by the shutdown and returns a plain error.
	handler := &fakeHandler{kind: KindScheduledSend, err: context.Canceled, onRun: func(context.Context) { cancel() }}
	store := newFakeStore(
		leased(Claim{Job: Job{ID: "running", Kind: KindScheduledSend, Attempts: 1}}),
		leased(Claim{Job: Job{ID: "not-started", Kind: KindScheduledSend, Attempts: 1}}),
	)
	if err := worker(store, handler).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.failed) != 0 || len(store.retried) != 0 || len(store.completed) != 0 {
		t.Fatalf("failed=%v retried=%v completed=%v: shutdown must not penalise a job", store.failed, store.retried, store.completed)
	}
	if len(store.released) != 2 || len(handler.seen) != 1 {
		t.Fatalf("released=%v ran=%d: the unstarted job must not run", store.released, len(handler.seen))
	}
}

// A job that finishes within its shutdown grace with its own permanent failure (the
// provider refused the message) is failed, not handed back to run again: the stop didn't
// cause it, and a rerun could only fail the same way (or, for a send, say less). A
// retryable failure, or one from the stop, still goes back unpenalised.
func TestWorkerShutdownRecordsARealPermanentFailure(t *testing.T) {
	for _, test := range []struct {
		name     string
		err      error
		released bool
	}{
		{name: "permanent", err: errors.New("A recipient's address was refused."), released: false},
		{name: "retryable", err: Retryable(errors.New("provider unreachable")), released: true},
		{name: "deferred", err: Deferred(errors.New("still filing"), time.Minute), released: true},
		{name: "cancelled", err: fmt.Errorf("submit: %w", context.Canceled), released: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			handler := &fakeHandler{kind: KindScheduledSend, err: test.err, onRun: func(context.Context) { cancel() }}
			store := newFakeStore(leased(Claim{Job: Job{ID: "running", Kind: KindScheduledSend, Attempts: 1}}))
			if err := worker(store, handler).RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
			if test.released {
				if len(store.released) != 1 || len(store.failed) != 0 {
					t.Fatalf("released=%v failed=%v; want released", store.released, store.failed)
				}
				return
			}
			if len(store.failed) != 1 || len(store.released) != 0 {
				t.Fatalf("released=%v failed=%v; want the failure recorded", store.released, store.failed)
			}
		})
	}
}

func TestValidPayloadRefusesWhatPostgresJSONBWouldRefuse(t *testing.T) {
	for name, payload := range map[string]string{
		"invalid utf-8": "{\"a\":\"\xff\"}",
		"escaped nul":   `{"a":"\u0000"}`,
		"nested nul":    `{"a":[{"b":"x\u0000"}]}`,
		"nul in key":    `{"\u0000":1}`,
		"not an object": `[1]`,
		"too short":     `{`,
	} {
		if ValidPayload([]byte(payload)) {
			t.Fatalf("%s accepted", name)
		}
	}
	for _, payload := range []string{`{}`, `{"draft_id":"drf_a","note":"héllo ☕"}`, `{"a":[1,"b",{"c":null}]}`} {
		if !ValidPayload([]byte(payload)) {
			t.Fatalf("%s refused", payload)
		}
	}
}

// claimRecordingStore records the tenant in each ClaimDueJobs context.
type claimRecordingStore struct {
	*fakeStore
	claimMu sync.Mutex
	tenants []tenant.ID
	claimed chan struct{}
}

func (s *claimRecordingStore) ClaimDueJobs(ctx context.Context, owner string, at time.Time, lease time.Duration, limit int) ([]Claim, error) {
	id, _ := tenant.IDFrom(ctx)
	s.claimMu.Lock()
	s.tenants = append(s.tenants, id)
	s.claimMu.Unlock()
	claims, err := s.fakeStore.ClaimDueJobs(ctx, owner, at, lease, limit)
	if s.claimed != nil {
		s.claimed <- struct{}{}
	}
	return claims, err
}

func (s *claimRecordingStore) claimTenants() []tenant.ID {
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	return append([]tenant.ID(nil), s.tenants...)
}

func (s *fakeStore) addDue(claims ...Claim) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.due = append(s.due, claims...)
}

// With Wake set, Run claims once at start and then once per wake, never on a
// ticker, and in the tenant of its context.
func TestWorkerWithWakeClaimsOnlyWhenWoken(t *testing.T) {
	a := tenant.NewID()
	handler := &fakeHandler{kind: KindFollowUp}
	store := &claimRecordingStore{fakeStore: newFakeStore(), claimed: make(chan struct{}, 8)}
	w := worker(store, handler)
	wake := &duework.Signal{}
	w.Wake = wake
	ctx, stop := context.WithCancel(tenant.WithID(context.Background(), a))
	done := make(chan struct{})
	go func() {
		_ = w.Run(ctx)
		close(done)
	}()
	waitClaim := func(what string) {
		t.Helper()
		select {
		case <-store.claimed:
		case <-time.After(5 * time.Second):
			t.Fatalf("no claim %s", what)
		}
	}
	waitClaim("at start")
	select {
	case <-store.claimed:
		t.Fatal("the worker claimed again without a wake")
	case <-time.After(2 * TickInterval):
	}
	store.addDue(leased(Claim{Job: Job{ID: "woken", Kind: KindFollowUp, Attempts: 1}}))
	wake.Notify()
	waitClaim("after the first wake")
	wake.Notify()
	waitClaim("after the second wake")
	deadline := time.After(5 * time.Second)
	for len(store.completedIDs()) != 1 {
		select {
		case <-deadline:
			t.Fatalf("the woken job did not run: completed %v", store.completedIDs())
		case <-time.After(5 * time.Millisecond):
		}
	}
	// Without another wake it claims nothing more.
	select {
	case <-store.claimed:
		t.Fatal("the worker claimed again without a wake")
	case <-time.After(50 * time.Millisecond):
	}
	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return after stop")
	}
	tenants := store.claimTenants()
	if len(tenants) != 3 {
		t.Fatalf("claims = %d, want 3 (start and two wakes)", len(tenants))
	}
	for _, id := range tenants {
		if id != a {
			t.Fatalf("claim tenants = %v, want every claim in tenant A", tenants)
		}
	}
}

// A woken worker keeps its slots and its shutdown grace: a wake with every
// slot busy claims nothing, and a stop lets the running job finish.
func TestWorkerWithWakeKeepsConcurrencyAndShutdownGrace(t *testing.T) {
	handler := &gateHandler{kind: KindScheduledSend, started: make(chan string, 4), release: make(chan struct{}), ctxErr: make(chan error, 1)}
	store := &claimRecordingStore{fakeStore: newFakeStore(leased(Claim{Job: Job{ID: "long", Kind: KindScheduledSend, Attempts: 1}}), leased(Claim{Job: Job{ID: "undo", Kind: KindScheduledSend, Attempts: 1}}))}
	w := worker(store, handler)
	w.Concurrency = 1
	wake := &duework.Signal{}
	w.Wake = wake
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = w.Run(ctx)
		close(done)
	}()
	select {
	case id := <-handler.started:
		if id != "long" {
			t.Fatalf("started %q first, want long", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first job did not start")
	}
	// The wake's dispatch finds no free slot and claims nothing.
	wake.Notify()
	time.Sleep(50 * time.Millisecond)
	if claims := len(store.claimTenants()); claims != 1 {
		t.Fatalf("claims with the only slot busy = %d, want just the start's", claims)
	}
	stop()
	time.Sleep(20 * time.Millisecond)
	close(handler.release)
	if err := <-handler.ctxErr; err != nil {
		t.Fatalf("the running job was cancelled at once on stop: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return after its jobs ended")
	}
	if ids := store.completedIDs(); len(ids) != 1 || ids[0] != "long" {
		t.Fatalf("completed = %v, want the long job recorded and undo left unclaimed", ids)
	}
}

// countingStore counts the worker's recordings of each kind.
type countingStore struct {
	*fakeStore
	defers, retries, fails int
	nexts                  []time.Time
	reasons                []string
}

func (s *countingStore) DeferJob(ctx context.Context, claim Claim, next time.Time, reason string) error {
	s.defers++
	s.nexts = append(s.nexts, next)
	s.reasons = append(s.reasons, reason)
	return s.fakeStore.DeferJob(ctx, claim, next, reason)
}
func (s *countingStore) RetryJob(ctx context.Context, claim Claim, next time.Time, reason string) error {
	s.retries++
	return s.fakeStore.RetryJob(ctx, claim, next, reason)
}
func (s *countingStore) FailJob(ctx context.Context, claim Claim, at time.Time, reason string, observe func(context.Context, Tx) error) error {
	s.fails++
	return s.fakeStore.FailJob(ctx, claim, at, reason, observe)
}

// A key outage defers the job a minute at a time for as long as it lasts: it never
// retries (spending an attempt) and never fails.
func TestWorkerDefersOnUnavailableKey(t *testing.T) {
	handler := &fakeHandler{kind: KindScheduledSend, err: Retryable(fmt.Errorf("read draft: %w", tenantkeys.ErrUnavailable))}
	store := &countingStore{fakeStore: newFakeStore()}
	clock := now
	w := worker(store, handler)
	w.Now = func() time.Time { return clock }
	for i := 0; i < 20; i++ {
		store.due = []Claim{{Job: Job{ID: "j1", Kind: KindScheduledSend, DueAt: now, Attempts: 1}, LeaseUntil: clock.Add(LeaseDuration)}}
		if err := w.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(store.nexts) != i+1 {
			t.Fatalf("run %d: defers/retries/fails = %d/%d/%d, want a deferral", i, store.defers, store.retries, store.fails)
		}
		if got, want := store.nexts[i], clock.Add(KeyRetryDelay); !got.Equal(want) {
			t.Fatalf("run %d deferred to %v, want %v", i, got, want)
		}
		clock = clock.Add(KeyRetryDelay)
	}
	if store.defers != 20 || store.retries != 0 || store.fails != 0 {
		t.Fatalf("defers/retries/fails = %d/%d/%d, want 20/0/0", store.defers, store.retries, store.fails)
	}
	if KeyRetryDelay != time.Minute {
		t.Fatalf("KeyRetryDelay = %v, want 1m", KeyRetryDelay)
	}
	if store.reasons[0] != "key provider unavailable" {
		t.Fatalf("defer reason = %q", store.reasons[0])
	}
}

// A job on its last attempt still waits out a key outage: the outage is not its failure.
func TestWorkerKeyOutageBeatsRetryBudget(t *testing.T) {
	for name, err := range map[string]error{
		"retryable": Retryable(fmt.Errorf("x: %w", tenantkeys.ErrUnavailable)),
		"bare":      fmt.Errorf("x: %w", tenantkeys.ErrUnavailable),
	} {
		t.Run(name, func(t *testing.T) {
			handler := &fakeHandler{kind: KindFollowUp, err: err}
			store := &countingStore{fakeStore: newFakeStore(Claim{Job: Job{ID: "j1", Kind: KindFollowUp, DueAt: now, Attempts: MaxAttempts}, LeaseUntil: now.Add(LeaseDuration)})}
			if err := worker(store, handler).RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if store.defers != 1 || store.retries != 0 || store.fails != 0 || len(handler.failed) != 0 {
				t.Fatalf("defers/retries/fails/observed = %d/%d/%d/%v, want 1/0/0/none", store.defers, store.retries, store.fails, handler.failed)
			}
		})
	}
}

// A destroyed key or a sealed value that does not open never heals: the job fails at
// once, even when the handler marked the read retryable.
func TestWorkerFailsAPermanentKeyErrorWithoutRetrying(t *testing.T) {
	for name, err := range map[string]error{
		"destroyed":     Retryable(fmt.Errorf("x: %w", tenantkeys.ErrDestroyed)),
		"key corrupt":   Retryable(fmt.Errorf("x: %w", tenantkeys.ErrCorrupt)),
		"value corrupt": Retryable(fmt.Errorf("x: %w", contentseal.ErrCorrupt)),
	} {
		t.Run(name, func(t *testing.T) {
			handler := &fakeHandler{kind: KindFollowUp, err: err}
			store := &countingStore{fakeStore: newFakeStore(Claim{Job: Job{ID: "j1", Kind: KindFollowUp, DueAt: now, Attempts: 1}, LeaseUntil: now.Add(LeaseDuration)})}
			if err := worker(store, handler).RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if store.fails != 1 || store.retries != 0 || store.defers != 0 {
				t.Fatalf("defers/retries/fails = %d/%d/%d, want 0/0/1", store.defers, store.retries, store.fails)
			}
			if reason := store.failed["j1"]; reason != "sealed content cannot be opened" {
				t.Fatalf("fail reason = %q, want fixed text without the cause", reason)
			}
		})
	}
}

// observerStore runs the failure observer like the repository does: an observer
// error rolls the failure back.
type observerStore struct {
	*countingStore
	committedFails []string // reasons of failures that committed
	observed       int
}

func (s *observerStore) FailJob(ctx context.Context, claim Claim, at time.Time, reason string, observe func(context.Context, Tx) error) error {
	s.fails++
	if observe != nil {
		s.observed++
		if err := observe(ctx, nil); err != nil {
			return err
		}
	}
	s.committedFails = append(s.committedFails, reason)
	return nil
}

type failingObserver struct {
	fakeHandler
	observerErr error
}

func (h *failingObserver) OnFailed(context.Context, Tx, Job, string) error { return h.observerErr }

// A failure whose push cannot be sealed because the key provider is down is not
// rolled back into a lease that loops: the job is deferred, its attempt refunded and
// its reason kept. A permanent key error commits the failure without the push.
func TestWorkerFailureObserverKeyErrors(t *testing.T) {
	t.Run("unavailable", func(t *testing.T) {
		handler := &failingObserver{fakeHandler: fakeHandler{kind: KindScheduledSend, err: errors.New("Not sent: recipient refused")}, observerErr: fmt.Errorf("seal preview: %w", tenantkeys.ErrUnavailable)}
		store := &observerStore{countingStore: &countingStore{fakeStore: newFakeStore(Claim{Job: Job{ID: "j1", Kind: KindScheduledSend, DueAt: now, Attempts: 2}, LeaseUntil: now.Add(LeaseDuration)})}}
		w := worker(store, handler)
		var logged []string
		w.Log = func(_, code string) { logged = append(logged, code) }
		if err := w.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(store.committedFails) != 0 || store.defers != 1 || !store.nexts[0].Equal(now.Add(KeyRetryDelay)) || store.reasons[0] != "Not sent: recipient refused" {
			t.Fatalf("committed fails %v, defers %d %v %v; want one deferral by KeyRetryDelay keeping the reason", store.committedFails, store.defers, store.nexts, store.reasons)
		}
		if len(logged) != 1 || logged[0] != "failure_deferred" {
			t.Fatalf("logged %v, want only failure_deferred (no failed for a failure that rolled back)", logged)
		}
	})
	t.Run("exhausted", func(t *testing.T) {
		handler := &failingObserver{fakeHandler: fakeHandler{kind: KindScheduledSend}, observerErr: fmt.Errorf("seal preview: %w", tenantkeys.ErrUnavailable)}
		store := &observerStore{countingStore: &countingStore{fakeStore: newFakeStore(Claim{Job: Job{ID: "j1", Kind: KindScheduledSend, DueAt: now, Attempts: MaxAttempts}, Exhausted: true, LeaseUntil: now.Add(LeaseDuration)})}}
		w := worker(store, handler)
		var logged []string
		w.Log = func(_, code string) { logged = append(logged, code) }
		if err := w.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		// Held with its attempts unchanged, not deferred with one refunded: the next
		// claim is Exhausted again, so only the failure is retried, never the handler.
		if len(store.committedFails) != 0 || store.defers != 0 || !store.held["j1"].Equal(now.Add(KeyRetryDelay)) || len(handler.seen) != 0 {
			t.Fatalf("committed fails %v, defers %d, held %v, runs %d; want one hold and no handler run", store.committedFails, store.defers, store.held, len(handler.seen))
		}
		if len(logged) != 1 || logged[0] != "failure_deferred" {
			t.Fatalf("logged %v, want only failure_deferred", logged)
		}
	})
	for name, observerErr := range map[string]error{
		"destroyed": fmt.Errorf("seal preview: %w", tenantkeys.ErrDestroyed),
		"corrupt":   fmt.Errorf("open draft: %w", contentseal.ErrCorrupt),
	} {
		t.Run(name, func(t *testing.T) {
			handler := &failingObserver{fakeHandler: fakeHandler{kind: KindScheduledSend, err: errors.New("Not sent: recipient refused")}, observerErr: observerErr}
			store := &observerStore{countingStore: &countingStore{fakeStore: newFakeStore(Claim{Job: Job{ID: "j1", Kind: KindScheduledSend, DueAt: now, Attempts: 2}, LeaseUntil: now.Add(LeaseDuration)})}}
			w := worker(store, handler)
			var logged []string
			w.Log = func(_, code string) { logged = append(logged, code) }
			if err := w.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(logged) != 1 || logged[0] != "failed" {
				t.Fatalf("logged %v, want one failed", logged)
			}
			if len(store.committedFails) != 1 || store.committedFails[0] != "Not sent: recipient refused" || store.observed != 1 || store.defers != 0 {
				t.Fatalf("committed fails %v (observed %d), defers %d; want the failure committed without its push, reason kept", store.committedFails, store.observed, store.defers)
			}
		})
	}
	t.Run("other observer errors are unchanged", func(t *testing.T) {
		handler := &failingObserver{fakeHandler: fakeHandler{kind: KindScheduledSend, err: errors.New("boom")}, observerErr: errors.New("journal unreadable")}
		store := &observerStore{countingStore: &countingStore{fakeStore: newFakeStore(Claim{Job: Job{ID: "j1", Kind: KindScheduledSend, DueAt: now, Attempts: 2}, LeaseUntil: now.Add(LeaseDuration)})}}
		if err := worker(store, handler).RunOnce(context.Background()); err == nil || store.defers != 0 || len(store.committedFails) != 0 {
			t.Fatalf("err %v, defers %d, fails %v; want the observer error returned", err, store.defers, store.committedFails)
		}
	})
}

// A paused tenant's worker (Active false) claims nothing: not at start, not
// on a wake. Once Active reports true the next wake claims. An Active error
// skips the claim too. Nil Active (single mode) claims as before.
func TestWorkerOfAPausedTenantClaimsNothingAtStartOrOnWake(t *testing.T) {
	store := &claimRecordingStore{fakeStore: newFakeStore(), claimed: make(chan struct{}, 8)}
	store.addDue(leased(Claim{Job: Job{ID: "held", Kind: KindFollowUp, Attempts: 1}}))
	w := worker(store, &fakeHandler{kind: KindFollowUp})
	wake := &duework.Signal{}
	w.Wake = wake
	var active atomic.Bool
	var failing atomic.Bool
	asked := make(chan struct{}, 8)
	w.Active = func(ctx context.Context) (bool, error) {
		defer func() { asked <- struct{}{} }()
		if failing.Load() {
			return true, errors.New("directory unavailable")
		}
		return active.Load(), nil
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = w.Run(ctx)
		close(done)
	}()
	waitAsked := func(what string) {
		t.Helper()
		select {
		case <-asked:
		case <-time.After(5 * time.Second):
			t.Fatalf("Active not consulted %s", what)
		}
	}
	waitAsked("at start")
	wake.Notify()
	waitAsked("on the first wake")
	wake.Notify()
	waitAsked("on the second wake")
	failing.Store(true)
	active.Store(true)
	wake.Notify()
	waitAsked("on a wake whose check fails")
	if claims := store.claimTenants(); len(claims) != 0 {
		t.Fatalf("a paused tenant's worker claimed %d times", len(claims))
	}
	failing.Store(false)
	wake.Notify()
	waitAsked("after the resume")
	select {
	case <-store.claimed:
	case <-time.After(5 * time.Second):
		t.Fatal("an active tenant's worker did not claim on a wake")
	}
	deadline := time.After(5 * time.Second)
	for len(store.completedIDs()) != 1 {
		select {
		case <-deadline:
			t.Fatalf("the held job did not run after the resume: %v", store.completedIDs())
		case <-time.After(5 * time.Millisecond):
		}
	}
	stop()
	<-done

	// Nil Active: single mode claims at start as before.
	single := &claimRecordingStore{fakeStore: newFakeStore(), claimed: make(chan struct{}, 8)}
	sw := worker(single, &fakeHandler{kind: KindFollowUp})
	singleWake := &duework.Signal{}
	sw.Wake = singleWake
	ctx, stop = context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() {
		_ = sw.Run(ctx)
		close(done)
	}()
	select {
	case <-single.claimed:
	case <-time.After(5 * time.Second):
		t.Fatal("a worker without Active did not claim at start")
	}
	stop()
	<-done
}
