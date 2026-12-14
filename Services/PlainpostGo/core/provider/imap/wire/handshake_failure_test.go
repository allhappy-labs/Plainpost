package wire

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"syscall"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider/netfailure"
)

// A handshake the network broke is unavailable and retried; only a handshake
// the server or its certificate refused is a TLS failure, which the runtime
// never retries soon.
func TestIMAPHandshakeFailureSeparatesNetworkFromTLS(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	reset := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	for _, test := range []struct {
		name string
		ctx  context.Context
		err  error
		want error
		kind netfailure.Kind
	}{
		{name: "reset handshake", ctx: context.Background(), err: reset, want: ErrUnavailable, kind: netfailure.Unreachable},
		{name: "handshake timed out", ctx: context.Background(), err: context.DeadlineExceeded, want: ErrUnavailable, kind: netfailure.Timeout},
		{name: "canceled handshake", ctx: canceled, err: io.EOF, want: ErrUnavailable},
		{name: "untrusted certificate", ctx: context.Background(), err: &tlsVerificationError{x509.UnknownAuthorityError{}}, want: ErrCertificate},
		{name: "name mismatch", ctx: context.Background(), err: &tlsVerificationError{x509.HostnameError{Host: "imap.example.com"}}, want: ErrCertificate},
		{name: "expired certificate", ctx: context.Background(), err: &tlsVerificationError{x509.CertificateInvalidError{Reason: x509.Expired}}, want: ErrCertificate},
		{name: "legacy peer eof", ctx: context.Background(), err: io.EOF, want: ErrTLS},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := handshakeFailure(test.ctx, test.err)
			if !errors.Is(got, test.want) {
				t.Fatalf("handshakeFailure() = %v, want %v", got, test.want)
			}
			if kind := netfailure.KindOf(got); kind != test.kind {
				t.Fatalf("netfailure.KindOf() = %q, want %q", kind, test.kind)
			}
			// A refused certificate is still a TLS failure; only it is a certificate one (#51).
			if test.want == ErrCertificate && !errors.Is(got, ErrTLS) {
				t.Fatalf("%v is not ErrTLS", got)
			}
			if test.want != ErrCertificate && errors.Is(got, ErrCertificate) {
				t.Fatalf("%v is a certificate failure", got)
			}
		})
	}
}

type tlsVerificationError struct{ err error }

func (e *tlsVerificationError) Error() string { return "tls: " + e.err.Error() }
func (e *tlsVerificationError) Unwrap() error { return e.err }
