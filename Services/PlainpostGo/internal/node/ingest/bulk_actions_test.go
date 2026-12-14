package ingest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type bulkStore struct {
	mu       sync.Mutex
	claims   []ClaimedAction
	limit    int
	class    ActionClass
	lease    time.Duration
	outcomes map[string]ActionOutcome
}

func (s *bulkStore) ClaimIngestActions(_ context.Context, _ string, _ time.Time, lease time.Duration, limit int, class ActionClass) ([]ClaimedAction, error) {
	s.limit, s.class, s.lease = limit, class, lease
	out := s.claims
	s.claims = nil
	return out, nil
}

func (s *bulkStore) FinishIngestAction(_ context.Context, claim ClaimedAction, outcome ActionOutcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outcomes[claim.ID] = outcome
	return nil
}

func (s *bulkStore) states() map[string]int {
	counts := map[string]int{}
	for _, outcome := range s.outcomes {
		counts[outcome.State]++
	}
	return counts
}

// bulkResolver resolves message "<mailbox>/<uid>" to that UID of that provider mailbox, a
// role to the mailbox of the same name and a path to itself. messageErr fails one message.
type bulkResolver struct {
	logical    identity.LogicalMailboxID
	messageErr map[string]error
	roleErr    error
}

func (r bulkResolver) mailbox(id string) provider.MailboxRef {
	return provider.MailboxRef{Logical: r.logical, Provider: mail.ProviderMailbox{ID: id, Epoch: 1}, ExpectedUIDValidity: 7}
}

func (r bulkResolver) ResolveNodeActionMessage(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, message string) (provider.ProviderMessageRef, error) {
	if err := r.messageErr[message]; err != nil {
		return provider.ProviderMessageRef{}, err
	}
	box, uid, _ := strings.Cut(message, "/")
	return provider.ProviderMessageRef{Mailbox: r.mailbox(box), RawID: uid}, nil
}

func (r bulkResolver) ResolveNodeActionMailboxPath(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, path string) (provider.MailboxRef, error) {
	return r.mailbox(path), nil
}

func (r bulkResolver) ResolveNodeActionSpecialUse(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, role provider.SpecialUse) (provider.MailboxRef, error) {
	if r.roleErr != nil {
		return provider.MailboxRef{}, r.roleErr
	}
	return r.mailbox(string(role)), nil
}

// plainBulkSession has only Apply: a provider without the batch move.
type plainBulkSession struct {
	provider.ProviderSession
	mu       sync.Mutex
	applied  []string // message raw IDs
	rejected map[string]bool
}

func (s *plainBulkSession) Apply(_ context.Context, op provider.Operation) (provider.OperationOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applied = append(s.applied, op.Move.Ref.Mailbox.Provider.ID+"/"+op.Move.Ref.RawID+">"+op.Move.Destination.Provider.ID)
	if s.rejected[op.Move.Ref.RawID] {
		return provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied}, nil
	}
	return provider.OperationOutcome{State: provider.OutcomeApplied}, nil
}

type batchBulkSession struct {
	plainBulkSession
	batches []provider.MoveManyOperation
	outcome provider.OperationOutcome
	err     error
}

func (s *batchBulkSession) MoveMany(_ context.Context, move provider.MoveManyOperation) (provider.OperationOutcome, error) {
	s.batches = append(s.batches, move)
	return s.outcome, s.err
}

func bulkClaims(t *testing.T, count int, message func(int) string, destination Action) []ClaimedAction {
	t.Helper()
	account, err := identity.ParseAccountID("10000000-0000-4000-8000-000000000801")
	if err != nil {
		t.Fatal(err)
	}
	box, err := identity.NewLogicalMailboxID(make32(9))
	if err != nil {
		t.Fatal(err)
	}
	claims := make([]ClaimedAction, 0, count)
	for index := range count {
		action := destination
		action.Kind, action.MessageID, action.Source, action.SourceRef = ActionMove, message(index), BulkMailSource, "job-1"
		claims = append(claims, ClaimedAction{ID: fmt.Sprintf("%s-%d", strings.ReplaceAll(message(index), "/", "-"), index), Account: account, Mailbox: box, Attempts: 1, Action: action})
	}
	return claims
}

func bulkWorker(store *bulkStore, resolver bulkResolver, session provider.ProviderSession, lanes *int) *BulkActionWorker {
	return &BulkActionWorker{Store: store, Resolver: resolver, Owner: "bulk", Now: func() time.Time { return time.Unix(1_800_000_000, 0) },
		Lane: func(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
			*lanes++
			return fn(session)
		}}
}

