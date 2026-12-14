package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/centrallink"
)

// newCentralHTTPClient adds an explicitly mounted acceptance CA to the normal
// system trust set. Production deployments keep this unset and use their
// platform roots; the disposable Central proxy is intentionally signed by a
// per-run CA that cannot be installed globally.
func newCentralHTTPClient() (*http.Client, error) {
	path := os.Getenv("PLAINPOST_NODE_CENTRAL_CA_FILE")
	if path == "" {
		return nil, nil
	}
	certificates, err := os.ReadFile(path)
	if err != nil || len(certificates) == 0 || len(certificates) > 64<<10 {
		return nil, errors.New("Central acceptance CA is unavailable")
	}
	defer wipeBytes(certificates)
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(certificates) {
		return nil, errors.New("Central acceptance CA is invalid")
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("Central HTTP transport is unavailable")
	}
	copyTransport := transport.Clone()
	copyTransport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
	return &http.Client{Transport: copyTransport, Timeout: 20 * time.Second, CheckRedirect: centrallink.RefuseRedirects}, nil
}
