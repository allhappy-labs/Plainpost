package mutation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
)

// lostMoveObserver answers what an observer read from the projection for each move: applied, not applied, or
// nothing.
type lostMoveObserver struct {
	applied, notApplied map[string]bool
}

func (observer lostMoveObserver) ObserveOperation(_ context.Context, entry mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	switch {
	case observer.applied[entry.ID]:
		return liveAppliedOutcome, true, nil
	case observer.notApplied[entry.ID]:
		return provider.OperationOutcome{}, false, ErrNotApplied
	}
	return provider.OperationOutcome{}, false, nil
}

func (lostMoveObserver) ObserveDraft(context.Context, mail.Draft) (mail.Draft, bool, error) {
	return mail.Draft{}, false, nil
}

// A move whose answer is lost may have reached the mail server, so it waits in reconciling. It used to stay there
// until its window passed and then end conflicted, whatever had happened (NS-2). Recovery now settles it from what
// the observer read: a move that did not happen goes back to pending and its replay runs it again; a move that
// happened ends applied, and its replay answers that without a second provider command.
func TestLiveALostMoveAnswerIsSettledByRecovery(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, account, logical, "Archive", 1); err != nil {
		t.Fatal(err)
	}
	principal := mutationTestPrincipal(t, account)
	move := func(id string) provider.Operation {
		return provider.Operation{ID: id, Kind: provider.OperationMove, Move: &provider.MoveOperation{
			Ref:         provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}, RawID: "42"},
			Destination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 18},
		}}
	}
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"lost-move-retried": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: move("lost-move-retried")},
		"lost-move-applied": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: move("lost-move-applied")},
	}}
	lost := provider.NewError(provider.TagUnavailable, provider.RetryReconcileFirst, 0, errors.New("connection reset by peer"))
	events := []string{}
	session := &recordingSession{events: &events, sequence: []recordedProviderResult{{err: lost}, {outcome: liveAppliedOutcome}, {err: lost}}}
	clock := time.Now().UTC()
	now := func() time.Time { return clock }
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "lost-move-owner", now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	recoverWith := func(observer lostMoveObserver) {
		t.Helper()
		supervisor, err := newSupervisor(repository, account, observer, now)
		if err != nil {
			t.Fatal(err)
		}
		// A head put back to pending holds its mailbox's queue, which Recover reports as blocked.
		if err := supervisor.Recover(ctx); err != nil && !errors.Is(err, ErrRecoveryBlocked) {
			t.Fatalf("Recover() = %v", err)
		}
	}

	// The move that did not happen.
	if got, err := service.Apply(ctx, principal, []byte("lost-move-retried")); err == nil {
		t.Fatalf("Apply() with a lost answer = %#v; want an error", got)
	}
	retried := deterministicChildOperationID(account, "lost-move-retried", 0)
	if stored, _ := liveReceiptOutcome(t, repository, account, retried); stored.State != mail.OperationReconciling || stored.ProviderStartedAt == nil {
		t.Fatalf("after the lost answer = %s started=%v; want reconciling", stored.State, stored.ProviderStartedAt)
	}
	recoverWith(lostMoveObserver{}) // nothing read yet: it stays a barrier
	if stored, _ := liveReceiptOutcome(t, repository, account, retried); stored.State != mail.OperationReconciling {
		t.Fatalf("unobserved inside its window = %s; want reconciling", stored.State)
	}
	recoverWith(lostMoveObserver{notApplied: map[string]bool{retried: true}})
	if stored, _ := liveReceiptOutcome(t, repository, account, retried); stored.State != mail.OperationPending || stored.ProviderStartedAt != nil || stored.LeaseOwner != "" {
		t.Fatalf("a move that did not happen = %s started=%v; want pending with no start", stored.State, stored.ProviderStartedAt)
	}
	if got, err := service.Apply(ctx, principal, []byte("lost-move-retried")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("the replay of a move put back = %#v, %v; want applied", got, err)
	}
	if calls := session.calls(); calls != 2 {
		t.Fatalf("provider calls = %d; want the lost one and the retry", calls)
	}

	// The move that happened.
	if got, err := service.Apply(ctx, principal, []byte("lost-move-applied")); err == nil {
		t.Fatalf("Apply() with a lost answer = %#v; want an error", got)
	}
	applied := deterministicChildOperationID(account, "lost-move-applied", 0)
	recoverWith(lostMoveObserver{applied: map[string]bool{applied: true}})
	if stored, outcome := liveReceiptOutcome(t, repository, account, applied); stored.State != mail.OperationApplied || outcome != liveAppliedOutcome {
		t.Fatalf("a move that happened = %s %#v; want applied", stored.State, outcome)
	}
	if got, err := service.Apply(ctx, principal, []byte("lost-move-applied")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("the replay of a move that happened = %#v, %v; want applied", got, err)
	}
	if calls := session.calls(); calls != 3 {
		t.Fatalf("provider calls = %d; want no command for the move that had happened", calls)
	}
}

