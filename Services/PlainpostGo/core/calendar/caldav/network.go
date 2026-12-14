package caldav

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func ValidateEndpoint(u *url.URL) error {
	if u == nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" || strings.Contains(u.Hostname(), "%") {
		return errors.New("invalid_caldav_endpoint")
	}
	if p := u.Port(); p != "" {
		n, e := strconv.Atoi(p)
		if e != nil || n < 1 || n > 65535 {
			return errors.New("invalid_caldav_port")
		}
	}
	return nil
}

var deniedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("2001::/32"),
}

// AllowedAddress applies explicit private-network exceptions after unmapping
// IPv4-in-IPv6. Unspecified and multicast addresses are never dialable.
func AllowedAddress(a netip.Addr, allowed []netip.Prefix) bool {
	a = a.Unmap()
	if !a.IsValid() || a.Zone() != "" || a.IsUnspecified() || a.IsMulticast() {
		return false
	}
	for _, p := range allowed {
		if p.Contains(a) {
			return true
		}
	}
	if a.Is6() && !netip.MustParsePrefix("2000::/3").Contains(a) {
		return false
	}
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range deniedPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// ErrAddressDenied is an endpoint that resolves to an address outside the
// outbound policy (a private, local or otherwise non-public network).
var ErrAddressDenied = errors.New("caldav_address_denied")

// AddressPolicy decides whether the checked dialer may connect to one resolved
// address. Every address an endpoint resolves to must pass, or nothing is
// dialed. Unspecified, multicast, zoned and invalid addresses are refused before
// any policy is asked.
type AddressPolicy func(netip.Addr) bool

// PublicAddressPolicy is the Node's outbound policy: public unicast addresses
// only, plus the explicit private-network exceptions in allowed (AllowedAddress).
func PublicAddressPolicy(allowed []netip.Prefix) AddressPolicy {
	allowed = append([]netip.Prefix(nil), allowed...)
	return func(a netip.Addr) bool { return AllowedAddress(a, allowed) }
}

// dialableAddress is the floor under every AddressPolicy.
func dialableAddress(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsValid() && a.Zone() == "" && !a.IsUnspecified() && !a.IsMulticast()
}

type checkedDialer struct {
	policy AddressPolicy
	lookup func(context.Context, string) ([]netip.Addr, error)
	dial   func(context.Context, string, string) (net.Conn, error)
}

// allows asks the dialer's policy; the zero policy is the Node default,
// PublicAddressPolicy with no exceptions.
func (d checkedDialer) allows(a netip.Addr) bool {
	if d.policy == nil {
		return AllowedAddress(a, nil)
	}
	return d.policy(a)
}

func (d checkedDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("invalid_caldav_address")
	}
	lookup := d.lookup
	if lookup == nil {
		lookup = func(ctx context.Context, h string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		}
	}
	addresses, err := lookup(ctx, host)
	if err != nil || len(addresses) == 0 {
		return nil, errors.New("caldav_dns_failed")
	}
	for _, a := range addresses {
		if !dialableAddress(a) || !d.allows(a) {
			return nil, ErrAddressDenied
		}
	}
	dial := d.dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	for _, a := range addresses {
		conn, e := dial(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
		if e == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("caldav_connect_failed")
}
func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) && effectivePort(a) == effectivePort(b)
}
func effectivePort(u *url.URL) string {
	if u.Port() != "" {
		return u.Port()
	}
	return "443"
}

type originTransport struct {
	origin    *url.URL
	transport *http.Transport
	// allow, when set, is the client's origin policy (Client.allows: the endpoint's, the
	// approved and the preapproved origins); nil admits the endpoint's origin only.
	allow func(*url.URL) bool
}

func (t *originTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.allow != nil {
		if !t.allow(req.URL) {
			return nil, denied(req.URL)
		}
	} else if ValidateEndpoint(req.URL) != nil || !sameOrigin(t.origin, req.URL) {
		return nil, errors.New("caldav_origin_denied")
	}
	return t.transport.RoundTrip(req)
}
func (t *originTransport) CloseIdleConnections() { t.transport.CloseIdleConnections() }

// NewHTTPClient disables environment proxies so the checked dial cannot be
// bypassed. TLS still authenticates the original URL hostname.
func NewHTTPClient(endpoint *url.URL, allowed []netip.Prefix) (*http.Client, error) {
	return NewHTTPClientWithTLS(endpoint, allowed, nil)
}

// NewHTTPClientWithTLS is NewHTTPClient with administrator-supplied trust roots
// (for example a private CA in front of an explicitly allowed private server).
// Only trust roots are accepted, so certificate verification cannot be disabled
// and the original URL hostname is always authenticated.
func NewHTTPClientWithTLS(endpoint *url.URL, allowed []netip.Prefix, roots *x509.CertPool) (*http.Client, error) {
	return NewHTTPClientWithPolicy(endpoint, PublicAddressPolicy(allowed), roots)
}

// NewHTTPClientWithPolicy is NewHTTPClientWithTLS with the address policy as a
// parameter: the Node passes PublicAddressPolicy; a device host may pass its
// own (for example one that also admits its local network). A nil policy is
// the Node default, PublicAddressPolicy(nil). Origin checks, redirects, TLS and timeouts are the same for
// every policy.
func NewHTTPClientWithPolicy(endpoint *url.URL, policy AddressPolicy, roots *x509.CertPool) (*http.Client, error) {
	if err := ValidateEndpoint(endpoint); err != nil {
		return nil, err
	}
	origin := *endpoint
	d := checkedDialer{policy: policy}
	tr := &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 20 * time.Second, IdleConnTimeout: 60 * time.Second, MaxIdleConns: 10, MaxIdleConnsPerHost: 4}
	if roots != nil {
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	}
	return &http.Client{Transport: &originTransport{origin: &origin, transport: tr}, Timeout: 30 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || ValidateEndpoint(req.URL) != nil || !sameOrigin(&origin, req.URL) {
			return errors.New("caldav_redirect_denied")
		}
		return nil
	}}, nil
}
