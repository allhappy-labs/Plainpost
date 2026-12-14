package clientapi

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
)

// The zero CalendarNetwork keeps the production outbound policy: a loopback
// CalDAV server is never contacted. An explicit network policy is the only way
// to reach it, and it still goes through the checked CalDAV client.
func TestCalendarNetworkZeroValueKeepsPublicOnlyCalDAVPolicy(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	command := CalendarConnectionCommand{OperationID: "network", Kind: "caldav", Configuration: CalendarConfiguration{CalDAV: &CalendarCalDAVConfiguration{Endpoint: server.URL + "/dav/", Username: "user", Password: "secret"}}}

	production := NewCalendarRuntime(nil, nil, nil, CalendarOAuthConfig{})
	if _, err := production.Prepare(context.Background(), command); err == nil || requests.Load() != 0 {
		t.Fatalf("production policy reached a loopback server: err=%v requests=%d", err, requests.Load())
	}

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	explicit := NewCalendarRuntimeWithNetwork(nil, nil, nil, CalendarOAuthConfig{}, CalendarNetwork{CalDAV: func(endpoint *url.URL) (*http.Client, error) {
		return caldav.NewHTTPClientWithTLS(endpoint, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, roots)
	}})
	_, err := explicit.Prepare(context.Background(), command)
	if requests.Load() == 0 || err == nil || strings.Contains(err.Error(), "address_denied") {
		t.Fatalf("explicit loopback policy did not reach the server through the CalDAV client: err=%v requests=%d", err, requests.Load())
	}
}
