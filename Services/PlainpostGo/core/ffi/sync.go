package ffi

import (
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/actions"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/engine/jobs"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	providerfailure "github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The core's store and the device sync engine (phase 4, P4-c): a writer opens core-mail.sqlite at open and syncs
// the registered accounts into it; a reader opens it read-only once it exists.

// checkpointWait is how long lifecycle(suspending) waits for running passes to stop (Spec A5: within a second).
const checkpointWait = time.Second

type syncDeps struct {
	// swap guards store and engine: every request that uses them holds it shared (useStore), and ResetStore
	// holds it exclusively while it swaps both for a new file's.
	swap   sync.RWMutex
	mu     sync.Mutex
	store  *sqlite.DB
	engine *device.Engine
	// router is the writer's MailIntentRouter over store and engine (submit_intents.go, P6-r1), made with them.
	router *router.Router
	// actions is the writer's action executor over store, router and engine (submit_actions.go, agent-actions slice
	// 5), made with the router; actionKey is its confirmation key, made once for the core's life.
	actions   *actions.Executor
	actionKey []byte
	// jobs is the writer's local job runner over store and engine (submit_jobs.go, P6-j), made with them.
	jobs *jobs.Runner
	// openedAt is when Open first opened the writer's store: the router's restart recovery cutoff (decision 4).
	openedAt time.Time
	reset    bool
	// reads are the read calls' read-only connections (reads.go, P4-e1), guarded by mu.
	reads readDeps
	// readSubmits are a writer's running read submits (P5-r0a, decision 3): ResetStore cancels them before it takes
	// swap, so a long search never holds a reset, nor the reads queued behind it. Guarded by mu.
	readSubmits map[*readSubmit]struct{}
	// resetGate is open (non-nil) from when a ResetStore cancels the read submits until it lets go of swap, and
	// closed then: a writer's read that would start meanwhile waits for it, so it neither runs on the old file nor
	// slips in ahead of the reset. resetters counts the resets sharing it. Guarded by mu.
	resetGate chan struct{}
	resetters int
	// imapFixtures are DebugStartIMAPFixture servers, closed with the core.
	imapFixtures []interface{ Close() error }
	// live is engine, readable without swap (FFI-5): pp_core_lifecycle signals it without waiting behind a
	// ResetStore or CarryOverHeld that holds or waits for swap. startEngine stores it; a reset clears it while the
	// file is swapped. lifecycleMu orders a lifecycle's signal against startEngine's, and suspended is the last
	// lifecycle's word (suspending/terminating until a foreground), which an engine a reset starts takes on.
	live        atomic.Pointer[device.Engine]
	lifecycleMu sync.Mutex
	suspended   bool
	// registry is store, readable without swap: the account engine's registry (accounts_registry.go) writes through
	// it from requests that may hold swap already. startEngine stores it; a swap clears it with live.
	registry atomic.Pointer[sqlite.DB]
}

// The cores of this process that share a data directory (R5). Apple's SQLite (the apps', not Homebrew's), once the
// process has used the Security framework (any TLS sign-in does), fails every later I/O on a connection whose file
// was renamed with SQLITE_IOERR_VNODE (extended code 6922, "disk I/O error"). Another connection of the process
// that opens the renamed file shares that state and fails the same way: the carry-over's ATTACH of the held or
// aside file, which then stays (carryOverPending) while a reader core idles on it. So before a writer moves the file
// (ResetStore, or an Open that starts it over) every other core on the directory lets go of it, and its reads
// wait for the new file (releaseDirCores). A reader in another process doesn't share that state: it reopens when a
// read fails on a file the writer replaced (retryOnReplacedFile).
var dirCores = struct {
	mu    sync.Mutex
	byDir map[string]map[*core]struct{}
}{byDir: map[string]map[*core]struct{}{}}

// dirKey names a data directory the same way however a config spells it.
func dirKey(dataDir string) string {
	key, err := filepath.Abs(dataDir)
	if err != nil {
		key = filepath.Clean(dataDir)
	}
	if resolved, err := filepath.EvalSymlinks(key); err == nil {
		key = resolved
	}
	return key
}

// joinDir registers c on its data directory, until leaveDir.
func (c *core) joinDir() {
	key := dirKey(c.config.DataDir)
	dirCores.mu.Lock()
	defer dirCores.mu.Unlock()
	if dirCores.byDir[key] == nil {
		dirCores.byDir[key] = map[*core]struct{}{}
	}
	dirCores.byDir[key][c] = struct{}{}
}

func (c *core) leaveDir() {
	key := dirKey(c.config.DataDir)
	dirCores.mu.Lock()
	defer dirCores.mu.Unlock()
	delete(dirCores.byDir[key], c)
	if len(dirCores.byDir[key]) == 0 {
		delete(dirCores.byDir, key)
	}
}

// releaseDirCores makes every reader core on c's data directory let go of the store file before c moves it: each
// cancels its read submits, waits for its running reads (as a writer's own ResetStore does, beginReset and swap)
// and closes its read-only connections; reads that would start meanwhile wait. The caller calls resume once the
// new file is in place (or the move failed); they reopen it on their next read.
func (c *core) releaseDirCores() (resume func()) {
	key := dirKey(c.config.DataDir)
	dirCores.mu.Lock()
	var others []*core
	for other := range dirCores.byDir[key] {
		// Only reader cores: a second writer on the directory fails its open (the writer lock).
		if other != c && other.config.Role == api.CoreRoleReader {
			others = append(others, other)
		}
	}
	dirCores.mu.Unlock()
	var resumes []func()
	for _, other := range others {
		end := other.beginReset()
		other.sync.swap.Lock()
		other.closeReads()
		resumes = append(resumes, func() {
			end()
			other.sync.swap.Unlock()
		})
	}
	return func() {
		for _, resume := range resumes {
			resume()
		}
	}
}

// retryOnReplacedFile reports that a read on db failed because the writer replaced the file under it (Apple's
// SQLite answers SQLITE_IOERR_VNODE on a renamed file; a reader in another process isn't told before it reads):
// db is retired, so the caller's next readStore opens the current file, and reads once more.
func (c *core) retryOnReplacedFile(db *sqlite.DB) bool {
	c.sync.mu.Lock()
	defer c.sync.mu.Unlock()
	h := c.sync.reads.db
	if h == nil || h.db != db {
		return false // already retired by another read, or by a reset: the next readStore opens the file again
	}
	current, err := os.Stat(filepath.Join(c.config.DataDir, store.FileName))
	if err == nil && os.SameFile(current, c.sync.reads.file) {
		return false
	}
	h.retire()
	c.sync.reads = readDeps{}
	c.calendarReopen() // P7-a1: the reader's calendar handle follows the new file.
	return true
}

// openStore opens the core's store and the sync engine on a writer. A reader opens nothing here: its read calls
// open the file read-only on first use, and retry while it doesn't exist yet (readStore).
func (c *core) openStore() error {
	if c.config.Role == api.CoreRoleReader {
		// Opens it now when the writer already made it (and waits while another core moves it, releaseDirCores).
		if _, hold, err := c.holdStoreForRead(c.ctx, false); err == nil {
			if _, release, err := c.readStore(c.ctx); err == nil {
				release()
			}
			hold()
		}
		return nil
	}
	// This open may start the file over (another version, a file it can't read, Config.resetStore): the other
	// cores on the directory let go of it first.
	resume := c.releaseDirCores()
	defer resume()
	var db *sqlite.DB
	var err error
	resetAtOpen := c.config.ResetStore != nil && *c.config.ResetStore
	if resetAtOpen {
		db, err = sqlite.OpenWriterReset(c.ctx, c.config.DataDir)
	} else {
		db, err = sqlite.Open(c.ctx, c.config.DataDir, store.Writer)
	}
	if err != nil {
		return err
	}
	if resetAtOpen || db.WasReset() {
		// P7-a1, decision 6: core-calendar.sqlite follows, before any calendar loop starts — after Config.resetStore,
		// and after an open that started the file over itself (another schema version, a file it couldn't read):
		// either way the store has a new epoch.
		c.calendarResetAtOpen(c.ctx, db.Epoch())
	}
	c.sync.reset = db.WasReset()
	c.startEngine(db)
	return nil
}

// startEngine makes db the writer's store and starts a sync engine on it (the rules are the store's, CR-9). The caller
// holds swap exclusively, or is Open.
func (c *core) startEngine(db *sqlite.DB) {
	c.sync.store = db
	c.sync.registry.Store(db)
	window := device.DefaultAlertWindow
	if v := c.config.NewMailWindowSeconds; v != nil {
		window = time.Duration(*v) * time.Second
	}
	var calendarAnchors [][]byte
	if c.config.AllowTestAnchors != nil && *c.config.AllowTestAnchors {
		calendarAnchors = jobsTestAnchors
	}
	c.sync.engine = device.New(device.Config{Store: db, Accounts: c.accounts, AlertWindow: window,
		// P7-e1: the device calendar's iMIP messages in the outbox (calendar_direct.go).
		CalendarFence: c.directCalendarFence, TrustAnchorsDER: calendarAnchors,
		// P7-i1: the calendar-parts hook and message erasure (calendar_ingest.go).
		CalendarParts: c.directCalendarParts, MessagesErased: c.directMessagesErased,
		// CR-11: a synced reply completes its Direct follow-up (submit_device_jobs.go).
		FollowUps: c.followUpCheck,
		Events: device.Events{
			CalendarMail: c.directCalendarMail,
			SyncState:    c.emitSyncState,
			MailboxChanged: func(accountID, mailbox string, seq int64) {
				c.emitMailboxChanged(accountID, mailbox, seq)
				// New mail may be a reply that wakes a local snooze (P6-d1g): the jobs loop looks at once.
				c.jobs.nudge.Notify()
			},
			NewMail: func(accountID string, ids, suppressed []string) {
				c.emit(api.CoreEvent{NewMail: &api.NewMail{AccountID: accountID, Ids: nonNil(ids), Suppressed: nonNil(suppressed)}})
			},
			Log: func(message string) { c.log(api.LogEventLevelInfo, message, "") },
			PassEnded: func(account string) {
				c.nudgeAutoDone()                  // Auto Done looks at what the pass brought
				c.remindersChanged(false, account) // a reply may end a follow-up
			},
			Fault: c.backgroundFault, // FFI-1: an IDLE session, a journal row or a sync page that panics fails alone
		}})
	if c.config.SyncIdle != nil && *c.config.SyncIdle {
		c.sync.engine.SetIdle(true)
	}
	// Lifecycle reaches the new engine from here on; one that suspended the core meanwhile suspends it too.
	c.sync.lifecycleMu.Lock()
	c.sync.live.Store(c.sync.engine)
	if c.sync.suspended {
		c.sync.engine.Suspend()
	}
	c.sync.lifecycleMu.Unlock()
	c.startJournal()    // P4-d2: the mail job runner resumes what a crash left.
	c.startRuleRuns(db) // #82: existing-mail runs a crash left part done, and held Node requests' window ends.
	c.startRouter()     // P6-r1: the MailIntentRouter, after restart recovery.
	c.startJobs()       // P6-j: the local job runner, on the core's wake loops.
	// P7-e1: the Direct calendar follows the new outbox, and resumes a file that exists (queued mail, pending steps).
	c.startDirectCalendar(c.sync.engine)
	// P5-f: Sync Node mail an older build mirrored without search documents gets them, once per file.
	if scheduled, err := db.ScheduleSearchBackfill(c.ctx); err != nil {
		c.log(api.LogEventLevelWarning, "search backfill: "+err.Error(), "")
	} else if scheduled {
		c.log(api.LogEventLevelInfo, "search backfill: messages without a search document, the repair pass runs", "")
	}
	// P5-S1: the search repair pass of an ImportPending copy (reads_search.go), and of the backfill above.
	c.startSearchRepair(db)
	// STO-5/6/9: the low-priority maintenance pass (store_corrupt.go).
	c.startStoreMaintenance(db)
	c.startBootstrapKeys(db) // #87: the account bootstrap manifest refresh (bootstrap_manifest.go)
	if kept, err := db.CarryOverFailed(); kept != "" {
		// STO-1: a moved-aside or held file given up on; its user content isn't in this store.
		c.log(api.LogEventLevelError, "core store: carry-over given up, kept "+filepath.Base(kept)+": "+err.Error(), "")
	}
}

// useStore holds the writer's store and engine for one request: ResetStore doesn't swap them meanwhile.
func (c *core) useStore() func() {
	c.sync.swap.RLock()
	return c.sync.swap.RUnlock
}

// readSubmit is one running read submit's cancel.
type readSubmit struct{ cancel context.CancelCauseFunc }

// holdStoreForRead is useStore for a read (P5-r0a; on a reader core since R5, releaseDirCores). It waits out a
// ResetStore that's about to swap the file, or is swapping it, rather than starting on the old one, and registers a submitted read so a ResetStore cancels it
// (with errStoreReset). It returns the read's context and the release the caller calls once the read is done; an
// error only when ctx ended while it waited.
func (c *core) holdStoreForRead(ctx context.Context, submitted bool) (context.Context, func(), error) {
	for {
		unlock := c.useStore()
		c.sync.mu.Lock()
		gate := c.sync.resetGate
		if gate == nil {
			var entry *readSubmit
			held := ctx
			if submitted {
				var cancel context.CancelCauseFunc
				held, cancel = context.WithCancelCause(ctx)
				entry = &readSubmit{cancel: cancel}
				if c.sync.readSubmits == nil {
					c.sync.readSubmits = map[*readSubmit]struct{}{}
				}
				c.sync.readSubmits[entry] = struct{}{}
			}
			c.sync.mu.Unlock()
			return held, func() {
				if entry != nil {
					c.sync.mu.Lock()
					delete(c.sync.readSubmits, entry)
					c.sync.mu.Unlock()
					entry.cancel(nil)
				}
				unlock()
			}, nil
		}
		// A reset is under way and this read took swap ahead of it: let go, so the reset swaps, and start after.
		c.sync.mu.Unlock()
		unlock()
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx, nil, ctx.Err()
		}
	}
}

