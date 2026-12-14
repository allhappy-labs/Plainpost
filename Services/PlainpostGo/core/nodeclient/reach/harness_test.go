package reach

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Go port of NodeReachabilitySupervisorHarness: a real core store, a scripted Node over HTTPS (nodetest) with
// fake custody, fake host facts derived from a fake app DB's jobs, the real intent router (core/nodeclient/router)
// over the harness store and sessions behind a recording wrapper, a recording Direct route and mirror waker, and a
// step-driven clock.

const (
	sessionNode = nodetest.VectorNode
	otherNode   = nodetest.VectorOtherNode
	laneAccount = "lane"
)

// testClock is ReachabilityTestClock: a nodeclient.Clock whose timers fire only when the test advances it.
type testClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*testTimer]struct{}
}

type testTimer struct {
	clock    *testClock
	deadline time.Time
	ch       chan time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC), timers: map[*testTimer]struct{}{}}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) NewTimer(d time.Duration) nodeclient.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &testTimer{clock: c, deadline: c.now.Add(d), ch: make(chan time.Time, 1)}
	if d <= 0 {
		timer.ch <- c.now
		return timer
	}
	c.timers[timer] = struct{}{}
	return timer
}

// Advance moves time by d and fires every timer now due; it returns how many fired.
func (c *testClock) Advance(d time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	fired := 0
	for timer := range c.timers {
		if !timer.deadline.After(c.now) {
			delete(c.timers, timer)
			timer.ch <- c.now
			fired++
		}
	}
	return fired
}

// Sleepers is the number of timers waiting.
func (c *testClock) Sleepers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

func (t *testTimer) C() <-chan time.Time { return t.ch }

func (t *testTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	_, waiting := t.clock.timers[t]
	delete(t.clock.timers, t)
	return waiting
}

// sleep waits d on clock (ctx ends it early).
func sleep(ctx context.Context, clock nodeclient.Clock, d time.Duration) error {
	timer := clock.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// eventLog is ReachabilityEventLog.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *eventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func (l *eventLog) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = nil
}

func (l *eventLog) count(event string) int {
	n := 0
	for _, e := range l.all() {
		if e == event {
			n++
		}
	}
	return n
}

// recordingStore logs each written flip as mode:<account index>:<mode> (the .accounts signal's place in the
// supervisor's call order) and counts status writes.
type recordingStore struct {
	*sqlite.DB
	h            *harness
	statusWrites atomic.Int64
	failStatus   atomic.Bool
}

func (s *recordingStore) ReplaceMailMode(ctx context.Context, source store.MailSource, mode string, facts sqlite.MailModeFacts, now func() time.Time) (bool, error) {
	end, err := s.DB.ReplaceMailMode(ctx, source, mode, facts, now)
	if err == nil {
		s.h.accountSignals.Add(1)
		s.h.log.add(fmt.Sprintf("mode:%d:%s", s.h.index(source.AccountID), mode))
	}
	return end, err
}

func (s *recordingStore) WriteNodeClientStatus(ctx context.Context, rows []sqlite.NodeClientStatusRow) (bool, error) {
	if s.failStatus.Load() {
		return false, errors.New("test: status write refused")
	}
	s.statusWrites.Add(1)
	return s.DB.WriteNodeClientStatus(ctx, rows)
}

// recordingRouter is RecordingReachabilityRouter: it logs the supervisor's router calls and passes them to the real
// router (after the hooks a test sets).
type recordingRouter struct {
	log        *eventLog
	real       *router.Router
	mu         sync.Mutex
	onSettle   func(account string)
	onDispatch func(account string)
	settleGate chan struct{} // the next settle waits until it is closed
	settleIn   chan struct{} // closed when that settle arrived
}

func (r *recordingRouter) RerouteUnstartedDirectIntents(ctx context.Context, account string) (int, error) {
	r.log.add("reroute")
	return r.real.RerouteUnstartedDirectIntents(ctx, account)
}

