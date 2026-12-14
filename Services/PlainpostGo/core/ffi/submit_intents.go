package ffi

import (
	"context"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/actions"
	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The router's requests (Spec A phase 6, P6-r1; phase 6 plan, decisions 4 and 5): PerformMailIntent and SaveNodeDraft
// journal and dispatch a Node-backed account's change through the writer core's MailIntentRouter
// (core/nodeclient/router). Both may reach the network (the Node, or the provider in fallback), so they are submit
// only; only the writer takes them.
//
// One router runs per writer store: startEngine makes it with the device engine as its Direct route and runs restart
// recovery once, its cutoff the core's open time (decision 4; a router made again after ResetStore or CarryOverHeld
// keeps that cutoff, so a row this process dispatched is never marked); resetStore drops it with the old store, and
// Close with the core (it runs nothing of its own: no goroutine, no timer outlives a request). No Node
// client is attached until NodeClientStart (P6-h0, submit_node_client.go), so a node-mode change stays pending
// (waitingForNode); mayFallBack is nodeClientGrants (a provider sign-in on this device) and the facts are the core's
// own (storeFacts, CR-5: the drafts mailbox of a Direct draft append).
//
// Errors by core code: invalidIntent → invalid_request; notNodeBacked → store_refused (generationConflict), as
// MailboxAction and SyncDraftToServer answer the reverse (the account isn't Direct); sendInProgress →
// already_submitted; no such message or draft → not_found; a store refusal → store_refused with its reason; the rest
// as mailErrorResponse.
//
// Client-runtime A4 (#34; design docs/plans/2026-11-19-client-runtime-design.md, sections 2.5 and 6): the undo
// requests. CancelMailIntent (a local write: call or submit) cancels a change still inside its undo window; Undo
// (submit only: an inverse may leave at once) undoes an undo entry; UndoStack (a read, any role) lists the stack.
// MailboxAction with operationID, undoWindowMs or undoTitle goes store first through the router too
// (journalMailboxAction). Each router write a request or a background pass makes is announced with MailboxChanged,
// and a change a pass ends outside its request with MailIntentEnded (Config.Ended). Further errors:
// notCancellable → not_cancellable; noUndoEntry → not_found; undoExpired → undo_expired; alreadyUndone →
// already_undone; noTrashFolder → mail_refused (the text to show).

func init() {
	registerSubmit(submitSpec{Kind: api.PerformMailIntentKind, Has: func(r api.Request) bool { return r.PerformMailIntent != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchIntent(ctx, request, api.PerformMailIntentKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.SaveNodeDraftKind, Has: func(r api.Request) bool { return r.SaveNodeDraft != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchIntent(ctx, request, api.SaveNodeDraftKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.CancelMailIntentKind, Has: func(r api.Request) bool { return r.CancelMailIntent != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.undoRequest(ctx, request, api.CancelMailIntentKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.UndoKind, Has: func(r api.Request) bool { return r.Undo != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.undoRequest(ctx, request, api.UndoKind, submitted)
		},
	})
	registerRead(readSpec{
		Kind:        api.UndoStackKind,
		Uncancelled: func(api.Request) bool { return true },
		Has:         func(r api.Request) bool { return r.UndoStack != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			entries, err := db.UndoEntries(ctx, deref(r.UndoStack.Scope))
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{UndoStackResult: &api.UndoStackResult{Entries: undoEntries(entries, sqlite.TimeSeconds(time.Now()))}}, nil
		},
	})
}

// undoEntries is the stack on the wire as of now (seconds since 1970), newest first as the store reads it.
func undoEntries(entries []sqlite.UndoEntry, now float64) []api.UndoEntry {
	out := make([]api.UndoEntry, 0, len(entries))
	for _, e := range entries {
		state := api.UndoEntryStateOpen
		switch {
		case e.Undone:
			state = api.UndoEntryStateUndone
		case e.Expired(now):
			state = api.UndoEntryStateExpired
		}
		operations := e.Operations
		if operations == nil {
			operations = []string{}
		}
		out = append(out, api.UndoEntry{ID: e.ID, Title: e.Title, State: state, CreatedAt: e.CreatedAt, ExpiresAt: e.ExpiresAt,
			OperationIDs: operations})
	}
	return out
}

// realClock is the router's nodeclient.Clock in production: the wall clock and Go timers.
type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTimer(d time.Duration) nodeclient.Timer {
	return realTimer{time.NewTimer(max(d, 0))}
}

type realTimer struct{ t *time.Timer }

func (t realTimer) C() <-chan time.Time { return t.t.C }
func (t realTimer) Stop() bool          { return t.t.Stop() }

// startRouter makes the writer's MailIntentRouter over its store and engine (startEngine calls it, under swap or at
// Open). Restart recovery's cutoff is the core's open (decision 4); it runs before the router's first dispatch,
// settle or drain, not at Open itself: until the hosts switch to the core's router (P6-h0/h1/h2) the Swift router
// still owns the journal's live rows, and nothing here may touch them before a host submits an intent.
func (c *core) startRouter() {
	if c.sync.openedAt.IsZero() {
		c.sync.openedAt = time.Now()
	}
	db := c.sync.store
	c.sync.router = router.New(router.Config{Store: db,
		Direct: router.EngineDirect{Engine: c.sync.engine, Store: db, Facts: storeFacts{c}},
		Clock:  realClock{}, OpenedAt: c.sync.openedAt, Grants: nodeClientGrants{c}, Facts: storeFacts{c},
		Wake:  func(account string, at time.Time) { c.wakeRouter(db, account, at) },
		Ended: c.intentEnded,
		// Routed scheduling (CR-7): the device route's job runner and the platform's device jobs.
		Scheduler: deviceScheduler{c}, DeviceJobs: c.jobs.deviceJobs})
	c.sync.actions = c.newActionExecutor()
	if n := c.existingNodeClients(); n != nil {
		c.sync.router.SetVaultOpen(n.mayDispatch()) // P6-h0: NodeClientSetVaultOpen outlives a store swap
	}
	// A pure Direct account's changes a restart left (inside their undo window, backing off, begun with no outcome)
	// get their pass (client-runtime slice A2).
	c.sync.router.ResumeDirect(c.ctx)
}

// wakeRouter runs the router's pass over account's changes at at (Config.Wake: an undo window ends, a back-off is
// over), on the store db the router was made for: a swapped or closed store skips it. Each pass enters the core as a
// request does, so Close waits for a running one and none starts once Close began.
func (c *core) wakeRouter(db *sqlite.DB, account string, at time.Time) {
	time.AfterFunc(max(time.Until(at), 0), func() {
		if c.ctx.Err() != nil || !c.enterWork() {
			return
		}
		defer c.inflight.Done()
		release := c.useStore()
		defer release()
		r := c.sync.router
		if c.sync.store != db || r == nil {
			return
		}
		_ = safego.Guard("router: direct pass", c.backgroundFault, func() error {
			before := lastChangeSeq(c.ctx, db)
			r.DispatchPending(c.ctx, account)
			c.announceRouterWrite(c.ctx, db, before, account)
			return nil
		})
	})
}

func (c *core) dispatchIntent(ctx context.Context, request api.Request, kind string, submitted bool) api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, kind+" needs the writer core")
	}
	if !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, kind+" may wait on the network: submit only")
	}
	if ctx == nil {
		ctx = c.ctx
	}
	defer c.useStore()()
	r := c.sync.router
	if r == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
	}
	var dispatch router.Dispatch
	var err error
	switch {
	case request.PerformMailIntent != nil:
		p := *request.PerformMailIntent
		dispatch, err = r.PerformIntent(ctx, sqlite.MailIntentKind(p.Intent), p.MessageID, p.Folder, deref(p.OperationID))
	case request.SaveNodeDraft != nil:
		s := *request.SaveNodeDraft
		var sendLater *router.SendLaterSave
		if s.SendLater != nil {
			sendLater = &router.SendLaterSave{BaseRevision: s.SendLater.BaseRevision, CarriesMarkdown: s.SendLater.CarriesMarkdown}
		}
		dispatch, err = r.SaveDraftIntent(ctx, s.DraftID, nil, deref(s.OperationID), sendLater)
	default:
		return errorResponse(api.CoreErrorCodeInvalidRequest, "the request names no kind this core handles")
	}
	if err != nil {
		return intentErrorResponse(err)
	}
	return okResponse(api.Result{MailIntentDispatch: mailIntentDispatch(dispatch)})
}

func mailIntentDispatch(d router.Dispatch) *api.MailIntentDispatch {
	out := &api.MailIntentDispatch{OperationID: d.OperationID, State: api.MailIntentState(d.State),
		Outcome: api.MailIntentDispatchOutcome(d.Outcome)}
	if d.Route != nil {
		route := api.MailIntentRoute(*d.Route)
		out.Route = &route
	}
	optional := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	out.Failure, out.Detail, out.SavedRevision = optional(d.Failure), optional(d.Detail), optional(d.SavedRevision)
	out.SavedDigest, out.UndoEntryID = optional(d.SavedDigest), optional(d.UndoEntryID)
	out.DraftConflict = apiDraftConflict(d.DraftConflict)
	if effect := d.Direct; effect != nil {
		out.MailboxPath, out.SentMessageID = optional(effect.MailboxPath), optional(effect.SentMessageID)
		out.RemoteSentCopyAppended = effect.RemoteSentCopyAppended
		if effect.DeleteOutcome != "" {
			outcome := api.MailIntentDispatchDeleteOutcome(effect.DeleteOutcome)
			out.DeleteOutcome = &outcome
		}
	}
	return out
}

// intentErrorResponse maps the router's errors to core-api-v1 codes (this file's header).
func intentErrorResponse(err error) api.ResponseEnvelope {
	switch {
	case errors.Is(err, router.ErrInvalidIntent):
		return errorResponse(api.CoreErrorCodeInvalidRequest, "invalidIntent: a move needs a folder, and only a move or an archive takes one")
	case errors.Is(err, router.ErrNotNodeBacked):
		refusal := api.StoreRefusalGenerationConflict
		response := errorResponse(api.CoreErrorCodeStoreRefused, "notNodeBacked: the account isn't Node-backed")
		response.Error.StoreRefusal = &refusal
		return response
	case errors.Is(err, router.ErrSendInProgress):
		return errorResponse(api.CoreErrorCodeAlreadySubmitted, "sendInProgress: a send of this draft is already queued, in flight or done")
	case errors.Is(err, router.ErrMessageNotFound):
		return errorResponse(api.CoreErrorCodeNotFound, "No message has this ID.")
	case errors.Is(err, router.ErrNotCancellable):
		return errorResponse(api.CoreErrorCodeNotCancellable, "notCancellable: the change has begun leaving or ended; undo journals its inverse")
	case errors.Is(err, router.ErrNoUndoEntry):
		return errorResponse(api.CoreErrorCodeNotFound, "No undo entry has this ID.")
	case errors.Is(err, router.ErrUndoExpired):
		return errorResponse(api.CoreErrorCodeUndoExpired, "undoExpired: the undo entry is past its lifetime")
	case errors.Is(err, router.ErrAlreadyUndone):
		return errorResponse(api.CoreErrorCodeAlreadyUndone, "alreadyUndone: the undo entry was undone already")
	case errors.Is(err, router.ErrNoTrashFolder):
		return mailErrorResponse(device.NoTrashRefusal())
	}
	if _, ok := sqlite.AsRefusal(err); ok {
		return nodeStoreError(err)
	}
	return mailErrorResponse(err)
}

// undoRequest answers CancelMailIntent and Undo on the writer's router.
func (c *core) undoRequest(ctx context.Context, request api.Request, kind string, submitted bool) api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, kind+" needs the writer core")
	}
	if request.Undo != nil && !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, kind+" may wait on the network: submit only")
	}
	if ctx == nil {
		ctx = c.ctx
	}
	defer c.useStore()()
	r, db := c.sync.router, c.sync.store
	if r == nil || db == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
	}
	before := lastChangeSeq(ctx, db)
	switch {
	case request.CancelMailIntent != nil:
		operationID := request.CancelMailIntent.OperationID
		dispatch, err := r.CancelIntent(ctx, operationID)
		if err != nil {
			return intentErrorResponse(err)
		}
		c.announceRouterWrite(ctx, db, before, intentAccounts(ctx, db, operationID)...)
		return okResponse(api.Result{MailIntentDispatch: mailIntentDispatch(dispatch)})
	case request.Undo != nil:
		// The executor decides the inverses as the Undo's actor, then the router undoes (agent-actions design 3.1).
		entryID := request.Undo.EntryID
		executor := c.sync.actions
		if executor == nil {
			return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
		}
		steps, err := executor.Undo(ctx, *request.Undo)
		var denied *actions.DeniedError
		if errors.As(err, &denied) {
			return errorResponse(api.CoreErrorCodeForbidden, denied.Error())
		}
		var invalid *actions.InvalidError
		if errors.As(err, &invalid) {
			return errorResponse(api.CoreErrorCodeInvalidRequest, invalid.Message)
		}
		if err != nil {
			return intentErrorResponse(err)
		}
		out := api.UndoResult{EntryID: entryID, Steps: make([]api.UndoStep, 0, len(steps))}
		touched := []string{}
		for _, step := range steps {
			touched = append(touched, step.OperationID)
			if step.Cancelled {
				out.Steps = append(out.Steps, api.UndoStep{OperationID: step.OperationID, UndoneBy: api.UndoStepUndoneByCancel})
				continue
			}
			inverse := step.Inverse
			touched = append(touched, inverse)
			out.Steps = append(out.Steps, api.UndoStep{OperationID: step.OperationID, UndoneBy: api.UndoStepUndoneByInverse,
				InverseOperationID: &inverse})
		}
		c.announceRouterWrite(ctx, db, before, intentAccounts(ctx, db, touched...)...)
		return okResponse(api.Result{UndoResult: &out})
	}
	return errorResponse(api.CoreErrorCodeInvalidRequest, "the request names no kind this core handles")
}

