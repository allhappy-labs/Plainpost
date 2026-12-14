package ffi

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	enginecal "github.com/allhappy-labs/plainpost/services/core/engine/calendar"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/engine/wake"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Direct route's calendar engine (phase 7 plan, P7-e1; decisions 6, 8, 9, 15 and 16 for Direct accounts):
// core/engine/calendar's Engine over core-calendar.sqlite (calendar_store.go), the device outbox (the writer's
// device engine: its CalendarFence and CalendarMail hooks, sync.go startEngine), the host's SecretStore (the CalDAV
// passwords' calendar scope) and the account engine (a Google calendar on the account's mail grant).
//
// The writer core has one Engine. It attaches the writer's calendar file on first use, and at every writer start
// when the file exists (startDirectCalendar: a queued delivery or a pending step a crash left is reconciled without
// waiting for a request); its pass is the "calendar-direct" member of the core's wake group (c.jobs.loops), so it
// stops at suspend and runs in a RunFor window. ResetStore quiesces it (the bounded wait, calendar_busy, force) and
// detaches it before the file is closed, and attaches the new file after (calendar_store.go). A reader core answers
// the calls from its read-only handle with an engine over that handle per call (nothing is written: the reader's
// window projection isn't published, enginecal.ReadOnly).

// calendarResetBound is ResetStore's bounded wait for the calendar's steps in flight (decision 6: 15 s; tests
// shorten it).
var calendarResetBound = 15 * time.Second

// calendarSourceBound is the account switch's bounded wait for an account's work in flight (decision 16).
var calendarSourceBound = 15 * time.Second

// calendarTestRoots and calendarTestGoogle are a test's CalDAV TLS roots and Google client (tests set them before
// Open; the roots apply only with Config.allowTestAnchors).
var (
	calendarTestRoots  *x509.CertPool
	calendarTestGoogle *http.Client
)

// directCalendar is one core's Direct calendar.
type directCalendar struct {
	mu       sync.Mutex
	engine   *enginecal.Engine
	attached *calendarsqlite.DB
	nudge    wake.Signal
	looped   bool
	// outbox is the writer's current device engine (startEngine sets it; a ResetStore replaces it).
	outbox atomic.Pointer[device.Engine]
	// erasures are message erasures an attach hasn't applied yet, per account (calendar_ingest.go).
	erasures map[string][]string
	// accountErasures are deleted accounts whose calendar an attach hasn't erased yet (calendar_ingest.go).
	accountErasures map[string]bool
	// storeState is the file's carry-over state as last announced, under announceMu (calendar_store_state.go).
	announceMu sync.Mutex
	storeState enginecal.StoreState
}

var coreDirectCalendars sync.Map // *core → *directCalendar

func (c *core) directCalendar() *directCalendar {
	value, _ := coreDirectCalendars.LoadOrStore(c, &directCalendar{})
	return value.(*directCalendar)
}

// loadedDirectCalendar is the core's Direct calendar if one was made.
func (c *core) loadedDirectCalendar() *directCalendar {
	if value, ok := coreDirectCalendars.Load(c); ok {
		return value.(*directCalendar)
	}
	return nil
}

// directEngineConfig is the engine's wiring for this core.
func (c *core) directEngineConfig(d *directCalendar) enginecal.Config {
	network := enginecal.DeviceNetwork()
	if c.config.AllowTestAnchors != nil && *c.config.AllowTestAnchors && (calendarTestRoots != nil || calendarTestGoogle != nil) {
		network = enginecal.DeviceNetworkWithRoots(calendarTestRoots, calendarTestGoogle)
	}
	if c.debugHooks() {
		network.CalDAV = c.debugCalendarNetwork(network.CalDAV) // DebugSeedCalendar's CalDAV servers (debug_calendar.go)
	}
	return enginecal.Config{
		Accounts: c.accounts,
		Secrets:  hostSecrets{c},
		Outbox: func() enginecal.Outbox {
			if engine := d.outbox.Load(); engine != nil {
				return engine
			}
			return nil
		},
		OutboxHeld: c.mailCarryOverHeld,
		Direct:     c.accountIsDirect,
		Network:    network,
		Parts:      directPartSource{d},
		Now:        func() time.Time { return c.nodeLaneOptions().Clock.Now() },
		Changed: func(account, scope string, operations []string) {
			c.emitCalendarChanged(account, api.CalendarChangedScope(scope), operations)
		},
		Nudge: d.nudge.Notify,
		Fault: c.backgroundFault, // FFI-1: a background credential retirement that panics
		Log: func(message string) {
			// A closing core's last pass meets its files closing under it: that's the close, not news.
			if c.ctx.Err() == nil {
				c.log(api.LogEventLevelInfo, message, "")
			}
		},
	}
}