// beginReset cancels the running read submits and opens the reset gate, before the caller takes swap
// exclusively. The caller calls the returned end, once, just before it lets go of swap.
func (c *core) beginReset() (end func()) {
	c.sync.mu.Lock()
	defer c.sync.mu.Unlock()
	if c.sync.resetGate == nil {
		c.sync.resetGate = make(chan struct{})
	}
	c.sync.resetters++
	for entry := range c.sync.readSubmits {
		entry.cancel(errStoreReset)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			c.sync.mu.Lock()
			defer c.sync.mu.Unlock()
			c.sync.resetters--
			if c.sync.resetters == 0 {
				close(c.sync.resetGate)
				c.sync.resetGate = nil
			}
		})
	}
}

// resetStore is ResetStore: first the calendar's half (P7-a1, decision 6: a bounded wait for its steps in flight;
// calendar_busy, with nothing changed, past it unless force), then it closes the sync engine (running passes, sends and actions end as at close), cancels
// the running read submits (they answer store_unavailable), holds the file aside and opens a new, empty one, then
// announces StoreReset. The held file's user content comes over at CarryOverHeld, once the host's own storage is
// ready. A failure to open the new file leaves the core without a store (requests answer forbidden) until it is
// opened again.
func (c *core) resetStore(ctx context.Context, force bool) api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, "ResetStore needs the writer core")
	}
	// Stop the engine before taking the lock: its runs end, so the requests holding the store return.
	c.sync.swap.RLock()
	old, oldJobs := c.sync.engine, c.sync.jobs
	c.sync.swap.RUnlock()
	if old == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
	}
	finishCalendar, err := c.calendarResetBegin(ctx, force)
	if err != nil {
		return calendarBusyResponse(err)
	}
	// P6-h0: the Node client's parts read the old store; they stop now and start again on the new one (after the
	// swap's lock is released: their build holds the store).
	c.suspendNodeClient("store")
	defer c.resumeNodeClient("store")
	old.Close()
	closeJobs(oldJobs) // P6-j: the old store's runner, after its engine (a pass in a send ends with it)
	// Then cancel the running read submits (decision 3): a long search would otherwise hold swap, and every read
	// queued behind the pending lock with it.
	endReset := c.beginReset()
	c.sync.swap.Lock()
	if c.sync.engine != old {
		finishCalendar("")
		endReset()
		c.sync.swap.Unlock()
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "another ResetStore ran meanwhile")
	}
	// Nothing holds the store now: close every connection to the file before it moves, the read-only ones too
	// (a connection left open across the rename would still use the old file's sidecars by name), and those of
	// the other cores on the directory (a reader core's: on Apple's SQLite it would fail CarryOverHeld's ATTACH,
	// see dirCores).
	_ = c.sync.store.Close()
	c.closeReads()
	resumeOthers := c.releaseDirCores()
	c.sync.live.Store(nil)
	c.sync.registry.Store(nil)
	c.sync.store, c.sync.engine, c.sync.router, c.sync.jobs, c.sync.actions = nil, nil, nil, nil, nil
	db, err := sqlite.OpenWriterReset(ctx, c.config.DataDir)
	if err == nil {
		c.startEngine(db)
		finishCalendar(db.Epoch())
	} else {
		finishCalendar("")
	}
	resumeOthers()
	endReset()
	c.sync.swap.Unlock()
	if err != nil {
		c.log(api.LogEventLevelError, "ResetStore: "+err.Error(), "")
		return errorResponse(api.CoreErrorCodeStoreUnavailable, err.Error())
	}
	c.persistAccounts(ctx) // CR-3: the new file keeps the accounts the engine serves
	c.emit(api.CoreEvent{StoreReset: &api.StoreReset{}})
	c.accountsChanged()
	pending, carryErr := db.CarryOverPending()
	if carryErr != nil {
		c.log(api.LogEventLevelWarning, "ResetStore: carry-over: "+carryErr.Error(), "")
	}
	return okResponse(api.Result{ResetStoreResult: &api.ResetStoreResult{Epoch: db.Epoch(), CarryOverPending: pending}})
}