func (r *recordingRouter) SettleAdmittedIntents(ctx context.Context, account string) {
	r.log.add("settle")
	r.mu.Lock()
	gate, arrived, hook := r.settleGate, r.settleIn, r.onSettle
	r.settleGate, r.settleIn = nil, nil
	r.mu.Unlock()
	if gate != nil {
		close(arrived)
		select {
		case <-gate:
		case <-ctx.Done():
		}
	}
	if hook != nil {
		hook(account)
	}
	r.real.SettleAdmittedIntents(ctx, account)
}

func (r *recordingRouter) DispatchPending(ctx context.Context, account string) {
	r.log.add("dispatchPending")
	r.mu.Lock()
	hook := r.onDispatch
	r.mu.Unlock()
	if hook != nil {
		hook(account)
	}
	r.real.DispatchPending(ctx, account)
}

// recordingDirect is the router's Direct route here: it logs each write's intent kind and succeeds.
type recordingDirect struct {
	mu    sync.Mutex
	calls []string
}

func (d *recordingDirect) Perform(_ context.Context, _ string, kind sqlite.MailIntentKind, _ string, _ *string, _ int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, string(kind))
	return nil
}

func (d *recordingDirect) SaveDraft(context.Context, sqlite.DraftRecord, string, int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, string(sqlite.MailIntentSaveDraft))
	return nil
}

func (d *recordingDirect) Send(context.Context, sqlite.DraftRecord, string, int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, string(sqlite.MailIntentSend))
	return nil
}

func (d *recordingDirect) all() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string{}, d.calls...)
}

// routerSessions is the router's Node port: the supervisor's reachable session for the account's Node, wrapped
// with the harness transport's retained answer (one client per session).
type routerSessions struct{ h *harness }

