package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// unstartedHeadObservations measures, per logical mailbox queue, how long this
// process has observed one never-started receipt as that queue's head. It is
// the only clock for resolving an abandoned never-started receipt: admission
// age (available_at) also counts time the receipt spent queued behind another
// head, in a RetrySafe backoff, or while the Node was down, none of which is
// time it could have run.
//
// An observation is keyed by mailbox and names one receipt, so it is replaced
// as soon as a different receipt is observed as that head and dropped when the
// head is not an unstarted receipt (the queue is empty, or the head started,
// is reconciling or is in backoff). Writes that end a receipt's time at the
// head (provider start, restart repair, abandonment) drop it too. A receipt
// that became terminal through another path can never be observed as a head
// again, so its stale observation is never consulted and is replaced by the
// next head. The map therefore holds at most one entry per logical mailbox.
//
// Observations are read and changed only through an unstartedHeadAttempt,
// one per database transaction attempt. The attempt's changes reach the map
// only after that transaction commits, so a rolled-back or retried attempt
// (for example one that resolved an abandoned head and then lost a
// serialization race) leaves the head's original observation in place.
//
// The zero value is ready to use; the clock defaults to time.Now, whose
// monotonic reading makes the measurement immune to wall-clock steps.
type unstartedHeadObservations struct {
	mu    sync.Mutex
	clock func() time.Time
	heads map[unstartedHeadKey]unstartedHeadObservation
	// versions counts the committed changes to each mailbox's observation,
	// so an attempt can tell whether another attempt changed the same mailbox
	// between its read and its commit. It holds one counter per mailbox.
	versions map[unstartedHeadKey]uint64
	// generation changes when reset discards every observation; attempts
	// begun before the reset apply nothing.
	generation uint64
}

// unstartedHeadKey includes the tenant: two tenants may hold the same
// account ID.
type unstartedHeadKey struct {
	tenant  tenant.ID
	account identity.AccountID
	logical identity.LogicalMailboxID
}

type unstartedHeadObservation struct {
	id     string
	digest [sha256.Size]byte
	since  time.Time
}

// unstartedHeadAttempt buffers one transaction attempt's reads and changes of
// the observations. It is used by that attempt's goroutine only.
type unstartedHeadAttempt struct {
	observations *unstartedHeadObservations
	generation   uint64
	// tenant scopes every key the attempt reads or changes.
	tenant tenant.ID
	// bases holds each touched mailbox's committed version at first touch.
	bases map[unstartedHeadKey]uint64
	// changes holds each changed mailbox's final observation; nil drops it.
	changes map[unstartedHeadKey]*unstartedHeadObservation
}

// begin starts buffering one transaction attempt under the zero tenant.
func (observations *unstartedHeadObservations) begin() *unstartedHeadAttempt {
	return observations.beginTenant(tenant.ID{})
}

// beginTenant starts buffering one transaction attempt of tenant id.
func (observations *unstartedHeadObservations) beginTenant(id tenant.ID) *unstartedHeadAttempt {
	observations.mu.Lock()
	defer observations.mu.Unlock()
	return &unstartedHeadAttempt{observations: observations, generation: observations.generation, tenant: id}
}

// current returns the mailbox's observation as this attempt sees it: its own
// change if it made one, otherwise the committed observation.
func (attempt *unstartedHeadAttempt) current(key unstartedHeadKey) (unstartedHeadObservation, bool) {
	if change, changed := attempt.changes[key]; changed {
		if change == nil {
			return unstartedHeadObservation{}, false
		}
		return *change, true
	}
	observations := attempt.observations
	observations.mu.Lock()
	defer observations.mu.Unlock()
	if _, touched := attempt.bases[key]; !touched {
		if attempt.bases == nil {
			attempt.bases = make(map[unstartedHeadKey]uint64)
		}
		attempt.bases[key] = observations.versions[key]
	}
	current, found := observations.heads[key]
	return current, found
}

func (attempt *unstartedHeadAttempt) stage(key unstartedHeadKey, change *unstartedHeadObservation) {
	if attempt.changes == nil {
		attempt.changes = make(map[unstartedHeadKey]*unstartedHeadObservation)
	}
	attempt.changes[key] = change
}

// observe records head as the unstarted head of its mailbox queue and reports
// whether this process has observed it continuously as that head for at least
// mail.UnstartedHeadWindow. The pass that first records a receipt never
// reports it expired.
func (attempt *unstartedHeadAttempt) observe(account identity.AccountID, head mail.OperationJournal) bool {
	key := unstartedHeadKey{tenant: attempt.tenant, account: account, logical: head.LogicalMailbox}
	current, found := attempt.current(key)
	now := attempt.observations.now()
	if !found || current.id != head.ID || current.digest != head.Digest {
		attempt.stage(key, &unstartedHeadObservation{id: head.ID, digest: head.Digest, since: now})
		return false
	}
	return now.Sub(current.since) >= mail.UnstartedHeadWindow
}