// carryOverHeld is CarryOverHeld: with a held file beside the store, it stops the sync engine as resetStore does,
// copies the held files' user content into the open file (a held row wins), and starts the engine again on the
// same file (the journal resumes the intents that came over). The epoch stays; nothing is announced.
func (c *core) carryOverHeld(ctx context.Context) api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, "CarryOverHeld needs the writer core")
	}
	c.sync.swap.RLock()
	old, oldJobs, db := c.sync.engine, c.sync.jobs, c.sync.store
	c.sync.swap.RUnlock()
	if old == nil || db == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
	}
	held, err := sqlite.HeldFiles(db.Path())
	if err != nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, err.Error())
	}
	carried := 0
	if len(held) > 0 {
		c.suspendNodeClient("store") // P6-h0, as resetStore
		defer c.resumeNodeClient("store")
		old.Close()
		closeJobs(oldJobs) // P6-j: the old store's runner, after its engine
		// As ResetStore (FFI-5): the running read submits end (store_unavailable) rather than hold swap, and the
		// reads queued behind it, for as long as a long search or a Node search takes.
		endReset := c.beginReset()
		c.sync.swap.Lock()
		if c.sync.engine != old {
			endReset()
			c.sync.swap.Unlock()
			return errorResponse(api.CoreErrorCodeStoreUnavailable, "a ResetStore ran meanwhile")
		}
		c.sync.live.Store(nil)
		c.sync.registry.Store(nil)
		var carryErr error
		carried, carryErr = db.CarryOverHeld(ctx)
		c.startEngine(db)
		endReset()
		c.sync.swap.Unlock()
		c.persistAccounts(ctx) // CR-3: a held row won; the engine's newer registration goes back over it
		c.accountsChanged()
		if carryErr != nil {
			c.log(api.LogEventLevelWarning, "CarryOverHeld: "+carryErr.Error(), "")
		}
	}
	pending, _ := db.CarryOverPending()
	return okResponse(api.Result{CarryOverHeldResult: &api.CarryOverHeldResult{Carried: int64(carried), CarryOverPending: pending}})
}

