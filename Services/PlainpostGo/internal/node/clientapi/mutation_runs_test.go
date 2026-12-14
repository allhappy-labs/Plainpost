package clientapi

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// blockingMutationApplier holds every Apply until release closes, then applies.
type blockingMutationApplier struct {
	calls   atomic.Int32
	release chan struct{}
	ctxErr  atomic.Value
}

func (applier *blockingMutationApplier) Apply(ctx context.Context, _ sessionauth.Principal, _ []byte) (provider.OperationOutcome, error) {
	applier.calls.Add(1)
	<-applier.release
	if err := ctx.Err(); err != nil {
		applier.ctxErr.Store(err)
	}
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, nil
}

// A mutation that outlasts the answer wait (a large draft filed in Drafts) answers
// pending while it keeps running detached from the request: the device hanging up does not
// cancel it, an exact replay joins it instead of applying again, the runtime admission is
// held until it ends, and once it has ended a replay reads its outcome.
func TestMutationRunsDetachedFromTheRequestAndAnswersPendingMeanwhile(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000911")
	canonical := clientAPIHTTPMutation(t)
	applier := &blockingMutationApplier{release: make(chan struct{})}
	var admitted, released, wakes atomic.Int32
	service := &Service{
		mutations: applier, mutationAnswerWait: 20 * time.Millisecond,
		wakeRecovery: func() { wakes.Add(1) },
		beginMutation: func(context.Context) (func(), error) {
			admitted.Add(1)
			return func() { released.Add(1) }, nil
		},
	}
	request, hangUp := context.WithCancel(context.Background())
	result, err := service.ApplyMutation(request, principal, MutationRequest{CanonicalOperation: canonical})
	if err != nil || result.State != "pending" {
		t.Fatalf("slow mutation = %#v, %v; want pending", result, err)
	}
	hangUp()
	again, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical})
	if err != nil || again.State != "pending" || applier.calls.Load() != 1 || admitted.Load() != 1 {
		t.Fatalf("replay during the run = %#v, %v, calls=%d admitted=%d; want pending, joined", again, err, applier.calls.Load(), admitted.Load())
	}
	if released.Load() != 0 || wakes.Load() != 0 {
		t.Fatalf("admission released=%d wakes=%d before the run ended", released.Load(), wakes.Load())
	}
	other := principal
	other.TrustEpoch = identity.TrustEpoch(principal.TrustEpoch.Uint64() + 1)
	if foreign, err := service.ApplyMutation(context.Background(), other, MutationRequest{CanonicalOperation: canonical}); err != nil || foreign.State != "pending" || applier.calls.Load() != 1 {
		t.Fatalf("another principal's replay = %#v, %v, calls=%d; want pending, not joined", foreign, err, applier.calls.Load())
	}
	// The answer wait ends with the run: a replay waiting on it gets its outcome.
	service.mutationAnswerWait = 5 * time.Second
	go func() {
		time.Sleep(20 * time.Millisecond)
		close(applier.release)
	}()
	joined, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical})
	if err != nil || joined.State != "applied" || applier.calls.Load() != 1 {
		t.Fatalf("replay that waited for the run = %#v, %v, calls=%d; want applied once", joined, err, applier.calls.Load())
	}
	if applier.ctxErr.Load() != nil {
		t.Fatalf("the run saw its request's end: %v", applier.ctxErr.Load())
	}
	if released.Load() != 1 || wakes.Load() != 1 {
		t.Fatalf("after the run released=%d wakes=%d, want 1/1", released.Load(), wakes.Load())
	}
	// The run is over: the next replay starts a fresh Apply (the journal answers it).
	if done, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); err != nil || done.State != "applied" || applier.calls.Load() != 2 {
		t.Fatalf("replay after the run = %#v, %v, calls=%d", done, err, applier.calls.Load())
	}
}

// recordingRecordedApplier is a blocking applier with the recorded half: Recorded reports
// recorded, the driver lists unfinished, and RunRecorded records who ran what.
type recordingRecordedApplier struct {
	blockingMutationApplier
	recorded   atomic.Bool
	unfinished []mutation.RecordedMutation
	ran        chan sessionauth.Principal
}

func (applier *recordingRecordedApplier) Recorded(context.Context, sessionauth.Principal, []byte) (bool, error) {
	return applier.recorded.Load(), nil
}

func (applier *recordingRecordedApplier) RunRecorded(_ context.Context, principal sessionauth.Principal, _ []byte) (provider.OperationOutcome, error) {
	applier.ran <- principal
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, nil
}

func (applier *recordingRecordedApplier) UnfinishedRecorded(context.Context) ([]mutation.RecordedMutation, error) {
	return applier.unfinished, nil
}

