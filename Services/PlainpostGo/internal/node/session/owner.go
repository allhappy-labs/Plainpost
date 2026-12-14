// Package session owns the one serialized Task 4 command lane for a logical
// mailbox. Both sync and mutation depend on this lower-level boundary;
// it deliberately knows nothing about checkpoints, journals, or public DTOs.
package session

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// The runtime also caps enabled provider views at 4096. Keeping the same
	// local bound means an Owner is a finite arbiter even if a caller bypasses
	// runtime construction in a unit test or future bootstrap path.
	maximumProviderViews   = 4096
	maximumPendingCommands = maximumProviderViews
)

type providerViewKey struct {
	id    string
	epoch uint64
}

func providerViewKeyFor(reference provider.MailboxRef) providerViewKey {
	return providerViewKey{id: reference.Provider.ID, epoch: reference.Provider.Epoch}
}

// inbox reports the IMAP INBOX, whose name is case-insensitive.
func (key providerViewKey) inbox() bool { return strings.EqualFold(key.id, "INBOX") }

func (key providerViewKey) before(other providerViewKey) bool {
	return key.id < other.id || (key.id == other.id && key.epoch < other.epoch)
}

type commandTicket struct {
	id       uint64
	mutation bool
	// recovery marks authoritative recovery, which runs for a mutation while
	// its caller holds a view's sync worker: like a mutation it goes ahead of
	// a completed wait's handoff, whose follow-up that worker would run.
	recovery bool
	// background marks low-priority Node work (a bulk sweep's batches): it
	// runs only when no other command waits, unless it has aged (see
	// backgroundAging).
	background bool
	queuedAt   time.Time
	handoffID  uint64
	// inbox marks a sync command for INBOX, which takes every other sync turn
	// while other views' pages are queued.
	inbox bool
	view  *providerViewKey
}

// ErrWaitNotGranted is WaitForChangeWithin's answer when other commands kept
// the lane for the whole grant window: the caller may check briefly instead.
var ErrWaitNotGranted = errors.New("provider wait was not granted in time")

// continuationLease bounds how long one view's unfinished multi-page sync
// keeps waits off the lane between two of its pages. The next page normally
// follows within milliseconds; the lease only stops a lost continuation from
// holding waits off for good.
const continuationLease = 30 * time.Second

// backgroundAging bounds how long a queued background command waits behind
// sync pages. Background runs only when no mutation, recovery, handoff or sync
// command waits; sync is mostly periodic, so gaps normally come within
// seconds. A big account's first sync, though, can keep pages queued for
// hours: a background command that has waited this long takes one turn ahead
// of sync pages (never ahead of a mutation, recovery or a completed wait's
// follow-up). The next background command waits afresh, so under a steady
// sync stream background costs sync at most one bounded batch per interval.
var backgroundAging = time.Minute

// maximumCheckWait bounds a CheckForChange. A check takes a turn in the
// command queue, between other views' baseline pages, so it must be short.
const maximumCheckWait = 10 * time.Second

// SyncHandoff binds one successful provider wait to the exact synchronization
// command that follows it. Callers cannot construct or retarget a token; they
// may only pass it back to the Owner that issued it or abandon it.
type SyncHandoff struct {
	owner *Owner
	key   providerViewKey
	id    uint64
}

// Abandon releases this completed-wait handoff without requiring its caller to
// retain a separate Owner reference. It is safe after consumption and on nil.
func (handoff *SyncHandoff) Abandon() {
	if handoff != nil {
		handoff.owner.AbandonSync(handoff)
	}
}