// checkpoint is the Checkpoint request: lifecycle(suspending)'s stop, and a bounded wait for it.
func (c *core) checkpoint(request api.Checkpoint) api.ResponseEnvelope {
	release := c.useStore()
	engine := c.sync.engine
	release() // the wait needs no store: a ResetStore meanwhile doesn't wait for it
	c.sync.lifecycleMu.Lock()
	c.sync.suspended = true // as lifecycle(suspending): an engine a reset starts meanwhile is suspended too
	c.sync.lifecycleMu.Unlock()
	if engine == nil {
		return okResponse(api.Result{CheckpointResult: &api.CheckpointResult{Stopped: true}})
	}
	engine.Suspend()
	stopped := engine.WaitPasses(time.Duration(request.WaitMs) * time.Millisecond)
	return okResponse(api.Result{CheckpointResult: &api.CheckpointResult{Stopped: stopped}})
}

// announceStore sends StoreReset when the writer started the file over; Open calls it once the handle exists.
func (c *core) announceStore() {
	if c.sync.reset {
		c.emit(api.CoreEvent{StoreReset: &api.StoreReset{}})
	}
}

func (c *core) closeStore() {
	c.closeNodeClient()        // P6-h0: the Node client's loops read the store; they end first.
	c.closeCalendar()          // P7-a1: the calendar's engines and file first; nothing calls them after close.
	loopsDone := c.stopLoops() // P6-j: no new job pass starts
	if c.sync.engine != nil {
		c.sync.engine.Close()
	}
	closeJobs(c.sync.jobs) // after the engine: a pass in a send ends with it
	if waitStop(loopsDone, 2*time.Second) != nil {
		c.log(api.LogEventLevelWarning, "close: a job pass didn't stop", "")
	}
	c.sync.mu.Lock()
	fixtures := c.sync.imapFixtures
	c.sync.imapFixtures = nil
	c.sync.mu.Unlock()
	for _, server := range fixtures {
		_ = server.Close()
	}
	c.closeReads()
	if c.sync.store != nil {
		_ = c.sync.store.Close()
	}
}

