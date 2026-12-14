package acceptance

// The core's Node calendar client (P7-n1, core/calendar/nodeclient) against the Node's real calendar handler, in
// process: P6-t's lane and HTTPS transport with nodetest's software-key custody sign every request, and the Node's own
// client stack answers them — httpserver.NewClient, sessionauth's middleware (in-memory sequences), clientapi's HTTP
// handler and calendar service over a CalendarRuntime whose Store is an in-memory fake (fakeCalendarStore), so no
// Postgres is needed. The client's engine keeps its cache in memory too (the device's core-calendar.sqlite is the
// core's; packages outside the core never link it). What the Node answers is what the client decodes, pages and maps.

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	calnode "github.com/allhappy-labs/plainpost/services/core/calendar/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/transport"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	calendarClientConnection calendar.ConnectionID = "10000000-0000-4000-8000-0000000000c1"
	calendarClientCalendar   calendar.CalendarID   = "calendar-c1"
)

// memorySecrets is the Node's secret store in memory (the calendar routes this test reaches never read it).
type memorySecrets struct {
	mu     sync.Mutex
	values map[string][]byte
}

func (m *memorySecrets) Put(_ context.Context, ref secrets.SecretRef, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[fmt.Sprint(ref)] = append([]byte(nil), value...)
	return nil
}

func (m *memorySecrets) Get(_ context.Context, ref secrets.SecretRef) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[fmt.Sprint(ref)]
	if !ok {
		return nil, errors.New("no such secret")
	}
	return value, nil
}

func (m *memorySecrets) Delete(_ context.Context, ref secrets.SecretRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, fmt.Sprint(ref))
	return nil
}

func (*memorySecrets) Rotate(context.Context, secrets.KeyVersion) error { return nil }

// laneCalendarTransport is calnode.Transport over the lane (the ffi's transport, without the core around it).
type laneCalendarTransport struct{ lane *session.Lane }

func (l laneCalendarTransport) Send(ctx context.Context, account string, request nodeclient.Request) (nodeclient.Response, error) {
	s, err := l.lane.OpenSession(ctx, account, account)
	if err != nil {
		return nodeclient.Response{}, err
	}
	return s.Proxy(ctx, request)
}

type calendarClientWorld struct {
	t         *testing.T
	ctx       context.Context
	principal sessionauth.Principal
	nodeStore *fakeCalendarStore
	listener  *nodeClientListener
	clock     *nodetest.Clock
	client    *calnode.Client
	engine    *calnode.Engine
	// afterWindow, when set, runs once after the Node answered a window page.
	afterWindow atomic.Pointer[func()]
	windows     atomic.Int32
}

