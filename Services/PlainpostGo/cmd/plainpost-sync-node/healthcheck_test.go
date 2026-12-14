package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNodeHealthcheckUsesVerifiedPublicSNIAndTLS13(t *testing.T) {
	client, err := nodeProductionHealthcheckClient(nodeHealthcheckConfig{publicURL: "https://node.private-beta.ts.net:18443", certificateFile: filepath.Join(t.TempDir(), "missing.crt")})
	if err == nil || client != nil {
		t.Fatalf("nodeProductionHealthcheckClient() accepted an unavailable mounted certificate: client=%#v err=%v", client, err)
	}
}

func TestNodeHealthcheckUsesVerifiedPublicSNIAndTLS13WithMountedTrust(t *testing.T) {
	certificateFile := writeNodeHealthcheckCertificate(t, "node.private-beta.ts.net")
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8080")
	t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", "https://node.private-beta.ts.net:18443")
	t.Setenv("PLAINPOST_NODE_CLIENT_TLS_CERT_FILE", certificateFile)
	cfg, err := nodeHealthcheckConfigFromEnvironment()
	if err != nil {
		t.Fatalf("nodeHealthcheckConfigFromEnvironment() error = %v", err)
	}
	client, err := nodeProductionHealthcheckClient(cfg)
	if err != nil {
		t.Fatalf("nodeProductionHealthcheckClient() error = %v", err)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		t.Fatalf("Node healthcheck transport = %#v", client.Transport)
	}
	if transport.TLSClientConfig.ServerName != "node.private-beta.ts.net" || transport.TLSClientConfig.InsecureSkipVerify || transport.TLSClientConfig.RootCAs == nil || transport.TLSClientConfig.MinVersion != tls.VersionTLS13 {
		t.Fatalf("Node healthcheck TLS configuration = %#v", transport.TLSClientConfig)
	}
}

// This leaves all data, database, key, and authority inputs absent. A command
// path that called config.Load or runtime initialization would therefore fail
// before reaching the injected probe client (and would mutate a data-dir probe
// or read secret material); the narrow health command must not do either.
func TestNodeHealthcheckDoesNotLoadRuntimeOrSecrets(t *testing.T) {
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8080")
	t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", "https://node.private-beta.ts.net:18443")
	t.Setenv("PLAINPOST_NODE_DATA_DIR", "")
	t.Setenv("PLAINPOST_NODE_DATABASE_URL_FILE", "")
	t.Setenv("PLAINPOST_NODE_MASTER_KEY_FILE", "")
	called := false
	client := &http.Client{Transport: nodeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		called = request.URL.String() == "https://127.0.0.1:8080/healthz"
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
	})}
	if err := runNodeHealthcheck(context.Background(), client); err != nil {
		t.Fatalf("runNodeHealthcheck() error = %v", err)
	}
	if !called {
		t.Fatal("healthcheck did not issue the local TLS liveness probe")
	}
}

type nodeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f nodeRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func writeNodeHealthcheckCertificate(t *testing.T, hostname string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	certificate := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: hostname},
		DNSNames:     []string{hostname},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "node-tls.crt")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
