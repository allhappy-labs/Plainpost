package ffi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/wake"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/mirror"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/reach"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/switcher"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/userrecords"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Node clients' lifecycle (P6-h0; phase 6 plan, decisions 1, 4 and 18; #76): NodeClientStart, NodeClientStop,
// NodeClientSetVaultOpen, NodeMirrorWake, NodeMirrorPassBefore and NodeMirrorPasses, and the NodeClientState and
// NodeMirrorCommitted events. A writer core runs one nodeclient.Client per live membership (core/nodeclient/client.go),
// keyed by the membership's Node account (config.nodeAccountID): NodeClientStart names every live membership, and a
// client the list no longer names stops and is forgotten. Each client holds one start's parts, built here over the
// core's own pieces:
//
//   - its lane (node_lane.go): every part's session is the lane of the config's Node account, and the lane records
//     into its Node's ActivityRecorder, the client's busy-lane signal;
//   - its mirror loop (core/nodeclient/mirror) over the accounts of its Node: its mirror per Node is the search's
//     (submit_node_search.go), so a search's on-demand mirroring and a pass share one pass lane;
//   - its reachability supervisor (core/nodeclient/reach) over the accounts whose source names config.NodeID
//     (nodeReachStore: its own node_client_status row, never another Node's), the router and the host facts;
//   - the intent router (submit_intents.go), made per store at startEngine, is shared: its sessions
//     (routerSessions) route each account's change to the running client of the account's Node, whose supervisor
//     says whether it is reachable. Restart recovery runs once per core process before the router's first dispatch
//     (router-v1), never per start;
//   - its side of the core's one switcher (setNodeSwitchSide; submit_switch.go), whose loop runs while any side is
//     installed;
//   - the user-record sync of its own membership's records (#76; userRecordTarget) on the clients' tick: a
//     "nodeClient" member of the core's wake group (c.jobs.loops, P6-j) runs each running client's pass in turn.
//
// The parts stop at NodeClientStop, at the lifecycle's suspend (they start again at foreground), around ResetStore
// and CarryOverHeld (they start again on the new store) and at Close. A stopped foreground-only client (the
// iPhone) still mirrors once in a RunFor window (the "nodeClient" RunFor participant) and for NodeMirrorPassBefore.
//
// Not wired here: no EndDirectWork hook (the hosts' change replay ends Direct work from sourceChanged, P6-e). The
// supervisors' flips are announced as MailboxChanged (reach.Config.MailboxChanged, P6-fb).

// nodeClientUserRecordTick is how often the running client's user-record sync looks (SyncIfDue decides).
const nodeClientUserRecordTick = time.Minute

// nodeClients is a writer core's Node clients, one per live membership, by Node account.
type nodeClients struct {
	// op serialises NodeClientStart's reconcile (each client's own ops are serialised by the client).
	op sync.Mutex

	mu      sync.Mutex
	clients map[string]*nodeClientState
	// order is the last NodeClientStart's configs' Node accounts: the first one's client is the primary (a calendar
	// with no Node of its own), and the first personal one's carries the user records of no Node-backed account.
	order []string
	// vaultOpen and lockdown are NodeClientSetVaultOpen's, kept across starts and given to every new client.
	vaultOpen, lockdown bool
	// nudge wakes the wake group's "nodeClient" member (a start, a local user-record write).
	nudge wake.Signal
	// memberAdded: the "nodeClient" loop is in c.jobs.loops.
	memberAdded bool
}

// nodeClientState is one membership's Node client and what its events report.
type nodeClientState struct {
	nodeAccountID string
	client        *nodeclient.Client

	mu                sync.Mutex
	status            reach.Status
	mirrorUnreachable bool
	// oneShot serialises the stopped client's own mirror passes (RunFor, NodeMirrorPassBefore).
	oneShot sync.Mutex
}

var coreNodeClients sync.Map // *core → *nodeClients

// nodeClients is the core's clients, made on first use.
func (c *core) nodeClients() *nodeClients {
	value, _ := coreNodeClients.LoadOrStore(c, &nodeClients{clients: map[string]*nodeClientState{}, vaultOpen: true})
	return value.(*nodeClients)
}

// existingNodeClients is the core's clients, or nil when none was ever asked for.
func (c *core) existingNodeClients() *nodeClients {
	if value, ok := coreNodeClients.Load(c); ok {
		return value.(*nodeClients)
	}
	return nil
}

// list is every client, the last start's order first, then by Node account.
func (n *nodeClients) list() []*nodeClientState {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]*nodeClientState, 0, len(n.clients))
	seen := map[string]bool{}
	for _, id := range n.order {
		if st := n.clients[id]; st != nil {
			out = append(out, st)
			seen[id] = true
		}
	}
	rest := make([]string, 0)
	for id := range n.clients {
		if !seen[id] {
			rest = append(rest, id)
		}
	}
	sort.Strings(rest)
	for _, id := range rest {
		out = append(out, n.clients[id])
	}
	return out
}

func (n *nodeClients) get(nodeAccountID string) *nodeClientState {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.clients[nodeAccountID]
}

