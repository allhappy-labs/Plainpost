package ffi

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/mirror"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// LoadOlderMail (scroll past the window, docs/plans/2026-12-02-scroll-past-window-design.md, phase 2): a list that
// reached the end of the device's rows loads the next page of older mail of the account-folder whose edge holds it
// back (sqlite.OlderMailEdges, BlockingEdge). The call names no mode: each source of windowed mail pages its own
// accounts (olderMailStep: a Sync Node account through its mirror's PageOlder, a Direct account through the device
// sync engine's PageOlder, design decision 3). The step's state (edge, continuation, failure) is the store's, so any
// core reads it (MailboxRows.older); only the writer runs a step, the iPhone in process and the Mac over XPC.
//
// A view's edge (Starred, Muted, a list's Unread only; the design's "Device views page too") steps through the same
// sources: a Sync Node account's mirror reads one view page (PageOlderView), a Direct mailbox's engine one search page
// below the view's floor (PageOlderView).

// olderMailSplitPages is how many steps a split tab's call reads while a step brings no row to the tab.
const olderMailSplitPages = 3

// olderMailViewSteps is how many steps a call on a list with view edges reads while a step brings the list no row: a
// Direct account view pages one mailbox a step, and a mailbox with nothing to find costs a step.
const olderMailViewSteps = 8

// errNoOlderMailSource: no source pages the folder's account now (no Node client runs for its Node, or none serves
// it): the step failed, as an unreachable Node does.
var errNoOlderMailSource = errors.New("ffi: no source pages the folder's older mail now")

// olderMailFlight is one running step of an account-folder; a second call while it runs waits for it.
type olderMailFlight struct {
	done   chan struct{}
	result olderMailStepResult
	err    error
}

// olderMailStepResult is what one step did: Loaded messages new to the device; Exhausted, the folder is whole.
type olderMailStepResult struct {
	Loaded    int
	Exhausted bool
}

// olderMailFlights are a core's running steps, by account-folder.
type olderMailFlights struct {
	mu      sync.Mutex
	flights map[sqlite.AccountFolder]*olderMailFlight
}

var coreOlderMail sync.Map // *core → *olderMailFlights

func (c *core) olderMailFlights() *olderMailFlights {
	value, _ := coreOlderMail.LoadOrStore(c, &olderMailFlights{flights: map[sqlite.AccountFolder]*olderMailFlight{}})
	return value.(*olderMailFlights)
}

func closeOlderMail(c *core) { coreOlderMail.Delete(c) }

// stepOnce runs step for folder unless one runs already, whose outcome it answers instead.
func (s *olderMailFlights) stepOnce(ctx context.Context, folder sqlite.AccountFolder,
	step func(context.Context) (olderMailStepResult, error)) (olderMailStepResult, error) {
	s.mu.Lock()
	if flight := s.flights[folder]; flight != nil {
		s.mu.Unlock()
		select {
		case <-flight.done:
			return flight.result, flight.err
		case <-ctx.Done():
			return olderMailStepResult{}, ctx.Err()
		}
	}
	flight := &olderMailFlight{done: make(chan struct{})}
	s.flights[folder] = flight
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.flights, folder)
		s.mu.Unlock()
		close(flight.done)
	}()
	flight.result, flight.err = step(ctx)
	return flight.result, flight.err
}

