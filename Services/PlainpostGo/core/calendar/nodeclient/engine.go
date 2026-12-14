package nodeclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/nodecache"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	corenode "github.com/allhappy-labs/plainpost/services/core/nodeclient"
)

// Store is the engine's part of core-calendar.sqlite (core/store/calendarsqlite's node_cache.go implements it): the
// Node accounts' cache and intent ledger.
type Store interface {
	NodeState(ctx context.Context, account string) (nodecache.State, bool, error)
	PutNodeCapabilities(ctx context.Context, account string, body []byte, at time.Time) error
	PutNodeConnections(ctx context.Context, account string, body []byte, at time.Time) error
	PutNodeWindow(ctx context.Context, account string, w nodecache.Window) error
	NodeWindow(ctx context.Context, account, key string) (nodecache.Window, bool, error)
	NodeWindowKeys(ctx context.Context, account string) ([]string, error)
	PutNodeEvent(ctx context.Context, account string, event nodecache.Event, at time.Time) error
	NodeEvent(ctx context.Context, account, eventID string) ([]byte, time.Time, bool, error)
	PutNodeInvitations(ctx context.Context, account string, byMessage map[string][]byte, at time.Time) error
	NodeInvitations(ctx context.Context, account string, messages []string) (map[string]nodecache.Invitations, error)
	ForgetNodeInvitations(ctx context.Context, account string) error
	AddNodeIntent(ctx context.Context, intent nodecache.Intent) (nodecache.Intent, bool, error)
	UpdateNodeIntent(ctx context.Context, intent nodecache.Intent) error
	DeleteNodeIntent(ctx context.Context, account, operation string) error
	NodeIntents(ctx context.Context, account string, operations []string) (map[string]nodecache.Intent, error)
	DueNodeIntents(ctx context.Context, now time.Time, limit int) ([]nodecache.Intent, error)
	NextNodeIntentCheck(ctx context.Context) (time.Time, bool, error)
	TrimNodeIntents(ctx context.Context, before time.Time) (int64, error)
}

// Scope is a calendarChanged scope (decision 5).
type Scope string

const (
	ScopeConnections Scope = "connections"
	ScopeWindow      Scope = "window"
	ScopeInvitations Scope = "invitations"
	ScopeReceipts    Scope = "receipts"
	ScopeAccess      Scope = "access"
)

// Timing (decision 9 and Swift's CalendarEventCreateModel).
const (
	// RefreshInterval is a subscribed window's refresh period: every 5 minutes while a window is visible.
	RefreshInterval = 5 * time.Minute
	// SubscriptionLease is how long a subscription lasts after its last CalendarRefresh{subscribe: true}: the apps
	// renew it, so a window nobody shows any more (an app that quit while the Mac service runs) stops refreshing.
	SubscriptionLease = 15 * time.Minute
	// RefreshFloor: a subscribe that renews the live subscription of the same window doesn't fetch again within it
	// (the Node's own provider throttle, MinRefreshInterval).
	RefreshFloor = 30 * time.Second
	// StaleAfter: a cached window older than this answers stale.
	StaleAfter = RefreshInterval + RefreshFloor
	// CapabilitiesTTL: a refresh reads the capabilities again when they're older.
	CapabilitiesTTL = time.Hour
	// InvitationsTTL: a call that finds a message's invitations older than this fetches them again in the background.
	InvitationsTTL = RefreshInterval
	// FetchRetry is the least time between two background fetches of the same thing.
	FetchRetry = 30 * time.Second
	// PendingInvitationRetries bounds how often a message the Node answered with a placeholder (pending_parse,
	// calendar_index_pending: not a final answer) is asked again on its own, every FetchRetry (5 minutes, then
	// InvitationsTTL applies as to any answer).
	PendingInvitationRetries = 10
	// UnknownGrace: just after a send, "unknown" may only mean the Node hasn't got to it yet.
	UnknownGrace = 30 * time.Second
	// FollowInterval is the follow loop's period once FollowDelays are used up.
	FollowInterval = 60 * time.Second
	// FollowSlowAfter: an operation followed this long is read every FollowSlowInterval.
	FollowSlowAfter    = time.Hour
	FollowSlowInterval = 15 * time.Minute
	// FollowGiveUp: an operation followed this long is abandoned (its last receipt stays readable).
	FollowGiveUp = 7 * 24 * time.Hour
	// LedgerKeep bounds settled/unknown intents and abandoned command bodies.
	// Abandoned metadata stays until account erasure, preventing a later resend.
	LedgerKeep = 30 * 24 * time.Hour
)

// FollowDelays are the follow loop's first waits after a send (Swift's followDelays, seconds).
var FollowDelays = []time.Duration{1, 1, 2, 2, 3, 5, 5, 10, 10, 15, 15, 30, 30, 30, 30}

// Ledger states and kinds (calendar_node_intents): core/calendar/nodecache's.
const (
	IntentFollowing = nodecache.Following
	IntentSettled   = nodecache.Settled
	IntentUnknown   = nodecache.Unknown
	IntentAbandoned = nodecache.Abandoned

	KindCreate   = nodecache.Create
	KindEdit     = nodecache.Edit
	KindResponse = nodecache.Response
)

// Config wires an engine.
type Config struct {
	Transport Transport
	// Store opens the calendar file for one operation and gives it back with release.
	Store func(ctx context.Context) (Store, func(), error)
	// Clock is the injected clock (nodeclient.Clock); Now is all the engine reads.
	Clock corenode.Clock
	// Writer: this core sends and keeps the cache (a reader core's engine answers calls from the file only).
	Writer bool
	// Changed hears calendarChanged (the core coalesces them).
	Changed func(account string, scope Scope, operationIDs []string)
	// Nudge asks the core's loop for a pass soon (background work was queued).
	Nudge func()
	// Log hears what the engine can't answer anyone about.
	Log func(message string)
	// FetchRetry, when set and positive, replaces the FetchRetry constant (DebugSeedCalendar's fetchRetryMs, debug
	// hooks only); nil or zero: FetchRetry.
	FetchRetry func() time.Duration
}