func uidsOf(move provider.MoveManyOperation) int { return len(move.Refs) }

// The bulk worker claims only bulk mail moves, up to bulkClaimLimit, and moves each
// (source, destination) group, a hundred at a time, with one provider command on its lane.
// A group of one goes the single-message way.
func TestBulkActionWorkerMovesEachGroupWithOneCommand(t *testing.T) {
	box, _ := identity.NewLogicalMailboxID(make32(9))
	resolver := bulkResolver{logical: box}
	claims := bulkClaims(t, 150, func(index int) string { return fmt.Sprintf("INBOX/%d", index+1) }, Action{DestinationRole: "archive"})
	claims = append(claims, bulkClaims(t, 2, func(index int) string { return fmt.Sprintf("Junk/%d", index+1) }, Action{DestinationRole: "archive"})...)
	claims = append(claims, bulkClaims(t, 3, func(index int) string { return fmt.Sprintf("INBOX/%d", index+500) }, Action{DestinationRole: "trash"})...)
	claims = append(claims, bulkClaims(t, 1, func(int) string { return "INBOX/900" }, Action{DestinationPath: "Receipts"})...)
	store := &bulkStore{claims: claims, outcomes: map[string]ActionOutcome{}}
	session := &batchBulkSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}}
	lanes := 0
	if err := bulkWorker(store, resolver, session, &lanes).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.class != BulkMailActions || store.limit != bulkClaimLimit || store.lease < 5*time.Minute {
		t.Fatalf("claimed class=%v limit=%d lease=%v; want only bulk mail moves, %d of them, on a long lease", store.class, store.limit, store.lease, bulkClaimLimit)
	}
	var shapes []string
	for _, batch := range session.batches {
		shapes = append(shapes, fmt.Sprintf("%s>%s:%d:%t", batch.Refs[0].Mailbox.Provider.ID, batch.Destination.Provider.ID, uidsOf(batch), batch.Archive))
	}
	want := []string{"INBOX>all:100:true", "INBOX>all:50:true", "Junk>all:2:true", "INBOX>trash:3:false"}
	if strings.Join(shapes, " ") != strings.Join(want, " ") {
		t.Fatalf("batches = %v, want %v", shapes, want)
	}
	if len(session.applied) != 1 || session.applied[0] != "INBOX/900>Receipts" {
		t.Fatalf("single moves = %v, want only the group of one", session.applied)
	}
	if lanes != 5 {
		t.Fatalf("lane turns = %d, want one per batch and one for the single move", lanes)
	}
	if states := store.states(); states["done"] != len(claims) || len(store.outcomes) != len(claims) {
		t.Fatalf("outcomes = %v, want all %d done", states, len(claims))
	}
}

// A batch the provider answered definitively (refused) moves each message on its own, so each
// keeps the single move's outcome rules: here one is refused (failed) and the rest move.
func TestBulkActionWorkerFallsBackToSingleMovesWhenABatchIsRefused(t *testing.T) {
	box, _ := identity.NewLogicalMailboxID(make32(9))
	session := &batchBulkSession{outcome: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeUnsupported}}
	session.rejected = map[string]bool{"2": true}
	claims := bulkClaims(t, 4, func(index int) string { return fmt.Sprintf("INBOX/%d", index+1) }, Action{DestinationRole: "trash"})
	store := &bulkStore{claims: claims, outcomes: map[string]ActionOutcome{}}
	lanes := 0
	if err := bulkWorker(store, bulkResolver{logical: box}, session, &lanes).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(session.batches) != 1 || len(session.applied) != 4 {
		t.Fatalf("batches=%d single moves=%v; want one batch, then each message alone", len(session.batches), session.applied)
	}
	if states := store.states(); states["done"] != 3 || states["failed"] != 1 || store.outcomes[claims[1].ID].State != "failed" {
		t.Fatalf("outcomes = %v", store.outcomes)
	}
}

