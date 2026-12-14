package httpserver

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
)

type edgeSeen struct {
	client netip.Addr
	ok     bool
	header http.Header
}

func serveEdge(trusted []netip.Prefix, remote string, header http.Header) edgeSeen {
	var seen edgeSeen
	handler := WithTrustedEdge(trusted, http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		seen.client, seen.ok = ClientAddress(request)
		seen.header = request.Header.Clone()
	}))
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.RemoteAddr = remote
	for key, values := range header {
		request.Header[key] = values
	}
	handler.ServeHTTP(httptest.NewRecorder(), request)
	return seen
}

func hasEdgeHeader(header http.Header) bool {
	for key := range header {
		if http.CanonicalHeaderKey(key) == EdgeClientHeader {
			return true
		}
	}
	return false
}

var trustedTen = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}

func TestEdgeHeaderFromAnUntrustedPeerIsIgnoredAndStripped(t *testing.T) {
	seen := serveEdge(trustedTen, "203.0.113.9:4000", http.Header{EdgeClientHeader: {"198.51.100.7"}})
	if !seen.ok || seen.client != netip.MustParseAddr("203.0.113.9") || hasEdgeHeader(seen.header) {
		t.Fatalf("client %v, header %v; want the peer and no header", seen.client, seen.header)
	}
}

func TestEdgeHeaderFromATrustedPeerIsTheClient(t *testing.T) {
	for _, want := range []string{"198.51.100.7", "2001:db8::1"} {
		seen := serveEdge(trustedTen, "10.1.2.3:4000", http.Header{EdgeClientHeader: {want}})
		if seen.client != netip.MustParseAddr(want) || hasEdgeHeader(seen.header) {
			t.Fatalf("client %v, header %v; want %s", seen.client, seen.header, want)
		}
	}
}

func TestEdgeHeaderMustBeOneIP(t *testing.T) {
	for _, value := range []string{"1.2.3.4, 5.6.7.8", "1.2.3.4:80", "", "x", "fe80::1%eth0"} {
		seen := serveEdge(trustedTen, "10.1.2.3:4000", http.Header{EdgeClientHeader: {value}})
		if seen.client != netip.MustParseAddr("10.1.2.3") {
			t.Fatalf("%q gave client %v, want the peer", value, seen.client)
		}
	}
	seen := serveEdge(trustedTen, "10.1.2.3:4000", http.Header{EdgeClientHeader: {"1.2.3.4", "5.6.7.8"}})
	if seen.client != netip.MustParseAddr("10.1.2.3") {
		t.Fatalf("repeated header gave %v", seen.client)
	}
	seen = serveEdge(trustedTen, "10.1.2.3:4000", nil)
	if seen.client != netip.MustParseAddr("10.1.2.3") {
		t.Fatalf("missing header gave %v", seen.client)
	}
}

func TestEdgeHeaderMixedCaseIsStripped(t *testing.T) {
	seen := serveEdge(trustedTen, "203.0.113.9:4000", http.Header{"plainpost-edge-client": {"198.51.100.7"}})
	if hasEdgeHeader(seen.header) || len(seen.header["plainpost-edge-client"]) != 0 || seen.client != netip.MustParseAddr("203.0.113.9") {
		t.Fatalf("header %v client %v", seen.header, seen.client)
	}
}

func TestEmptyTrustedListOnlyStrips(t *testing.T) {
	seen := serveEdge(nil, "10.1.2.3:4000", http.Header{EdgeClientHeader: {"198.51.100.7"}})
	if seen.client != netip.MustParseAddr("10.1.2.3") || hasEdgeHeader(seen.header) {
		t.Fatalf("client %v header %v", seen.client, seen.header)
	}
}

