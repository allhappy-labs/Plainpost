package caldav

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
)

// The address policy is a parameter: a host may admit what the Node's default
// refuses, the zero policy is the Node default, and no policy can admit an
// unspecified or multicast address.
func TestAddressPolicyIsAParameterOverAFixedFloor(t *testing.T) {
	loopback := netip.MustParseAddr("127.0.0.1")
	everything := AddressPolicy(func(netip.Addr) bool { return true })
	dialed := 0
	dialer := func(policy AddressPolicy, answer netip.Addr) checkedDialer {
		return checkedDialer{policy: policy, lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{answer}, nil
		}, dial: func(context.Context, string, string) (net.Conn, error) {
			dialed++
			return nil, errors.New("test dial")
		}}
	}
	for name, d := range map[string]checkedDialer{
		"zero policy is the Node default": dialer(nil, loopback),
		"public policy":                   dialer(PublicAddressPolicy(nil), loopback),
		"unspecified under any policy":    dialer(everything, netip.MustParseAddr("0.0.0.0")),
		"multicast under any policy":      dialer(everything, netip.MustParseAddr("ff02::1")),
		"mapped multicast":                dialer(everything, netip.MustParseAddr("::ffff:224.0.0.1")),
	} {
		if _, err := d.DialContext(context.Background(), "tcp", "example.test:443"); !errors.Is(err, ErrAddressDenied) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if dialed != 0 {
		t.Fatalf("dialed %d refused addresses", dialed)
	}
	if _, err := dialer(everything, loopback).DialContext(context.Background(), "tcp", "example.test:443"); errors.Is(err, ErrAddressDenied) || dialed != 1 {
		t.Fatalf("a host policy admitting loopback was not used: %v, %d dials", err, dialed)
	}
}

func TestHTTPClientWithPolicyReachesWhatThePublicPolicyRefuses(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer s.Close()
	endpoint, _ := url.Parse(s.URL)
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	public, err := NewHTTPClientWithPolicy(endpoint, nil, roots)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := public.Get(s.URL); !errors.Is(err, ErrAddressDenied) {
		t.Fatalf("the default policy reached loopback: %v", err)
	}
	local := AddressPolicy(func(a netip.Addr) bool { return a.Unmap().IsLoopback() })
	client, err := NewHTTPClientWithPolicy(endpoint, local, roots)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatal(resp.Status)
	}
}