// primary is the last start's first config's client.
func (n *nodeClients) primary() *nodeClientState {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.order) == 0 {
		return nil
	}
	return n.clients[n.order[0]]
}

// mayDispatch is NodeClientSetVaultOpen's gate (nodeclient.Client.MayDispatch's rule).
func (n *nodeClients) mayDispatch() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.vaultOpen && !n.lockdown
}

// running is the client's running parts, or nil.
func (st *nodeClientState) running() *nodeClientParts {
	parts, _ := st.client.Parts().(*nodeClientParts)
	return parts
}

// nodeID is the Node of the client's last start ("" before one).
func (st *nodeClientState) nodeID() string {
	config, _ := st.client.Config()
	return strings.ToLower(config.NodeID)
}

// addNodeClient makes nodeAccountID's client (once) with the vault state every client shares.
func (c *core) addNodeClient(n *nodeClients, nodeAccountID string) *nodeClientState {
	n.mu.Lock()
	defer n.mu.Unlock()
	if st := n.clients[nodeAccountID]; st != nil {
		return st
	}
	st := &nodeClientState{nodeAccountID: nodeAccountID, status: reach.StatusNoNode}
	st.client = nodeclient.NewClient(c.ctx, nodeclient.ClientOptions{
		Build:   func(config nodeclient.Config) (nodeclient.Parts, error) { return c.buildNodeClientParts(st, config) },
		Changed: func(bool) { c.emitNodeClientState(st) },
	})
	st.client.SetVaultOpen(n.vaultOpen, n.lockdown)
	n.clients[nodeAccountID] = st
	return st
}

// suspendNodeClient stops every running client's parts for reason (ResetStore's and CarryOverHeld's "store").
func (c *core) suspendNodeClient(reason string) {
	if n := c.existingNodeClients(); n != nil {
		for _, st := range n.list() {
			st.client.Suspend(reason)
		}
	}
}

// resumeNodeClient lifts reason's suspension; the parts start again on the current store.
func (c *core) resumeNodeClient(reason string) {
	if n := c.existingNodeClients(); n != nil {
		for _, st := range n.list() {
			if err := st.client.Resume(reason); err != nil {
				c.log(api.LogEventLevelWarning, "node client: "+err.Error(), "")
			}
		}
	}
}

// closeNodeClient stops every client for good and the switcher with them (closeStore, before the store closes).
func (c *core) closeNodeClient() {
	if value, ok := coreNodeClients.LoadAndDelete(c); ok {
		for _, st := range value.(*nodeClients).list() {
			st.client.Close()
		}
	}
	c.closeNodeSwitch()
}

// wakeNodeMirror wakes every running mirror loop (a switch flipped an account: the Go loops observe no store
// signal); false when none runs.
func (c *core) wakeNodeMirror(urgent bool) bool {
	n := c.existingNodeClients()
	if n == nil {
		return false
	}
	woke := false
	for _, st := range n.list() {
		if parts := st.running(); parts != nil {
			parts.loop.Wake(urgent)
			woke = true
		}
	}
	return woke
}

func (c *core) emitNodeClientState(st *nodeClientState) {
	st.mu.Lock()
	event := api.NodeClientState{NodeAccountID: st.nodeAccountID, NodeID: st.nodeID(), Running: st.client.Running(),
		Status: api.NodeClientStateStatus(st.status), MirrorUnreachable: st.mirrorUnreachable}
	st.mu.Unlock()
	c.emit(api.CoreEvent{NodeClientState: &event})
}

func clientConfig(config api.NodeClientConfig) nodeclient.Config {
	out := nodeclient.Config{NodeAccountID: config.NodeAccountID, NodeID: strings.ToLower(config.NodeID), Policy: string(config.Policy)}
	if config.Membership != nil {
		out.Membership = *config.Membership
	}
	if config.Audience != nil {
		out.Audience = string(*config.Audience)
	}
	out.ForegroundOnly = config.ForegroundOnly != nil && *config.ForegroundOnly
	out.MirrorWindow = config.MirrorWindow != nil && *config.MirrorWindow
	out.ApprovedDelivery = config.ApprovedDelivery != nil && *config.ApprovedDelivery
	return out
}

// MARK: - One start's parts

// nodeClientParts is one start's running pieces.
type nodeClientParts struct {
	c          *core
	st         *nodeClientState
	config     nodeclient.Config
	router     *router.Router
	loop       *mirror.Loop
	supervisor *reach.Supervisor
	sessions   nodeClientSessions

	stopStatus func()
	statusDone chan struct{}
}

