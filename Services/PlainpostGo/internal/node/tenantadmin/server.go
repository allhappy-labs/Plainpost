package tenantadmin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
)

// Listener bounds. A create provisions a key and a secret store, and a
// failed one rolls back within defaultRollbackBound, so the write bound
// leaves room for both.
const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	writeTimeout      = 2 * time.Minute
	idleTimeout       = time.Minute
	maxHeaderBytes    = 16 << 10
	shutdownTimeout   = 10 * time.Second
)

// Listen serves handler on cfg.Address over TLS 1.3 only, to clients
// presenting a certificate that chains to cfg.ClientCAFile (Sync Control's
// CA): a client without one, or with one from another CA, never completes
// the handshake. With cfg.ClientCRLFile set, a revoked certificate is refused
// too, at the handshake (a resumed one included) and on every request; see
// clientRevocation for the fail-closed policy. The listener is bound before
// Listen returns (the server's Addr is the bound address) and shuts down when
// ctx ends.
func Listen(ctx context.Context, cfg config.TenantAdminConfig, handler http.Handler) (*http.Server, error) {
	return ListenNotify(ctx, cfg, handler, nil)
}

// serveListener runs server on listener; tests replace it to fail a Serve.
var serveListener = func(server *http.Server, listener net.Listener) error { return server.Serve(listener) }

// ListenNotify is Listen, and calls onFailure (when set) if Serve ends for
// any reason but a shutdown, so the process can stop reporting ready
// instead of running silently without its admin API.
func ListenNotify(ctx context.Context, cfg config.TenantAdminConfig, handler http.Handler, onFailure func()) (*http.Server, error) {
	if cfg.Address == "" || cfg.CertFile == "" || cfg.KeyFile == "" || cfg.ClientCAFile == "" || handler == nil {
		return nil, errors.New("tenant admin listener is not configured")
	}
	certificate, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, errors.New("tenant admin listener certificate is unavailable")
	}
	authorities, err := os.ReadFile(cfg.ClientCAFile)
	if err != nil {
		return nil, errors.New("tenant admin client CA is unavailable")
	}
	clients := x509.NewCertPool()
	if !clients.AppendCertsFromPEM(authorities) {
		return nil, errors.New("tenant admin client CA holds no certificate")
	}
	tlsConfig := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{certificate},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clients,
		NextProtos:   []string{"http/1.1"},
	}
	if cfg.ClientCRLFile != "" {
		// VerifyConnection, not VerifyPeerCertificate: the latter does not
		// run on a resumed session, so a revoked client could resume.
		revocation := newClientRevocation(cfg.ClientCRLFile)
		tlsConfig.VerifyConnection = func(state tls.ConnectionState) error {
			return revocation.refuses(state.VerifiedChains)
		}
		handler = revocation.guard(handler)
	} else {
		slog.Warn("tenant admin listener", "code", "tenant_admin_client_crl_off")
	}
	listener, err := net.Listen("tcp", cfg.Address)
	if err != nil {
		return nil, errors.New("tenant admin listener cannot bind its address")
	}
	server := &http.Server{
		Addr: listener.Addr().String(), Handler: handler, TLSConfig: tlsConfig,
		ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: readTimeout, WriteTimeout: writeTimeout,
		IdleTimeout: idleTimeout, MaxHeaderBytes: maxHeaderBytes,
	}
	go func() {
		if err := serveListener(server, tls.NewListener(listener, tlsConfig)); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("tenant admin listener", "code", "tenant_admin_listener_failed")
			if onFailure != nil {
				onFailure()
			}
		}
	}()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	return server, nil
}
