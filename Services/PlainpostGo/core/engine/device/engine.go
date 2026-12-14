// Package device is the apps' mail sync engine (Spec A phase 4, decision 1): one user's registered accounts,
// synced through core/provider's ProviderSession into the core store (core/store/sqlite), with the import Swift's
// IMAPSyncService does today (decision 9: identity, threading, classification, preview and body text, verification
// mail, Direct rules, new-mail alerts) and the durable change log (decision 10).
//
// It is not the Sync Node's runtime (internal/node/sync): that one is tied to Postgres, signed journals and
// revisioned publications. The two share the provider's sync planning and the pure import functions, and nothing
// else (decision 1). The Node's pure lane files (session/owner.go, sync/{publication,quiesce,inbox_lane,
// projection_bounds}.go) stay where they are: the device needs none of them (owner.go serializes a Node logical
// mailbox's provider views, the next three are methods of the Node Runtime, and projection_bounds clamps to
// Postgres JSONB bounds); one account here is one serialized pass on one session.
//
// Scheduling (decision 18): the host asks for passes (SyncNow, HistoricalSync, RunFor); the Mac writer also keeps
// an IDLE watch on each account's INBOX (Idle). Checkpoint stops everything within a second: every page commits
// atomically with its cursor, so stopping between or inside pages loses nothing.
package device

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// DefaultAlertWindow is Swift's newMailNotificationWindow on the Mac: an Inbox arrival raises NewMail only within
// this long of its INTERNALDATE.
const DefaultAlertWindow = 15 * time.Minute

// DefaultPageSize is how many messages one sync page reads (Swift's batch size).
const DefaultPageSize = 50

// SyncState is one account's sync progress (the SyncState event).
type SyncState struct {
	AccountID string
	// Mailbox is the mailbox being synced ("" for the account as a whole).
	Mailbox string
	// Phase: connecting, syncing, historical, idle, done, failed.
	Phase     string
	Completed int
	Total     int
	Error     string
}

// Events is how the engine tells the host. Each callback must not block.
type Events struct {
	SyncState      func(SyncState)
	MailboxChanged func(accountID, mailboxPath string, seq int64)
	NewMail        func(accountID string, ids, suppressed []string)
	Log            func(message string)
	// PassEnded is told after an account's sync pass ended (its rule moves and seen pushes queued): Auto Done looks at
	// what it brought (Auto Done in the core, decision 2).
	PassEnded func(accountID string)
	// CalendarMail is the outbox's outcome hook for a calendar message (outbox.go, P7-e1): called once its row
	// ended (sent, failed, cancelled, uncertain), after the row's commit.
	CalendarMail func(PreparedMIMEOutcome)
	// Fault hears a panic the engine contained (FFI-1, ENG-5): an IDLE session, a journal row, a sync page or a
	// background job that panicked fails alone, and the host gets a CoreFault. Nil: a log line.
	Fault safego.Fault
}

// SessionOpener opens a provider session for a registered account with its IMAP credential (a password, or an
// access token with xoauth2). The default derives the SessionConfig from the account (sessionConfig) and calls
// provider.OpenWithCredential.
type SessionOpener func(ctx context.Context, account accounts.Account, credential string, xoauth2 bool) (provider.ProviderSession, error)

// Config is the engine's wiring.
type Config struct {
	Store    *sqlite.DB
	Accounts *accounts.Engine
	Events   Events
	// AlertWindow defaults to DefaultAlertWindow; the iPhone widens it (its background refresh runs hours apart).
	AlertWindow time.Duration
	PageSize    uint16
	Now         func() time.Time
	OpenSession SessionOpener
	// IdleRetry is the first wait before an IDLE watch that failed opens again (doubling to 5 minutes).
	IdleRetry time.Duration
	// ActionSessionIdle is how long an action's session stays signed in for the account's next action
	// (session_reuse.go). Zero: DefaultActionSessionIdle; negative: every action opens its own.
	ActionSessionIdle time.Duration
	// CalendarFence is the calendar's pre-send check of one queued calendar message (outbox.go, P7-e1):
	// ErrCalendarSuperseded cancels it, any other error retries it later; nil lets it go.
	CalendarFence func(ctx context.Context, submissionID, accountID string) error
	// CalendarParts is the calendar's import hook (P7-i1, decision 10): after each sync page's commit, every message it
	// imported with its calendar leaves (none included), so the calendar describes them and ingests the invitations.
	// It runs on the sync pass and must not reach the network.
	CalendarParts func(ctx context.Context, accountID string, messages []CalendarPartsMessage)
	// MessagesErased hears the messages a commit erased (soft-deleted: a sync's expunge or UIDVALIDITY change, a
	// confirmed delete), after the commit: the calendar forgets their invitations (P7-i1).
	MessagesErased func(ctx context.Context, accountID string, ids []string)
	// TrustAnchorsDER are a test SMTP server's roots the calendar mail's sends trust (the ffi passes them only with
	// Config.allowTestAnchors).
	TrustAnchorsDER [][]byte
	// FollowUps is the follow-up check (core-account-registry design §3.1, CR-11): after each account's pass that
	// committed, the job runner completes the account's directFollowUp jobs a synced reply answered
	// (jobs.Runner.CheckFollowUps), before their due time can alert. It must not reach the network. Nil: none.
	FollowUps func(ctx context.Context, accountID string)
}

