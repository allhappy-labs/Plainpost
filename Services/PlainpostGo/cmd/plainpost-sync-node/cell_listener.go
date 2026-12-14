package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
)

// cellClientHeader is the original client IP, set by the proxying process.
// Only the cell listener reads it (and only on a hop); every listener
// strips it before the registry sees the request.
const cellClientHeader = "Plainpost-Cell-Client"

// Cell transport bounds. There is no response header timeout: a proxied
// delta request is held open by the holder, like the device's own.
const (
	cellDialTimeout         = 5 * time.Second
	cellTLSHandshakeTimeout = 10 * time.Second
	cellIdleConnTimeout     = 90 * time.Second
	cellMaxIdleConns        = 256
	cellMaxIdleConnsPerHost = 64
)

type cellHopKey struct{}

// withCellHop marks a request that already crossed one process of the
// cell: the registry serves it locally or answers the empty 503, never
// proxying it again.
func withCellHop(ctx context.Context) context.Context {
	return context.WithValue(ctx, cellHopKey{}, true)
}

// cellHopped reports withCellHop.
func cellHopped(ctx context.Context) bool {
	hopped, _ := ctx.Value(cellHopKey{}).(bool)
	return hopped
}

// takeCellHeaders removes every Plainpost-Cell-Hop and
// Plainpost-Cell-Client field from header, in any case (a handler or
// non-canonical key may bypass canonicalisation), and returns whether a hop
// field was present and every client value.
func takeCellHeaders(header http.Header) (hop bool, clients []string) {
	for key, values := range header {
		switch {
		case strings.EqualFold(key, cellHopHeader):
			hop = true
		case strings.EqualFold(key, cellClientHeader):
			clients = append(clients, values...)
		default:
			continue
		}
		delete(header, key)
	}
	return hop, clients
}

// parseCellClient is the client address of a hop: exactly one value that is
// one IP address, without port or zone (a 4in6 address is unmapped).
// Anything else is malformed and yields no address.
func parseCellClient(values []string) (netip.Addr, bool) {
	if len(values) != 1 {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(values[0])
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// cellHandler serves next on the cell listener. Only another process of the
// cell reaches it (its certificate chains to the cell CA), so every request
// is a hop: it is never proxied again. A request carrying Plainpost-Cell-Hop
// has its Plainpost-Cell-Client set as the cell client address, which the
// tenant's limiters key on; a missing, repeated or malformed one falls back
// to RemoteAddr (the proxying process), so the request is still served and
// still limited, only less finely. Both headers are stripped before next.
func cellHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		hop, clients := takeCellHeaders(request.Header)
		ctx := withCellHop(request.Context())
		if hop {
			if addr, ok := parseCellClient(clients); ok {
				ctx = httpserver.WithCellClientAddress(ctx, addr)
			}
		}
		next.ServeHTTP(writer, request.WithContext(ctx))
	})
}

// clientCellHeaders serves next on the client listener: both cell headers
// are stripped from device requests before routing, so a device can neither
// spoof its address nor stop its request being proxied. legacyHop keeps the
// one exception multi mode without a cell listener needs (development only;
// production requires the listener, and run refuses to start without it): there the client listener is the cell path, so a
// request that carried Plainpost-Cell-Hop is still not proxied again; its
// Plainpost-Cell-Client is never trusted.
func clientCellHeaders(next http.Handler, legacyHop bool) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		hop, _ := takeCellHeaders(request.Header)
		if hop && legacyHop {
			request = request.WithContext(withCellHop(request.Context()))
		}
		next.ServeHTTP(writer, request)
	})
}

// loadCellCertificates reads the process's cell certificate, reloaded when
// its files change, and the cell CA.
func loadCellCertificates(cfg config.CellListenerConfig) (*certificateReloader, *x509.CertPool, error) {
	if cfg.CertFile == "" || cfg.KeyFile == "" || cfg.ClientCAFile == "" {
		return nil, nil, errors.New("cell listener is not configured")
	}
	certificate, err := newCertificateReloader(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, nil, errors.New("cell certificate is unavailable")
	}
	authorities, err := os.ReadFile(cfg.ClientCAFile)
	if err != nil {
		return nil, nil, errors.New("cell CA is unavailable")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(authorities) {
		return nil, nil, errors.New("cell CA holds no certificate")
	}
	return certificate, pool, nil
}

// newCellTransport carries proxied requests to the holder's cell listener:
// TLS 1.3 only, presenting CertFile/KeyFile, and trusting only ClientCAFile
// for the holder's certificate (never the system roots; the host name in the
// holder's cell address is verified as usual). Proxy is nil, so environment
// proxies are ignored.
func newCellTransport(cfg config.CellListenerConfig) (http.RoundTripper, error) {
	certificate, pool, err := loadCellCertificates(cfg)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: cellDialTimeout, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy:       nil,
		DialContext: dialer.DialContext,
		TLSClientConfig: &tls.Config{
			MinVersion:           tls.VersionTLS13,
			GetClientCertificate: certificate.GetClientCertificate,
			RootCAs:              pool,
			NextProtos:           []string{"http/1.1"},
		},
		TLSHandshakeTimeout: cellTLSHandshakeTimeout,
		IdleConnTimeout:     cellIdleConnTimeout,
		MaxIdleConns:        cellMaxIdleConns,
		MaxIdleConnsPerHost: cellMaxIdleConnsPerHost,
	}, nil
}

// newCellServer binds the cell listener (cfg.CellListener.Address) and
// returns its server, with the client listener's timeouts, and the TLS
// listener to Serve: TLS 1.3 only, requiring a client certificate that
// chains to the cell CA, so a client without one, or with one from another
// CA, never completes the handshake. The server's Addr is the bound address.
func newCellServer(cfg config.Config, handler http.Handler) (*http.Server, net.Listener, error) {
	cell := cfg.CellListener
	if cell.Address == "" || handler == nil {
		return nil, nil, errors.New("cell listener is not configured")
	}
	certificate, pool, err := loadCellCertificates(cell)
	if err != nil {
		return nil, nil, err
	}
	tlsConfig := &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: certificate.GetCertificate,
		ClientAuth:     tls.RequireAndVerifyClientCert,
		ClientCAs:      pool,
		NextProtos:     []string{"http/1.1"},
	}
	listener, err := net.Listen("tcp", cell.Address)
	if err != nil {
		return nil, nil, errors.New("cell listener cannot bind its address")
	}
	server := newServer(listener.Addr().String(), handler, cfg)
	server.TLSConfig = tlsConfig
	return server, tls.NewListener(listener, tlsConfig), nil
}
