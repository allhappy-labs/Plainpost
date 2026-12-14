package ingest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fakeActionStore struct {
	claims   []ClaimedAction
	outcomes map[string]ActionOutcome
}

func (s *fakeActionStore) ClaimIngestActions(context.Context, string, time.Time, time.Duration, int, ActionClass) ([]ClaimedAction, error) {
	out := s.claims
	s.claims = nil
	return out, nil
}
func (s *fakeActionStore) FinishIngestAction(_ context.Context, claim ClaimedAction, outcome ActionOutcome) error {
	s.outcomes[claim.ID] = outcome
	return nil
}

// outcomesAccount is the account junkMove's claims belong to.
func (*fakeActionStore) outcomesAccount(t *testing.T) identity.AccountID {
	t.Helper()
	return junkMove("", 0).Account
}

type fakeResolver struct{ messageErr error }

func (r fakeResolver) ResolveNodeActionMessage(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (provider.ProviderMessageRef, error) {
	return provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}, RawID: "1"}, r.messageErr
}
func (fakeResolver) ResolveNodeActionMailboxPath(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (provider.MailboxRef, error) {
	return provider.MailboxRef{}, nil
}
func (fakeResolver) ResolveNodeActionSpecialUse(context.Context, identity.AccountID, identity.LogicalMailboxID, provider.SpecialUse) (provider.MailboxRef, error) {
	return provider.MailboxRef{}, nil
}

type fakeSession struct {
	provider.ProviderSession
	applied []provider.Operation
	outcome provider.OperationOutcome
	err     error
}

func (s *fakeSession) Apply(_ context.Context, op provider.Operation) (provider.OperationOutcome, error) {
	s.applied = append(s.applied, op)
	return s.outcome, s.err
}

func actionWorker(store ActionStore, resolver ActionResolver, session *fakeSession) *ActionWorker {
	return &ActionWorker{Store: store, Resolver: resolver, Owner: "test", Now: func() time.Time { return time.Unix(1_800_000_000, 0) },
		Lane: func(ctx context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
			return fn(session)
		}}
}

func junkMove(id string, attempts int) ClaimedAction {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000801")
	box, _ := identity.NewLogicalMailboxID(make32(9))
	return ClaimedAction{ID: id, Account: account, Mailbox: box, Attempts: attempts, Action: Action{Kind: ActionMove, DestinationRole: "junk", MessageID: "m1", Source: "rules", SourceRef: "rule-1"}}
}

func TestActionWorkerMovesOnTheLaneAndCompletes(t *testing.T) {
	store := &fakeActionStore{claims: []ClaimedAction{junkMove("a1", 1)}, outcomes: map[string]ActionOutcome{}}
	session := &fakeSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}}
	if err := actionWorker(store, fakeResolver{}, session).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.outcomes["a1"].State != "done" || len(session.applied) != 1 || session.applied[0].Kind != provider.OperationMove || session.applied[0].ID != "node-action-a1" {
		t.Fatalf("outcome=%v applied=%v", store.outcomes, session.applied)
	}
}

// NS-4: after a pass, the worker says which mailboxes its applied moves took messages out of, each once, so the
// runtime reconciles them now. A move the provider refused, one that failed, and a flag change name none.
func TestActionWorkerReportsTheMailboxesItsMovesLeft(t *testing.T) {
	flag := junkMove("a3", 1)
	flag.Action = Action{Kind: ActionSetSeen, Seen: true, MessageID: "m1", Source: "rules", SourceRef: "rule-1"}
	store := &fakeActionStore{claims: []ClaimedAction{junkMove("a1", 1), junkMove("a2", 1), flag}, outcomes: map[string]ActionOutcome{}}
	session := &fakeSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}}
	worker := actionWorker(store, fakeResolver{}, session)
	var told [][]provider.MailboxRef
	var accounts []identity.AccountID
	worker.AfterMoves = func(account identity.AccountID, sources []provider.MailboxRef) {
		accounts, told = append(accounts, account), append(told, sources)
	}
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || len(told[0]) != 1 || told[0][0].Provider.ID != "INBOX" || accounts[0] != store.outcomesAccount(t) {
		t.Fatalf("told %v for %v; want the Inbox once, for the claims' account", told, accounts)
	}

	for name, session := range map[string]*fakeSession{
		"refused": {outcome: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied}},
		"failed":  {err: errors.New("connection reset")},
	} {
		store := &fakeActionStore{claims: []ClaimedAction{junkMove("a1", 1)}, outcomes: map[string]ActionOutcome{}}
		worker := actionWorker(store, fakeResolver{}, session)
		worker.AfterMoves = func(identity.AccountID, []provider.MailboxRef) { t.Errorf("%s: a reconcile was asked for", name) }
		_ = worker.RunOnce(context.Background())
	}
}

