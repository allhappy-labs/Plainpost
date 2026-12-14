package ffi

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	calnode "github.com/allhappy-labs/plainpost/services/core/calendar/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	"github.com/allhappy-labs/plainpost/services/core/engine/wake"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/mirror"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
)

// The Node route's calendar engine (phase 7 plan, P7-n1; decisions 4, 5 and 9 for Node accounts):
// core/calendar/nodeclient's Engine over the core's Node lanes (node_lane.go) and core-calendar.sqlite's Node cache
// (calendar_store.go). Calls answer from the cache on either role; submits go to the Node on the writer (a reader
// submits CalendarCapabilities only, calendarReaderSubmits). On the writer the engine's pass joins the core's wake
// group as "calendar-node": the receipt follow loop, the 5-minute refresh of subscribed windows and the background
// reads a call queued run there, so they stop at suspend and run in a RunFor window like the jobs loop.
//
// Which Node account carries a Node-backed account's calendar: calendarNodeAccount (#76). The account's source names
// its Node, and the client (running or not: its last start's config is kept after a stop) whose config names that
// Node carries it, through that client's Node account. An account no source names a Node for (the paired Node's
// CalendarCapabilities, a removed account's old ledger) goes through the primary client's: the first live
// membership's. Before any start (and on a reader core, which has no client) nothing is sent: the local account ID
// isn't a Node account, and asking custody with it could reach whichever Node account happens to carry that ID. Both
// hosts start a client for every live membership (CoreNodeClientBridge, ServiceNodeClient).

// calendarNodeAccount is the custody Node account whose session carries accountID's calendar (tests stand in for a
// started client).
var calendarNodeAccount = defaultCalendarNodeAccount

func defaultCalendarNodeAccount(c *core, ctx context.Context, accountID string) (string, error) {
	n := c.existingNodeClients()
	if n == nil {
		return "", errCalendarNoNodeClient
	}
	if accountID != "" {
		nodeID, err := c.calendarNodeScope(ctx, accountID)
		if err != nil {
			return "", err
		}
		if nodeID != "" {
			if nodeAccount := c.nodeAccountFor(nodeID); nodeAccount != "" {
				return nodeAccount, nil
			}
			// The account's Node has no client here (its membership ended): nothing to send it through.
			return "", errCalendarNoNodeClient
		}
	}
	if st := n.primary(); st != nil {
		if config, started := st.client.Config(); started && config.NodeAccountID != "" {
			return config.NodeAccountID, nil
		}
	}
	return "", errCalendarNoNodeClient
}

// errCalendarNoNodeClient answers a Node calendar send before the core's Node client has started.
var errCalendarNoNodeClient = unavailableProblem("the Node client hasn't started: no Node account to ask")

// nodeCalendarLoop is one core's "calendar-node" member of its wake group.
type nodeCalendarLoop struct {
	nudge  wake.Signal
	engine atomic.Pointer[calnode.Engine]
	once   sync.Once
}

var coreNodeCalendarLoops sync.Map // *core → *nodeCalendarLoop

func (c *core) nodeCalendarLoop() *nodeCalendarLoop {
	value, _ := coreNodeCalendarLoops.LoadOrStore(c, &nodeCalendarLoop{})
	return value.(*nodeCalendarLoop)
}

// coreNodeTransport is nodeclient.Transport over the core's lane for the account's Node.
type coreNodeTransport struct{ c *core }

func (t coreNodeTransport) Send(ctx context.Context, account string, request nodeclient.Request) (nodeclient.Response, error) {
	if fake := t.c.debugCalendarNodeFor(account); fake != nil {
		return fake.Send(ctx, request) // DebugSeedCalendar's fake Node (debug_calendar.go)
	}
	nodeAccount, err := calendarNodeAccount(t.c, ctx, account)
	if err != nil {
		return nodeclient.Response{}, err
	}
	// Never follow an old ledger through a custody client started for another Node.
	expected, err := t.c.calendarNodeScope(ctx, account)
	if err != nil {
		return nodeclient.Response{}, err
	}
	ledger, done, err := t.c.calendarStore(ctx)
	if err != nil {
		return nodeclient.Response{}, err
	}
	recorded, err := ledger.NodeIntentNode(ctx, account)
	done()
	if err != nil {
		return nodeclient.Response{}, err
	}
	if recorded != "" {
		expected = recorded
	}
	check, err := (nodeCustody{t.c}).Check(ctx, nodeAccount)
	if err != nil {
		return nodeclient.Response{}, err
	}
	if expected == "" || check.NodeID.String() != expected {
		return nodeclient.Response{}, unavailableProblem("calendar operation belongs to another Node")
	}
	session, err := t.c.nodeSessionFor(ctx, account, nodeAccount)
	if err != nil {
		return nodeclient.Response{}, err
	}
	request.Caller = nodeclient.CallerService
	return session.Proxy(ctx, request)
}