// forgetMailbox drops the observation of a mailbox whose queue head is not an
// unstarted receipt.
func (attempt *unstartedHeadAttempt) forgetMailbox(account identity.AccountID, logical identity.LogicalMailboxID) {
	key := unstartedHeadKey{tenant: attempt.tenant, account: account, logical: logical}
	if _, found := attempt.current(key); found {
		attempt.stage(key, nil)
	}
}

// forgetOperation drops a mailbox's observation only if it still names id.
func (attempt *unstartedHeadAttempt) forgetOperation(account identity.AccountID, logical identity.LogicalMailboxID, id string) {
	key := unstartedHeadKey{tenant: attempt.tenant, account: account, logical: logical}
	if current, found := attempt.current(key); found && current.id == id {
		attempt.stage(key, nil)
	}
}

// apply publishes the changes of an attempt whose transaction committed. If
// another attempt committed a change to the same mailbox after this attempt
// read it, the order of the two is unknown, so the mailbox's observation is
// dropped: that can only delay an expiry, never hasten one.
func (attempt *unstartedHeadAttempt) apply() {
	attempt.publish(false)
}

// discardUncertain is for an attempt whose commit outcome is unknown. Every
// mailbox it changed loses its observation, which is safe whether or not the
// transaction committed.
func (attempt *unstartedHeadAttempt) discardUncertain() {
	attempt.publish(true)
}

func (attempt *unstartedHeadAttempt) publish(uncertain bool) {
	if attempt == nil || len(attempt.changes) == 0 {
		return
	}
	observations := attempt.observations
	observations.mu.Lock()
	defer observations.mu.Unlock()
	if attempt.generation != observations.generation {
		return
	}
	for key, change := range attempt.changes {
		if uncertain || change == nil || observations.versions[key] != attempt.bases[key] {
			delete(observations.heads, key)
		} else {
			if observations.heads == nil {
				observations.heads = make(map[unstartedHeadKey]unstartedHeadObservation)
			}
			observations.heads[key] = *change
		}
		if observations.versions == nil {
			observations.versions = make(map[unstartedHeadKey]uint64)
		}
		observations.versions[key]++
	}
}

func (observations *unstartedHeadObservations) reset(clock func() time.Time) {
	observations.mu.Lock()
	defer observations.mu.Unlock()
	observations.clock = clock
	observations.heads = nil
	observations.versions = nil
	observations.generation++
}

func (observations *unstartedHeadObservations) now() time.Time {
	observations.mu.Lock()
	clock := observations.clock
	observations.mu.Unlock()
	if clock != nil {
		return clock()
	}
	return time.Now()
}

// SetUnstartedHeadClock replaces the monotonic process clock that measures
// how long an unstarted receipt has been observed as its mailbox head, and
// discards every observation, as a fresh Node process would start. Tests use
// it to model elapsed process time; production never calls it.
func (r *Repository) SetUnstartedHeadClock(clock func() time.Time) {
	if r == nil || clock == nil {
		return
	}
	r.unstartedHeads.reset(clock)
}

// expireAbandonedHeadTx is called with the locked current head of a logical
// mailbox queue (the caller holds the mailbox and child row locks) and the
// transaction attempt's observations. A
// never-started receipt that this process has observed as the head for
// mail.UnstartedHeadWindow, and whose device never replayed it to completion,
// resolves to the no-effect conflict (precondition_failed), which is truthful
// because nothing ran at the provider; a draft child's draft moves in the same
// transaction. A head that is not an unstarted receipt that could run now (it
// started, is reconciling, or waits out a RetrySafe backoff) clears the
// observation instead. An execution lease that is still live and belongs to
// another owner is left alone: that executor may be about to mark provider
// start.
func (r *Repository) expireAbandonedHeadTx(ctx context.Context, tx pgx.Tx, heads *unstartedHeadAttempt, account identity.AccountID, head mail.OperationJournal, owner string, now time.Time) (mail.OperationJournal, bool, error) {
	if !head.Unstarted() || (head.State == mail.OperationPending && head.Attempt != 0 && now.Before(head.AvailableAt)) {
		heads.forgetMailbox(account, head.LogicalMailbox)
		return head, false, nil
	}
	if !heads.observe(account, head) {
		return head, false, nil
	}
	if head.State == mail.OperationExecuting && head.LeaseExpiresAt != nil && now.Before(*head.LeaseExpiresAt) && head.LeaseOwner != owner {
		return head, false, nil
	}
	resolved, err := r.finalizeUnstartedOperationConflictTx(ctx, tx, account, head, owner, now, true, unstartedConflictSemantic)
	if err != nil {
		return mail.OperationJournal{}, false, err
	}
	heads.forgetOperation(account, head.LogicalMailbox, head.ID)
	return resolved, true, nil
}

// mailboxQueueHeadIDTx returns the id of the current head of one logical
// mailbox queue, in claim order, or found=false when the queue has no
// non-terminal receipt. The caller holds the mailbox lock.
func mailboxQueueHeadIDTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) (string, bool, error) {
	var id string
	err := tx.QueryRow(ctx, "SELECT id FROM node_operations WHERE account_id=$1 AND logical_mailbox=$2 AND state IN ('pending','executing','reconciling') ORDER BY available_at,created_at,id LIMIT 1", account.String(), logical.Bytes()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}
