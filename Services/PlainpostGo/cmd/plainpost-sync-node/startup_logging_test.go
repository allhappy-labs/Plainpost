package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// resetStartupStageLogLimiter lets a test observe its own first startup
// failure line regardless of earlier tests.
func resetStartupStageLogLimiter(t *testing.T) {
	t.Helper()
	startupStageLogs.reset()
	t.Cleanup(startupStageLogs.reset)
}

// captureNodeLogs routes the process logger to a buffer at the given level.
func captureNodeLogs(t *testing.T, level slog.Level) *lockedLogBuffer {
	t.Helper()
	logs := &lockedLogBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func TestStartupStageFailureIsLoggedWithoutDiagnosticsSetting(t *testing.T) {
	resetStartupStageLogLimiter(t)
	t.Setenv(startupDiagnosticsEnvironment, "")
	logs := captureNodeLogs(t, slog.LevelInfo)
	failure := fmt.Errorf("open node database: dial tcp 192.0.2.7:5432: %w", nodepostgres.ErrDatabaseUnreachable)

	logStartupDiagnostic("initialize", failure)

	output := logs.String()
	for _, want := range []string{"level=ERROR", `msg="startup stage failed"`, "stage=initialize", "error_class=database_unreachable"} {
		if !strings.Contains(output, want) {
			t.Fatalf("startup failure log = %q, want %q", output, want)
		}
	}
	if strings.Contains(output, "[DEBUG-") {
		t.Fatalf("startup failure log kept the acceptance debug marker: %q", output)
	}
	// Error text can carry hosts and addresses; it stays behind the
	// acceptance diagnostics setting.
	if strings.Contains(output, "192.0.2.7") {
		t.Fatalf("startup failure log leaked error text without diagnostics: %q", output)
	}
}

func TestStartupStageFailureIncludesErrorTextOnlyWithDiagnostics(t *testing.T) {
	resetStartupStageLogLimiter(t)
	t.Setenv(startupDiagnosticsEnvironment, "enabled")
	logs := captureNodeLogs(t, slog.LevelInfo)

	logStartupDiagnostic("activation-store", errors.New("installation store is unavailable"))

	if output := logs.String(); !strings.Contains(output, "installation store is unavailable") || !strings.Contains(output, "error_class=unavailable") {
		t.Fatalf("diagnostic startup failure log = %q, want error text and class", output)
	}
}

func TestStartupStageFailureLogIsRateLimitedPerStageAndClass(t *testing.T) {
	resetStartupStageLogLimiter(t)
	logs := captureNodeLogs(t, slog.LevelInfo)
	for range 5 {
		logStartupDiagnostic("client-auth-ready", accounttrust.ErrUnavailable)
	}
	if got := strings.Count(logs.String(), "stage=client-auth-ready"); got != 1 {
		t.Fatalf("repeated identical startup failure logged %d times, want 1", got)
	}
	logStartupDiagnostic("client-auth-ready", context.DeadlineExceeded)
	if got := strings.Count(logs.String(), "stage=client-auth-ready"); got != 2 {
		t.Fatalf("a new failure class logged %d lines in total, want 2", got)
	}
}

func TestStartupTracesAreInfoAndDiagnosticsGated(t *testing.T) {
	logs := captureNodeLogs(t, slog.LevelDebug)
	t.Setenv(startupDiagnosticsEnvironment, "")
	logClientAuthStage("secret-store-begin")
	logStartupReadinessLifecycle("startup-readiness-set", alwaysReady{})
	logInstallationStateDiagnostic("load", enrollment.InstallationState{})
	if logs.Len() != 0 {
		t.Fatalf("startup traces logged without diagnostics: %q", logs.String())
	}
	t.Setenv(startupDiagnosticsEnvironment, "enabled")
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "node-one.private-beta.ts.net")
	logClientAuthStage("secret-store-begin")
	logStartupReadinessLifecycle("startup-readiness-set", alwaysReady{})
	logInstallationStateDiagnostic("load", enrollment.InstallationState{})
	output := logs.String()
	if strings.Contains(output, "level=ERROR") || strings.Count(output, "level=INFO") != 3 {
		t.Fatalf("startup traces = %q, want three Info lines", output)
	}
	if strings.Contains(output, "node-one") {
		t.Fatalf("startup traces logged the node host name: %q", output)
	}
}

func TestClassifyStartupError(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"canceled", fmt.Errorf("wrapped: %w", context.Canceled), "canceled"},
		{"timeout", context.DeadlineExceeded, "timeout"},
		{"database", fmt.Errorf("%w: %w", errNodeDatabaseUnreachable, errors.New("x")), "database_unreachable"},
		{"database probe", nodepostgres.ErrDatabaseUnreachable, "database_unreachable"},
		{"process lock", nodesync.ErrProcessLockUnavailable, "process_lock"},
		{"runtime lock", nodepostgres.ErrRuntimeLockHeld, "process_lock"},
		{"erased", lifecycle.ErrErased, "erased"},
		{"erasure pending", lifecycle.ErrErasurePending, "erased"},
		{"cleanup authority", lifecycle.ErrUnavailable, "central_unavailable"},
		{"current authority", accounttrust.ErrUnavailable, "central_unavailable"},
		{"bootstrap", enrollment.ErrBootstrapUnavailable, "central_unavailable"},
		{"lifecycle conflict", lifecycle.ErrConflict, "conflict"},
		{"enrollment conflict", enrollment.ErrConflict, "conflict"},
		{"rejected", enrollment.ErrRejected, "rejected"},
		{"restore", lifecycle.ErrRecoveryPending, "restore_recovery"},
		{"maintenance", lifecycle.ErrMaintenanceLocked, "maintenance_locked"},
		{"tls unknown authority", fmt.Errorf("get: %w", x509.UnknownAuthorityError{}), "tls"},
		{"tls expired", x509.CertificateInvalidError{Reason: x509.Expired}, "tls"},
		{"dns", &net.DNSError{Err: "no such host", Name: "central.example"}, "network"},
		{"dial", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, "network"},
		{"stalled", errNodeStartupStalled, "stalled"},
		{"key destroyed", fmt.Errorf("%w: %w", errKeyProviderExpired, tenantkeys.ErrDestroyed), "key_destroyed"},
		{"key not provisioned", tenantkeys.ErrNotProvisioned, "key_not_provisioned"},
		{"unavailable text", errors.New("restore gate is unavailable"), "unavailable"},
		{"other", errors.New("boom"), "other"},
		{"nil", nil, "none"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := classifyStartupError(test.err); got != test.want {
				t.Fatalf("classifyStartupError(%v) = %q, want %q", test.err, got, test.want)
			}
		})
	}
}

func TestStartupStageLogNeverPrintsSecretsInStageNames(t *testing.T) {
	resetStartupStageLogLimiter(t)
	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buffer, &slog.HandlerOptions{ReplaceAttr: redactLogAttribute})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	logStartupDiagnostic("activation-store", errors.New("password=hunter2"))
	if strings.Contains(buffer.String(), "hunter2") {
		t.Fatalf("startup failure log leaked error text: %q", buffer.String())
	}
}