// nodeCalendarEngine is the Node route's CalendarEngine.
type nodeCalendarEngine struct {
	c      *core
	engine *calnode.Engine
}

func openNodeCalendar(c *core) (CalendarEngine, error) {
	writer := c.config.Role == api.CoreRoleWriter
	loop := c.nodeCalendarLoop()
	engine := calnode.New(calnode.Config{
		Transport: coreNodeTransport{c},
		Store: func(ctx context.Context) (calnode.Store, func(), error) {
			db, release, err := c.calendarStore(ctx)
			if err != nil {
				return nil, nil, err
			}
			return db, release, nil
		},
		Clock:  c.nodeLaneOptions().Clock,
		Writer: writer,
		// DebugSeedCalendar's fetchRetryMs (debug hooks only); zero everywhere else: the engine's FetchRetry.
		FetchRetry: c.debugCalendarFetchRetry,
		Changed: func(account string, scope calnode.Scope, operations []string) {
			c.emitCalendarChanged(account, api.CalendarChangedScope(scope), operations)
			if scope == calnode.ScopeReceipts {
				// An operation recorded under an account that is no longer Node-backed (removed after it sent) is
				// answered through the Node's accounts (calendarsqlite.NodeIntents): its representative hears it.
				if heir, ok := c.nodeCalendarHeir(context.Background(), account, false); ok {
					c.emitCalendarChanged(heir, api.CalendarChangedScope(scope), operations)
				}
			}
		},
		Nudge: loop.nudge.Notify,
		Log: func(message string) {
			// As the direct engine's (calendar_direct.go): a closing core's last pass meets its files closing under it
			// ("the core is closing", a cancelled schema read): that's the close, not news.
			if c.ctx.Err() == nil {
				c.log(api.LogEventLevelInfo, message, "")
			}
		},
	})
	if writer {
		loop.engine.Store(engine)
		loop.once.Do(func() {
			c.jobs.loops.Add("calendar-node", wake.Loop{Nudge: &loop.nudge, Gap: calnode.RefreshInterval}, func(ctx context.Context) time.Duration {
				if e := loop.engine.Load(); e != nil {
					return e.Pass(ctx)
				}
				return 0
			})
		})
		loop.nudge.Notify() // a follow the ledger carried over runs at once
	}
	return &nodeCalendarEngine{c: c, engine: engine}, nil
}

// Close ends the engine (the core's close).
func (n *nodeCalendarEngine) Close() {
	loop := n.c.nodeCalendarLoop()
	loop.engine.CompareAndSwap(n.engine, nil)
	n.engine.Close()
	coreNodeCalendarLoops.Delete(n.c)
}

// core-calendar.sqlite is the engine's store.
var _ calnode.Store = (*calendarsqlite.DB)(nil)

func init() {
	registerCalendarEngine(api.CalendarRouteNode, openNodeCalendar)
	// lifecycle(background) ends the subscriptions (core-api-v1's CalendarRefresh); the loop itself stops at suspend
	// with the core's wake group. The Mac service never backgrounds: its subscriptions end with their lease.
	registerLifecycleHook(lifecycleHook{Name: "calendar-node", Notify: func(c *core, state int32) func() {
		if state != LifecycleForeground {
			if e := c.nodeCalendarLoop().engine.Load(); e != nil {
				e.EndSubscriptions()
			}
		}
		return nil
	}})
}

// nodeCalendarProblem answers an engine error: a *nodeclient.Problem as calendar_failed with its category and code;
// any other error passes.
func nodeCalendarProblem(err error) error {
	var p *calnode.Problem
	if !errors.As(err, &p) {
		return err
	}
	problem := &CalendarProblem{Category: api.CalendarWireProblemCategory(p.Kind.Category()), Message: p.Error()}
	if code := p.Kind.Code(); code != "" {
		value := api.CalendarWireProblemCode(code)
		problem.Code = &value
	}
	return problem
}