// accountIsDirect is the authority's source check: a direct row, or none (implicit Direct). A Node-backed account,
// in fallback too, uses the Node's calendar (decision 4).
func (c *core) accountIsDirect(ctx context.Context, accountID string) (bool, error) {
	db, release, err := c.readStore(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	source, err := db.AccountDirectSource(ctx, accountID)
	if err != nil {
		return false, err
	}
	return source.Eligible(false), nil
}

// mailCarryOverHeld: the writer's mail store still holds a moved-aside file whose rows (the outbox's included) come
// over later.
func (c *core) mailCarryOverHeld() bool {
	for _, pattern := range []string{".held-*", ".reset-*"} {
		if matches, _ := filepath.Glob(filepath.Join(c.config.DataDir, store.FileName+pattern)); len(matches) > 0 {
			return true
		}
	}
	return false
}

// writerEngine is the writer's engine, attached to the current writer file.
func (c *core) writerEngine(ctx context.Context) (*enginecal.Engine, error) {
	db, release, err := c.calendarStore(ctx)
	if err != nil {
		return nil, err
	}
	release()
	d := c.directCalendar()
	d.mu.Lock()
	if d.engine == nil {
		d.engine = enginecal.New(c.directEngineConfig(d))
	}
	attached := d.attached != db
	if attached {
		d.engine.Attach(db)
		d.attached = db
	}
	if !d.looped {
		d.looped = true
		engine := d.engine
		c.jobs.loops.Add("calendar-direct", wake.Loop{Nudge: &d.nudge, Gap: enginecal.LoopGap}, engine.Pass)
	}
	engine, pending := d.engine, len(d.erasures) > 0 || len(d.accountErasures) > 0
	d.mu.Unlock()
	if pending {
		c.flushDirectErasures(ctx)
	}
	if attached || pending {
		// An open runs the carry-overs; an erasure may reach a kept file.
		c.announceCalendarStoreState(ctx)
	}
	return engine, nil
}

// startDirectCalendar attaches the writer's calendar file at a writer start when it exists (startEngine), and sweeps
// the deleted accounts' calendar erasures the mail store records, in the background: opening it may carry a
// moved-aside file over, which never runs under the store's locks.
func (c *core) startDirectCalendar(engine *device.Engine) {
	if c.config.Role != api.CoreRoleWriter {
		return
	}
	c.directCalendar().outbox.Store(engine)
	// Even without a calendar file the start sweeps the deleted accounts' calendar records (P7-u3), so it always runs.
	_, statErr := os.Stat(filepath.Join(c.config.DataDir, store.CalendarFileName))
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return
	}
	c.inflight.Add(1)
	c.stateMu.Unlock()
	go func() {
		defer c.inflight.Done()
		defer func() {
			if r := recover(); r != nil {
				c.fault("calendar start", r, "")
			}
		}()
		// A start inside a ResetStore finds the file resetting: its finish attaches the new file.
		if statErr == nil {
			if _, err := c.writerEngine(c.ctx); err != nil && !errors.Is(err, errClosedCore) && !errors.Is(err, errCalendarResetting) && c.ctx.Err() == nil {
				c.log(api.LogEventLevelWarning, "calendar start: "+err.Error(), "")
			}
		}
		// P7-u3: deleted accounts' calendars a purge recorded and no erase confirmed (calendar_ingest.go).
		c.sweepCalendarErasures(c.ctx)
	}()
}

// directCalendarMail is the outbox's outcome hook.
func (c *core) directCalendarMail(out device.PreparedMIMEOutcome) {
	if d := c.loadedDirectCalendar(); d != nil {
		d.mu.Lock()
		engine := d.engine
		d.mu.Unlock()
		if engine != nil {
			engine.SettleMail(out)
		}
	}
}

