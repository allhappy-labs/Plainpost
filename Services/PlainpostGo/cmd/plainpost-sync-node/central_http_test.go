package main

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCentralHTTPClientUsesExplicitAcceptanceCAOnlyWhenConfigured(t *testing.T) {
	t.Setenv("PLAINPOST_NODE_CENTRAL_CA_FILE", "")
	client, err := newCentralHTTPClient()
	if err != nil || client != nil {
		t.Fatalf("unset acceptance CA = %#v, %v", client, err)
	}
	t.Setenv("PLAINPOST_NODE_CENTRAL_CA_FILE", t.TempDir()+"/missing-ca.pem")
	if client, err := newCentralHTTPClient(); err == nil || client != nil {
		t.Fatalf("missing acceptance CA = %#v, %v", client, err)
	}
}

// API-3: every client that speaks to Central refuses redirects.
func TestCentralHTTPClientsRefuseRedirects(t *testing.T) {
	t.Setenv("PLAINPOST_NODE_CENTRAL_CA_FILE", "")
	if client := centralLinkHTTPClient(); client.CheckRedirect == nil || client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("the Central link fallback client follows redirects")
	}
	certificate := httptest.NewTLSServer(http.NotFoundHandler())
	defer certificate.Close()
	path := filepath.Join(t.TempDir(), "central-ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_CENTRAL_CA_FILE", path)
	client, err := newCentralHTTPClient()
	if err != nil || client == nil {
		t.Fatalf("acceptance CA client = %v, %v", client, err)
	}
	if client.CheckRedirect == nil || client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("the acceptance CA client follows redirects")
	}
}