// Engine syncs the registered accounts.
type Engine struct {
	cfg Config

	mu      sync.Mutex
	locks   map[string]*lane
	active  map[int64]context.CancelFunc
	nextRun int64
	idleOn  bool
	watchMu sync.Mutex
	idle    map[string]context.CancelFunc
	closed  bool
	// passes counts the runs a Checkpoint stops and waits for (sync passes, IDLE watches, journal jobs); commits
	// counts the user's commits (sends, actions, draft sync), which a Checkpoint leaves running. Close waits for
	// both. Not WaitGroups: a WaitGroup panics when an Add races a Wait that is about to return (R4 go-core 1),
	// and begin keeps adding while a Checkpoint waits.
	passes   runGroup
	commits  runGroup
	lifetime context.Context
	stop     context.CancelFunc

	// threadBackfills are the accounts whose X-GM-THRID backfill job runs (thread_backfill.go).
	threadBackfills map[string]bool

	// The mutation journal's runner (journal.go, P4-d2).
	journalKick    chan struct{}
	journalOn      bool
	journalPaused  bool
	journalRunning sync.WaitGroup

	// poison counts the messages whose import panicked (guard.go).
	poison poisonCounts

	// parked are the action sessions kept for their account's next action (session_reuse.go).
	sessionMu sync.Mutex
	parked    map[string]*parkedSession

	// health is each account's sync health as last recorded (health.go); retries the quiet retries scheduled.
	health  map[string]sqlite.SyncHealthRecord
	retries map[string]*retryEntry
	// forgotten are the accounts ForgetAccount dropped, until their next pass takes the lane.
	forgotten map[string]bool
	// continuations are the mailboxes a user pass deferred, per account whose background continuation runs
	// (lane.go); continuing counts those runs.
	continuations map[string][]string
	continuing    runGroup
}

// ErrClosed: the engine was closed.
var ErrClosed = errors.New("device sync: closed")

// ErrCheckpointed: a pass stopped because the host suspended the core (Checkpoint).
var ErrCheckpointed = errors.New("device sync: stopped for a checkpoint")

// New returns an engine. It starts nothing until asked.
func New(cfg Config) *Engine {
	if cfg.AlertWindow <= 0 {
		cfg.AlertWindow = DefaultAlertWindow
	}
	if cfg.PageSize == 0 {
		cfg.PageSize = DefaultPageSize
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.OpenSession == nil {
		cfg.OpenSession = openSession
	}
	if cfg.IdleRetry <= 0 {
		cfg.IdleRetry = 30 * time.Second
	}
	lifetime, stop := context.WithCancel(safego.WithFault(context.Background(), cfg.Events.Fault))
	return &Engine{cfg: cfg, locks: map[string]*lane{}, active: map[int64]context.CancelFunc{},
		idle: map[string]context.CancelFunc{}, lifetime: lifetime, stop: stop, journalKick: make(chan struct{}, 1),
		health: map[string]sqlite.SyncHealthRecord{}, retries: map[string]*retryEntry{}, forgotten: map[string]bool{}, continuations: map[string][]string{}}
}

// runGroup counts running work. Unlike a sync.WaitGroup it may be added to while someone waits: idle returns a
// channel closed the next time the count is zero, and a new one is made when it leaves zero.
type runGroup struct {
	mu   sync.Mutex
	n    int
	zero chan struct{}
}

func (g *runGroup) add() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.n == 0 || g.zero == nil {
		g.zero = make(chan struct{})
	}
	g.n++
}

