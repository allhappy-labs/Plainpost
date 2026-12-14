package main

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const (
	// minTenantShedTolerance is the least a process may hold above its fair
	// share before it starts shedding; tenantShedTolerancePercent of the
	// share applies past it.
	minTenantShedTolerance     = 2
	tenantShedTolerancePercent = 10
	// defaultTenantShedMinAge is how long a tenant runs here before it may
	// be handed over, so a tenant that just arrived does not move again.
	defaultTenantShedMinAge = time.Minute
	// maxRebalanceDueTenants bounds the due-job read of one rebalance. A
	// tenant past it may be handed over with jobs due: they are durable rows
	// its next holder runs, so this only costs their delay.
	maxRebalanceDueTenants = 256
	// tenantShedBusyAfter: a tenant with a request in flight this long is not
	// handed over. A held delta request does not count (see admit). A younger
	// one is expected to end within the drain.
	tenantShedBusyAfter = 2 * time.Second
	// tenantHandOverDrainBound bounds a hand-over's stop. The tenant is out
	// of service for that long if something in it will not drain, so it is
	// far below the process shutdown's bound.
	tenantHandOverDrainBound = 10 * time.Second
	// tenantHandOverRetryAfter is how long a tenant whose hand-over failed
	// stays out of the choice; it doubles per consecutive failure up to
	// tenantHandOverRetryMax, so a tenant whose traffic keeps a stop from
	// draining cannot cause repeated outages.
	tenantHandOverRetryAfter = 15 * time.Minute
	tenantHandOverRetryMax   = 6 * time.Hour
	// tenantShedPause is how long shedding rests after a handed-over tenant
	// found no other holder in its hold. It outlasts a check-in's ttl (30 s),
	// so a peer that crashed has dropped out of the count before shedding
	// could resume.
	tenantShedPause = 2 * time.Minute
)

// tenantFairShare is the most tenants one holder should hold: the same
// ceil(tenants / holders) the claim function caps a round at.
func tenantFairShare(balance nodepostgres.TenantRuntimeBalance) int64 {
	holders := max(balance.Holders, 1)
	return (balance.Tenants + holders - 1) / holders
}

// tenantShedTolerance is how far above share a holder may stay without
// shedding: max(2, 10% of share, rounded up).
func tenantShedTolerance(share int64) int64 {
	return max(minTenantShedTolerance, (share*tenantShedTolerancePercent+99)/100)
}

// tenantShedPolicy decides whether a holder sheds, with hysteresis: it starts
// above share + tolerance and goes on until it holds no more than share, so a
// holder near the line does not start and stop every round. A lone process
// never sheds: its share is every tenant.
type tenantShedPolicy struct{ shedding bool }

func (policy *tenantShedPolicy) wantsShed(balance nodepostgres.TenantRuntimeBalance) bool {
	share := tenantFairShare(balance)
	switch {
	case balance.Held <= share:
		policy.shedding = false
	case balance.Held > share+tenantShedTolerance(share):
		policy.shedding = true
	}
	return policy.shedding
}

// shedCandidate is one tenant this process could hand over.
type shedCandidate struct {
	id        tenant.ID
	startedAt time.Time
	// oldestRequest is when its oldest request a stop would wait for began;
	// zero when there is none.
	oldestRequest time.Time
}

// pickShedCandidate chooses the tenant to hand over: of those that ran at
// least minAge, have no job due, no request in flight past
// tenantShedBusyAfter and no recent failed hand-over (excluded), the one that
// started last (the least settled here), the lower ID on a tie so the choice
// is deterministic.
func pickShedCandidate(candidates []shedCandidate, due []tenant.ID, excluded map[tenant.ID]shedFailure, now time.Time, minAge time.Duration) (tenant.ID, bool) {
	busy := make(map[tenant.ID]bool, len(due))
	for _, id := range due {
		busy[id] = true
	}
	var picked shedCandidate
	found := false
	for _, candidate := range candidates {
		if busy[candidate.id] || now.Sub(candidate.startedAt) < minAge {
			continue
		}
		if !candidate.oldestRequest.IsZero() && now.Sub(candidate.oldestRequest) >= tenantShedBusyAfter {
			continue
		}
		if failure, failed := excluded[candidate.id]; failed && now.Before(failure.until) {
			continue
		}
		newer := candidate.startedAt.After(picked.startedAt)
		tie := candidate.startedAt.Equal(picked.startedAt) && candidate.id.String() < picked.id.String()
		if !found || newer || tie {
			picked, found = candidate, true
		}
	}
	return picked.id, found
}

// handOverAttempt is one hand-over, by identity.
type handOverAttempt struct{ id tenant.ID }

// shedFailure is one tenant's failed hand-overs.
type shedFailure struct {
	failures int
	until    time.Time
}