func (r routerSessions) Client(ctx context.Context, _ string, nodeID string) (router.NodeClient, bool) {
	h := r.h
	h.mu.Lock()
	sup := h.sup
	h.mu.Unlock()
	session, ok := sup.ReachableSession(ctx, nodeID)
	if !ok {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	client := h.routerClients[session]
	if client == nil {
		client = h.transport.Client(session)
		h.routerClients[session] = client
	}
	return client, true
}

// routerGrants is mayFallBack for the router, as the supervisor's.
type routerGrants struct{ h *harness }

func (g routerGrants) MayFallBack(_ context.Context, account string) (bool, error) {
	return g.h.mayFallBack == nil || g.h.mayFallBack[account], nil
}

// holdNextSettle holds the next settle pass until release is closed; arrived closes when it starts.
func (r *recordingRouter) holdNextSettle() (release chan struct{}, arrived chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settleGate, r.settleIn = make(chan struct{}), make(chan struct{})
	return r.settleGate, r.settleIn
}

type recordingMirror struct{ log *eventLog }

func (m recordingMirror) Wake(context.Context) { m.log.add("mirrorPass") }

// job is a fake app-DB durable_jobs row.
type job struct {
	kind, state string
	owner       int // -1: shared
}

// probeSessions is the harness's session factory: the scripted delay, error and availability, then the lane's
// session for the session Node.
type probeSessions struct{ h *harness }

func (p probeSessions) ProbeSession(ctx context.Context) (string, nodeclient.Session, error) {
	h := p.h
	if delay := time.Duration(h.probeDelay.Load()); delay > 0 {
		if err := sleep(ctx, h.clock, delay); err != nil {
			return "", nil, err
		}
	}
	h.mu.Lock()
	sessionErr := h.sessionError
	h.mu.Unlock()
	if sessionErr != nil {
		return "", nil, sessionErr
	}
	if !h.sessionAvailable.Load() {
		return "", nil, errors.New("test: the session can't be resolved")
	}
	return sessionNode, h.session, nil
}

type harnessOptions struct {
	modes       []Mode   // "" for a Direct account
	boundTo     []string // "" or "session": the session's Node; "other": the other Node
	vaultClosed bool
	mayFallBack []int // nil: every account
	policy      Policy
	start       bool
}

type harness struct {
	t          *testing.T
	ctx        context.Context
	db         *sqlite.DB
	store      *recordingStore
	accountIDs []string
	clock      *testClock
	node       *nodetest.Node
	session    nodeclient.Session
	facts      *nodetest.HostFacts
	log        *eventLog
	router     *recordingRouter
	direct     *recordingDirect
	transport  *nodetest.Transport
	lane       *nodetest.Lane
	sup        *Supervisor
	policy     Policy

	vaultOpen        atomic.Bool
	sessionAvailable atomic.Bool
	probeDelay       atomic.Int64
	probeMayHang     atomic.Bool
	invalidations    atomic.Int64
	ticks            atomic.Int64
	accountSignals   atomic.Int64
	announced        []announcement // MailboxChanged calls, under mu
	mayFallBack      map[string]bool

	mu            sync.Mutex
	routerClients map[nodeclient.Session]*nodetest.RouterClient
	sessionError  error
	activity      *LaneActivity
	jobs          map[string]job
	deletion      map[int]bool
	nextJob       int
}

func newHarness(t *testing.T, options harnessOptions) *harness {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clock := newTestClock()
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{7}))
	custody.Enroll(laneAccount, nodetest.LaneEnrollment(1))
	node := nodetest.New(t, nodetest.Config{Clock: clock, Verify: custody.Verification(laneAccount)})
	nodeID, _ := identity.ParseDeviceID(sessionNode)
	lane := nodetest.NewLane(node, custody, clock, nodeID)
	t.Cleanup(func() { _ = lane.Close() })
	session, err := lane.Session(ctx, laneAccount, laneAccount)
	if err != nil {
		t.Fatal(err)
	}
	if len(options.modes) == 0 {
		options.modes = []Mode{ModeNode}
	}
	if options.policy.ProbeInterval == 0 {
		options.policy = Production
	}
	h := &harness{t: t, ctx: ctx, db: db, clock: clock, node: node, session: session, facts: nodetest.NewHostFacts(),
		log: &eventLog{}, policy: options.policy, jobs: map[string]job{}, deletion: map[int]bool{}}
	h.lane = lane
	h.store = &recordingStore{DB: db, h: h}
	h.direct, h.transport, h.routerClients = &recordingDirect{}, nodetest.NewTransport(node), map[nodeclient.Session]*nodetest.RouterClient{}
	h.router = &recordingRouter{log: h.log, real: router.New(router.Config{Store: db, Direct: h.direct, Clock: clock, OpenedAt: clock.Now(),
		Grants: routerGrants{h: h}, Sleep: func(context.Context, time.Duration) error { return nil }})}
	h.router.real.Attach(routerSessions{h: h})
	h.setVault(!options.vaultClosed)
	h.sessionAvailable.Store(true)
	for index := range options.modes {
		h.accountIDs = append(h.accountIDs, fmt.Sprintf("acc-%d", index))
	}
	if options.mayFallBack != nil {
		h.mayFallBack = map[string]bool{}
		for _, index := range options.mayFallBack {
			h.mayFallBack[h.accountIDs[index]] = true
		}
	}
	for index, mode := range options.modes {
		if mode == "" {
			continue
		}
		bound := sessionNode
		if index < len(options.boundTo) && options.boundTo[index] == "other" {
			bound = otherNode
		}
		h.persist(index, mode, bound)
	}
	h.refreshFacts()
	h.sup = h.makeSupervisor(options.policy)
	t.Cleanup(func() { h.supervisor().Stop() })
	if options.start {
		h.start()
	}
	return h
}

func (h *harness) index(account string) int {
	for index, id := range h.accountIDs {
		if id == account {
			return index
		}
	}
	return -1
}

func (h *harness) makeSupervisor(policy Policy) *Supervisor {
	h.t.Helper()
	sup, err := New(Config{
		Store: h.store, Facts: h.facts, Sessions: probeSessions{h: h}, Router: h.router, Mirror: recordingMirror{log: h.log},
		Clock: h.clock, Policy: policy,
		Invalidate:  func(context.Context) { h.invalidations.Add(1) },
		MayDispatch: func(context.Context) bool { return h.vaultOpen.Load() },
		LaneActivity: func() (LaneActivity, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.activity == nil {
				return LaneActivity{}, false
			}
			return *h.activity, true
		},
		AfterTick: func(context.Context) { h.ticks.Add(1) },
		MayFallBack: func(_ context.Context, account string) bool {
			return h.mayFallBack == nil || h.mayFallBack[account]
		},
		MailboxChanged: func(account string, seq int64) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.announced = append(h.announced, announcement{account: account, seq: seq})
		},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return sup
}

// announcement is one Config.MailboxChanged call.
type announcement struct {
	account string
	seq     int64
}

func (h *harness) announcements() []announcement {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]announcement(nil), h.announced...)
}

