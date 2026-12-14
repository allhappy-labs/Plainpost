package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const (
	defaultTenantLeaseTTL   = 30 * time.Second
	defaultTenantLeaseRound = 10 * time.Second
	maxTenantLeaseMargin    = 5 * time.Second
	// defaultTenantLeaseMaxNew is the most new tenants one round claims. A
	// round at it chains the next a wake gap later (see runRound), so a
	// restarted process takes its share at up to 128 tenants/s, held back by
	// its activation backlog (see backlog). At 8 the cap itself was the
	// limit: 16 tenants/s, 250 s to re-lease 4,000 tenants.
	defaultTenantLeaseMaxNew = 64
	tenantLeaseReleaseBound  = 5 * time.Second
	// tenantLeaserStopConcurrency bounds the stops releaseAll runs at once. By
	// then the registry has normally stopped every tenant, and each stop
	// returns at once; it is for the tenants a shutdown left running.
	tenantLeaserStopConcurrency = 32
	// defaultTenantLeaseWakeGap is the least time between the starts of two
	// rounds when a wake (Wake, Want) asks for one before the round
	// interval: a burst of wakes runs one round, at most every wake gap.
	defaultTenantLeaseWakeGap = 500 * time.Millisecond
	// maxTenantLeaseWants bounds the tenants one round is asked to claim
	// for waiting devices; Want drops the ones past it (the device retries).
	maxTenantLeaseWants = 64
	// maxTenantLeaseCoolDowns bounds the tenants remembered as wanted but
	// left unclaimed (see Want); past it a tenant is not remembered.
	maxTenantLeaseCoolDowns = 256
	// tenantBalanceBound bounds a round's balance read and rebalance choice.
	tenantBalanceBound = 2 * time.Second
	// tenantReadyProbeBound bounds canReceive, apart from the read it precedes.
	tenantReadyProbeBound = time.Second
	// tenantBalanceFailOpen is how many balance reads may fail in a row before a
	// not-ready process claims as usual: it cannot know another is ready any more.
	tenantBalanceFailOpen = 3
	// tenantFreeReadsBeforeClaim is how many reads in a row a not-ready process
	// must see the same tenant free before its next round takes it. A shed tenant
	// is taken within a round, so such a tenant is one nobody else is taking.
	tenantFreeReadsBeforeClaim = 3
	// tenantHandOverHoldRounds is how many round intervals a process leaves
	// a tenant it released for a hand-over to the others (see Forfeit).
	tenantHandOverHoldRounds = 2
)

var (
	// errTenantLeaseLost: a round no longer returned the tenant (it moved,
	// expired or began erasing).
	errTenantLeaseLost = errors.New("tenant runtime lease was lost")
	// errTenantLeaseOverdue: no round succeeded in time to renew the lease
	// before its database expiry.
	errTenantLeaseOverdue = errors.New("tenant runtime lease renewal is overdue")
	// errTenantLeaserStopped: the leaser returned and released its leases.
	errTenantLeaserStopped = errors.New("tenant runtime leaser stopped")
	// errTenantLeaseRoundTooSlow: a round returned after its own deadline, so
	// it renews nothing.
	errTenantLeaseRoundTooSlow = errors.New("tenant runtime lease round returned after its deadline")
	// errTenantNotHeld is terminal for the runtime's acquisition retry: the
	// tenure a lock was made for has ended, and a later tenure needs a new
	// runtime.
	errTenantNotHeld = fmt.Errorf("tenant runtime lease is not held by this process: %w", nodesync.ErrProcessLockNotHeld)
)

// tenantLeaseStore is the part of the repository the leaser uses.
type tenantLeaseStore interface {
	ClaimWantedTenantRuntimes(ctx context.Context, holder, address string, ttl time.Duration, maxNew int, exclude, want []tenant.ID) ([]nodepostgres.TenantRuntimeClaim, error)
	ClaimOnlyWantedTenantRuntimes(ctx context.Context, holder, address string, ttl time.Duration, maxNew int, exclude, want []tenant.ID) ([]nodepostgres.TenantRuntimeClaim, error)
	TenantRuntimeHeld(ctx context.Context, holder string, claim nodepostgres.TenantRuntimeClaim) (bool, error)
	ReleaseTenantRuntimes(ctx context.Context, holder string, claims []nodepostgres.TenantRuntimeClaim) error
	TenantRuntimeBalance(ctx context.Context, holder string, ttl time.Duration, ready bool) (nodepostgres.TenantRuntimeBalance, error)
}

// leaserClock is the leaser's time source. AfterFunc returns its timer's Stop.
type leaserClock interface {
	Now() time.Time
	AfterFunc(time.Duration, func()) func() bool
	After(time.Duration) <-chan time.Time
}

type systemLeaserClock struct{}

func (systemLeaserClock) Now() time.Time { return time.Now() }

func (systemLeaserClock) AfterFunc(delay time.Duration, fire func()) func() bool {
	return time.AfterFunc(delay, fire).Stop
}

func (systemLeaserClock) After(delay time.Duration) <-chan time.Time { return time.After(delay) }

