package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestLiveActionsEnqueueInATransactionAndClaimOnce(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	var id string
	err := repository.Transact(ctx, func(tx ingest.Tx) error {
		var err error
		id, err = ingest.ActionQueue{}.Enqueue(ctx, tx, ingest.Action{AccountID: liveAccount.String(), MailboxID: identity.EncodeLogicalMailboxID(logical), MessageID: "m1", Kind: ingest.ActionMove, DestinationRole: "junk", Source: "rules", SourceRef: "rule-1"})
		return err
	})
	if err != nil || id == "" {
		t.Fatalf("enqueue = %q, %v", id, err)
	}
	now := time.Now().UTC()
	first, err := repository.ClaimIngestActions(ctx, "a", now, 2*time.Minute, 10, ingest.AllActions)
	if err != nil || len(first) != 1 || first[0].Action.DestinationRole != "junk" || first[0].Attempts != 1 {
		t.Fatalf("claim = %#v, %v", first, err)
	}
	if again, _ := repository.ClaimIngestActions(ctx, "b", now, 2*time.Minute, 10, ingest.AllActions); len(again) != 0 {
		t.Fatalf("claimed twice: %#v", again)
	}
	if err := repository.FinishIngestAction(ctx, first[0], ingest.ActionOutcome{State: "done"}); err != nil {
		t.Fatal(err)
	}
	states, err := repository.IngestActionStatus(ctx, liveAccount, "rules", "rule-1")
	if err != nil || len(states) != 1 || states[0].State != "done" {
		t.Fatalf("status = %#v, %v", states, err)
	}
}

