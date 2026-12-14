package reach

import (
	"context"
	"errors"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Status is the supervisor's published status (NodeReachabilitySupervisor.Status).
type Status string

const (
	// StatusNoNode: no Node-backed account, or the first probe cycle hasn't ended.
	StatusNoNode            Status = "noNode"
	StatusConnected         Status = "connected"
	StatusConnectedDirectly Status = "connectedDirectly"
	StatusUpdateRequired    Status = "updateRequired"
	StatusReconnectRequired Status = "reconnectRequired"
	// StatusClockWrong: the Node refuses the device's signed requests because the device clock is off the Node's
	// by more than its window allows (nodeclient.ErrClockSkew). Reconnecting can't fix it; correcting the date and
	// time can, and the next healthy probe clears it (ENG-4).
	StatusClockWrong Status = "clockWrong"
	// StatusAppUpdateRequired: the Node serves no client at this app's protocol level (the version handshake):
	// the person has to update Plainpost. Mail does not fall back to Direct for it.
	StatusAppUpdateRequired Status = "appUpdateRequired"
)

// Store is what the supervisor reads and writes in the core store; *sqlite.DB is the production one.
type Store interface {
	// MailSources are the accounts' mail sources (account_mail_sources).
	MailSources(ctx context.Context) ([]store.MailSource, error)
	// ReplaceMailMode flips a Node-backed source's mode by generation compare-and-swap (replaceMailSource).
	ReplaceMailMode(ctx context.Context, source store.MailSource, mode string, facts sqlite.MailModeFacts, now func() time.Time) (endDirectWork bool, err error)
	// NodeIntentsWaiting: settle, a Node change is admitted or uncertain; dispatch, a change waits unrouted.
	NodeIntentsWaiting(ctx context.Context, accountID string) (settle, dispatch bool, err error)
	// NodeClientStatus and WriteNodeClientStatus are the persisted status (node_client_status, decision 6).
	NodeClientStatus(ctx context.Context) ([]sqlite.NodeClientStatusRow, error)
	WriteNodeClientStatus(ctx context.Context, rows []sqlite.NodeClientStatusRow) (bool, error)
	// LastChangeSeq is the change log's last seq (MailboxChanged's seq after a flip).
	LastChangeSeq(ctx context.Context) (int64, error)
}

var _ Store = (*sqlite.DB)(nil)

// Router is the intent router passes the supervisor drives (NodeReachabilityIntentRouting; P6-r1's router).
type Router interface {
	RerouteUnstartedDirectIntents(ctx context.Context, account string) (int, error)
	SettleAdmittedIntents(ctx context.Context, account string)
	DispatchPending(ctx context.Context, account string)
}

// MirrorWaker wakes the loop that owns the mirror (NodeMailMirrorWaking): the supervisor never runs a mirror.
type MirrorWaker interface {
	Wake(ctx context.Context)
}

// LaneActivity is the lane's activity snapshot (NodeLaneActivitySnapshot): how long since the Node last answered a
// request with a 2xx, and how long the lane has been held by the request on the wire.
type LaneActivity struct {
	SinceLastResponse time.Duration
	Answered          bool // SinceLastResponse is set
	HeldFor           time.Duration
	Held              bool // HeldFor is set
}

// Config is the supervisor's collaborators. Store, Facts, Sessions, Router, Mirror and Clock are required.
type Config struct {
	Store    Store
	Facts    nodeclient.HostFacts
	Sessions Sessions
	Router   Router
	Mirror   MirrorWaker
	Clock    nodeclient.Clock
	Policy   Policy
	// Invalidate drops the session (the lane's Invalidate): called once per unauthorized episode.
	Invalidate func(ctx context.Context)
	// MayDispatch: intents are dispatched only while the vault is open (NodeClientSetVaultOpen; nil: always).
	MayDispatch func(ctx context.Context) bool
	// LaneActivity is the busy-lane signal (nil, or ok false: none).
	LaneActivity func() (activity LaneActivity, ok bool)
	// AfterTick runs after every completed cycle (the Mac's approved-send reconcile hook).
	AfterTick func(ctx context.Context)
	// MayFallBack: the account may sync directly while its Node is away (a mail-scoped provider grant on this
	// device; nil: every account may).
	MayFallBack func(ctx context.Context, account string) bool
	// MailboxChanged announces a flip the supervisor wrote: the core's MailboxChanged{account, seq} event at the
	// change log's last seq, as P6-e's announceSourceWrites does for a journal list (core/ffi/node_store.go). The flip
	// logged sourceChanged; the hosts' change replay reads it and ends the account's Direct work when it left direct
	// sync. reach has no event sink of its own: P6-h0 wires this to the core's emitMailboxChanged (mailbox ""). nil:
	// nothing announced (the next sync's MailboxChanged carries the change).
	MailboxChanged func(account string, seq int64)
	// Logf logs (nil: nothing). It never carries account content.
	Logf func(format string, args ...any)
}

// Supervisor is NodeReachabilitySupervisor: the client-lifetime owner of Node reachability for Node-backed accounts.
//
// Every ProbeInterval it probes the Node (bounded by ProbeTimeout; probes never overlap) and feeds the result to
// one Hysteresis per Node. The accounts' persisted mode follows it:
//
//   - Enter fallback (sustained unhealthy): every account of that Node in node mode that may sync directly moves to
//     fallback, then DispatchPending sends its queued intents directly; admitted, uncertain and in-flight Node
//     intents stay guarded.
//   - Return (sustained healthy, after the dwell): in order, each fallback account of the reachable Node moves back
//     to node, unstarted intents are rerouted, admitted/uncertain ones settled and pending ones dispatched through
//     the Node, then the mirror loop is woken. Nothing is replayed to the Node.
//
// Transitions are reconciled every tick, so a refused or failed write is retried and a restart resumes the
// persisted mode. Intents are dispatched only while MayDispatch; pending rows are re-drained every tick. An
// unauthorized answer invalidates the session once per episode and reports reconnectRequired; one whose Date says
// the device clock is wrong reports clockWrong instead (ENG-4).
type Supervisor struct {
	cfg    Config
	policy Policy

	mu         sync.Mutex
	state      runState
	cancel     context.CancelFunc
	loopDone   chan struct{}
	hysteresis map[string]*Hysteresis
	// reachableNodeID is the Node the last probe reached, while it was healthy.
	reachableNodeID string
	published       Status
	subscribers     map[int]chan Status
	nextSubscriber  int
	nodeBacked      int

	// loop-only state
	sessionNodeID    string
	compatibleNodeID string
	unauthorized     bool
	needsUpdate      bool
	clockWrong       bool
	appUpdate        bool // the Node answers client_update_required (StatusAppUpdateRequired)
	lastSettle       time.Time
	hasSettled       bool
	persisted        map[string]sqlite.NodeClientStatusRow
	persistedLoaded  bool

	probeMu       sync.Mutex
	probeInFlight bool
	probes        sync.WaitGroup

	// test observation (the Swift harness's completedCycles, isCycling, isAwaitingProbe)
	cycles        atomic.Int64
	cycling       atomic.Bool
	awaitingProbe atomic.Bool
}

type runState uint8

const (
	stateIdle runState = iota
	stateRunning
	stateStopped
)

// New is a stopped supervisor; Start runs it.
func New(cfg Config) (*Supervisor, error) {
	if cfg.Store == nil || cfg.Facts == nil || cfg.Sessions == nil || cfg.Router == nil || cfg.Mirror == nil || cfg.Clock == nil {
		return nil, errors.New("reach: Store, Facts, Sessions, Router, Mirror and Clock are required")
	}
	policy := cfg.Policy
	if policy.ProbeInterval <= 0 || policy.ProbeTimeout <= 0 {
		return nil, errors.New("reach: the policy needs a probe interval and a probe timeout")
	}
	policy.MaximumHealthyWindow = max(policy.MaximumHealthyWindow, policy.HealthyWindow)
	return &Supervisor{cfg: cfg, policy: policy, hysteresis: map[string]*Hysteresis{}, published: StatusNoNode,
		subscribers: map[int]chan Status{}}, nil
}

// Start runs the probe loop; the first probe runs at once. A second Start, or a Start after Stop, does nothing.
func (s *Supervisor) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != stateIdle {
		return
	}
	s.state = stateRunning
	loopCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.cancel, s.loopDone = cancel, make(chan struct{})
	done := s.loopDone
	safego.Go("node reach: loop", safego.FaultFrom(loopCtx), func() { s.run(loopCtx, done) })
}

