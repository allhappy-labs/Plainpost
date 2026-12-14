package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"testing"
	"time"
)

// reset forgets every recorded owner. It is test-only: a process never
// forgets an owner it claimed with.
func (leases *operationLeaseOwners) reset() {
	leases.mu.Lock()
	defer leases.mu.Unlock()
	leases.owners = nil
}

// isolateProcessOperationLeaseOwners gives a test an empty process-wide owner
// set and empties it again when the test ends, so owners claimed by one test
// never make another test's leases look like this process's.
func isolateProcessOperationLeaseOwners(t *testing.T) {
	t.Helper()
	processOperationLeaseOwners.reset()
	t.Cleanup(processOperationLeaseOwners.reset)
}

// uniqueLiveLeaseOwner returns name with a random suffix, so a lease owner is
// never shared across tests or repeated runs (-count>1).
func uniqueLiveLeaseOwner(t *testing.T, name string) string {
	t.Helper()
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	return name + "-" + hex.EncodeToString(suffix[:])
}

func TestOperationLeaseOwnersResetForgetsEveryOwner(t *testing.T) {
	var leases operationLeaseOwners
	leases.add("first")
	leases.add("second")
	if !leases.contains("first") || !leases.contains("second") {
		t.Fatal("added owners are not recorded")
	}
	leases.reset()
	if leases.contains("first") || leases.contains("second") {
		t.Fatal("reset kept an owner")
	}
	leases.add("third")
	if !leases.contains("third") {
		t.Fatal("an owner added after reset is not recorded")
	}
}

// Check waits for a periodic check that holds the lock connection, but only
// until its context ends: the Runtime calls it with a short bound while it is
// already stopping.
func TestRuntimeLockCheckWaitIsBoundedByItsContext(t *testing.T) {
	lease := &runtimeLockLease{done: make(chan struct{}), connectionSlot: make(chan struct{}, 1)}
	lease.lockConnection()
	defer lease.unlockConnection()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	started := time.Now()
	if err := lease.Check(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Check() while the connection is busy = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("Check() waited %v with a 20ms context", elapsed)
	}
}