// tenantLeaser holds this process's tenant runtime leases (multi mode). Every
// round renews the held leases and claims free ones, then hands the full held
// set to apply. Each held tenant has a tenantLease, the runtime's
// nodesync.ProcessLease. A lease reports Lost when a round omits its tenant,
// or when no round has succeeded by the start of the last successful round +
// ttl − margin. The database set expires_at = now() + ttl during that round,
// after it started, so Lost precedes the real expiry however slowly the round
// returned. Lost only starts the runtime's stop, and how long the stop takes
// is not bounded by margin. Overlap with the next holder is prevented, not
// tolerated: the registry arms a guard at Expiry − tenantOverrunGuard for a
// runtime that has not exited when its lease ended, and the process stops
// (exit 70) if the runtime is still alive then.
//
// Rounds run every round interval, and sooner on a wake: Wake after a tenant
// was created here, Want when a device asked this process for a tenant no
// process holds. A wake never runs a round itself; it marks one due on a
// one-slot channel, so any number of wakes coalesce, and Run starts it no
// sooner than wakeGap after the previous round's start. Every round, woken or
// not, is the same database claim, which never gives a tenant two live
// holders (row locks, SKIP LOCKED, expiry re-checked on conflict), so an
// early round in each process of a cell is safe.
type tenantLeaser struct {
	store   tenantLeaseStore
	holder  string
	address string
	apply   func(ctx context.Context, held []nodepostgres.TenantRuntimeClaim)
	clock   leaserClock

	// stopTenant stops tenant id's runtime and returns once it has stopped:
	// every provider call ended and every session closed. Run calls it on
	// return, after the tenant's lease reported Lost, and releases the
	// tenant's database lease only when it returns nil, so on shutdown no other
	// process can claim a tenant before its runtime here has stopped. A failed stop
	// leaves the lease to lapse at its expiry. The leaser does not bound it;
	// the hook bounds itself. Nil: Run releases nothing and every lease lapses
	// at its expiry. newNodeProcess sets it to the registry's leaserStop. Leases lost to a
	// missed deadline or an omitting round are never released early.
	stopTenant func(ctx context.Context, id tenant.ID) error

	// rebalance, when set, is called after every successful round with the
	// cell's balance, which the round read right after its claim (and which
	// checked this process in as a live holder for ttl). newNodeProcess sets
	// it to the rebalancer's round. A failed balance read skips it.
	rebalance func(ctx context.Context, balance nodepostgres.TenantRuntimeBalance)
	// backlog, when set, is how many held tenants wait for an activation
	// (tenantRegistry.activationBacklog). A round claims at most maxNew minus
	// the backlog new tenants (wanted ones excepted), so claims run at most
	// maxNew ahead of activation: a restart neither takes tenants faster than
	// it can serve them nor bursts more activations, key unwraps and first
	// sync passes than that at the key service and the database. A round held
	// back by it chains no round; Activated wakes the next. newNodeProcess
	// sets it to the registry's backlog; nil holds nothing back.
	backlog func() int
	// heldBack says the last round claimed fewer than maxNew for the backlog
	// (see Activated).
	heldBack atomic.Bool
	// canReceive reports whether this process can activate what it receives
	// (the key service answers, and no recent activation failed). A process
	// that cannot checks in as not ready, so nobody sheds toward it, and sheds
	// nothing itself: a tenant it gave up would lose its cached key too. Nil
	// is always ready. newNodeProcess sets it to processCanReceive.
	canReceive func(ctx context.Context) bool

	// ttl, round, margin, wakeGap and maxNew may be set by tests before
	// Run. A zero margin is min(5 s, ttl/3).
	ttl     time.Duration
	round   time.Duration
	margin  time.Duration
	wakeGap time.Duration
	maxNew  int

	// notReady is the last canReceive answer, wantsOnly says a round makes no
	// fair-share claims (see readBalance), and balanced that readBalance has
	// succeeded; only Run's goroutine uses them.
	notReady  bool
	wantsOnly bool
	balanced  bool
	// balanceFailures counts failed reads in a row. freeSeen is, for the tenants
	// a not-ready process saw free in its last read, how many reads in a row;
	// longFree are those that reached tenantFreeReadsBeforeClaim, which the next
	// round wants (see readBalance). Tenant IDs: never logged or metered.
	balanceFailures int
	freeSeen        map[tenant.ID]int
	longFree        []tenant.ID

	// beforeAdopt is a test hook: it runs after the claim returned, before the
	// round takes the leaser's lock to adopt the result.
	beforeAdopt func()

	// wake holds at most one pending wake (see Wake).
	wake chan struct{}

	// draining says the process is shutting down (Drain): rounds renew what
	// is held and claim nothing, so no tenant released meanwhile is taken
	// back, and the process stays checked out.
	draining atomic.Bool
	// claimMu serializes this process's claim calls with its batch releases.
	// A claim renews every lease of the holder in one UPDATE, in no
	// particular row order, and a batch release locks many of the same rows:
	// running both at once could deadlock.
	claimMu sync.Mutex

	mu     sync.Mutex
	leases map[tenant.ID]*tenantLease
	// shed are tenants this process gives up: every round neither renews,
	// claims nor keeps them, so their leases lapse at expiry and another
	// process can take them over (a runtime here could not be stopped).
	shed map[tenant.ID]bool
	// returnedAt is, per tenant, the start of the last round that returned
	// it (see Expiry).
	returnedAt map[tenant.ID]time.Time
	// wants are the tenants the next round claims past the fair share
	// (Want); each round takes and clears them.
	wants map[tenant.ID]bool
	// coolDowns are, per tenant a round was asked for but did not claim
	// (or a failed round was asked for), that round's start: Want ignores
	// the tenant until a round interval after it.
	coolDowns map[tenant.ID]time.Time
	// forfeited are the tenures handed over (Forfeit), each until a ttl
	// after its forfeit: a round returning one is treated as not returning
	// it (see Forfeit).
	forfeited map[tenant.ID]forfeitedTenure
	// handedOver are the tenants handed over (Forfeit), each until its hold
	// ends: every round excludes them, so neither the fair-share claim nor a
	// want takes one back before another process could (see Forfeit). A hold
	// is for its fence: a newer tenure this process holds is not held back.
	handedOver   map[tenant.ID]forfeitedTenure
	deadlineGen  uint64
	stopDeadline func() bool
}

