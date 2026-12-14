package nodeclient

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	corenode "github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/transport"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const testAccount = "11111111-1111-4111-8111-111111111111"

// laneTransport is Transport over P6-t's real session.Lane (the ffi's is the same, over the core's lane registry).
type laneTransport struct{ lane *session.Lane }

func (l laneTransport) Send(ctx context.Context, account string, request corenode.Request) (corenode.Response, error) {
	s, err := l.lane.OpenSession(ctx, account, account)
	if err != nil {
		return corenode.Response{}, err
	}
	return s.Proxy(ctx, request)
}

type world struct {
	t       *testing.T
	ctx     context.Context
	clock   *nodetest.Clock
	node    *nodetest.Node
	custody *nodetest.Custody
	lane    *session.Lane
	client  *Client
}

// newWorld is a client of testAccount on a real lane to nodetest's verifying Node.
func newWorld(t *testing.T) *world {
	t.Helper()
	clock := nodetest.NewClock(time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC))
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.NewKey())
	custody.Enroll(testAccount, nodetest.LaneEnrollment(1))
	node := nodetest.New(t, nodetest.Config{Clock: clock, Verify: custody.Verification(testAccount)})
	wireClient := transport.New(transport.Config{Dialer: node.Dialer(), RootCAs: node.RootCAs(), Wrap: node.WrapTransport})
	nodeID, _ := identity.ParseDeviceID(nodetest.VectorNode)
	lane := session.NewLane(session.Config{NodeID: nodeID, Custody: custody, Wire: wireClient, Clock: clock})
	t.Cleanup(func() { _ = lane.Close() })
	return &world{t: t, ctx: context.Background(), clock: clock, node: node, custody: custody, lane: lane,
		client: NewClient(laneTransport{lane}, testAccount)}
}

func (w *world) transport() Transport { return laneTransport{w.lane} }

// answer scripts one JSON answer.
func (w *world) answer(status int, body []byte) {
	w.node.Script(nodetest.Answer{Status: status, Body: body, Header: map[string]string{"Content-Type": "application/json"}})
}

// arrivals are the reached requests' "METHOD path" and bodies.
func (w *world) arrivals() ([]string, [][]byte) {
	var paths []string
	var bodies [][]byte
	for _, a := range w.node.Arrivals() {
		if a.Reached {
			paths = append(paths, a.Method+" "+a.Path)
			bodies = append(bodies, a.Body)
		}
	}
	return paths, bodies
}

var (
	fixtureOnce sync.Once
	fixtureMap  map[string][]byte
)

// fixture is a node-calendar-v1 canonical family from protocol-v1.json.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	fixtureOnce.Do(func() {
		dir, err := contracttest.ProtocolDir()
		if err != nil {
			panic(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "node-calendar-v1", "fixtures", "protocol-v1.json"))
		if err != nil {
			panic(err)
		}
		var doc struct {
			Families map[string]string `json:"families"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			panic(err)
		}
		fixtureMap = map[string][]byte{}
		for k, v := range doc.Families {
			fixtureMap[k] = []byte(v)
		}
	})
	body, ok := fixtureMap[name]
	if !ok {
		t.Fatalf("no fixture %s", name)
	}
	return body
}

// windowPage is the fixture window result with its events renamed and its cursor set.
func windowPage(t *testing.T, cursor string, ids ...string) (wire.CalendarWindowResult, []byte) {
	t.Helper()
	var page wire.CalendarWindowResult
	if err := wire.DecodeFamily(fixture(t, "windowResult"), "window-result", &page); err != nil {
		t.Fatal(err)
	}
	template := page.Events[0]
	page.Events = nil
	for _, id := range ids {
		event := template
		event.ID = id
		page.Events = append(page.Events, event)
	}
	if page.Events == nil {
		page.Events = []wire.CalendarEvent{}
	}
	page.NextCursor = cursor
	body, err := wire.EncodeFamily("window-result", page)
	if err != nil {
		t.Fatal(err)
	}
	return page, body
}

func encodeFamily(t *testing.T, kind string, value any) []byte {
	t.Helper()
	body, err := wire.EncodeFamily(kind, value)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func problemBody(category, code string) []byte {
	if code == "" {
		return []byte(`{"category":"` + category + `","kind":"node-calendar.problem.v1"}`)
	}
	return []byte(`{"category":"` + category + `","code":"` + code + `","kind":"node-calendar.problem.v1"}`)
}

// openStore is a writer calendar store in a new directory.
func openStore(t *testing.T, clock *nodetest.Clock) *calendarsqlite.DB {
	t.Helper()
	db, err := calendarsqlite.Open(context.Background(), t.TempDir(), store.Writer, calendarsqlite.Options{Epoch: "epoch-1", Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// change is one calendarChanged an engine announced.
type change struct {
	account    string
	scope      Scope
	operations []string
}

type changes struct {
	mu   sync.Mutex
	list []change
}

func (c *changes) add(account string, scope Scope, operations []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = append(c.list, change{account, scope, operations})
}

func (c *changes) has(scope Scope) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.list {
		if x.scope == scope {
			return true
		}
	}
	return false
}

func (c *changes) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = nil
}

// newEngine is a writer engine of w's lane over a new store.
func (w *world) newEngine(writer bool) (*Engine, *calendarsqlite.DB, *changes) {
	w.t.Helper()
	db := openStore(w.t, w.clock)
	seen := &changes{}
	engine := New(Config{Transport: w.transport(), Clock: w.clock, Writer: writer, Changed: seen.add,
		Store: func(context.Context) (Store, func(), error) { return db, func() {}, nil },
		Log:   func(m string) { w.t.Log(m) }})
	w.t.Cleanup(engine.Close)
	return engine, db, seen
}
