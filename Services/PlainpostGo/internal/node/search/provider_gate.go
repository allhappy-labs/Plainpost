package search

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ProviderGateConfig tunes a ProviderGate. Zero values take the defaults.
type ProviderGateConfig struct {
	BackoffBase, BackoffMax time.Duration // zero: 30 s, 10 min
	CacheTTL                time.Duration // zero: 5 min
	CacheEntries            int           // zero: 64 per gate, counting (mail account, chain) entries
	Now                     func() time.Time
	// Limit is the tenant's provider-operation budget: each provider call
	// spends one token, and one past it answers nothing without calling the
	// provider. It is no failure, so nothing backs off. Nil is no limit.
	Limit *provider.OperationLimiter
	// Limited, optional, is told of each call held back by Limit.
	Limited func()
}

const (
	defaultGateBackoffBase  = 30 * time.Second
	defaultGateBackoffMax   = 10 * time.Minute
	defaultGateCacheTTL     = 5 * time.Minute
	defaultGateCacheEntries = 64
)

// ProviderGate bounds the load search v2 puts on one account's providers.
// One exists per tenant node runtime, in memory: its maps are keyed only by
// logical mailbox because the gate belongs to one account. A restart
// forgets its back-off, which is safe.
//
//   - Cache: a completed answer, complete or not, is kept under (logical,
//     chain) for CacheTTL, at most CacheEntries entries, oldest evicted
//     first. The cap counts (mail account, chain) entries, not chains: a
//     chain over three off mail accounts holds three. Refusals and failures
//     are not kept.
//   - Single-flight: at most one provider call runs per logical. An Ask on
//     the running call's chain joins it; one on another chain waits for the
//     slot within its own timeout, and only the newest waiter is kept. The
//     slot is held until the provider call actually returns, even after
//     every caller has given up.
//   - Every provider call gets the full timeout from its own start, a call
//     handed to a waiter too: the waiter itself waits only what is left of
//     its timeout, and an answer that comes later is cached for its chain,
//     so the client's next page or retry finds it.
//   - Back-off: a call that fails, or still runs at its full timeout,
//     backs logical off for BackoffBase × 2^(n−1), capped at BackoffMax,
//     where n counts consecutive failures; the first success resets n. A
//     timed-out search is never retried at once (on a failure the provider
//     layer drops the session's connection, so an immediate retry is a
//     re-login loop). provider.ErrSearchUnsupported and
//     provider.ErrInvalidSearchText are not failures.
type ProviderGate struct {
	backoffBase, backoffMax time.Duration
	cacheTTL                time.Duration
	cacheEntries            int
	now                     func() time.Time
	limit                   *provider.OperationLimiter
	limited                 func()

	mu       sync.Mutex
	accounts map[identity.LogicalMailboxID]*gateAccount
	cache    map[gateKey]gateEntry
	// order is the cache's keys, oldest stored first.
	order []gateKey
}

type gateKey struct {
	logical identity.LogicalMailboxID
	chain   [32]byte
}

type gateEntry struct {
	refs     []provider.ProviderMessageRef
	complete bool
	expires  time.Time
}

// gateAccount is one logical mailbox's slot and back-off.
type gateAccount struct {
	running      *gateFlight
	waiter       *gateWaiter
	failures     int
	backoffUntil time.Time
}

// gateFlight is the provider call holding a slot. answered is closed once
// refs and complete are set: when the call returns or its deadline passes,
// whichever is first. callers counts the Asks it answers (the starter or
// the waiter it was handed to, and every joiner).
type gateFlight struct {
	chain    [32]byte
	answered chan struct{}
	refs     []provider.ProviderMessageRef
	complete bool
	callers  int
}

// gateWaiter is the newest Ask waiting for a busy slot. turn receives at
// most one gateTurn: the flight started for it, or its answer.
type gateWaiter struct {
	chain    [32]byte
	ctx      context.Context
	deadline time.Time
	timeout  time.Duration
	search   func(context.Context) (provider.TextSearchResult, error)
	turn     chan gateTurn
}

type gateTurn struct {
	flight   *gateFlight
	refs     []provider.ProviderMessageRef
	complete bool
}