// journalMailboxAction is MailboxAction's store-first route (the schema's mailboxAction; client-runtime A4): the
// change goes through the router as PerformMailIntent's does, with its undo window and undo entry, on a Direct or a
// Node-backed account. The caller holds the store (useStore) and checked the role and submit.
func (c *core) journalMailboxAction(ctx context.Context, engine *device.Engine, db *sqlite.DB, action api.MailboxAction) api.ResponseEnvelope {
	r := c.sync.router
	if r == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
	}
	owner, err := db.AccountOfMessage(ctx, action.MessageID)
	if err != nil {
		return intentErrorResponse(err)
	}
	if owner == "" {
		return intentErrorResponse(router.ErrMessageNotFound)
	}
	if owner != action.AccountID {
		return mailErrorResponse(device.ErrWrongAccount)
	}
	if expected := action.ExpectedSourceGeneration; expected != nil {
		source, err := db.AccountMailSourceOf(ctx, owner)
		if err != nil {
			return intentErrorResponse(err)
		}
		if source.Generation != *expected {
			return mailErrorResponse(sqlite.ErrSourceChanged)
		}
	}
	kind, folder := sqlite.MailIntentKind(""), action.Destination
	switch action.Action {
	case api.MailboxActionActionMarkRead:
		kind = sqlite.MailIntentMarkRead
	case api.MailboxActionActionMarkUnread:
		kind = sqlite.MailIntentMarkUnread
	case api.MailboxActionActionFlag:
		kind = sqlite.MailIntentFlag
	case api.MailboxActionActionUnflag:
		kind = sqlite.MailIntentUnflag
	case api.MailboxActionActionMove:
		kind = sqlite.MailIntentMove
	case api.MailboxActionActionArchive:
		kind = sqlite.MailIntentArchive
	case api.MailboxActionActionDelete:
		kind = sqlite.MailIntentDelete
	case api.MailboxActionActionMarkAsJunk, api.MailboxActionActionMarkNotJunk:
		kind = sqlite.MailIntentMove
		if folder == nil {
			destination, err := engine.SpamDestination(ctx, owner, action.Action == api.MailboxActionActionMarkNotJunk)
			if err != nil {
				return mailErrorResponse(err)
			}
			folder = &destination
		}
	default:
		return errorResponse(api.CoreErrorCodeInvalidRequest, "MailboxAction "+string(action.Action)+" doesn't go store first")
	}
	options := router.IntentOptions{OperationID: deref(action.OperationID), Undo: action.UndoTitle != nil, UndoTitle: deref(action.UndoTitle)}
	if action.UndoWindowMs != nil {
		options.UndoWindow = time.Duration(*action.UndoWindowMs) * time.Millisecond
	}
	before := lastChangeSeq(ctx, db)
	dispatch, err := r.PerformIntentWith(ctx, kind, action.MessageID, folder, options)
	if err != nil {
		return intentErrorResponse(err)
	}
	c.announceRouterWrite(ctx, db, before, owner)
	out := mailIntentDispatch(dispatch)
	out.NotBefore = undoWindowEnd(ctx, db, dispatch.OperationID)
	return okResponse(api.Result{MailIntentDispatch: out})
}