// directCalendarFence is the outbox's pre-send fence for a calendar message.
func (c *core) directCalendarFence(ctx context.Context, submissionID, accountID string) error {
	engine, err := c.writerEngine(ctx)
	if err != nil {
		return err
	}
	return engine.Fence(ctx, submissionID, accountID)
}

// quiesceDirect is ResetStore's calendar wait (calendar_store.go Reset): nil when there is no engine or it settled.
func (c *core) quiesceDirect(ctx context.Context, force bool) error {
	d := c.loadedDirectCalendar()
	if d == nil {
		return nil
	}
	d.mu.Lock()
	engine, attached := d.engine, d.attached
	d.mu.Unlock()
	if engine == nil || attached == nil {
		return nil
	}
	if err := engine.Quiesce(ctx, calendarResetBound, force); err != nil {
		var busy *enginecal.BusyError
		if errors.As(err, &busy) {
			return &CalendarBusyError{Steps: busy.Steps}
		}
		return err
	}
	// A forced reset doesn't wait for a pass held in a provider call: the carry-over makes its step uncertain, and
	// its late write to the closed file fails. Settled passes end at once.
	detach, cancel := context.WithTimeout(ctx, wake.StopBudget)
	engine.Detach(detach)
	cancel()
	d.mu.Lock()
	d.attached = nil
	d.mu.Unlock()
	return nil
}

// reattachDirect attaches the new writer file after a reset (calendar_store.go finish and ResetAtOpen).
func (c *core) reattachDirect(db *calendarsqlite.DB) {
	d := c.loadedDirectCalendar()
	if d == nil || db == nil {
		return
	}
	d.mu.Lock()
	if d.engine != nil {
		d.engine.Attach(db)
		d.attached = db
	}
	d.mu.Unlock()
	c.flushDirectErasures(c.ctx)
	c.announceCalendarStoreState(c.ctx)
}

// detachDirect lets go of the file (ResetAtOpen, close).
func (c *core) detachDirect() {
	d := c.loadedDirectCalendar()
	if d == nil {
		return
	}
	d.mu.Lock()
	engine := d.engine
	d.attached = nil
	d.mu.Unlock()
	if engine != nil {
		ctx, cancel := context.WithTimeout(context.Background(), wake.StopBudget)
		engine.Detach(ctx)
		cancel()
	}
}

// joinDirect waits for the writer's engine's background host deletions (EraseAccount's grant, retired CalDAV passwords)
// at the core's close: the core's context is cancelled by then, so a deletion waiting on the host ends at once, and
// none asks the host after Close returned.
func (c *core) joinDirect() {
	d := c.loadedDirectCalendar()
	if d == nil {
		return
	}
	d.mu.Lock()
	engine := d.engine
	d.mu.Unlock()
	if engine != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), wake.StopBudget)
		engine.Join(ctx)
		cancel()
	}
}

// directCalendarMailPort is calendarsqlite.Mail over core-mail.sqlite's read-only connections.
type directCalendarMailPort struct{ c *core }

func (p directCalendarMailPort) deviceAccount(a identity.AccountID) (string, bool) {
	for _, id := range p.c.accounts.IDs() {
		if own, _ := device.AccountIdentity(id); own == a {
			return id, true
		}
	}
	return "", false
}

func (p directCalendarMailPort) Messages(ctx context.Context, a identity.AccountID, ids []string) (map[string]calendarsqlite.MailMessage, error) {
	out := map[string]calendarsqlite.MailMessage{}
	accountID, ok := p.deviceAccount(a)
	if !ok {
		return out, nil
	}
	db, release, err := p.c.readStore(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := db.CalendarMailMessages(ctx, accountID, ids)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if _, seen := out[row.MessageID]; seen {
			continue
		}
		var recipients []string
		for _, list := range []string{row.To, row.Cc, row.Bcc} {
			for _, address := range strings.Split(list, ",") {
				if address = strings.TrimSpace(address); address != "" {
					recipients = append(recipients, address)
				}
			}
		}
		out[row.MessageID] = calendarsqlite.MailMessage{Ref: device.MessageRef(accountID, row.MailboxPath, uint32(row.UIDValidity), row.UID),
			ThreadID: row.ThreadID, From: []string{row.From}, Recipients: recipients}
	}
	return out, nil
}