// Stop cancels the loop and any probe in flight and waits for them. Transitions already written stay persisted.
func (s *Supervisor) Stop() {
	s.mu.Lock()
	if s.state != stateRunning {
		s.state = stateStopped
		s.mu.Unlock()
		return
	}
	s.state = stateStopped
	cancel, done := s.cancel, s.loopDone
	s.mu.Unlock()
	cancel()
	<-done
	s.probes.Wait()
	s.mu.Lock()
	for id, subscriber := range s.subscribers {
		close(subscriber)
		delete(s.subscribers, id)
	}
	s.mu.Unlock()
}

// Status is the published status.
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.published
}

// NodeBackedAccountCount is the Node-backed accounts the last cycle saw.
func (s *Supervisor) NodeBackedAccountCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nodeBacked
}

// StatusUpdates delivers the published status, then each change (only the newest one is kept for a slow reader).
// The channel closes on Stop; cancel stops the updates.
func (s *Supervisor) StatusUpdates() (updates <-chan Status, cancel func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	channel := make(chan Status, 1)
	channel <- s.published
	if s.state == stateStopped {
		close(channel)
		return channel, func() {}
	}
	id := s.nextSubscriber
	s.nextSubscriber++
	s.subscribers[id] = channel
	return channel, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if subscriber, ok := s.subscribers[id]; ok {
			close(subscriber)
			delete(s.subscribers, id)
		}
	}
}