func newTenantLeaser(repository *nodepostgres.Repository, holder, address string, apply func(ctx context.Context, held []nodepostgres.TenantRuntimeClaim)) *tenantLeaser {
	return newTenantLeaserWithStore(repository, holder, address, apply)
}

func newTenantLeaserWithStore(store tenantLeaseStore, holder, address string, apply func(ctx context.Context, held []nodepostgres.TenantRuntimeClaim)) *tenantLeaser {
	return &tenantLeaser{
		store: store, holder: holder, address: address, apply: apply, clock: systemLeaserClock{},
		ttl: defaultTenantLeaseTTL, round: defaultTenantLeaseRound, wakeGap: defaultTenantLeaseWakeGap, maxNew: defaultTenantLeaseMaxNew,
		wake:   make(chan struct{}, 1),
		leases: map[tenant.ID]*tenantLease{}, shed: map[tenant.ID]bool{}, returnedAt: map[tenant.ID]time.Time{},
		wants: map[tenant.ID]bool{}, coolDowns: map[tenant.ID]time.Time{},
		forfeited: map[tenant.ID]forfeitedTenure{}, handedOver: map[tenant.ID]forfeitedTenure{},
	}
}

func (leaser *tenantLeaser) leaseMargin() time.Duration {
	if leaser.margin > 0 {
		return leaser.margin
	}
	return min(maxTenantLeaseMargin, leaser.ttl/3)
}

// Run claims and renews leases every round until ctx ends, and sooner after
// a wake (see Wake). A failed round is logged and retried at the next one;
// the held leases report Lost once their deadline passes. On return every
// lease reports Lost; a lease is released in the database only after
// stopTenant returned nil for its tenant (see stopTenant), and otherwise
// lapses at its expiry.
func (leaser *tenantLeaser) Run(ctx context.Context) error {
	defer leaser.releaseAll(ctx)
	for {
		// This round serves every wake so far; a wake from here on (during
		// the round) asks for the next one.
		select {
		case <-leaser.wake:
		default:
		}
		started := leaser.clock.Now()
		if err := leaser.runRound(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("tenant runtime lease round failed; retrying", "error_class", classifyStartupError(err), "retry_in", leaser.round.String())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-leaser.clock.After(leaser.round):
			continue
		case <-leaser.wake:
		}
		// Woken: start the next round once wakeGap has passed since this
		// one started. Wakes meanwhile wait in the slot for the round after.
		if wait := started.Add(leaser.wakeGap).Sub(leaser.clock.Now()); wait > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-leaser.clock.After(wait):
			}
		}
	}
}

// Wake asks for a round before the round interval, as when a tenant was just
// created: a fair-share round may claim it. It never blocks; wakes before
// that round starts coalesce into it.
func (leaser *tenantLeaser) Wake() {
	select {
	case leaser.wake <- struct{}{}:
	default:
	}
}

// Want asks the next round, started as Wake starts it, to claim id even past
// this process's fair share, if no process holds it live: a device asked this
// process for it. At most maxTenantLeaseWants tenants wait at once. A tenant
// a round was asked for and did not claim (shed by every process, past
// maxNew, or a failed round) is ignored, without a wake, until a round
// interval after that round started: its device retries every second, and
// each want would otherwise run another round.
func (leaser *tenantLeaser) Want(id tenant.ID) {
	leaser.mu.Lock()
	if at, cooling := leaser.coolDowns[id]; cooling && leaser.clock.Now().Before(at.Add(leaser.round)) {
		leaser.mu.Unlock()
		return
	}
	if len(leaser.wants) < maxTenantLeaseWants {
		leaser.wants[id] = true
	}
	leaser.mu.Unlock()
	leaser.Wake()
}