func (g *runGroup) done() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n--
	if g.n < 0 {
		panic("device: runGroup.done without add")
	}
	if g.n == 0 {
		close(g.zero)
	}
}

// idle is closed once the count is zero (at once when it is zero now).
func (g *runGroup) idle() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.n == 0 {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return g.zero
}

func (g *runGroup) wait() { <-g.idle() }

// begin registers a running pass (a sync pass or a journal job): its context ends with ctx, Checkpoint or Close.
func (e *Engine) begin(ctx context.Context) (context.Context, func(), error) {
	return e.beginRun(ctx, true)
}

// beginCommit registers a user's commit (SendDraft, DeliverApprovedSend, PerformAction, SyncDraftToServer): its
// context ends with ctx or Close, never with a Checkpoint. Cancelling a send mid-DATA would make it uncertain, an
// approved one failed for good, and an archive half done (R4 go-core 2); the SMTP and IMAP command timeouts bound
// these already, and decision 18 asks only that passes and IDLE stop within the second.
func (e *Engine) beginCommit(ctx context.Context) (context.Context, func(), error) {
	return e.beginRun(ctx, false)
}

func (e *Engine) beginRun(ctx context.Context, checkpointed bool) (context.Context, func(), error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, nil, ErrClosed
	}
	// The run's work reports the panics it contains (a provider's per-message parse) as this engine's faults.
	run, cancel := context.WithCancelCause(safego.WithFault(ctx, e.cfg.Events.Fault))
	stopLifetime := context.AfterFunc(e.lifetime, func() { cancel(ErrClosed) })
	group := &e.commits
	var id int64
	if checkpointed {
		group = &e.passes
		e.nextRun++
		id = e.nextRun
		e.active[id] = func() { cancel(ErrCheckpointed) }
	}
	group.add()
	return run, func() {
		stopLifetime()
		cancel(nil)
		if checkpointed {
			e.mu.Lock()
			delete(e.active, id)
			e.mu.Unlock()
		}
		group.done()
	}, nil
}

// Checkpoint is lifecycle(suspending): it stops IDLE, the journal and every running pass, and returns once they
// have stopped or wait has passed. Each committed page already holds its cursor, so nothing is left half written.
// IDLE and the journal stay off until Resume. The user's commits (beginCommit) go on: they aren't stopped or
// waited for.
func (e *Engine) Checkpoint(wait time.Duration) bool {
	e.Suspend()
	return e.WaitPasses(wait)
}

// Suspend is Checkpoint without the wait: it stops IDLE, the journal and every running pass, and returns at once.
func (e *Engine) Suspend() {
	// The host is suspending the core: a signed-in session kept for the next action would only go stale.
	defer e.closeParkedSessions()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.journalPaused = true
	for _, cancel := range e.active {
		cancel()
	}
	for id, cancel := range e.idle {
		cancel()
		delete(e.idle, id)
	}
}

// WaitPasses waits up to wait for no pass (or IDLE watch, or journal job) to be running; false when wait passed
// first. Commits don't count.
func (e *Engine) WaitPasses(wait time.Duration) bool {
	idle := e.passes.idle()
	select {
	case <-idle:
		return true
	default:
	}
	if wait <= 0 {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-idle:
		return true
	case <-timer.C:
		return false
	}
}

// Close stops everything and waits for it.
func (e *Engine) Close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	e.idleOn = false
	for id, cancel := range e.idle {
		cancel()
		delete(e.idle, id)
	}
	e.mu.Unlock()
	e.stopRetries()
	e.stop()
	e.continuing.wait()
	e.passes.wait()
	e.commits.wait()
	e.journalRunning.Wait()
	e.closeParkedSessions()
}

func (e *Engine) emitState(state SyncState) {
	if e.cfg.Events.SyncState != nil {
		e.cfg.Events.SyncState(state)
	}
}

// fault reports a panic the engine contained: the host's CoreFault, and a log line naming the unit it failed.
func (e *Engine) fault(panicErr *safego.PanicError) {
	e.log("device sync: contained a panic: " + panicErr.Error())
	safego.Deliver(e.cfg.Events.Fault, panicErr)
}

func (e *Engine) log(message string) {
	if e.cfg.Events.Log != nil {
		e.cfg.Events.Log(message)
	}
}