// An unfinished run whose receipt is durable answers "recorded" (the Node finishes it);
// one with nothing recorded yet answers "pending" (the device replays).
func TestAnUnfinishedRunAnswersRecordedOnlyOnceItsReceiptIsDurable(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000912")
	canonical := clientAPIHTTPMutation(t)
	applier := &recordingRecordedApplier{blockingMutationApplier: blockingMutationApplier{release: make(chan struct{})}, ran: make(chan sessionauth.Principal, 1)}
	defer close(applier.release)
	service := &Service{mutations: applier, mutationAnswerWait: 20 * time.Millisecond}
	if result, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); err != nil || result.State != "pending" {
		t.Fatalf("nothing recorded = %#v, %v; want pending", result, err)
	}
	applier.recorded.Store(true)
	if result, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical, AcceptsRecorded: true}); err != nil || result.State != "recorded" {
		t.Fatalf("recorded = %#v, %v; want recorded", result, err)
	}
	// An app that predates "recorded" (it doesn't say it takes it) gets "pending" and
	// replays, which joins the run or reads the journal.
	if result, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); err != nil || result.State != "pending" {
		t.Fatalf("recorded, for an older app = %#v, %v; want pending", result, err)
	}
	if encoded, err := EncodeMutationResultV1(MutationResult{IdempotencyKey: "k", State: "recorded"}); err != nil || len(encoded) == 0 {
		t.Fatalf("the wire takes recorded: %v", err)
	}
}

