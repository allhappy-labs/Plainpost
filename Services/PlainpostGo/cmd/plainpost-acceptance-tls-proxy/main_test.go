package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAcceptanceTLSProxyListenAddressIsConfigurableForPrivateCentralRoutes(t *testing.T) {
	if got, err := listenAddress(""); err != nil || got != ":443" {
		t.Fatalf("default listen address = %q, %v", got, err)
	}
	if got, err := listenAddress(":18081"); err != nil || got != ":18081" {
		t.Fatalf("configured listen address = %q, %v", got, err)
	}
	for _, value := range []string{"127.0.0.1:18081", "node-one:18081", ":443/path", "18081"} {
		if _, err := listenAddress(value); err == nil {
			t.Fatalf("unsafe listen address %q accepted", value)
		}
	}
}

func TestAcceptanceTLSProxyForwardsWithoutChangingOriginForm(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.RequestURI() != "/v1/sync-nodes/claims?fixed=1" || request.Host == "" {
			t.Fatal("proxy changed the request boundary")
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	handler, err := newProxy(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "https://api.plainpost.dev/v1/sync-nodes/claims?fixed=1", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("proxy status = %d", response.Code)
	}
}

func TestAcceptanceTLSProxyRejectsNonHTTPOrNonCanonicalUpstream(t *testing.T) {
	for _, value := range []string{"", "https://central:8080", "http://central:8080/path", "http://user@central:8080"} {
		if _, err := newProxy(value); err == nil {
			t.Fatalf("unsafe upstream %q accepted", value)
		}
	}
}

func TestAcceptanceTLSProxyHealthcheckWaitsForReadyUpstream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/readyz" {
			t.Fatalf("healthcheck path = %q", request.URL.Path)
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	if err := checkUpstream(server.URL); err != nil {
		t.Fatalf("checkUpstream() = %v", err)
	}
	for _, value := range []string{"http://127.0.0.1:1", "https://central:8080"} {
		if err := checkUpstream(value); err == nil {
			t.Fatalf("checkUpstream(%q) unexpectedly passed", value)
		}
	}
}