// NewProviderGate returns a gate with config's values, defaults for zeros.
func NewProviderGate(config ProviderGateConfig) *ProviderGate {
	gate := &ProviderGate{backoffBase: config.BackoffBase, backoffMax: config.BackoffMax, cacheTTL: config.CacheTTL, cacheEntries: config.CacheEntries, now: config.Now, limit: config.Limit, limited: config.Limited,
		accounts: map[identity.LogicalMailboxID]*gateAccount{}, cache: map[gateKey]gateEntry{}}
	if gate.backoffBase <= 0 {
		gate.backoffBase = defaultGateBackoffBase
	}
	if gate.backoffMax <= 0 {
		gate.backoffMax = defaultGateBackoffMax
	}
	if gate.cacheTTL <= 0 {
		gate.cacheTTL = defaultGateCacheTTL
	}
	if gate.cacheEntries <= 0 {
		gate.cacheEntries = defaultGateCacheEntries
	}
	if gate.now == nil {
		gate.now = time.Now
	}
	return gate
}

// Ask runs one mail account's provider search under the gate. chain names the cursor chain (its issuedAt
// with the query hash); a cached answer for (logical, chain) is returned without a provider call. It
// returns the refs and whether they are complete; any refusal by the gate is (nil, false).
//
// timeout bounds the caller's whole wait, for the slot and for the answer.
// The provider call gets the full timeout from its own start, even when it
// starts after the caller waited for the slot. The call doesn't end when ctx is
// cancelled: a caller that goes away leaves it to finish, and its answer
// is cached for the chain.
func (g *ProviderGate) Ask(ctx context.Context, logical identity.LogicalMailboxID, chain [32]byte, timeout time.Duration,
	search func(context.Context) (provider.TextSearchResult, error)) ([]provider.ProviderMessageRef, bool) {
	if g == nil || ctx == nil || ctx.Err() != nil || timeout <= 0 || search == nil {
		return nil, false
	}
	deadline := time.Now().Add(timeout)
	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	g.mu.Lock()
	if refs, complete, ok := g.cached(logical, chain); ok {
		g.mu.Unlock()
		return refs, complete
	}
	account := g.accounts[logical]
	if account == nil {
		account = &gateAccount{}
		g.accounts[logical] = account
	}
	if g.now().Before(account.backoffUntil) {
		g.mu.Unlock()
		return nil, false
	}
	switch {
	case account.running == nil:
		flight := g.start(logical, account, chain, ctx, timeout, search)
		g.mu.Unlock()
		return awaitFlight(wait, flight)
	case account.running.chain == chain:
		flight := account.running
		flight.callers++
		g.mu.Unlock()
		return awaitFlight(wait, flight)
	}
	// Only the newest waiter is kept: an older one gives up at once.
	if older := account.waiter; older != nil {
		older.turn <- gateTurn{}
	}
	waiter := &gateWaiter{chain: chain, ctx: ctx, deadline: deadline, timeout: timeout, search: search, turn: make(chan gateTurn, 1)}
	account.waiter = waiter
	g.mu.Unlock()

	select {
	case turn := <-waiter.turn:
		if turn.flight != nil {
			return awaitFlight(wait, turn.flight)
		}
		return slices.Clone(turn.refs), turn.complete
	case <-wait.Done():
		g.mu.Lock()
		if account.waiter == waiter {
			account.waiter = nil
		}
		g.mu.Unlock()
		return nil, false
	}
}

func awaitFlight(wait context.Context, flight *gateFlight) ([]provider.ProviderMessageRef, bool) {
	select {
	case <-flight.answered:
		return slices.Clone(flight.refs), flight.complete
	case <-wait.Done():
		return nil, false
	}
}

// start takes logical's slot for a call on chain. The caller holds g.mu.
func (g *ProviderGate) start(logical identity.LogicalMailboxID, account *gateAccount, chain [32]byte, ctx context.Context, timeout time.Duration,
	search func(context.Context) (provider.TextSearchResult, error)) *gateFlight {
	flight := &gateFlight{chain: chain, answered: make(chan struct{}), callers: 1}
	account.running = flight
	go g.run(logical, account, flight, ctx, time.Now().Add(timeout), search)
	return flight
}