// Engine is the Node accounts' calendar in the core (decisions 4, 5 and 9): calls answer from the cache, submits go
// to the Node and keep the cache, and its loop pass follows receipts, refreshes subscribed windows and runs the
// background fetches a call asked for.
type Engine struct {
	cfg Config

	mu            sync.Mutex
	closed        bool
	subscriptions map[string]*subscription
	fetches       map[fetchKey]*fetch
	tried         map[fetchKey]time.Time
	// pendingAsks counts the re-asks of a message whose cached invitations are a Node placeholder (forgotten when the
	// answer is final, InvitationsTTL after the cap, or with the account's cached invitations).
	pendingAsks map[pendingKey]pendingAsks
	trimmedAt   time.Time
	// intents serializes the ledger's read-modify-write between a submit and the follow pass (never across I/O).
	intents sync.Mutex
}

type subscription struct {
	window    *calendar.Window
	until     time.Time
	lastFetch time.Time
}

type fetchKind int

const (
	fetchConnections fetchKind = iota
	fetchWindow
	fetchEvent
	fetchInvitations
)

type fetchKey struct {
	account string
	kind    fetchKind
	key     string
}

type pendingKey struct{ account, message string }

// pendingAsks: how often a placeholder was asked again, and when last.
type pendingAsks struct {
	asks int
	at   time.Time
}

type fetch struct {
	window   calendar.Window
	messages []string
}

// New is an engine over cfg.
func New(cfg Config) *Engine {
	if cfg.Changed == nil {
		cfg.Changed = func(string, Scope, []string) {}
	}
	if cfg.Nudge == nil {
		cfg.Nudge = func() {}
	}
	if cfg.Log == nil {
		cfg.Log = func(string) {}
	}
	return &Engine{cfg: cfg, subscriptions: map[string]*subscription{}, fetches: map[fetchKey]*fetch{}, tried: map[fetchKey]time.Time{},
		pendingAsks: map[pendingKey]pendingAsks{}}
}

// Close ends the engine: its pass does nothing more.
func (e *Engine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	e.subscriptions, e.fetches = map[string]*subscription{}, map[fetchKey]*fetch{}
}

func (e *Engine) now() time.Time { return e.cfg.Clock.Now().UTC() }

func (e *Engine) client(account string) *Client { return NewClient(e.cfg.Transport, account) }

// withStore runs fn on the calendar file.
func (e *Engine) withStore(ctx context.Context, fn func(Store) error) error {
	s, release, err := e.cfg.Store(ctx)
	if err != nil {
		return err
	}
	defer release()
	return fn(s)
}

// errReadOnly: a reader core's engine was asked to send.
var errReadOnly = problem(Unavailable, "the reader core doesn't talk to the Node")

// WindowKey is a window's cache key: its exact start, end and zone.
func WindowKey(w calendar.Window) string {
	return w.Start.UTC().Format(time.RFC3339Nano) + "|" + w.End.UTC().Format(time.RFC3339Nano) + "|" + w.Timezone
}

// --- Calls: the cache only (decision 5) ---

// AccessState is CalendarAccess's state for a Node account.
type AccessState string

const (
	AccessReady       AccessState = "ready"
	AccessConnect     AccessState = "connect"
	AccessUnavailable AccessState = "unavailable"
)

// Access answers from the cache, as Swift's CalendarAccessRoute decided: capabilities that say the calendar is off
// (or the Node needs an update) are unavailable; connections with an enabled, writable calendar are ready, others
// connect; connections never read are unavailable, and a background read is asked for.
func (e *Engine) Access(ctx context.Context, account string) (AccessState, error) {
	var state nodecache.State
	var ok bool
	if err := e.withStore(ctx, func(s Store) (err error) {
		state, ok, err = s.NodeState(ctx, account)
		return err
	}); err != nil {
		return "", err
	}
	if ok && state.Capabilities != nil {
		var caps wire.CalendarCapabilities
		if wire.DecodeFamily(state.Capabilities, "capabilities", &caps) != nil || !caps.Enabled || caps.Version != 1 {
			return AccessUnavailable, nil
		}
	}
	if !ok || state.Connections == nil {
		e.kick(fetchKey{account: account, kind: fetchConnections}, nil)
		return AccessUnavailable, nil
	}
	connections, err := decodeConnections(state.Connections)
	if err != nil {
		return AccessUnavailable, nil
	}
	for _, c := range connections {
		if c.Enabled && slices.ContainsFunc(c.Calendars, func(x wire.CalendarCollection) bool { return x.Writable }) {
			return AccessReady, nil
		}
	}
	return AccessConnect, nil
}

// Connections answers the cached connections; never read is unavailable (and a background read is asked for).
func (e *Engine) Connections(ctx context.Context, account string) ([]wire.CalendarConnection, error) {
	var state nodecache.State
	var ok bool
	if err := e.withStore(ctx, func(s Store) (err error) {
		state, ok, err = s.NodeState(ctx, account)
		return err
	}); err != nil {
		return nil, err
	}
	if !ok || state.Connections == nil {
		e.kick(fetchKey{account: account, kind: fetchConnections}, nil)
		return nil, problem(Unavailable, "the account's calendars haven't been read from the Node yet")
	}
	return decodeConnections(state.Connections)
}

// WindowEvent is one event of a window view: its calendar's colour and its times in the view.
type WindowEvent struct {
	Event wire.CalendarEvent
	Color string
	Times calendar.ResolvedTimes
}

// WindowView is an account's cached window.
type WindowView struct {
	Events []WindowEvent
	// Cached: the window was fetched; RefreshedAt and Coverage are the Node's for it.
	Cached      bool
	FetchedAt   time.Time
	RefreshedAt string
	Coverage    string
	Stale       bool
}