// coolDown records the wanted tenants a round that started at start did not
// claim, and forgets the cool-downs whose round interval has passed.
func (leaser *tenantLeaser) coolDown(start time.Time, wants []tenant.ID, claims []nodepostgres.TenantRuntimeClaim) {
	now := leaser.clock.Now()
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	for id, at := range leaser.coolDowns {
		if !now.Before(at.Add(leaser.round)) {
			delete(leaser.coolDowns, id)
		}
	}
	for _, id := range wants {
		claimed := slices.ContainsFunc(claims, func(claim nodepostgres.TenantRuntimeClaim) bool { return claim.Tenant == id })
		if claimed {
			delete(leaser.coolDowns, id)
		} else if _, known := leaser.coolDowns[id]; known || len(leaser.coolDowns) < maxTenantLeaseCoolDowns {
			leaser.coolDowns[id] = start
		}
	}
}

// Activated is the registry's word that activations finished (see backlog): a
// round the backlog held back is followed by another, started as Wake starts
// it, which claims what activation has room for now.
func (leaser *tenantLeaser) Activated() {
	if leaser.heldBack.Swap(false) {
		leaser.Wake()
	}
}

// roundLimit is how many new tenants this round may claim: maxNew less the
// activation backlog, but never fewer than the wanted tenants (a device waits
// for each), up to maxNew. heldBack reports a limit under maxNew.
func (leaser *tenantLeaser) roundLimit(wanted int) (limit int, heldBack bool) {
	limit = leaser.maxNew
	if leaser.backlog != nil {
		limit = max(0, leaser.maxNew-leaser.backlog())
	}
	heldBack = limit < leaser.maxNew
	return max(limit, min(wanted, leaser.maxNew)), heldBack
}

// takeWants returns and clears the wanted tenants.
func (leaser *tenantLeaser) takeWants() []tenant.ID {
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	if len(leaser.wants) == 0 {
		return nil
	}
	wants := make([]tenant.ID, 0, len(leaser.wants))
	for id := range leaser.wants {
		wants = append(wants, id)
	}
	clear(leaser.wants)
	return wants
}

// runRound runs one claim round. On success it renews the lease objects of the
// tenants the round returned, reports Lost on those it omitted, re-arms the
// deadline and calls apply with the held set.
func (leaser *tenantLeaser) runRound(ctx context.Context) error {
	start := leaser.clock.Now()
	// A failed round drops its wants; they cool down like unclaimed ones,
	// and the waiting device wants them again a round interval later.
	wants := leaser.takeWants()
	if !leaser.balanced && !leaser.draining.Load() {
		// The first round decides what it may claim before it claims; it has
		// no lease to renew yet. Later rounds renew first, and use the last
		// round's answer: at most one round late.
		_, _ = leaser.readBalance(ctx)
		// Two reads in one round are not two rounds of a tenant staying free.
		leaser.freeSeen, leaser.longFree = nil, nil
	}
	claim, asked := leaser.store.ClaimWantedTenantRuntimes, wants
	if leaser.wantsOnly {
		claim = leaser.store.ClaimOnlyWantedTenantRuntimes
		// No cool-down for these: the next read decides about them afresh.
		asked = append(slices.Clone(wants), leaser.longFree...)
	}
	leaser.longFree = nil
	limit, heldBack := leaser.roundLimit(len(asked))
	draining := leaser.draining.Load()
	if draining {
		// Renew only: a shutting-down process takes no tenant, wanted or not,
		// and never one it has just released.
		claim, asked, limit, heldBack = leaser.store.ClaimOnlyWantedTenantRuntimes, nil, 0, false
	}
	leaser.claimMu.Lock()
	claims, err := claim(ctx, leaser.holder, leaser.address, leaser.ttl, limit, leaser.excludedTenants(), asked)
	leaser.claimMu.Unlock()
	leaser.coolDown(start, wants, claims)
	if err != nil {
		return err
	}
	if leaser.beforeAdopt != nil {
		leaser.beforeAdopt()
	}
	deadline := start.Add(leaser.ttl - leaser.leaseMargin())
	leaser.mu.Lock()
	// Filter and adopt in one critical section: a forfeit either lands before
	// it, and the filter sees it, or after it, and ends the adopted lease.
	// With a gap between them the round would re-create a released tenure.
	claims = leaser.withoutForfeitedLocked(claims)
	// Every returned lease was renewed in the database during this round,
	// even one that returned too late to be handed out.
	for _, claim := range claims {
		leaser.returnedAt[claim.Tenant] = start
	}
	remaining := deadline.Sub(leaser.clock.Now())
	if remaining <= 0 {
		// The deadline of every lease this round renewed or claimed has
		// already passed: hand out none of them.
		leaser.loseAllLocked(errTenantLeaseOverdue)
		leaser.mu.Unlock()
		return errTenantLeaseRoundTooSlow
	}
	returned := make(map[tenant.ID]nodepostgres.TenantRuntimeClaim, len(claims))
	for _, claim := range claims {
		returned[claim.Tenant] = claim
	}
	for id, lease := range leaser.leases {
		if claim, still := returned[id]; !still || claim.Fence != lease.claim.Fence {
			lease.lose(errTenantLeaseLost)
			delete(leaser.leases, id)
		}
	}
	adopted := 0
	for _, claim := range claims {
		if _, held := leaser.leases[claim.Tenant]; !held {
			leaser.leases[claim.Tenant] = newTenantLease(leaser, claim)
			adopted++
		}
	}
	leaser.armDeadlineLocked(remaining)
	leaser.mu.Unlock()
	if leaser.apply != nil {
		leaser.apply(ctx, claims)
	}
	if draining {
		leaser.checkOut(ctx)
		return nil
	}
	leaser.checkIn(ctx)
	// A round that took as many new tenants as it could stopped at its limit,
	// not at its fair share or for want of free tenants: more may be waiting
	// (a restart, a failover). The next round follows a wake gap after this
	// one's start instead of a round interval, so a process takes its share at
	// up to maxNew per wake gap; the claim function's fair share still bounds
	// the total. When the activation backlog set the limit, the registry's
	// next Activated starts that round instead, so rounds do not spin while
	// activation catches up.
	if (limit > 0 && adopted < limit) || (!heldBack && limit == 0) {
		return nil
	}
	if !heldBack {
		leaser.Wake()
		return nil
	}
	leaser.heldBack.Store(true)
	// The registry may have finished this round's activations already.
	if leaser.backlog() == 0 {
		leaser.Activated()
	}
	return nil
}

