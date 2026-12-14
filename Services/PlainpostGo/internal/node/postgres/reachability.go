package postgres

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrDatabaseUnreachable reports that no PostgreSQL server answered: the
// connection could not be made (refused, name not resolved, timed out, closed
// before the server replied) or the server said it cannot accept connections
// yet because it is starting up or shutting down. These clear on their own
// when the database comes back, unlike an answer such as a rejected password
// or a missing database.
var ErrDatabaseUnreachable = errors.New("node database is unreachable")

// ProbeReachable makes one connection to rawURL, bounded by timeout, and closes
// it. It returns nil when the server accepted the connection, an error wrapping
// ErrDatabaseUnreachable when no server answered, ctx's error when ctx ended,
// and otherwise an error saying the server answered but refused. Errors never
// carry the URL or pgx's message, so they are safe to log.
func ProbeReachable(ctx context.Context, rawURL string, timeout time.Duration) error {
	if ctx == nil {
		return errors.New("node database probe context is unavailable")
	}
	config, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return errors.New("node database URL is unavailable")
	}
	if timeout > 0 {
		config.ConnectTimeout = timeout
	}
	connection, err := pgx.ConnectConfig(ctx, config)
	if err == nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = connection.Close(closeCtx)
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if reason, unreachable := databaseUnreachableReason(err); unreachable {
		return fmt.Errorf("%w: %s", ErrDatabaseUnreachable, reason)
	}
	return errors.New("node database answered but refused the connection")
}

// databaseUnreachableReason classifies a connection error. A server answer
// (any PostgreSQL error other than cannot_connect_now, a TLS certificate the
// client rejected, or a TLS alert the server sent) means the database is
// reachable, so it is checked before the network classes that a multi-host
// attempt may also contain.
func databaseUnreachableReason(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "57P03" {
			return "server is starting up or shutting down", true
		}
		return "", false
	}
	var verification *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	if errors.As(err, &verification) || errors.As(err, &unknownAuthority) || errors.As(err, &hostname) || errors.As(err, &invalid) {
		return "", false
	}
	// A TLS alert is the server rejecting the connection (for example
	// "tls: certificate required"). crypto/tls reports one it received as a
	// *net.OpError with Op "remote error", which is also a net.Error, so it
	// must be recognized before the network classes below. tls.AlertError is
	// the exported form (QUIC transports return it); it counts wherever it is
	// wrapped, including inside a network error.
	var alert tls.AlertError
	if containsRemoteTLSAlert(err) || errors.As(err, &alert) {
		return "", false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "host name did not resolve", true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "connection timed out", true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return "connection timed out", true
		}
		return "network connection failed", true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "connection closed before the server answered", true
	}
	return "", false
}

// containsRemoteTLSAlert reports whether any error in err's tree is a TLS
// alert received from the server. errors.As stops at the first *net.OpError,
// which in a multi-host attempt may be another host's dial failure.
func containsRemoteTLSAlert(err error) bool {
	switch value := err.(type) {
	case nil:
		return false
	case *net.OpError:
		if value.Op == "remote error" {
			return true
		}
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() error }:
		return containsRemoteTLSAlert(wrapped.Unwrap())
	case interface{ Unwrap() []error }:
		for _, inner := range wrapped.Unwrap() {
			if containsRemoteTLSAlert(inner) {
				return true
			}
		}
	}
	return false
}
