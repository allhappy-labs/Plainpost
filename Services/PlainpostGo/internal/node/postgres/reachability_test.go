package postgres

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestDatabaseUnreachableReasonSeparatesNoAnswerFromARefusal(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	for _, test := range []struct {
		name        string
		err         error
		unreachable bool
	}{
		{"connection refused", fmt.Errorf("dial: %w", refused), true},
		{"name not resolved", &net.DNSError{Err: "no such host", Name: "postgres", IsNotFound: true}, true},
		{"connect timeout", fmt.Errorf("connect: %w", context.DeadlineExceeded), true},
		{"closed before answer", fmt.Errorf("receive message: %w", io.ErrUnexpectedEOF), true},
		{"server starting up", &pgconn.PgError{Code: "57P03"}, true},
		{"wrong password", &pgconn.PgError{Code: "28P01"}, false},
		{"missing database", &pgconn.PgError{Code: "3D000"}, false},
		{"answer beside a network failure", errors.Join(refused, &pgconn.PgError{Code: "28P01"}), false},
		{"certificate rejected", fmt.Errorf("tls: %w", x509.UnknownAuthorityError{}), false},
		// crypto/tls reports an alert the server sent as a *net.OpError, which
		// is also a net.Error, but the server answered.
		{"server TLS alert", fmt.Errorf("receive message: %w", &net.OpError{Op: "remote error", Err: errors.New("tls: certificate required")}), false},
		{"TLS alert error", fmt.Errorf("handshake: %w", tls.AlertError(116)), false},
		{"TLS alert error inside a network error", &net.OpError{Op: "read", Net: "tcp", Err: tls.AlertError(116)}, false},
		{"TLS alert beside a network failure", errors.Join(refused, &net.OpError{Op: "remote error", Err: errors.New("tls: bad certificate")}), false},
		{"read failure is not an alert", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, true},
		{"other", errors.New("server refused TLS connection"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, got := databaseUnreachableReason(test.err); got != test.unreachable {
				t.Fatalf("databaseUnreachableReason(%v) unreachable = %t, want %t", test.err, got, test.unreachable)
			}
		})
	}
}

// A server that accepts the connection and then rejects it with a TLS alert
// (here: it requires a client certificate) answered. The probe must not call
// it unreachable, or startup would wait and then exit for a restart forever
// instead of reporting the refusal.
func TestProbeReachableTreatsAServerTLSAlertAsAnAnswer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverConfig := &tls.Config{Certificates: []tls.Certificate{selfSignedTestCertificate(t)}, ClientAuth: tls.RequireAnyClientCert}
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func(connection net.Conn) {
				defer connection.Close()
				_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
				// PostgreSQL SSLRequest: length 8, code 80877103.
				request := make([]byte, 8)
				if _, err := io.ReadFull(connection, request); err != nil {
					return
				}
				if _, err := connection.Write([]byte{'S'}); err != nil {
					return
				}
				server := tls.Server(connection, serverConfig)
				_ = server.Handshake()
				_, _ = io.Copy(io.Discard, server)
			}(connection)
		}
	}()

	url := "postgres://probe@" + listener.Addr().String() + "/probe?sslmode=require"
	err = ProbeReachable(context.Background(), url, 5*time.Second)
	if err == nil {
		t.Fatal("ProbeReachable() against a server that rejects the TLS client = nil, want a refusal")
	}
	if errors.Is(err, ErrDatabaseUnreachable) {
		t.Fatalf("ProbeReachable() against a server that sent a TLS alert = %v, want a refusal that is not unreachable", err)
	}
	if strings.Contains(err.Error(), listener.Addr().String()) {
		t.Fatalf("ProbeReachable() error %q contains the server address", err)
	}
}

func selfSignedTestCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Minute)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"}, NotBefore: now, NotAfter: now.Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
