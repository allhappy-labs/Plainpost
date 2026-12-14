package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type liveUnstartedHeadClock struct {
	mu      sync.Mutex
	base    time.Time
	elapsed time.Duration
}

func (clock *liveUnstartedHeadClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.base.Add(clock.elapsed)
}

func (clock *liveUnstartedHeadClock) Advance(duration time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.elapsed += duration
}

func recordLiveUnstartedDelete(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, id, rawID string) mail.OperationJournal {
	t.Helper()
	canonical := []byte(id)
	entry := mail.OperationJournal{
		ID: id, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: provider.OperationDelete, Canonical: canonical,
		RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: rawID},
	}
	if _, err := repository.RecordDurableOperation(context.Background(), liveAccount, entry); err != nil {
		t.Fatal(err)
	}
	return entry
}

// A claim that resolves an abandoned head, then records the next head, only
// changes the process-local observations once its transaction commits. When
// the commit fails with a retryable serialization error, the retry still sees
// the abandoned head's original first observation and resolves it, instead of
// restarting its window and claiming it.
func TestLiveSerializationRetryKeepsAbandonedHeadObservation(t *testing.T) {
	isolateProcessOperationLeaseOwners(t)
	repository, logical := liveRepository(t)
	claimer := uniqueLiveLeaseOwner(t, "retry-claimer")
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	clock := &liveUnstartedHeadClock{base: time.Now()}
	repository.SetUnstartedHeadClock(clock.Now)
	abandoned := recordLiveUnstartedDelete(t, repository, logical, "retry-abandoned-head", "71")
	next := recordLiveUnstartedDelete(t, repository, logical, "retry-next-head", "72")

	now := time.Now().UTC().Add(time.Second)
	observed, err := repository.RecoverDurableOperation(ctx, liveAccount, abandoned.ID, abandoned.Digest, now)
	if err != nil || observed.State != mail.OperationPending {
		t.Fatalf("RecoverDurableOperation() recording the head = %#v, %v; want pending", observed, err)
	}
	clock.Advance(mail.UnstartedHeadWindow)

	injected := 0
	repository.beforeCommit = func() error {
		injected++
		if injected == 1 {
			return &pgconn.PgError{Code: "40001", Message: "injected serialization failure"}
		}
		return nil
	}
	defer func() { repository.beforeCommit = nil }()
	claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, claimer, now, now.Add(mail.OperationClaimLease))
	if err != nil {
		t.Fatalf("ClaimMailboxOperation() = %v", err)
	}
	if injected != 2 {
		t.Fatalf("commit attempts = %d, want the injected failure and one retry", injected)
	}
	if !acquired || claimed.ID != next.ID {
		t.Fatalf("ClaimMailboxOperation() after a retried commit = %#v acquired=%t; want the next head claimed after the abandoned head resolved", claimed, acquired)
	}
	resolved, err := repository.ReadDurableOperation(ctx, liveAccount, abandoned.ID)
	if err != nil || resolved.State != mail.OperationConflicted {
		t.Fatalf("abandoned head after a retried commit = %#v, %v; want conflicted", resolved, err)
	}
}