// Owner is the sole caller of a logical mailbox's Task 4 ProviderSession. It
// has a finite registry of provider-mailbox views and grants caught-up IDLE
// waits round-robin. Ready commands cancel the current wait; the dedicated
// sync lane runs at the next command boundary without starving a sibling poll.
type Owner struct {
	logical identity.LogicalMailboxID
	session provider.ProviderSession

	mu     sync.Mutex
	closed bool

	// changed is replaced, never sent to, while mu is held. Every waiter can
	// therefore select it with its context without a goroutine or an unbounded
	// notification buffer.
	changed chan struct{}

	views      map[providerViewKey]struct{}
	registryOK bool
	waiters    map[providerViewKey]struct{}
	// turns holds the waiters registered by AwaitWaitTurn whose
	// WaitForChange has not taken the registration over yet.
	turns map[providerViewKey]struct{}
	// grantedTurn is the view AwaitWaitTurn last let through, until its wait
	// is granted or it lets go: the rotation keeps the turn for it, so a
	// view registering meanwhile cannot take it.
	grantedTurn  *providerViewKey
	lastGranted  providerViewKey
	hasLastGrant bool
	// lastRotated is the last view other than INBOX that was granted a wait:
	// INBOX takes every other turn and the other views rotate behind it.
	lastRotated    providerViewKey
	hasLastRotated bool

	commands   []*commandTicket
	nextTicket uint64
	// continuations holds the views whose sync has more pages to come, each
	// until its lease ends. No wait is granted while one is live, so a sync of
	// many pages is not interleaved with other views' minute-long IDLEs.
	continuations map[providerViewKey]time.Time
	// lastSyncInbox records whether the last sync command granted was for
	// INBOX, so INBOX alternates with the other views' queued pages.
	lastSyncInbox bool
	active        bool
	activeWait    *providerViewKey
	// A completed wait must hand off to its follow-up provider command before
	// another view receives a poll lease. Without this barrier, the scheduler
	// can grant a sibling while the completed worker is between WaitForChange
	// and WithSync, allowing one view to monopolize the steady-state loop.
	nextHandoff    uint64
	pendingHandoff *SyncHandoff

	// A preempting command increments preemptGeneration before it waits for the
	// lane. A selected wait checks it while installing its cancellation function,
	// which closes the narrow race between grant and command registration. Sync
	// commands intentionally leave this generation unchanged so they cannot
	// cancel a sibling's provider poll.
	preemptGeneration uint64
	waitCancel        context.CancelFunc
}

// New establishes the sole command owner for one supported logical mailbox.
// The same pointer is shared by the sync supervisor and mutation supervisor.
func New(logical identity.LogicalMailboxID, providerSession provider.ProviderSession) (*Owner, error) {
	if logical == (identity.LogicalMailboxID{}) || providerSession == nil {
		return nil, errors.New("provider session owner is invalid")
	}
	capabilities := providerSession.Capabilities()
	if (capabilities.Provider != provider.ProviderGmail && capabilities.Provider != provider.ProviderGeneric) || capabilities.Validate() != nil {
		return nil, errors.New("provider session owner must use supported capabilities")
	}
	return &Owner{
		logical: logical,
		session: providerSession,
		changed: make(chan struct{}),
		views:   make(map[providerViewKey]struct{}),
		waiters: make(map[providerViewKey]struct{}),
		turns:   make(map[providerViewKey]struct{}),

		continuations: make(map[providerViewKey]time.Time),
	}, nil
}

// LogicalMailbox identifies the mailbox whose commands this owner serializes.
// DownloadedBytes is how many bytes the owner's provider session has read
// from its IMAP server since it was opened; false when it does not count.
func (owner *Owner) DownloadedBytes() (uint64, bool) {
	if owner == nil {
		return 0, false
	}
	counter, ok := owner.session.(interface{ DownloadedBytes() uint64 })
	if !ok {
		return 0, false
	}
	return counter.DownloadedBytes(), true
}

// Provider is the kind of provider the owner's session talks to.
func (owner *Owner) Provider() provider.ProviderKind {
	if owner == nil || owner.session == nil {
		return ""
	}
	return owner.session.Capabilities().Provider
}

func (owner *Owner) LogicalMailbox() identity.LogicalMailboxID {
	if owner == nil {
		return identity.LogicalMailboxID{}
	}
	return owner.logical
}