// checkIn reads the cell's balance and hands it to rebalance when this process
// can activate (see canReceive). A failed read is logged and skips this round's
// rebalance.
func (leaser *tenantLeaser) checkIn(ctx context.Context) {
	balance, err := leaser.readBalance(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("tenant runtime balance read failed; no rebalance this round", "error_class", classifyStartupError(err))
		}
		return
	}
	if !leaser.notReady && leaser.rebalance != nil {
		ctx, cancel := context.WithTimeout(ctx, tenantBalanceBound)
		defer cancel()
		leaser.rebalance(ctx, balance)
	}
}

// readBalance reads the cell's balance, which also checks this process in as a
// live holder for ttl, so a process that holds nothing still counts in everyone's
// fair share. The check-in lapses one ttl after the last successful read, and the
// others then count one holder fewer. It also settles wantsOnly: a process that
// cannot activate makes no fair-share claims while a process that can is there,
// because every tenant it took from a healthy process's shedding would go dark.
// It still renews what it holds and takes what a device waits for on it. Alone
// with no ready process it claims as ever, so a false alarm leaves no tenant
// unserved. Two more cases let it claim. A tenant seen free in
// tenantFreeReadsBeforeClaim reads in a row, the same tenant, is one no other
// process takes (an earlier binary's share is smaller, for one), and its next round
// takes that tenant as a want. It has to be the same tenant: ordinary shedding
// always shows some tenant free, for a moment, and every one this process took would
// go dark. And after
// tenantBalanceFailOpen failed reads in a row its answer is stale, so it fails open:
// a process cut off from the balance must not refuse tenants on old evidence. The
// probe has its own budget so that a hanging key service cannot starve the read.
// It is bounded, as the next renewal waits for it.
func (leaser *tenantLeaser) readBalance(ctx context.Context) (nodepostgres.TenantRuntimeBalance, error) {
	ready := true
	if leaser.canReceive != nil {
		probeCtx, cancelProbe := context.WithTimeout(ctx, tenantReadyProbeBound)
		ready = leaser.canReceive(probeCtx)
		cancelProbe()
	}
	ctx, cancel := context.WithTimeout(ctx, tenantBalanceBound)
	defer cancel()
	if ready == leaser.notReady {
		leaser.notReady = !ready
		if ready {
			slog.Info("this process can receive tenants again")
		} else {
			slog.Warn("this process cannot activate tenants; it receives and sheds none until it can")
		}
	}
	balance, err := leaser.store.TenantRuntimeBalance(ctx, leaser.holder, leaser.ttl, ready)
	if err != nil {
		leaser.balanceFailures++
		if leaser.balanceFailures >= tenantBalanceFailOpen {
			leaser.wantsOnly = false
		}
		leaser.freeSeen, leaser.longFree = nil, nil
		return balance, err
	}
	leaser.balanceFailures = 0
	leaser.balanced = true
	leaser.wantsOnly = !ready && balance.ReadyOthers > 0
	leaser.noteFree(balance.FreeSample)
	return balance, nil
}

// noteFree intersects this read's free sample with the last ones (see readBalance).
// A tenant that reached the count starts over, whether or not the round takes it.
func (leaser *tenantLeaser) noteFree(sample []tenant.ID) {
	leaser.longFree = nil
	if !leaser.wantsOnly {
		leaser.freeSeen = nil
		return
	}
	seen := make(map[tenant.ID]int, len(sample))
	for _, id := range sample {
		count := leaser.freeSeen[id] + 1
		if count >= tenantFreeReadsBeforeClaim {
			leaser.longFree = append(leaser.longFree, id)
			continue
		}
		seen[id] = count
	}
	leaser.freeSeen = seen
}