// persist binds account index to node in mode (from Direct: a join, generation 1; then a mode flip).
func (h *harness) persist(index int, mode Mode, node string) {
	h.t.Helper()
	logical := nodetest.AccountA
	if index != 0 {
		logical = nodetest.AccountB
	}
	h.applySource(sqlite.AccountMailSource{AccountID: h.accountIDs[index], Kind: "node_backed", Mode: ptr("node"), NodeID: ptr(node),
		LogicalMailboxID: ptr(identity.EncodeLogicalMailboxID(logical)), ProviderIdentity: ptr(fmt.Sprintf("user%d@example.test", index)),
		Generation: 1}, 0, sqlite.MailModeFacts{})
	if mode == ModeFallback {
		source := h.source(index)
		if _, err := h.db.ReplaceMailMode(h.ctx, *source, string(ModeFallback), sqlite.MailModeFacts{}, h.clock.Now); err != nil {
			h.t.Fatal(err)
		}
	}
}

// applySource runs one ReplaceMailSource op.
func (h *harness) applySource(source sqlite.AccountMailSource, expected int64, facts sqlite.MailModeFacts) error {
	raw, err := json.Marshal(struct {
		Kind string `json:"kind"`
		sqlite.ReplaceMailSourceOp
	}{"ReplaceMailSource", sqlite.ReplaceMailSourceOp{Source: source, ExpectedGeneration: expected,
		DeliveryJobsUnresolved: facts.DeliveryJobsUnresolved, JobsUnresolved: facts.JobsUnresolved, DeletionPending: facts.DeletionPending}})
	if err != nil {
		h.t.Fatal(err)
	}
	_, err = h.db.ApplyOps(h.ctx, sqlite.FamilyJournal, []json.RawMessage{raw}, h.clock.Now)
	return err
}

func ptr(value string) *string { return &value }

// source is account index's stored source (nil: none, a Direct account).
func (h *harness) source(index int) *store.MailSource {
	h.t.Helper()
	sources, err := h.db.MailSources(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, source := range sources {
		if source.AccountID == h.accountIDs[index] {
			return &source
		}
	}
	return nil
}

// mode is account index's mode ("" for Direct).
func (h *harness) mode(index int) Mode {
	source := h.source(index)
	if source == nil || source.Mode == nil {
		return ""
	}
	return Mode(*source.Mode)
}

// insertJob is a durable job of kind in state, owned by account owner (-1: shared).
func (h *harness) insertJob(kind, state string, owner int) string {
	h.mu.Lock()
	h.nextJob++
	id := fmt.Sprintf("job-%d", h.nextJob)
	h.jobs[id] = job{kind: kind, state: state, owner: owner}
	h.mu.Unlock()
	h.refreshFacts()
	return id
}

func (h *harness) finishJob(id string) {
	h.mu.Lock()
	j, ok := h.jobs[id]
	if ok {
		j.state = "completed"
		h.jobs[id] = j
	}
	h.mu.Unlock()
	if !ok {
		h.t.Fatalf("no job %s", id)
	}
	h.refreshFacts()
}

func (h *harness) setDeletionPending(index int) {
	h.mu.Lock()
	h.deletion[index] = true
	h.mu.Unlock()
	h.refreshFacts()
}

// refreshFacts derives each account's host facts from the fake app DB as mailSourceAppFacts does: an unresolved
// job (queued, running, paused, delivery-uncertain) owned by the account or shared; for delivery, only
// approved-delivery and deny-send.
func (h *harness) refreshFacts() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for index, account := range h.accountIDs {
		var facts nodeclient.AccountFacts
		for _, j := range h.jobs {
			switch j.state {
			case "queued", "running", "paused", "delivery-uncertain":
			default:
				continue
			}
			if j.owner != -1 && j.owner != index {
				continue
			}
			facts.JobsUnresolved = true
			if j.kind == "approved-delivery" || j.kind == "deny-send" {
				facts.DeliveryJobsUnresolved = true
			}
		}
		facts.DeletionPending = h.deletion[index]
		h.facts.Set(account, facts)
	}
}