func (p directCalendarMailPort) VerifiedAliases(_ context.Context, a identity.AccountID) ([]string, error) {
	accountID, ok := p.deviceAccount(a)
	if !ok {
		return nil, nil
	}
	if account, ok := p.c.accounts.Account(accountID); ok && account.Email != "" {
		return []string{account.Email}, nil
	}
	return nil, nil
}

// directSecretsRetired is calendarsqlite's SecretsRetired: the engine deletes the retired connections' passwords.
func (c *core) directSecretsRetired(a identity.AccountID, connections []calendar.ConnectionID) {
	d := c.directCalendar()
	d.mu.Lock()
	if d.engine == nil {
		d.engine = enginecal.New(c.directEngineConfig(d))
	}
	engine := d.engine
	d.mu.Unlock()
	engine.SecretsRetired(a, connections)
}

// directCalendarEngine is the Direct route's CalendarEngine.
type directCalendarEngine struct{ c *core }

func openDirectCalendar(c *core) (CalendarEngine, error) {
	return &directCalendarEngine{c: c}, nil
}

// Close detaches the writer's engine (the core's close; the lifecycle closes the file after).
func (d *directCalendarEngine) Close() {
	d.c.detachDirect()
	d.c.joinDirect()
	coreDirectCalendars.Delete(d.c)
	coreReaderCalendars.Delete(d.c)
}

// engine is the engine that answers one request, and its release: the writer's (attached to the writer file), or
// on a reader one over its read-only handle.
func (d *directCalendarEngine) engine(ctx context.Context) (*enginecal.Engine, func(), error) {
	if d.c.config.Role == api.CoreRoleWriter {
		engine, err := d.c.writerEngine(ctx)
		return engine, func() {}, err
	}
	db, release, err := d.c.calendarStore(ctx)
	if err != nil {
		return nil, nil, err
	}
	return d.c.readerEngine(db), release, nil
}

// readerCalendar is a reader core's engine over its read-only handle, kept while the handle is the same: its memos
// (projections, edit policies, window answers at one data_version) then outlive one call (G5: a new engine per call
// projected the whole window again on every read). A new handle (after the writer's reset) gets a new engine.
type readerCalendar struct {
	mu     sync.Mutex
	db     *calendarsqlite.DB
	engine *enginecal.Engine
}

var coreReaderCalendars sync.Map // *core → *readerCalendar

func (c *core) readerEngine(db *calendarsqlite.DB) *enginecal.Engine {
	value, _ := coreReaderCalendars.LoadOrStore(c, &readerCalendar{})
	r := value.(*readerCalendar)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.engine == nil || r.db != db {
		r.engine = enginecal.New(c.directEngineConfig(&directCalendar{}))
		r.engine.Attach(enginecal.ReadOnly(db))
		r.db = db
	}
	return r.engine
}

func (d *directCalendarEngine) Answer(ctx context.Context, call CalendarCall) (api.Result, error) {
	engine, release, err := d.engine(ctx)
	if err != nil {
		var problem *CalendarProblem
		if errors.As(err, &problem) {
			return api.Result{}, err
		}
		return api.Result{}, unavailableProblem("the device calendar: " + err.Error())
	}
	defer release()
	result, err := d.answer(ctx, engine, call)
	if err != nil {
		return api.Result{}, directCalendarProblem(err)
	}
	return result, nil
}

// directCalendarProblem answers an engine error as calendar_failed with its node-calendar-v1 category and code.
func directCalendarProblem(err error) error {
	var problem *CalendarProblem
	if errors.As(err, &problem) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	out := &CalendarProblem{Category: api.CalendarWireProblemCategory(enginecal.ProblemCategory(err)), Message: calendar.CalendarErrorCode(err)}
	if code := enginecal.ProblemCode(err); code != "" {
		value := api.CalendarWireProblemCode(code)
		out.Code = &value
	}
	return out
}