// A cell client (set only by the cell listener) wins over an edge client.
func TestCellClientWinsOverTheEdgeClient(t *testing.T) {
	var got netip.Addr
	handler := WithTrustedEdge(trustedTen, http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		got, _ = ClientAddress(request)
	}))
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.RemoteAddr = "10.1.2.3:1"
	request.Header.Set(EdgeClientHeader, "198.51.100.7")
	request = request.WithContext(WithCellClientAddress(request.Context(), netip.MustParseAddr("192.0.2.5")))
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if got != netip.MustParseAddr("192.0.2.5") {
		t.Fatalf("client %v, want the cell client", got)
	}
}

func TestBootstrapLimiterKeysOnTheEdgeClient(t *testing.T) {
	node := &fakeNodeBootstrap{presentErr: enrollment.ErrBootstrapUnavailable}
	handler := WithTrustedEdge(trustedTen, NewClient(Dependencies{NodeBootstrap: node}))
	present := func(remote, edge string) {
		request := httptest.NewRequest(http.MethodPost, "https://node.example"+bootstrapPresentationPath, nil)
		request.RemoteAddr = remote
		request.Header.Set("Authorization", nodeBootstrapAuthorization())
		if edge != "" {
			request.Header.Set(EdgeClientHeader, edge)
		}
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}
	for range bootstrapFailuresPerWindow + 5 {
		present("10.0.0.1:1", "198.51.100.7")
	}
	exhausted := node.presents
	if exhausted != bootstrapFailuresPerWindow {
		t.Fatalf("presentations = %d, want the window %d", exhausted, bootstrapFailuresPerWindow)
	}
	present("10.0.0.1:2", "198.51.100.7")
	if node.presents != exhausted {
		t.Fatal("device A was not limited")
	}
	present("10.0.0.1:3", "198.51.100.8")
	if node.presents != exhausted+1 {
		t.Fatal("device B shares device A's budget behind the same edge")
	}
	// A client direct to the listener spoofing the header is limited by its own IP.
	before := node.presents
	for i := range bootstrapFailuresPerWindow + 5 {
		present("203.0.113.9:1", netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}).String())
	}
	if got := node.presents - before; got != bootstrapFailuresPerWindow {
		t.Fatalf("a spoofing client got %d attempts, want %d", got, bootstrapFailuresPerWindow)
	}
}

func TestEdgeHeaderFromATrustedMappedPeerIsTheClient(t *testing.T) {
	seen := serveEdge(trustedTen, "[::ffff:10.1.2.3]:1", http.Header{EdgeClientHeader: {"198.51.100.7"}})
	if seen.client != netip.MustParseAddr("198.51.100.7") {
		t.Fatalf("client %v, want the edge client", seen.client)
	}
}

// The join routes keep no per-source count (concurrency only), so the other
// per-source limiter, genesis, stands for them: it keys on the edge client.
func TestGenesisLimiterKeysOnTheEdgeClient(t *testing.T) {
	node := &fakeNodeBootstrap{}
	handler := WithTrustedEdge(trustedTen, NewClient(Dependencies{NodeBootstrap: node}))
	post := func(remote, edge string) {
		request := httptest.NewRequest(http.MethodPost, "https://node.example/v1/bootstrap/genesis", nil)
		request.RemoteAddr = remote
		request.Header.Set(EdgeClientHeader, edge)
		handler.ServeHTTP(httptest.NewRecorder(), request) // no Authorization: counts as a failure
	}
	for range bootstrapFailuresPerWindow {
		post("10.0.0.1:1", "198.51.100.7")
	}
	limiter := func(edge string) bool {
		request := httptest.NewRequest(http.MethodPost, "https://node.example/v1/bootstrap/genesis", strings.NewReader("{}"))
		request.RemoteAddr = "10.0.0.1:2"
		request.Header.Set(EdgeClientHeader, edge)
		request.Header.Set("Authorization", nodeBootstrapAuthorization())
		request.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(httptest.NewRecorder(), request)
		return node.geneses > 0
	}
	if limiter("198.51.100.7") {
		t.Fatal("device A was not limited")
	}
	if !limiter("198.51.100.8") {
		t.Fatal("device B shares device A's budget")
	}
}