func (c *core) buildNodeClientParts(st *nodeClientState, config nodeclient.Config) (nodeclient.Parts, error) {
	if c.config.Role != api.CoreRoleWriter {
		return nil, errors.New("the Node client runs in the writer core")
	}
	release := c.useStore()
	db, r := c.sync.store, c.sync.router
	release()
	if db == nil || r == nil {
		return nil, coreErr{api.CoreErrorCodeStoreUnavailable, "the core has no store open"}
	}
	clock := c.nodeLaneOptions().Clock
	lanes := c.nodeLanes()
	parts := &nodeClientParts{c: c, st: st, config: config, router: r,
		sessions: nodeClientSessions{c: c, nodeAccountID: config.NodeAccountID}}

	var window func(string) (int, bool)
	var windowDays func(string) (int, bool)
	if config.MirrorWindow {
		window = func(account string) (int, bool) {
			complete, limit, err := db.SyncPreferences(context.WithoutCancel(c.ctx), account)
			if err != nil || complete {
				return 0, false
			}
			return limit, true
		}
		windowDays = func(account string) (int, bool) {
			complete, _, err := db.SyncPreferences(context.WithoutCancel(c.ctx), account)
			if err != nil || complete {
				return 0, false
			}
			days, err := db.SyncKeepDays(context.WithoutCancel(c.ctx), account)
			if err != nil || days == nil || *days <= 0 {
				return 0, false
			}
			return *days, true
		}
	}
	search := c.nodeSearchState()
	search.setWindow(db, window, windowDays)
	parts.loop = mirror.NewLoop(mirror.LoopConfig{
		Store:    db,
		Sessions: parts.sessions.mirrorSession,
		MakeMirror: func(nodeID string, client *mirror.Client) *mirror.Mirror {
			c.keepNodeFeatures(db, nodeID, client) // submit_schedule_mail.go
			return search.mirrorFor(db, nodeID, client, clock)
		},
		AfterMirroring: func(ctx context.Context, accounts []string) {
			// A change waiting for the mirror to link its message can go now (DeviceNodeMailBridge's afterMirroring).
			if !st.client.MayDispatch() {
				return
			}
			for _, account := range accounts {
				r.DispatchPending(ctx, account)
			}
		},
		StatusChanged: func(unreachable bool) {
			st.mu.Lock()
			st.mirrorUnreachable = unreachable
			st.mu.Unlock()
			c.emitNodeClientState(st)
		},
		Committed: func(nodeID string, accounts []string, calendarMail []mirror.CalendarMail) {
			c.announceMirrorCommit(context.WithoutCancel(c.ctx), db, accounts)
			c.emit(api.CoreEvent{NodeMirrorCommitted: &api.NodeMirrorCommitted{NodeID: nodeID, AccountIDs: nonNil(accounts)}})
			c.nodeCalendarMailArrived(context.WithoutCancel(c.ctx), nodeID, calendarMail)
		},
		Clock: clock,
	})
	policy := reach.Production
	if config.Policy == string(api.NodeClientConfigPolicyDevice) {
		policy = reach.Device
	}
	var afterTick func(context.Context)
	if config.ApprovedDelivery {
		reconciler := router.NewApprovedSendReconciler(r)
		afterTick = reconciler.Sweep
	}
	grants := nodeClientGrants{c}
	activity := lanes.activityFor(config.NodeID)
	supervisor, err := reach.New(reach.Config{
		Store: nodeReachStore{DB: db, nodeID: config.NodeID}, Facts: storeFacts{c}, Sessions: parts.sessions, Router: r,
		Mirror: loopWaker{parts.loop}, Clock: clock, Policy: policy,
		// One Node's unauthorized episode drops that Node's session only.
		Invalidate:   func(context.Context) { c.invalidateNodeLanesOf(config.NodeID) },
		MayDispatch:  func(context.Context) bool { return st.client.MayDispatch() },
		LaneActivity: activity.Snapshot,
		AfterTick:    afterTick,
		// A flip the supervisor wrote is announced at once (P6-fb): the hosts' change replay reads its sourceChanged.
		MailboxChanged: func(account string, seq int64) { c.emitMailboxChanged(account, "", seq) },
		MayFallBack: func(ctx context.Context, account string) bool {
			may, err := grants.MayFallBack(ctx, account)
			return err == nil && may
		},
		Logf: func(format string, args ...any) {
			c.log(api.LogEventLevelInfo, "node client: "+fmt.Sprintf(format, args...), "")
		},
	})
	if err != nil {
		return nil, err
	}
	parts.supervisor = supervisor
	return parts, nil
}

// Start attaches the router's sessions, installs the client's switcher side and starts the loops.
func (p *nodeClientParts) Start(ctx context.Context) {
	c := p.c
	n := c.nodeClients()
	p.router.SetVaultOpen(n.mayDispatch())
	// The router's sessions route by Node to whichever client's parts run (routerSessions), so attaching them again
	// for another client changes nothing.
	p.router.Attach(routerSessions{c: c})
	c.setNodeSwitchSide(switcher.Side{Key: p.config.NodeAccountID, NodeID: p.config.NodeID,
		Sessions: clientSwitchSessions{c: c, config: p.config}})
	p.loop.Start(ctx)
	p.supervisor.Start(ctx)
	updates, cancel := p.supervisor.StatusUpdates()
	p.stopStatus, p.statusDone = cancel, make(chan struct{})
	go func(done chan struct{}) {
		defer close(done)
		defer safego.Recover("node client: status", c.backgroundFault) // FFI-1
		for status := range updates {
			p.st.mu.Lock()
			changed := p.st.status != status
			p.st.status = status
			p.st.mu.Unlock()
			if changed {
				c.emitNodeClientState(p.st)
			}
		}
	}(p.statusDone)
	c.addNodeClientMember(n)
	n.nudge.Notify()
}