func (d *directCalendarEngine) answer(ctx context.Context, e *enginecal.Engine, call CalendarCall) (api.Result, error) {
	r := call.Request
	switch call.Kind {
	case api.CalendarAccessKind:
		state, err := e.Access(ctx, r.CalendarAccess.AccountID)
		if err != nil {
			return api.Result{}, err
		}
		result := &api.CalendarAccessResult{AccountID: r.CalendarAccess.AccountID, Route: api.CalendarRouteDirect,
			State: api.CalendarAccessState(state)}
		// The calendar file's carry-over state (R7): a diagnosable state the hosts show, never a failed call.
		if storeState, err := e.StoreState(ctx); err == nil && !storeState.Zero() {
			result.Store = calendarStoreState(storeState)
		}
		return api.Result{CalendarAccessResult: result}, nil

	case api.CalendarConnectionsKind:
		out := make([]api.CalendarAccountConnections, 0, len(call.AccountIDs))
		for _, id := range call.AccountIDs {
			entry := api.CalendarAccountConnections{AccountID: id, Route: api.CalendarRouteDirect, Connections: []api.CalendarWireConnection{}}
			connections, err := e.Connections(ctx, id)
			if err != nil {
				if entry.Problem, err = accountProblem(directCalendarProblem(err)); err != nil {
					return api.Result{}, err
				}
			}
			for _, connection := range connections {
				entry.Connections = append(entry.Connections, apiConnection(connection))
			}
			out = append(out, entry)
		}
		return api.Result{CalendarConnectionsResult: &api.CalendarConnectionsResult{Accounts: out}}, nil

	case api.CalendarWindowKind:
		w := r.CalendarWindow
		window, err := wireWindow(w.Window)
		if err != nil {
			return api.Result{}, err
		}
		events := []api.CalendarWindowEvent{}
		states := make([]api.CalendarAccountState, 0, len(call.AccountIDs))
		for _, id := range call.AccountIDs {
			var hidden []string
			for _, ref := range w.Hidden {
				if ref.AccountID == id {
					hidden = append(hidden, ref.CalendarID)
				}
			}
			state := api.CalendarAccountState{AccountID: id, Route: api.CalendarRouteDirect}
			view, err := e.Window(ctx, id, window, hidden, w.ShowDeclined)
			if err != nil {
				if state.Problem, err = accountProblem(directCalendarProblem(err)); err != nil {
					return api.Result{}, err
				}
				state.Stale = true
				states = append(states, state)
				continue
			}
			state.Stale = view.Stale
			if view.Cached {
				if view.RefreshedAt != "" {
					state.RefreshedAt = &view.RefreshedAt
				}
				if view.Coverage != "" {
					coverage := view.Coverage
					state.Coverage = &coverage
				}
			}
			for _, event := range view.Events {
				// Instants are the merged window's (ResolveTimes, calendar_validate.go): left zero here.
				events = append(events, api.CalendarWindowEvent{AccountID: id, Color: event.Color, Event: apiEvent(event.Event)})
			}
			states = append(states, state)
		}
		return api.Result{CalendarWindowResult: &api.CalendarWindowResult{Events: events, Accounts: states}}, nil

	case api.CalendarEventKind:
		event, err := e.Event(ctx, r.CalendarEvent.AccountID, r.CalendarEvent.EventID)
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{CalendarEventResult: &api.CalendarEventResult{Event: apiEvent(event)}}, nil

	case api.CalendarInvitationsKind:
		// A reader core can't write: pending is Peek's work, which the app forwards to the writer (CalendarIngest).
		invitations, pending, err := e.InvitationsPending(ctx, r.CalendarInvitations.AccountID, r.CalendarInvitations.MessageIDs)
		if err != nil {
			return api.Result{}, err
		}
		out := make([]api.CalendarWireInvitation, 0, len(invitations))
		for _, invitation := range invitations {
			out = append(out, apiInvitation(invitation))
		}
		result := &api.CalendarInvitationsResult{Invitations: out}
		if len(pending) > 0 {
			result.IngestPending = pending
		}
		return api.Result{CalendarInvitationsResult: result}, nil

	case api.CalendarIngestKind:
		if err := e.Ingest(ctx, r.CalendarIngest.AccountID, r.CalendarIngest.MessageIDs); err != nil {
			return api.Result{}, err
		}
		return api.Result{Accepted: &api.Accepted{}}, nil

	case api.CalendarReceiptsKind:
		receipts, unknown, abandoned, err := e.Receipts(ctx, r.CalendarReceipts.AccountID, r.CalendarReceipts.OperationIDs)
		if err != nil {
			return api.Result{}, err
		}
		out := make([]api.CalendarWireReceipt, 0, len(receipts))
		for _, receipt := range receipts {
			out = append(out, apiReceipt(receipt))
		}
		return api.Result{CalendarReceiptsResult: &api.CalendarReceiptsResult{Receipts: out, UnknownOperationIDs: unknown, AbandonedOperationIDs: abandoned}}, nil

	case api.CalendarCapabilitiesKind:
		caps, err := e.Capabilities(*r.CalendarCapabilities.AccountID)
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{CalendarCapabilitiesResult: apiCapabilities(caps)}, nil

	case api.CalendarRefreshKind:
		var window *calendar.Window
		if r.CalendarRefresh.Window != nil {
			w, err := wireWindow(*r.CalendarRefresh.Window)
			if err != nil {
				return api.Result{}, err
			}
			window = &w
		}
		states := make([]api.CalendarAccountState, 0, len(call.AccountIDs))
		for _, id := range call.AccountIDs {
			state := api.CalendarAccountState{AccountID: id, Route: api.CalendarRouteDirect}
			subscribe := r.CalendarRefresh.Subscribe != nil && *r.CalendarRefresh.Subscribe
			refreshed, err := e.Refresh(ctx, id, window, subscribe)
			if err != nil {
				if ctx.Err() != nil {
					return api.Result{}, ctx.Err()
				}
				if state.Problem, err = accountProblem(directCalendarProblem(err)); err != nil {
					return api.Result{}, err
				}
				state.Stale = true
			} else if window != nil {
				if refreshed.RefreshedAt != "" {
					state.RefreshedAt = &refreshed.RefreshedAt
				}
				if refreshed.Coverage != "" {
					coverage := refreshed.Coverage
					state.Coverage = &coverage
				}
			}
			states = append(states, state)
		}
		return api.Result{CalendarRefreshResult: &api.CalendarRefreshResult{Accounts: states}}, nil

	case api.CalendarConfigureKind:
		q, err := directConfigureRequest(r.CalendarConfigure)
		if err != nil {
			return api.Result{}, err
		}
		result, err := e.Configure(ctx, q)
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{CalendarConnectionResult: apiConnectionResult(result)}, nil

	case api.CalendarDisconnectKind:
		q := r.CalendarDisconnect
		result, err := e.Disconnect(ctx, enginecal.DisconnectRequest{AccountID: q.AccountID, OperationID: q.OperationID, ConnectionID: q.ConnectionID,
			ExpectedGeneration: uint64(q.ExpectedGeneration)})
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{CalendarConnectionResult: apiConnectionResult(result)}, nil

	case api.CalendarCommandKind:
		receipt, err := e.Command(ctx, r.CalendarCommand.AccountID, wireCommand(r.CalendarCommand.Command))
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{CalendarCommandResult: &api.CalendarCommandResult{Receipt: apiReceipt(receipt)}}, nil

	case api.CalendarFollowOperationKind:
		f := r.CalendarFollowOperation
		known, err := e.Follow(ctx, f.AccountID, f.OperationID)
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{CalendarFollowOperationResult: &api.CalendarFollowOperationResult{OperationID: f.OperationID, Known: known}}, nil
	}
	return api.Result{}, unavailableProblem("the device calendar doesn't answer " + call.Kind)
}

