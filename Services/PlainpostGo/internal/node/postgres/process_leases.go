package postgres

import "sync"

// processOperationLeaseOwners records every owner that has claimed a durable
// operation's execution lease in this process. It is process-wide, not per
// Repository or per tenant, because what it proves is about the process.
//
// Restart recovery (RecoverDurableOperation) runs only under the runtime's
// ownership lease, which the runtime takes before bootstrap and recovery. In
// single mode that is the session-scoped PostgreSQL advisory lock
// (AcquireRuntimeLock): at most one session holds it per database. In multi
// mode it is the tenant's runtime lease (node_tenant_runtime_leases): at most
// one process holds it per tenant, and the old holder's lease reports Lost
// before it can expire, so before a new holder can claim it. Either way an
// execution lease whose owner never claimed in this process was taken by a
// process that has since died or lost ownership of the account's tenant. Its
// expiry is not evidence that an executor is still running, and recovery
// treats it as expired instead of blocking startup until it lapses. An owner
// is recorded before its claim transaction starts, so a lease can never be
// visible to recovery before its owner is known here.
//
// Losing the advisory lock is not instantaneous for the loser. PostgreSQL
// releases it the moment the session ends, but the losing process learns of it
// only from the lock lease's periodic check, within one check interval plus
// the check timeout (20 s by default), and only then stops its runtime. A
// second process that acquires the lock and recovers inside that window can
// repair a lease the loser is still using. The loser's later provider-start
// stamp or completion then fails its lease-owner check, so no provider call
// starts twice; a call already running can end delivery_uncertain. A tenant
// lease's Lost precedes its expiry, but the runtime's stop after Lost is not
// bounded by that margin, so the same window exists: a runtime still inside a
// provider call when the lease expires can overlap the next holder's
// recovery, with the same outcome. On an orderly shutdown the leaser releases
// a tenant's lease only after the runtime has stopped.
//
// Owners are random per mutation service generation (one per runtime
// reconfiguration), so one set serves every tenant of a process, and it
// stays small for the lifetime of a process.
var processOperationLeaseOwners operationLeaseOwners

type operationLeaseOwners struct {
	mu     sync.Mutex
	owners map[string]struct{}
}

func (leases *operationLeaseOwners) add(owner string) {
	leases.mu.Lock()
	defer leases.mu.Unlock()
	if leases.owners == nil {
		leases.owners = make(map[string]struct{})
	}
	leases.owners[owner] = struct{}{}
}

func (leases *operationLeaseOwners) contains(owner string) bool {
	leases.mu.Lock()
	defer leases.mu.Unlock()
	_, found := leases.owners[owner]
	return found
}
