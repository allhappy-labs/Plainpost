package postgres

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"testing"
	"time"
)

// liveRuntimeLockRepositories opens two Repositories on one live database, as
// two Node processes would, sharing a runtime lock key unique to the test so
// no other live test or package contends for it. The key has the top bit of
// both halves set, so the pg_locks proof must read them as unsigned values.
func liveRuntimeLockRepositories(t *testing.T, interval time.Duration) (*Repository, *Repository) {
	t.Helper()
	first, schema := liveSchema(t)
	second, err := openSchema(context.Background(), os.Getenv("TEST_POSTGRES_URL"), schema)
	if err != nil {
		t.Fatal(err)
	}
	withLiveSealer(second)
	t.Cleanup(second.Close)
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	key := int64(binary.BigEndian.Uint64(random[:]) | 0x8000000080000000)
	for _, repository := range []*Repository{first, second} {
		repository.runtimeLockKey = key
		repository.runtimeLockCheckInterval = interval
	}
	return first, second
}

func acquireLiveRuntimeLock(t *testing.T, repository *Repository) *runtimeLockLease {
	t.Helper()
	lease, err := repository.AcquireRuntimeLock(context.Background())
	if err != nil {
		t.Fatalf("AcquireRuntimeLock() = %v", err)
	}
	t.Cleanup(lease.Release)
	return lease
}

// A healthy lock connection passes every check: the lease reports no loss
// while it holds the lock, a second process is refused, and Release closes
// Lost without a value and lets the second process in.
func TestLiveRuntimeLockSupervisionKeepsAHeldLock(t *testing.T) {
	const interval = 50 * time.Millisecond
	first, second := liveRuntimeLockRepositories(t, interval)
	lease := acquireLiveRuntimeLock(t, first)

	select {
	case err, open := <-lease.Lost():
		t.Fatalf("Lost() while the lock is held = %v (open=%t), want no report", err, open)
	case <-time.After(6 * interval):
	}
	if _, err := second.AcquireRuntimeLock(context.Background()); !errors.Is(err, ErrRuntimeLockHeld) {
		t.Fatalf("second AcquireRuntimeLock() while held = %v, want ErrRuntimeLockHeld", err)
	}

	lease.Release()
	select {
	case err, open := <-lease.Lost():
		if open || err != nil {
			t.Fatalf("Lost() after Release = %v (open=%t), want closed without a value", err, open)
		}
	case <-time.After(time.Second):
		t.Fatal("Lost() did not close after Release")
	}
	acquireLiveRuntimeLock(t, second)
}

// PostgreSQL ends the lock holder's session while its connection is idle. pgx
// would not notice until the connection is used, so without supervision Lost
// stays silent while another process already holds the lock. The lease's
// periodic check reports the loss within a few check intervals.
//
// The second process can acquire the lock as soon as the session ends, before
// the first process has noticed: that race is inherent to a session lock, and
// its width is what the check interval bounds.
func TestLiveRuntimeLockLossIsReportedWhileTheConnectionIsIdle(t *testing.T) {
	const interval = 200 * time.Millisecond
	first, second := liveRuntimeLockRepositories(t, interval)
	lease := acquireLiveRuntimeLock(t, first)
	lease.lockConnection()
	pid := lease.connection.Conn().PgConn().PID()
	lease.unlockConnection()

	ctx := context.Background()
	terminated := false
	// The timeout form waits until the backend has exited.
	if err := second.pool.QueryRow(ctx, "SELECT pg_terminate_backend($1, 5000)", int32(pid)).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("pg_terminate_backend(lock holder) = %t, %v", terminated, err)
	}
	endedAt := time.Now()

	secondLease, err := second.AcquireRuntimeLock(ctx)
	if err != nil {
		t.Fatalf("second AcquireRuntimeLock() after the holder's session ended = %v, want the lock", err)
	}
	t.Cleanup(secondLease.Release)

	select {
	case lost, open := <-lease.Lost():
		if !open || !errors.Is(lost, errRuntimeLockConnectionLost) {
			t.Fatalf("Lost() after the session ended = %v (open=%t), want errRuntimeLockConnectionLost", lost, open)
		}
		if elapsed := time.Since(endedAt); elapsed > 4*interval {
			t.Fatalf("Lost() reported %v after the session ended, want within four check intervals (%v)", elapsed, 4*interval)
		}
	case <-time.After(2*interval + 5*time.Second):
		t.Fatalf("Lost() never reported the ended session")
	}
	if _, open := <-lease.Lost(); open {
		t.Fatal("Lost() yielded a second value")
	}

	// The new holder's own lease stays healthy.
	select {
	case lost, open := <-secondLease.Lost():
		t.Fatalf("second holder's Lost() = %v (open=%t), want no report", lost, open)
	case <-time.After(3 * interval):
	}
}