// Window answers an account's cached window: its events without the hidden calendars and, unless showDeclined, the
// declined ones, each with its calendar's colour and its times in the window's zone (calendar.ResolveTimes, decision
// 11; an event whose times don't resolve is left out). A window not fetched yet is empty and stale, and a background
// read is asked for; a cached one is stale once older than StaleAfter or not complete.
func (e *Engine) Window(ctx context.Context, account string, window calendar.Window, hidden []string, showDeclined bool) (WindowView, error) {
	view, err := time.LoadLocation(window.Timezone)
	if err != nil {
		return WindowView{}, problem(InvalidRequest, "the window's zone %q doesn't load", window.Timezone)
	}
	key := WindowKey(window)
	var cached nodecache.Window
	var ok bool
	var state nodecache.State
	if err := e.withStore(ctx, func(s Store) (err error) {
		if cached, ok, err = s.NodeWindow(ctx, account, key); err != nil {
			return err
		}
		state, _, err = s.NodeState(ctx, account)
		return err
	}); err != nil {
		return WindowView{}, err
	}
	if !ok {
		e.kick(fetchKey{account: account, kind: fetchWindow, key: key}, &fetch{window: window})
		return WindowView{Events: []WindowEvent{}, Stale: true}, nil
	}
	colors := map[string]string{}
	if state.Connections != nil {
		if connections, err := decodeConnections(state.Connections); err == nil {
			for _, c := range connections {
				for _, x := range c.Calendars {
					colors[x.ID] = x.Color
				}
			}
		}
	}
	out := WindowView{Events: []WindowEvent{}, Cached: true, FetchedAt: cached.FetchedAt, RefreshedAt: cached.RefreshedAt, Coverage: cached.Coverage}
	out.Stale = cached.Coverage != "complete" || e.now().Sub(cached.FetchedAt) > StaleAfter
	for _, row := range cached.Events {
		var event wire.CalendarEvent
		if err := json.Unmarshal(row.Body, &event); err != nil {
			e.cfg.Log("node calendar: a cached event doesn't decode: " + err.Error())
			continue
		}
		if slices.Contains(hidden, event.CalendarID) || (!showDeclined && event.Response == "declined") {
			continue
		}
		times, err := calendar.ResolveTimes(event.Start, event.End, view)
		if err != nil {
			e.cfg.Log("node calendar: event " + event.ID + ": " + err.Error())
			continue
		}
		out.Events = append(out.Events, WindowEvent{Event: event, Color: colors[event.CalendarID], Times: times})
	}
	return out, nil
}

// Event answers an account's most recently fetched copy of an event; one never fetched is unavailable, and a
// background read is asked for (calendarChanged{window} says it came).
func (e *Engine) Event(ctx context.Context, account, eventID string) (wire.CalendarEvent, error) {
	var body []byte
	var ok bool
	if err := e.withStore(ctx, func(s Store) (err error) {
		body, _, ok, err = s.NodeEvent(ctx, account, eventID)
		return err
	}); err != nil {
		return wire.CalendarEvent{}, err
	}
	if !ok {
		e.kick(fetchKey{account: account, kind: fetchEvent, key: eventID}, nil)
		return wire.CalendarEvent{}, problem(Unavailable, "event %q hasn't been read from the Node yet", eventID)
	}
	var event wire.CalendarEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return wire.CalendarEvent{}, &Problem{Kind: InvalidResponse, Message: "the cached event doesn't decode", Err: err}
	}
	return event, nil
}

// Invitations answers the cached invitations of the messages, in request order. A message never read, or read
// longer than InvitationsTTL ago, is fetched in the background (calendarChanged{invitations} says it came).
func (e *Engine) Invitations(ctx context.Context, account string, messageIDs []string) ([]wire.CalendarInvitation, error) {
	var cached map[string]nodecache.Invitations
	if err := e.withStore(ctx, func(s Store) (err error) {
		cached, err = s.NodeInvitations(ctx, account, messageIDs)
		return err
	}); err != nil {
		return nil, err
	}
	now := e.now()
	out := []wire.CalendarInvitation{}
	var missing []string
	for _, id := range messageIDs {
		entry, ok := cached[id]
		if !ok {
			missing = append(missing, id)
			continue
		}
		var list []wire.CalendarInvitation
		if err := json.Unmarshal(entry.Body, &list); err != nil {
			missing = append(missing, id)
			continue
		}
		if now.Sub(entry.FetchedAt) > InvitationsTTL || (pendingInvitations(list) && e.pendingAsk(account, id, false)) {
			missing = append(missing, id)
		}
		out = append(out, list...)
	}
	if len(missing) > 0 {
		e.kick(fetchKey{account: account, kind: fetchInvitations}, &fetch{messages: missing})
	}
	return out, nil
}

// Receipts answers from the intent ledger: the last receipt the Node gave for each operation, and as unknown the
// operations the Node said it never admitted and those this core never sent nor was handed (CalendarFollowOperation).
// An operation sent whose receipt hasn't been read yet is in neither list: the follow loop reads it, and
// calendarChanged{receipts} says when. One the follow gave up on (FollowGiveUp) is abandoned: its outcome is unknown
// for good (the Node may have applied it), nothing reads or sends it again, and its last receipt, if any, stays in
// receipts.
func (e *Engine) Receipts(ctx context.Context, account string, operationIDs []string) (receipts []wire.CalendarReceipt, unknown, abandoned []string, err error) {
	var rows map[string]nodecache.Intent
	if err := e.withStore(ctx, func(s Store) (err error) {
		rows, err = s.NodeIntents(ctx, account, operationIDs)
		return err
	}); err != nil {
		return nil, nil, nil, err
	}
	receipts, unknown, abandoned = []wire.CalendarReceipt{}, []string{}, []string{}
	for _, id := range operationIDs {
		row, ok := rows[id]
		if !ok || row.Unadmitted() {
			unknown = append(unknown, id)
			continue
		}
		if row.State == IntentAbandoned {
			abandoned = append(abandoned, id)
		}
		if row.Receipt != nil {
			var receipt wire.CalendarReceipt
			if err := wire.DecodeDefinition(row.Receipt, "receipt", &receipt); err != nil {
				return nil, nil, nil, &Problem{Kind: InvalidResponse, Message: "a stored receipt doesn't decode", Err: err}
			}
			receipts = append(receipts, receipt)
		}
	}
	return receipts, unknown, abandoned, nil
}

// --- Submits: the Node ---

// Capabilities reads the account's capabilities from the Node and caches them.
func (e *Engine) Capabilities(ctx context.Context, account string) (wire.CalendarCapabilities, error) {
	caps, err := e.client(account).Capabilities(ctx)
	if err != nil {
		return wire.CalendarCapabilities{}, err
	}
	if e.cfg.Writer {
		e.storeCapabilities(ctx, account, caps)
	}
	return caps, nil
}

func (e *Engine) storeCapabilities(ctx context.Context, account string, caps wire.CalendarCapabilities) {
	body, err := wire.EncodeFamily("capabilities", caps)
	if err == nil {
		var changed bool
		err = e.withStore(ctx, func(s Store) error {
			state, _, err := s.NodeState(ctx, account)
			if err != nil {
				return err
			}
			changed = !bytes.Equal(state.Capabilities, body)
			return s.PutNodeCapabilities(ctx, account, body, e.now())
		})
		if err == nil && changed {
			e.cfg.Changed(account, ScopeAccess, nil)
		}
	}
	if err != nil {
		e.cfg.Log("node calendar: caching capabilities: " + err.Error())
	}
}