// forfeitedTenure is one handed-over tenure (see Forfeit).
type forfeitedTenure struct {
	fence int64
	until time.Time
}

// Forfeit ends claim's tenure here after the registry stopped its runtime
// for a hand-over and released (or tried to release) its database lease.
// The lease reports Lost at once, so the registry finds no tenure to start a
// runtime on, and during the hold every round excludes the tenant, so this
// process neither renews nor claims it back (see handedOver).
//
// Why the tenure must end here, before the registry stops marking the tenant
// stopping: until the next round omits it, the leaser would still hand out
// the old tenure, and a reconcile in between would start a runtime on a lease
// the database has already released, while another process may claim the
// tenant at the next fence. That is two runtimes for one tenant.
//
// Why a round's result at the forfeited fence is ignored for a ttl: a round
// that started before the release renewed the lease in its own transaction
// and may return it after the release ended it. Adopting that result would
// bring the released tenure back to life here. Any such round started
// before the forfeit, and a round's results are not handed out past its own
// ttl − margin, so a ttl after the forfeit no round can return the tenure.
//
// Why the hold: the claim function counts only lease holders in its fair
// share, so while the receiver still holds nothing this process's next
// round would take the tenant straight back as under its share, and a
// device that keeps reaching this process would want it back the same way.
// The hold (tenantHandOverHoldRounds rounds) gives the receiver's next round
// the tenant first; once it ends, a tenant nobody took is claimable here
// again. When the release failed (released false) the lease may stay live
// until its expiry, at most a ttl from now, and the hold lasts that ttl: a
// shorter one would let a later round renew the lease and re-adopt it,
// instead of letting it lapse.
func (leaser *tenantLeaser) Forfeit(claim nodepostgres.TenantRuntimeClaim, released bool) {
	hold := leaser.ttl
	if released {
		hold = tenantHandOverHoldRounds * leaser.round
	}
	now := leaser.clock.Now()
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	if lease, held := leaser.leases[claim.Tenant]; held && lease.claim == claim {
		lease.lose(errTenantLeaseLost)
		delete(leaser.leases, claim.Tenant)
	}
	leaser.forfeited[claim.Tenant] = forfeitedTenure{fence: claim.Fence, until: now.Add(leaser.ttl)}
	leaser.handedOver[claim.Tenant] = forfeitedTenure{fence: claim.Fence, until: now.Add(hold)}
}

// withoutForfeitedLocked drops the claims of forfeited tenures (see Forfeit)
// and forgets the forfeits whose ttl has passed. leaser.mu is held.
func (leaser *tenantLeaser) withoutForfeitedLocked(claims []nodepostgres.TenantRuntimeClaim) []nodepostgres.TenantRuntimeClaim {
	now := leaser.clock.Now()
	for id, tenure := range leaser.forfeited {
		if !now.Before(tenure.until) {
			delete(leaser.forfeited, id)
		}
	}
	if len(leaser.forfeited) == 0 {
		return claims
	}
	kept := claims[:0:0]
	for _, claim := range claims {
		if tenure, forfeited := leaser.forfeited[claim.Tenant]; forfeited && tenure.fence == claim.Fence {
			continue
		}
		kept = append(kept, claim)
	}
	return kept
}

// armDeadlineLocked replaces the deadline timer. A timer that fires after a
// newer round re-armed it does nothing.
func (leaser *tenantLeaser) armDeadlineLocked(remaining time.Duration) {
	if leaser.stopDeadline != nil {
		leaser.stopDeadline()
	}
	leaser.deadlineGen++
	generation := leaser.deadlineGen
	leaser.stopDeadline = leaser.clock.AfterFunc(remaining, func() {
		leaser.mu.Lock()
		defer leaser.mu.Unlock()
		if leaser.deadlineGen == generation {
			leaser.loseAllLocked(errTenantLeaseOverdue)
		}
	})
}

func (leaser *tenantLeaser) loseAllLocked(err error) {
	for id, lease := range leaser.leases {
		lease.lose(err)
		delete(leaser.leases, id)
	}
}

// Drain starts the process's shutdown on the lease side: from the next round
// on (it wakes one), every round renews the held leases, claims nothing and
// checks the process out instead of in, so the others count one holder fewer.
// The tenants stay held until each runtime has stopped and Release (or Run's
// return) released it. It never blocks.
func (leaser *tenantLeaser) Drain() {
	if !leaser.draining.Swap(true) {
		leaser.Wake()
	}
}

// checkOut ends this process's check-in (a zero-ttl balance read), bounded; a
// failed check-out lapses at its expiry.
func (leaser *tenantLeaser) checkOut(ctx context.Context) {
	checkOutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tenantLeaseReleaseBound)
	defer cancel()
	_, _ = leaser.store.TenantRuntimeBalance(checkOutCtx, leaser.holder, 0, false)
}

