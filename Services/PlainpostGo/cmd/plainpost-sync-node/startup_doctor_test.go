package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const doctorTestCentralHost = "central-host.private-beta.ts.net"

func healthyStartupDoctor(t *testing.T) (startupDoctor, time.Time) {
	t.Helper()
	now := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	directory := t.TempDir()
	secret := filepath.Join(directory, "calendar-secret")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	attachments := filepath.Join(directory, "attachments")
	if err := os.Mkdir(attachments, 0o700); err != nil {
		t.Fatal(err)
	}
	return startupDoctor{
		CentralURL:                    "https://" + doctorTestCentralHost + ":18081",
		DataDir:                       directory,
		AttachmentRoot:                attachments,
		CalendarOAuthClientID:         "client.apps.googleusercontent.com",
		CalendarOAuthClientSecretFile: secret,
		Timeout:                       time.Second,
		Now:                           func() time.Time { return now },
		LookupHost:                    func(context.Context, string) ([]string, error) { return []string{"192.0.2.1"}, nil },
		CentralCertificate: func(context.Context, string, string) (*x509.Certificate, error, error) {
			return &x509.Certificate{NotAfter: now.Add(60 * 24 * time.Hour)}, nil, nil
		},
		CentralDate: func(context.Context, string) (time.Time, error) { return now.Add(10 * time.Second), nil },
		FreeBytes:   func(string) (uint64, error) { return 50 << 30, nil },
	}, now
}

func doctorWarnings(report startupDoctorReport) map[string]string {
	warnings := map[string]string{}
	for _, check := range report.Checks {
		if check.Status == doctorWarning {
			warnings[check.Name] = check.Detail
		}
	}
	return warnings
}

func TestStartupDoctorHealthyNodeHasNoWarnings(t *testing.T) {
	doctor, _ := healthyStartupDoctor(t)
	logs := captureNodeLogs(t, slog.LevelInfo)
	report := doctor.Run(context.Background())
	if report.Warnings != 0 || len(doctorWarnings(report)) != 0 {
		t.Fatalf("healthy doctor report = %+v, want no warnings", report)
	}
	output := logs.String()
	if strings.Count(output, `msg="startup doctor finished"`) != 1 || strings.Contains(output, "level=WARN") {
		t.Fatalf("healthy doctor logs = %q, want one summary line", output)
	}
	if strings.Contains(output, doctorTestCentralHost) {
		t.Fatalf("doctor logged the Central host name: %q", output)
	}
	encoded, _ := json.Marshal(report)
	if strings.Contains(string(encoded), doctorTestCentralHost) {
		t.Fatalf("doctor report carries the Central host name: %s", encoded)
	}
}

func TestStartupDoctorWarnsPerProblemWithoutFailing(t *testing.T) {
	doctor, now := healthyStartupDoctor(t)
	doctor.LookupHost = func(_ context.Context, host string) ([]string, error) {
		if host == "imap.gmail.com" {
			return nil, errors.New("server misbehaving")
		}
		return []string{"192.0.2.1"}, nil
	}
	doctor.CentralCertificate = func(context.Context, string, string) (*x509.Certificate, error, error) {
		return &x509.Certificate{NotAfter: now.Add(-time.Hour)}, x509.CertificateInvalidError{Reason: x509.Expired}, nil
	}
	doctor.CentralDate = func(context.Context, string) (time.Time, error) { return now.Add(-5 * time.Minute), nil }
	doctor.FreeBytes = func(path string) (uint64, error) {
		if path == doctor.AttachmentRoot {
			return 300 << 20, nil
		}
		return 50 << 30, nil
	}
	doctor.CalendarOAuthClientID = ""
	logs := captureNodeLogs(t, slog.LevelInfo)

	report := doctor.Run(context.Background())

	warnings := doctorWarnings(report)
	for _, name := range []string{"dns_public", "central_tls", "clock_skew", "disk_attachment_root", "google_calendar_oauth"} {
		if _, ok := warnings[name]; !ok {
			t.Fatalf("doctor warnings = %v, want %s", warnings, name)
		}
	}
	if len(warnings) != 5 || report.Warnings != 5 {
		t.Fatalf("doctor warnings = %v, want exactly five", warnings)
	}
	if !strings.Contains(warnings["central_tls"], "expired") || !strings.Contains(warnings["central_tls"], "not_after=") {
		t.Fatalf("central TLS warning = %q, want the expiry and not_after", warnings["central_tls"])
	}
	if strings.Count(logs.String(), "level=WARN") != 5 || !strings.Contains(logs.String(), "warnings=5") {
		t.Fatalf("doctor logs = %q, want a Warn per problem and the summary", logs.String())
	}
}

func TestStartupDoctorWarnsBeforeCentralCertificateExpires(t *testing.T) {
	doctor, now := healthyStartupDoctor(t)
	doctor.CentralCertificate = func(context.Context, string, string) (*x509.Certificate, error, error) {
		return &x509.Certificate{NotAfter: now.Add(5 * 24 * time.Hour)}, nil, nil
	}
	_ = captureNodeLogs(t, slog.LevelInfo)
	if detail := doctorWarnings(doctor.Run(context.Background()))["central_tls"]; !strings.Contains(detail, "expires_in_days=5") {
		t.Fatalf("central TLS warning = %q, want expires_in_days=5", detail)
	}
}

func TestStartupDoctorSkipsCentralChecksWithoutCentral(t *testing.T) {
	doctor, _ := healthyStartupDoctor(t)
	doctor.CentralURL = ""
	_ = captureNodeLogs(t, slog.LevelInfo)
	report := doctor.Run(context.Background())
	if report.Warnings != 0 {
		t.Fatalf("doctor without Central = %+v, want no warnings", report)
	}
	for _, check := range report.Checks {
		if strings.HasPrefix(check.Name, "central") && check.Status != doctorSkipped {
			t.Fatalf("check %s = %s, want skipped", check.Name, check.Status)
		}
	}
}

func TestAdminReadyDetailIncludesTheDoctorReport(t *testing.T) {
	status := newNodeStartupStatus(nil, time.Minute)
	status.observeDoctor(startupDoctorReport{Warnings: 1, Checks: []startupDoctorCheck{{Name: "clock_skew", Status: doctorWarning, Detail: "skew_seconds=300"}}})
	_, body := adminReadyBody(t, status, nil)
	doctor, _ := body["doctor"].(map[string]any)
	if doctor["warnings"] != float64(1) {
		t.Fatalf("admin /readyz doctor = %v, want the report", body["doctor"])
	}
}

func TestStartupDoctorNetworkProbesReadAnUntrustedCentral(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	leaf, verifyErr, err := dialCentralCertificate(ctx, parsed.Host, "example.com")
	if err != nil || leaf == nil || leaf.NotAfter.IsZero() {
		t.Fatalf("dialCentralCertificate = %v, %v; want the leaf", leaf, err)
	}
	if verifyErr == nil {
		t.Fatal("a self-signed Central certificate verified against the system roots")
	}
	date, err := fetchCentralDate(ctx, server.URL)
	if err != nil || time.Since(date) > time.Minute || time.Until(date) > time.Minute {
		t.Fatalf("fetchCentralDate = %v, %v; want the server's current Date", date, err)
	}
	if free, err := filesystemFreeBytes(t.TempDir()); err != nil || free == 0 {
		t.Fatalf("filesystemFreeBytes = %d, %v", free, err)
	}
}