// RefreshState is a refreshed account's window state.
type RefreshState struct {
	RefreshedAt string
	Coverage    string
}

// Refresh reads the account's connections (and capabilities, when older than CapabilitiesTTL) and, with a window,
// the window with refresh (the Node syncs stale connections first), into the cache. subscribe true keeps the window
// refreshed every RefreshInterval until SubscriptionLease after the last subscribe (a renewal of the same window
// within RefreshFloor of its last fetch doesn't fetch again); a refresh without it (absent or false) ends the
// account's subscription, as EndSubscriptions (lifecycle background) ends every one.
func (e *Engine) Refresh(ctx context.Context, account string, window *calendar.Window, subscribe *bool) (RefreshState, error) {
	if !e.cfg.Writer {
		return RefreshState{}, errReadOnly
	}
	now := e.now()
	e.mu.Lock()
	sub := e.subscriptions[account]
	renewal := subscribe != nil && *subscribe && sub != nil && sameOptionalWindow(sub.window, window) && now.Sub(sub.lastFetch) < RefreshFloor
	switch {
	case subscribe == nil || !*subscribe:
		// A refresh without subscribe ends the account's subscription (core-api-v1's CalendarRefresh).
		delete(e.subscriptions, account)
	default:
		if sub == nil || !sameOptionalWindow(sub.window, window) {
			sub = &subscription{window: window}
			e.subscriptions[account] = sub
		}
		sub.until = now.Add(SubscriptionLease)
	}
	e.mu.Unlock()
	if renewal {
		return e.cachedState(ctx, account, window)
	}
	state, err := e.refresh(ctx, account, window)
	if err == nil && subscribe != nil && *subscribe {
		e.mu.Lock()
		if current := e.subscriptions[account]; current != nil && sameOptionalWindow(current.window, window) {
			current.lastFetch = now
		}
		e.mu.Unlock()
	}
	return state, err
}

func sameOptionalWindow(a, b *calendar.Window) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return sameWindow(*a, *b)
}

// cachedState is a window's state from the cache (a renewal that didn't fetch).
func (e *Engine) cachedState(ctx context.Context, account string, window *calendar.Window) (RefreshState, error) {
	if window == nil {
		return RefreshState{}, nil
	}
	var cached nodecache.Window
	var ok bool
	if err := e.withStore(ctx, func(s Store) (err error) {
		cached, ok, err = s.NodeWindow(ctx, account, WindowKey(*window))
		return err
	}); err != nil || !ok {
		return RefreshState{}, err
	}
	return RefreshState{RefreshedAt: cached.RefreshedAt, Coverage: cached.Coverage}, nil
}

// refresh reads connections (capabilities when due) and the window into the cache.
func (e *Engine) refresh(ctx context.Context, account string, window *calendar.Window) (RefreshState, error) {
	client := e.client(account)
	var state nodecache.State
	if err := e.withStore(ctx, func(s Store) (err error) {
		state, _, err = s.NodeState(ctx, account)
		return err
	}); err != nil {
		return RefreshState{}, err
	}
	if state.Capabilities == nil || e.now().Sub(state.CapabilitiesAt) > CapabilitiesTTL {
		caps, err := client.Capabilities(ctx)
		if err != nil {
			return RefreshState{}, err
		}
		e.storeCapabilities(ctx, account, caps)
	}
	if err := e.fetchConnections(ctx, account); err != nil {
		return RefreshState{}, err
	}
	if window == nil {
		return RefreshState{}, nil
	}
	result, err := e.fetchWindow(ctx, account, *window, true)
	if err != nil {
		return RefreshState{}, err
	}
	return RefreshState{RefreshedAt: result.RefreshedAt, Coverage: result.Coverage}, nil
}

// fetchConnections reads the connections into the cache; a change is calendarChanged{connections, access}.
func (e *Engine) fetchConnections(ctx context.Context, account string) error {
	connections, err := e.client(account).Connections(ctx)
	if err != nil {
		return err
	}
	if connections == nil {
		connections = []wire.CalendarConnection{}
	}
	body, err := wire.EncodeCalendarJSON(connections)
	if err != nil {
		return err
	}
	var changed bool
	if err := e.withStore(ctx, func(s Store) error {
		state, _, err := s.NodeState(ctx, account)
		if err != nil {
			return err
		}
		changed = !bytes.Equal(state.Connections, body)
		return s.PutNodeConnections(ctx, account, body, e.now())
	}); err != nil {
		return err
	}
	if changed {
		e.cfg.Changed(account, ScopeConnections, nil)
		e.cfg.Changed(account, ScopeAccess, nil)
	}
	return nil
}

// fetchWindow reads a window into the cache; calendarChanged{window} follows every fetch (the week re-queries and
// sees its refreshedAt).
func (e *Engine) fetchWindow(ctx context.Context, account string, window calendar.Window, refresh bool) (wire.CalendarWindowResult, error) {
	result, err := e.client(account).Window(ctx, window, refresh)
	if err != nil {
		return wire.CalendarWindowResult{}, err
	}
	failures, err := wire.EncodeCalendarJSON(result.Failures)
	if err != nil {
		return wire.CalendarWindowResult{}, err
	}
	cached := nodecache.Window{Key: WindowKey(window), FetchedAt: e.now(), RefreshedAt: result.RefreshedAt, Coverage: result.Coverage,
		Failures: failures, Events: make([]nodecache.Event, 0, len(result.Events))}
	for _, event := range result.Events {
		body, err := wire.EncodeCalendarJSON(event)
		if err != nil {
			return wire.CalendarWindowResult{}, err
		}
		cached.Events = append(cached.Events, nodecache.Event{ID: event.ID, Body: body})
	}
	if err := e.withStore(ctx, func(s Store) error { return s.PutNodeWindow(ctx, account, cached) }); err != nil {
		return wire.CalendarWindowResult{}, err
	}
	e.cfg.Changed(account, ScopeWindow, nil)
	return result, nil
}

// Configure sends a connection command and reads the connections again.
func (e *Engine) Configure(ctx context.Context, account string, command wire.CalendarConnectionCommand) (wire.CalendarConnectionResult, error) {
	if !e.cfg.Writer {
		return wire.CalendarConnectionResult{}, errReadOnly
	}
	result, err := e.client(account).Configure(ctx, command)
	e.afterConnectionChange(ctx, account, err)
	return result, err
}