// Release ends the given tenures in the database in one batch, so another
// process may claim each tenant at once. The caller must have stopped every
// one of their runtimes first: no worker, sync or send may still run. A
// tenure released here also ends in the leaser (its lease reports Lost) and,
// like a forfeit, a round that renewed it before the release cannot bring it
// back (see Forfeit). On an error nothing is ended in the leaser; the tenures
// stay held until a later Release or Run's return releases them, or they lapse.
func (leaser *tenantLeaser) Release(ctx context.Context, claims []nodepostgres.TenantRuntimeClaim) error {
	if len(claims) == 0 {
		return nil
	}
	leaser.claimMu.Lock()
	err := leaser.store.ReleaseTenantRuntimes(ctx, leaser.holder, claims)
	leaser.claimMu.Unlock()
	if err != nil {
		return err
	}
	until := leaser.clock.Now().Add(leaser.ttl)
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	for _, claim := range claims {
		if lease, held := leaser.leases[claim.Tenant]; held && lease.claim == claim {
			lease.lose(errTenantLeaserStopped)
			delete(leaser.leases, claim.Tenant)
		}
		leaser.forfeited[claim.Tenant] = forfeitedTenure{fence: claim.Fence, until: until}
	}
	return nil
}

// releaseAll reports Lost on every lease still held, then stops each tenant's
// runtime through stopTenant (a few at once) and releases, in one batch, the
// leases of the tenants whose stop returned nil, on a context that outlives
// ctx. A tenant whose stop failed keeps its lease until it lapses. Without
// stopTenant it releases nothing.
func (leaser *tenantLeaser) releaseAll(ctx context.Context) {
	leaser.mu.Lock()
	if leaser.stopDeadline != nil {
		leaser.stopDeadline()
	}
	leaser.deadlineGen++
	held := make([]nodepostgres.TenantRuntimeClaim, 0, len(leaser.leases))
	for _, lease := range leaser.leases {
		held = append(held, lease.claim)
	}
	leaser.loseAllLocked(errTenantLeaserStopped)
	leaser.mu.Unlock()
	detached := context.WithoutCancel(ctx)
	// Check out, so the others count one holder fewer at once instead of a
	// ttl later.
	leaser.checkOut(detached)
	if leaser.stopTenant == nil || len(held) == 0 {
		return
	}
	stopped := make([]bool, len(held))
	work := make(chan int)
	var workers sync.WaitGroup
	for range min(tenantLeaserStopConcurrency, len(held)) {
		workers.Go(func() {
			for index := range work {
				stopped[index] = leaser.stopTenant(detached, held[index].Tenant) == nil
			}
		})
	}
	for index := range held {
		work <- index
	}
	close(work)
	workers.Wait()
	release := make([]nodepostgres.TenantRuntimeClaim, 0, len(held))
	for index, claim := range held {
		if stopped[index] {
			release = append(release, claim)
		}
	}
	failed := len(held) - len(release)
	if len(release) > 0 {
		releaseCtx, cancel := context.WithTimeout(detached, tenantLeaseReleaseBound)
		leaser.claimMu.Lock()
		err := leaser.store.ReleaseTenantRuntimes(releaseCtx, leaser.holder, release)
		leaser.claimMu.Unlock()
		cancel()
		if err != nil {
			failed = len(held)
		}
	}
	if failed > 0 {
		slog.Warn("tenant runtime leases were not released; they lapse at their expiry", "count", failed)
	}
}

// Expiry is when tenant id's lease ends in the database: the start of the last round that returned it + ttl.
// The round stamped expires_at = now() + ttl after it started, so Expiry is
// never later than the real expiry. False when no round returned id.
func (leaser *tenantLeaser) Expiry(id tenant.ID) (time.Time, bool) {
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	start, returned := leaser.returnedAt[id]
	if !returned {
		return time.Time{}, false
	}
	return start.Add(leaser.ttl), true
}

// Shed makes every later round give id up (see shed) until Unshed.
func (leaser *tenantLeaser) Shed(id tenant.ID) {
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	leaser.shed[id] = true
}

// Unshed lets rounds renew and claim id again.
func (leaser *tenantLeaser) Unshed(id tenant.ID) {
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	delete(leaser.shed, id)
}

// excludedTenants are the shed tenants and those still in their hand-over
// hold (see Forfeit); it forgets the holds that ended.
func (leaser *tenantLeaser) excludedTenants() []tenant.ID {
	now := leaser.clock.Now()
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	excluded := make([]tenant.ID, 0, len(leaser.shed)+len(leaser.handedOver))
	for id := range leaser.shed {
		excluded = append(excluded, id)
	}
	for id, hold := range leaser.handedOver {
		// A late forfeit may arrive once this process has reclaimed the tenant
		// at the next fence: excluding it would end that newer, real tenure.
		lease, held := leaser.leases[id]
		if !now.Before(hold.until) || (held && lease.claim.Fence > hold.fence) {
			delete(leaser.handedOver, id)
			continue
		}
		if !leaser.shed[id] {
			excluded = append(excluded, id)
		}
	}
	return excluded
}