// seedDirectSendUnresolved and seedNodeSendUnresolved are the core's own facts (direct_send_intents,
// node_send_intents) the source write reads in its transaction.
func (h *harness) seedDirectSendUnresolved(index int) {
	h.t.Helper()
	if err := h.db.ExecForTest(h.ctx, `INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at)
		VALUES ('drf_vector_direct', 'hash', ?, 'submitting', 0, 0)`, h.accountIDs[index]); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) seedNodeSendUnresolved(index int) {
	h.t.Helper()
	generation := int64(0)
	if source := h.source(index); source != nil {
		generation = source.Generation
	}
	if err := h.db.ExecForTest(h.ctx, `INSERT INTO node_send_intents (account_id, source_generation, idempotency_key,
			canonical_operation_sha256, state, created_at, updated_at)
		VALUES (?, ?, 'vector-key', zeroblob(32), 'pending', 0, 0)`, h.accountIDs[index], generation); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) setActivity(activity *LaneActivity) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.activity = activity
}

func (h *harness) setSessionError(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sessionError = err
}

// start runs the supervisor and waits for its first cycle to park.
func (h *harness) start() {
	h.t.Helper()
	before := h.sup.cycles.Load()
	h.sup.Start(h.ctx)
	h.waitUntilParked(before)
}

// restart replaces the supervisor with a fresh one over the same store, as a service restart does.
func (h *harness) restart(policy Policy) {
	h.t.Helper()
	h.sup.Stop()
	next := h.makeSupervisor(policy)
	h.mu.Lock()
	h.sup = next
	h.mu.Unlock()
	h.start()
}

func (h *harness) supervisor() *Supervisor {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sup
}

// setVault opens or locks the vault: the supervisor's MayDispatch and the router's Direct gate follow it.
func (h *harness) setVault(open bool) {
	h.vaultOpen.Store(open)
	h.router.real.SetVaultOpen(open)
}

// advance moves the clock one second at a time, letting every probe cycle that falls due finish before time moves
// on.
func (h *harness) advance(d time.Duration) {
	h.t.Helper()
	for remaining := d; remaining > 0; {
		step := min(time.Second, remaining)
		remaining -= step
		before := h.sup.cycles.Load()
		if h.clock.Advance(step) > 0 {
			if h.probeMayHang.Load() {
				// A woken probe (not the loop) may still be finishing: let it run before time moves on.
				time.Sleep(20 * time.Millisecond)
			}
			h.waitUntilParked(before)
		}
	}
}

func (h *harness) waitUntilParked(before int64) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		cycles, cycling := h.sup.cycles.Load(), h.sup.cycling.Load()
		if cycles > before && !cycling && h.clock.Sleepers() > 0 {
			return
		}
		if h.probeMayHang.Load() && cycling && h.sup.awaitingProbe.Load() && h.clock.Sleepers() > 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	h.t.Fatal("the supervisor never finished its probe cycle")
}

// failStatus answers the next times status probes with a node-sync problem.
func (h *harness) failStatus(category string, times int) {
	h.node.FailRoute("/v1/status", nodetest.ProblemAnswer(category, ""), times)
}

// statusRows is node_client_status as "<node>:<state>:<count>".
func (h *harness) statusRows() []string {
	h.t.Helper()
	rows, err := h.db.NodeClientStatus(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, fmt.Sprintf("%s:%s:%d", row.NodeID[len(row.NodeID)-3:], row.State, row.NodeBackedAccountCount))
	}
	sort.Strings(out)
	return out
}

// statusCount counts reached GET /v1/status requests.
func (h *harness) statusCount() int { return h.node.Count("/v1/status") }

func (h *harness) capabilityCount() int { return h.node.Count("/v1/mail/capabilities") }

func joined(list []string) string { return strings.Join(list, ",") }