// Stop ends the loops, removes the client's switcher side and, when no other client runs, detaches the router's
// sessions (Node-mode changes wait). The lanes stay.
func (p *nodeClientParts) Stop() {
	p.supervisor.Stop() // closes the status updates
	p.stopStatus()
	<-p.statusDone
	p.loop.Stop()
	p.c.setNodeSwitchSide(switcher.Side{Key: p.config.NodeAccountID})
	others := false
	if n := p.c.existingNodeClients(); n != nil {
		for _, st := range n.list() {
			if parts := st.running(); parts != nil && parts != p {
				others = true
			}
		}
	}
	if !others {
		p.router.Detach()
	}
}

// loopWaker is reach.MirrorWaker over the mirror loop.
type loopWaker struct{ loop *mirror.Loop }

func (w loopWaker) Wake(context.Context) { w.loop.Wake(false) }

// nodeReachStore is one Node's supervisor's store (#76): only the accounts whose source names nodeID, and only
// nodeID's node_client_status row, so the other memberships' supervisors' accounts and rows are never this one's.
type nodeReachStore struct {
	*sqlite.DB
	nodeID string
}

func (s nodeReachStore) MailSources(ctx context.Context) ([]store.MailSource, error) {
	sources, err := s.DB.MailSources(ctx)
	if err != nil {
		return nil, err
	}
	out := sources[:0:0]
	for _, source := range sources {
		if source.NodeID != nil && strings.EqualFold(*source.NodeID, s.nodeID) {
			out = append(out, source)
		}
	}
	return out, nil
}