// A delete whose answer is lost is settled the same way (NS-2, issue #63): one that did not happen goes back to
// pending and its replay runs it again; one that happened ends applied, and its replay sends no second command.
func TestLiveALostDeleteAnswerIsSettledByRecovery(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	remove := func(id, raw string) provider.Operation {
		return provider.Operation{ID: id, Kind: provider.OperationDelete, Delete: &provider.DeleteOperation{
			Ref: provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}, RawID: raw},
		}}
	}
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"lost-delete-retried": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: remove("lost-delete-retried", "51")},
		"lost-delete-applied": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: remove("lost-delete-applied", "52")},
	}}
	lost := provider.NewError(provider.TagUnavailable, provider.RetryReconcileFirst, 0, errors.New("connection reset by peer"))
	events := []string{}
	session := &recordingSession{events: &events, sequence: []recordedProviderResult{{err: lost}, {outcome: liveAppliedOutcome}, {err: lost}}}
	clock := time.Now().UTC()
	now := func() time.Time { return clock }
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "lost-delete-owner", now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	recoverWith := func(observer lostMoveObserver) {
		t.Helper()
		supervisor, err := newSupervisor(repository, account, observer, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := supervisor.Recover(ctx); err != nil && !errors.Is(err, ErrRecoveryBlocked) {
			t.Fatalf("Recover() = %v", err)
		}
	}

	// The delete that did not happen.
	if got, err := service.Apply(ctx, principal, []byte("lost-delete-retried")); err == nil {
		t.Fatalf("Apply() with a lost answer = %#v; want an error", got)
	}
	retried := deterministicChildOperationID(account, "lost-delete-retried", 0)
	if stored, _ := liveReceiptOutcome(t, repository, account, retried); stored.State != mail.OperationReconciling || stored.ProviderStartedAt == nil {
		t.Fatalf("after the lost answer = %s started=%v; want reconciling", stored.State, stored.ProviderStartedAt)
	}
	recoverWith(lostMoveObserver{notApplied: map[string]bool{retried: true}})
	if stored, _ := liveReceiptOutcome(t, repository, account, retried); stored.State != mail.OperationPending || stored.ProviderStartedAt != nil || stored.LeaseOwner != "" {
		t.Fatalf("a delete that did not happen = %s started=%v; want pending with no start", stored.State, stored.ProviderStartedAt)
	}
	if got, err := service.Apply(ctx, principal, []byte("lost-delete-retried")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("the replay of a delete put back = %#v, %v; want applied", got, err)
	}
	if calls := session.calls(); calls != 2 {
		t.Fatalf("provider calls = %d; want the lost one and the retry", calls)
	}

	// The delete that happened.
	if got, err := service.Apply(ctx, principal, []byte("lost-delete-applied")); err == nil {
		t.Fatalf("Apply() with a lost answer = %#v; want an error", got)
	}
	applied := deterministicChildOperationID(account, "lost-delete-applied", 0)
	recoverWith(lostMoveObserver{applied: map[string]bool{applied: true}})
	if stored, outcome := liveReceiptOutcome(t, repository, account, applied); stored.State != mail.OperationApplied || outcome != liveAppliedOutcome {
		t.Fatalf("a delete that happened = %s %#v; want applied", stored.State, outcome)
	}
	if got, err := service.Apply(ctx, principal, []byte("lost-delete-applied")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("the replay of a delete that happened = %#v, %v; want applied", got, err)
	}
	if calls := session.calls(); calls != 3 {
		t.Fatalf("provider calls = %d; want no command for the delete that had happened", calls)
	}
}