func newCalendarClientWorld(t *testing.T) *calendarClientWorld {
	t.Helper()
	ctx := context.Background()
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-0000000000a1")
	client, _ := identity.ParseDeviceID("20000000-0000-4000-8000-0000000000a2")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-0000000000a3")
	principal := sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: calendarAcceptanceEpoch}

	nodeStore := newFakeCalendarStore()
	runtime := clientapi.NewCalendarRuntimeWithNetwork(nodeStore, nodeStore, &memorySecrets{values: map[string][]byte{}}, clientapi.CalendarOAuthConfig{},
		clientapi.CalendarNetwork{CalDAV: func(*url.URL) (*http.Client, error) { return nil, errors.New("no provider network in this test") }})
	service, err := clientapi.NewRuntimeService(clientapi.RuntimeServiceDependencies{Calendar: runtime, Repository: new(postgres.Repository),
		SecretStore: &memorySecrets{values: map[string][]byte{}}, Attachments: calendarNoAttachments{}, CurrentAuthority: currentauthorityFixture(),
		StrictReady: calendarAcceptanceReady{}})
	if err != nil {
		t.Fatal(err)
	}

	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.NewKey())
	listener := &nodeClientListener{host: "example.com:8443"}
	verifier, err := sessionauth.NewLocalVerifier(sessionauth.LocalVerifierConfig{AccountID: account, NodeID: node, Audience: listener.host,
		Authority: nodeClientAuthority{principal: principal, publicKey: custody.PublicKey()}})
	if err != nil {
		t.Fatal(err)
	}
	ready := func(context.Context) error { return nil }
	w := &calendarClientWorld{t: t, ctx: ctx, principal: principal, nodeStore: nodeStore, listener: listener}
	api := clientapi.NewHTTPHandler(clientapi.HTTPDependencies{Service: service, ClientAPIReady: ready, MutationReady: ready})
	handler := httpserver.NewClient(httpserver.Dependencies{Ready: ready, AdmissionReady: ready, ClientAPI: api,
		Authenticate: sessionauth.Middleware(verifier, sessionauth.NewSequenceWindow())})
	observed := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		handler.ServeHTTP(writer, request)
		if request.URL.Path == "/v1/calendar/window" {
			w.windows.Add(1)
			if after := w.afterWindow.Swap(nil); after != nil {
				(*after)()
			}
		}
	})
	server := httptest.NewUnstartedServer(listener.ServeHTTP(observed))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	listener.server = server
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	custody.Enroll(account.String(), nodetest.Enrollment{NodeAccountID: account.String(), ClientID: client.String(), NodeID: node.String(),
		TrustEpoch: principal.TrustEpoch.Uint64(), Endpoint: "https://" + listener.host})
	// Signed requests carry the lane clock's time; the Node checks it against the wall clock.
	w.clock = nodetest.NewClock(time.Now().UTC().Truncate(time.Second))
	wireClient := transport.New(transport.Config{Dialer: listener.dialer(), RootCAs: roots})
	t.Cleanup(wireClient.CloseIdleConnections)
	lane := session.NewLane(session.Config{NodeID: node, Custody: custody, Wire: wireClient, Clock: w.clock})
	t.Cleanup(func() { _ = lane.Close() })
	tr := laneCalendarTransport{lane}
	w.client = calnode.NewClient(tr, account.String())

	cache := newMemoryNodeCache()
	w.engine = calnode.New(calnode.Config{Transport: tr, Clock: w.clock, Writer: true, Log: func(m string) { t.Log(m) },
		Store: func(context.Context) (calnode.Store, func(), error) { return cache, func() {}, nil }})
	t.Cleanup(w.engine.Close)
	return w
}

// seed stores a CalDAV connection with one calendar and its events on the Node.
func (w *calendarClientWorld) seed(events int, notes int, title string) {
	w.t.Helper()
	a := w.principal.AccountID
	resources := make([]calendar.Resource, 0, events)
	for i := range events {
		resources = append(resources, calendar.Resource{Account: a, Connection: calendarClientConnection, Calendar: calendarClientCalendar, Kind: "caldav",
			ProviderID: fmt.Sprintf("/calendars/c1/e%03d.ics", i), Revision: fmt.Sprintf("etag-%s-%d", title, i), Data: []byte(eventICS(i, title, notes))})
	}
	w.nodeStore.put(calendar.Connection{ID: calendarClientConnection, Account: a, Generation: 1, Kind: "caldav", Endpoint: "https://calendar.example.test",
		Username: "fixture", AttendeeAddress: "me@example.test", Delivery: "email", Enabled: true},
		calendar.Collection{ID: calendarClientCalendar, Connection: calendarClientConnection, ProviderID: "/calendars/c1/", Name: "Work", Color: "#336699",
			Timezone: "Europe/Berlin", Writable: true, SyncCollection: true}, "cp-"+title, resources)
}

// eventICS is one hour on 14 September 2026 (UTC) with a long DESCRIPTION, folded at 74 octets.
func eventICS(i int, title string, notes int) string {
	description := "DESCRIPTION:" + strings.Repeat("n", notes)
	var folded strings.Builder
	for len(description) > 74 {
		folded.WriteString(description[:74] + "\r\n ")
		description = description[74:]
	}
	folded.WriteString(description)
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost//acceptance//EN\r\nBEGIN:VEVENT\r\n" +
		fmt.Sprintf("UID:e%03d@example.test\r\nDTSTAMP:20260913T080000Z\r\nDTSTART:20260914T%02d0000Z\r\nDTEND:20260914T%02d3000Z\r\n", i, i%20, i%20) +
		"SUMMARY:" + title + "\r\n" + folded.String() + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

var calendarClientWindow = calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}