func (c *core) loadOlderMail(ctx context.Context, r api.LoadOlderMail) api.ResponseEnvelope {
	held, release, err := c.holdStoreForRead(ctx, true)
	if err != nil {
		return readFailure(ctx, err)
	}
	defer release()
	db := c.sync.store
	if db == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
	}
	rows, err := rowsQuery(r.Query, sqlite.GroupConversations)
	if err != nil {
		return readFailure(held, err)
	}
	folders, err := db.ListFolders(held, rows)
	if err != nil {
		return readFailure(held, err)
	}
	clock := c.nodeLaneOptions().Clock
	force := r.Force != nil && *r.Force
	pages := 1
	if rows.Split != nil {
		pages = olderMailSplitPages
	}
	if slices.ContainsFunc(folders, func(folder sqlite.AccountFolder) bool { return folder.View != "" }) {
		pages = olderMailViewSteps
	}
	// filters: the host shows only some of the list's rows (Unread only). unfiltered: a step paged a folder whole
	// under it (a Node without view pages waits at the folder's own edge), so its page may bring no row the list
	// shows; from is the cut the call started at.
	filters := rows.List.UnreadOnly || rows.Split != nil && rows.Split.UnreadOnly
	unfiltered := false
	var from float64
	loaded := 0
	for page := 0; page < pages; page++ {
		edges, err := db.ListOlderMailEdges(held, rows)
		if err != nil {
			return readFailure(held, err)
		}
		blocking, ok := sqlite.BlockingEdge(edges)
		if !ok {
			break
		}
		if page == 0 {
			from = blocking.Cut
		}
		if blocking.FailedAt != nil && !force && secondsOf(clock.Now()) < *blocking.FailedAt+sqlite.OlderMailRetryDelay {
			break // a scroll within the retry delay: answer the failure as it stands
		}
		force = false // a tap retries once; a further page of a split tab is a step like any other
		if filters && blocking.View == "" {
			unfiltered = true // a step of the folder's own (it answers shown, false if it fails)
		}
		// One flight per folder (or view) however the list spells its Inbox.
		flight := sqlite.AccountFolder{AccountID: blocking.AccountID, Path: sqlite.NodeMirrorFolderKey(blocking.Path), View: blocking.View}
		result, err := c.olderMailFlights().stepOnce(held, flight, func(ctx context.Context) (olderMailStepResult, error) {
			return c.olderMailStep(ctx, db, blocking.AccountFolder, rows)
		})
		if held.Err() != nil {
			return readFailure(held, held.Err())
		}
		if err != nil {
			break // recorded on the folder: older answers failed (a store that can't be read fails the answer below)
		}
		loaded += result.Loaded
		if page+1 == pages || pages == olderMailViewSteps && blocking.View == "" {
			break // a views' call goes on only while its steps page views: a folder's own page ends it
		}
		// A split tab or a view goes on while the step brought no row to the list.
		after, err := db.ListOlderMailEdges(held, rows)
		if err != nil {
			return readFailure(held, err)
		}
		next, more := sqlite.BlockingEdge(after)
		if !more || next.AccountFolder == blocking.AccountFolder && next.Cut == blocking.Cut {
			break // whole now, or a step that moved nothing (a source that doesn't page it now): ask again later
		}
		appeared, err := db.HasRowsBetween(held, rows, next.Cut, blocking.Cut)
		if err != nil {
			return readFailure(held, err)
		}
		if appeared {
			break
		}
	}
	older, err := c.olderMailAnswer(held, db, rows)
	if err != nil {
		return readFailure(held, err)
	}
	answer := &api.LoadOlderMailResult{Loaded: int64(loaded), Older: older}
	if unfiltered {
		shown, err := c.olderMailShown(held, db, rows, from)
		if err != nil {
			return readFailure(held, err)
		}
		answer.Shown = &shown
	}
	return okResponse(api.Result{LoadOlderMailResult: answer})
}

// olderMailShown reports whether rows' list now shows a row (under its filter) below from, the cut its call started
// at, and above where its edge is now (anywhere below when the list is whole): what the call brought it.
func (c *core) olderMailShown(ctx context.Context, db *sqlite.DB, rows sqlite.RowsQuery, from float64) (bool, error) {
	edges, err := db.ListOlderMailEdges(ctx, rows)
	if err != nil {
		return false, err
	}
	low := -math.MaxFloat64
	if blocking, ok := sqlite.BlockingEdge(edges); ok {
		low = blocking.Cut
	}
	if low >= from {
		return false, nil
	}
	return db.HasRowsBetween(ctx, rows, low, from)
}

// olderMailAnswer is the list's older mail as MailboxRows answers it on its last page.
func (c *core) olderMailAnswer(ctx context.Context, db *sqlite.DB, rows sqlite.RowsQuery) (*api.OlderMail, error) {
	edges, err := db.ListOlderMailEdges(ctx, rows)
	if err != nil {
		return nil, err
	}
	blocking, ok := sqlite.BlockingEdge(edges)
	if !ok {
		return nil, nil
	}
	older := &sqlite.OlderMail{}
	if blocking.FailedAt != nil {
		older = &sqlite.OlderMail{Failed: true, RetryAfter: *blocking.FailedAt + sqlite.OlderMailRetryDelay}
	}
	return olderMailState(older), nil
}

// olderMailStep reads one page of folder's older mail (or its view's, the view of rows' list) from the source of its
// account: a Sync Node account's through the mirror of the running Node client that serves its Node, a Direct
// account's through the device sync engine. A source failure is recorded on the folder (the mirror and the engine
// record their own; no source running is recorded here) and returned.
func (c *core) olderMailStep(ctx context.Context, db *sqlite.DB, folder sqlite.AccountFolder, rows sqlite.RowsQuery) (olderMailStepResult, error) {
	paging, nodeID, err := db.NodeMirrorPagingWindow(ctx, folder.AccountID)
	if err != nil {
		return olderMailStepResult{}, err
	}
	if paging == nil {
		return c.directOlderMailStep(ctx, db, folder, rows)
	}
	clock := c.nodeLaneOptions().Clock
	fail := func(cause error) (olderMailStepResult, error) {
		if ctx.Err() != nil {
			return olderMailStepResult{}, ctx.Err()
		}
		if err := db.RecordOlderMailFailure(context.WithoutCancel(ctx), folder, secondsOf(clock.Now())); err != nil {
			return olderMailStepResult{}, err
		}
		return olderMailStepResult{}, cause
	}
	nodeAccount := ""
	if clients := c.existingNodeClients(); clients != nil {
		for _, st := range clients.list() {
			if config, ok := st.client.Config(); ok && strings.EqualFold(config.NodeID, nodeID) && config.NodeAccountID != "" {
				nodeAccount = config.NodeAccountID
				break
			}
		}
	}
	if nodeAccount == "" {
		return fail(errNoOlderMailSource)
	}
	sess, err := c.nodeSession(ctx, nodeAccount)
	if err != nil {
		return fail(err)
	}
	client := mirror.NewClient(sess)
	c.keepNodeFeatures(db, nodeID, client) // submit_schedule_mail.go: the capability read lands in the store
	m := c.nodeSearchState().mirrorFor(db, nodeID, client, clock)
	var result mirror.PageOlderResult
	if folder.View == "" {
		result, err = m.PageOlder(ctx, folder.AccountID, folder.Path)
	} else {
		filter, ok := nodeViewFilter(folder, rows)
		if !ok {
			return olderMailStepResult{Exhausted: true}, nil // the list names no such view (now): nothing to page
		}
		result, err = m.PageOlderView(ctx, folder, filter)
	}
	if err != nil {
		return olderMailStepResult{}, err // the mirror recorded the failure
	}
	return olderMailStepResult{Loaded: result.Loaded, Exhausted: result.Exhausted || result.Closed || result.Unsupported}, nil
}

