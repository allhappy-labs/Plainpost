package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The listener runs only after a projection publication committed: a reader
// it starts already sees the new head, and a failed commit never calls it.
func TestLiveProjectionCommitListenerRunsAfterEachCommittedPublication(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	var notified []identity.AccountID
	var heads []uint64
	repository.OnProjectionCommitted(func(_ tenant.ID, account identity.AccountID) {
		notified = append(notified, account)
		head, err := repository.ClientStatusProjectionHead(ctx, account)
		if err != nil {
			t.Errorf("head read in the listener = %v", err)
		}
		heads = append(heads, head)
	})
	baseline := testDelta(logical, 1, "baseline", "thread-a", "raw-a", "body", 0)
	baseline.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, baseline); err != nil {
		t.Fatal(err)
	}
	arrival := testDelta(logical, 1, "arrival", "thread-b", "raw-b", "body", 1)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, arrival); err != nil {
		t.Fatal(err)
	}
	if len(notified) != 2 || notified[0] != liveAccount || notified[1] != liveAccount || heads[0] != 1 || heads[1] != 2 {
		t.Fatalf("listener calls = %v heads %v; want the account after each commit, seeing heads 1 and 2", notified, heads)
	}

	checkpoint, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResetMailboxCheckpoint(ctx, liveAccount, checkpoint, 23); err != nil {
		t.Fatal(err)
	}
	if len(notified) != 3 || heads[2] != 3 {
		t.Fatalf("listener after the epoch reset = %v heads %v; want a third call seeing head 3", notified, heads)
	}

	repository.beforeCommit = func() error { return errors.New("synthetic commit failure") }
	stale := testDelta(logical, 1, "never", "thread-c", "raw-c", "body", 2)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, stale); err == nil {
		t.Fatal("CommitProjectionDelta succeeded through a failed commit")
	}
	repository.beforeCommit = nil
	if len(notified) != 3 {
		t.Fatalf("listener ran for a rolled-back publication: %v", notified)
	}
}
