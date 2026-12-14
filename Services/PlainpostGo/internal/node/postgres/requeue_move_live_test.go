package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A move or a delete whose answer was lost waits in reconciling, and used to end conflicted once its window passed:
// nothing could take it back (NS-2). When the Node has read that it did not happen, RequeueUnapplied puts it back
// to pending with its ambiguity boundary cleared, and the next claim runs it again. Only a reconciling move or
// delete: a label change, another digest, or a row that is not reconciling changes nothing.
func TestLiveAnUnappliedMoveGoesBackToPending(t *testing.T) {
	isolateProcessOperationLeaseOwners(t)
	repository, _ := liveRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond).Add(time.Second)
	mailbox := func(name string) identity.LogicalMailboxID {
		logical := logicalMailboxID(t, []byte(name))
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		return logical
	}
	record := func(logical identity.LogicalMailboxID, id string, kind provider.OperationKind) mail.OperationJournal {
		t.Helper()
		canonical := []byte(id)
		entry := mail.OperationJournal{
			ID: id, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: kind, Canonical: canonical,
			RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "91"},
		}
		if kind == provider.OperationMove {
			// A journal move names its destination's durable generation.
			if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Archive", 1); err != nil {
				t.Fatal(err)
			}
			entry.MoveDestination = mail.ProviderMailbox{ID: "Archive", Epoch: 1}
		}
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
		return entry
	}
	// A process that died inside the provider call: claimed, started, never answered.
	lostAnswer := func(entry mail.OperationJournal) mail.OperationJournal {
		t.Helper()
		owner := uniqueLiveLeaseOwner(t, "dead-process-"+entry.ID)
		if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET state='executing',attempt=attempt+1,lease_owner=$4,lease_expires_at=$5 WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='pending'", liveAccount.String(), entry.ID, entry.Digest[:], owner, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET provider_started_at=$4 WHERE account_id=$1 AND id=$2 AND digest=$3 AND state='executing'", liveAccount.String(), entry.ID, entry.Digest[:], now); err != nil {
			t.Fatal(err)
		}
		reconciling, err := repository.RecoverDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, now.Add(time.Second))
		if err != nil || reconciling.State != mail.OperationReconciling || reconciling.ProviderStartedAt == nil {
			t.Fatalf("setup: %s = %#v, %v; want reconciling", entry.ID, reconciling, err)
		}
		return reconciling
	}

	moveMailbox := mailbox("01234567890123456789requeue-move")
	move := lostAnswer(record(moveMailbox, "requeue-move", provider.OperationMove))
	var other [32]byte
	if _, err := repository.RequeueUnapplied(ctx, liveAccount, move.ID, other, now.Add(2*time.Second)); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("RequeueUnapplied(another digest) = %v; want ErrConflict", err)
	}
	requeued, err := repository.RequeueUnapplied(ctx, liveAccount, move.ID, move.Digest, now.Add(2*time.Second))
	if err != nil || requeued.State != mail.OperationPending || requeued.ProviderStartedAt != nil || requeued.LeaseOwner != "" || requeued.LeaseExpiresAt != nil {
		t.Fatalf("RequeueUnapplied() = %#v, %v; want pending with no start and no lease", requeued, err)
	}
	if _, err := repository.RequeueUnapplied(ctx, liveAccount, move.ID, move.Digest, now.Add(3*time.Second)); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("RequeueUnapplied(pending) = %v; want ErrConflict", err)
	}
	// It is its mailbox's head again, and a claim takes it.
	claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, moveMailbox, uniqueLiveLeaseOwner(t, "requeue-claimer"), now.Add(4*time.Second), now.Add(4*time.Second).Add(mail.OperationClaimLease))
	if err != nil || !acquired || claimed.ID != move.ID || claimed.State != mail.OperationExecuting {
		t.Fatalf("ClaimMailboxOperation(after the requeue) = %#v acquired=%t err=%v", claimed, acquired, err)
	}

	deleteMailbox := mailbox("01234567890123456789requeue-dele")
	deleted := lostAnswer(record(deleteMailbox, "requeue-delete", provider.OperationDelete))
	requeued, err = repository.RequeueUnapplied(ctx, liveAccount, deleted.ID, deleted.Digest, now.Add(2*time.Second))
	if err != nil || requeued.State != mail.OperationPending || requeued.ProviderStartedAt != nil || requeued.LeaseOwner != "" || requeued.LeaseExpiresAt != nil {
		t.Fatalf("RequeueUnapplied(a delete) = %#v, %v; want pending with no start and no lease", requeued, err)
	}
	claimed, acquired, err = repository.ClaimMailboxOperation(ctx, liveAccount, deleteMailbox, uniqueLiveLeaseOwner(t, "requeue-delete-claimer"), now.Add(4*time.Second), now.Add(4*time.Second).Add(mail.OperationClaimLease))
	if err != nil || !acquired || claimed.ID != deleted.ID || claimed.State != mail.OperationExecuting {
		t.Fatalf("ClaimMailboxOperation(after the delete's requeue) = %#v acquired=%t err=%v", claimed, acquired, err)
	}

	labels := lostAnswer(record(mailbox("01234567890123456789requeue-labe"), "requeue-labels", provider.OperationSetLabels))
	if _, err := repository.RequeueUnapplied(ctx, liveAccount, labels.ID, labels.Digest, now.Add(2*time.Second)); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("RequeueUnapplied(a label change) = %v; want ErrConflict", err)
	}
	if still, err := repository.ReadDurableOperation(ctx, liveAccount, labels.ID); err != nil || still.State != mail.OperationReconciling {
		t.Fatalf("the label change after the refusal = %#v, %v; want reconciling", still, err)
	}
}
