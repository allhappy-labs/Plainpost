package switcher

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The membership the lane's custody is enrolled under (nodetest's lane enrollment).
const membership = "acc-0"

// The fake Node lists AccountA as user0@example.test and AccountB as user1@example.test (both gmail, ready).
const (
	userA = "user0@example.test"
	userB = "user1@example.test"
)

var (
	idA = StableAccountID(userA)
	idB = StableAccountID(userB)
)

type harness struct {
	t        *testing.T
	ctx      context.Context
	db       *sqlite.DB
	clock    *nodetest.Clock
	node     *nodetest.Node
	lane     *nodetest.Lane
	facts    *nodetest.HostFacts
	accounts *fakeAccounts
	sessions *fakeSessions
	snoozes  *fakeSnoozes
	calendar *calendarRecorder
	changes  *changeRecorder
	sw       *Switcher
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clock := nodetest.NewClock(time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC))
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{7}))
	custody.Enroll(membership, nodetest.LaneEnrollment(1))
	node := nodetest.New(t, nodetest.Config{Clock: clock, Verify: custody.Verification(membership)})
	nodeID, _ := identity.ParseDeviceID(nodetest.VectorNode)
	lane := nodetest.NewLane(node, custody, clock, nodeID)
	t.Cleanup(func() { _ = lane.Close() })
	h := &harness{t: t, ctx: ctx, db: db, clock: clock, node: node, lane: lane, facts: nodetest.NewHostFacts(),
		accounts: &fakeAccounts{db: db}, snoozes: &fakeSnoozes{local: map[string][]LocalSnooze{}},
		calendar: &calendarRecorder{}, changes: &changeRecorder{}}
	h.sessions = &fakeSessions{lane: lane, trust: &Trust{NodeID: nodetest.VectorNode, Membership: membership, TrustEpoch: 1, ReadWrite: true}}
	h.sw = h.newSwitcher(nil)
	return h
}

func (h *harness) newSwitcher(adjust func(*Config)) *Switcher {
	cfg := Config{Store: h.db, Facts: h.facts, Accounts: h.accounts, Sides: []Side{{Key: testSide, NodeID: nodetest.VectorNode, Sessions: h.sessions}}, Snoozes: h.snoozes, Clock: h.clock,
		SourceChanged: h.calendar.changed, Changed: h.changes.add, Logf: func(format string, args ...any) { h.t.Logf(format, args...) }}
	if adjust != nil {
		adjust(&cfg)
	}
	sw, err := New(cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	return sw
}

// direct adds a Direct local account signed in here, with its source row (generation 1).
func (h *harness) direct(id, email string) {
	h.t.Helper()
	h.accounts.add(LocalAccount{ID: id, Email: email, SignIn: SignedInHere})
	h.exec(`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES (?, 'direct', 1, 0)`, id)
}

func (h *harness) source(id string) (store.MailSource, bool) {
	h.t.Helper()
	sources, err := h.db.MailSources(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, source := range sources {
		if source.AccountID == id {
			return source, true
		}
	}
	return store.MailSource{}, false
}

func (h *harness) kind(id string) string {
	h.t.Helper()
	source, ok := h.source(id)
	if !ok {
		return "none"
	}
	return source.Kind
}

func (h *harness) pendingEntries() []PendingSwitch {
	h.t.Helper()
	entries, err := pendingStore{store: h.db, key: pendingKey(membership)}.load(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	return entries
}

func (h *harness) pendingIDs() []string {
	var ids []string
	for _, entry := range h.pendingEntries() {
		ids = append(ids, entry.AccountID)
	}
	return ids
}

// exec runs SQL on the store (seeding and inspection).
func (h *harness) exec(query string, args ...any) {
	h.t.Helper()
	if err := h.db.ExecForTest(h.ctx, query, args...); err != nil {
		h.t.Fatal(err)
	}
}

// value is the first column of the query's one row (nil for NULL).
func (h *harness) value(query string, args ...any) any {
	h.t.Helper()
	rows, err := h.db.DumpRows(h.ctx, query, args...)
	if err != nil || len(rows) != 1 {
		h.t.Fatalf("%s: %v %v", query, rows, err)
	}
	for _, value := range rows[0] {
		return value
	}
	return nil
}

type fakeSessions struct {
	mu       sync.Mutex
	lane     *nodetest.Lane
	trust    *Trust
	fail     error
	trustSeq []*Trust // answered in turn before trust (an attach reads it twice)
	// nodeID and member are the lane's Node and custody account (nodetest.VectorNode and membership when empty).
	nodeID, member string
}

func (f *fakeSessions) Trust(context.Context) (*Trust, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.trustSeq) > 0 {
		next := f.trustSeq[0]
		f.trustSeq = f.trustSeq[1:]
		return next, nil
	}
	if f.trust == nil {
		return nil, nil
	}
	copy := *f.trust
	return &copy, nil
}

func (f *fakeSessions) Session(ctx context.Context, account string) (string, nodeclient.Session, error) {
	f.mu.Lock()
	fail := f.fail
	f.mu.Unlock()
	if fail != nil {
		return "", nil, fail
	}
	member, nodeID := membership, nodetest.VectorNode
	if f.member != "" {
		member, nodeID = f.member, f.nodeID
	}
	if account == "" {
		account = member
	}
	session, err := f.lane.Session(ctx, account, member)
	return nodeID, session, err
}

type fakeAccounts struct {
	mu       sync.Mutex
	db       *sqlite.DB
	accounts []LocalAccount
	added    []NewNodeAccount
	removed  []string
}

func (f *fakeAccounts) add(account LocalAccount) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts = append(f.accounts, account)
}

func (f *fakeAccounts) LocalAccounts(context.Context) ([]LocalAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.accounts), nil
}