// tenantRebalancer hands tenants over while this process holds clearly more
// than its fair share. The leaser calls round after every successful round;
// a process that restarted after another took every tenant checks in there
// (0086), which is what makes the other's share fall. It never hands over
// more than one tenant per round interval, however often wakes run rounds,
// never starts one while another is still stopping, and never starts one
// before the last one found another holder (see awaiting). A process that
// cannot activate (canReceive) checks in as not ready, so it does not count as
// a receiver, and that gate, seen by the shedder within a round, is what stops
// shedding toward a process whose key service went down: at most the tenants
// it took in that round stay dark with it. A tenant its traffic keeps from
// draining cannot stall this or repeat an outage: the stop is bounded, and the
// tenant is excluded for a long, doubling time.
//
// A peer that crashes still counts until its check-in expires, up to 30 s. In
// that time this process sheds at most one tenant: nobody takes it, so
// shedding pauses past that expiry, and the tenant comes back here after its
// hold, two round intervals (at most 20 s out of service).
//
// No tenant ever runs on two processes: a hand-over is the planned stop, so
// the runtime has ended before plainpost_release_tenant_runtime expires that
// one fence's row, the receiver claims through the ordinary claim (row locks,
// expiry re-checked, fence plus one), and this process drops the tenure
// before anything could restart it (tenantLeaser.Forfeit). A failed stop
// releases nothing. An earlier binary in the cell never sheds and never
// checks in, and claims a released tenant the way it claims any free one; it
// counts only through its leases, as it always did, so a mixed cell is only
// less balanced, never less safe.
//
// An erasing tenant is never handed over: no round returns one, so it is not
// held, and the erase saga works from its own claim, not the runtime lease.
// Work in flight is not lost: the planned stop drains admitted requests,
// detached runs and scheduled jobs before the runtime ends, and what remains
// is durable for the next holder.
type tenantRebalancer struct {
	candidates func() []shedCandidate
	due        func(ctx context.Context, now time.Time) ([]tenant.ID, error)
	handOver   func(ctx context.Context, id tenant.ID) error
	now        func() time.Time
	// holderOf finds a tenant's live holder, and self is this process's
	// address.
	holderOf func(ctx context.Context, id tenant.ID) (string, bool, error)
	self     string
	// gap is the least time between two hand-overs' starts; minAge, stopBound
	// and pause are defaultTenantShedMinAge, tenantHandOverDrainBound and
	// tenantShedPause.
	gap       time.Duration
	minAge    time.Duration
	stopBound time.Duration
	pause     time.Duration

	mu     sync.Mutex
	policy tenantShedPolicy
	// inFlight is the attempt that keeps the next hand-over waiting, until it
	// ends or stopBound; only that attempt frees it. stopping are the tenants
	// of every attempt not yet ended, freed or not, so none is picked again.
	inFlight *handOverAttempt
	stopping map[tenant.ID]bool
	lastShed time.Time
	// awaiting is the last tenant handed over, until another process holds
	// it; awaitingSince is when its hand-over ended. pausedUntil rests
	// shedding after one found no holder.
	awaiting      tenant.ID
	awaitingSince time.Time
	pausedUntil   time.Time
	failures      map[tenant.ID]shedFailure
}

func newTenantRebalancer(leaser *tenantLeaser, registry *tenantRegistry, due func(ctx context.Context, now time.Time) ([]tenant.ID, error)) *tenantRebalancer {
	return &tenantRebalancer{
		candidates: registry.shedCandidates, due: due, handOver: registry.handOver,
		now: func() time.Time { return leaser.clock.Now() }, holderOf: registry.cfg.HolderOf, self: registry.cfg.Self, gap: leaser.round,
		minAge: defaultTenantShedMinAge, stopBound: tenantHandOverDrainBound, pause: tenantShedPause,
		failures: map[tenant.ID]shedFailure{},
	}
}

// round hands one tenant over if the policy asks for it. The stop runs off
// the lease round, whose renewals must not wait for a tenant's drain.
func (rebalancer *tenantRebalancer) round(ctx context.Context, balance nodepostgres.TenantRuntimeBalance) {
	now := rebalancer.now()
	rebalancer.mu.Lock()
	wanted := rebalancer.policy.wantsShed(balance)
	idle := rebalancer.inFlight == nil && (rebalancer.lastShed.IsZero() || now.Sub(rebalancer.lastShed) >= rebalancer.gap) && !now.Before(rebalancer.pausedUntil)
	rebalancer.mu.Unlock()
	if !wanted || !idle || !rebalancer.lastHandOverTaken(ctx, now) {
		return
	}
	due, err := rebalancer.due(ctx, now)
	if err != nil {
		// Without the due list the choice could stop a tenant about to work.
		if ctx.Err() == nil {
			slog.Warn("tenant rebalance skipped; due jobs unavailable", "error_class", classifyStartupError(err))
		}
		return
	}
	rebalancer.mu.Lock()
	excluded := maps.Clone(rebalancer.failures)
	if excluded == nil {
		excluded = map[tenant.ID]shedFailure{}
	}
	for stopping := range rebalancer.stopping {
		excluded[stopping] = shedFailure{until: now.Add(time.Hour)}
	}
	rebalancer.mu.Unlock()
	id, found := pickShedCandidate(rebalancer.candidates(), due, excluded, now, rebalancer.minAge)
	if !found {
		return
	}
	attempt := &handOverAttempt{id: id}
	rebalancer.mu.Lock()
	rebalancer.inFlight, rebalancer.lastShed = attempt, now
	if rebalancer.stopping == nil {
		rebalancer.stopping = map[tenant.ID]bool{}
	}
	rebalancer.stopping[id] = true
	rebalancer.mu.Unlock()
	go rebalancer.runHandOver(context.WithoutCancel(ctx), attempt, balance)
}