// run is one provider call. Its context keeps ctx's values but not its
// cancellation, so a caller that goes away doesn't fail the call (and back
// the account off); only the deadline bounds it. The slot is released only
// when search returns.
func (g *ProviderGate) run(logical identity.LogicalMailboxID, account *gateAccount, flight *gateFlight, ctx context.Context, deadline time.Time,
	search func(context.Context) (provider.TextSearchResult, error)) {
	bounded, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	// Still running at the deadline: a failure now, and every caller of
	// this flight is answered (nil, false); the slot stays held.
	timedOut := make(chan struct{})
	stop := context.AfterFunc(bounded, func() {
		defer close(timedOut)
		g.mu.Lock()
		defer g.mu.Unlock()
		g.fail(account)
		close(flight.answered)
	})
	var result provider.TextSearchResult
	err := g.limit.Wait(bounded)
	held := err != nil
	if held {
		if g.limited != nil {
			g.limited()
		}
	} else {
		result, err = search(bounded)
	}
	onTime := stop()
	if !onTime {
		// The back-off is in place before the slot is released.
		<-timedOut
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case err == nil:
		refs, complete := providerAnswerRefs(result)
		g.store(gateKey{logical: logical, chain: flight.chain}, refs, complete)
		if onTime {
			account.failures = 0
			flight.refs, flight.complete = refs, complete
		}
	case onTime && !held && !errors.Is(err, provider.ErrSearchUnsupported) && !errors.Is(err, provider.ErrInvalidSearchText):
		g.fail(account)
	}
	// A late answer is cached but leaves the back-off its timeout began.
	if onTime {
		close(flight.answered)
	}
	account.running = nil
	g.handOver(logical, account)
}

// handOver gives the released slot to logical's waiter, if one is still
// waiting: its cached answer, a refusal while backing off, or a flight of
// its own. The caller holds g.mu.
func (g *ProviderGate) handOver(logical identity.LogicalMailboxID, account *gateAccount) {
	waiter := account.waiter
	if waiter == nil {
		return
	}
	account.waiter = nil
	if !time.Now().Before(waiter.deadline) || waiter.ctx.Err() != nil {
		// It has given up, or is about to: its own select removes nothing.
		waiter.turn <- gateTurn{}
		return
	}
	if refs, complete, ok := g.cached(logical, waiter.chain); ok {
		waiter.turn <- gateTurn{refs: refs, complete: complete}
		return
	}
	if g.now().Before(account.backoffUntil) {
		waiter.turn <- gateTurn{}
		return
	}
	// The call gets its full timeout, not what is left of the waiter's: cut
	// short, it would time out, back the account off and drop the
	// provider connection, which is the re-login loop the gate stops.
	waiter.turn <- gateTurn{flight: g.start(logical, account, waiter.chain, waiter.ctx, waiter.timeout, waiter.search)}
}

// fail counts one consecutive failure and backs the account off. The caller
// holds g.mu.
func (g *ProviderGate) fail(account *gateAccount) {
	account.failures++
	delay := g.backoffBase
	for range account.failures - 1 {
		if delay >= g.backoffMax {
			break
		}
		delay *= 2
	}
	account.backoffUntil = g.now().Add(min(delay, g.backoffMax))
}

// cached is (logical, chain)'s unexpired answer. The caller holds g.mu.
func (g *ProviderGate) cached(logical identity.LogicalMailboxID, chain [32]byte) ([]provider.ProviderMessageRef, bool, bool) {
	key := gateKey{logical: logical, chain: chain}
	entry, ok := g.cache[key]
	if !ok {
		return nil, false, false
	}
	if !g.now().Before(entry.expires) {
		g.evict(key)
		return nil, false, false
	}
	return slices.Clone(entry.refs), entry.complete, true
}

// store caches an answer as the newest entry, evicting the oldest past
// cacheEntries. The caller holds g.mu.
func (g *ProviderGate) store(key gateKey, refs []provider.ProviderMessageRef, complete bool) {
	g.evict(key)
	g.cache[key] = gateEntry{refs: refs, complete: complete, expires: g.now().Add(g.cacheTTL)}
	g.order = append(g.order, key)
	for len(g.order) > g.cacheEntries {
		delete(g.cache, g.order[0])
		g.order = g.order[1:]
	}
}

func (g *ProviderGate) evict(key gateKey) {
	if _, ok := g.cache[key]; !ok {
		return
	}
	delete(g.cache, key)
	g.order = slices.DeleteFunc(g.order, func(held gateKey) bool { return held == key })
}

// providerAnswerRefs is a provider answer cut to providerSearchLimit, and
// whether it is complete: a full answer may have left hits out.
func providerAnswerRefs(result provider.TextSearchResult) ([]provider.ProviderMessageRef, bool) {
	refs := result.Refs
	if len(refs) > providerSearchLimit {
		refs = refs[:providerSearchLimit]
	}
	return refs, len(refs) < providerSearchLimit
}