// Disconnect sends a disconnect command and reads the connections again.
func (e *Engine) Disconnect(ctx context.Context, account string, command wire.CalendarDisconnectCommand) (wire.CalendarConnectionResult, error) {
	if !e.cfg.Writer {
		return wire.CalendarConnectionResult{}, errReadOnly
	}
	result, err := e.client(account).Disconnect(ctx, command)
	e.afterConnectionChange(ctx, account, err)
	return result, err
}

// afterConnectionChange is decision 9's "the account's own commands settle": connections and the subscribed window
// are read again (in the background, so the command's answer doesn't wait for them).
func (e *Engine) afterConnectionChange(_ context.Context, account string, err error) {
	if err != nil && KindOf(err) != DeliveryUncertain && KindOf(err) != Conflict {
		return
	}
	e.forceKick(fetchKey{account: account, kind: fetchConnections}, nil)
	e.refreshSubscribedSoon(account)
}

// commandKind is the ledger kind of a command's one branch.
func commandKind(command calendar.Command) string {
	switch {
	case command.Create != nil:
		return KindCreate
	case command.Edit != nil:
		return KindEdit
	}
	return KindResponse
}

// mayHaveArrived: after these, the operation may be on the Node (Swift's save(): a lost answer, a rejected
// authentication, an unreadable 2xx and a 409 can all follow admission), so it is followed.
func mayHaveArrived(err error) bool {
	switch KindOf(err) {
	case DeliveryUncertain, Unauthorized, InvalidResponse, Conflict:
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// Command sends a create, edit or response, recorded in the ledger first (so a crash mid-send still follows it). A
// receipt is stored and followed until it settles. An answer that leaves the operation possibly on the Node
// (mayHaveArrived) keeps it followed and answers the error: CalendarReceipts then has it in neither list until the
// follow loop reads it. Any other failure means nothing reached the Node, and an operation this send added to the
// ledger leaves it again (CalendarReceipts answers it unknown).
func (e *Engine) Command(ctx context.Context, account string, command calendar.Command) (wire.CalendarReceipt, error) {
	if !e.cfg.Writer {
		return wire.CalendarReceipt{}, errReadOnly
	}
	body, err := wire.EncodeCalendarJSON(command)
	if err != nil {
		return wire.CalendarReceipt{}, &Problem{Kind: InvalidRequest, Message: "the command doesn't encode", Err: err}
	}
	now := e.now()
	var existed bool
	var prior nodecache.Intent
	e.intents.Lock()
	err = e.withStore(ctx, func(s Store) (err error) {
		prior, existed, err = s.AddNodeIntent(ctx, nodecache.Intent{Account: account, OperationID: command.OperationID, Kind: commandKind(command),
			Command: body, State: IntentFollowing, CreatedAt: now, UpdatedAt: now, NextCheck: now.Add(UnknownGrace)})
		return err
	})
	e.intents.Unlock()
	if err != nil {
		return wire.CalendarReceipt{}, err
	}
	if existed && prior.State == IntentAbandoned {
		return wire.CalendarReceipt{}, problem(DeliveryUncertain, "the operation was abandoned; it will not be sent again")
	}
	receipt, sendErr := e.client(account).Command(ctx, command)
	sent := e.now()
	storeCtx := context.WithoutCancel(ctx)
	switch {
	case sendErr == nil:
		// A deduped response answers with its canonical operation's receipt (returned as is, the dedupe signal); the
		// ledger keeps it under this operation, which the Node's operations/read also answers by.
		stored := receipt
		stored.OperationID = command.OperationID
		e.settle(storeCtx, account, command.OperationID, func(intent *nodecache.Intent) {
			intent.SentAt = sent
			e.applyReceipt(storeCtx, intent, stored, sent)
		})
		if !settled(stored) {
			// Its follow is due within FollowDelays[0]: the loop's pass may be waiting much longer (a subscription's
			// RefreshInterval), so it is asked to pass again (P7-seed: a create stayed pending for five minutes).
			e.cfg.Nudge()
		}
		return receipt, nil
	case mayHaveArrived(sendErr):
		e.settle(storeCtx, account, command.OperationID, func(intent *nodecache.Intent) {
			intent.SentAt, intent.State, intent.Checks = sent, IntentFollowing, 0
			intent.NextCheck = sent.Add(FollowDelays[0] * time.Second)
		})
		e.cfg.Nudge()
		return wire.CalendarReceipt{}, sendErr
	default:
		if !existed {
			e.intents.Lock()
			if err := e.withStore(storeCtx, func(s Store) error { return s.DeleteNodeIntent(storeCtx, account, command.OperationID) }); err != nil {
				e.cfg.Log("node calendar: dropping an unsent intent: " + err.Error())
			}
			e.intents.Unlock()
		}
		return wire.CalendarReceipt{}, sendErr
	}
}

// Follow takes over an app's pending create or response (decision 12): recorded in the ledger unless its operation
// is there already (a repeat is a no-op), and followed at once. It never sends the command. known says the ledger
// had it.
func (e *Engine) Follow(ctx context.Context, account string, command calendar.Command) (bool, error) {
	if !e.cfg.Writer {
		return false, errReadOnly
	}
	body, err := wire.EncodeCalendarJSON(command)
	if err != nil {
		return false, &Problem{Kind: InvalidRequest, Message: "the command doesn't encode", Err: err}
	}
	now := e.now()
	var existed bool
	e.intents.Lock()
	err = e.withStore(ctx, func(s Store) (err error) {
		_, existed, err = s.AddNodeIntent(ctx, nodecache.Intent{Account: account, OperationID: command.OperationID, Kind: commandKind(command),
			Command: body, State: IntentFollowing, CreatedAt: now, UpdatedAt: now, NextCheck: now})
		return err
	})
	e.intents.Unlock()
	if err == nil && !existed {
		e.cfg.Nudge()
	}
	return existed, err
}

// settle re-reads an intent and applies change under the ledger lock; the error is logged, and returned.
func (e *Engine) settle(ctx context.Context, account, operation string, change func(*nodecache.Intent)) error {
	e.intents.Lock()
	defer e.intents.Unlock()
	err := e.withStore(ctx, func(s Store) error {
		rows, err := s.NodeIntents(ctx, account, []string{operation})
		if err != nil {
			return err
		}
		intent, ok := rows[operation]
		if !ok {
			return nil
		}
		change(&intent)
		intent.UpdatedAt = e.now()
		return s.UpdateNodeIntent(ctx, intent)
	})
	if err != nil {
		e.cfg.Log("node calendar: ledger: " + err.Error())
	}
	return err
}

// settled: a receipt nothing more happens to (Swift isSettled): the calendar failed, or confirmed with its delivery
// done.
func settled(receipt wire.CalendarReceipt) bool {
	switch receipt.Calendar {
	case "failed":
		return true
	case "confirmed":
		return receipt.Delivery != "pending" && receipt.Delivery != "in_flight"
	}
	return false
}

// applyReceipt stores receipt on intent (ledger lock held) and announces what changed: the receipt always, the
// window once the calendar write settles, the invitations once a response settles.
func (e *Engine) applyReceipt(ctx context.Context, intent *nodecache.Intent, receipt wire.CalendarReceipt, now time.Time) {
	body, err := wire.EncodeDefinition("receipt", receipt)
	if err != nil {
		e.cfg.Log("node calendar: a receipt doesn't encode: " + err.Error())
		return
	}
	var previous wire.CalendarReceipt
	hadPrevious := intent.Receipt != nil && wire.DecodeDefinition(intent.Receipt, "receipt", &previous) == nil
	changed := !bytes.Equal(intent.Receipt, body)
	intent.Receipt = body
	if settled(receipt) {
		intent.State, intent.NextCheck = IntentSettled, time.Time{}
	} else {
		intent.State, intent.NextCheck = IntentFollowing, now.Add(followDelay(*intent, now))
		intent.Checks++
	}
	if !changed {
		return
	}
	operations := []string{intent.OperationID}
	e.cfg.Changed(intent.Account, ScopeReceipts, operations)
	calendarMoved := !hadPrevious || previous.Calendar != receipt.Calendar
	if calendarMoved && (receipt.Calendar == "confirmed" || receipt.Calendar == "failed") {
		e.refreshSubscribedSoon(intent.Account)
		if intent.Kind == KindResponse {
			e.forgetPendingAsks(intent.Account)
			if err := e.withStore(ctx, func(s Store) error { return s.ForgetNodeInvitations(ctx, intent.Account) }); err != nil {
				e.cfg.Log("node calendar: forgetting invitations: " + err.Error())
			}
			e.cfg.Changed(intent.Account, ScopeInvitations, nil)
		}
	}
}

// followDelay is the wait before an intent's next read: FollowDelays by checks, then FollowInterval, and
// FollowSlowInterval once it has been followed FollowSlowAfter.
func followDelay(intent nodecache.Intent, now time.Time) time.Duration {
	if now.Sub(intent.CreatedAt) > FollowSlowAfter {
		return FollowSlowInterval
	}
	if intent.Checks < len(FollowDelays) {
		return FollowDelays[intent.Checks] * time.Second
	}
	return FollowInterval
}

// MailArrived is decision 9's "new mail with calendar parts arrives" for one Node: messages are the new messages with
// a calendar part, by their own account. Only their invitations are read again (at once, whatever FetchRetry says;
// the rest of the invitation cache stays), and the Node's one calendar refreshes once: through the first of accounts
// (the Node's Node-backed accounts, its representative first, P7-u1) that holds a subscription, none when none does.
// Nothing reaches the network here: the loop's pass does the reads.
func (e *Engine) MailArrived(accounts []string, messages map[string][]string) {
	if !e.cfg.Writer {
		return
	}
	owners := make([]string, 0, len(messages))
	for account, ids := range messages {
		if len(ids) > 0 {
			owners = append(owners, account)
		}
	}
	slices.Sort(owners)
	for _, account := range owners {
		e.forceKick(fetchKey{account: account, kind: fetchInvitations}, &fetch{messages: slices.Compact(slices.Sorted(slices.Values(messages[account])))})
	}
	for _, account := range accounts {
		if e.Subscribed(account) {
			e.refreshSubscribedSoon(account)
			return
		}
	}
}

// refreshSubscribedSoon makes the account's subscription due now.
func (e *Engine) refreshSubscribedSoon(account string) {
	e.mu.Lock()
	sub := e.subscriptions[account]
	if sub != nil {
		sub.lastFetch = time.Time{}
	}
	e.mu.Unlock()
	if sub != nil {
		e.cfg.Nudge()
	}
}

// kick queues a background fetch a call asked for (a writer only), at most every FetchRetry for the same thing.
func (e *Engine) kick(key fetchKey, f *fetch) {
	e.queue(key, f, false)
}

// forceKick queues a fetch whatever FetchRetry says (a command changed what it reads).
func (e *Engine) forceKick(key fetchKey, f *fetch) {
	e.queue(key, f, true)
}

func (e *Engine) queue(key fetchKey, f *fetch, force bool) {
	if !e.cfg.Writer {
		return
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	if f == nil {
		f = &fetch{}
	}
	if force {
		delete(e.tried, key)
	}
	if existing := e.fetches[key]; existing != nil {
		// Fresh arrivals take the next bounded batch ahead of older queued reads.
		if force && len(f.messages) > 0 {
			existing.messages, f.messages = slices.Clone(f.messages), existing.messages
		}
		seen := make(map[string]bool, len(existing.messages)+len(f.messages))
		for _, id := range existing.messages {
			seen[id] = true
		}
		for _, id := range f.messages {
			if !seen[id] {
				existing.messages = append(existing.messages, id)
				seen[id] = true
			}
		}
		e.mu.Unlock()
		if force {
			e.cfg.Nudge()
		}
		return
	}
	e.fetches[key] = f
	e.mu.Unlock()
	e.cfg.Nudge()
}

// --- The loop's pass ---

// followBatch is how many due intents one pass reads.
const followBatch = 200

// Pass is the engine's loop pass (the core's wake group): due receipts, subscribed windows, queued fetches, and the
// ledger's trim once an hour. It answers how soon it wants the next pass (zero: nothing due).
func (e *Engine) Pass(ctx context.Context) time.Duration {
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed || !e.cfg.Writer {
		return 0
	}
	e.followDue(ctx)
	e.refreshSubscriptions(ctx)
	e.runFetches(ctx)
	e.trim(ctx)
	return e.nextDue(ctx)
}

// followDue reads the receipts of the due intents, by account.
func (e *Engine) followDue(ctx context.Context) {
	now := e.now()
	var due []nodecache.Intent
	if err := e.withStore(ctx, func(s Store) (err error) {
		due, err = s.DueNodeIntents(ctx, now, followBatch)
		return err
	}); err != nil {
		e.cfg.Log("node calendar: due receipts: " + err.Error())
		return
	}
	byAccount := map[string][]nodecache.Intent{}
	var accounts []string
	for _, intent := range due {
		if _, ok := byAccount[intent.Account]; !ok {
			accounts = append(accounts, intent.Account)
		}
		byAccount[intent.Account] = append(byAccount[intent.Account], intent)
	}
	for _, account := range accounts {
		if ctx.Err() != nil {
			return
		}
		e.followAccount(ctx, account, byAccount[account])
	}
}

func (e *Engine) followAccount(ctx context.Context, account string, due []nodecache.Intent) {
	ids := make([]string, len(due))
	for i, intent := range due {
		ids[i] = intent.OperationID
	}
	receipts, unknown, err := e.client(account).Receipts(ctx, ids)
	now := e.now()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		e.cfg.Log("node calendar: reading receipts: " + err.Error())
		for _, intent := range due {
			e.settle(ctx, account, intent.OperationID, func(row *nodecache.Intent) {
				if row.Followed() {
					row.Checks++
					row.NextCheck = now.Add(followDelay(*row, now))
				}
			})
		}
		// A Node that never answers again (removed, unreachable) still ends the follow.
		e.abandonExpired(ctx, account, due, now)
		return
	}
	byID := map[string]wire.CalendarReceipt{}
	for _, receipt := range receipts {
		byID[receipt.OperationID] = receipt
	}
	for _, intent := range due {
		id := intent.OperationID
		e.settle(ctx, account, id, func(row *nodecache.Intent) {
			if !row.Followed() {
				return
			}
			if receipt, ok := byID[id]; ok {
				e.applyReceipt(ctx, row, receipt, now)
				return
			}
			if slices.Contains(unknown, id) {
				graceFrom := row.SentAt
				if graceFrom.IsZero() {
					graceFrom = row.CreatedAt
				}
				switch {
				case row.Receipt != nil:
					// Pruned after it finished: quiet, and never sent again.
					row.State, row.NextCheck = IntentSettled, time.Time{}
				case now.Sub(graceFrom) < UnknownGrace:
					row.Checks++
					row.NextCheck = now.Add(followDelay(*row, now))
				default:
					row.State, row.NextCheck = IntentUnknown, time.Time{}
					e.cfg.Changed(account, ScopeReceipts, []string{id})
				}
				return
			}
			row.Checks++
			row.NextCheck = now.Add(followDelay(*row, now))
		})
	}
	e.abandonExpired(ctx, account, due, now)
}

// abandonExpired stops reading the operations followed past FollowGiveUp, whether or not their receipts could be read
// (their last receipt stays). Abandoned is terminal and Receipts says so; calendarChanged{receipts} names them once.
func (e *Engine) abandonExpired(ctx context.Context, account string, due []nodecache.Intent, now time.Time) {
	var given []string
	for _, intent := range due {
		if now.Sub(intent.CreatedAt) > FollowGiveUp {
			gave := false
			err := e.settle(ctx, account, intent.OperationID, func(row *nodecache.Intent) {
				if row.State == IntentFollowing {
					row.State, row.NextCheck, gave = IntentAbandoned, time.Time{}, true
				}
			})
			if gave && err == nil {
				given = append(given, intent.OperationID)
			}
		}
	}
	if len(given) > 0 {
		e.cfg.Changed(account, ScopeReceipts, given)
	}
}

// refreshSubscriptions refreshes every live subscription due (its last fetch RefreshInterval ago), and drops the
// expired ones.
func (e *Engine) refreshSubscriptions(ctx context.Context) {
	now := e.now()
	type job struct {
		account string
		window  *calendar.Window
	}
	var jobs []job
	e.mu.Lock()
	for account, sub := range e.subscriptions {
		if !now.Before(sub.until) {
			delete(e.subscriptions, account)
			continue
		}
		if now.Sub(sub.lastFetch) >= RefreshInterval {
			sub.lastFetch = now
			jobs = append(jobs, job{account: account, window: sub.window})
		}
	}
	e.mu.Unlock()
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].account < jobs[j].account })
	for _, j := range jobs {
		if ctx.Err() != nil {
			return
		}
		if _, err := e.refresh(ctx, j.account, j.window); err != nil {
			e.cfg.Log("node calendar: subscribed refresh: " + err.Error())
		}
	}
}