// lastHandOverTaken reports whether shedding may go on: no hand-over waits for
// a holder, or the last one found one. One that found none in its hold (the
// receiver died, or none can claim) pauses shedding: giving away more would
// only darken more tenants. A failed lookup waits for the next round.
func (rebalancer *tenantRebalancer) lastHandOverTaken(ctx context.Context, now time.Time) bool {
	rebalancer.mu.Lock()
	id, since := rebalancer.awaiting, rebalancer.awaitingSince
	rebalancer.mu.Unlock()
	if id.IsZero() {
		return true
	}
	address, found, err := rebalancer.holderOf(ctx, id)
	if err != nil {
		return false
	}
	if found && address != rebalancer.self {
		rebalancer.mu.Lock()
		rebalancer.awaiting = tenant.ID{}
		rebalancer.mu.Unlock()
		return true
	}
	if now.Sub(since) >= tenantHandOverHoldRounds*rebalancer.gap {
		rebalancer.mu.Lock()
		rebalancer.awaiting = tenant.ID{}
		rebalancer.pausedUntil = now.Add(rebalancer.pause)
		rebalancer.mu.Unlock()
		slog.Warn("no process took a handed-over tenant; tenant shedding pauses")
	}
	return false
}

// runHandOver runs one hand-over and frees the next when it ends, or at stopBound
// even if it goes on: one tenant's stop must not hold up the others'. Its outcome
// is recorded when it really ends, whichever came first: a stop that finishes late
// did hand the tenant over, and earns no exclusion.
func (rebalancer *tenantRebalancer) runHandOver(ctx context.Context, attempt *handOverAttempt, balance nodepostgres.TenantRuntimeBalance) {
	id := attempt.id
	result := make(chan error, 1)
	go func() { result <- rebalancer.handOver(ctx, id) }()
	bound := time.NewTimer(rebalancer.stopBound)
	defer bound.Stop()
	var err error
	select {
	case err = <-result:
	case <-bound.C:
		rebalancer.mu.Lock()
		if rebalancer.inFlight == attempt {
			rebalancer.inFlight = nil
		}
		rebalancer.mu.Unlock()
		err = <-result
	}
	now := rebalancer.now()
	rebalancer.mu.Lock()
	defer rebalancer.mu.Unlock()
	// The outcome is recorded before anything is freed, in one critical section:
	// no round can see the tenant free and unexcluded in between.
	defer func() {
		delete(rebalancer.stopping, id)
		if rebalancer.inFlight == attempt {
			rebalancer.inFlight = nil
		}
	}()
	rebalancer.sweepFailuresLocked(now)
	if errors.Is(err, errTenantNotHandedOver) {
		return // Nothing was tried: the tenant left, or another attempt has it.
	}
	if err != nil {
		failure := rebalancer.failures[id]
		failure.failures++
		failure.until = now.Add(min(tenantHandOverRetryAfter<<min(failure.failures-1, 8), tenantHandOverRetryMax))
		if rebalancer.failures == nil {
			rebalancer.failures = map[tenant.ID]shedFailure{}
		}
		rebalancer.failures[id] = failure
		slog.Warn("tenant hand-over did not complete; the tenant stays here", "error_class", classifyStartupError(err), "retry_in", (failure.until.Sub(now)).String())
		return
	}
	delete(rebalancer.failures, id)
	rebalancer.awaiting, rebalancer.awaitingSince = id, now
	slog.Info("tenant handed over for balance", "held", balance.Held, "holders", balance.Holders, "tenants", balance.Tenants)
}

// sweepFailuresLocked forgets failures long past their exclusion, so the map
// stays bounded and an old failure stops doubling the next.
func (rebalancer *tenantRebalancer) sweepFailuresLocked(now time.Time) {
	for id, failure := range rebalancer.failures {
		if now.Sub(failure.until) >= tenantHandOverRetryMax {
			delete(rebalancer.failures, id)
		}
	}
}
