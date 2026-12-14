package scheduler

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gateHandler blocks a run of job "long" until release closes; others return at once.
type gateHandler struct {
	kind    string
	started chan string
	release chan struct{}
	ctxErr  chan error
}

func (h *gateHandler) Kind() string { return h.kind }
func (h *gateHandler) Run(ctx context.Context, job Job, _ Outcome) error {
	h.started <- job.ID
	if job.ID == "long" {
		<-h.release
		h.ctxErr <- ctx.Err()
	}
	return nil
}

func (s *fakeStore) completedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.completed...)
}

// A long job (a large scheduled send) never holds up a short one claimed with it.
func TestWorkerRunsALongJobBesideTheOthers(t *testing.T) {
	handler := &gateHandler{kind: KindScheduledSend, started: make(chan string, 4), release: make(chan struct{}), ctxErr: make(chan error, 1)}
	store := newFakeStore(leased(Claim{Job: Job{ID: "long", Kind: KindScheduledSend, Attempts: 1}}), leased(Claim{Job: Job{ID: "undo", Kind: KindScheduledSend, Attempts: 1}}))
	w := worker(store, handler)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = w.Run(ctx)
		close(done)
	}()
	deadline := time.After(5 * time.Second)
	for {
		if ids := store.completedIDs(); len(ids) == 1 && ids[0] == "undo" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("the short job waited for the long one: completed %v", store.completedIDs())
		case <-time.After(5 * time.Millisecond):
		}
	}
	// Stopping lets the long job finish within its grace instead of cutting it off.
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
	if ids := store.completedIDs(); len(ids) != 2 || ids[1] != "long" {
		t.Fatalf("completed = %v, want the long job recorded", ids)
	}
}

// Past its grace, a job still running is cancelled and handed back.
func TestWorkerCancelsAJobPastItsShutdownGrace(t *testing.T) {
	handler := &gateHandler{kind: KindScheduledSend, started: make(chan string, 2), release: make(chan struct{}), ctxErr: make(chan error, 1)}
	store := newFakeStore(leased(Claim{Job: Job{ID: "long", Kind: KindScheduledSend, Attempts: 1}}))
	w := worker(store, handler)
	w.grace = 20 * time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = w.Run(ctx)
		close(done)
	}()
	<-handler.started
	stop()
	time.Sleep(60 * time.Millisecond)
	close(handler.release)
	if err := <-handler.ctxErr; err == nil {
		t.Fatal("a job past its grace kept its context")
	}
	<-done
}

// InFlight counts a running job until it ends, and once Active answers false no
// dispatch claims more: a zero then stays zero. A hand-over's drain relies on this.
func TestWorkerInFlightCountsRunningJobs(t *testing.T) {
	handler := &gateHandler{kind: KindScheduledSend, started: make(chan string, 4), release: make(chan struct{}), ctxErr: make(chan error, 1)}
	store := newFakeStore(leased(Claim{Job: Job{ID: "long", Kind: KindScheduledSend, Attempts: 1}}))
	w := worker(store, handler)
	var paused atomic.Bool
	w.Active = func(context.Context) (bool, error) { return !paused.Load(), nil }
	slots := make(chan struct{}, 2)
	var running sync.WaitGroup
	if err := w.dispatch(context.Background(), slots, &running); err != nil {
		t.Fatal(err)
	}
	<-handler.started
	if got := w.InFlight(); got != 1 {
		t.Fatalf("in flight = %d, want 1", got)
	}
	close(handler.release)
	running.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for w.InFlight() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the finished job still counts")
		}
		time.Sleep(time.Millisecond)
	}
	paused.Store(true)
	store.mu.Lock()
	store.due = []Claim{leased(Claim{Job: Job{ID: "next", Kind: KindScheduledSend, Attempts: 1}})}
	store.mu.Unlock()
	if err := w.dispatch(context.Background(), slots, &running); err != nil {
		t.Fatal(err)
	}
	if got := w.InFlight(); got != 0 {
		t.Fatalf("in flight while paused = %d", got)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.due) != 1 {
		t.Fatal("a paused worker claimed a job")
	}
}
