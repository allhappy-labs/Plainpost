package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
)

// rotatingPair writes a CA-issued key pair to files and rewrites it with a
// new serial on rotate.
type rotatingPair struct {
	certFile, keyFile string
	roots             *x509.CertPool
	rotate            func(serial int64)
	caFile            string
}

func newRotatingPair(t *testing.T, serial int64) rotatingPair {
	t.Helper()
	dir := t.TempDir()
	ca, caKey := newCellTestCA(t, "rotation-ca")
	pair := rotatingPair{certFile: filepath.Join(dir, "cert.pem"), keyFile: filepath.Join(dir, "key.pem"), caFile: filepath.Join(dir, "ca.pem"), roots: x509.NewCertPool()}
	pair.roots.AddCert(ca)
	writeCellTestPEM(t, pair.caFile, "CERTIFICATE", ca.Raw)
	pair.rotate = func(serial int64) {
		der, key := issueCellTestCertificate(t, ca, caKey, serial)
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		writeCellTestPEM(t, pair.certFile, "CERTIFICATE", der)
		writeCellTestPEM(t, pair.keyFile, "PRIVATE KEY", keyDER)
		// A later modification time, whatever the file system's resolution.
		later := time.Now().Add(time.Duration(serial) * time.Second)
		for _, path := range []string{pair.certFile, pair.keyFile} {
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
		}
	}
	pair.rotate(serial)
	return pair
}

func checkCertificatesAtOnce(t *testing.T) {
	previous := certificateCheckInterval
	certificateCheckInterval = 0
	t.Cleanup(func() { certificateCheckInterval = previous })
}

// API-6: the cell listener and the cell transport loaded their key pair once,
// so a renewed certificate was served only after a restart. Both now serve
// the rotated files on the next handshake.
func TestCellListenerAndTransportServeARotatedCertificate(t *testing.T) {
	checkCertificatesAtOnce(t)
	pair := newRotatingPair(t, 10)
	cell := config.CellListenerConfig{Address: "127.0.0.1:0", CertFile: pair.certFile, KeyFile: pair.keyFile, ClientCAFile: pair.caFile}
	peers := make(chan int64, 4)
	address := startCellListenerForTest(t, cell, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		peers <- request.TLS.PeerCertificates[0].SerialNumber.Int64()
		writer.WriteHeader(http.StatusNoContent)
	}))
	roundTripper, err := newCellTransport(cell)
	if err != nil {
		t.Fatal(err)
	}
	transport := roundTripper.(*http.Transport)
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport}
	get := func() (server, peer int64) {
		t.Helper()
		transport.CloseIdleConnections()
		response, err := client.Get(address + "/v1/status")
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.TLS.PeerCertificates[0].SerialNumber.Int64(), <-peers
	}
	if server, peer := get(); server != 10 || peer != 10 {
		t.Fatalf("before rotation: server %d client %d", server, peer)
	}
	pair.rotate(11)
	if server, peer := get(); server != 11 || peer != 11 {
		t.Fatalf("after rotation: server %d client %d, want 11 without a restart", server, peer)
	}
}

// API-6: the client listener (ListenAndServeTLS with file names) loaded its
// pair once; it now serves the rotated files.
func TestClientListenerServesARotatedCertificate(t *testing.T) {
	checkCertificatesAtOnce(t)
	pair := newRotatingPair(t, 20)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	_ = probe.Close()
	server := &http.Server{Addr: address, Handler: http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })}
	served := make(chan error, 1)
	go func() {
		served <- serveClient(server, config.Config{ClientPublicURL: "https://node.example.test", ClientTLSCertFile: pair.certFile, ClientTLSKeyFile: pair.keyFile})
	}()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-served; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serveClient = %v", err)
		}
	})
	serial := func() int64 {
		t.Helper()
		for attempt := 0; ; attempt++ {
			conn, err := tls.Dial("tcp", address, &tls.Config{RootCAs: pair.roots, MinVersion: tls.VersionTLS13})
			if err == nil {
				defer conn.Close()
				return conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
			}
			if attempt > 100 {
				t.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if got := serial(); got != 20 {
		t.Fatalf("before rotation: serial %d", got)
	}
	pair.rotate(21)
	if got := serial(); got != 21 {
		t.Fatalf("after rotation: serial %d, want 21 without a restart", got)
	}
}

// A half-written renewal (a key that doesn't match the certificate) keeps
// the current pair in service, and the completed renewal is then served.
func TestCertificateReloaderKeepsTheCurrentPairUntilTheRenewalLoads(t *testing.T) {
	checkCertificatesAtOnce(t)
	pair := newRotatingPair(t, 30)
	reloader, err := newCertificateReloader(pair.certFile, pair.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	serial := func() int64 {
		certificate, err := reloader.GetCertificate(nil)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(certificate.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		return leaf.SerialNumber.Int64()
	}
	oldKey, err := os.ReadFile(pair.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	pair.rotate(31)
	if err := os.WriteFile(pair.keyFile, oldKey, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := serial(); got != 30 {
		t.Fatalf("half-written renewal: serial %d, want the current 30", got)
	}
	pair.rotate(32)
	if got := serial(); got != 32 {
		t.Fatalf("completed renewal: serial %d, want 32", got)
	}
	if _, err := newCertificateReloader(pair.certFile+".missing", pair.keyFile); err == nil {
		t.Fatal("a missing certificate file loaded")
	}
}
