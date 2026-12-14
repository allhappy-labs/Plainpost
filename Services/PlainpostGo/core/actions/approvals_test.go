//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package actions

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The approval queue's run (security review of #71): an approved run's key can't be predicted or pre-claimed, a run
// that failed is listed and runs again on the same answer (once, under the key it took), a retry of a held request
// answers how it was answered, an answer past the expiry runs nothing, two approvals at once run once, an identical
// proposal while one waits is that one, and a grant that can't be read at the run is a temporary error.

// queueStore is the fake store with the approval queue in a real store, and failures to inject.
type queueStore struct {
	fakeStore
	db *sqlite.DB
	mu sync.Mutex
	// failTargets fails ActionTargetStates on its next call when 1 (after that many calls when more).
	failTargets int
	// failGrant fails AgentGrant likewise.
	failGrant int
	// failResult fails RecordActionApprovalResult likewise.
	failResult int
}

var errInjected = errors.New("injected: the store is busy")

func (s *queueStore) due(counter *int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if *counter == 0 {
		return false
	}
	*counter--
	return *counter == 0
}

func (s *queueStore) ActionTargetStates(ctx context.Context, ids []string) ([]sqlite.ActionTargetState, error) {
	if s.due(&s.failTargets) {
		return nil, errInjected
	}
	return s.fakeStore.ActionTargetStates(ctx, ids)
}

func (s *queueStore) AgentGrant(ctx context.Context, id string) (*sqlite.AgentGrantRecord, error) {
	if s.due(&s.failGrant) {
		return nil, errInjected
	}
	return s.fakeStore.AgentGrant(ctx, id)
}

func (s *queueStore) ClaimActionRequest(ctx context.Context, c sqlite.ActionRequestClaim) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeStore.ClaimActionRequest(ctx, c)
}

func (s *queueStore) HoldActionApproval(ctx context.Context, hold sqlite.ApprovalHold) (sqlite.ActionApprovalRecord, int64, error) {
	return s.db.HoldActionApproval(ctx, hold)
}

func (s *queueStore) ActionApproval(ctx context.Context, id string) (*sqlite.ActionApprovalRecord, error) {
	return s.db.ActionApproval(ctx, id)
}

func (s *queueStore) HeldActionApproval(ctx context.Context, id string) (*sqlite.ActionApprovalRecord, string, error) {
	return s.db.HeldActionApproval(ctx, id)
}

func (s *queueStore) AnswerActionApproval(ctx context.Context, answer sqlite.ApprovalAnswer) (sqlite.ActionApprovalRecord, int64, error) {
	return s.db.AnswerActionApproval(ctx, answer)
}

func (s *queueStore) RecordActionApprovalResult(ctx context.Context, id, result string) (int64, error) {
	if s.due(&s.failResult) {
		return 0, errInjected
	}
	return s.db.RecordActionApprovalResult(ctx, id, result)
}

func (s *queueStore) ExpireActionApprovals(ctx context.Context, now float64) (int64, error) {
	return s.db.ExpireActionApprovals(ctx, now)
}

// runRouter records each intent's operation ID and undo title, safely across goroutines; gate (when set) holds every
// call until it is closed.
type runRouter struct {
	noBulk
	mu         sync.Mutex
	operations []string
	titles     []string
	gate       chan struct{}
	entered    chan struct{}
}

func (r *runRouter) PerformIntentWith(_ context.Context, _ sqlite.MailIntentKind, _ string, _ *string, o router.IntentOptions) (router.Dispatch, error) {
	r.mu.Lock()
	r.operations = append(r.operations, o.OperationID)
	if o.Undo {
		r.titles = append(r.titles, o.UndoTitle)
	}
	gate, entered := r.gate, r.entered
	r.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		<-gate
	}
	return router.Dispatch{OperationID: o.OperationID, Outcome: router.OutcomeConfirmed}, nil
}

func (r *runRouter) Undo(context.Context, string, *string) ([]router.UndoStep, error) {
	return nil, nil
}

func (r *runRouter) ran() ([]string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.operations...), append([]string{}, r.titles...)
}

