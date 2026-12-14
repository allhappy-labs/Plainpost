package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"

	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
)

func adminReadyBody(t *testing.T, status *nodeStartupStatus, ready error) (int, map[string]any) {
	t.Helper()
	admin := httpserver.NewAdmin(httpserver.Dependencies{Ready: func(context.Context) error { return ready }, ReadyDetail: status.ReadyDetail})
	recorder := httptest.NewRecorder()
	admin.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("admin /readyz body %q: %v", recorder.Body.String(), err)
	}
	return recorder.Code, body
}

func TestAdminReadyDetailReportsStartupRuntimeAndMailboxes(t *testing.T) {
	clock := newStartupTestClock()
	status := newNodeStartupStatus(clock.Now, time.Minute)
	failure := errors.New("node migration history is unavailable")
	logStartupDiagnostic("initialize", failure)
	status.fail("startup", failure)
	runtime := &healthRuntime{}
	runtime.setHealth(nodesync.RuntimeHealth{Started: true, Running: true, RecoveryBlocked: true})
	status.observeRuntime(runtime)
	status.observeMailboxes(func(context.Context) (nodepostgres.MailboxSyncSummary, error) {
		return nodepostgres.MailboxSyncSummary{Total: 5, BaselineIncomplete: 1, Blocked: map[string]int{"authentication": 1}, Retrying: map[string]int{"resource_limit": 2}, Downloads: []nodepostgres.ProviderDownloadRow{
			{Provider: "gmail", Bytes: 1600 << 20},
			{Provider: "generic", Bytes: 2000 << 20},
			{Provider: "gmail", Bytes: 10 << 20},
		}}, nil
	})

	code, body := adminReadyBody(t, status, errors.New("not ready"))
	if code != http.StatusServiceUnavailable || body["ready"] != false {
		t.Fatalf("admin /readyz = %d %v, want 503 not ready", code, body)
	}
	if body["failed_stage"] != "initialize" || body["error_class"] != "unavailable" || body["since"] != clock.Now().Format(time.RFC3339) {
		t.Fatalf("startup detail = %v", body)
	}
	runtimeBody, _ := body["runtime"].(map[string]any)
	if runtimeBody["started"] != true || runtimeBody["running"] != true || runtimeBody["recovery_blocked"] != true || runtimeBody["unconfigured"] != false {
		t.Fatalf("runtime detail = %v", body["runtime"])
	}
	mailboxes, _ := body["mailboxes"].(map[string]any)
	blocked, _ := mailboxes["blocked"].(map[string]any)
	retrying, _ := mailboxes["retrying"].(map[string]any)
	if mailboxes["total"] != float64(5) || mailboxes["baseline_incomplete"] != float64(1) || blocked["authentication"] != float64(1) || retrying["resource_limit"] != float64(2) {
		t.Fatalf("mailbox detail = %v", body["mailboxes"])
	}
	// One Gmail account is past its 1,500 MB default budget; a generic one
	// has none, however much it downloaded.
	download, _ := mailboxes["imap_download_24h"].(map[string]any)
	if download["max_account_mb"] != float64(2000) || download["total_mb"] != float64(3610) || download["accounts_at_budget"] != float64(1) {
		t.Fatalf("download detail = %v", mailboxes["imap_download_24h"])
	}

	status.clear()
	code, body = adminReadyBody(t, status, nil)
	if code != http.StatusOK || body["ready"] != true || body["failed_stage"] != nil {
		t.Fatalf("recovered admin /readyz = %d %v", code, body)
	}
}

func TestAdminReadyDetailSurvivesAFailingMailboxQuery(t *testing.T) {
	status := newNodeStartupStatus(nil, time.Minute)
	status.observeMailboxes(func(context.Context) (nodepostgres.MailboxSyncSummary, error) {
		return nodepostgres.MailboxSyncSummary{}, errors.New("dial tcp 192.0.2.7:5432: connection refused")
	})
	code, body := adminReadyBody(t, status, nil)
	if code != http.StatusOK || body["ready"] != true || body["mailboxes_error"] != "unavailable" || body["mailboxes"] != nil {
		t.Fatalf("admin /readyz with a failing summary = %d %v", code, body)
	}
}

func TestRunNodeAdminReadinessNamesTheFailedStartupStage(t *testing.T) {
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(ctx, cfg, func(context.Context, config.Config) (nodeResources, error) {
			return nodeResources{}, errors.New("node migration history is unavailable")
		}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return alwaysReady{} })
	}()
	deadline := time.Now().Add(2 * time.Second)
	var body map[string]any
	for time.Now().Before(deadline) {
		response, err := http.Get("http://" + cfg.AdminAddress + "/readyz")
		if err == nil {
			body = nil
			_ = json.NewDecoder(response.Body).Decode(&body)
			response.Body.Close()
			if response.StatusCode == http.StatusServiceUnavailable && body["failed_stage"] == "initialize" {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if body["failed_stage"] != "initialize" || body["error_class"] != "unavailable" || body["ready"] != false {
		t.Fatalf("admin /readyz detail = %v, want the failed initialize stage", body)
	}
	assertProbeStatus(t, cfg.ClientAddress, "/readyz", http.StatusServiceUnavailable)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runNode shutdown = %v", err)
	}
}
