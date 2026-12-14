package postgres

import (
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The observation clock counts only this process's time watching one receipt
// as its mailbox head: the recording pass never expires, a different head
// starts afresh, and a dropped observation starts afresh.
func TestUnstartedHeadObservationsCountOnlyObservedHeadTime(t *testing.T) {
	var elapsed time.Duration
	base := time.Now()
	var observations unstartedHeadObservations
	observations.reset(func() time.Time { return base.Add(elapsed) })
	account := identity.AccountID{1}
	head := func(id string, logical byte) mail.OperationJournal {
		return mail.OperationJournal{ID: id, Digest: mail.Digest([]byte(id)), LogicalMailbox: identity.LogicalMailboxID{logical}, State: mail.OperationPending}
	}

	if committedObserve(&observations, account, head("first", 1)) {
		t.Fatal("the recording pass expired the head")
	}
	elapsed = mail.UnstartedHeadWindow - time.Nanosecond
	if committedObserve(&observations, account, head("first", 1)) {
		t.Fatal("head expired inside the window")
	}
	if committedObserve(&observations, account, head("other-mailbox", 2)) {
		t.Fatal("another mailbox's head inherited an observation")
	}
	elapsed = mail.UnstartedHeadWindow
	if !committedObserve(&observations, account, head("first", 1)) {
		t.Fatal("head observed for the whole window did not expire")
	}

	// The next head of the same mailbox starts its own window.
	if committedObserve(&observations, account, head("second", 1)) {
		t.Fatal("the next head inherited its predecessor's observation")
	}
	elapsed += mail.UnstartedHeadWindow - time.Nanosecond
	if committedObserve(&observations, account, head("second", 1)) {
		t.Fatal("the next head expired inside its own window")
	}
	// Forgetting another receipt keeps the observation; forgetting the
	// mailbox (its head started, or the queue drained) drops it.
	committedForgetOperation(&observations, account, identity.LogicalMailboxID{1}, "first")
	elapsed += time.Nanosecond
	if !committedObserve(&observations, account, head("second", 1)) {
		t.Fatal("forgetting a former head dropped the current head's observation")
	}
	committedForgetMailbox(&observations, account, identity.LogicalMailboxID{1})
	if committedObserve(&observations, account, head("second", 1)) {
		t.Fatal("a dropped observation expired on its recording pass")
	}
	committedForgetOperation(&observations, account, identity.LogicalMailboxID{1}, "second")
	elapsed += mail.UnstartedHeadWindow
	if committedObserve(&observations, account, head("second", 1)) {
		t.Fatal("forgetOperation left the observation in place")
	}

	// A fresh process clock discards every observation.
	observations.reset(func() time.Time { return base.Add(elapsed) })
	if committedObserve(&observations, account, head("second", 1)) {
		t.Fatal("reset kept an observation")
	}
}

// committedObserve observes head in one attempt that commits.
func committedObserve(observations *unstartedHeadObservations, account identity.AccountID, head mail.OperationJournal) bool {
	attempt := observations.begin()
	expired := attempt.observe(account, head)
	attempt.apply()
	return expired
}

func committedForgetMailbox(observations *unstartedHeadObservations, account identity.AccountID, logical identity.LogicalMailboxID) {
	attempt := observations.begin()
	attempt.forgetMailbox(account, logical)
	attempt.apply()
}

func committedForgetOperation(observations *unstartedHeadObservations, account identity.AccountID, logical identity.LogicalMailboxID, id string) {
	attempt := observations.begin()
	attempt.forgetOperation(account, logical, id)
	attempt.apply()
}

// An attempt sees its own changes at once, but they reach the process-wide
// observations only when it commits. A rolled-back or retried attempt that
// resolved a head and recorded its successor leaves the head's original
// observation, and an attempt whose commit outcome is unknown drops the
// observations it changed.
func TestUnstartedHeadAttemptChangesApplyOnlyAfterCommit(t *testing.T) {
	var elapsed time.Duration
	base := time.Now()
	var observations unstartedHeadObservations
	observations.reset(func() time.Time { return base.Add(elapsed) })
	account := identity.AccountID{3}
	logical := identity.LogicalMailboxID{1}
	head := func(id string) mail.OperationJournal {
		return mail.OperationJournal{ID: id, Digest: mail.Digest([]byte(id)), LogicalMailbox: logical, State: mail.OperationPending}
	}
	committedObserve(&observations, account, head("abandoned"))
	elapsed = mail.UnstartedHeadWindow

	// A retried attempt: resolve the head, record the next one, never commit.
	retried := observations.begin()
	if !retried.observe(account, head("abandoned")) {
		t.Fatal("the head observed for the whole window did not expire")
	}
	retried.forgetOperation(account, logical, "abandoned")
	if retried.observe(account, head("next")) {
		t.Fatal("the next head expired on its recording pass")
	}
	if retried.observe(account, head("abandoned")) {
		t.Fatal("the attempt did not see its own change")
	}
	// The retry sees the original observation.
	retry := observations.begin()
	if !retry.observe(account, head("abandoned")) {
		t.Fatal("a discarded attempt restarted the abandoned head's window")
	}
	retry.forgetOperation(account, logical, "abandoned")
	retry.observe(account, head("next"))
	retry.apply()
	elapsed += mail.UnstartedHeadWindow - time.Nanosecond
	if committedObserve(&observations, account, head("next")) {
		t.Fatal("the committed next head expired inside its window")
	}
	elapsed += time.Nanosecond
	if !committedObserve(&observations, account, head("next")) {
		t.Fatal("the committed next head observation was lost")
	}

	// Commit outcome unknown: the changed mailbox loses its observation.
	uncertain := observations.begin()
	uncertain.forgetOperation(account, logical, "other")
	uncertain.observe(account, head("next"))
	uncertain.discardUncertain()
	if !committedObserve(&observations, account, head("next")) {
		t.Fatal("an attempt that changed nothing dropped an observation")
	}
	uncertain = observations.begin()
	uncertain.forgetOperation(account, logical, "next")
	uncertain.discardUncertain()
	if committedObserve(&observations, account, head("next")) {
		t.Fatal("an uncertain commit kept the observation it dropped")
	}
	uncertain = observations.begin()
	uncertain.observe(account, head("uncertain"))
	uncertain.discardUncertain()
	elapsed += mail.UnstartedHeadWindow
	if committedObserve(&observations, account, head("uncertain")) {
		t.Fatal("an uncertain commit published the observation it recorded")
	}
}

// Two attempts on one mailbox can commit in one order and publish in the
// other. The later publication cannot tell which is newer, so it drops the
// observation instead of restoring a stale one; a reset discards attempts
// begun before it.
func TestUnstartedHeadAttemptConflictsDropTheObservation(t *testing.T) {
	var elapsed time.Duration
	base := time.Now()
	var observations unstartedHeadObservations
	observations.reset(func() time.Time { return base.Add(elapsed) })
	account := identity.AccountID{4}
	logical := identity.LogicalMailboxID{2}
	head := mail.OperationJournal{ID: "repaired", Digest: mail.Digest([]byte("repaired")), LogicalMailbox: logical, State: mail.OperationPending}

	stale := observations.begin()
	stale.observe(account, head)
	repair := observations.begin()
	repair.observe(account, head)
	repair.forgetOperation(account, logical, head.ID)
	repair.apply()
	stale.apply()
	elapsed = mail.UnstartedHeadWindow
	if committedObserve(&observations, account, head) {
		t.Fatal("a stale publication restored an observation another attempt dropped")
	}

	other := observations.begin()
	other.observe(account, mail.OperationJournal{ID: "other-mailbox", LogicalMailbox: identity.LogicalMailboxID{9}, State: mail.OperationPending})
	elapsed += mail.UnstartedHeadWindow
	unrelated := committedObserve(&observations, account, head)
	other.apply()
	if !unrelated {
		t.Fatal("an attempt on another mailbox interfered")
	}

	beforeReset := observations.begin()
	beforeReset.observe(account, mail.OperationJournal{ID: "before-reset", LogicalMailbox: logical, State: mail.OperationPending})
	observations.reset(func() time.Time { return base.Add(elapsed) })
	beforeReset.apply()
	if committedObserve(&observations, account, head) {
		t.Fatal("an attempt begun before reset published into the fresh observations")
	}
}

// Claim and recovery transactions observe heads concurrently.
func TestUnstartedHeadObservationsAreSafeForConcurrentUse(t *testing.T) {
	var observations unstartedHeadObservations
	account := identity.AccountID{2}
	var wait sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			entry := mail.OperationJournal{ID: "concurrent", LogicalMailbox: identity.LogicalMailboxID{byte(worker % 2)}, State: mail.OperationPending}
			for iteration := range 200 {
				committedObserve(&observations, account, entry)
				committedForgetOperation(&observations, account, entry.LogicalMailbox, "concurrent")
				committedForgetMailbox(&observations, account, entry.LogicalMailbox)
				attempt := observations.begin()
				attempt.observe(account, entry)
				attempt.forgetMailbox(account, entry.LogicalMailbox)
				if iteration%2 == 0 {
					attempt.discardUncertain()
				}
			}
		}(worker)
	}
	wait.Wait()
}