// directConfigureRequest is a Direct account's CalendarConfigure: caldav, googleExistingGrant or googleGrant (the node command
// is a Node-backed account's).
func directConfigureRequest(r *api.CalendarConfigure) (enginecal.ConfigureRequest, error) {
	switch command := r.Command; {
	case command.CalendarConfigureCalDAV != nil:
		q := command.CalendarConfigureCalDAV
		origins := q.Caldav.ApprovedRedirectOrigins
		if origins == nil {
			origins = []string{}
		}
		out := enginecal.ConfigureRequest{AccountID: r.AccountID, OperationID: q.OperationID, ExpectedGeneration: uint64(q.ExpectedGeneration),
			CalDAV: &setup.CalDAVConfiguration{Endpoint: q.Caldav.Endpoint, Username: q.Caldav.Username, Password: q.Caldav.Password, ApprovedRedirectOrigins: origins}}
		if q.ConnectionID != nil {
			out.ConnectionID = *q.ConnectionID
		}
		return out, nil
	case command.CalendarConfigureGoogle != nil:
		q := command.CalendarConfigureGoogle
		out := enginecal.ConfigureRequest{AccountID: r.AccountID, OperationID: q.OperationID, ExpectedGeneration: uint64(q.ExpectedGeneration), GoogleExistingGrant: true}
		if q.ConnectionID != nil {
			out.ConnectionID = *q.ConnectionID
		}
		return out, nil
	case command.CalendarConfigureGoogleGrant != nil:
		q := command.CalendarConfigureGoogleGrant
		out := enginecal.ConfigureRequest{AccountID: r.AccountID, OperationID: q.OperationID, ExpectedGeneration: uint64(q.ExpectedGeneration),
			GoogleGrant: &accounts.GoogleAuthorizationCode{Code: q.Authorization.AuthorizationCode, Verifier: q.Authorization.CodeVerifier, RedirectURI: q.Authorization.RedirectURI}}
		if q.ConnectionID != nil {
			out.ConnectionID = *q.ConnectionID
		}
		return out, nil
	}
	return enginecal.ConfigureRequest{}, &CalendarProblem{Category: api.CalendarWireProblemCategoryInvalidRequest,
		Message: "a Direct account's calendar is configured with the caldav, googleExistingGrant or googleGrant command"}
}

