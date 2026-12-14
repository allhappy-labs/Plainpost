package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
)

// The listener starts only when configured, and a configured listener whose
// files cannot be read stops the process's startup.
func TestStartTenantAdminOnlyWhenConfigured(t *testing.T) {
	process := &nodeProcess{}
	if server, err := startTenantAdmin(context.Background(), process); server != nil || err != nil {
		t.Fatalf("unconfigured startTenantAdmin = %v, %v; want off", server, err)
	}
	missing := filepath.Join(t.TempDir(), "missing.pem")
	process.cfg.TenantAdmin = config.TenantAdminConfig{Address: "127.0.0.1:0", CertFile: missing, KeyFile: missing, ClientCAFile: missing}
	if server, err := startTenantAdmin(context.Background(), process); server != nil || err == nil {
		t.Fatalf("startTenantAdmin with missing files = %v, %v; want an error", server, err)
	}
	stopTenantAdmin(context.Background(), nil)
}

// Task 6 review: the admin API answers 503 until prepare's startup checks
// (Ready and CheckTenancy) passed, then serves.
func TestTenantAdminAnswersUnavailableUntilStartupChecksPass(t *testing.T) {
	process := &nodeProcess{}
	reached := 0
	handler := gateTenantAdmin(process, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached++
		w.WriteHeader(http.StatusNoContent)
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/admin/v1/tenants", nil))
	if response.Code != http.StatusServiceUnavailable || response.Body.String() != `{"code":"unavailable","kind":"node-admin.problem.v1"}` || reached != 0 {
		t.Fatalf("before checks = %d %s, reached %d", response.Code, response.Body, reached)
	}
	process.checked.Store(true)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/admin/v1/tenants", nil))
	if response.Code != http.StatusNoContent || reached != 1 {
		t.Fatalf("after checks = %d, reached %d", response.Code, reached)
	}
}

// A tenant admin listener whose Serve failed after start fails /readyz.
func TestAdminListenerFailureFailsReadiness(t *testing.T) {
	process := &nodeProcess{}
	process.adminFailed.Store(true)
	if err := process.Ready(context.Background()); err == nil {
		t.Fatal("Ready() = nil after the tenant admin listener stopped")
	}
}

// Production multi without the cell listener never serves: the client
// listener's legacy hop path is development only.
func TestRunRefusesProductionMultiWithoutCellListener(t *testing.T) {
	process := &nodeProcess{cfg: config.Config{Production: true}}
	if err := process.run(context.Background(), func(*http.Server, config.Config, bool) error { return nil }); err == nil || !strings.Contains(err.Error(), "cell listener") {
		t.Fatalf("run() = %v", err)
	}
}