// Restart recovery runs only under the Node runtime's PostgreSQL advisory
// lock, which admits one Node process per database. An execution lease this
// process never took was taken by a process that no longer holds the lock, so
// its future expiry does not keep the row executing: a pre-start row returns
// to pending and a provider-started row becomes reconciling. A live lease
// taken by this process still holds recovery off its row.
func TestLiveRecoveryTreatsForeignProcessLeasesAsDead(t *testing.T) {
	isolateProcessOperationLeaseOwners(t)
	repository, _ := liveRepository(t)
	localOwner := uniqueLiveLeaseOwner(t, "this-process-mutation-owner")
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond).Add(time.Second)
	mailbox := func(name string) identity.LogicalMailboxID {
		logical := logicalMailboxID(t, []byte(name))
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		return logical
	}
	// A dead process's claim: the same statement ClaimMailboxOperation
	// writes, by an owner this process never used.
	foreignClaim := func(entry mail.OperationJournal, owner string, started bool) {
		t.Helper()
		if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET state='executing',attempt=attempt+1,lease_owner=$4,lease_expires_at=$5 WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='pending'", liveAccount.String(), entry.ID, entry.Digest[:], owner, now.Add(mail.OperationClaimLease)); err != nil {
			t.Fatal(err)
		}
		if started {
			if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET provider_started_at=$4,lease_expires_at=$5 WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='executing'", liveAccount.String(), entry.ID, entry.Digest[:], now, now.Add(mail.ProviderCallLease)); err != nil {
				t.Fatal(err)
			}
		}
	}

	unstarted := recordLiveUnstartedDelete(t, repository, mailbox("01234567890123456789foreign-pend"), "foreign-unstarted-lease", "81")
	foreignClaim(unstarted, uniqueLiveLeaseOwner(t, "dead-process-owner-unstarted"), false)
	repaired, err := repository.RecoverDurableOperation(ctx, liveAccount, unstarted.ID, unstarted.Digest, now.Add(time.Second))
	if err != nil || repaired.State != mail.OperationPending || repaired.LeaseOwner != "" || repaired.LeaseExpiresAt != nil {
		t.Fatalf("RecoverDurableOperation(foreign live pre-start lease) = %#v, %v; want pending", repaired, err)
	}

	started := recordLiveUnstartedDelete(t, repository, mailbox("01234567890123456789foreign-strt"), "foreign-started-lease", "82")
	foreignClaim(started, uniqueLiveLeaseOwner(t, "dead-process-owner-started"), true)
	reconciling, err := repository.RecoverDurableOperation(ctx, liveAccount, started.ID, started.Digest, now.Add(time.Second))
	if err != nil || reconciling.State != mail.OperationReconciling || reconciling.LeaseOwner != "" || reconciling.ProviderStartedAt == nil {
		t.Fatalf("RecoverDurableOperation(foreign live provider lease) = %#v, %v; want reconciling", reconciling, err)
	}

	ownedLogical := mailbox("01234567890123456789this-process")
	owned := recordLiveUnstartedDelete(t, repository, ownedLogical, "this-process-lease", "83")
	claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, ownedLogical, localOwner, now, now.Add(mail.OperationClaimLease))
	if err != nil || !acquired || claimed.ID != owned.ID {
		t.Fatalf("ClaimMailboxOperation() = %#v acquired=%t err=%v", claimed, acquired, err)
	}
	held, err := repository.RecoverDurableOperation(ctx, liveAccount, owned.ID, owned.Digest, now.Add(time.Second))
	if err != nil || held.State != mail.OperationExecuting || held.LeaseOwner != localOwner {
		t.Fatalf("RecoverDurableOperation(this process's live lease) = %#v, %v; want untouched executing row", held, err)
	}
	if _, err := repository.MarkOperationProviderStarted(ctx, liveAccount, owned.ID, owned.Digest, localOwner, now.Add(2*time.Second)); err != nil {
		t.Fatalf("MarkOperationProviderStarted() after recovery = %v", err)
	}
	held, err = repository.RecoverDurableOperation(ctx, liveAccount, owned.ID, owned.Digest, now.Add(time.Minute))
	if err != nil || held.State != mail.OperationExecuting || held.ProviderStartedAt == nil {
		t.Fatalf("RecoverDurableOperation(this process's live provider lease) = %#v, %v; want untouched executing row", held, err)
	}
}

// An attempt whose own work fails publishes none of its buffered observation
// changes. When the work fails with a serialization error after resolving the
// head and recording its successor, the retry still sees the head's original
// observation; when it fails with any other error, the transaction ends and
// the process-wide observations are exactly as they were.
func TestLiveFailedTransactionWorkPublishesNoHeadObservations(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	clock := &liveUnstartedHeadClock{base: time.Now()}
	repository.SetUnstartedHeadClock(clock.Now)
	logical := logicalMailboxID(t, []byte("01234567890123456789work-failure"))
	head := func(id string) mail.OperationJournal {
		return mail.OperationJournal{ID: id, Digest: mail.Digest([]byte(id)), LogicalMailbox: logical, State: mail.OperationPending}
	}
	if err := repository.transactObservingHeads(ctx, func(tx pgx.Tx, heads *unstartedHeadAttempt) error {
		heads.observe(liveAccount, head("work-failure-abandoned"))
		return nil
	}); err != nil {
		t.Fatalf("recording the head = %v", err)
	}
	clock.Advance(mail.UnstartedHeadWindow)

	failure := errors.New("injected non-retryable work failure")
	attempts := 0
	err := repository.transactObservingHeads(ctx, func(tx pgx.Tx, heads *unstartedHeadAttempt) error {
		attempts++
		if _, err := tx.Exec(ctx, "SELECT 1"); err != nil {
			return err
		}
		if !heads.observe(liveAccount, head("work-failure-abandoned")) {
			t.Errorf("attempt %d: the abandoned head's original observation was lost", attempts)
		}
		heads.forgetOperation(liveAccount, logical, "work-failure-abandoned")
		if heads.observe(liveAccount, head("work-failure-next")) {
			t.Errorf("attempt %d: the next head expired on its recording pass", attempts)
		}
		if attempts == 1 {
			return &pgconn.PgError{Code: "40001", Message: "injected serialization failure"}
		}
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("transactObservingHeads() = %v, want the non-retryable work failure", err)
	}
	if attempts != 2 {
		t.Fatalf("work attempts = %d, want the serialization failure and one retry", attempts)
	}

	observations := &repository.unstartedHeads
	observations.mu.Lock()
	observed, found := observations.heads[unstartedHeadKey{account: liveAccount, logical: logical}]
	observations.mu.Unlock()
	if !found || observed.id != "work-failure-abandoned" {
		t.Fatalf("observation after failed work = %#v found=%t; want the abandoned head's original observation", observed, found)
	}
}