// bulkIDs are 26 messages on acc-a: an outside agent's change of them is a bulk change, held.
var bulkIDs = func() []string {
	ids := make([]string, 26)
	for i := range ids {
		ids[i] = fmt.Sprintf("bulk%02d", i)
	}
	return ids
}()

type queueRig struct {
	e      *Executor
	store  *queueStore
	router *runRouter
	now    *time.Time
	// clock, when set, is the executor's clock in place of now.
	clock func() time.Time
}

func newQueue(t *testing.T, now *time.Time) *queueRig {
	t.Helper()
	fake, _ := newFake(now, nil)
	fs := fake.cfg.Store.(fakeStore)
	for _, id := range bulkIDs {
		fs.messages[id] = sqlite.ActionTargetState{ID: id, AccountID: "acc-a", Mailbox: "INBOX"}
	}
	db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	rig := &queueRig{store: &queueStore{fakeStore: fs, db: db}, router: &runRouter{}, now: now}
	rig.e = rig.executor(nil, fake.cfg.Folders)
	return rig
}

// executor is another executor over the rig's store and router (a restart: key, nil for a new random one).
func (q *queueRig) executor(key []byte, folders Folders) *Executor {
	if folders == nil {
		folders = q.e.cfg.Folders
	}
	return New(Config{Store: q.store, Router: q.router, Folders: folders, Key: key, Now: func() time.Time {
		if q.clock != nil {
			return q.clock()
		}
		return *q.now
	}})
}

func runner() api.ActionActor { return api.ActionActor{Origin: api.ActionActorOriginAgent} }

var unattendedRun = api.ActionContext{Attended: false, Tainted: true}

// holdRunner is the app's own runner's unattended archive of ids under k: a queue verdict, held.
func (q *queueRig) holdRunner(t *testing.T, k string, ids ...string) api.ActionResult {
	t.Helper()
	title := "Runner: Mark Done"
	result, err := q.e.Perform(context.Background(), q.runnerRequest(k, ids...))
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != api.ActionResultStatusWaitingForApproval || result.ApprovalID == nil {
		t.Fatalf("held %+v (title %q)", result, title)
	}
	return result
}

func (q *queueRig) runnerRequest(k string, ids ...string) api.PerformAction {
	title := "Runner: Mark Done"
	return api.PerformAction{Action: archive(ids...), Actor: runner(), Context: unattendedRun, IdempotencyKey: k, UndoTitle: &title}
}

func personAnswer(id string, answer api.AnswerActionApprovalAnswer) api.AnswerActionApproval {
	surface := api.ActionActorSurfaceUi
	return api.AnswerActionApproval{ApprovalID: id, Answer: answer,
		AnsweredBy: api.ActionActor{Origin: api.ActionActorOriginHuman, Surface: &surface}}
}

func (q *queueRig) stored(t *testing.T, id string) sqlite.ActionApprovalRecord {
	t.Helper()
	r, err := q.store.db.ActionApproval(context.Background(), id)
	if err != nil || r == nil {
		t.Fatalf("approval %s: %v %v", id, r, err)
	}
	return *r
}

