package search

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// gateClock is the gate's fake clock: back-off and cache windows move only
// when a test advances it. Caller timeouts are real (and short).
type gateClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *gateClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *gateClock) advance(by time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(by)
	clock.mu.Unlock()
}

func newTestGate(config ProviderGateConfig) (*ProviderGate, *gateClock) {
	clock := &gateClock{now: v2Now}
	config.Now = clock.Now
	return NewProviderGate(config), clock
}

func gateChain(label string) [32]byte {
	var chain [32]byte
	copy(chain[:], label)
	return chain
}

// gateSearch is a provider search a test controls: every call is counted
// and announced on started, and, when release is set, blocks until it is
// closed (ignoring ctx, as a hung provider does).
type gateSearch struct {
	answer   provider.TextSearchResult
	err      error
	release  chan struct{}
	started  chan struct{}
	calls    atomic.Int32
	inFlight *atomic.Int32
	maxSeen  *atomic.Int32
}

func newGateSearch(answer provider.TextSearchResult, blocking bool, inFlight, maxSeen *atomic.Int32) *gateSearch {
	search := &gateSearch{answer: answer, started: make(chan struct{}, 16), inFlight: inFlight, maxSeen: maxSeen}
	if blocking {
		search.release = make(chan struct{})
	}
	return search
}

func (search *gateSearch) run(context.Context) (provider.TextSearchResult, error) {
	search.calls.Add(1)
	if search.inFlight != nil {
		now := search.inFlight.Add(1)
		defer search.inFlight.Add(-1)
		for {
			seen := search.maxSeen.Load()
			if now <= seen || search.maxSeen.CompareAndSwap(seen, now) {
				break
			}
		}
	}
	search.started <- struct{}{}
	if search.release != nil {
		<-search.release
	}
	return search.answer, search.err
}

type gateResult struct {
	refs     []provider.ProviderMessageRef
	complete bool
}

func askAsync(gate *ProviderGate, logical identity.LogicalMailboxID, chain [32]byte, timeout time.Duration, search func(context.Context) (provider.TextSearchResult, error)) <-chan gateResult {
	done := make(chan gateResult, 1)
	go func() {
		refs, complete := gate.Ask(context.Background(), logical, chain, timeout, search)
		done <- gateResult{refs, complete}
	}()
	return done
}

func waitStarted(t *testing.T, search *gateSearch, what string) {
	t.Helper()
	select {
	case <-search.started:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s never started", what)
	}
}

// assertWaiting checks, from the gate's own state, that the Ask on chain is
// logical's waiter behind a call on another chain, and that its search has
// not been called.
func assertWaiting(t *testing.T, gate *ProviderGate, logical identity.LogicalMailboxID, chain [32]byte, search *gateSearch, what string) {
	t.Helper()
	waitGateWaiter(t, gate, logical, chain)
	gate.mu.Lock()
	running := gate.accounts[logical].running
	gate.mu.Unlock()
	if running == nil || running.chain == chain {
		t.Fatalf("%s waits, but the slot is held by %v", what, running)
	}
	select {
	case <-search.started:
		t.Fatalf("%s started while the mail account's slot was held", what)
	default:
	}
	if search.calls.Load() != 0 {
		t.Fatalf("%s was called while the slot was held", what)
	}
}

// waitGateCallers waits until logical's running call answers callers Asks.
func waitGateCallers(t *testing.T, gate *ProviderGate, logical identity.LogicalMailboxID, callers int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		gate.mu.Lock()
		account := gate.accounts[logical]
		joined := account != nil && account.running != nil && account.running.callers == callers
		gate.mu.Unlock()
		if joined {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the running call never had %d callers", callers)
		}
		time.Sleep(time.Millisecond)
	}
}

// expectBackoff checks logical's consecutive failures and the end of its
// back-off (zero: none).
func expectBackoff(t *testing.T, gate *ProviderGate, logical identity.LogicalMailboxID, failures int, until time.Time, when string) {
	t.Helper()
	gate.mu.Lock()
	account := gate.accounts[logical]
	gotFailures, gotUntil := 0, time.Time{}
	if account != nil {
		gotFailures, gotUntil = account.failures, account.backoffUntil
	}
	gate.mu.Unlock()
	if gotFailures != failures || !gotUntil.Equal(until) {
		t.Fatalf("%s: failures %d, backing off until %v; want %d, %v", when, gotFailures, gotUntil, failures, until)
	}
}