func (c *core) emitSyncState(state device.SyncState) {
	event := api.SyncState{AccountID: state.AccountID, Phase: api.SyncStatePhase(state.Phase)}
	if state.Mailbox != "" {
		event.Mailbox = &state.Mailbox
	}
	if state.Phase == "syncing" {
		completed, total := int64(state.Completed), int64(state.Total)
		event.Completed, event.Total = &completed, &total
	}
	if state.Error != "" {
		message := truncate(state.Error, api.SyncStateErrorMaxLength)
		event.Error = &message
	}
	c.emit(api.CoreEvent{SyncState: &event})
}

func (c *core) emitMailboxChanged(accountID, mailbox string, seq int64) {
	event := api.MailboxChanged{AccountID: accountID, Seq: seq}
	if mailbox != "" {
		event.Mailbox = &mailbox
	}
	c.emit(api.CoreEvent{MailboxChanged: &event})
}

// accountsChanged starts or stops IDLE watches after a registration changed.
func (c *core) accountsChanged() {
	defer c.useStore()()
	c.watchAccounts()
}

// forgetSyncHealth drops a removed account's sync health in the writer's engine.
func (c *core) forgetSyncHealth(accountID string) {
	defer c.useStore()()
	if c.sync.engine != nil {
		c.sync.engine.ForgetAccount(accountID)
	}
}