// S1: the approved run's key is the core's secret, not a public hash of the approval ID: an agent that claims the
// key the ID would predict, with a small change it may make, doesn't stop the run. The run is titled with the
// approval.
func TestAnApprovedRunsKeyCantBePreClaimed(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	q := newQueue(t, &now)
	agent := grantKey(t, "agent")
	q.store.grants[grantID] = &sqlite.AgentGrantRecord{GrantID: grantID, Label: "Claude Desktop", AgentKey: publicBytes(t, agent),
		Capabilities: []string{"change"}, NotBefore: seconds(now.Add(-time.Hour)), ExpiresAt: seconds(now.Add(24 * time.Hour)),
		IssuedBy: `{"origin":"human","surface":"ui"}`}
	held := q.holdRunner(t, key, "a2")
	predicted := router.OperationIDDerivedFrom("plainpost.action.approved\x00" + *held.ApprovalID)
	pre := agentRequest(markRead("a1"))
	pre.IdempotencyKey = predicted
	if claimed, err := q.e.Perform(context.Background(), signed(t, agent, pre, 1, now)); err != nil || claimed.Status != api.ActionResultStatusDone {
		t.Fatalf("the agent's own change %+v, %v", claimed, err)
	}
	answered, err := q.e.Answer(context.Background(), personAnswer(*held.ApprovalID, api.AnswerActionApprovalAnswerApprove))
	if err != nil || answered.Ran == nil || answered.Ran.Status != api.ActionResultStatusDone || answered.Record.Result == nil {
		t.Fatalf("approve after the pre-claim %+v, %v", answered, err)
	}
	if record := q.stored(t, *held.ApprovalID); record.Result == nil || record.State != sqlite.ApprovalApproved {
		t.Fatalf("stored %+v", record)
	}
	operations, titles := q.router.ran()
	if len(operations) != 2 || titles[len(titles)-1] != "Approved: Runner: Mark Done" {
		t.Fatalf("operations %v, titles %q", operations, titles)
	}
}

// S1: a run that fails after the approval is written (an error the store answered) leaves the record approved without
// a result, listed as approved; the same answer again runs it, after a restart too, under the key it took first, so
// the targets' operations are the same ones and nothing is journaled twice.
func TestAnApprovedRunThatFailedRunsAgainOnTheSameAnswer(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	q := newQueue(t, &now)
	held := q.holdRunner(t, key, "a1", "a2")
	q.store.failTargets = 2 // the run's read of its targets, after the re-decision's
	if _, err := q.e.Answer(context.Background(), personAnswer(*held.ApprovalID, api.AnswerActionApprovalAnswerApprove)); err == nil {
		t.Fatal("the failed run answered no error")
	}
	if record := q.stored(t, *held.ApprovalID); record.State != sqlite.ApprovalApproved || record.Result != nil {
		t.Fatalf("after the failure %+v", record)
	}
	listed, err := q.store.db.ActionApprovals(context.Background(), nil, []string{sqlite.ApprovalApproved}, 10, seconds(now))
	if err != nil || len(listed) != 1 || listed[0].Result != nil {
		t.Fatalf("listed %+v, %v", listed, err)
	}
	// Ran, then the result couldn't be kept: the run is retried after a restart (another confirmation key).
	q.store.failResult = 1
	if _, err := q.e.Answer(context.Background(), personAnswer(*held.ApprovalID, api.AnswerActionApprovalAnswerApprove)); err == nil {
		t.Fatal("the unkept result answered no error")
	}
	first, _ := q.router.ran()
	if len(first) != 2 {
		t.Fatalf("the first run's operations %v", first)
	}
	restarted := q.executor(nil, nil)
	answered, err := restarted.Answer(context.Background(), personAnswer(*held.ApprovalID, api.AnswerActionApprovalAnswerApprove))
	if err != nil || answered.Record.Result == nil || answered.Ran == nil || answered.Ran.Status != api.ActionResultStatusDone {
		t.Fatalf("the retry %+v, %v", answered, err)
	}
	all, _ := q.router.ran()
	if len(all) != 4 || all[2] != first[0] || all[3] != first[1] {
		t.Fatalf("the retry's operations %v, the first run's %v", all[2:], first)
	}
	// Kept: the same answer answers the record, running nothing.
	if _, err := restarted.Answer(context.Background(), personAnswer(*held.ApprovalID, api.AnswerActionApprovalAnswerApprove)); err != nil {
		t.Fatal(err)
	}
	if again, _ := q.router.ran(); len(again) != 4 {
		t.Fatalf("an answer after the result ran it again: %v", again)
	}
}

