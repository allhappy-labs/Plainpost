package scheduler

import (
	"context"
	"sync"
	"testing"
	"time"
)

// heartbeatStore is a fake store with a real clock: a claim's lease ends at the
// time recorded on claim or renewal, and ClaimDueJobs reclaims a running job whose
// lease ended, like the Postgres claim query.
type heartbeatStore struct {
	*fakeStore
	mu         sync.Mutex
	leaseUntil map[string]time.Time
	owner      map[string]string
	renewals   int
	lost       bool
}

func (s *heartbeatStore) RenewJobLease(_ context.Context, claim Claim, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renewals++
	if s.lost || s.owner[claim.Job.ID] != claim.Owner {
		return ErrLeaseLost
	}
	s.leaseUntil[claim.Job.ID] = until
	return nil
}

func (s *heartbeatStore) expiry(id string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leaseUntil[id]
}

func (s *heartbeatStore) renewCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewals
}

// reclaimable reports whether another owner's claim query, at at, would take the
// running job id.
func (s *heartbeatStore) reclaimable(id string, at time.Time) bool {
	return !s.expiry(id).After(at)
}

// OPS-1: a running job's lease is renewed on a heartbeat to one LeaseDuration from
// now, never to the handler's run limit, so when its owner dies (no more beats) the
// job is claimable again within about one LeaseDuration instead of half an hour.
func TestWorkerHeartbeatKeepsALongRunLeasedAndACrashedOwnersJobReclaimableWithinOneLease(t *testing.T) {
	const lease = 300 * time.Millisecond
	release := make(chan struct{})
	started := make(chan struct{})
	long := &limitedHandler{fakeHandler: fakeHandler{kind: KindScheduledSend, onRun: func(context.Context) {
		close(started)
		<-release
	}}, limit: 29 * time.Minute}
	start := time.Now()
	store := &heartbeatStore{fakeStore: newFakeStore(Claim{Job: Job{ID: "send", Kind: KindScheduledSend, Attempts: 1}, LeaseUntil: start.Add(lease)}),
		leaseUntil: map[string]time.Time{"send": start.Add(lease)}, owner: map[string]string{"send": "test"}}
	w := worker(store, long)
	w.Now = time.Now
	w.lease = lease
	done := make(chan error, 1)
	go func() { done <- w.RunOnce(context.Background()) }()
	<-started
	// The run outlasts several leases; the heartbeat keeps it held throughout.
	for range 6 {
		time.Sleep(lease / 2)
		if store.reclaimable("send", time.Now()) {
			t.Fatalf("lease lapsed while the handler was running (renewals %d)", store.renewCount())
		}
		if until := store.expiry("send"); until.Sub(time.Now()) > lease {
			t.Fatalf("lease held %v ahead, want at most one lease (%v): never sized to the run limit", until.Sub(time.Now()), lease)
		}
	}
	if store.renewCount() < 3 {
		t.Fatalf("renewals = %d during a run of 3 leases, want a heartbeat", store.renewCount())
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// A crashed owner sends no more beats: its last lease runs out within one lease.
	crashedAt := time.Now()
	if !store.reclaimable("send", crashedAt.Add(lease)) {
		t.Fatalf("job still leased %v after its owner stopped beating", store.expiry("send").Sub(crashedAt))
	}
	// At production scale the same bound is LeaseDuration: two minutes.
	if LeaseDuration > 2*time.Minute {
		t.Fatalf("LeaseDuration = %v, want a crashed owner's send reclaimable within 2 minutes", LeaseDuration)
	}
}

// A heartbeat that finds the lease taken by another owner cancels the run and
// records nothing for this claim: the new owner's run decides the outcome.
func TestWorkerHeartbeatCancelsARunWhoseLeaseWasLost(t *testing.T) {
	const lease = 150 * time.Millisecond
	canceled := make(chan struct{})
	handler := &limitedHandler{fakeHandler: fakeHandler{kind: KindScheduledSend, onRun: func(ctx context.Context) {
		select {
		case <-ctx.Done():
			close(canceled)
		case <-time.After(5 * time.Second):
		}
	}}, limit: 29 * time.Minute}
	start := time.Now()
	store := &heartbeatStore{fakeStore: newFakeStore(Claim{Job: Job{ID: "send", Kind: KindScheduledSend, Attempts: 1}, LeaseUntil: start.Add(lease)}),
		leaseUntil: map[string]time.Time{"send": start.Add(lease)}, owner: map[string]string{"send": "someone-else"}}
	w := worker(store, handler)
	w.Now = time.Now
	w.lease = lease
	if err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	default:
		t.Fatal("the run went on after its lease was lost")
	}
	if len(store.completed) != 0 || len(store.retried) != 0 || len(store.failed) != 0 {
		t.Fatalf("a lost claim recorded completed=%v retried=%v failed=%v", store.completed, store.retried, store.failed)
	}
}
