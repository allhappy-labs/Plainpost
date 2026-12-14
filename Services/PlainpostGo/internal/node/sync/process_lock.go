package sync

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
)

// ProcessLock is the deliberately tiny seam around the runtime's ownership
// lock. Single mode uses postgresRuntimeLock, the dedicated PostgreSQL
// advisory-lock connection; a multi-mode process passes the tenant's runtime
// lease (RuntimeDependencies.ProcessLock). Deterministic tests use a third
// adapter to prove loser processes perform no provider work before lock
// ownership is established.
type ProcessLock interface {
	Acquire(context.Context) (ProcessLease, error)
}

// ProcessLease is the deliberately small lifetime contract for the runtime's
// ownership. A lock is not interchangeable with a healthy pool: when the
// advisory lock's own connection dies, or the tenant lease cannot be renewed,
// another process may take ownership and the runtime must stop. The postgres
// lease checks its connection periodically, so Lost reports within one check
// interval plus the check timeout; another process may acquire the lock
// inside that window. The tenant lease reports Lost before its database
// expiry, but the runtime's stop after Lost is not bounded by that margin, so
// a runtime still inside a provider call can overlap the next holder there
// too; the late call's lease-owner checks then fail.
//
// Check proves once, now, that the lock is still held, bounded by ctx. Run
// uses it before returning a failure, because a database outage can fail
// other work before Lost reports that the same outage ended the lock session.
type ProcessLease interface {
	Release()
	Lost() <-chan error
	Check(context.Context) error
}

// LossNotifier is a ProcessLease that calls f with the loss once the lease
// is lost (at once if it already is), so the runtime's watch of a held lease
// parks no goroutine (the multi-mode tenant lease). stop unregisters f and
// reports whether that kept it from running. Lost then carries the same
// loss to nobody.
type LossNotifier interface {
	AfterLost(f func(error)) (stop func() bool)
}

// ErrProcessLockNotHeld is wrapped by an Acquire failure that retrying cannot
// cure: the lock this runtime was built for no longer exists (a tenant lease's
// tenure ended). Run's acquisition retry stops at once and reports
// ErrProcessLockUnavailable.
var ErrProcessLockNotHeld = errors.New("sync runtime process lock is not held by this process")

// processLock and processLease keep the unexported names the package's test
// fakes use.
type (
	processLock  = ProcessLock
	processLease = ProcessLease
)

// postgresRuntimeLock is the nil default of RuntimeDependencies.ProcessLock:
// the database-wide session advisory lock.
type postgresRuntimeLock struct{ repository *postgres.Repository }

func (lock postgresRuntimeLock) Acquire(ctx context.Context) (ProcessLease, error) {
	if lock.repository == nil {
		return nil, errors.New("sync runtime repository is unavailable")
	}
	lease, err := lock.repository.AcquireRuntimeLock(ctx)
	if errors.Is(err, postgres.ErrRuntimeLockHeld) {
		return nil, ErrAlreadyRunning
	}
	return lease, err
}