// Reachable: nodeID's accounts follow it and its last probe was healthy (the router dispatches through it only
// then; otherwise intents stay pending).
func (s *Supervisor) Reachable(nodeID string) bool {
	nodeID = strings.ToLower(nodeID)
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hysteresis[nodeID]
	return s.state == stateRunning && h != nil && h.Mode() == ModeNode && s.reachableNodeID != "" && s.reachableNodeID == nodeID
}

// ReachableSession is reachableClient(nodeID:): the probe session while nodeID is Reachable and the session still
// answers for it.
func (s *Supervisor) ReachableSession(ctx context.Context, nodeID string) (nodeclient.Session, bool) {
	if !s.Reachable(nodeID) {
		return nil, false
	}
	sessionNode, session, err := s.cfg.Sessions.ProbeSession(ctx)
	if err != nil || !strings.EqualFold(sessionNode, nodeID) {
		return nil, false
	}
	return session, true
}

func (s *Supervisor) logf(format string, args ...any) {
	if s.cfg.Logf != nil {
		s.cfg.Logf(format, args...)
	}
}

// run schedules each probe ProbeInterval after the previous one started, so a slow probe or drain doesn't stretch
// the windows.
func (s *Supervisor) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	for ctx.Err() == nil {
		started := s.cfg.Clock.Now()
		s.cycling.Store(true)
		// One probe cycle under its own guard (FFI-1): a panic skips this tick, reported, and the loop goes on at
		// the next ProbeInterval.
		_ = safego.Guard("node reach: cycle", safego.FaultFrom(ctx), func() error { s.cycle(ctx); return nil })
		s.cycles.Add(1)
		s.cycling.Store(false)
		if ctx.Err() != nil {
			return
		}
		remaining := s.policy.ProbeInterval - s.cfg.Clock.Now().Sub(started)
		if remaining <= 0 {
			runtime.Gosched()
			continue
		}
		timer := s.cfg.Clock.NewTimer(remaining)
		select {
		case <-timer.C():
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

// group is one Node's accounts in this cycle.
type group struct {
	nodeID  string
	sources []store.MailSource
}

func (s *Supervisor) cycle(ctx context.Context) {
	sources, err := s.cfg.Store.MailSources(ctx)
	if err != nil {
		// A read error is not "no Node-backed account": try again next tick.
		s.logf("reach: tick skipped: the account mail sources could not be read")
		return
	}
	byNode := map[string][]store.MailSource{}
	count := 0
	for _, source := range sources {
		if source.Kind != "node_backed" || source.NodeID == nil || source.Mode == nil {
			continue
		}
		nodeID := strings.ToLower(*source.NodeID)
		byNode[nodeID] = append(byNode[nodeID], source)
		count++
	}
	s.mu.Lock()
	s.nodeBacked = count
	s.mu.Unlock()
	if count == 0 {
		// No Node-backed account: no Node traffic, nothing to supervise.
		s.mu.Lock()
		s.hysteresis = map[string]*Hysteresis{}
		s.reachableNodeID = ""
		s.mu.Unlock()
		s.unauthorized, s.needsUpdate, s.clockWrong, s.appUpdate = false, false, false, false
		s.publish(StatusNoNode)
		s.persist(ctx, nil, "")
		if s.cfg.AfterTick != nil {
			s.cfg.AfterTick(ctx)
		}
		return
	}
	groups := make([]group, 0, len(byNode))
	for nodeID, list := range byNode {
		groups = append(groups, group{nodeID: nodeID, sources: list})
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].nodeID < groups[j].nodeID })
	s.mu.Lock()
	for nodeID := range s.hysteresis {
		if _, ok := byNode[nodeID]; !ok {
			delete(s.hysteresis, nodeID)
		}
	}
	for _, g := range groups {
		if s.hysteresis[g.nodeID] != nil {
			continue
		}
		// A restart (or a newly bound Node) resumes the persisted mode.
		mode := ModeNode
		for _, source := range g.sources {
			if *source.Mode == string(ModeFallback) {
				mode = ModeFallback
			}
		}
		h := NewHysteresis(s.policy, mode)
		s.hysteresis[g.nodeID] = &h
	}
	s.mu.Unlock()

	result := s.probe(ctx)
	if ctx.Err() != nil {
		return
	}
	healthyNodeID := ""
	inconclusive := false
	// held: the outcome says nothing about whether the Node can be reached, so no account changes its mail source
	// for it.
	held := false
	switch result.outcome {
	case probeHealthy:
		s.unauthorized, s.needsUpdate, s.clockWrong, s.appUpdate = false, false, false, false
		s.sessionNodeID = result.nodeID
		healthyNodeID = result.nodeID
	case probeUnhealthy, probeTimedOut:
		var activity LaneActivity
		ok := false
		if s.cfg.LaneActivity != nil {
			activity, ok = s.cfg.LaneActivity()
		}
		if ok && activity.Answered && activity.SinceLastResponse < s.policy.ProbeInterval && s.sessionNodeID != "" {
			// The lane answered other requests within the interval: the Node is busy (a re-snapshot), not down.
			healthyNodeID = s.sessionNodeID
		} else if result.outcome == probeTimedOut && ok && activity.Held && activity.HeldFor < s.policy.ProbeTimeout {
			// The probe waited for the lane most of its window: it never had its full timeout on the wire.
			inconclusive = true
		}
	case probeUpdateRequired:
		s.unauthorized, s.needsUpdate, s.clockWrong, s.appUpdate = false, true, false, false
	case probeAppUpdateRequired:
		// The session stays and the user is told to update Plainpost. The Node answered, so it is not down: the
		// accounts do not fall back to Direct for it (team-foundations design §3.2).
		s.unauthorized, s.needsUpdate, s.clockWrong, s.appUpdate = false, false, false, true
		held = true
	case probeClockWrong:
		// Not an unauthorized episode: the session stays (the lane drops its own on the refusal, and a corrected
		// clock is all the next one needs), and the user is told to fix the clock, not to reconnect.
		s.unauthorized, s.needsUpdate, s.clockWrong, s.appUpdate = false, false, true, false
	case probeUnauthorized:
		s.needsUpdate, s.clockWrong, s.appUpdate = false, false, false
		if !s.unauthorized {
			s.unauthorized = true
			s.compatibleNodeID = ""
			if s.cfg.Invalidate != nil {
				s.cfg.Invalidate(ctx)
			}
		}
	}
	if _, ok := byNode[healthyNodeID]; !ok {
		healthyNodeID = ""
	}
	now := s.cfg.Clock.Now()
	s.mu.Lock()
	s.reachableNodeID = healthyNodeID
	if !inconclusive && !held {
		for _, g := range groups {
			s.hysteresis[g.nodeID].Observe(g.nodeID == healthyNodeID, now)
		}
	}
	s.mu.Unlock()
	s.reconcile(ctx, groups, healthyNodeID)
	if ctx.Err() != nil {
		return
	}
	if s.cfg.AfterTick != nil {
		s.cfg.AfterTick(ctx)
	}
	s.publishCurrent()
	probeName := result.outcome.String()
	if inconclusive {
		probeName = sqlite.NodeProbeInconclusive
	}
	s.persist(ctx, groups, probeName)
}