// A batch that ended in an error (a lost reply: part of the set may have moved) is never
// replayed message by message at once, which could copy a moved message again on a server
// without MOVE: each move waits its backoff, and its next try starts from a fresh resolve.
func TestBulkActionWorkerRetriesABatchErrorLater(t *testing.T) {
	box, _ := identity.NewLogicalMailboxID(make32(9))
	session := &batchBulkSession{err: provider.NewError(provider.TagUnavailable, provider.RetryReconcileFirst, 0, nil)}
	claims := bulkClaims(t, 4, func(index int) string { return fmt.Sprintf("INBOX/%d", index+1) }, Action{DestinationRole: "trash"})
	store := &bulkStore{claims: claims, outcomes: map[string]ActionOutcome{}}
	lanes := 0
	if err := bulkWorker(store, bulkResolver{logical: box}, session, &lanes).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(session.batches) != 1 || len(session.applied) != 0 || lanes != 1 {
		t.Fatalf("batches=%d single moves=%v lanes=%d; want one batch and nothing more", len(session.batches), session.applied, lanes)
	}
	if states := store.states(); states["pending"] != 4 {
		t.Fatalf("outcomes = %v, want all four pending", store.outcomes)
	}
	for _, claim := range claims {
		if outcome := store.outcomes[claim.ID]; !outcome.NextAttempt.After(time.Unix(1_800_000_000, 0)) {
			t.Fatalf("%s retries at %v, want after a backoff", claim.ID, outcome.NextAttempt)
		}
	}
}

// A provider session without the batch move gets the single-message path.
func TestBulkActionWorkerMovesOneAtATimeWithoutABatchMove(t *testing.T) {
	box, _ := identity.NewLogicalMailboxID(make32(9))
	claims := bulkClaims(t, 3, func(index int) string { return fmt.Sprintf("INBOX/%d", index+1) }, Action{DestinationPath: "Receipts"})
	store := &bulkStore{claims: claims, outcomes: map[string]ActionOutcome{}}
	session := &plainBulkSession{}
	lanes := 0
	if err := bulkWorker(store, bulkResolver{logical: box}, session, &lanes).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(session.applied) != 3 || store.states()["done"] != 3 {
		t.Fatalf("single moves = %v outcomes = %v", session.applied, store.outcomes)
	}
}

// A lane that never ran the batch defers every action without an attempt, as it would one.
func TestBulkActionWorkerDefersABatchWhoseLaneIsUnavailable(t *testing.T) {
	box, _ := identity.NewLogicalMailboxID(make32(9))
	claims := bulkClaims(t, 5, func(index int) string { return fmt.Sprintf("INBOX/%d", index+1) }, Action{DestinationRole: "archive"})
	store := &bulkStore{claims: claims, outcomes: map[string]ActionOutcome{}}
	worker := &BulkActionWorker{Store: store, Resolver: bulkResolver{logical: box}, Owner: "bulk", Now: func() time.Time { return time.Unix(1_800_000_000, 0) },
		Lane: func(context.Context, identity.AccountID, identity.LogicalMailboxID, func(provider.ProviderSession) error) error {
			return fmt.Errorf("%w: %w", ErrMailboxUnavailable, errors.New("runtime stopping"))
		}}
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if states := store.states(); states["deferred"] != 5 {
		t.Fatalf("outcomes = %v, want all deferred", store.outcomes)
	}
}

// Resolution is the single path's: a message gone is done without a provider call, a
// destination not yet observed defers; the others still move as a batch.
func TestBulkActionWorkerSettlesUnresolvableActionsOnTheirOwn(t *testing.T) {
	box, _ := identity.NewLogicalMailboxID(make32(9))
	resolver := bulkResolver{logical: box, messageErr: map[string]error{"INBOX/2": mail.ErrNotFound}}
	claims := bulkClaims(t, 4, func(index int) string { return fmt.Sprintf("INBOX/%d", index+1) }, Action{DestinationRole: "archive"})
	store := &bulkStore{claims: claims, outcomes: map[string]ActionOutcome{}}
	session := &batchBulkSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}}
	lanes := 0
	if err := bulkWorker(store, resolver, session, &lanes).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(session.batches) != 1 || uidsOf(session.batches[0]) != 3 || store.outcomes[claims[1].ID].Reason != "not_found" || store.states()["done"] != 4 {
		t.Fatalf("batches=%v outcomes=%v", session.batches, store.outcomes)
	}

	unobserved := bulkResolver{logical: box, roleErr: fmt.Errorf("%w: %w", mail.ErrNotFound, mail.ErrMailboxNotObserved)}
	store = &bulkStore{claims: bulkClaims(t, 2, func(index int) string { return fmt.Sprintf("INBOX/%d", index+1) }, Action{DestinationRole: "archive"}), outcomes: map[string]ActionOutcome{}}
	session = &batchBulkSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}}
	if err := bulkWorker(store, unobserved, session, &lanes).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(session.batches) != 0 || store.states()["deferred"] != 2 {
		t.Fatalf("unobserved destination: batches=%v outcomes=%v", session.batches, store.outcomes)
	}
}