// watchAccounts is accountsChanged for a caller that already holds the store (useStore): the swap lock isn't
// taken twice, which could deadlock behind a waiting ResetStore.
func (c *core) watchAccounts() {
	if c.sync.engine != nil {
		c.sync.engine.WatchAccounts()
	}
}

// lifecycleSync is the engine's side of pp_core_lifecycle: suspending and terminating stop IDLE and every pass at
// once; foreground restarts the watches. It never waits (pp_core_lifecycle returns at once, R4 go-core 8): the
// returned wait, when not nil, watches for the passes to stop and logs when they took over a second; the caller
// runs it off the host's thread. A host that must know they stopped sends Checkpoint{waitMs}.
//
// It doesn't take swap (FFI-5): a Go RWMutex queues a new RLock behind a waiting Lock, so a ResetStore or a
// CarryOverHeld waiting for swap would hold the host's main thread for its whole swap and the longest read in
// flight. It signals the live engine instead (nil while a reset swaps the file), and records the state, which the
// engine the reset starts takes on (startEngine). A closed engine ignores the signal.
func (c *core) lifecycleSync(state int32) (wait func()) {
	c.sync.lifecycleMu.Lock()
	defer c.sync.lifecycleMu.Unlock()
	switch state {
	case LifecycleSuspending, LifecycleTerminating:
		c.sync.suspended = true
	case LifecycleForeground:
		c.sync.suspended = false
	}
	engine := c.sync.live.Load()
	if engine == nil {
		return nil
	}
	switch state {
	case LifecycleSuspending, LifecycleTerminating:
		engine.Suspend()
		return func() {
			if !engine.WaitPasses(checkpointWait) {
				c.log(api.LogEventLevelWarning, "lifecycle: sync didn't stop within a second", "")
			}
		}
	case LifecycleForeground:
		engine.Resume()
	}
	return nil
}