// A lock connection that is still alive but no longer holds the advisory lock
// has lost ownership as surely as a dead one.
func TestLiveRuntimeLockReportsALockNoLongerHeld(t *testing.T) {
	const interval = 50 * time.Millisecond
	first, second := liveRuntimeLockRepositories(t, interval)
	lease := acquireLiveRuntimeLock(t, first)

	lease.lockConnection()
	unlocked := false
	err := lease.connection.QueryRow(context.Background(), "SELECT pg_advisory_unlock($1)", lease.key).Scan(&unlocked)
	lease.unlockConnection()
	if err != nil || !unlocked {
		t.Fatalf("pg_advisory_unlock(lock connection) = %t, %v", unlocked, err)
	}

	select {
	case lost, open := <-lease.Lost():
		if !open || !errors.Is(lost, errRuntimeLockNotHeld) {
			t.Fatalf("Lost() after unlock = %v (open=%t), want errRuntimeLockNotHeld", lost, open)
		}
	case <-time.After(2*interval + 5*time.Second):
		t.Fatal("Lost() never reported the released lock")
	}
	acquireLiveRuntimeLock(t, second)
}

// A PostgreSQL restart ends the lock session and fails other database work at
// about the same time. The Runtime asks the lease directly before it returns
// such a failure, so Check must see the ended session at once, before the
// periodic check (here an hour away) could report it on Lost.
func TestLiveRuntimeLockCheckSeesAnEndedSessionBeforeSupervision(t *testing.T) {
	first, second := liveRuntimeLockRepositories(t, time.Hour)
	lease := acquireLiveRuntimeLock(t, first)
	ctx := context.Background()
	if err := lease.Check(ctx); err != nil {
		t.Fatalf("Check() while the lock is held = %v, want nil", err)
	}

	lease.lockConnection()
	pid := lease.connection.Conn().PgConn().PID()
	lease.unlockConnection()
	// At the same moment, ordinary work on the pool fails: a worker would see
	// this error first and fail the Runtime with it.
	workerConnection, err := first.raw.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer workerConnection.Release()
	workerPID := workerConnection.Conn().PgConn().PID()
	terminated := false
	if err := second.pool.QueryRow(ctx, "SELECT pg_terminate_backend($1, 5000) AND pg_terminate_backend($2, 5000)", int32(pid), int32(workerPID)).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("pg_terminate_backend(lock holder, worker) = %t, %v", terminated, err)
	}
	if _, err := workerConnection.Exec(ctx, "SELECT 1"); err == nil {
		t.Fatal("worker query after its session ended = nil, want a database error")
	}

	// Nothing has used the idle lock connection, so Lost is still silent.
	// (Check's failed query below lets pgx close the connection, after which
	// Lost may report too.)
	select {
	case lost, open := <-lease.Lost():
		t.Fatalf("Lost() = %v (open=%t) before any check, want no report yet", lost, open)
	default:
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := lease.Check(checkCtx); !errors.Is(err, errRuntimeLockConnectionLost) {
		t.Fatalf("Check() after the lock session ended = %v, want errRuntimeLockConnectionLost", err)
	}

	// A live session whose lock was released is not held either.
	secondLease := acquireLiveRuntimeLock(t, second)
	secondLease.lockConnection()
	unlocked := false
	err = secondLease.connection.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", secondLease.key).Scan(&unlocked)
	secondLease.unlockConnection()
	if err != nil || !unlocked {
		t.Fatalf("pg_advisory_unlock(second lock connection) = %t, %v", unlocked, err)
	}
	if err := secondLease.Check(ctx); !errors.Is(err, errRuntimeLockNotHeld) {
		t.Fatalf("Check() after unlock = %v, want errRuntimeLockNotHeld", err)
	}
	secondLease.Release()
	if err := secondLease.Check(ctx); !errors.Is(err, errRuntimeLockReleased) {
		t.Fatalf("Check() after Release = %v, want errRuntimeLockReleased", err)
	}
}

// pg_locks shows a bigint advisory key's halves as unsigned 32-bit values.
func TestAdvisoryLockKeyPartsAreUnsignedHalves(t *testing.T) {
	for _, test := range []struct {
		key               int64
		classID, objectID int64
	}{
		{nodeRuntimeLockID, 0x504c4e52, 0x554e544d},
		{-1, math.MaxUint32, math.MaxUint32},
		{math.MinInt64, 0x80000000, 0},
		{1, 0, 1},
	} {
		classID, objectID := advisoryLockKeyParts(test.key)
		if classID != test.classID || objectID != test.objectID {
			t.Fatalf("advisoryLockKeyParts(%#x) = %#x, %#x; want %#x, %#x", test.key, classID, objectID, test.classID, test.objectID)
		}
	}
}