// fetchRetry is the least time between two background fetches of the same thing: FetchRetry unless the config
// overrides it.
func (e *Engine) fetchRetry() time.Duration {
	if e.cfg.FetchRetry != nil {
		if d := e.cfg.FetchRetry(); d > 0 {
			return d
		}
	}
	return FetchRetry
}

// runFetches runs the queued background fetches.
func (e *Engine) runFetches(ctx context.Context) {
	now := e.now()
	e.mu.Lock()
	var keys []fetchKey
	work := map[fetchKey]*fetch{}
	for key, f := range e.fetches {
		if tried, ok := e.tried[key]; ok && now.Sub(tried) < e.fetchRetry() {
			continue
		}
		keys = append(keys, key)
		work[key] = f
		delete(e.fetches, key)
		e.tried[key] = now
	}
	for key, tried := range e.tried {
		if now.Sub(tried) >= e.fetchRetry() && e.fetches[key] == nil {
			delete(e.tried, key)
		}
	}
	e.mu.Unlock()
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].account != keys[j].account {
			return keys[i].account < keys[j].account
		}
		if keys[i].kind != keys[j].kind {
			return keys[i].kind < keys[j].kind
		}
		return keys[i].key < keys[j].key
	})
	for _, key := range keys {
		if ctx.Err() != nil {
			return
		}
		if err := e.runFetch(ctx, key, work[key]); err != nil {
			e.cfg.Log("node calendar: background read: " + err.Error())
		}
	}
}

