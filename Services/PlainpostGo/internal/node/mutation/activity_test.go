package mutation

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/activity"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	wire "github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// activityJournal is recordingJournal with an activity log that, like node_activity,
// keeps one entry per (operation, action, target).
type activityJournal struct {
	*recordingJournal
	mu      sync.Mutex
	appends int
	log     map[string]activity.Record
}

func (journal *activityJournal) AppendActivity(_ context.Context, _ identity.AccountID, records []activity.Record) error {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	journal.appends++
	for _, record := range records {
		if err := record.Validate(); err != nil {
			return err
		}
		journal.log[record.OperationID+"|"+record.Action+"|"+record.Target.Kind+"|"+record.Target.ID] = record
	}
	return nil
}

// activityVerifier is recordingVerifier whose parents carry an actor and that plans one
// entry per message.
type activityVerifier struct {
	*recordingVerifier
	actor wire.Actor
}

func (verifier *activityVerifier) Preflight(ctx context.Context, principal sessionauth.Principal, canonical []byte) (VerifiedParent, error) {
	parent, err := verifier.recordingVerifier.Preflight(ctx, principal, canonical)
	parent.Actor = verifier.actor
	return parent, err
}

func (verifier *activityVerifier) PlanActivity([]byte) ([]ActivityItem, error) {
	return []ActivityItem{{Action: "mail.mark_read", Target: wire.Target{Kind: "message", ID: "m1"}}}, nil
}

// Every ended parent lands in the activity log with the verified actor and its
// result; an exact replay appends again and the log keeps one entry.
func TestMutationRecordsActivityOncePerObject(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000031")
	logical := mutationMailbox(t, 31)
	events := []string{}
	journal := &activityJournal{recordingJournal: &recordingJournal{events: &events}, log: map[string]activity.Record{}}
	principal := mutationTestPrincipal(t, account)
	actor, err := wire.DeviceActor(principal.ClientID, [16]byte{9}, wire.OperationActor{Origin: wire.OriginAgent, RunID: "run-7", Surface: "agent_chat"})
	if err != nil {
		t.Fatal(err)
	}
	verifier := &activityVerifier{recordingVerifier: &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: mutationSetSeenOperation(logical, "activity-op")}}, actor: actor}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	now := time.Date(2026, 11, 20, 12, 0, 0, 500, time.UTC)
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "activity-owner", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := service.Apply(context.Background(), principal, []byte("canonical-activity")); err != nil {
			t.Fatalf("Apply() = %v", err)
		}
	}
	if journal.appends != 2 || len(journal.log) != 1 {
		t.Fatalf("appends %d, entries %d", journal.appends, len(journal.log))
	}
	for _, record := range journal.log {
		if record.Actor != actor || record.Result != wire.ResultApplied || record.OperationID == "" || !record.At.Equal(now.Truncate(time.Second)) {
			t.Fatalf("entry %+v", record)
		}
	}
	if session.calls() != 1 {
		t.Fatalf("provider calls %d", session.calls())
	}
}