// The driver runs every recorded, unfinished mutation as its signer, without a device.
func TestTheDriverFinishesRecordedMutationsAsTheirSigner(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := identity.LogicalMailboxID{1}
	canonical, _ := mutationVerifierOperationWithVariant(t, principal, logical, "driven-key", OperationVariant{Kind: "archive", MessageIDs: []string{"m1"}})
	applier := &recordingRecordedApplier{
		blockingMutationApplier: blockingMutationApplier{release: make(chan struct{})},
		unfinished:              []mutation.RecordedMutation{{Canonical: canonical, SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch}},
		ran:                     make(chan sessionauth.Principal, 1),
	}
	service := &Service{mutations: applier}
	service.driveRecordedMutations(context.Background())
	select {
	case got := <-applier.ran:
		if got != principal {
			t.Fatalf("driven as %#v, want the signer %#v", got, principal)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the recorded mutation was never driven")
	}
	if err := service.DrainMutationRuns(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Another signer's receipt is not run as this one.
	applier.unfinished[0].SignerDeviceID = identity.DeviceID{9}
	fresh := &Service{mutations: applier}
	fresh.driveRecordedMutations(context.Background())
	select {
	case got := <-applier.ran:
		t.Fatalf("ran a receipt whose signer doesn't match its bytes: %#v", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// Draining stops new runs and waits for the ones in flight: a shutdown or replacement
// never tears sessions down under a send.
func TestDrainingWaitsForDetachedRunsAndRefusesNewOnes(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000913")
	canonical := clientAPIHTTPMutation(t)
	applier := &blockingMutationApplier{release: make(chan struct{})}
	service := &Service{mutations: applier, mutationAnswerWait: 10 * time.Millisecond}
	if result, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); err != nil || result.State != "pending" {
		t.Fatalf("slow run = %#v, %v", result, err)
	}
	short, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := service.DrainMutationRuns(short); err == nil {
		t.Fatal("drain returned while a run was in flight")
	}
	if _, err := service.runMutation(context.Background(), clientPrincipal(t, "40000000-0000-4000-8000-000000000914"), canonical); err == nil {
		t.Fatal("a drained service admitted a new run")
	}
	close(applier.release)
	if err := service.DrainMutationRuns(context.Background()); err != nil {
		t.Fatalf("drain after the run = %v", err)
	}
}

// waitingRecordedApplier: every recorded run ends at once "not yet" (a receipt waiting out
// its retry backoff, or not its mailbox's head), as mutation.Service answers then.
type waitingRecordedApplier struct {
	blockingMutationApplier
	runs       atomic.Int64
	unfinished []mutation.RecordedMutation
}

func (applier *waitingRecordedApplier) Recorded(context.Context, sessionauth.Principal, []byte) (bool, error) {
	return true, nil
}

func (applier *waitingRecordedApplier) RunRecorded(context.Context, sessionauth.Principal, []byte) (provider.OperationOutcome, error) {
	applier.runs.Add(1)
	return provider.OperationOutcome{}, mutation.ErrInProgress
}

func (applier *waitingRecordedApplier) UnfinishedRecorded(context.Context) ([]mutation.RecordedMutation, error) {
	return applier.unfinished, nil
}

// A recorded mutation that can't run yet is not driven again until something changes (a
// head finishes) or the interval passes: the driver's own "not yet" never wakes it.
func TestTheDriverDoesNotSpinOnARecordedMutationThatCantRunYet(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := identity.LogicalMailboxID{1}
	canonical, _ := mutationVerifierOperationWithVariant(t, principal, logical, "waiting-key", OperationVariant{Kind: "archive", MessageIDs: []string{"m1"}})
	applier := &waitingRecordedApplier{
		blockingMutationApplier: blockingMutationApplier{release: make(chan struct{})},
		unfinished:              []mutation.RecordedMutation{{Canonical: canonical, SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch}},
	}
	service := &Service{mutations: applier}
	service.StartRecordedDriver(context.Background())
	time.Sleep(300 * time.Millisecond)
	if err := service.DrainMutationRuns(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runs := applier.runs.Load(); runs < 1 || runs > 3 {
		t.Fatalf("RunRecorded ran %d times in 300ms; want the one pass (no spin)", runs)
	}
}

// A paused service refuses new runs and leaves the one in flight alone, which
// finishes normally, uncancelled; a resumed one takes runs again. A hand-over that
// gives up relies on this.
func TestPausedRunsFinishNormallyAndResumeTakesNewOnes(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000915")
	canonical := clientAPIHTTPMutation(t)
	applier := &blockingMutationApplier{release: make(chan struct{})}
	service := &Service{mutations: applier, mutationAnswerWait: time.Millisecond}
	run, err := service.startMutationRun(context.Background(), principal, canonical, false)
	if err != nil || run == nil {
		t.Fatalf("startMutationRun = %v, %v", run, err)
	}
	if got := service.ActiveMutationRuns(); got != 1 {
		t.Fatalf("active runs = %d, want 1", got)
	}
	service.PauseMutationRuns()
	if _, err := service.startMutationRun(context.Background(), principal, []byte("other bytes"), false); err == nil {
		t.Fatal("a paused service started a run")
	}
	service.ResumeMutationRuns()
	close(applier.release)
	<-run.done
	if run.err != nil || run.outcome.State != provider.OutcomeApplied || applier.ctxErr.Load() != nil {
		t.Fatalf("the run ended %+v, %v; ctx %v", run.outcome, run.err, applier.ctxErr.Load())
	}
	if got := service.ActiveMutationRuns(); got != 0 {
		t.Fatalf("active runs after the end = %d", got)
	}
	again, err := service.startMutationRun(context.Background(), principal, canonical, false)
	if err != nil || again == nil {
		t.Fatalf("after the resume: %v, %v", again, err)
	}
	<-again.done
}

// panickingMutationApplier panics on every Apply, as a parser fed a hostile provider reply would.
type panickingMutationApplier struct{ calls atomic.Int32 }

func (applier *panickingMutationApplier) Apply(context.Context, sessionauth.Principal, []byte) (provider.OperationOutcome, error) {
	applier.calls.Add(1)
	var reply []string
	return provider.OperationOutcome{}, errors.New(reply[3])
}

// NS-5: a client mutation runs in its own goroutine, outside net/http's per-request recovery. A panic there is the
// run's failure, not the end of the process (and of every tenant on it); a mutation that panics every time is
// parked after the strike limit instead of being started again and again.
func TestAPanickingMutationRunFailsTheRunAndIsParked(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000921")
	canonical := clientAPIHTTPMutation(t)
	applier := &panickingMutationApplier{}
	var released atomic.Int32
	service := &Service{mutations: applier, mutationAnswerWait: time.Second,
		beginMutation: func(context.Context) (func(), error) { return func() { released.Add(1) }, nil }}
	for run := 1; run <= safego.DefaultStrikes; run++ {
		if _, err := service.runMutation(context.Background(), principal, canonical); !errors.Is(err, mutation.ErrProviderUnavailable) {
			t.Fatalf("run %d = %v, want the provider unavailable", run, err)
		}
	}
	if calls, ends := applier.calls.Load(), released.Load(); calls != safego.DefaultStrikes || ends != calls {
		t.Fatalf("applier calls = %d, admissions released = %d; want %d each", calls, ends, safego.DefaultStrikes)
	}
	if _, err := service.runMutation(context.Background(), principal, canonical); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("run after the strike limit = %v, want unavailable", err)
	}
	if calls := applier.calls.Load(); calls != safego.DefaultStrikes {
		t.Fatalf("a parked mutation was started again: %d calls", calls)
	}
}