// ConfigureProviderViews installs the complete, finite active-view snapshot
// for this logical mailbox. A view is identified by both provider mailbox ID
// and epoch; two epochs for one ID are rejected because an epoch replacement
// must never leave two command loops alive simultaneously.
func (owner *Owner) ConfigureProviderViews(views []provider.MailboxRef) error {
	if owner == nil || len(views) == 0 || len(views) > maximumProviderViews {
		return provider.ErrInvalid
	}
	next := make(map[providerViewKey]struct{}, len(views))
	ids := make(map[string]struct{}, len(views))
	for _, view := range views {
		if view.Logical != owner.logical || view.Validate() != nil {
			return provider.ErrInvalid
		}
		key := providerViewKeyFor(view)
		if _, duplicate := next[key]; duplicate {
			return provider.ErrInvalid
		}
		if _, duplicateEpoch := ids[key.id]; duplicateEpoch {
			return provider.ErrInvalid
		}
		next[key] = struct{}{}
		ids[key.id] = struct{}{}
	}

	owner.mu.Lock()
	if owner.closed {
		owner.mu.Unlock()
		return provider.ErrClosed
	}
	owner.views = next
	owner.registryOK = true
	cancel := context.CancelFunc(nil)
	if owner.activeWait != nil {
		if _, retained := next[*owner.activeWait]; !retained {
			owner.preemptGeneration++
			cancel = owner.waitCancel
		}
	}
	if owner.pendingHandoff != nil {
		if _, retained := next[owner.pendingHandoff.key]; !retained {
			owner.pendingHandoff = nil
		}
	}
	for key := range owner.continuations {
		if _, retained := next[key]; !retained {
			delete(owner.continuations, key)
		}
	}
	owner.signalLocked()
	owner.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// WithSession runs one bounded command and preempts a pending provider wait.
func (owner *Owner) WithSession(ctx context.Context, use func(provider.ProviderSession) error) error {
	return owner.withCommand(ctx, commandOptions{preempt: true}, use)
}

// WithSync runs one bounded synchronization command. A nil handoff is valid
// for baseline/retry work; a command following a successful provider wait must
// present that wait's exact token so an unrelated command cannot consume the
// fairness barrier.
func (owner *Owner) WithSync(ctx context.Context, handoff *SyncHandoff, use func(provider.ProviderSession) error) error {
	return owner.withCommand(ctx, commandOptions{handoff: handoff}, use)
}

// WithMailboxSync is WithSync for one view's page. Queued pages are served in
// arrival order, so each view gets one page per round, except that INBOX takes
// every other turn: during a first sync of a big account its first pages, and
// later its new mail, do not wait behind a round of every other folder.
func (owner *Owner) WithMailboxSync(ctx context.Context, mailbox provider.MailboxRef, handoff *SyncHandoff, use func(provider.ProviderSession) error) error {
	key := providerViewKeyFor(mailbox)
	return owner.withCommand(ctx, commandOptions{handoff: handoff, inbox: key.inbox(), view: &key}, use)
}

// WithMailboxSyncNow is WithMailboxSync for a page that follows a change seen
// on the view's own change watcher (INBOX's IDLE connection). Like a
// mutation, and unlike other sync commands, it ends the account's current
// provider wait (a sibling folder's IDLE) instead of queueing behind it for
// up to the poll deadline. The preempted view re-registers its wait.
func (owner *Owner) WithMailboxSyncNow(ctx context.Context, mailbox provider.MailboxRef, use func(provider.ProviderSession) error) error {
	key := providerViewKeyFor(mailbox)
	return owner.withCommand(ctx, commandOptions{preempt: true, inbox: key.inbox(), view: &key}, use)
}

// PreemptWaitForQueued ends the current provider wait when a command is
// queued behind it, as when INBOX's own connection sees new mail while
// INBOX's periodic page waits for a sibling's IDLE. With nothing queued it
// does nothing, so a sibling's wait is never cut short for nothing.
func (owner *Owner) PreemptWaitForQueued() {
	if owner == nil {
		return
	}
	owner.mu.Lock()
	cancel := context.CancelFunc(nil)
	if !owner.closed && len(owner.commands) != 0 && owner.waitCancel != nil {
		owner.preemptGeneration++
		cancel = owner.waitCancel
	}
	owner.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// CanWatchChanges reports whether the owner's session can open change
// watchers at all; OpenChangeWatcher may still refuse one for now.
func (owner *Owner) CanWatchChanges() bool {
	if owner == nil {
		return false
	}
	_, ok := owner.session.(provider.ChangeWatcherOpener)
	return ok
}

// OpenChangeWatcher opens a connection of the owner's session that only
// waits for changes in mailbox, beside the command lane: it issues no command
// and takes no turn, so the lane's arbitration is unchanged. The session
// closes it when the owner closes.
func (owner *Owner) OpenChangeWatcher(mailbox provider.MailboxRef) (provider.ChangeWatcher, error) {
	if owner == nil || mailbox.Logical != owner.logical || mailbox.Validate() != nil {
		return nil, provider.ErrInvalid
	}
	owner.mu.Lock()
	closed := owner.closed
	owner.mu.Unlock()
	if closed {
		return nil, provider.ErrClosed
	}
	opener, ok := owner.session.(provider.ChangeWatcherOpener)
	if !ok {
		return nil, provider.NewError(provider.TagUnsupported, provider.RetryNever, 0, nil)
	}
	return opener.OpenChangeWatcher()
}

// ContinueSync records that the view's sync has more pages to come: until its
// next command reaches the lane (or EndSync, or the lease ends), no provider
// wait is granted, so the next page does not queue behind another view's
// IDLE of up to a minute. Other views' commands still take their turns.
func (owner *Owner) ContinueSync(mailbox provider.MailboxRef) {
	if owner == nil {
		return
	}
	key := providerViewKeyFor(mailbox)
	owner.mu.Lock()
	if _, enabled := owner.views[key]; enabled && !owner.closed {
		owner.continuations[key] = time.Now().Add(continuationLease)
		owner.signalLocked()
	}
	owner.mu.Unlock()
}

// EndSync drops the view's continuation when its next page will not follow
// at once (a failed page, a retired worker).
func (owner *Owner) EndSync(mailbox provider.MailboxRef) {
	if owner == nil {
		return
	}
	key := providerViewKeyFor(mailbox)
	owner.mu.Lock()
	if _, present := owner.continuations[key]; present {
		delete(owner.continuations, key)
		owner.signalLocked()
	}
	owner.mu.Unlock()
}

// continuationWaitLocked reports whether a live continuation holds waits off
// and, if so, when the earliest one lapses.
func (owner *Owner) continuationWaitLocked(now time.Time) (bool, time.Duration) {
	held := false
	var earliest time.Duration
	for key, until := range owner.continuations {
		remaining := until.Sub(now)
		if remaining <= 0 {
			delete(owner.continuations, key)
			continue
		}
		if !held || remaining < earliest {
			earliest = remaining
		}
		held = true
	}
	return held, earliest
}

// WithRecoverySync runs one synchronization command for authoritative
// recovery. Recovery may have just preempted a provider wait for discovery;
// preempt again here so the worker cannot reacquire IDLE between those two
// commands and hold the recovery lane until its full wait deadline.
func (owner *Owner) WithRecoverySync(ctx context.Context, use func(provider.ProviderSession) error) error {
	return owner.withCommand(ctx, commandOptions{preempt: true, recovery: true}, use)
}

// WithMutation is the mutation-specific command lane. It preempts IDLE and is
// selected ahead of queued sync commands after the active provider call ends.
func (owner *Owner) WithMutation(ctx context.Context, use func(provider.ProviderSession) error) error {
	return owner.withCommand(ctx, commandOptions{mutation: true, preempt: true}, use)
}

// WithBackground is the lane for low-priority Node work (a bulk mail job's
// batched moves). It preempts IDLE, as a mutation does, so a sweep's batches do
// not each wait out a provider wait, but it is selected only when no mutation,
// recovery, completed-wait follow-up or sync command is queued: a sweep never
// delays a client's change, a rule, a snooze return or new mail. One that has
// waited backgroundAging goes ahead of sync pages once.
func (owner *Owner) WithBackground(ctx context.Context, use func(provider.ProviderSession) error) error {
	return owner.withCommand(ctx, commandOptions{background: true, preempt: true}, use)
}

type commandOptions struct {
	mutation   bool
	recovery   bool
	background bool
	preempt    bool
	inbox      bool
	handoff    *SyncHandoff
	// view is the provider view a sync command or check is for; granting it
	// ends that view's continuation.
	view *providerViewKey
}

func (owner *Owner) withCommand(ctx context.Context, options commandOptions, use func(provider.ProviderSession) error) error {
	if use == nil {
		return provider.ErrInvalid
	}
	release, err := owner.acquireCommand(ctx, options)
	if err != nil {
		return err
	}
	defer release()
	return use(owner.session)
}

// WaitForChange is restricted by package convention to the sync supervisor.
// It queues only one active wait per registered provider view and receives a
// round-robin grant after each completed or preempted IDLE boundary. A
// successful result carries the one-use token for its exact WithSync follow-up.
func (owner *Owner) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, *SyncHandoff, error) {
	return owner.waitForChange(ctx, request, 0)
}

// WaitForChangeWithin is WaitForChange that gives up with ErrWaitNotGranted
// when the wait is not granted within grantWithin, as when other folders'
// multi-page syncs keep the lane busy. A granted wait runs its full length.
func (owner *Owner) WaitForChangeWithin(ctx context.Context, request provider.ChangeRequest, grantWithin time.Duration) (provider.ChangeSignal, *SyncHandoff, error) {
	if grantWithin <= 0 {
		return provider.ChangeSignal{}, nil, provider.ErrInvalid
	}
	return owner.waitForChange(ctx, request, grantWithin)
}

func (owner *Owner) waitForChange(ctx context.Context, request provider.ChangeRequest, grantWithin time.Duration) (provider.ChangeSignal, *SyncHandoff, error) {
	if owner == nil || ctx == nil || request.Mailbox.Logical != owner.logical || request.Mailbox.Validate() != nil {
		return provider.ChangeSignal{}, nil, provider.ErrInvalid
	}
	key := providerViewKeyFor(request.Mailbox)
	if err := owner.registerWait(key); err != nil {
		return provider.ChangeSignal{}, nil, err
	}
	grantCtx := ctx
	if grantWithin > 0 {
		var cancelGrant context.CancelFunc
		grantCtx, cancelGrant = context.WithTimeout(ctx, grantWithin)
		defer cancelGrant()
	}
	release, generation, err := owner.acquireWait(grantCtx, key)
	if err != nil {
		owner.removeWait(key)
		if grantWithin > 0 && ctx.Err() == nil && grantCtx.Err() != nil {
			return provider.ChangeSignal{}, nil, ErrWaitNotGranted
		}
		return provider.ChangeSignal{}, nil, err
	}

	waitCtx, cancel := context.WithCancel(ctx)
	owner.mu.Lock()
	if owner.closed || owner.activeWait == nil || *owner.activeWait != key || owner.preemptGeneration != generation || len(owner.commands) != 0 {
		owner.mu.Unlock()
		cancel()
		release(false)
		return provider.ChangeSignal{}, nil, context.Canceled
	}
	owner.waitCancel = cancel
	owner.mu.Unlock()
	signal, err := owner.providerWait(waitCtx, request)
	cancel()
	handoff := release(err == nil)
	return signal, handoff, err
}

// providerWait is the provider session's WaitForChange, with a panic (a reply
// that hits a parser bug) returned as a *safego.PanicError: the wait's grant
// or lane is still released after it, so the account's other views go on
// (OPS-2).
func (owner *Owner) providerWait(ctx context.Context, request provider.ChangeRequest) (signal provider.ChangeSignal, err error) {
	defer safego.Catch(safego.Sync, &err)
	return owner.session.WaitForChange(ctx, request)
}

// CheckForChange is a short provider wait that queues like a sync page
// instead of waiting for an idle command lane. While other views of the
// account are still on their first sync, the lane is never idle, so a view
// that is caught up would otherwise not notice new mail until every baseline
// finished, which for a big mailbox is hours. A check holds the lane for at
// most maximumCheckWait, between two pages; a successful one carries the
// handoff for its exact WithSync follow-up, like WaitForChange.
func (owner *Owner) CheckForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, *SyncHandoff, error) {
	if owner == nil || ctx == nil || request.Mailbox.Logical != owner.logical || request.Mailbox.Validate() != nil || request.MaximumWait <= 0 || request.MaximumWait > maximumCheckWait {
		return provider.ChangeSignal{}, nil, provider.ErrInvalid
	}
	key := providerViewKeyFor(request.Mailbox)
	owner.mu.Lock()
	_, enabled := owner.views[key]
	registered := owner.registryOK
	owner.mu.Unlock()
	if !registered || !enabled {
		return provider.ChangeSignal{}, nil, provider.ErrInvalid
	}
	// The lane is released below together with installing the handoff, so
	// no other command can slip between this check and its follow-up.
	if _, err := owner.acquireCommand(ctx, commandOptions{inbox: key.inbox(), view: &key}); err != nil {
		return provider.ChangeSignal{}, nil, err
	}
	request.Check = true
	signal, err := owner.providerWait(ctx, request)
	owner.mu.Lock()
	var handoff *SyncHandoff
	if _, retained := owner.views[key]; err == nil && retained && !owner.closed {
		owner.nextHandoff++
		handoff = &SyncHandoff{owner: owner, key: key, id: owner.nextHandoff}
		owner.pendingHandoff = handoff
	}
	owner.active = false
	owner.signalLocked()
	owner.mu.Unlock()
	return signal, handoff, err
}

