package ffi

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// DebugTrustCertificate: the gates (debugHooks, then allowTestAnchors), the certificate's form, and that a fresh
// self-signed server becomes trusted by the provider connections (account setup's IMAP check, account SMTP) and the
// core's provider HTTP only after the request.

func TestDebugTrustCertificateGates(t *testing.T) {
	der := base64.StdEncoding.EncodeToString(selfSignedLoopback(t).Certificate[0])
	request := `{"kind":"DebugTrustCertificate","certificateDER":"` + der + `"}`
	for name, test := range map[string]struct {
		config map[string]any
		code   api.CoreErrorCode
	}{
		"no debugHooks":       {map[string]any{"debugHooks": false, "allowTestAnchors": true}, api.CoreErrorCodeDebugDisabled},
		"no allowTestAnchors": {map[string]any{"debugHooks": true, "allowTestAnchors": false}, api.CoreErrorCodeForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			w := newAccountWorld(t, test.config)
			for via, response := range map[string]api.ResponseEnvelope{"call": w.call(request), "submit": w.submit(request)} {
				if response.Ok || response.Error == nil || response.Error.Code != test.code {
					t.Fatalf("%s: response = %+v, want %s", via, response.Error, test.code)
				}
			}
		})
	}
	w := newAccountWorld(t, nil)
	for name, certificate := range map[string]string{"not base64": "%%%", "not DER": "MAo="} {
		response := w.call(`{"kind":"DebugTrustCertificate","certificateDER":"` + certificate + `"}`)
		if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeInvalidRequest {
			t.Fatalf("%s: response = %+v, want invalid_request", name, response.Error)
		}
	}
	if response := w.call(`{"kind":"DebugTrustCertificate","certificateDER":""}`); response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("empty: response = %+v, want invalid_request", response.Error)
	}
}

func TestDebugTrustCertificateTrustsAProviderServer(t *testing.T) {
	certificate := selfSignedLoopback(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	handshakes := make(chan error, 16)
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			_ = connection.SetDeadline(time.Now().Add(10 * time.Second))
			handshakes <- connection.(*tls.Conn).Handshake()
			_ = connection.Close()
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	verify := fmt.Sprintf(`{"kind":"VerifyIMAP","endpoint":{"host":"127.0.0.1","port":%d,"security":"ssl"},"auth":{"kind":"plain","username":"u","password":"p"},"timeoutSeconds":10}`, port)
	send := fmt.Sprintf(`{"kind":"SendSMTP","endpoint":{"host":"127.0.0.1","port":%d,"security":"implicitTLS"},"auth":{"kind":"plain","username":"u","password":"p"},"envelope":{"from":"a@example.invalid","to":["b@example.invalid"]},"message":{"inlineBase64":"aGk="},"timeoutSeconds":10}`, port)

	httpServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	httpServer.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	httpServer.StartTLS()
	t.Cleanup(httpServer.Close)

	w := newAccountWorld(t, nil)
	get := func() error {
		response, err := lookup(w.handle).provider.http.Get(httpServer.URL)
		if err == nil {
			_ = response.Body.Close()
		}
		return err
	}
	handshake := func(request string) error {
		t.Helper()
		response := w.submit(request)
		if response.Ok {
			t.Fatalf("%s answered ok from a server that only handshakes", request)
		}
		if response.Error == nil || response.Error.Code != api.CoreErrorCodeProviderFailure {
			t.Fatalf("%s: response = %+v, want a provider_failure", request, response.Error)
		}
		select {
		case err := <-handshakes:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("the server saw no connection")
			return nil
		}
	}
	for _, request := range []string{verify, send} {
		if err := handshake(request); err == nil {
			t.Fatalf("the handshake succeeded before the certificate was trusted: %s", request)
		}
	}
	if err := get(); err == nil {
		t.Fatal("provider HTTP trusted the server before the certificate was")
	}

	der := base64.StdEncoding.EncodeToString(certificate.Certificate[0])
	w.ok(w.call(`{"kind":"DebugTrustCertificate","certificateDER":"` + der + `"}`))
	w.ok(w.submit(`{"kind":"DebugTrustCertificate","certificateDER":"` + der + `"}`)) // again: a no-op

	for _, request := range []string{verify, send} {
		if err := handshake(request); err != nil {
			t.Fatalf("the handshake failed after the certificate was trusted: %v (%s)", err, request)
		}
	}
	if err := get(); err != nil {
		t.Fatalf("provider HTTP after the certificate was trusted: %v", err)
	}
}

// selfSignedLoopback is a fresh self-signed certificate for 127.0.0.1, unknown to every other test.
func selfSignedLoopback(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "debug-trust-test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