func TestCalendarNodeClientAgainstTheNodesCalendarHandler(t *testing.T) {
	w := newCalendarClientWorld(t)
	w.seed(3, 10, "Planning")
	account := w.principal.AccountID.String()

	t.Run("capabilities", func(t *testing.T) {
		caps, err := w.client.Capabilities(w.ctx)
		// This runtime has no delivery owners, so the Node hides calendar work (enabled false) but answers version 1.
		if err != nil || caps.Version != 1 || caps.Enabled {
			t.Fatalf("capabilities %+v %v", caps, err)
		}
	})

	t.Run("connections and the window into the cache, answered from it", func(t *testing.T) {
		yes := true
		state, err := w.engine.Refresh(w.ctx, account, &calendarClientWindow, &yes)
		if err != nil {
			t.Fatal(err)
		}
		// The refresh asked the provider, which this Node can't reach: the cached projection still answers.
		if state.Coverage == "" {
			t.Fatalf("refresh %+v", state)
		}
		connections, err := w.engine.Connections(w.ctx, account)
		if err != nil || len(connections) != 1 || connections[0].Calendars[0].ID != string(calendarClientCalendar) {
			t.Fatalf("connections %+v %v", connections, err)
		}
		view, err := w.engine.Window(w.ctx, account, calendarClientWindow, nil, false)
		if err != nil || len(view.Events) != 3 || view.Events[0].Color != "#336699" {
			t.Fatalf("window %+v %v", view, err)
		}
		if got := view.Events[0].Times.Start; !got.Equal(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)) && !got.Equal(time.Date(2026, 9, 14, 1, 0, 0, 0, time.UTC)) &&
			!got.Equal(time.Date(2026, 9, 14, 2, 0, 0, 0, time.UTC)) {
			t.Fatalf("instant %v", got)
		}
		if access, _ := w.engine.Access(w.ctx, account); access != calnode.AccessUnavailable {
			// Capabilities say enabled false, so the calendar isn't usable on this Node.
			t.Fatalf("access %s", access)
		}
	})

	t.Run("an event read alone", func(t *testing.T) {
		view, _ := w.engine.Window(w.ctx, account, calendarClientWindow, nil, false)
		event, err := w.client.Event(w.ctx, view.Events[1].Event.ID)
		if err != nil || event.ID != view.Events[1].Event.ID || event.CalendarID != string(calendarClientCalendar) {
			t.Fatalf("event %+v %v", event, err)
		}
	})

	t.Run("receipts: unknown is the Node's own answer", func(t *testing.T) {
		receipts, unknown, err := w.client.Receipts(w.ctx, []string{"op-never-admitted"})
		if err != nil || len(receipts) != 0 || len(unknown) != 1 {
			t.Fatalf("receipts %v %v %v", receipts, unknown, err)
		}
	})

	t.Run("a command an unassembled Node can't take is uncertain, and followed to unknown", func(t *testing.T) {
		create := calendar.Command{OperationID: "op-create-a", Connection: calendarClientConnection, Generation: 1, Scope: "occurrence",
			Create: &calendar.Create{Calendar: calendarClientCalendar, Title: "Lunch", Start: calendar.CalendarTime{Kind: "date", Value: "2027-01-01", Timezone: "UTC"},
				End: calendar.CalendarTime{Kind: "date", Value: "2027-01-02", Timezone: "UTC"}, Repeat: "none", Guests: []string{}, Conference: "none"}}
		_, err := w.engine.Command(w.ctx, account, create)
		if kind := calnode.KindOf(err); kind != calnode.DeliveryUncertain {
			t.Fatalf("command: %v", err)
		}
		w.clock.Advance(calnode.UnknownGrace + time.Second)
		w.engine.Pass(w.ctx)
		receipts, unknown, _, err := w.engine.Receipts(w.ctx, account, []string{"op-create-a"})
		if err != nil || len(receipts) != 0 || len(unknown) != 1 {
			t.Fatalf("followed %v %v %v", receipts, unknown, err)
		}
	})

	t.Run("an admitted operation's receipt is followed until it settles", func(t *testing.T) {
		create := calendar.Command{OperationID: "op-admitted", Connection: calendarClientConnection, Generation: 1, Scope: "occurrence",
			Create: &calendar.Create{Calendar: calendarClientCalendar, Title: "Review", Start: calendar.CalendarTime{Kind: "date", Value: "2027-02-01", Timezone: "UTC"},
				End: calendar.CalendarTime{Kind: "date", Value: "2027-02-02", Timezone: "UTC"}, Repeat: "none", Guests: []string{}, Conference: "none"}}
		body, _ := json.Marshal(create)
		receipt := calendar.Receipt{OperationID: "op-admitted", Owner: "email", Calendar: "pending", Delivery: "not_needed", Event: "event-admitted"}
		w.nodeStore.mu.Lock()
		w.nodeStore.operations["op-admitted"] = calendar.OperationRecord{Account: w.principal.AccountID, Command: create, Generation: 1, Receipt: receipt,
			RequestBody: body, Digest: sha256.Sum256(body)}
		w.nodeStore.mu.Unlock()
		// An unassembled Node admits nothing new, but answers an exact retry of admitted work with its receipt.
		got, err := w.engine.Command(w.ctx, account, create)
		if err != nil || got.Calendar != "pending" || got.Event != "event-admitted" {
			t.Fatalf("replayed receipt %+v %v", got, err)
		}
		w.nodeStore.mu.Lock()
		settled := w.nodeStore.operations["op-admitted"]
		settled.Receipt.Calendar, settled.Receipt.Revision = "confirmed", "r1"
		w.nodeStore.operations["op-admitted"] = settled
		w.nodeStore.mu.Unlock()
		w.clock.Advance(calnode.FollowDelays[0] * time.Second)
		// (The next pass the engine wants is the subscribed window's refresh, not this receipt.)
		if wait := w.engine.Pass(w.ctx); wait != calnode.RefreshInterval {
			t.Fatalf("next pass in %v", wait)
		}
		receipts, _, _, err := w.engine.Receipts(w.ctx, account, []string{"op-admitted"})
		if err != nil || len(receipts) != 1 || receipts[0].Calendar != "confirmed" || receipts[0].Revision != "r1" {
			t.Fatalf("followed %+v %v", receipts, err)
		}
	})

	t.Run("invitations of an unassembled Node are unavailable", func(t *testing.T) {
		if _, err := w.client.Invitations(w.ctx, []string{"message-1"}); calnode.KindOf(err) != calnode.Unavailable {
			t.Fatalf("invitations: %v", err)
		}
	})

	t.Run("the Node's refusal of a malformed window", func(t *testing.T) {
		long := calendar.Window{Start: calendarClientWindow.Start, End: calendarClientWindow.Start.AddDate(0, 2, 0), Timezone: "UTC"}
		if _, err := w.client.Window(w.ctx, long, false); calnode.KindOf(err) != calnode.InvalidResponse {
			t.Fatalf("a 62-day window: %v", err)
		}
	})
}

// The window's 8 MiB page bound and the snapshot_changed refusal, from the real Node: 160 events with 60 kB notes (iCalendar lines stay under 64 KiB)
// make two pages; the snapshot changes after the first, so the Node answers 409 snapshot_changed to the second, and
// the client reads the window again from its first page.
func TestCalendarNodeClientWindowPagesAndSnapshotChanged(t *testing.T) {
	w := newCalendarClientWorld(t)
	w.seed(160, 60_000, "Before")
	first := true
	change := func() {
		if first {
			first = false
			w.seed(160, 60_000, "After")
		}
	}
	w.afterWindow.Store(&change)
	result, err := w.client.Window(w.ctx, calendarClientWindow, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 160 {
		t.Fatalf("%d events (coverage %q, failures %v)", len(result.Events), result.Coverage, result.Failures)
	}
	for _, event := range result.Events {
		if event.Title != "After" {
			t.Fatalf("a page of the old snapshot: %q", event.Title)
		}
	}
	// First page, the second refused (snapshot_changed), then two pages of the new snapshot.
	if n := w.windows.Load(); n != 4 {
		t.Fatalf("%d window requests", n)
	}
}