// directSourceHook is the account switch's calendar half (decision 16).
type directSourceHook struct{ c *core }

func (h directSourceHook) OnSourceChange(ctx context.Context, accountID string, from, to api.CalendarRoute) error {
	if from != api.CalendarRouteDirect && to != api.CalendarRouteDirect {
		return nil
	}
	engine, err := h.c.writerEngine(ctx)
	if err != nil {
		if to == api.CalendarRouteDirect {
			return nil // Node → Direct: nothing to move; CalendarAccess answers connect
		}
		return err
	}
	return engine.SourceChanged(ctx, accountID, to == api.CalendarRouteNode, calendarSourceBound)
}

// directCalendarRemoveAccount erases a deleted account's calendar (RemoveAccount with deleteSecrets).
func (c *core) directCalendarRemoveAccount(ctx context.Context, accountID string) error {
	if c.config.Role != api.CoreRoleWriter {
		return nil
	}
	if _, err := os.Stat(filepath.Join(c.config.DataDir, store.CalendarFileName)); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	engine, err := c.writerEngine(ctx)
	if err == nil {
		err = engine.RemoveAccount(ctx, accountID)
	}
	return err
}

func init() {
	registerCalendarEngine(api.CalendarRouteDirect, openDirectCalendar)
	registerCalendarSourceHook(func(c *core) CalendarSourceHook { return directSourceHook{c} })
	// lifecycle(background) ends the subscriptions; the loop stops at suspend with the core's wake group.
	registerLifecycleHook(lifecycleHook{Name: "calendar-direct", Notify: func(c *core, state int32) func() {
		if state != LifecycleForeground {
			if d := c.loadedDirectCalendar(); d != nil {
				d.mu.Lock()
				engine := d.engine
				d.mu.Unlock()
				if engine != nil {
					engine.EndSubscriptions()
				}
			}
		}
		return nil
	}})
}

// calendarStoreState is the wire shape of enginecal.StoreState (core-api calendarStoreState).
func calendarStoreState(s enginecal.StoreState) *api.CalendarStoreState {
	out := &api.CalendarStoreState{CarryOverPending: s.CarryOverPending}
	if s.CarryOverFailedFile != "" {
		file := s.CarryOverFailedFile
		out.CarryOverFailedFile = &file
	}
	if s.UnerasedAccounts > 0 {
		n := int64(s.UnerasedAccounts)
		out.UnerasedAccounts = &n
	}
	return out
}
