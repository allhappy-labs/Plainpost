package mutation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// A draft whose provider APPEND or DELETE is reconciling has the same
// reconciliation window as a reconciling operation. Without provider evidence
// it stays a barrier inside the window and resolves conservatively after it:
// an uncertain APPEND returns the exact local composition, an uncertain
// replacement cleanup keeps the new ref, and an uncertain delete keeps the
// tombstone. No provider command is issued.
func TestMutationSupervisorExpiresUnobservedReconcilingDraftsAfterTheWindow(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000301")
	updated := time.Date(2026, 10, 18, 4, 0, 0, 0, time.UTC)
	drafts := mail.ProviderMailbox{ID: "Drafts", Epoch: 1}
	deletedAt := updated.Add(-time.Minute)
	for _, test := range []struct {
		name  string
		edit  func(*mail.Draft)
		want  mail.DraftSyncState
		check func(*testing.T, mail.Draft)
	}{
		{name: "append", edit: func(draft *mail.Draft) {}, want: mail.DraftLocal, check: func(t *testing.T, draft mail.Draft) {
			if draft.ProviderRef != nil || draft.PreviousProviderRef != nil {
				t.Fatalf("expired append = %#v; want no provider refs", draft)
			}
		}},
		{name: "replacement append", edit: func(draft *mail.Draft) {
			draft.PreviousProviderRef = &mail.DraftProviderReference{Mailbox: drafts, RawID: "7"}
		}, want: mail.DraftLocal},
		{name: "replacement cleanup", edit: func(draft *mail.Draft) {
			draft.ProviderRef = &mail.DraftProviderReference{Mailbox: drafts, RawID: "8"}
			draft.PreviousProviderRef = &mail.DraftProviderReference{Mailbox: drafts, RawID: "7"}
		}, want: mail.DraftAppended, check: func(t *testing.T, draft mail.Draft) {
			if draft.ProviderRef == nil || draft.ProviderRef.RawID != "8" || draft.PreviousProviderRef != nil {
				t.Fatalf("expired replacement cleanup = %#v; want the new ref only", draft)
			}
		}},
		{name: "delete", edit: func(draft *mail.Draft) {
			draft.ProviderRef = &mail.DraftProviderReference{Mailbox: drafts, RawID: "9"}
			draft.DeletedAt = &deletedAt
		}, want: mail.DraftDeleted},
	} {
		t.Run(test.name, func(t *testing.T) {
			logical := mutationMailbox(t, 201)
			draft := mutationDraft(t, logical, "expiring-"+string(rune('a'+len(test.name))), 3)
			draft.SyncState = mail.DraftReconciling
			draft.UpdatedAt = updated
			test.edit(&draft)
			if err := draft.Validate(draft.Revision - 1); err != nil {
				t.Fatalf("fixture draft is invalid: %v", err)
			}
			store := &recoveryMemoryStore{drafts: []mail.Draft{draft}}
			now := updated.Add(mail.NonSubmitReconciliationWindow - time.Second)
			observer := &recoveryObserver{}
			supervisor, err := newSupervisor(store, account, observer, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			if err := supervisor.Recover(context.Background()); !errors.Is(err, ErrRecoveryBlocked) {
				t.Fatalf("Recover() inside the window = %v; want the draft barrier", err)
			}
			if store.drafts[0].SyncState != mail.DraftReconciling {
				t.Fatalf("draft inside the window = %s; want reconciling", store.drafts[0].SyncState)
			}
			now = updated.Add(mail.NonSubmitReconciliationWindow)
			if err := supervisor.Recover(context.Background()); err != nil {
				t.Fatalf("Recover() after the window = %v; want the draft resolved", err)
			}
			got := store.drafts[0]
			if got.SyncState != test.want || got.Revision != draft.Revision+1 || !got.UpdatedAt.Equal(now) {
				t.Fatalf("expired draft = %s rev %d at %v; want %s rev %d at %v", got.SyncState, got.Revision, got.UpdatedAt, test.want, draft.Revision+1, now)
			}
			if test.check != nil {
				test.check(t, got)
			}
		})
	}
}

// An observer that cannot read the provider leaves a reconciling draft
// unobserved; it follows the same window instead of blocking forever.
func TestMutationSupervisorExpiresReconcilingDraftWhenTheObserverIsUnavailable(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000302")
	logical := mutationMailbox(t, 202)
	updated := time.Date(2026, 10, 18, 4, 0, 0, 0, time.UTC)
	draft := mutationDraft(t, logical, "expiring-unavailable", 2)
	draft.SyncState = mail.DraftReconciling
	draft.UpdatedAt = updated
	store := &recoveryMemoryStore{drafts: []mail.Draft{draft}}
	now := updated.Add(mail.NonSubmitReconciliationWindow)
	supervisor, err := newSupervisor(store, account, erroringRecoveryObserver{err: ErrObservationUnavailable}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(context.Background()); err != nil {
		t.Fatalf("Recover() = %v; want the draft expired", err)
	}
	if got := store.drafts[0].SyncState; got != mail.DraftLocal {
		t.Fatalf("draft = %s; want local", got)
	}
}

// One head the supervisor cannot process (a conflict or invalid state) is
// held for its own mailbox only: the other mailboxes' heads are still
// resolved in the same pass, and the pass reports a blocked barrier carrying
// the cause instead of a bare error that would stop the runtime.
func TestMutationSupervisorQuarantinesAFailingHeadAndRecoversTheOthers(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000303")
	broken := mutationMailbox(t, 203)
	healthy := mutationMailbox(t, 204)
	now := time.Date(2026, 10, 18, 4, 0, 0, 0, time.UTC)
	started := now.Add(-time.Minute)
	store := &recoveryMemoryStore{entries: map[string]mail.OperationJournal{
		"broken":  {ID: "broken", LogicalMailbox: broken, Kind: provider.OperationSetFlags, State: mail.OperationReconciling, ProviderStartedAt: &started},
		"healthy": {ID: "healthy", LogicalMailbox: healthy, Kind: provider.OperationSetFlags, State: mail.OperationReconciling, ProviderStartedAt: &started},
	}}
	observer := &selectiveConflictObserver{conflict: "broken", inner: &recoveryObserver{outcomes: map[string]provider.OperationOutcome{
		"healthy": {State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable},
	}}}
	supervisor, err := newSupervisor(store, account, observer, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	err = supervisor.Recover(context.Background())
	if !errors.Is(err, ErrRecoveryBlocked) || !errors.Is(err, ErrConflict) {
		t.Fatalf("Recover() = %v; want a blocked barrier carrying the conflict", err)
	}
	if got := store.entries["healthy"]; got.State != mail.OperationApplied || !got.Reconciled {
		t.Fatalf("healthy mailbox head = %#v; want resolved in the same pass", got)
	}
	if got := store.entries["broken"]; got.State != mail.OperationReconciling {
		t.Fatalf("broken mailbox head = %#v; want held", got)
	}
}

type selectiveConflictObserver struct {
	conflict string
	inner    *recoveryObserver
}

func (observer *selectiveConflictObserver) ObserveOperation(ctx context.Context, entry mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	if entry.ID == observer.conflict {
		return provider.OperationOutcome{}, false, ErrConflict
	}
	return observer.inner.ObserveOperation(ctx, entry)
}

func (observer *selectiveConflictObserver) ObserveDraft(ctx context.Context, draft mail.Draft) (mail.Draft, bool, error) {
	return observer.inner.ObserveDraft(ctx, draft)
}
