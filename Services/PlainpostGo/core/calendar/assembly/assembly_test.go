package assembly

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func slot(raw []byte, err error) Credentials {
	return func(calendar.Connection) (CredentialSlot, error) {
		return CredentialSlot{Get: func(context.Context) ([]byte, error) { return raw, err }, Put: func(context.Context, []byte) error { return nil }}, nil
	}
}

func TestProviderFactoryReadsOnlyTheConnectionsGeneration(t *testing.T) {
	stored, _ := setup.EncodeStoredCredential(2, "op", []byte(`{"endpoint":"https://dav.example.test/","username":"u","password":"p","approvedRedirectOrigins":null}`))
	conn := calendar.Connection{ID: "10000000-0000-4000-8000-000000000001", Generation: 3, Kind: "caldav", Endpoint: "https://dav.example.test/", Username: "u"}
	if _, err := NewProviderFactory(google.OAuthConfig{}, Network{}, slot(stored, nil))(context.Background(), conn); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatal(err)
	}
	missing := errors.New("missing")
	if _, err := NewProviderFactory(google.OAuthConfig{}, Network{}, slot(nil, missing))(context.Background(), conn); !errors.Is(err, missing) {
		t.Fatal(err)
	}
	refused := errors.New("no slot")
	if _, err := NewProviderFactory(google.OAuthConfig{}, Network{}, func(calendar.Connection) (CredentialSlot, error) { return CredentialSlot{}, refused })(context.Background(), conn); !errors.Is(err, refused) {
		t.Fatal(err)
	}
	conn.Generation = 2
	provider, err := NewProviderFactory(google.OAuthConfig{}, Network{}, slot(stored, nil))(context.Background(), conn)
	if err != nil || provider == nil {
		t.Fatal(provider, err)
	}
}

// The zero network keeps the Node's public-only policy; a network policy is
// the only way to a local server, through the checked client.
func TestNetworkPolicyReachesTheCalDAVClient(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL + "/dav/")
	q := setup.Request{Kind: "caldav", CalDAV: &setup.CalDAVConfiguration{Endpoint: endpoint.String(), Username: "u", Password: "p"}}
	if _, err := setup.Prepare(context.Background(), SetupProviders(google.OAuthConfig{}, Network{}), q); err == nil || requests.Load() != 0 {
		t.Fatalf("the default network reached loopback: %v %d", err, requests.Load())
	}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	local := Network{CalDAV: func(u *url.URL) (*http.Client, error) {
		return caldav.NewHTTPClientWithPolicy(u, func(a netip.Addr) bool { return a.Unmap().IsLoopback() }, roots)
	}}
	if _, err := setup.Prepare(context.Background(), SetupProviders(google.OAuthConfig{}, local), q); err == nil || requests.Load() == 0 {
		t.Fatalf("a local network policy did not reach the server: %v %d", err, requests.Load())
	}
}

type countingReader struct{ refreshes, reads int }

func (r *countingReader) Refresh(context.Context, identity.AccountID, []calendar.CalendarID, calendar.Window) (calendar.WindowSnapshot, error) {
	r.refreshes++
	return calendar.WindowSnapshot{}, nil
}

func (r *countingReader) Read(context.Context, identity.AccountID, []calendar.CalendarID, calendar.Window) (calendar.WindowSnapshot, error) {
	r.reads++
	return calendar.WindowSnapshot{}, nil
}

// Wired services read the host's current coordinator and response service at
// call time, so a replaced owner is the one used.
func TestWiredCommandsReadTheCurrentOwners(t *testing.T) {
	first, second := &countingReader{}, &countingReader{}
	current := first
	var responses *calendar.ResponseService
	worker := &calendar.Worker{}
	durable := &calendar.ResponseService{}
	commands := WireCommands(nil, nil, worker, durable, Live{
		Coordinator: func() WindowReader { return current },
		Responses:   func() *calendar.ResponseService { return responses },
	})
	if worker.InspectCreate == nil || worker.RefreshCreate == nil || durable.PrepareInvite == nil || commands.Creator.Durable != durable {
		t.Fatal("create inspection or invitation mail not wired")
	}
	create := &calendar.Create{Calendar: "cal", Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T09:30:00", Timezone: "Europe/Zurich"}}
	current = second
	if err := worker.RefreshCreate(context.Background(), calendar.OperationRecord{Command: calendar.Command{Create: create}}); err != nil || first.refreshes != 0 || second.refreshes != 1 {
		t.Fatalf("refresh went to the replaced coordinator: %v %d %d", err, first.refreshes, second.refreshes)
	}
	status := calendar.Participation("accepted")
	if _, err := commands.Submit(context.Background(), identity.AccountID{}, 1, calendar.Command{Response: &status}); !errors.Is(err, calendar.ErrSchedulingUnavailable) {
		t.Fatalf("a response without a response service: %v", err)
	}
}

type plainStore struct{ calendar.Store }

func TestInvitationReaderNeedsAnInvitationStore(t *testing.T) {
	if NewInvitationReader(plainStore{}, nil, time.Now) != nil {
		t.Fatal("a store without invitation parts got a reader")
	}
}

func TestRunWorkersEndsWithItsLifetime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := RunWorkers(ctx, identity.AccountID{}, &calendar.Worker{}, nil)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("workers outlived their lifetime")
	}
}

// An existing-grant Google connection (decision 15, the device's) stores no
// token: the Node's factory refuses it before any request rather than opening
// a refreshing client on an empty credential.
func TestProviderFactoryRefusesAnExistingGrantConnection(t *testing.T) {
	stored, err := setup.EncodeStoredCredential(1, "op", setup.ExistingGrantCredential)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	network := Network{Google: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("no request expected")
	})}}
	secret := google.OAuthConfig{ClientID: "client", ClientSecret: func() ([]byte, error) {
		t.Error("an existing-grant connection loaded the Node's client secret")
		return []byte("s"), nil
	}}
	conn := calendar.Connection{ID: "10000000-0000-4000-8000-000000000001", Generation: 1, Kind: "google"}
	if _, err := NewProviderFactory(secret, network, slot(stored, nil))(context.Background(), conn); !errors.Is(err, setup.ErrExistingGrantUnavailable) {
		t.Fatal(err)
	}
	if requests.Load() != 0 {
		t.Fatalf("%d requests", requests.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