// storeFirstAction: a MailboxAction that names the router's members goes store first (deletePermanently never does).
func storeFirstAction(action api.MailboxAction) bool {
	return action.Action != api.MailboxActionActionDeletePermanently &&
		(action.OperationID != nil || action.UndoWindowMs != nil || action.UndoTitle != nil)
}

// undoWindowEnd is when a change still inside its undo window may leave (notBefore), nil when it may leave now.
func undoWindowEnd(ctx context.Context, db *sqlite.DB, operationID string) *float64 {
	record, err := db.MailIntent(ctx, operationID)
	if err != nil || record == nil || record.NotBefore == nil || record.State != sqlite.MailIntentPending || record.Route != nil ||
		*record.NotBefore <= sqlite.TimeSeconds(time.Now()) {
		return nil
	}
	at := *record.NotBefore
	return &at
}

// intentEnded is the router's Config.Ended: a pass ended a change outside its request (MailIntentEnded).
func (c *core) intentEnded(account string, d router.Dispatch) {
	c.emit(api.CoreEvent{MailIntentEnded: &api.MailIntentEnded{AccountID: account, Dispatch: *mailIntentDispatch(d)}})
}

// lastChangeSeq is the change log's last seq (0 when it can't be read).
func lastChangeSeq(ctx context.Context, db *sqlite.DB) int64 {
	seq, err := db.LastChangeSeq(ctx)
	if err != nil {
		return 0
	}
	return seq
}

// announceRouterWrite wakes the hosts' change replay after a router request or pass wrote the log past before: one
// MailboxChanged per account at the log's last seq (the router's own Changed hook is nil in the core).
func (c *core) announceRouterWrite(ctx context.Context, db *sqlite.DB, before int64, accounts ...string) {
	after := lastChangeSeq(ctx, db)
	if after <= before {
		return
	}
	seen := map[string]bool{}
	for _, account := range accounts {
		if account != "" && !seen[account] {
			seen[account] = true
			c.emitMailboxChanged(account, "", after)
		}
	}
}

// intentAccounts are the accounts of the journal rows operationIDs name (unknown ones left out).
func intentAccounts(ctx context.Context, db *sqlite.DB, operationIDs ...string) []string {
	out := []string{}
	for _, operationID := range operationIDs {
		if record, err := db.MailIntent(ctx, operationID); err == nil && record != nil {
			out = append(out, record.AccountID)
		}
	}
	return out
}