func (e *Engine) runFetch(ctx context.Context, key fetchKey, f *fetch) error {
	switch key.kind {
	case fetchConnections:
		return e.fetchConnections(ctx, key.account)
	case fetchWindow:
		_, err := e.fetchWindow(ctx, key.account, f.window, false)
		return err
	case fetchEvent:
		event, err := e.client(key.account).Event(ctx, key.key)
		if err != nil {
			return err
		}
		body, err := wire.EncodeCalendarJSON(event)
		if err != nil {
			return err
		}
		if err := e.withStore(ctx, func(s Store) error {
			return s.PutNodeEvent(ctx, key.account, nodecache.Event{ID: event.ID, Body: body}, e.now())
		}); err != nil {
			return err
		}
		e.cfg.Changed(key.account, ScopeWindow, nil)
		return nil
	case fetchInvitations:
		// A burst must leave time for receipts and subscriptions. Read at most one
		// batch per account per pass; remaining (or failed) IDs retry at FetchRetry.
		defer func() {
			if len(f.messages) > 0 {
				e.kick(key, &fetch{messages: f.messages})
			}
		}()
		if len(f.messages) > 0 {
			batch := f.messages[:min(len(f.messages), MaxBatchIDs)]
			invitations, err := e.client(key.account).Invitations(ctx, batch)
			if err != nil {
				return err
			}
			byMessage := map[string][]wire.CalendarInvitation{}
			for _, id := range batch {
				byMessage[id] = []wire.CalendarInvitation{}
			}
			for _, invitation := range invitations {
				if _, asked := byMessage[invitation.MessageID]; asked {
					byMessage[invitation.MessageID] = append(byMessage[invitation.MessageID], invitation)
				}
			}
			bodies := map[string][]byte{}
			var again []string
			for _, id := range batch {
				list := byMessage[id]
				body, err := wire.EncodeCalendarJSON(list)
				if err != nil {
					return err
				}
				bodies[id] = body
				// A placeholder isn't a final answer: ask again on its own (bounded) until it resolves.
				if pendingInvitations(list) {
					if e.pendingAsk(key.account, id, true) {
						again = append(again, id)
					}
				} else {
					e.pendingDone(key.account, id)
				}
			}
			changed := false
			if err := e.withStore(ctx, func(s Store) error {
				before, err := s.NodeInvitations(ctx, key.account, batch)
				if err != nil {
					return err
				}
				for id, body := range bodies {
					if old, ok := before[id]; !ok || !bytes.Equal(old.Body, body) {
						changed = true
					}
				}
				return s.PutNodeInvitations(ctx, key.account, bodies, e.now())
			}); err != nil {
				return err
			}
			f.messages = append(f.messages[len(batch):], again...)
			if changed {
				e.cfg.Changed(key.account, ScopeInvitations, nil)
			}
		}
	}
	return nil
}