// Metrics is the held-tenant gauge for /metrics: the tenant runtime leases
// this process holds after its last round. It carries no label (the scrape
// target names the process, and a tenant label would name a tenant); sum it
// across the cell's processes for the cell's held total.
func (leaser *tenantLeaser) Metrics() []byte {
	leaser.mu.Lock()
	held := len(leaser.leases)
	leaser.mu.Unlock()
	return fmt.Appendf(nil, "# HELP plainpost_node_tenant_runtimes_held Tenant runtime leases this process holds; sum across processes for the cell.\n# TYPE plainpost_node_tenant_runtimes_held gauge\nplainpost_node_tenant_runtimes_held %d\n", held)
}

// Lease returns the held lease of id.
func (leaser *tenantLeaser) Lease(id tenant.ID) (nodesync.ProcessLease, bool) {
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	lease, held := leaser.leases[id]
	if !held {
		return nil, false
	}
	return lease, true
}

// ProcessLock is the runtime lock (RuntimeDependencies.ProcessLock) of id's
// current tenure. Acquire returns that tenure's lease at once, so the
// runtime's acquisition retry never waits, and keeps returning it across
// runtime restarts while it holds. Once the tenure has ended, or when this
// process did not hold id, Acquire fails with errTenantNotHeld, which the
// retry treats as terminal: a later tenure of the same tenant (a new fence)
// needs a new lock and a new runtime.
func (leaser *tenantLeaser) ProcessLock(id tenant.ID) nodesync.ProcessLock {
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	return tenantProcessLock{lease: leaser.leases[id]}
}

type tenantProcessLock struct{ lease *tenantLease }

func (lock tenantProcessLock) Acquire(context.Context) (nodesync.ProcessLease, error) {
	if lock.lease == nil || lock.lease.lossError() != nil {
		return nil, errTenantNotHeld
	}
	return lock.lease, nil
}

// tenantLease is one tenure of a tenant runtime lease.
type tenantLease struct {
	leaser *tenantLeaser
	claim  nodepostgres.TenantRuntimeClaim
	// lost carries the loss to its one consumer, the runtime; ended is
	// cancelled at the same moment for any number of observers (the tenant
	// node cancels its runtime context on it). It is a context so observers
	// register a callback (AfterEnded) instead of parking a goroutine.
	lost     chan error
	ended    context.Context
	end      context.CancelFunc
	lossOnce sync.Once
	mu       sync.Mutex
	lossErr  error
}

var (
	_ nodesync.ProcessLease = (*tenantLease)(nil)
	_ nodesync.LossNotifier = (*tenantLease)(nil)
)

func newTenantLease(leaser *tenantLeaser, claim nodepostgres.TenantRuntimeClaim) *tenantLease {
	ended, end := context.WithCancel(context.Background())
	return &tenantLease{leaser: leaser, claim: claim, lost: make(chan error, 1), ended: ended, end: end}
}

func (lease *tenantLease) lose(err error) {
	lease.lossOnce.Do(func() {
		lease.mu.Lock()
		lease.lossErr = err
		lease.mu.Unlock()
		lease.end()
		lease.lost <- err
	})
}

// endedLease is a lease that reports the end of its tenure (tenantLease).
type endedLease interface {
	Ended() <-chan struct{}
	AfterEnded(f func()) (stop func() bool)
}

// Ended is closed once the tenure is lost; unlike Lost it never yields a
// value, so observing it leaves Lost to the runtime.
func (lease *tenantLease) Ended() <-chan struct{} { return lease.ended.Done() }

// AfterEnded runs f in its own goroutine once the tenure is lost (at once if
// it already is). Until then nothing waits: a held tenant's watchers cost no
// goroutine. stop unregisters f and reports whether that kept it from running.
func (lease *tenantLease) AfterEnded(f func()) (stop func() bool) {
	return context.AfterFunc(lease.ended, f)
}

// AfterLost runs f with the loss in its own goroutine once the tenure is
// lost (nodesync.LossNotifier): the runtime's watch of a held tenant costs no
// goroutine. lossErr is set before ended is cancelled, so f always sees it.
func (lease *tenantLease) AfterLost(f func(error)) (stop func() bool) {
	return context.AfterFunc(lease.ended, func() { f(lease.lossError()) })
}

// Claim is the tenure (tenant and fence) this lease holds.
func (lease *tenantLease) Claim() nodepostgres.TenantRuntimeClaim { return lease.claim }

// Release is a no-op: Runtime.Run releases its lease on every return,
// including a restart that keeps the tenant. The registry releases the
// database lease (ReleaseTenantRuntime) after it stops the tenant.
func (lease *tenantLease) Release() {}

func (lease *tenantLease) Lost() <-chan error { return lease.lost }

func (lease *tenantLease) lossError() error {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	return lease.lossErr
}

// Check proves in the database that this tenure still holds the tenant.
func (lease *tenantLease) Check(ctx context.Context) error {
	if lost := lease.lossError(); lost != nil {
		return lost
	}
	held, err := lease.leaser.store.TenantRuntimeHeld(ctx, lease.leaser.holder, lease.claim)
	if err != nil {
		return fmt.Errorf("check tenant runtime lease: %w", err)
	}
	if !held {
		return errTenantLeaseLost
	}
	return nil
}