// S4: a retry of a held request answers the answer it got: the run's result once approved, denied
// (approval_denied) once declined, denied (approval_expired) past its expiry; nothing runs for any of them.
func TestARetryOfAHeldRequestAnswersHowItWasAnswered(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	q := newQueue(t, &now)
	declined := q.holdRunner(t, key, "a1")
	approved := q.holdRunner(t, otherKey, "a2")
	expiring := q.holdRunner(t, thirdKey, "b1")
	if _, err := q.e.Answer(context.Background(), personAnswer(*declined.ApprovalID, api.AnswerActionApprovalAnswerDeny)); err != nil {
		t.Fatal(err)
	}
	ran, err := q.e.Answer(context.Background(), personAnswer(*approved.ApprovalID, api.AnswerActionApprovalAnswerApprove))
	if err != nil || ran.Ran == nil {
		t.Fatalf("approve %+v, %v", ran, err)
	}
	retry := func(k string, ids ...string) api.ActionResult {
		t.Helper()
		result, err := q.e.Perform(context.Background(), q.runnerRequest(k, ids...))
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if r := retry(key, "a1"); r.Status != api.ActionResultStatusDenied || r.Reason == nil || *r.Reason != ReasonApprovalDenied ||
		r.ApprovalID == nil || *r.ApprovalID != *declined.ApprovalID {
		t.Fatalf("declined retry %+v", r)
	}
	if r := retry(otherKey, "a2"); r.Status != api.ActionResultStatusDone || len(r.Targets) != 1 || r.ApprovalID == nil ||
		*r.ApprovalID != *approved.ApprovalID || r.Undo == nil {
		t.Fatalf("approved retry %+v", r)
	}
	now = now.Add(ApprovalLifetime + time.Minute)
	if r := retry(thirdKey, "b1"); r.Status != api.ActionResultStatusDenied || r.Reason == nil || *r.Reason != ReasonApprovalExpired ||
		r.ApprovalID == nil || *r.ApprovalID != *expiring.ApprovalID {
		t.Fatalf("expired retry %+v", r)
	}
	if operations, _ := q.router.ran(); len(operations) != 1 {
		t.Fatalf("a retry ran something: %v", operations)
	}
	// The key with another action is refused, as before.
	var invalid *InvalidError
	if _, err := q.e.Perform(context.Background(), q.runnerRequest(key, "a2")); !errors.As(err, &invalid) {
		t.Fatalf("the key with another action = %v", err)
	}
}

// Nit: the expiry is read at the answer's write, not before the re-decision: a change that expires while it is
// decided again is expired, and nothing runs.
func TestAnApprovalExpiringWhileDecidedAgainRunsNothing(t *testing.T) {
	start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	now := start
	q := newQueue(t, &now)
	held := q.holdRunner(t, key, "a1")
	calls := 0
	q.clock = func() time.Time {
		calls++
		if calls == 1 {
			return start.Add(ApprovalLifetime - time.Second)
		}
		return start.Add(ApprovalLifetime + time.Second)
	}
	answered, err := q.e.Answer(context.Background(), personAnswer(*held.ApprovalID, api.AnswerActionApprovalAnswerApprove))
	if err != nil || answered.Record.StateAt(seconds(start.Add(ApprovalLifetime+time.Second))) != sqlite.ApprovalExpired || answered.Ran != nil {
		t.Fatalf("answered %+v, %v", answered, err)
	}
	if operations, _ := q.router.ran(); len(operations) != 0 {
		t.Fatalf("an expired change ran: %v", operations)
	}
}

// Nit: two approvals of one change at once run it once; both answer the run's result.
func TestTwoApprovalsAtOnceRunTheChangeOnce(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	q := newQueue(t, &now)
	held := q.holdRunner(t, key, "a1")
	q.router.gate, q.router.entered = make(chan struct{}), make(chan struct{}, 1)
	var wg sync.WaitGroup
	results := make([]Answered, 2)
	errs := make([]error, 2)
	answer := func(i int) {
		defer wg.Done()
		results[i], errs[i] = q.e.Answer(context.Background(), personAnswer(*held.ApprovalID, api.AnswerActionApprovalAnswerApprove))
	}
	wg.Add(2)
	go answer(0)
	<-q.router.entered // the first run is inside the router
	go answer(1)
	time.Sleep(200 * time.Millisecond) // the second reaches its run, or waits for the first
	close(q.router.gate)
	wg.Wait()
	for i := range results {
		if errs[i] != nil || results[i].Record.Result == nil {
			t.Fatalf("answer %d: %+v, %v", i, results[i], errs[i])
		}
	}
	if operations, _ := q.router.ran(); len(operations) != 1 {
		t.Fatalf("two approvals ran it %d times", len(operations))
	}
}

// Nit: an agent that repeats the same call while it waits gets the same held change, not a second card; another
// change is held on its own, and once the first is answered the same call is a new one. The repeat's key answers
// the first's answer.
func TestAnIdenticalProposalWhileOneWaitsIsTheSameApproval(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	q := newQueue(t, &now)
	first := q.holdRunner(t, key, "a1")
	repeat := q.holdRunner(t, otherKey, "a1")
	if *repeat.ApprovalID != *first.ApprovalID {
		t.Fatalf("the repeat %s, the first %s", *repeat.ApprovalID, *first.ApprovalID)
	}
	if other := q.holdRunner(t, thirdKey, "a2"); *other.ApprovalID == *first.ApprovalID {
		t.Fatal("another change was the first's")
	}
	waiting, err := q.store.db.ActionApprovals(context.Background(), nil, []string{sqlite.ApprovalWaiting}, 10, seconds(now))
	if err != nil || len(waiting) != 2 {
		t.Fatalf("waiting %+v, %v", waiting, err)
	}
	if _, err := q.e.Answer(context.Background(), personAnswer(*first.ApprovalID, api.AnswerActionApprovalAnswerDeny)); err != nil {
		t.Fatal(err)
	}
	if r, err := q.e.Perform(context.Background(), q.runnerRequest(otherKey, "a1")); err != nil || r.Status != api.ActionResultStatusDenied ||
		r.Reason == nil || *r.Reason != ReasonApprovalDenied {
		t.Fatalf("the repeat's retry %+v, %v", r, err)
	}
	fourth := "8c3f5d91-be40-4f61-8da2-4a5f6e7d8c9b"
	if again := q.holdRunner(t, fourth, "a1"); *again.ApprovalID == *first.ApprovalID {
		t.Fatal("a call after the answer was the answered one")
	}
}

// Nit: a grant that can't be read when the approved run starts is a temporary error (the record stays approved
// without a result, so the person approves again), not a denial that reads as the client losing its access.
func TestAGrantThatCantBeReadAtTheRunIsATemporaryError(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	q := newQueue(t, &now)
	agent := grantKey(t, "agent")
	q.store.grants[grantID] = &sqlite.AgentGrantRecord{GrantID: grantID, Label: "Claude Desktop", AgentKey: publicBytes(t, agent),
		Capabilities: []string{"change"}, NotBefore: seconds(now.Add(-time.Hour)), ExpiresAt: seconds(now.Add(24 * time.Hour)),
		IssuedBy: `{"origin":"human","surface":"ui"}`}
	request := agentRequest(archive(bulkIDs...))
	request.Context = unattendedRun
	held, err := q.e.Perform(context.Background(), signed(t, agent, request, 1, now))
	if err != nil || held.Status != api.ActionResultStatusWaitingForApproval {
		t.Fatalf("held %+v, %v", held, err)
	}
	q.store.failGrant = 2 // the run's read of the grant, after the re-decision's
	_, err = q.e.Answer(context.Background(), personAnswer(*held.ApprovalID, api.AnswerActionApprovalAnswerApprove))
	if !errors.Is(err, ErrGrantUnreadable) {
		t.Fatalf("the unreadable grant = %v", err)
	}
	if record := q.stored(t, *held.ApprovalID); record.State != sqlite.ApprovalApproved || record.Result != nil {
		t.Fatalf("after the failure %+v", record)
	}
	answered, err := q.e.Answer(context.Background(), personAnswer(*held.ApprovalID, api.AnswerActionApprovalAnswerApprove))
	if err != nil || answered.Ran == nil || answered.Ran.Status != api.ActionResultStatusDone {
		t.Fatalf("the retry %+v, %v", answered, err)
	}
	if _, titles := q.router.ran(); len(titles) != len(bulkIDs) || titles[0] != "Approved: Claude Desktop: mail.archive" {
		t.Fatalf("titles %q", titles)
	}
}