func (s *Supervisor) currentStatus() Status {
	if s.clockWrong {
		return StatusClockWrong
	}
	if s.appUpdate {
		return StatusAppUpdateRequired
	}
	if s.unauthorized {
		return StatusReconnectRequired
	}
	if s.appUpdate {
		return StatusAppUpdateRequired
	}
	if s.needsUpdate {
		return StatusUpdateRequired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range s.hysteresis {
		if h.Mode() == ModeFallback {
			return StatusConnectedDirectly
		}
	}
	return StatusConnected
}

func (s *Supervisor) publishCurrent() { s.publish(s.currentStatus()) }

func (s *Supervisor) publish(status Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if status == s.published {
		return
	}
	s.published = status
	for _, subscriber := range s.subscribers {
		select {
		case <-subscriber:
		default:
		}
		subscriber <- status
	}
}

// persist writes node_client_status when a Node's state or account count changed since the last write (decision
// 6: transitions, not every probe), and as a heartbeat when a row's last write is sqlite.NodeClientStatusRefresh old:
// a reader takes a row older than sqlite.NodeClientStatusStaleAfter for a stopped supervisor (unknown), so a steady
// state costs one small write a minute. A Node's row carries the device's reconnect or update state, else its own
// mode; since moves only when the state does. A failed write is tried again on the next cycle.
func (s *Supervisor) persist(ctx context.Context, groups []group, probe string) {
	if !s.persistedLoaded {
		stored, err := s.cfg.Store.NodeClientStatus(ctx)
		if err != nil {
			s.logf("reach: the persisted status could not be read; the next tick retries")
			return
		}
		s.persisted = map[string]sqlite.NodeClientStatusRow{}
		for _, row := range stored {
			s.persisted[row.NodeID] = row
		}
		s.persistedLoaded = true
	}
	now := s.cfg.Clock.Now()
	rows := make([]sqlite.NodeClientStatusRow, 0, len(groups))
	changed := len(groups) != len(s.persisted)
	s.mu.Lock()
	for _, g := range groups {
		state := sqlite.NodeClientConnected
		switch {
		case s.clockWrong:
			state = sqlite.NodeClientClockWrong
		case s.appUpdate:
			state = sqlite.NodeClientAppUpdateRequired
		case s.unauthorized:
			state = sqlite.NodeClientReconnectRequired
		case s.appUpdate:
			state = sqlite.NodeClientAppUpdateRequired
		case s.needsUpdate:
			state = sqlite.NodeClientUpdateRequired
		case s.hysteresis[g.nodeID].Mode() == ModeFallback:
			state = sqlite.NodeClientConnectedDirectly
		}
		nodeProbe := probe
		if nodeProbe == sqlite.NodeProbeHealthy && g.nodeID != s.reachableNodeID {
			nodeProbe = sqlite.NodeProbeUnhealthy
		}
		row := sqlite.NodeClientStatusRow{NodeID: g.nodeID, State: state, Since: now, NodeBackedAccountCount: len(g.sources),
			LastProbe: nodeProbe, LastProbeAt: now}
		previous, had := s.persisted[g.nodeID]
		if had && previous.State == state {
			row.Since = previous.Since
		}
		if !had || previous.State != state || previous.NodeBackedAccountCount != row.NodeBackedAccountCount ||
			now.Sub(previous.LastProbeAt) >= sqlite.NodeClientStatusRefresh || previous.LastProbeAt.After(now) {
			changed = true
		}
		rows = append(rows, row)
	}
	s.mu.Unlock()
	if !changed {
		return
	}
	if _, err := s.cfg.Store.WriteNodeClientStatus(ctx, rows); err != nil {
		s.logf("reach: the status was not written (%v); the next tick retries", err)
		return
	}
	s.persisted = map[string]sqlite.NodeClientStatusRow{}
	for _, row := range rows {
		s.persisted[row.NodeID] = row
	}
}

// probe runs one probe at a time: while an earlier probe is still running (it timed out but hasn't returned) this
// tick counts as timed out.
func (s *Supervisor) probe(ctx context.Context) probeResult {
	s.probeMu.Lock()
	if s.probeInFlight {
		s.probeMu.Unlock()
		return probeResult{outcome: probeTimedOut}
	}
	s.probeInFlight = true
	s.probeMu.Unlock()
	compatible := s.compatibleNodeID
	answer := make(chan probeResult, 1)
	s.probes.Add(1)
	go func() {
		defer s.probes.Done()
		// A probe that panics (a Node answer that trips a decoder) is an unhealthy probe (FFI-1).
		result := probeResult{outcome: probeUnhealthy}
		_ = safego.Guard("node reach: probe", safego.FaultFrom(ctx), func() error {
			result = performProbe(ctx, s.cfg.Sessions, compatible)
			return nil
		})
		s.probeMu.Lock()
		s.probeInFlight = false
		s.probeMu.Unlock()
		answer <- result
	}()
	timer := s.cfg.Clock.NewTimer(s.policy.ProbeTimeout)
	s.awaitingProbe.Store(true)
	var result probeResult
	select {
	case result = <-answer:
	case <-timer.C():
		result = probeResult{outcome: probeTimedOut}
	case <-ctx.Done():
		result = probeResult{outcome: probeTimedOut}
	}
	s.awaitingProbe.Store(false)
	timer.Stop()
	if result.outcome == probeHealthy && result.confirmed {
		s.compatibleNodeID = result.nodeID
	}
	return result
}

// reconcile moves each Node's accounts to its hysteresis mode, then drains.
func (s *Supervisor) reconcile(ctx context.Context, groups []group, reachable string) {
	canDispatch := s.cfg.MayDispatch == nil || s.cfg.MayDispatch(ctx)
	returnedAny := false
	for _, g := range groups {
		s.mu.Lock()
		h := s.hysteresis[g.nodeID]
		mode := ModeNode
		if h != nil {
			mode = h.Mode()
		}
		s.mu.Unlock()
		if h == nil {
			continue
		}
		switch mode {
		case ModeFallback:
			// Only an account this device can sign in to directly falls back; the rest stay with their Node, their
			// changes waiting for it.
			var entered []string
			for _, source := range g.sources {
				if *source.Mode != string(ModeNode) {
					continue
				}
				if s.cfg.MayFallBack != nil && !s.cfg.MayFallBack(ctx, source.AccountID) {
					continue
				}
				if s.flip(ctx, source, ModeFallback) {
					entered = append(entered, source.AccountID)
				}
			}
			if len(entered) > 0 {
				s.logf("reach: Sync Node unreachable: %d account(s) connected directly", len(entered))
			}
			if canDispatch {
				for _, account := range entered {
					s.cfg.Router.DispatchPending(ctx, account)
				}
			}
			// Accounts that were already in fallback: re-drain queued rows.
			var already []string
			for _, source := range g.sources {
				if *source.Mode == string(ModeFallback) {
					already = append(already, source.AccountID)
				}
			}
			s.redrain(ctx, already, false, canDispatch)
		case ModeNode:
			if g.nodeID != reachable {
				continue
			}
			var returned []string
			for _, source := range g.sources {
				if *source.Mode == string(ModeFallback) && s.flip(ctx, source, ModeNode) {
					returned = append(returned, source.AccountID)
				}
			}
			for _, account := range returned {
				if _, err := s.cfg.Router.RerouteUnstartedDirectIntents(ctx, account); err != nil {
					s.logf("reach: return: the unstarted intents could not be read; the next drain retries")
				}
			}
			if canDispatch {
				for _, account := range returned {
					s.cfg.Router.SettleAdmittedIntents(ctx, account)
					s.cfg.Router.DispatchPending(ctx, account)
				}
				if len(returned) > 0 {
					s.lastSettle, s.hasSettled = s.cfg.Clock.Now(), true
				}
			}
			if len(returned) > 0 {
				returnedAny = true
				s.logf("reach: Sync Node reachable again: %d account(s) follow the Node", len(returned))
			}
			// Every account of the Node: settling a change already with the Node needs only the Node, even while an
			// account's return waits for a change to its provider.
			all := make([]string, 0, len(g.sources))
			for _, source := range g.sources {
				all = append(all, source.AccountID)
			}
			s.redrain(ctx, all, true, canDispatch)
		}
	}
	if returnedAny && ctx.Err() == nil {
		s.cfg.Mirror.Wake(ctx)
	}
}

// flip compare-and-swaps one account's mode with the host facts read right before it. A stale generation, a
// refusal, a facts read error or a store error leaves it for the next tick.
func (s *Supervisor) flip(ctx context.Context, source store.MailSource, mode Mode) bool {
	facts, err := s.cfg.Facts.NodeHostFacts(ctx, source.AccountID)
	if err != nil {
		s.logf("reach: a mail mode change waits: the host facts could not be read; the next tick retries")
		return false
	}
	_, err = s.cfg.Store.ReplaceMailMode(ctx, source, string(mode), sqlite.MailModeFacts{
		DeliveryJobsUnresolved: facts.DeliveryJobsUnresolved, JobsUnresolved: facts.JobsUnresolved, DeletionPending: facts.DeletionPending,
	}, s.cfg.Clock.Now)
	if err != nil {
		reason := "a storage error"
		if refusal, ok := sqlite.AsRefusal(err); ok {
			reason = string(refusal)
		}
		s.logf("reach: a mail mode change was not written (%s); the next tick retries it", reason)
		return false
	}
	s.announce(ctx, source.AccountID)
	return true
}

// announce emits MailboxChanged for a written flip at the change log's last seq (announceSourceWrites). A seq read
// error or an empty log announces nothing: the flip is stored, and the next MailboxChanged carries it.
func (s *Supervisor) announce(ctx context.Context, account string) {
	if s.cfg.MailboxChanged == nil {
		return
	}
	seq, err := s.cfg.Store.LastChangeSeq(ctx)
	if err != nil || seq == 0 {
		s.logf("reach: a mail mode change was written but not announced; the next change carries it")
		return
	}
	s.cfg.MailboxChanged(account, seq)
}

// redrain is the periodic drain while rows wait: pending rows are dispatched every tick; admitted/uncertain Node
// rows are settled at most every SettleInterval. A read error skips the account until the next tick.
func (s *Supervisor) redrain(ctx context.Context, accounts []string, settle, canDispatch bool) {
	if !canDispatch || len(accounts) == 0 {
		return
	}
	settleDue := settle && (!s.hasSettled || s.cfg.Clock.Now().Sub(s.lastSettle) >= s.policy.SettleInterval)
	settled := false
	for _, account := range accounts {
		if ctx.Err() != nil {
			return
		}
		waitingSettle, waitingDispatch, err := s.cfg.Store.NodeIntentsWaiting(ctx, account)
		if err != nil {
			continue
		}
		if settleDue && waitingSettle {
			s.cfg.Router.SettleAdmittedIntents(ctx, account)
			settled = true
		}
		if waitingDispatch {
			s.cfg.Router.DispatchPending(ctx, account)
		}
	}
	if settled {
		s.lastSettle, s.hasSettled = s.cfg.Clock.Now(), true
	}
}