func enqueueJunkAction(t *testing.T) (*Repository, identity.LogicalMailboxID, string) {
	t.Helper()
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	var id string
	err := repository.Transact(ctx, func(tx ingest.Tx) error {
		var err error
		id, err = ingest.ActionQueue{}.Enqueue(ctx, tx, ingest.Action{AccountID: liveAccount.String(), MailboxID: identity.EncodeLogicalMailboxID(logical), MessageID: "m1", Kind: ingest.ActionMove, DestinationRole: "junk", Source: "rules", SourceRef: "rule-1"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return repository, logical, id
}

func TestLiveActionsExpiredLeaseIsReclaimedAndStaleOwnerCannotFinish(t *testing.T) {
	repository, _, id := enqueueJunkAction(t)
	ctx := context.Background()
	now := time.Now().UTC()
	first, err := repository.ClaimIngestActions(ctx, "a", now, 2*time.Minute, 10, ingest.AllActions)
	if err != nil || len(first) != 1 || first[0].Attempts != 1 {
		t.Fatalf("first claim = %#v, %v", first, err)
	}
	if early, _ := repository.ClaimIngestActions(ctx, "b", now.Add(time.Minute), 2*time.Minute, 10, ingest.AllActions); len(early) != 0 {
		t.Fatalf("claimed a live lease: %#v", early)
	}
	second, err := repository.ClaimIngestActions(ctx, "b", now.Add(3*time.Minute), 2*time.Minute, 10, ingest.AllActions)
	if err != nil || len(second) != 1 || second[0].ID != id || second[0].Attempts != 2 || second[0].Owner != "b" {
		t.Fatalf("reclaim = %#v, %v", second, err)
	}
	if err := repository.FinishIngestAction(ctx, first[0], ingest.ActionOutcome{State: "done"}); err == nil || !strings.Contains(err.Error(), "lease was lost") {
		t.Fatalf("stale owner finish = %v, want lease lost", err)
	}
	if err := repository.FinishIngestAction(ctx, second[0], ingest.ActionOutcome{State: "done"}); err != nil {
		t.Fatal(err)
	}
}

func TestLiveActionsExpiredLeaseOnTheFinalAttemptFailsInsteadOfRunningAgain(t *testing.T) {
	repository, _, id := enqueueJunkAction(t)
	ctx := context.Background()
	at := time.Now().UTC()
	for attempt := 1; attempt <= maxIngestActionAttempts; attempt++ {
		claims, err := repository.ClaimIngestActions(ctx, "worker", at, 2*time.Minute, 10, ingest.AllActions)
		if err != nil || len(claims) != 1 || claims[0].Attempts != attempt {
			t.Fatalf("attempt %d claim = %#v, %v", attempt, claims, err)
		}
		at = at.Add(3 * time.Minute) // the worker hung: its lease expires
	}
	if again, err := repository.ClaimIngestActions(ctx, "worker", at, 2*time.Minute, 10, ingest.AllActions); err != nil || len(again) != 0 {
		t.Fatalf("a seventh run was claimed: %#v, %v", again, err)
	}
	var state, lastError string
	if err := repository.pool.QueryRow(ctx, "SELECT state,COALESCE(last_error,'') FROM node_ingest_actions WHERE account_id=$1 AND id=$2", liveAccount.String(), id).Scan(&state, &lastError); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || lastError != "lease_expired_attempts_exhausted" {
		t.Fatalf("state=%q last_error=%q", state, lastError)
	}
}

func TestLiveActionsPendingRetryHonoursNextAttemptAt(t *testing.T) {
	repository, _, _ := enqueueJunkAction(t)
	ctx := context.Background()
	now := time.Now().UTC()
	first, err := repository.ClaimIngestActions(ctx, "a", now, 2*time.Minute, 10, ingest.AllActions)
	if err != nil || len(first) != 1 {
		t.Fatalf("claim = %#v, %v", first, err)
	}
	retryAt := now.Add(time.Hour)
	if err := repository.FinishIngestAction(ctx, first[0], ingest.ActionOutcome{State: "pending", NextAttempt: retryAt, Reason: "connection reset"}); err != nil {
		t.Fatal(err)
	}
	if early, _ := repository.ClaimIngestActions(ctx, "a", now.Add(30*time.Minute), 2*time.Minute, 10, ingest.AllActions); len(early) != 0 {
		t.Fatalf("retried before next_attempt_at: %#v", early)
	}
	due, err := repository.ClaimIngestActions(ctx, "a", retryAt.Add(time.Second), 2*time.Minute, 10, ingest.AllActions)
	if err != nil || len(due) != 1 || due[0].Attempts != 2 {
		t.Fatalf("due retry = %#v, %v", due, err)
	}
}

func TestLiveActionsResolveAnUnknownMailboxAsNotFound(t *testing.T) {
	repository, logical := liveRepository(t)
	if _, err := repository.ResolveNodeActionMessage(context.Background(), liveAccount, logical, "m1"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("unknown mailbox = %v, want not found so the action ends without retries", err)
	}
}

type stubActionResolver struct{}

func (stubActionResolver) ResolveNodeActionMessage(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (provider.ProviderMessageRef, error) {
	return provider.ProviderMessageRef{RawID: "1"}, nil
}
func (stubActionResolver) ResolveNodeActionMailboxPath(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (provider.MailboxRef, error) {
	return provider.MailboxRef{}, nil
}
func (stubActionResolver) ResolveNodeActionSpecialUse(context.Context, identity.AccountID, identity.LogicalMailboxID, provider.SpecialUse) (provider.MailboxRef, error) {
	return provider.MailboxRef{}, nil
}

type appliedSession struct {
	provider.ProviderSession
	applied int
}

func (s *appliedSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	s.applied++
	return provider.OperationOutcome{State: provider.OutcomeApplied}, nil
}

// laneWorker is an action worker on the live store whose lane is down until up is set, on a
// clock the test moves.
func laneWorker(repository *Repository, clock *time.Time, up *bool, session *appliedSession) *ingest.ActionWorker {
	return &ingest.ActionWorker{Store: repository, Resolver: stubActionResolver{}, Owner: "worker", Now: func() time.Time { return *clock },
		Lane: func(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
			if !*up {
				return fmt.Errorf("%w: %w", ingest.ErrMailboxUnavailable, errors.New("sync runtime is not ready"))
			}
			return fn(session)
		}}
}

func ingestActionRow(t *testing.T, repository *Repository, id string) (state string, attempts int, deferred bool, next time.Time) {
	t.Helper()
	if err := repository.pool.QueryRow(context.Background(), "SELECT state,attempts,deferred_since IS NOT NULL,next_attempt_at FROM node_ingest_actions WHERE account_id=$1 AND id=$2",
		liveAccount.String(), id).Scan(&state, &attempts, &deferred, &next); err != nil {
		t.Fatal(err)
	}
	return state, attempts, deferred, next
}

// A lane down far longer than the six attempts' ~15 min (the runtime not ready, a provider
// outage) uses none of them: the action waits, then runs once when the lane is back.
func TestLiveAnActionWaitsOutALaneThatIsDownAndRunsOnceItIsBack(t *testing.T) {
	repository, _, id := enqueueJunkAction(t)
	ctx := context.Background()
	// A minute ahead of the database's clock, which stamped next_attempt_at (no skew under load).
	clock, up, session := time.Now().UTC().Add(time.Minute), false, &appliedSession{}
	worker := laneWorker(repository, &clock, &up, session)
	start := clock
	for passes := 0; clock.Sub(start) < 3*time.Hour; passes++ {
		if err := worker.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		state, attempts, deferred, next := ingestActionRow(t, repository, id)
		if state != "pending" || attempts != 0 || !deferred || !next.After(clock) {
			t.Fatalf("after %v down (%d passes): state=%s attempts=%d deferred=%t next=%v", clock.Sub(start), passes, state, attempts, deferred, next)
		}
		clock = next
	}
	up = true
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if state, attempts, _, _ := ingestActionRow(t, repository, id); state != "done" || attempts != 1 || session.applied != 1 {
		t.Fatalf("lane back: state=%s attempts=%d applied=%d; want done on its first attempt, applied once", state, attempts, session.applied)
	}
}

// A day of deferrals fails the action; a real provider try in between starts the day again.
func TestLiveADeferredActionFailsADayAfterItFirstWaitedUnlessTheProviderWasTried(t *testing.T) {
	repository, _, id := enqueueJunkAction(t)
	ctx := context.Background()
	clock, up := time.Now().UTC().Add(time.Minute), false
	worker := laneWorker(repository, &clock, &up, &appliedSession{})
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// A real try (a transport error) clears the deferral.
	claims, err := repository.ClaimIngestActions(ctx, "worker", clock.Add(time.Hour), 2*time.Minute, 10, ingest.AllActions)
	if err != nil || len(claims) != 1 || claims[0].DeferredSince.IsZero() {
		t.Fatalf("claim = %#v, %v; want the first deferral carried", claims, err)
	}
	if err := repository.FinishIngestAction(ctx, claims[0], ingest.ActionOutcome{State: "pending", NextAttempt: clock.Add(20 * time.Hour), Reason: "connection reset"}); err != nil {
		t.Fatal(err)
	}
	if _, attempts, deferred, _ := ingestActionRow(t, repository, id); deferred || attempts != 1 {
		t.Fatalf("after a real try: attempts=%d deferred=%t", attempts, deferred)
	}
	clock = clock.Add(20 * time.Hour)
	if err := worker.RunOnce(ctx); err != nil { // deferred again, from now
		t.Fatal(err)
	}
	clock = clock.Add(23 * time.Hour)
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if state, attempts, _, _ := ingestActionRow(t, repository, id); state != "pending" || attempts != 1 {
		t.Fatalf("23 h after the try: state=%s attempts=%d; want still waiting", state, attempts)
	}
	clock = clock.Add(2 * time.Hour)
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var state, lastError string
	if err := repository.pool.QueryRow(ctx, "SELECT state,COALESCE(last_error,'') FROM node_ingest_actions WHERE account_id=$1 AND id=$2", liveAccount.String(), id).Scan(&state, &lastError); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || lastError != "mailbox_unavailable" {
		t.Fatalf("a day and more of deferrals: state=%s last_error=%q", state, lastError)
	}
}