func (owner *Owner) registerWait(key providerViewKey) error {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.closed {
		return provider.ErrClosed
	}
	if !owner.registryOK {
		return provider.ErrInvalid
	}
	if _, enabled := owner.views[key]; !enabled {
		return provider.ErrInvalid
	}
	if _, present := owner.waiters[key]; present {
		if _, turn := owner.turns[key]; turn {
			// The wait takes over the registration its AwaitWaitTurn made.
			delete(owner.turns, key)
			return nil
		}
		return provider.ErrInvalid
	}
	owner.waiters[key] = struct{}{}
	owner.signalLocked()
	return nil
}

// AwaitWaitTurn parks a caught-up view's sync worker until a WaitForChange
// for the view would be granted at once, holding the view's place in the wait
// rotation meanwhile, exactly as a waiting WaitForChange does. It exists for
// memory: one IDLE at a time rotates over an account's folders, so most of an
// idle account's workers wait for their turn, and a worker waiting here, near
// the top of its stack, lets the runtime shrink its stack to a quarter of
// what it needs inside WaitForChange.
//
// The worker then calls WaitForChange for the view, which takes the place
// over, and calls the returned release after it (or instead of it): release
// drops a place that no WaitForChange took. An error leaves nothing
// registered; WaitForChange still decides the wait as before.
func (owner *Owner) AwaitWaitTurn(ctx context.Context, mailbox provider.MailboxRef) (func(), error) {
	if owner == nil || ctx == nil || mailbox.Logical != owner.logical || mailbox.Validate() != nil {
		return nil, provider.ErrInvalid
	}
	key := providerViewKeyFor(mailbox)
	if err := owner.registerWait(key); err != nil {
		return nil, err
	}
	owner.mu.Lock()
	owner.turns[key] = struct{}{}
	owner.mu.Unlock()
	release := func() { owner.releaseTurn(key) }
	for {
		owner.mu.Lock()
		if _, held := owner.turns[key]; !held {
			// Nothing else takes a turn over; this only guards misuse.
			owner.mu.Unlock()
			return nil, provider.ErrInvalid
		}
		var err error
		if owner.closed {
			err = provider.ErrClosed
		} else if _, enabled := owner.views[key]; !enabled {
			err = context.Canceled
		} else if ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			owner.mu.Unlock()
			release()
			return nil, err
		}
		continuing, lapse := owner.continuationWaitLocked(time.Now())
		if !owner.active && owner.pendingHandoff == nil && len(owner.commands) == 0 && !continuing && owner.nextWaitLocked() == key {
			granted := key
			owner.grantedTurn = &granted
			owner.mu.Unlock()
			return release, nil
		}
		changed := owner.changed
		owner.mu.Unlock()
		var lapsed <-chan time.Time
		var timer *time.Timer
		if continuing {
			timer = time.NewTimer(lapse)
			lapsed = timer.C
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-lapsed:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// releaseTurn drops a place AwaitWaitTurn registered, unless a WaitForChange
// took it over.
func (owner *Owner) releaseTurn(key providerViewKey) {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if _, held := owner.turns[key]; !held {
		return
	}
	delete(owner.turns, key)
	if owner.activeWait == nil || *owner.activeWait != key {
		delete(owner.waiters, key)
	}
	if owner.grantedTurn != nil && *owner.grantedTurn == key {
		owner.grantedTurn = nil
	}
	owner.signalLocked()
}

func (owner *Owner) acquireWait(ctx context.Context, key providerViewKey) (func(bool) *SyncHandoff, uint64, error) {
	for {
		owner.mu.Lock()
		if owner.closed {
			owner.mu.Unlock()
			return nil, 0, provider.ErrClosed
		}
		if _, enabled := owner.views[key]; !enabled {
			owner.mu.Unlock()
			return nil, 0, context.Canceled
		}
		if ctx.Err() != nil {
			owner.mu.Unlock()
			return nil, 0, ctx.Err()
		}
		continuing, lapse := owner.continuationWaitLocked(time.Now())
		if !owner.active && owner.pendingHandoff == nil && len(owner.commands) == 0 && !continuing && owner.nextWaitLocked() == key {
			owner.active = true
			active := key
			owner.activeWait = &active
			owner.grantedTurn = nil
			owner.lastGranted = key
			owner.hasLastGrant = true
			if !key.inbox() {
				owner.lastRotated, owner.hasLastRotated = key, true
			}
			generation := owner.preemptGeneration
			owner.signalLocked()
			owner.mu.Unlock()
			return func(completed bool) *SyncHandoff { return owner.releaseWait(key, completed) }, generation, nil
		}
		changed := owner.changed
		owner.mu.Unlock()
		var lapsed <-chan time.Time
		var timer *time.Timer
		if continuing {
			timer = time.NewTimer(lapse)
			lapsed = timer.C
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-lapsed:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
	}
}

func (owner *Owner) releaseWait(key providerViewKey, completed bool) *SyncHandoff {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.activeWait != nil && *owner.activeWait == key {
		owner.activeWait = nil
		owner.waitCancel = nil
		owner.active = false
	}
	delete(owner.waiters, key)
	var handoff *SyncHandoff
	if completed && !owner.closed {
		if _, enabled := owner.views[key]; enabled {
			owner.nextHandoff++
			handoff = &SyncHandoff{owner: owner, key: key, id: owner.nextHandoff}
			owner.pendingHandoff = handoff
		}
	}
	owner.signalLocked()
	return handoff
}

func (owner *Owner) removeWait(key providerViewKey) {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.activeWait == nil || *owner.activeWait != key {
		delete(owner.waiters, key)
	}
	if owner.grantedTurn != nil && *owner.grantedTurn == key {
		owner.grantedTurn = nil
	}
	owner.signalLocked()
}

func (owner *Owner) acquireCommand(ctx context.Context, options commandOptions) (func(), error) {
	if owner == nil || ctx == nil {
		return nil, provider.ErrInvalid
	}
	mutation, preempt, handoff := options.mutation, options.preempt, options.handoff
	owner.mu.Lock()
	if owner.closed {
		owner.mu.Unlock()
		return nil, provider.ErrClosed
	}
	if handoff != nil && (handoff.owner != owner || owner.pendingHandoff == nil || owner.pendingHandoff.id != handoff.id || owner.pendingHandoff.key != handoff.key) {
		owner.mu.Unlock()
		return nil, provider.ErrInvalid
	}
	if len(owner.commands) == maximumPendingCommands {
		owner.mu.Unlock()
		return nil, provider.ErrInvalid
	}
	owner.nextTicket++
	ticket := &commandTicket{id: owner.nextTicket, mutation: mutation, recovery: options.recovery, background: options.background && !mutation && !options.recovery, inbox: options.inbox && !mutation, view: options.view}
	if ticket.background {
		ticket.inbox, ticket.queuedAt = false, time.Now()
	}
	if handoff != nil {
		ticket.handoffID = handoff.id
	}
	owner.commands = append(owner.commands, ticket)
	if preempt {
		owner.preemptGeneration++
	}
	cancel := context.CancelFunc(nil)
	if preempt {
		cancel = owner.waitCancel
	}
	owner.signalLocked()
	owner.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	for {
		owner.mu.Lock()
		if owner.closed {
			owner.removeCommandLocked(ticket, true)
			owner.mu.Unlock()
			return nil, provider.ErrClosed
		}
		if ctx.Err() != nil {
			owner.removeCommandLocked(ticket, true)
			owner.mu.Unlock()
			return nil, ctx.Err()
		}
		if ticket.handoffID != 0 && (owner.pendingHandoff == nil || owner.pendingHandoff.id != ticket.handoffID) {
			owner.removeCommandLocked(ticket, false)
			owner.mu.Unlock()
			return nil, context.Canceled
		}
		if !owner.active && owner.nextCommandLocked() == ticket {
			owner.removeCommandLocked(ticket, false)
			if owner.pendingHandoff != nil && ticket.handoffID == owner.pendingHandoff.id {
				owner.pendingHandoff = nil
			}
			if !ticket.mutation && !ticket.background {
				owner.lastSyncInbox = ticket.inbox
			}
			if ticket.view != nil {
				delete(owner.continuations, *ticket.view)
			}
			owner.active = true
			owner.signalLocked()
			owner.mu.Unlock()
			return owner.releaseCommand, nil
		}
		changed := owner.changed
		owner.mu.Unlock()
		select {
		case <-ctx.Done():
			owner.mu.Lock()
			owner.removeCommandLocked(ticket, true)
			owner.mu.Unlock()
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (owner *Owner) releaseCommand() {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	owner.active = false
	owner.signalLocked()
}

func (owner *Owner) nextCommandLocked() *commandTicket {
	for _, ticket := range owner.commands {
		if ticket.mutation {
			return ticket
		}
	}
	// Recovery goes next, ahead of a pending handoff and of INBOX's turn:
	// its caller holds a view's sync worker, which the handoff's follow-up
	// needs. It takes the lane one page at a time, so other commands are
	// still served between its pages.
	for _, ticket := range owner.commands {
		if ticket.recovery {
			return ticket
		}
	}
	if owner.pendingHandoff != nil {
		for _, ticket := range owner.commands {
			if ticket.handoffID == owner.pendingHandoff.id {
				return ticket
			}
		}
		return nil
	}
	// A background command goes after every sync command, unless it has
	// waited backgroundAging (see there).
	var background *commandTicket
	for _, ticket := range owner.commands {
		if ticket.background {
			if time.Since(ticket.queuedAt) >= backgroundAging {
				return ticket
			}
			if background == nil {
				background = ticket
			}
		}
	}
	if !owner.lastSyncInbox {
		for _, ticket := range owner.commands {
			if ticket.inbox {
				return ticket
			}
		}
	}
	for _, ticket := range owner.commands {
		if !ticket.background {
			return ticket
		}
	}
	return background
}

func (owner *Owner) removeCommandLocked(ticket *commandTicket, abandon bool) {
	for index, candidate := range owner.commands {
		if candidate != ticket {
			continue
		}
		copy(owner.commands[index:], owner.commands[index+1:])
		owner.commands[len(owner.commands)-1] = nil
		owner.commands = owner.commands[:len(owner.commands)-1]
		if abandon && owner.pendingHandoff != nil && ticket.handoffID == owner.pendingHandoff.id {
			owner.pendingHandoff = nil
		}
		owner.signalLocked()
		return
	}
}

// AbandonSync releases an exact completed-wait handoff when its worker is
// canceled or retired before the follow-up command can enter the provider
// lane. Stale, foreign, and already-consumed tokens are harmless no-ops.
func (owner *Owner) AbandonSync(handoff *SyncHandoff) {
	if owner == nil || handoff == nil || handoff.owner != owner {
		return
	}
	owner.mu.Lock()
	if owner.pendingHandoff != nil && owner.pendingHandoff.id == handoff.id && owner.pendingHandoff.key == handoff.key {
		owner.pendingHandoff = nil
		owner.signalLocked()
	}
	owner.mu.Unlock()
}

func (owner *Owner) nextWaitLocked() providerViewKey {
	if turn := owner.grantedTurn; turn != nil {
		_, waiting := owner.waiters[*turn]
		_, enabled := owner.views[*turn]
		if waiting && enabled {
			return *turn
		}
	}
	keys := make([]providerViewKey, 0, len(owner.waiters))
	for key := range owner.waiters {
		if _, enabled := owner.views[key]; enabled {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return providerViewKey{}
	}
	sort.Slice(keys, func(left, right int) bool { return keys[left].before(keys[right]) })
	// New mail arrives in INBOX. With one IDLE at a time per account, a plain
	// rotation over six folders left INBOX unwatched for up to five waits, so
	// new mail took minutes. INBOX now takes every other turn while it waits;
	// the other views still rotate fairly behind it, so none starves.
	others := keys[:0:0]
	var inbox *providerViewKey
	for index, key := range keys {
		if key.inbox() {
			if inbox == nil {
				inbox = &keys[index]
			}
			continue
		}
		others = append(others, key)
	}
	if inbox != nil && (len(others) == 0 || !owner.hasLastGrant || !owner.lastGranted.inbox()) {
		return *inbox
	}
	if !owner.hasLastRotated {
		return others[0]
	}
	for _, key := range others {
		if owner.lastRotated.before(key) {
			return key
		}
	}
	return others[0]
}

func (owner *Owner) signalLocked() {
	close(owner.changed)
	owner.changed = make(chan struct{})
}

// Close is idempotent and prevents any new command before closing Task 4.
func (owner *Owner) Close() error {
	if owner == nil {
		return nil
	}
	owner.mu.Lock()
	if owner.closed {
		owner.mu.Unlock()
		return nil
	}
	owner.closed = true
	owner.preemptGeneration++
	cancel := owner.waitCancel
	owner.signalLocked()
	owner.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	for {
		owner.mu.Lock()
		if !owner.active {
			owner.active = true
			owner.signalLocked()
			owner.mu.Unlock()
			break
		}
		changed := owner.changed
		owner.mu.Unlock()
		<-changed
	}
	err := owner.session.Close()
	owner.releaseCommand()
	return err
}