func TestActionWorkerTreatsAMissingMessageAsDone(t *testing.T) {
	store := &fakeActionStore{claims: []ClaimedAction{junkMove("a1", 1)}, outcomes: map[string]ActionOutcome{}}
	if err := actionWorker(store, fakeResolver{messageErr: mail.ErrNotFound}, &fakeSession{}).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.outcomes["a1"].State != "done" {
		t.Fatalf("outcome = %v", store.outcomes["a1"])
	}
}

func TestActionWorkerRecordsAProviderRejection(t *testing.T) {
	store := &fakeActionStore{claims: []ClaimedAction{junkMove("a1", 1)}, outcomes: map[string]ActionOutcome{}}
	session := &fakeSession{outcome: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied}}
	_ = actionWorker(store, fakeResolver{}, session).RunOnce(context.Background())
	if got := store.outcomes["a1"]; got.State != "failed" || got.Reason != "permission_denied" {
		t.Fatalf("outcome = %#v", got)
	}
}

func TestActionWorkerRetriesTransportErrorsUntilTheCap(t *testing.T) {
	store := &fakeActionStore{claims: []ClaimedAction{junkMove("a1", 2), junkMove("a2", maxActionAttempts)}, outcomes: map[string]ActionOutcome{}}
	_ = actionWorker(store, fakeResolver{}, &fakeSession{err: errors.New("connection reset")}).RunOnce(context.Background())
	if store.outcomes["a1"].State != "pending" || store.outcomes["a1"].NextAttempt.IsZero() || store.outcomes["a2"].State != "failed" {
		t.Fatalf("outcomes = %#v", store.outcomes)
	}
}

func TestActionQueueRunAppliesOnTheLane(t *testing.T) {
	session := &fakeSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}}
	var laneMailbox identity.LogicalMailboxID
	queue := ActionQueue{Lane: func(ctx context.Context, _ identity.AccountID, box identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
		laneMailbox = box
		return fn(session)
	}}
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000801")
	box, _ := identity.NewLogicalMailboxID(make32(9))
	outcome, err := queue.Run(context.Background(), account, box, provider.Operation{ID: "rules-1", Kind: provider.OperationMove})
	if err != nil || outcome.State != provider.OutcomeApplied || laneMailbox != box || len(session.applied) != 1 {
		t.Fatalf("run = %#v, %v", outcome, err)
	}
	if _, err := (ActionQueue{}).Run(context.Background(), account, box, provider.Operation{}); !errors.Is(err, ErrMailboxUnavailable) {
		t.Fatalf("no lane = %v", err)
	}
}

func make32(b byte) []byte {
	out := make([]byte, 32)
	for i := range out {
		out[i] = b
	}
	return out
}

func TestEnqueueValidatesActions(t *testing.T) {
	for _, action := range []Action{
		{Kind: ActionMove, MessageID: "m", Source: "rules"},                                                // no destination
		{Kind: ActionMove, MessageID: "m", Source: "rules", DestinationRole: "junk", DestinationPath: "x"}, // both
		{Kind: ActionMove, MessageID: "m", Source: "rules", DestinationRole: "spam"},                       // unknown role
		{Kind: "send", MessageID: "m", Source: "rules"},
		{Kind: ActionSetSeen, MessageID: "m"}, // no source
	} {
		if err := action.validate(); err == nil {
			t.Fatalf("accepted %#v", action)
		}
	}
}

type archiveOnlyResolver struct {
	fakeResolver
	asked []provider.SpecialUse
}

func (r *archiveOnlyResolver) ResolveNodeActionSpecialUse(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, role provider.SpecialUse) (provider.MailboxRef, error) {
	r.asked = append(r.asked, role)
	if role != provider.SpecialUseArchive {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	return provider.MailboxRef{Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}}, nil
}

// A generic IMAP account has an Archive folder, not All Mail: an archive action goes there.
func TestActionWorkerArchivesToTheArchiveFolderWithoutAllMail(t *testing.T) {
	claim := junkMove("a1", 1)
	claim.Action.DestinationRole = "archive"
	store := &fakeActionStore{claims: []ClaimedAction{claim}, outcomes: map[string]ActionOutcome{}}
	session := &fakeSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}}
	resolver := &archiveOnlyResolver{}
	if err := actionWorker(store, resolver, session).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.outcomes["a1"].State != "done" || len(session.applied) != 1 || session.applied[0].Move.Destination.Provider.ID != "Archive" || !session.applied[0].Move.Archive || len(resolver.asked) != 2 {
		t.Fatalf("outcome=%v applied=%#v asked=%v", store.outcomes, session.applied, resolver.asked)
	}
}

