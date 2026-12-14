package mutation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
)

// A recorded mutation of a device revoked since is never run by the Node: its signature
// was checked under a trust head that no longer lists the device. The unfinished receipt
// ends conflicted with nothing sent to the provider, and its parent ends with it.
func TestRunRecordedRefusesARevokedSignersMutation(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000071")
	logical := mutationMailbox(t, 71)
	operation := mutationSetSeenOperation(logical, "revoked-recorded")
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, sequence: []recordedProviderResult{
		{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, time.Millisecond, nil)},
		{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}},
	}}
	verifier := &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: operation}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "revoked-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	principal := mutationTestPrincipal(t, account)
	canonical := []byte("revoked-recorded-canonical")
	if _, err := service.Apply(context.Background(), principal, canonical); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("Apply() = %v, want the RetrySafe unavailability", err)
	}
	if stored, err := journal.Read(context.Background(), account, deterministicChildOperationID(account, operation.ID, 0)); err != nil {
		t.Fatal(err)
	} else if wait := time.Until(stored.AvailableAt); wait > 0 {
		time.Sleep(wait + 10*time.Millisecond) // the backoff passes
	}
	verifier.revokedSigner = true
	got, err := service.RunRecorded(context.Background(), principal, canonical)
	if err != nil || got != revokedSignerOutcome {
		t.Fatalf("RunRecorded(revoked signer) = %#v, %v; want refused", got, err)
	}
	if session.calls() != 1 {
		t.Fatalf("provider calls = %d; the revoked signer's mutation reached the provider", session.calls())
	}
	child, err := journal.Read(context.Background(), account, deterministicChildOperationID(account, operation.ID, 0))
	if err != nil || !child.State.Terminal() {
		t.Fatalf("receipt = %v, %v; want terminal", child.State, err)
	}
	if recorded, err := service.Recorded(context.Background(), principal, canonical); err != nil || !recorded {
		t.Fatalf("Recorded() = %v, %v", recorded, err)
	}
}