// accountProblem is an account's problem in a merged answer, or the error that fails the whole request.
func accountProblem(err error) (*api.CalendarWireProblem, error) {
	var problem *CalendarProblem
	if errors.As(nodeCalendarProblem(err), &problem) {
		return problem.wire(), nil
	}
	return nil, err
}

func (n *nodeCalendarEngine) Answer(ctx context.Context, call CalendarCall) (api.Result, error) {
	result, err := n.answer(ctx, call)
	if err != nil {
		return api.Result{}, nodeCalendarProblem(err)
	}
	return result, nil
}

func (n *nodeCalendarEngine) answer(ctx context.Context, call CalendarCall) (api.Result, error) {
	e, r := n.engine, call.Request
	switch call.Kind {
	case api.CalendarIngestKind:
		// P7-u3: the Node ingests its own mail; a Node-backed account's forward has nothing to do.
		return api.Result{Accepted: &api.Accepted{}}, nil

	case api.CalendarAccessKind:
		state, err := e.Access(ctx, r.CalendarAccess.AccountID)
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{CalendarAccessResult: &api.CalendarAccessResult{AccountID: r.CalendarAccess.AccountID, Route: api.CalendarRouteNode,
			State: api.CalendarAccessState(state)}}, nil

	case api.CalendarConnectionsKind:
		shared := n.sharedNodeAccounts(ctx, call.AccountIDs)
		byAccount := make(map[string]api.CalendarAccountConnections, len(call.AccountIDs))
		for _, id := range call.AccountIDs {
			if _, ok := shared[id]; ok {
				continue
			}
			entry := api.CalendarAccountConnections{AccountID: id, Route: api.CalendarRouteNode, Connections: []api.CalendarWireConnection{}}
			connections, err := e.Connections(ctx, id)
			if err != nil {
				if entry.Problem, err = accountProblem(err); err != nil {
					return api.Result{}, err
				}
			}
			for _, connection := range connections {
				entry.Connections = append(entry.Connections, apiConnection(connection))
			}
			byAccount[id] = entry
		}
		return api.Result{CalendarConnectionsResult: &api.CalendarConnectionsResult{Accounts: sharedConnections(call.AccountIDs, shared, byAccount)}}, nil

	case api.CalendarWindowKind:
		w := r.CalendarWindow
		window, err := wireWindow(w.Window)
		if err != nil {
			return api.Result{}, err
		}
		events := []api.CalendarWindowEvent{}
		shared := n.sharedNodeAccounts(ctx, call.AccountIDs)
		byAccount := make(map[string]api.CalendarAccountState, len(call.AccountIDs))
		for _, id := range call.AccountIDs {
			if _, ok := shared[id]; ok {
				continue
			}
			var hidden []string
			for _, ref := range w.Hidden {
				if ref.AccountID == id {
					hidden = append(hidden, ref.CalendarID)
				}
			}
			state := api.CalendarAccountState{AccountID: id, Route: api.CalendarRouteNode}
			view, err := e.Window(ctx, id, window, hidden, w.ShowDeclined)
			if err != nil {
				if state.Problem, err = accountProblem(err); err != nil {
					return api.Result{}, err
				}
				state.Stale = true
				byAccount[id] = state
				continue
			}
			state.Stale = view.Stale
			if view.Cached {
				if view.RefreshedAt != "" {
					state.RefreshedAt = &view.RefreshedAt
				}
				coverage := view.Coverage
				state.Coverage = &coverage
			}
			for _, event := range view.Events {
				events = append(events, apiWindowEvent(id, event))
			}
			byAccount[id] = state
		}
		return api.Result{CalendarWindowResult: &api.CalendarWindowResult{Events: events, Accounts: sharedStates(call.AccountIDs, shared, byAccount)}}, nil

	case api.CalendarEventKind:
		event, err := e.Event(ctx, r.CalendarEvent.AccountID, r.CalendarEvent.EventID)
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{CalendarEventResult: &api.CalendarEventResult{Event: apiEvent(event)}}, nil

	case api.CalendarInvitationsKind:
		invitations, err := e.Invitations(ctx, r.CalendarInvitations.AccountID, r.CalendarInvitations.MessageIDs)
		if err != nil {
			return api.Result{}, err
		}
		out := make([]api.CalendarWireInvitation, 0, len(invitations))
		for _, invitation := range invitations {
			out = append(out, apiInvitation(invitation))
		}
		return api.Result{CalendarInvitationsResult: &api.CalendarInvitationsResult{Invitations: out}}, nil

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
		account := ""
		if r.CalendarCapabilities.AccountID != nil {
			account = *r.CalendarCapabilities.AccountID
		} else {
			membership := ""
			if r.CalendarCapabilities.NodeAccountID != nil {
				membership = *r.CalendarCapabilities.NodeAccountID
			}
			var err error
			if account, err = n.pairedNodeAccount(ctx, membership); err != nil {
				return api.Result{}, err
			}
			if account == "" {
				// No account is Node-backed yet (the device's first Direct→Node move reads the Node's Google client
				// ID), or none on the named membership's Node: that Node's own session answers (the device's first
				// membership's without one), and nothing is cached (there is no account to hold it).
				caps, err := calnode.NewClient(pairedNodeTransport{c: n.c, nodeAccountID: membership}, "").Capabilities(ctx)
				if err != nil {
					return api.Result{}, err
				}
				return api.Result{CalendarCapabilitiesResult: apiCapabilities(caps)}, nil
			}
		}
		caps, err := e.Capabilities(ctx, account)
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
		shared := n.sharedNodeAccounts(ctx, call.AccountIDs)
		byAccount := make(map[string]api.CalendarAccountState, len(call.AccountIDs))
		for _, id := range call.AccountIDs {
			if _, ok := shared[id]; ok {
				continue // its Node's calendar refreshes once, through the representative
			}
			state := api.CalendarAccountState{AccountID: id, Route: api.CalendarRouteNode}
			refreshed, err := e.Refresh(ctx, id, window, r.CalendarRefresh.Subscribe)
			if err != nil {
				if ctx.Err() != nil {
					return api.Result{}, ctx.Err()
				}
				if state.Problem, err = accountProblem(err); err != nil {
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
			byAccount[id] = state
		}
		return api.Result{CalendarRefreshResult: &api.CalendarRefreshResult{Accounts: sharedStates(call.AccountIDs, shared, byAccount)}}, nil

	case api.CalendarConfigureKind:
		command := r.CalendarConfigure.Command.CalendarConfigureNode
		if command == nil {
			return api.Result{}, &CalendarProblem{Category: api.CalendarWireProblemCategoryInvalidRequest,
				Message: "a Node-backed account's calendar is configured on its Node (the node command)"}
		}
		result, err := e.Configure(ctx, r.CalendarConfigure.AccountID, wireConnectionCommand(command.Command))
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{CalendarConnectionResult: apiConnectionResult(result)}, nil

	case api.CalendarDisconnectKind:
		d := r.CalendarDisconnect
		result, err := e.Disconnect(ctx, d.AccountID, wire.CalendarDisconnectCommand{OperationID: d.OperationID, ConnectionID: d.ConnectionID,
			ExpectedGeneration: uint64(d.ExpectedGeneration)})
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
		known, err := e.Follow(ctx, f.AccountID, wireCommand(f.Command))
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{CalendarFollowOperationResult: &api.CalendarFollowOperationResult{OperationID: f.OperationID, Known: known}}, nil
	}
	return api.Result{}, unavailableProblem("the Node calendar doesn't answer " + call.Kind)
}

// sharedNodeAccounts answers, for a merged request, the Node-backed accounts whose calendar another requested account
// already carries, each mapped to that representative (P7-u1). Several mail accounts on one Node share the Node's one
// calendar, so a merged week over all of them would show every event once per account. Per Node, the representative
// is the account pairedNodeAccount's rule picks (the Node's first Node-backed account, by account ID) when it was
// requested, else the first requested account of that Node; the others answer no events and no connections, with the
// representative's state. A store that can't be read leaves every account as it is.
func (n *nodeCalendarEngine) sharedNodeAccounts(ctx context.Context, ids []string) map[string]string {
	if len(ids) < 2 {
		return nil
	}
	db, release, err := n.c.readStore(ctx)
	if err != nil {
		return nil
	}
	defer release()
	accounts, err := db.NodeAccountStatuses(ctx)
	if err != nil {
		return nil
	}
	nodeOf := make(map[string]string, len(accounts))
	first := map[string]string{} // node → its first Node-backed account (NodeAccountStatuses is ordered by account ID)
	for _, a := range accounts {
		if a.NodeID == "" {
			continue
		}
		nodeOf[a.AccountID] = a.NodeID
		if _, ok := first[a.NodeID]; !ok {
			first[a.NodeID] = a.AccountID
		}
	}
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		requested[id] = true
	}
	representative := map[string]string{} // node → the requested account that carries its calendar
	for _, id := range ids {
		node, ok := nodeOf[id]
		if !ok {
			continue
		}
		if _, chosen := representative[node]; chosen {
			continue
		}
		if requested[first[node]] {
			representative[node] = first[node]
		} else {
			representative[node] = id
		}
	}
	var shared map[string]string
	for _, id := range ids {
		node, ok := nodeOf[id]
		if !ok || representative[node] == id {
			continue
		}
		if shared == nil {
			shared = map[string]string{}
		}
		shared[id] = representative[node]
	}
	return shared
}

// sharedStates lists every requested account's state in request order: an account that shares its Node's calendar
// with a representative answers the representative's state under its own ID.
func sharedStates(ids []string, shared map[string]string, byAccount map[string]api.CalendarAccountState) []api.CalendarAccountState {
	states := make([]api.CalendarAccountState, 0, len(ids))
	for _, id := range ids {
		if representative, ok := shared[id]; ok {
			state := byAccount[representative]
			state.AccountID = id
			states = append(states, state)
			continue
		}
		states = append(states, byAccount[id])
	}
	return states
}

// sharedConnections lists every requested account's connections in request order: an account that shares its Node's
// calendar lists none (they are the representative's) and carries the representative's problem, so a Node that can't
// be read never reads as "no calendars" through another account.
func sharedConnections(ids []string, shared map[string]string, byAccount map[string]api.CalendarAccountConnections) []api.CalendarAccountConnections {
	out := make([]api.CalendarAccountConnections, 0, len(ids))
	for _, id := range ids {
		if representative, ok := shared[id]; ok {
			out = append(out, api.CalendarAccountConnections{AccountID: id, Route: api.CalendarRouteNode,
				Connections: []api.CalendarWireConnection{}, Problem: byAccount[representative].Problem})
			continue
		}
		out = append(out, byAccount[id])
	}
	return out
}

// nodeCalendarMailArrived is decision 9's new-calendar-mail trigger for Node-backed accounts (P7-n1 risk c): a mirror
// pass names the new messages it committed with a calendar part, and the Node calendar engine reads those messages'
// invitations again and refreshes the Node's one calendar once, through its representative (the Node's Node-backed
// accounts by account ID, pairedNodeAccount's rule, the first holding a subscription). Mail without a calendar part
// changes nothing. With no Node calendar engine open nothing is cached or subscribed: a later read fetches.
func (c *core) nodeCalendarMailArrived(ctx context.Context, nodeID string, mail []mirror.CalendarMail) {
	if len(mail) == 0 {
		return
	}
	value, ok := coreNodeCalendarLoops.Load(c)
	if !ok {
		return
	}
	e := value.(*nodeCalendarLoop).engine.Load()
	if e == nil {
		return
	}
	messages := map[string][]string{}
	for _, m := range mail {
		messages[m.AccountID] = append(messages[m.AccountID], m.MessageID)
	}
	var accounts []string
	if db, release, err := c.readStore(ctx); err == nil {
		statuses, err := db.NodeAccountStatuses(ctx)
		release()
		if err == nil {
			for _, a := range statuses {
				if a.NodeID != "" && strings.EqualFold(a.NodeID, nodeID) {
					accounts = append(accounts, a.AccountID)
				}
			}
		}
	}
	e.MailArrived(accounts, messages)
}

// calendarNodeScope uses the mail source, never the globally started custody client, for ownership.
func (c *core) calendarNodeScope(ctx context.Context, account string) (string, error) {
	if c.debugCalendarNodeFor(account) != nil {
		return debugSeededNodeID, nil // DebugSeedCalendar's fake Node (debug_calendar.go)
	}
	db, release, err := c.readStore(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	accounts, err := db.NodeAccountStatuses(ctx)
	if err != nil {
		return "", err
	}
	for _, a := range accounts {
		if a.AccountID == account {
			return a.NodeID, nil
		}
	}
	return "", nil
}

// nodeCalendarHeir is the Node-backed account that answers for account's Node operations once account is no longer
// Node-backed (removed, or its source purged): the first remaining account of its recorded Node. ok is false
// when no other is, when the store can't be read, and (unless evenIfNodeBacked) while account is still Node-backed.
func (c *core) nodeCalendarHeir(ctx context.Context, account string, evenIfNodeBacked bool) (string, bool) {
	heir, err := c.nodeCalendarHeirResult(ctx, account, evenIfNodeBacked)
	return heir, err == nil && heir != ""
}

func (c *core) nodeCalendarHeirResult(ctx context.Context, account string, evenIfNodeBacked bool) (string, error) {
	db, release, err := c.readStore(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	accounts, err := db.NodeAccountStatuses(ctx)
	if err != nil {
		return "", err
	}
	node, err := c.calendarNodeScope(ctx, account)
	if err != nil {
		return "", err
	}
	ledger, done, err := c.calendarStore(ctx)
	if err != nil {
		return "", err
	}
	recorded, err := ledger.NodeIntentNode(ctx, account)
	done()
	if err != nil {
		return "", err
	}
	if recorded != "" {
		node = recorded
	}
	if node == "" {
		return "", nil
	}
	heir := ""
	for _, a := range accounts {
		if a.AccountID == account {
			if !evenIfNodeBacked && a.NodeID == node {
				return "", nil
			}
			continue
		}
		if heir == "" && a.NodeID == node {
			heir = a.AccountID
		}
	}
	return heir, nil
}

// pairedNodeAccount is the account CalendarCapabilities{pairedNode} asks through: the first Node-backed account (by
// account ID), "" when there is none (pairedNodeTransport answers then). With membership (a Node account, #76) only
// the accounts whose source names that membership's client's Node count; a membership with no client here (or one
// that never started) is unavailable, never another Node's answer.
func (n *nodeCalendarEngine) pairedNodeAccount(ctx context.Context, membership string) (string, error) {
	nodeID := ""
	if membership != "" {
		var err error
		if nodeID, err = n.c.membershipNodeID(membership); err != nil {
			return "", err
		}
	}
	db, release, err := n.c.readStore(ctx)
	var mismatch *store.SchemaMismatchError
	if errors.As(err, &mismatch) {
		return "", nil // the store isn't there yet: no account is Node-backed
	}
	if err != nil {
		return "", err
	}
	defer release()
	accounts, err := db.NodeAccountStatuses(ctx)
	if err != nil {
		return "", err
	}
	for _, account := range accounts {
		if nodeID == "" || strings.EqualFold(account.NodeID, nodeID) {
			return account.AccountID, nil
		}
	}
	return "", nil
}

// membershipNodeID is the Node of nodeAccountID's client (its last start's config), errCalendarNoNodeClient when the
// core has no started client for that membership.
func (c *core) membershipNodeID(nodeAccountID string) (string, error) {
	n := c.existingNodeClients()
	if n == nil {
		return "", errCalendarNoNodeClient
	}
	st := n.get(nodeAccountID)
	if st == nil {
		return "", errCalendarNoNodeClient
	}
	nodeID := st.nodeID()
	if nodeID == "" {
		return "", errCalendarNoNodeClient
	}
	return nodeID, nil
}

// pairedNodeTransport sends on a Node session (a started client's custody Node account, as NodeProxyRequest does)
// for CalendarCapabilities{pairedNode} when no Node-backed account can answer: nodeAccountID's client when the request
// names a membership (#76), else the primary client's. It names no local account; before the client has started
// nothing is sent (errCalendarNoNodeClient).
type pairedNodeTransport struct {
	c             *core
	nodeAccountID string
}

func (t pairedNodeTransport) Send(ctx context.Context, _ string, request nodeclient.Request) (nodeclient.Response, error) {
	nodeAccount := t.nodeAccountID
	if nodeAccount != "" {
		if _, err := t.c.membershipNodeID(nodeAccount); err != nil {
			return nodeclient.Response{}, err
		}
	} else {
		var err error
		if nodeAccount, err = calendarNodeAccount(t.c, ctx, ""); err != nil {
			return nodeclient.Response{}, err
		}
	}
	session, err := t.c.nodeSession(ctx, nodeAccount)
	if err != nil {
		return nodeclient.Response{}, err
	}
	request.Caller = nodeclient.CallerService
	return session.Proxy(ctx, request)
}

// --- node-calendar-v1 ↔ core-api-v1's calendarWire copies ---

func wireWindow(w api.CalendarWireWindow) (calendar.Window, error) {
	start, err := time.Parse(time.RFC3339Nano, w.Start)
	if err != nil {
		return calendar.Window{}, &CalendarProblem{Category: api.CalendarWireProblemCategoryInvalidRequest, Message: "window.start isn't an RFC 3339 time"}
	}
	end, err := time.Parse(time.RFC3339Nano, w.End)
	if err != nil {
		return calendar.Window{}, &CalendarProblem{Category: api.CalendarWireProblemCategoryInvalidRequest, Message: "window.end isn't an RFC 3339 time"}
	}
	return calendar.Window{Start: start.UTC(), End: end.UTC(), Timezone: w.Timezone}, nil
}

func apiEventTime(t calendar.CalendarTime) api.CalendarWireEventTime {
	return api.CalendarWireEventTime{Kind: api.CalendarWireTimeKind(t.Kind), Value: t.Value, Timezone: t.Timezone}
}

func apiEvent(e wire.CalendarEvent) api.CalendarWireEvent {
	out := api.CalendarWireEvent{ID: e.ID, Revision: e.Revision, Sequence: int64(e.Sequence), Stamp: e.Stamp, Title: e.Title, Location: e.Location,
		Notes: e.Notes, Start: apiEventTime(e.Start), End: apiEventTime(e.End), Recurring: e.Recurring, Cancelled: e.Cancelled,
		AttendeeAddress: e.AttendeeAddress, CanEditOccurrence: e.CanEditOccurrence, CanEditSeries: e.CanEditSeries, CanRespond: e.CanRespond,
		DisabledReason: e.DisabledReason, ThreadID: e.ThreadID, MessageID: e.MessageID, ProviderLink: e.ProviderLink, ConnectionID: e.ConnectionID,
		CalendarID: e.CalendarID, RecurrenceID: e.RecurrenceID, Organizer: e.Organizer, ConferenceURL: e.ConferenceURL}
	if e.Response != "" {
		response := api.CalendarWireResponse(e.Response)
		out.Response = &response
	}
	return out
}

func apiWindowEvent(account string, e calnode.WindowEvent) api.CalendarWindowEvent {
	out := api.CalendarWindowEvent{AccountID: account, Color: e.Color, StartInstant: e.Times.Start.UnixMilli(), EndInstant: e.Times.End.UnixMilli(),
		Event: apiEvent(e.Event)}
	if e.Times.StartDay != "" && e.Times.EndDay != "" { // an all-day event: its days in the window's zone
		start, end := e.Times.StartDay, e.Times.EndDay
		out.StartDay, out.EndDay = &start, &end
	}
	return out
}

func apiConnection(c wire.CalendarConnection) api.CalendarWireConnection {
	out := api.CalendarWireConnection{ID: c.ID, Generation: int64(c.Generation), Kind: api.CalendarWireProvider(c.Kind), SendingMailbox: c.SendingMailbox,
		AttendeeAddress: c.AttendeeAddress, Delivery: api.CalendarWireDelivery(c.Delivery), Enabled: c.Enabled,
		Calendars: make([]api.CalendarWireCollection, 0, len(c.Calendars))}
	for _, x := range c.Calendars {
		out.Calendars = append(out.Calendars, api.CalendarWireCollection{ID: x.ID, Name: x.Name, Color: x.Color, Timezone: x.Timezone,
			Writable: x.Writable, Scheduling: x.Scheduling, Meet: x.Meet})
	}
	return out
}

func apiInvitation(i wire.CalendarInvitation) api.CalendarWireInvitation {
	out := api.CalendarWireInvitation{ID: string(i.ID), EventID: string(i.Event), MessageID: i.MessageID, UID: i.UID, Organizer: i.Organizer,
		AttendeeAddress: i.AttendeeAddress, RecurrenceID: i.RecurrenceID, Method: i.Method, Revision: i.Revision,
		State: api.CalendarWireInvitationState(i.State), Sequence: int64(i.Sequence), Stamp: i.Stamp, Title: i.Title, Location: i.Location,
		MeetingURL: i.MeetingURL}
	if i.Start != nil {
		start := apiEventTime(*i.Start)
		out.Start = &start
	}
	if i.End != nil {
		end := apiEventTime(*i.End)
		out.End = &end
	}
	if i.CalendarEventID != nil {
		id := string(*i.CalendarEventID)
		out.CalendarEventID = &id
	}
	return out
}

func apiReceipt(r wire.CalendarReceipt) api.CalendarWireReceipt {
	return api.CalendarWireReceipt{OperationID: r.OperationID, Owner: api.CalendarWireDelivery(r.Owner), Calendar: api.CalendarWireStepState(r.Calendar),
		Delivery: api.CalendarWireStepState(r.Delivery), Code: r.Code, EventID: string(r.Event), Revision: r.Revision}
}

func apiCapabilities(c wire.CalendarCapabilities) *api.CalendarCapabilitiesResult {
	out := &api.CalendarCapabilitiesResult{Enabled: c.Enabled, Version: int64(c.Version), Providers: make([]api.CalendarWireProvider, 0, len(c.Providers)),
		Google: api.CalendarWireGoogleAvailability{Configured: c.Google.Configured, ClientID: c.Google.ClientID}}
	for _, p := range c.Providers {
		out.Providers = append(out.Providers, api.CalendarWireProvider(p))
	}
	return out
}

func apiConnectionResult(r wire.CalendarConnectionResult) *api.CalendarConnectionResult {
	out := &api.CalendarConnectionResult{OperationID: r.OperationID, Connection: apiConnection(r.Connection), State: api.CalendarWireStepState(r.State)}
	if r.Code != "" {
		code := api.CalendarConnectionCodeValue(r.Code)
		out.Code = &code
	}
	if r.ApprovalOrigin != "" {
		origin := r.ApprovalOrigin
		out.ApprovalOrigin = &origin
	}
	return out
}

func wireTime(kind api.CalendarWireTimeKind, value, zone string) calendar.CalendarTime {
	return calendar.CalendarTime{Kind: string(kind), Value: value, Timezone: zone}
}

func wireCommand(c api.CalendarWireCommand) calendar.Command {
	out := calendar.Command{OperationID: c.OperationID, Connection: calendar.ConnectionID(c.ConnectionID), Generation: uint64(c.Generation),
		Event: calendar.EventID(c.EventID), Invitation: calendar.InvitationID(c.InvitationID), Revision: c.Revision, Scope: calendar.Scope(c.Scope)}
	if c.Edit != nil {
		out.Edit = &calendar.Edit{Title: c.Edit.Title, Location: c.Edit.Location, Notes: c.Edit.Notes,
			Start: wireTime(c.Edit.Start.Kind, c.Edit.Start.Value, c.Edit.Start.Timezone), End: wireTime(c.Edit.End.Kind, c.Edit.End.Value, c.Edit.End.Timezone)}
	}
	if c.Response != nil {
		response := calendar.Participation(*c.Response)
		out.Response = &response
	}
	if c.Create != nil {
		guests := c.Create.Guests
		if guests == nil {
			guests = []string{}
		}
		out.Create = &calendar.Create{Calendar: calendar.CalendarID(c.Create.CalendarID), Title: c.Create.Title, Location: c.Create.Location,
			Notes: c.Create.Notes, Start: wireTime(c.Create.Start.Kind, c.Create.Start.Value, c.Create.Start.Timezone),
			End: wireTime(c.Create.End.Kind, c.Create.End.Value, c.Create.End.Timezone), Repeat: string(c.Create.Repeat), Guests: guests,
			Conference: string(c.Create.Conference)}
	}
	if c.TargetCalendarID != nil {
		target := calendar.CalendarID(*c.TargetCalendarID)
		out.TargetCalendar = &target
	}
	return out
}

func wireConnectionCommand(c api.CalendarWireConnectionCommand) wire.CalendarConnectionCommand {
	out := wire.CalendarConnectionCommand{OperationID: c.OperationID, ConnectionID: c.ConnectionID, ExpectedGeneration: uint64(c.ExpectedGeneration),
		Kind: calendar.ProviderKind(c.Kind), SendingMailboxID: c.SendingMailboxID, AttendeeAddress: c.AttendeeAddress}
	if g := c.Configuration.Google; g != nil {
		out.Configuration.Google = &wire.CalendarGoogleConfiguration{AuthorizationCode: g.AuthorizationCode, CodeVerifier: g.CodeVerifier,
			ClientID: g.ClientID, RedirectURI: g.RedirectURI}
	}
	if d := c.Configuration.Caldav; d != nil {
		origins := d.ApprovedRedirectOrigins
		if origins == nil {
			origins = []string{}
		}
		out.Configuration.CalDAV = &wire.CalendarCalDAVConfiguration{Endpoint: d.Endpoint, Username: d.Username, Password: d.Password,
			ApprovedRedirectOrigins: origins}
	}
	return out
}