// A lane that never ran the operation uses no attempt: the action waits, longer the longer it
// has waited, and fails only a day after its first deferral. Even its last attempt waits.
func TestActionWorkerDefersWhileTheLaneIsUnavailable(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	fresh := junkMove("a1", maxActionAttempts)
	waiting := junkMove("a2", 1)
	waiting.DeferredSince = now.Add(-2 * time.Hour)
	expired := junkMove("a3", 1)
	expired.DeferredSince = now.Add(-25 * time.Hour)
	store := &fakeActionStore{claims: []ClaimedAction{fresh, waiting, expired}, outcomes: map[string]ActionOutcome{}}
	worker := actionWorker(store, fakeResolver{}, &fakeSession{})
	worker.Lane = func(context.Context, identity.AccountID, identity.LogicalMailboxID, func(provider.ProviderSession) error) error {
		return ErrMailboxUnavailable
	}
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.outcomes["a1"]; got.State != "deferred" || !got.DeferredSince.Equal(now) || !got.NextAttempt.Equal(now.Add(30*time.Second)) {
		t.Fatalf("first deferral = %#v; want a 30 s wait from now", got)
	}
	if got := store.outcomes["a2"]; got.State != "deferred" || !got.DeferredSince.Equal(waiting.DeferredSince) || !got.NextAttempt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("a long wait = %#v; want the first deferral kept and a 5 min wait", got)
	}
	if got := store.outcomes["a3"]; got.State != "failed" || got.Reason != "mailbox_unavailable" {
		t.Fatalf("a day of waiting = %#v; want failed", got)
	}
}

// unobservedResolver has the roles and paths in unobserved, which exist but
// are not observed yet (first sync running); any other role is missing.
type unobservedResolver struct {
	fakeResolver
	unobserved map[string]bool
	asked      []provider.SpecialUse
}

func (r *unobservedResolver) ResolveNodeActionSpecialUse(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, role provider.SpecialUse) (provider.MailboxRef, error) {
	r.asked = append(r.asked, role)
	if r.unobserved[string(role)] {
		return provider.MailboxRef{}, fmt.Errorf("%w: %w", mail.ErrNotFound, mail.ErrMailboxNotObserved)
	}
	return provider.MailboxRef{}, mail.ErrNotFound
}

func (r *unobservedResolver) ResolveNodeActionMailboxPath(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, path string) (provider.MailboxRef, error) {
	if r.unobserved[path] {
		return provider.MailboxRef{}, fmt.Errorf("%w: %w", mail.ErrNotFound, mail.ErrMailboxNotObserved)
	}
	return provider.MailboxRef{}, mail.ErrNotFound
}

// A destination that exists but is not observed yet (the account's first
// sync is running) defers the action like an unavailable lane, using no
// attempt; it is not settled done as "not_found". Gmail's All Mail not
// observed yet is not a reason to look for an Archive folder.
func TestActionWorkerDefersWhileTheDestinationIsNotObserved(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	junk := junkMove("junk", maxActionAttempts)
	archive := junkMove("archive", 1)
	archive.Action.DestinationRole = "archive"
	path := junkMove("path", 1)
	path.Action.DestinationRole, path.Action.DestinationPath = "", "Projects"
	store := &fakeActionStore{claims: []ClaimedAction{junk, archive, path}, outcomes: map[string]ActionOutcome{}}
	session := &fakeSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}}
	resolver := &unobservedResolver{unobserved: map[string]bool{string(provider.SpecialUseJunk): true, string(provider.SpecialUseAll): true, "Projects": true}}
	if err := actionWorker(store, resolver, session).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"junk", "archive", "path"} {
		if got := store.outcomes[id]; got.State != "deferred" || !got.NextAttempt.Equal(now.Add(30*time.Second)) {
			t.Fatalf("%s = %#v; want deferred 30 s", id, got)
		}
	}
	if len(session.applied) != 0 || slices.Contains(resolver.asked, provider.SpecialUseArchive) {
		t.Fatalf("applied=%#v asked=%v; want nothing applied and no Archive lookup", session.applied, resolver.asked)
	}
}

func TestActionDeferralDelayGrowsFromThirtySecondsToFiveMinutes(t *testing.T) {
	for _, step := range []struct{ waited, want time.Duration }{
		{0, 30 * time.Second}, {time.Minute, 30 * time.Second}, {4 * time.Minute, time.Minute}, {20 * time.Minute, 5 * time.Minute}, {12 * time.Hour, 5 * time.Minute},
	} {
		if got := actionDeferralDelay(step.waited); got != step.want {
			t.Fatalf("after %v: %v, want %v", step.waited, got, step.want)
		}
	}
}