func waitResult(t *testing.T, done <-chan gateResult, what string) gateResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(5 * time.Second):
		t.Fatalf("%s never answered", what)
		return gateResult{}
	}
}

// waitGateIdle waits until no provider call holds logical's slot.
func waitGateIdle(t *testing.T, gate *ProviderGate, logical identity.LogicalMailboxID) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		gate.mu.Lock()
		account := gate.accounts[logical]
		idle := account == nil || account.running == nil
		gate.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the slot was never released")
		}
		time.Sleep(time.Millisecond)
	}
}

// waitGateFailures waits until logical has counted failures consecutive
// failures: a caller can see its own deadline pass before the gate records
// the timeout.
func waitGateFailures(t *testing.T, gate *ProviderGate, logical identity.LogicalMailboxID, failures int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		gate.mu.Lock()
		account := gate.accounts[logical]
		counted := account != nil && account.failures == failures
		gate.mu.Unlock()
		if counted {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the gate never counted %d failures", failures)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitGateWaiter waits until logical's waiter is the Ask on chain.
func waitGateWaiter(t *testing.T, gate *ProviderGate, logical identity.LogicalMailboxID, chain [32]byte) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		gate.mu.Lock()
		account := gate.accounts[logical]
		waiting := account != nil && account.waiter != nil && account.waiter.chain == chain
		gate.mu.Unlock()
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the Ask never became the waiter")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestGateKeepsOneSearchInFlightPerMailAccount(t *testing.T) {
	a, b := searchMailbox(t, 0x91), searchMailbox(t, 0x92)
	gate, _ := newTestGate(ProviderGateConfig{})
	var inFlightA, maxA, inFlightB, maxB atomic.Int32
	first := newGateSearch(providerRefs(a, "1"), true, &inFlightA, &maxA)
	second := newGateSearch(providerRefs(a, "2"), true, &inFlightA, &maxA)
	other := newGateSearch(providerRefs(b, "3"), true, &inFlightB, &maxB)

	firstDone := askAsync(gate, a, gateChain("one"), 5*time.Second, first.run)
	waitStarted(t, first, "A's first search")
	secondDone := askAsync(gate, a, gateChain("two"), 5*time.Second, second.run)
	// Another mail account is not held up by A's slot.
	otherDone := askAsync(gate, b, gateChain("one"), 5*time.Second, other.run)
	waitStarted(t, other, "B's search")
	assertWaiting(t, gate, a, gateChain("two"), second, "A's second search")

	close(first.release)
	if got := waitResult(t, firstDone, "A's first Ask"); len(got.refs) != 1 || got.refs[0].RawID != "1" || !got.complete {
		t.Fatalf("A's first Ask = %+v; want its own answer", got)
	}
	waitStarted(t, second, "A's second search after the first returned")
	close(second.release)
	if got := waitResult(t, secondDone, "A's second Ask"); len(got.refs) != 1 || got.refs[0].RawID != "2" || !got.complete {
		t.Fatalf("A's second Ask = %+v; want its own answer", got)
	}
	close(other.release)
	if got := waitResult(t, otherDone, "B's Ask"); len(got.refs) != 1 || got.refs[0].RawID != "3" {
		t.Fatalf("B's Ask = %+v", got)
	}
	if maxA.Load() != 1 || first.calls.Load() != 1 || second.calls.Load() != 1 {
		t.Fatalf("A ran %d searches at once (calls %d, %d); want one at a time", maxA.Load(), first.calls.Load(), second.calls.Load())
	}
}

func TestGateJoinsTheSameChain(t *testing.T) {
	a := searchMailbox(t, 0x93)
	gate, _ := newTestGate(ProviderGateConfig{})
	search := newGateSearch(providerRefs(a, "1", "2"), true, nil, nil)
	firstDone := askAsync(gate, a, gateChain("chain"), 5*time.Second, search.run)
	waitStarted(t, search, "the search")
	secondDone := askAsync(gate, a, gateChain("chain"), 5*time.Second, search.run)
	// The second Ask joined the running call.
	waitGateCallers(t, gate, a, 2)
	close(search.release)
	for _, done := range []<-chan gateResult{firstDone, secondDone} {
		if got := waitResult(t, done, "an Ask"); len(got.refs) != 2 || !got.complete {
			t.Fatalf("Ask = %+v; want the shared answer", got)
		}
	}
	if search.calls.Load() != 1 {
		t.Fatalf("search calls = %d; want 1", search.calls.Load())
	}
}

func TestGateKeepsOnlyTheNewestWaiter(t *testing.T) {
	a := searchMailbox(t, 0x94)
	gate, _ := newTestGate(ProviderGateConfig{})
	var inFlight, maxSeen atomic.Int32
	running := newGateSearch(providerRefs(a, "A"), true, &inFlight, &maxSeen)
	older := newGateSearch(providerRefs(a, "B"), false, &inFlight, &maxSeen)
	newest := newGateSearch(providerRefs(a, "C"), false, &inFlight, &maxSeen)

	runningDone := askAsync(gate, a, gateChain("A"), 5*time.Second, running.run)
	waitStarted(t, running, "A")
	olderDone := askAsync(gate, a, gateChain("B"), 5*time.Second, older.run)
	waitGateWaiter(t, gate, a, gateChain("B"))
	newestDone := askAsync(gate, a, gateChain("C"), 5*time.Second, newest.run)
	// B gives up at once, while A still runs.
	if got := waitResult(t, olderDone, "B"); got.refs != nil || got.complete {
		t.Fatalf("superseded waiter = %+v; want (nil, false)", got)
	}
	assertWaiting(t, gate, a, gateChain("C"), newest, "C")
	close(running.release)
	waitResult(t, runningDone, "A")
	if got := waitResult(t, newestDone, "C"); len(got.refs) != 1 || got.refs[0].RawID != "C" || !got.complete {
		t.Fatalf("newest waiter = %+v; want its own answer after A", got)
	}
	if older.calls.Load() != 0 || newest.calls.Load() != 1 || maxSeen.Load() != 1 {
		t.Fatalf("calls B %d C %d, at once %d; want B never asked, C once, one at a time", older.calls.Load(), newest.calls.Load(), maxSeen.Load())
	}
}

func TestGateHoldsTheSlotUntilTheProviderReturns(t *testing.T) {
	a := searchMailbox(t, 0x95)
	gate, clock := newTestGate(ProviderGateConfig{})
	var inFlight, maxSeen atomic.Int32
	hung := newGateSearch(providerRefs(a, "late"), true, &inFlight, &maxSeen)
	next := newGateSearch(providerRefs(a, "next"), false, &inFlight, &maxSeen)

	// The caller gives up after its timeout; the provider keeps going.
	started := time.Now()
	hungDone := askAsync(gate, a, gateChain("typing-1"), 100*time.Millisecond, hung.run)
	waitStarted(t, hung, "the hung search")
	if got := waitResult(t, hungDone, "the timed-out Ask"); got.refs != nil || got.complete {
		t.Fatalf("timed-out Ask = %+v; want (nil, false)", got)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("timed-out Ask took %v; want about its timeout", elapsed)
	}
	// Even once the back-off has passed, the next keystroke waits for the
	// slot instead of stacking a second provider call.
	waitGateFailures(t, gate, a, 1)
	clock.advance(31 * time.Second)
	nextDone := askAsync(gate, a, gateChain("typing-2"), 5*time.Second, next.run)
	assertWaiting(t, gate, a, gateChain("typing-2"), next, "the next search")
	close(hung.release)
	waitStarted(t, next, "the next search once the hung one returned")
	if got := waitResult(t, nextDone, "the next Ask"); len(got.refs) != 1 || got.refs[0].RawID != "next" {
		t.Fatalf("next Ask = %+v", got)
	}
	if maxSeen.Load() != 1 {
		t.Fatalf("%d provider calls ran at once; want 1", maxSeen.Load())
	}
}

// ctxSearch is a provider search that blocks until release and records
// whether its context was done when it returned.
type ctxSearch struct {
	answer  provider.TextSearchResult
	release chan struct{}
	started chan struct{}
	calls   atomic.Int32
	ctxErr  atomic.Value // error, or errNone
}

var errNone = errors.New("none")

func newCtxSearch(answer provider.TextSearchResult) *ctxSearch {
	return &ctxSearch{answer: answer, release: make(chan struct{}), started: make(chan struct{}, 1)}
}

func (search *ctxSearch) run(ctx context.Context) (provider.TextSearchResult, error) {
	search.calls.Add(1)
	search.started <- struct{}{}
	<-search.release
	err := ctx.Err()
	if err == nil {
		err = errNone
	}
	search.ctxErr.Store(err)
	return search.answer, nil
}

// The fix-round-1 ruling: the newest waiter's call gets its own full
// timeout, not what is left of the waiter's, so the last keystroke of a
// burst isn't cut short into a timeout, a back-off and a dropped
// connection. The waiter waits only its own time; the answer is cached.
func TestGateGivesAHandedOverSearchItsFullTimeout(t *testing.T) {
	a := searchMailbox(t, 0x9a)
	gate, _ := newTestGate(ProviderGateConfig{})
	const timeout = time.Second
	first := newGateSearch(providerRefs(a, "A"), true, nil, nil)
	second := newCtxSearch(providerRefs(a, "B"))

	firstDone := askAsync(gate, a, gateChain("A"), timeout, first.run)
	waitStarted(t, first, "A")
	secondDone := askAsync(gate, a, gateChain("B"), timeout, second.run)
	waitGateWaiter(t, gate, a, gateChain("B"))
	// A takes 60% of the timeout.
	time.Sleep(timeout * 6 / 10)
	close(first.release)
	if got := waitResult(t, firstDone, "A"); len(got.refs) != 1 || got.refs[0].RawID != "A" {
		t.Fatalf("A = %+v", got)
	}
	select {
	case <-second.started:
	case <-time.After(5 * time.Second):
		t.Fatal("B's call never started")
	}
	handedAt := time.Now()
	// B's caller waits only what is left of its own timeout.
	if got := waitResult(t, secondDone, "B's caller"); got.refs != nil || got.complete {
		t.Fatalf("B's caller = %+v; want (nil, false) at its own deadline", got)
	}
	// B's call needs another 60% of the timeout: past its caller's deadline,
	// within its own full timeout.
	time.Sleep(timeout*6/10 - time.Since(handedAt))
	close(second.release)
	waitGateIdle(t, gate, a)
	if err := second.ctxErr.Load(); err != errNone {
		t.Fatalf("B's call context at its answer = %v; want live (a full timeout of its own)", err)
	}
	expectBackoff(t, gate, a, 0, time.Time{}, "after B's call completed")
	refs, complete := gate.Ask(context.Background(), a, gateChain("B"), timeout, second.run)
	if len(refs) != 1 || refs[0].RawID != "B" || !complete || second.calls.Load() != 1 {
		t.Fatalf("B's chain again = %v, %t; calls %d; want the cached answer, no call", refs, complete, second.calls.Load())
	}
}

func TestGateHandOverRefusesAWaiterOnceBackOffBegan(t *testing.T) {
	a := searchMailbox(t, 0x9b)
	gate, clock := newTestGate(ProviderGateConfig{})
	failing := newGateSearch(provider.TextSearchResult{}, true, nil, nil)
	failing.err = errors.New("connection reset")
	waiting := newGateSearch(providerRefs(a, "B"), false, nil, nil)

	failingDone := askAsync(gate, a, gateChain("A"), 30*time.Second, failing.run)
	waitStarted(t, failing, "A")
	waitingDone := askAsync(gate, a, gateChain("B"), 30*time.Second, waiting.run)
	assertWaiting(t, gate, a, gateChain("B"), waiting, "B")
	close(failing.release)
	waitResult(t, failingDone, "A")
	// B is answered at once (its own timeout is 30 s), without a call.
	if got := waitResult(t, waitingDone, "B"); got.refs != nil || got.complete {
		t.Fatalf("waiter after a failure = %+v; want (nil, false)", got)
	}
	if waiting.calls.Load() != 0 {
		t.Fatalf("waiter's search called %d times while backing off", waiting.calls.Load())
	}
	expectBackoff(t, gate, a, 1, clock.Now().Add(30*time.Second), "after A failed")
}

func TestGateCallerCancellationIsNotAFailure(t *testing.T) {
	a := searchMailbox(t, 0x9c)
	gate, _ := newTestGate(ProviderGateConfig{})
	search := newCtxSearch(providerRefs(a, "1"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan gateResult, 1)
	go func() {
		refs, complete := gate.Ask(ctx, a, gateChain("chain"), 30*time.Second, search.run)
		done <- gateResult{refs, complete}
	}()
	<-search.started
	// The client goes away (the next keystroke aborts the request).
	cancel()
	if got := waitResult(t, done, "the cancelled Ask"); got.refs != nil || got.complete {
		t.Fatalf("cancelled Ask = %+v", got)
	}
	close(search.release)
	waitGateIdle(t, gate, a)
	if err := search.ctxErr.Load(); err != errNone {
		t.Fatalf("provider call context = %v; want it untouched by the caller's cancellation", err)
	}
	expectBackoff(t, gate, a, 0, time.Time{}, "after a cancelled caller")
	refs, complete := gate.Ask(context.Background(), a, gateChain("chain"), time.Second, search.run)
	if len(refs) != 1 || !complete || search.calls.Load() != 1 {
		t.Fatalf("the chain again = %v, %t; calls %d; want the answer cached", refs, complete, search.calls.Load())
	}
}

func TestGateJoinerGivesUpAtTheStartersDeadline(t *testing.T) {
	a := searchMailbox(t, 0x9d)
	gate, clock := newTestGate(ProviderGateConfig{})
	search := newGateSearch(providerRefs(a, "1"), true, nil, nil)
	starterDone := askAsync(gate, a, gateChain("chain"), 500*time.Millisecond, search.run)
	waitStarted(t, search, "the search")
	joinerDone := askAsync(gate, a, gateChain("chain"), 30*time.Second, search.run)
	waitGateCallers(t, gate, a, 2)
	// The joiner's own timeout is 30 s: it is answered at the call's deadline.
	for name, done := range map[string]<-chan gateResult{"starter": starterDone, "joiner": joinerDone} {
		if got := waitResult(t, done, name); got.refs != nil || got.complete {
			t.Fatalf("%s = %+v; want (nil, false) at the starter's deadline", name, got)
		}
	}
	waitGateFailures(t, gate, a, 1)
	expectBackoff(t, gate, a, 1, clock.Now().Add(30*time.Second), "after the deadline")
	close(search.release)
	waitGateIdle(t, gate, a)
	if search.calls.Load() != 1 {
		t.Fatalf("calls = %d; want 1", search.calls.Load())
	}
}

func TestGateBacksOffAfterATimeout(t *testing.T) {
	a := searchMailbox(t, 0x96)
	gate, clock := newTestGate(ProviderGateConfig{})
	var calls atomic.Int32
	var fail atomic.Bool
	// A provider that honours its deadline but never answers in time.
	slow := func(ctx context.Context) (provider.TextSearchResult, error) {
		calls.Add(1)
		if fail.Load() {
			return provider.TextSearchResult{}, errors.New("connection reset")
		}
		<-ctx.Done()
		return provider.TextSearchResult{}, ctx.Err()
	}
	answers := func(context.Context) (provider.TextSearchResult, error) {
		calls.Add(1)
		return providerRefs(a, "1"), nil
	}
	ask := func(chain string, search func(context.Context) (provider.TextSearchResult, error)) gateResult {
		t.Helper()
		refs, complete := gate.Ask(context.Background(), a, gateChain(chain), 50*time.Millisecond, search)
		waitGateIdle(t, gate, a)
		return gateResult{refs, complete}
	}
	expectCalls := func(want int32, when string) {
		t.Helper()
		if got := calls.Load(); got != want {
			t.Fatalf("%s: provider calls = %d; want %d", when, got, want)
		}
	}

	if got := ask("1", slow); got.refs != nil || got.complete {
		t.Fatalf("timed-out Ask = %+v", got)
	}
	expectCalls(1, "the first, timed-out search")
	// The gate counted the timeout: 30 s from the moment it passed.
	firstUntil := clock.Now().Add(30 * time.Second)
	expectBackoff(t, gate, a, 1, firstUntil, "after the timeout")
	// Not retried at once (the re-login loop), nor within 30 s.
	clock.advance(29 * time.Second)
	if got := ask("2", answers); got.refs != nil || got.complete {
		t.Fatalf("Ask while backing off = %+v; want (nil, false)", got)
	}
	expectCalls(1, "29 s after the timeout")
	clock.advance(time.Second)
	ask("3", slow)
	expectCalls(2, "30 s after the timeout")
	secondUntil := clock.Now().Add(time.Minute)
	expectBackoff(t, gate, a, 2, secondUntil, "after the second timeout")
	// A second consecutive failure doubles the back-off to 60 s.
	clock.advance(59 * time.Second)
	ask("4", answers)
	expectCalls(2, "59 s after the second timeout")
	clock.advance(time.Second)
	if got := ask("5", answers); len(got.refs) != 1 || !got.complete {
		t.Fatalf("Ask after the back-off = %+v; want the answer", got)
	}
	expectCalls(3, "60 s after the second timeout")
	expectBackoff(t, gate, a, 0, secondUntil, "after a success")
	// The success reset the count: the next failure backs off 30 s again.
	fail.Store(true)
	ask("6", slow)
	expectCalls(4, "an error after a success")
	expectBackoff(t, gate, a, 1, clock.Now().Add(30*time.Second), "after an error that follows a success")
	clock.advance(29 * time.Second)
	ask("7", answers)
	expectCalls(4, "29 s after the error")
	clock.advance(time.Second)
	ask("8", answers)
	expectCalls(5, "30 s after the error")

	// Consecutive errors double the back-off up to 10 minutes.
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	expected := calls.Load()
	for index, delay := range want {
		ask(fmt.Sprintf("err-%d", index), slow)
		expected++
		expectBackoff(t, gate, a, index+1, clock.Now().Add(delay), fmt.Sprintf("failure %d", index+1))
		clock.advance(delay - time.Second)
		ask(fmt.Sprintf("early-%d", index), answers)
		expectCalls(expected, fmt.Sprintf("1 s before back-off %d (%v) ends", index+1, delay))
		clock.advance(time.Second)
	}
}

func TestGateDoesNotBackOffForUnsupportedSearch(t *testing.T) {
	a := searchMailbox(t, 0x97)
	gate, _ := newTestGate(ProviderGateConfig{})
	for _, refusal := range []error{provider.ErrSearchUnsupported, fmt.Errorf("query: %w", provider.ErrInvalidSearchText)} {
		var calls atomic.Int32
		search := func(context.Context) (provider.TextSearchResult, error) {
			calls.Add(1)
			return provider.TextSearchResult{}, refusal
		}
		for range 3 {
			// The same chain each time: a refusal is not cached either.
			if refs, complete := gate.Ask(context.Background(), a, gateChain("chain"), time.Second, search); refs != nil || complete {
				t.Fatalf("refused search = %v, %t", refs, complete)
			}
		}
		if calls.Load() != 3 {
			t.Fatalf("%v: calls = %d; want 3 (no back-off, no cache)", refusal, calls.Load())
		}
	}
}

func TestGateServesAChainFromItsCache(t *testing.T) {
	a, b := searchMailbox(t, 0x98), searchMailbox(t, 0x99)
	gate, clock := newTestGate(ProviderGateConfig{CacheEntries: 3})
	var calls atomic.Int32
	answer := providerRefs(a, "1", "2")
	search := func(context.Context) (provider.TextSearchResult, error) {
		calls.Add(1)
		return answer, nil
	}
	refs, complete := gate.Ask(context.Background(), a, gateChain("chain"), time.Second, search)
	if len(refs) != 2 || !complete || calls.Load() != 1 {
		t.Fatalf("page 1 = %v, %t; calls %d", refs, complete, calls.Load())
	}
	// Page 2 of the chain, within 5 minutes, is the same answer without a
	// provider call, even though the provider would answer differently now.
	answer = providerRefs(a, "3")
	clock.advance(5*time.Minute - time.Second)
	again, complete := gate.Ask(context.Background(), a, gateChain("chain"), time.Second, search)
	if fmt.Sprint(again) != fmt.Sprint(refs) || !complete || calls.Load() != 1 {
		t.Fatalf("page 2 = %v, %t; calls %d; want the cached answer and no call", again, complete, calls.Load())
	}
	// The cache is per mail account.
	if _, _ = gate.Ask(context.Background(), b, gateChain("chain"), time.Second, search); calls.Load() != 2 {
		t.Fatalf("another account's chain: calls %d; want 2", calls.Load())
	}
	clock.advance(time.Second)
	if fresh, _ := gate.Ask(context.Background(), a, gateChain("chain"), time.Second, search); len(fresh) != 1 || fresh[0].RawID != "3" || calls.Load() != 3 {
		t.Fatalf("after 5 minutes = %v; calls %d; want a new provider call", fresh, calls.Load())
	}

	// A full answer (it may have left hits out) is cached as incomplete.
	var raws []string
	for index := range providerSearchLimit + 1 {
		raws = append(raws, fmt.Sprint(index))
	}
	answer = providerRefs(a, raws...)
	full, complete := gate.Ask(context.Background(), a, gateChain("full"), time.Second, search)
	if len(full) != providerSearchLimit || complete {
		t.Fatalf("full answer = %d refs, complete %t; want %d, false", len(full), complete, providerSearchLimit)
	}
	cached, complete := gate.Ask(context.Background(), a, gateChain("full"), time.Second, search)
	if len(cached) != providerSearchLimit || complete || calls.Load() != 4 {
		t.Fatalf("cached full answer = %d refs, complete %t; calls %d", len(cached), complete, calls.Load())
	}

	// At most CacheEntries entries; the oldest goes first. Held, oldest
	// first: (b, chain), (a, chain) stored again after it expired, (a, full).
	// One more evicts (b, chain).
	gate.Ask(context.Background(), a, gateChain("newer"), time.Second, search)
	if calls.Load() != 5 {
		t.Fatalf("calls = %d", calls.Load())
	}
	gate.Ask(context.Background(), a, gateChain("full"), time.Second, search)
	if calls.Load() != 5 {
		t.Fatalf("a newer entry was evicted: calls %d", calls.Load())
	}
	gate.Ask(context.Background(), b, gateChain("chain"), time.Second, search)
	if calls.Load() != 6 {
		t.Fatalf("the oldest entry was kept: calls %d; want 6", calls.Load())
	}
}

// pagedProviderSetup is two off mail accounts whose provider hits span
// three pages of two.
func pagedProviderSetup(t *testing.T, fill byte) (*Search, *recordingProviders, identity.LogicalMailboxID, identity.LogicalMailboxID) {
	t.Helper()
	a, b := searchMailbox(t, fill), searchMailbox(t, fill+1)
	store := v2Store([]identity.LogicalMailboxID{a, b}, []postgres.SearchAccountSetting{offMailbox(a), offMailbox(b)}, nil, map[string]postgres.ProviderHit{
		"a1": v2Hit("a1", 10), "a2": v2Hit("a2", 30), "a3": v2Hit("a3", 50), "b1": v2Hit("b1", 20), "b2": v2Hit("b2", 40),
	})
	providers := &recordingProviders{answers: map[identity.LogicalMailboxID]provider.TextSearchResult{a: providerRefs(a, "a1", "a2", "a3"), b: providerRefs(b, "b1", "b2")}}
	return v2Service(t, store, fill), providers, a, b
}

func TestSearchV2PagesOfOneChainAskTheProviderOnce(t *testing.T) {
	service, providers, a, b := pagedProviderSetup(t, 0xa1)
	gate, _ := newTestGate(ProviderGateConfig{})
	var order []mail.MessageID
	cursor := ""
	for pageNumber := 0; ; pageNumber++ {
		if pageNumber > 4 {
			t.Fatal("pagination never ended")
		}
		request := v2Request("zebra", 2, cursor)
		request.Gate = gate
		page, err := service.SearchV2(context.Background(), request, providers.search)
		if err != nil {
			t.Fatalf("page %d = %v", pageNumber, err)
		}
		if !page.BodySearched {
			t.Fatalf("page %d not body-searched", pageNumber)
		}
		order = append(order, resultIDs(page.Results)...)
		if pageNumber == 0 {
			// The provider index catches up between pages: without the
			// gate's cache, page 2 would be ErrStaleCursor.
			providers.mu.Lock()
			providers.answers[b] = providerRefs(b, "b1")
			providers.mu.Unlock()
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if fmt.Sprint(order) != "[a1 b1 a2 b2 a3]" {
		t.Fatalf("results = %v", order)
	}
	providers.mu.Lock()
	calls := fmt.Sprint(providers.calls)
	providers.mu.Unlock()
	if providers.callCount() != 2 || !(calls == fmt.Sprint([]identity.LogicalMailboxID{a, b}) || calls == fmt.Sprint([]identity.LogicalMailboxID{b, a})) {
		t.Fatalf("provider calls = %s; want each off account once for the chain", calls)
	}
}

// With Gate nil, every page asks every off account, as before the gate.
func TestSearchV2WithoutAGateIsUnchanged(t *testing.T) {
	service, providers, _, _ := pagedProviderSetup(t, 0xa3)
	cursor := ""
	var order []mail.MessageID
	for pageNumber := 0; ; pageNumber++ {
		if pageNumber > 4 {
			t.Fatal("pagination never ended")
		}
		page, err := service.SearchV2(context.Background(), v2Request("zebra", 2, cursor), providers.search)
		if err != nil {
			t.Fatalf("page %d = %v", pageNumber, err)
		}
		order = append(order, resultIDs(page.Results)...)
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if fmt.Sprint(order) != "[a1 b1 a2 b2 a3]" || providers.callCount() != 6 {
		t.Fatalf("results %v, provider calls %d; want three pages each asking both accounts", order, providers.callCount())
	}
}

// A provider search a user starts spends the tenant's provider-operation budget; one
// past it answers nothing (bodySearched false) without calling the provider, and is no
// failure, so the mail account is not backed off. A cached answer spends nothing.
func TestGateSpendsTheTenantsProviderBudget(t *testing.T) {
	logical := searchMailbox(t, 0x9a)
	var limited atomic.Int32
	gate, _ := newTestGate(ProviderGateConfig{
		Limit:   provider.NewOperationLimiter(provider.OperationLimit{PerMinute: 1, Burst: 1}),
		Limited: func() { limited.Add(1) },
	})
	answer := provider.TextSearchResult{}
	first := newGateSearch(answer, false, nil, nil)
	if _, complete := gate.Ask(context.Background(), logical, gateChain("first"), time.Second, first.run); !complete || first.calls.Load() != 1 {
		t.Fatalf("first search complete=%v calls=%d", complete, first.calls.Load())
	}
	waitGateIdle(t, gate, logical)
	second := newGateSearch(answer, false, nil, nil)
	if refs, complete := gate.Ask(context.Background(), logical, gateChain("second"), time.Second, second.run); refs != nil || complete || second.calls.Load() != 0 {
		t.Fatalf("over the budget refs=%v complete=%v calls=%d", refs, complete, second.calls.Load())
	}
	waitGateIdle(t, gate, logical)
	if limited.Load() != 1 {
		t.Fatalf("limited counted %d", limited.Load())
	}
	expectBackoff(t, gate, logical, 0, time.Time{}, "after a held-back search")
	if _, complete := gate.Ask(context.Background(), logical, gateChain("first"), time.Second, first.run); !complete || first.calls.Load() != 1 {
		t.Fatalf("a cached answer complete=%v calls=%d", complete, first.calls.Load())
	}
}