func (f *fakeAccounts) AddNodeAccount(_ context.Context, account NewNodeAccount) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.added = append(f.added, account)
	for _, existing := range f.accounts {
		if existing.ID == account.AccountID {
			return nil
		}
	}
	f.accounts = append(f.accounts, LocalAccount{ID: account.AccountID, Email: account.ProviderIdentity, SignIn: NotSignedInHere})
	return nil
}

// RemoveNodeAccount is the host's deleteNodeBackedAccountData: the core purge at the source's generation, then
// the accounts row.
func (f *fakeAccounts) RemoveNodeAccount(ctx context.Context, source store.MailSource) error {
	raw, _ := json.Marshal(map[string]any{"kind": "PurgeAccountMail", "accountID": source.AccountID, "expectedNodeGeneration": source.Generation})
	if _, err := f.db.ApplyOps(ctx, sqlite.FamilyJournal, []json.RawMessage{raw}, nil); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, source.AccountID)
	f.accounts = slices.DeleteFunc(f.accounts, func(a LocalAccount) bool { return a.ID == source.AccountID })
	return nil
}

type fakeSnoozes struct {
	mu       sync.Mutex
	local    map[string][]LocalSnooze
	returned []string // account/jobID
	removed  []string
	adopted  []string
}

func (f *fakeSnoozes) set(account string, jobs ...LocalSnooze) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.local[account] = jobs
}

func (f *fakeSnoozes) jobs(account string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, job := range f.local[account] {
		ids = append(ids, job.JobID)
	}
	return ids
}

func (f *fakeSnoozes) Pending(_ context.Context, account string) ([]LocalSnooze, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.local[account]), nil
}

func (f *fakeSnoozes) drop(account, jobID string) {
	f.local[account] = slices.DeleteFunc(f.local[account], func(s LocalSnooze) bool { return s.JobID == jobID })
}

func (f *fakeSnoozes) Remove(_ context.Context, account, jobID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, account+"/"+jobID)
	f.drop(account, jobID)
	return nil
}

func (f *fakeSnoozes) ReturnNow(_ context.Context, account string, job LocalSnooze) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.returned = append(f.returned, account+"/"+job.JobID)
	f.drop(account, job.JobID)
	return nil
}

func (f *fakeSnoozes) Adopt(_ context.Context, account string, job LocalSnooze) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adopted = append(f.adopted, account+"/"+job.JobID)
	for _, existing := range f.local[account] {
		if existing.JobID == job.JobID {
			return nil
		}
	}
	f.local[account] = append(f.local[account], job)
	return nil
}

type calendarRecorder struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (c *calendarRecorder) changed(_ context.Context, account string, from, to Route) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, account+":"+string(from)+"→"+string(to))
	return c.err
}

func (c *calendarRecorder) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

type changeRecorder struct {
	mu      sync.Mutex
	changes []Change
}

func (c *changeRecorder) add(change Change) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changes = append(c.changes, change)
}

func (c *changeRecorder) all() []Change {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.changes)
}

var errScripted = errors.New("scripted")

// testSide is the harness's one membership's side key (its Node account).
const testSide = "node-account"

// side is the harness's installed side.
func (h *harness) side() Side {
	side, _ := h.sw.side(testSide)
	return side
}