// seedDraft puts a draft of account 0 in the store and returns its ID.
func (h *harness) seedDraft(ref string) string {
	h.t.Helper()
	id := "drf-" + ref
	if _, _, err := h.db.SaveDraft(h.ctx, sqlite.DraftRecord{ID: id, AccountID: h.accountIDs[0], From: "user0@example.test",
		To: []string{"to@example.test"}, Cc: []string{}, Bcc: []string{}, Subject: "Held", BodyPlain: "Held send", CreatedBy: "local-user"}, nil); err != nil {
		h.t.Fatal(err)
	}
	return id
}

// seedMessage puts a message of account 0 in the store and returns its ID: mirrored, as the mirror commits a Node
// copy ("node-<ref>") and finishes the account's bootstrap; else a local one direct sync left (no Node link).
func (h *harness) seedMessage(ref string, mirrored bool) string {
	h.t.Helper()
	account, id := h.accountIDs[0], "msg-"+ref
	h.mu.Lock()
	h.nextJob++
	uid := int64(40 + h.nextJob)
	h.mu.Unlock()
	if !mirrored {
		if err := h.db.ExecForTest(h.ctx, `INSERT INTO messages (id, from_email, subject, preview, body_text, smart_category, mailbox_path,
			account_id, rfc_message_id, sent_at) VALUES (?, 'a@example.test', 'Hi', 'Hi', 'Hi', 'personal', 'INBOX', ?, ?, 0)`, id, account, "<local-"+ref+"@example.test>"); err != nil {
			h.t.Fatal(err)
		}
		if err := h.db.ExecForTest(h.ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, 'INBOX', 7, ?, ?)`,
			account, uid, id); err != nil {
			h.t.Fatal(err)
		}
		return id
	}
	scope := map[string]any{"accountID": account, "nodeID": sessionNode, "logicalMailboxID": identity.EncodeLogicalMailboxID(nodetest.AccountA)}
	message := map[string]any{"id": id, "from": "a@example.test", "subject": "Hi", "preview": "Hi", "body": "Hi", "isSeen": false,
		"mailboxPath": "INBOX", "isDeleted": false, "references": []string{}, "to": []string{"b@example.test"}, "cc": []string{}}
	membership := map[string]any{"key": map[string]any{"accountID": account, "mailboxPath": "INBOX", "uidValidity": 1, "uid": uid}, "flags": []string{}}
	h.applyOp(sqlite.FamilyMirror, map[string]any{"kind": "CommitMirroredMessage", "message": message,
		"metadata": map[string]any{"to": []string{}, "cc": []string{}, "bcc": []string{}, "attachments": []any{}, "messageIdentifiers": []string{}},
		"scope":    scope, "nodeMessageID": "node-" + ref, "memberships": []any{membership}, "notification": map[string]any{"kind": "ineligible"},
		"preserveExistingBodies": false, "hydration": "complete", "nodeAttachmentIDs": []string{}})
	bootstrap := map[string]any{"snapshotCursor": "", "complete": true, "reconcileState": "none", "snapshotGeneration": 0, "sweepPending": false,
		"needsReseed": false, "everComplete": true}
	for key, value := range scope {
		bootstrap[key] = value
	}
	h.applyOp(sqlite.FamilyMirror, map[string]any{"kind": "SaveNodeMirrorAccountBootstrap", "bootstrap": bootstrap, "accountExists": true})
	return id
}

func (h *harness) applyOp(family sqlite.OpFamily, op map[string]any) {
	h.t.Helper()
	raw, err := json.Marshal(op)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.db.ApplyOps(h.ctx, family, []json.RawMessage{raw}, h.clock.Now); err != nil {
		h.t.Fatal(err)
	}
}

// intentRoute is the journal row's route ("" while unrouted).
func (h *harness) intentRoute(operationID string) string {
	h.t.Helper()
	record, err := h.db.MailIntent(h.ctx, operationID)
	if err != nil || record == nil {
		h.t.Fatalf("intent %s: %v", operationID, err)
	}
	if record.Route == nil {
		return ""
	}
	return string(*record.Route)
}

// intentState is the journal row's state.
func (h *harness) intentState(operationID string) string {
	h.t.Helper()
	record, err := h.db.MailIntent(h.ctx, operationID)
	if err != nil || record == nil {
		h.t.Fatalf("intent %s: %v", operationID, err)
	}
	return string(record.State)
}