func init() {
	registerSubmit(submitSpec{Kind: api.SyncNowKind, Has: func(r api.Request) bool { return r.SyncNow != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if ctx == nil {
				ctx = c.ctx
			}
			return c.dispatchSync(ctx, request, api.SyncNowKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.HistoricalSyncKind, Has: func(r api.Request) bool { return r.HistoricalSync != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if ctx == nil {
				ctx = c.ctx
			}
			return c.dispatchSync(ctx, request, api.HistoricalSyncKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.RunForKind, Has: func(r api.Request) bool { return r.RunFor != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if ctx == nil {
				ctx = c.ctx
			}
			return c.dispatchSync(ctx, request, api.RunForKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.ResetStoreKind, Has: func(r api.Request) bool { return r.ResetStore != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if response := storeSwapGate(c, api.ResetStoreKind, submitted); response != nil {
				return *response
			}
			return c.resetStore(ctx, request.ResetStore.Force != nil && *request.ResetStore.Force)
		},
	})
	registerSubmit(submitSpec{Kind: api.CarryOverHeldKind, Has: func(r api.Request) bool { return r.CarryOverHeld != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if response := storeSwapGate(c, api.CarryOverHeldKind, submitted); response != nil {
				return *response
			}
			return c.carryOverHeld(ctx)
		},
	})
	registerSubmit(submitSpec{Kind: api.CheckpointKind, Has: func(r api.Request) bool { return r.Checkpoint != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.checkpoint(*request.Checkpoint)
		},
	})
}

// storeSwapGate refuses ResetStore and CarryOverHeld from a reader, and from pp_core_call (FFI-6): both stop the
// sync engine and the job runner and wait for their passes, ResetStore waits for the calendar's bounded quiesce
// (up to 15 s) and CarryOverHeld copies the held file under the exclusive lock, none of it a bounded read.
func storeSwapGate(c *core, kind string, submitted bool) *api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		response := errorResponse(api.CoreErrorCodeForbidden, kind+" needs the writer core")
		return &response
	}
	if !submitted {
		response := errorResponse(api.CoreErrorCodeUnsupportedRequest, kind+" stops the sync and waits for it: submit only")
		return &response
	}
	return nil
}

// dispatchSync answers SyncNow, HistoricalSync and RunFor (submit only) on a writer.
func (c *core) dispatchSync(ctx context.Context, request api.Request, kind string, submitted bool) api.ResponseEnvelope {
	defer c.useStore()()
	if c.sync.engine == nil {
		return errorResponse(api.CoreErrorCodeForbidden, kind+" needs a writer core")
	}
	if !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, kind+" waits on the network: submit only")
	}
	var err error
	switch {
	case request.SyncNow != nil:
		trigger := device.TriggerRefresh
		if request.SyncNow.Background != nil && *request.SyncNow.Background {
			trigger = device.TriggerBackground
		}
		err = c.sync.engine.SyncNow(ctx, device.Request{AccountID: deref(request.SyncNow.AccountID), Trigger: trigger})
	case request.HistoricalSync != nil:
		err = c.sync.engine.SyncNow(ctx, device.Request{AccountID: request.HistoricalSync.AccountID, Historical: true,
			Mailbox: deref(request.HistoricalSync.Mailbox)})
	case request.RunFor != nil:
		err = c.runFor(ctx, time.Now().Add(time.Duration(request.RunFor.DeadlineMs)*time.Millisecond))
	}
	var retrying *device.RetryingError
	if err != nil && !errors.As(err, &retrying) {
		return syncErrorResponse(err)
	}
	// A transient failure the engine retries quietly answers as accepted: the account's SyncStatus health says
	// retrying, and the apps show no failure for it (docs/plans/2026-11-20-sync-priority-and-health.md).
	return okResponse(api.Result{Accepted: &api.Accepted{}})
}

// syncErrorResponse maps a pass's error: the account's credential errors as the account requests do, a provider's
// refusal as provider_failure, a checkpoint or close as closed.
func syncErrorResponse(err error) api.ResponseEnvelope {
	var providerErr *provider.ProviderError
	switch {
	case errors.Is(err, device.ErrCheckpointed), errors.Is(err, device.ErrClosed), errors.Is(err, context.Canceled):
		return errorResponse(api.CoreErrorCodeClosed, err.Error())
	case errors.As(err, &providerErr):
		return providerFailureResponse(&providerfailure.ProviderFailure{Kind: providerKind(providerErr.Tag), Phase: providerfailure.PhaseData,
			Message: truncate(strings.TrimSpace(fmt.Sprint(providerErr.Tag)), 256)})
	}
	return accountErrorResponse(err)
}

func providerKind(tag provider.ErrorTag) providerfailure.Kind {
	switch tag {
	case provider.TagAuthentication:
		return providerfailure.AuthFailed
	case provider.TagTLS:
		return providerfailure.TLS
	case provider.TagUnavailable, provider.TagRateLimited, provider.TagClosed:
		return providerfailure.Unavailable
	case provider.TagResourceLimit:
		return providerfailure.ResourceLimit
	}
	return providerfailure.Rejected
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// Sync is always first, independent of init file order. Other domains append from init.
var lifecycleHooks = []lifecycleHook{{Name: "sync", Notify: (*core).lifecycleSync}}
var runForParticipants = []runForParticipant{{Name: "sync",
	Run: func(c *core, ctx context.Context, deadline time.Time) error {
		return c.sync.engine.RunFor(ctx, deadline)
	},
}}