// nodeViewFilter is the Node's filter of folder's view in rows' list (false when the list names no such view): a
// muted view's roots are the account's roots in the list.
func nodeViewFilter(folder sqlite.AccountFolder, rows sqlite.RowsQuery) (mailmode.ViewFilter, bool) {
	switch {
	case folder.View == sqlite.ViewFlagged:
		return mailmode.ViewFilter{Kind: mailmode.ViewFilterFlagged}, true
	case folder.View == sqlite.ViewUnseen:
		return mailmode.ViewFilter{Kind: mailmode.ViewFilterUnseen}, true
	case sqlite.IsMutedView(folder.View):
		roots := mutedViewRoots(folder, rows)
		return mailmode.ViewFilter{Kind: mailmode.ViewFilterThread, Roots: roots}, roots != nil
	}
	return mailmode.ViewFilter{}, false
}

// mutedViewRoots are the roots of folder's muted view in rows' list, nil when the list's roots for the account name
// another view.
func mutedViewRoots(folder sqlite.AccountFolder, rows sqlite.RowsQuery) []string {
	if rows.Split != nil || rows.List.Kind != store.ListMuted {
		return nil
	}
	roots := sqlite.MutedViewRoots(rows.List, folder.AccountID)
	if len(roots) == 0 || len(roots) > mailmode.MaxViewFilterRoots || sqlite.MutedView(roots) != folder.View {
		return nil
	}
	return roots
}

// directOlderMailStep is olderMailStep for a windowed Direct mailbox: one page below its floor (or its view's)
// through the engine, which records its own failures. A folder that isn't one (now) has nothing to page.
func (c *core) directOlderMailStep(ctx context.Context, db *sqlite.DB, folder sqlite.AccountFolder, rows sqlite.RowsQuery) (olderMailStepResult, error) {
	var search provider.OlderSearch
	if folder.View != "" {
		switch {
		case folder.View == sqlite.ViewFlagged:
			search.Flagged = true
		case folder.View == sqlite.ViewUnseen:
			search.Unseen = true
		default:
			if search.HeaderRoots = mutedViewRoots(folder, rows); search.HeaderRoots == nil {
				return olderMailStepResult{Exhausted: true}, nil // the list names no such view (now): nothing to page
			}
		}
	}
	windowed, err := db.DirectOlderMailFolder(ctx, folder.AccountID, folder.Path)
	if err != nil {
		return olderMailStepResult{}, err
	}
	if windowed == nil {
		return olderMailStepResult{Exhausted: true}, nil // no windowed source holds the folder (now): nothing to page
	}
	engine := c.sync.engine
	if engine == nil {
		if err := db.RecordOlderMailFailure(context.WithoutCancel(ctx), folder, secondsOf(c.nodeLaneOptions().Clock.Now())); err != nil {
			return olderMailStepResult{}, err
		}
		return olderMailStepResult{}, errNoOlderMailSource
	}
	var result device.OlderPageResult
	if folder.View == "" {
		result, err = engine.PageOlder(ctx, folder.AccountID, windowed.Path)
	} else {
		result, err = engine.PageOlderView(ctx, folder.AccountID, windowed.Path, folder.View, search)
	}
	if err != nil {
		return olderMailStepResult{}, err
	}
	return olderMailStepResult{Loaded: result.Loaded, Exhausted: result.Exhausted}, nil
}

func init() {
	registerSubmit(submitSpec{Kind: api.LoadOlderMailKind, Has: func(r api.Request) bool { return r.LoadOlderMail != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeLaneGate(submitted); refused != nil {
				return *refused
			}
			if err := checkMailboxQuery(request.LoadOlderMail.Query); err != nil {
				return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
			}
			if request.LoadOlderMail.Query.List == api.MailboxQueryListSmartInbox {
				return errorResponse(api.CoreErrorCodeInvalidRequest, "LoadOlderMail doesn't page smartInbox (it has no folders)")
			}
			return c.loadOlderMail(ctx, *request.LoadOlderMail)
		},
	})
}