func (s nodeReachStore) NodeClientStatus(ctx context.Context) ([]sqlite.NodeClientStatusRow, error) {
	rows, err := s.DB.NodeClientStatus(ctx)
	if err != nil {
		return nil, err
	}
	out := rows[:0:0]
	for _, row := range rows {
		if row.NodeID == s.nodeID {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s nodeReachStore) WriteNodeClientStatus(ctx context.Context, rows []sqlite.NodeClientStatusRow) (bool, error) {
	return s.DB.WriteNodeStatusOf(ctx, s.nodeID, rows)
}

// nodeClientSessions is the client's sessions: the lane of the config's Node account.
type nodeClientSessions struct {
	c             *core
	nodeAccountID string
}

// ProbeSession is reach.Sessions.
func (s nodeClientSessions) ProbeSession(ctx context.Context) (string, nodeclient.Session, error) {
	sess, err := s.c.nodeSession(ctx, s.nodeAccountID)
	if err != nil {
		return "", nil, custodyError(err)
	}
	return strings.ToLower(sess.NodeID().String()), sess, nil
}

// mirrorSession is mirror.SessionSource.
func (s nodeClientSessions) mirrorSession(ctx context.Context) (string, nodeclient.Session, error) {
	return s.ProbeSession(ctx)
}

// routerSessions is router.Sessions over every client (#76): an account's change goes to the running client of the
// account's Node, while that client's supervisor has it reachable, on a session opened for the account through the
// client's Node account.
type routerSessions struct{ c *core }

func (s routerSessions) Client(ctx context.Context, account, nodeID string) (router.NodeClient, bool) {
	parts := s.c.runningPartsFor(nodeID)
	if parts == nil || !parts.supervisor.Reachable(nodeID) {
		return nil, false
	}
	sess, err := s.c.nodeSessionFor(ctx, account, parts.config.NodeAccountID)
	if err != nil || !strings.EqualFold(sess.NodeID().String(), nodeID) {
		return nil, false
	}
	return routerNodeClient{sess}, true
}

// runningPartsFor is the running parts of the client serving nodeID, or nil.
func (c *core) runningPartsFor(nodeID string) *nodeClientParts {
	n := c.existingNodeClients()
	if n == nil || nodeID == "" {
		return nil
	}
	for _, st := range n.list() {
		if parts := st.running(); parts != nil && strings.EqualFold(parts.config.NodeID, nodeID) {
			return parts
		}
	}
	return nil
}

// nodeAccountFor is the Node account of the client (running or not) that serves nodeID: the one whose last start's
// config names it ("" when none does).
func (c *core) nodeAccountFor(nodeID string) string {
	n := c.existingNodeClients()
	if n == nil || nodeID == "" {
		return ""
	}
	for _, st := range n.list() {
		if config, ok := st.client.Config(); ok && strings.EqualFold(config.NodeID, nodeID) {
			return config.NodeAccountID
		}
	}
	return ""
}

// routerNodeClient is router.NodeClient over a lane session: ReconcilePending is the session's Reconcile (the answer
// retained at dispatch, once).
type routerNodeClient struct{ *session.Session }

func (r routerNodeClient) ReconcilePending(ctx context.Context) (*nodeclient.Response, error) {
	return r.Reconcile(ctx)
}

// ScheduledJobWindow is the lane's scheduled-job retry window (router.ScheduledJobWindowed): the routed scheduling
// and SubmitScheduledJobOperation share it.
func (r routerNodeClient) ScheduledJobWindow() router.JobWindow { return r.ScheduledJobs() }

// clientSwitchSessions is switcher.Sessions: the trust from custody's check, the session from the lane.
type clientSwitchSessions struct {
	c      *core
	config nodeclient.Config
}

// Trust is custody's admission of the device's Node account. A refusal reads as unreadable (nil): nothing is
// released or switched on it, because custody can't tell a removed device from a session not yet restored. P6-h1/h2
// decide whether the verified chain's removal (the switcher's release of a former Node's accounts) comes through
// here or through a host request of its own.
func (s clientSwitchSessions) Trust(ctx context.Context) (*switcher.Trust, error) {
	check, err := nodeCustody{s.c}.Check(ctx, s.config.NodeAccountID)
	if err != nil {
		return nil, err
	}
	if !check.ReadWrite {
		return nil, nil
	}
	return &switcher.Trust{NodeID: strings.ToLower(check.NodeID.String()), Membership: s.config.Membership,
		TrustEpoch: uint64(check.TrustEpoch), ReadWrite: true}, nil
}

func (s clientSwitchSessions) Session(ctx context.Context, account string) (string, nodeclient.Session, error) {
	sess, err := s.c.nodeSessionFor(ctx, account, s.config.NodeAccountID)
	if err != nil {
		return "", nil, custodyError(err)
	}
	return strings.ToLower(sess.NodeID().String()), sess, nil
}

// nodeClientGrants is mayFallBack (router.Grants; decision 5): the account's provider sign-in is on this device
// (Swift's MailProviderSignIn.wasSignedInHere). An account the host registered with the core's account engine with its
// secrets has it; a node-mode account isn't registered (the hosts register only the accounts they sync Direct:
// directSyncAccounts, deviceDirectSyncAccounts), so its sign-in's secret is looked up in the host's vault: an IMAP
// password or a Google or Microsoft refresh token. One that came only through the Node has none and waits for it. A
// vault error is an error (the supervisor reads it as "not now"). The engine keeps no granted scopes for a mail
// sign-in; a Google grant without the mail scope is refused at its first token use (CheckGrantedScopes).
type nodeClientGrants struct{ c *core }

// nodeClientSignInKinds are the secrets a provider sign-in leaves in the vault (MailCredentialKeys).
var nodeClientSignInKinds = []host.SecretKind{host.SecretKindIMAPPassword, host.SecretKindGoogleRefreshToken,
	host.SecretKindMicrosoftRefreshToken}

func (g nodeClientGrants) MayFallBack(ctx context.Context, account string) (bool, error) {
	if g.c.accounts != nil {
		if registered, ok := g.c.accounts.Account(account); ok &&
			(registered.IMAPPassword != (host.SecretRef{}) || registered.RefreshToken != (host.SecretRef{})) {
			return true, nil
		}
	}
	secrets := hostSecrets{g.c}
	for _, kind := range nodeClientSignInKinds {
		ref, err := host.NewDeviceSecretRef(account, kind)
		if err != nil {
			return false, nil // not a device account ID: nothing of it is in the vault
		}
		value, err := secrets.Get(ctx, ref)
		if errors.Is(err, host.ErrSecretNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if len(value) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// MARK: - The wake group member and the RunFor participant

// addNodeClientMember adds the "nodeClient" loop to the core's wake group on the first start.
func (c *core) addNodeClientMember(n *nodeClients) {
	n.mu.Lock()
	added := n.memberAdded
	n.memberAdded = true
	n.mu.Unlock()
	if !added {
		c.jobs.loops.Add("nodeClient", wake.Loop{Nudge: &n.nudge, Gap: nodeClientUserRecordTick}, c.nodeClientPass)
	}
}

// nodeClientPass is the wake group member's pass: each running client's user-record sync with its own Node, when due
// (#76: one membership's records per pass, the clients in the last start's order).
func (c *core) nodeClientPass(ctx context.Context) time.Duration {
	n := c.existingNodeClients()
	if n == nil {
		return 0
	}
	// Taken before the list: a membership released meanwhile (its client stopped, ReleaseNodeAccounts) isn't synced
	// again from it.
	since := c.userRecordEngine().Epoch()
	ran := false
	for _, st := range n.list() {
		if ctx.Err() != nil {
			break
		}
		if !st.client.Running() {
			continue
		}
		ran = true
		c.syncNodeUserRecords(ctx, st.nodeAccountID, since, false)
	}
	if !ran {
		return 0
	}
	return nodeClientUserRecordTick
}

// syncNodeUserRecords runs the user-record engine against the config's Node (P6-u1) for its membership's records
// (#76), forced or when due; since is the engine's Epoch from before the caller chose the membership (Target.Since).
func (c *core) syncNodeUserRecords(ctx context.Context, nodeAccountID string, since uint64, force bool) {
	sess, err := c.nodeSession(ctx, nodeAccountID)
	if err != nil {
		return
	}
	target := c.userRecordTarget(nodeAccountID, sess.NodeID().String(), userrecords.SessionTransport{Session: sess})
	target.Since = since
	if force {
		c.userRecordEngine().Sync(ctx, target)
	} else {
		c.userRecordEngine().SyncIfDue(ctx, target)
	}
}

// runNodeClientFor is the RunFor participant: each stopped foreground-only client (the iPhone in a BGTask or a push
// window) mirrors once before deadline, side by side; a running client's loops are already at work.
func (c *core) runNodeClientFor(ctx context.Context, deadline time.Time) error {
	if c.config.Role != api.CoreRoleWriter {
		return nil
	}
	n := c.existingNodeClients()
	if n == nil {
		return nil
	}
	windowCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var passes sync.WaitGroup
	for _, st := range n.list() {
		if st.client.Running() {
			continue
		}
		config, ok := st.client.Config()
		if !ok || !config.ForegroundOnly {
			continue
		}
		passes.Add(1)
		safego.Go("node client: run for", c.backgroundFault, func() { // FFI-1
			defer passes.Done()
			// RunFor holds the writer's store (dispatchSync): read it directly, never useStore again, and leave the
			// user records (their store calls take useStore) to the next foreground.
			c.oneShotMirrorPass(windowCtx, st, config, c.sync.store, 0)
		})
	}
	passes.Wait()
	return nil
}

// oneShotMirrorPass runs one pass of the stopped client's mirror for config's Node on db, then the user records when
// due: userRecordsSince is the engine's Epoch from before st was chosen (syncNodeUserRecords), 0 to leave them.
func (c *core) oneShotMirrorPass(ctx context.Context, st *nodeClientState, config nodeclient.Config, db *sqlite.DB, userRecordsSince uint64) bool {
	st.oneShot.Lock()
	defer st.oneShot.Unlock()
	if db == nil {
		return false
	}
	sessions := nodeClientSessions{c: c, nodeAccountID: config.NodeAccountID}
	nodeID, sess, err := sessions.ProbeSession(ctx)
	if err != nil {
		return false
	}
	client := mirror.NewClient(sess)
	c.keepNodeFeatures(db, nodeID, client)
	m := c.nodeSearchState().mirrorFor(db, nodeID, client, c.nodeLaneOptions().Clock)
	result, err := m.Pass(ctx)
	if result.Changed || result.Committed+result.Removed > 0 {
		var accounts []string
		if scopes, err := db.NodeModeMirrorScopes(ctx); err == nil {
			for _, scope := range scopes {
				if scope.NodeID == nodeID {
					accounts = append(accounts, scope.AccountID)
				}
			}
		}
		c.announceMirrorCommit(ctx, db, accounts)
		c.emit(api.CoreEvent{NodeMirrorCommitted: &api.NodeMirrorCommitted{NodeID: nodeID, AccountIDs: nonNil(accounts)}})
		c.nodeCalendarMailArrived(ctx, nodeID, result.CalendarMail)
	}
	if err != nil {
		return false
	}
	if userRecordsSince != 0 {
		c.syncNodeUserRecords(ctx, config.NodeAccountID, userRecordsSince, false)
	}
	return true
}

// lifecycleNodeClient is the clients' side of pp_core_lifecycle: suspending and terminating stop every client's
// parts, side by side (the wait logs a stop that outlived the 1 s budget); foreground starts them again when the
// host still holds them.
func (c *core) lifecycleNodeClient(state int32) (wait func()) {
	if c.config.Role != api.CoreRoleWriter {
		return nil
	}
	n := c.existingNodeClients()
	if n == nil {
		return nil
	}
	clients := n.list()
	switch state {
	case LifecycleSuspending, LifecycleTerminating:
		stops := make([]func(), 0, len(clients))
		for _, st := range clients {
			stops = append(stops, st.client.BeginSuspend("lifecycle"))
		}
		return func() {
			done := make(chan struct{})
			go func() {
				var stopping sync.WaitGroup
				for _, stop := range stops {
					stopping.Add(1)
					go func() { defer stopping.Done(); stop() }()
				}
				stopping.Wait()
				close(done)
			}()
			if waitStop(done, wake.StopBudget) != nil {
				c.log(api.LogEventLevelWarning, "lifecycle: the Node clients didn't stop within a second", "")
				<-done
			}
		}
	case LifecycleForeground:
		for _, st := range clients {
			// Lift the suspension now, in the lifecycle's order, and start the parts off the caller's thread: a
			// start still pending when the next suspend comes must not lift that newer suspension (Run re-checks it).
			st.client.EndSuspend("lifecycle")
			// Counted in inflight (FFI-4), as every goroutine that can emit is: Close waits for it, so its log never
			// follows Close's return.
			c.stateMu.Lock()
			if c.closed {
				c.stateMu.Unlock()
				return nil
			}
			c.inflight.Add(1)
			c.stateMu.Unlock()
			safego.Go("node client: start", c.backgroundFault, func() { // FFI-1
				defer c.inflight.Done()
				if err := st.client.Run(); err != nil {
					c.log(api.LogEventLevelWarning, "node client: "+err.Error(), "")
				}
			})
		}
	}
	return nil
}

// MARK: - Requests

// nodeClientGate refuses a lifecycle request a reader core (or a call, for a submit-only kind) sent.
func (c *core) nodeClientGate(kind string, submitted, submitOnly bool) *api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		response := errorResponse(api.CoreErrorCodeForbidden, kind+": the Node client runs in the writer core")
		return &response
	}
	if submitOnly && !submitted {
		response := errorResponse(api.CoreErrorCodeUnsupportedRequest, kind+" may wait on the Node client's loops: submit only")
		return &response
	}
	return nil
}

// nodeClientStart reconciles the clients with request's configs: a config not running unchanged (re)starts its
// client; a client the configs no longer name stops and is forgotten.
func (c *core) nodeClientStart(request api.NodeClientStart) api.ResponseEnvelope {
	n := c.nodeClients()
	n.op.Lock()
	defer n.op.Unlock()
	wanted := map[string]bool{}
	order := make([]string, 0, len(request.Configs))
	for _, config := range request.Configs {
		wanted[config.NodeAccountID] = true
		order = append(order, config.NodeAccountID)
	}
	// Forget the clients first, so a Node one of them served can move to another membership's client.
	stopped := []string{}
	for _, st := range n.list() {
		if wanted[st.nodeAccountID] {
			continue
		}
		st.client.Close()
		n.mu.Lock()
		delete(n.clients, st.nodeAccountID)
		n.mu.Unlock()
		stopped = append(stopped, st.nodeAccountID)
	}
	n.mu.Lock()
	n.order = order
	n.mu.Unlock()
	started := []string{}
	for _, config := range request.Configs {
		st := c.addNodeClient(n, config.NodeAccountID)
		did, err := st.client.Start(clientConfig(config))
		if err != nil {
			var known coreErr
			if errors.As(err, &known) {
				return errorResponse(known.code, known.message)
			}
			if errors.Is(err, nodeclient.ErrClientClosed) {
				return errorResponse(api.CoreErrorCodeClosed, "the core is closing")
			}
			return errorResponse(api.CoreErrorCodeInternal, "NodeClientStart: "+err.Error())
		}
		if did {
			started = append(started, config.NodeAccountID)
		}
	}
	sort.Strings(started)
	sort.Strings(stopped)
	return okResponse(api.Result{NodeClientStartResult: &api.NodeClientStartResult{Started: started, Stopped: stopped}})
}

// nodeClientTargets is the named client, or every client when nodeAccountID is nil.
func (c *core) nodeClientTargets(nodeAccountID *string) []*nodeClientState {
	n := c.existingNodeClients()
	if n == nil {
		return nil
	}
	if nodeAccountID == nil {
		return n.list()
	}
	if st := n.get(*nodeAccountID); st != nil {
		return []*nodeClientState{st}
	}
	return nil
}

func (c *core) nodeMirrorPassBefore(ctx context.Context, request api.NodeMirrorPassBefore) api.ResponseEnvelope {
	if ctx == nil {
		ctx = c.ctx
	}
	deadline := secondsToTime(request.Deadline)
	passCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	since := c.userRecordEngine().Epoch() // before the targets (Target.Since)
	targets := c.nodeClientTargets(request.NodeAccountID)
	release := c.useStore()
	db := c.sync.store
	release()
	results := make([]bool, len(targets))
	var passes sync.WaitGroup
	for index, st := range targets {
		passes.Add(1)
		safego.Go("node client: pass before", c.backgroundFault, func() { // FFI-1
			defer passes.Done()
			if parts := st.running(); parts != nil {
				results[index] = waitForLoopPass(passCtx, parts.loop, c.nodeLaneOptions().Clock)
				return
			}
			config, ok := st.client.Config()
			// Each stopped client's user records with its own Node (#76); the engine runs one pass at a time, so a pass
			// asked while another runs goes after it.
			results[index] = ok && c.oneShotMirrorPass(passCtx, st, config, db, since)
		})
	}
	passes.Wait()
	passed := len(targets) > 0
	for _, ok := range results {
		passed = passed && ok
	}
	return okResponse(api.Result{NodeMirrorPassBeforeResult: &api.NodeMirrorPassBeforeResult{Passed: passed}})
}

// waitForLoopPass wakes the loop (urgent) and waits for a pass that started after the ask to end; true when it
// succeeded before ctx ended.
func waitForLoopPass(ctx context.Context, loop *mirror.Loop, clock nodeclient.Clock) bool {
	asked := clock.Now()
	_, before, _ := loop.Passes()
	loop.Wake(true)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, finished, lastSucceeded := loop.Passes()
		if finished > before {
			if !lastSucceeded.Before(asked) {
				return true
			}
			if finished > before+1 {
				return false // a pass after the ask ended without success
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// nodeMirrorPasses sums the targets' running loops' passes: the latest success, any pass in flight.
func (c *core) nodeMirrorPasses(request api.NodeMirrorPasses) api.NodeMirrorPassesResult {
	result := api.NodeMirrorPassesResult{}
	var latest time.Time
	for _, st := range c.nodeClientTargets(request.NodeAccountID) {
		parts := st.running()
		if parts == nil {
			continue
		}
		inFlight, finished, lastSucceeded := parts.loop.Passes()
		result.Running = true
		result.InFlight = result.InFlight || inFlight
		result.Finished += int64(finished)
		if lastSucceeded.After(latest) {
			latest = lastSucceeded
		}
	}
	if !latest.IsZero() {
		at := sqlite.TimeSeconds(latest)
		result.LastSucceededAt = &at
	}
	return result
}

func init() {
	registerSubmit(submitSpec{Kind: api.NodeClientStartKind, Has: func(r api.Request) bool { return r.NodeClientStart != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeClientGate(api.NodeClientStartKind, submitted, true); refused != nil {
				return *refused
			}
			return c.nodeClientStart(*request.NodeClientStart)
		},
	})
	registerSubmit(submitSpec{Kind: api.NodeClientStopKind, Has: func(r api.Request) bool { return r.NodeClientStop != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeClientGate(api.NodeClientStopKind, submitted, true); refused != nil {
				return *refused
			}
			stopped := false
			if n := c.existingNodeClients(); n != nil {
				n.op.Lock()
				for _, st := range n.list() {
					stopped = st.client.Stop() || stopped
				}
				n.op.Unlock()
			}
			return okResponse(api.Result{NodeClientStopResult: &api.NodeClientStopResult{Stopped: stopped}})
		},
	})
	registerSubmit(submitSpec{Kind: api.NodeClientSetVaultOpenKind, Has: func(r api.Request) bool { return r.NodeClientSetVaultOpen != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeClientGate(api.NodeClientSetVaultOpenKind, submitted, false); refused != nil {
				return *refused
			}
			set := request.NodeClientSetVaultOpen
			n := c.nodeClients()
			n.mu.Lock()
			n.vaultOpen, n.lockdown = set.VaultOpen, set.Lockdown
			n.mu.Unlock()
			for _, st := range n.list() {
				st.client.SetVaultOpen(set.VaultOpen, set.Lockdown)
			}
			release := c.useStore()
			if r := c.sync.router; r != nil {
				r.SetVaultOpen(n.mayDispatch())
			}
			release()
			return okResponse(api.Result{NodeClientSetVaultOpenResult: &api.NodeClientSetVaultOpenResult{}})
		},
	})
	registerSubmit(submitSpec{Kind: api.NodeMirrorWakeKind, Has: func(r api.Request) bool { return r.NodeMirrorWake != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeClientGate(api.NodeMirrorWakeKind, submitted, false); refused != nil {
				return *refused
			}
			urgent := request.NodeMirrorWake.Urgent != nil && *request.NodeMirrorWake.Urgent
			return okResponse(api.Result{NodeMirrorWakeResult: &api.NodeMirrorWakeResult{Running: c.wakeNodeMirror(urgent)}})
		},
	})
	registerSubmit(submitSpec{Kind: api.NodeMirrorPassBeforeKind, Has: func(r api.Request) bool { return r.NodeMirrorPassBefore != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeClientGate(api.NodeMirrorPassBeforeKind, submitted, true); refused != nil {
				return *refused
			}
			return c.nodeMirrorPassBefore(ctx, *request.NodeMirrorPassBefore)
		},
	})
	registerSubmit(submitSpec{Kind: api.NodeMirrorPassesKind, Has: func(r api.Request) bool { return r.NodeMirrorPasses != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeClientGate(api.NodeMirrorPassesKind, submitted, false); refused != nil {
				return *refused
			}
			result := c.nodeMirrorPasses(*request.NodeMirrorPasses)
			return okResponse(api.Result{NodeMirrorPassesResult: &result})
		},
	})
	registerLifecycleHook(lifecycleHook{Name: "nodeClient", Notify: (*core).lifecycleNodeClient})
	registerRunForParticipant(runForParticipant{Name: "nodeClient", Run: (*core).runNodeClientFor, Concurrent: true})
}

// announceMirrorCommit wakes the hosts' change replay after a mirror pass committed or removed mail. The pass's pages
// logged their ChangeMailbox entries (a message moved between folders, a flag changed, mail came or went), and a host
// replays the log only on MailboxChanged: without it an open list kept a message the Node had moved (a snooze, an
// archive on another device) until some other change came. One event per account, at the log's last seq.
func (c *core) announceMirrorCommit(ctx context.Context, db *sqlite.DB, accounts []string) {
	if len(accounts) == 0 {
		return
	}
	c.nudgeAutoDone()                      // mirrored mail may be a candidate (its labels come later, from SetAILabels)
	c.remindersChanged(false, accounts...) // a Node's return comes as a mirrored change
	c.nudgeSendAndDoneForNode()            // a Node-handed send may have gone (rate-limited)
	seq, err := db.LastChangeSeq(ctx)
	if err != nil || seq == 0 {
		return
	}
	for _, account := range accounts {
		c.emitMailboxChanged(account, "", seq)
	}
}