// pendingInvitations: the Node's answer holds a placeholder (the message's calendar part isn't parsed yet, or its
// calendar is still on its first sync), not a final answer.
func pendingInvitations(list []wire.CalendarInvitation) bool {
	for _, invitation := range list {
		if invitation.State == "unresolved" &&
			(invitation.Revision == calendar.InvitationPendingParse || invitation.Revision == calendar.InvitationIndexPending) {
			return true
		}
	}
	return false
}

// pendingAsk says whether a message whose cached answer is a placeholder may be asked again (within
// PendingInvitationRetries); take counts the ask. A message at the cap is left to InvitationsTTL like any answer: once
// that passed since its last ask, it counts afresh.
func (e *Engine) pendingAsk(account, message string, take bool) bool {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	key := pendingKey{account, message}
	state := e.pendingAsks[key]
	if state.asks >= PendingInvitationRetries {
		if now.Sub(state.at) < InvitationsTTL {
			return false
		}
		state = pendingAsks{}
		delete(e.pendingAsks, key)
	}
	if take {
		e.pendingAsks[key] = pendingAsks{asks: state.asks + 1, at: now}
	}
	return true
}

// pendingDone forgets a message's re-asks once its answer is final.
func (e *Engine) pendingDone(account, message string) {
	e.mu.Lock()
	delete(e.pendingAsks, pendingKey{account, message})
	e.mu.Unlock()
}

// forgetPendingAsks forgets an account's re-asks (its cached invitations are gone).
func (e *Engine) forgetPendingAsks(account string) {
	e.mu.Lock()
	for key := range e.pendingAsks {
		if key.account == account {
			delete(e.pendingAsks, key)
		}
	}
	e.mu.Unlock()
}

// prunePendingAsks forgets the re-asks InvitationsTTL governs again (at the cap, or not asked again since: the
// message left the calls' view).
func (e *Engine) prunePendingAsks(now time.Time) {
	e.mu.Lock()
	for key, state := range e.pendingAsks {
		if now.Sub(state.at) >= InvitationsTTL {
			delete(e.pendingAsks, key)
		}
	}
	e.mu.Unlock()
}

// trim drops old ledger rows, once an hour.
func (e *Engine) trim(ctx context.Context) {
	now := e.now()
	e.mu.Lock()
	due := now.Sub(e.trimmedAt) >= time.Hour
	if due {
		e.trimmedAt = now
	}
	e.mu.Unlock()
	if !due {
		return
	}
	e.prunePendingAsks(now)
	if err := e.withStore(ctx, func(s Store) error {
		_, err := s.TrimNodeIntents(ctx, now.Add(-LedgerKeep))
		return err
	}); err != nil {
		e.cfg.Log("node calendar: trimming the ledger: " + err.Error())
	}
}

// nextDue is how soon the next pass is wanted: the soonest receipt read, subscription refresh or queued fetch.
func (e *Engine) nextDue(ctx context.Context) time.Duration {
	now := e.now()
	var next time.Time
	consider := func(at time.Time) {
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	_ = e.withStore(ctx, func(s Store) error {
		at, ok, err := s.NextNodeIntentCheck(ctx)
		if ok {
			consider(at)
		}
		return err
	})
	e.mu.Lock()
	for _, sub := range e.subscriptions {
		consider(sub.lastFetch.Add(RefreshInterval))
	}
	for key := range e.fetches {
		if tried, ok := e.tried[key]; ok {
			consider(tried.Add(e.fetchRetry()))
		} else {
			consider(now)
		}
	}
	e.mu.Unlock()
	if next.IsZero() {
		return 0
	}
	if wait := next.Sub(now); wait > time.Millisecond {
		return wait
	}
	return time.Millisecond
}

// EndSubscriptions ends every subscription (core-api-v1: lifecycle(background) ends them; the apps subscribe again
// when a window shows).
func (e *Engine) EndSubscriptions() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.subscriptions = map[string]*subscription{}
}

// Subscribed reports the account's live subscription (tests and diagnostics).
func (e *Engine) Subscribed(account string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	sub := e.subscriptions[account]
	return sub != nil && e.now().Before(sub.until)
}

func decodeConnections(body []byte) ([]wire.CalendarConnection, error) {
	var connections []wire.CalendarConnection
	if err := json.Unmarshal(body, &connections); err != nil {
		return nil, &Problem{Kind: InvalidResponse, Message: "the cached connections don't decode", Err: err}
	}
	return connections, nil
}
