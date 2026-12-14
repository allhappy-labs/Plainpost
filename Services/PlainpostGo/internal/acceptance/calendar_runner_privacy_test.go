package acceptance

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Runner failure output and the live log never carry per-run or provider
// secrets: failure lines are redacted and bounded, and the live artifact keeps
// only opaque test outcome lines, then passes the privacy scan.
func TestCalendarE2ERunnerFailureOutputAndLiveLogAreRedactedAndBounded(t *testing.T) {
	dir := t.TempDir()
	fixtureSecret, pgSecret, liveSecret, providerID := "fixture-pass-7d21", "pg-pass-91ab", "live-token-3c5e", "evt-provider-id-55aa"
	config := filepath.Join(dir, "calendar-e2e.json")
	if err := os.WriteFile(config, []byte(fmt.Sprintf(`{"servers":[{"id":"s","users":[{"name":"u","password":%q}]}],"cases":{"c":{"google":{"refreshToken":%q}}}}`, fixtureSecret, liveSecret)), 0o600); err != nil {
		t.Fatal(err)
	}
	pg := filepath.Join(dir, "postgres-url")
	if err := os.WriteFile(pg, []byte("postgres://postgres:"+pgSecret+"@127.0.0.1:5432/x?sslmode=disable"), 0o600); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&log, "    calendar_fixture_test.go:%d: auth %s db %s token %s %s\n", i+1, fixtureSecret, pgSecret, liveSecret, strings.Repeat("x", 600))
	}
	logPath := filepath.Join(dir, "go.log")
	if err := os.WriteFile(logPath, []byte(log.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(script string, args ...string) string {
		t.Helper()
		cmd := exec.Command("bash", append([]string{"-c", `source "$1" && shift && ` + script, "_", calendarE2ERunnerPath(t)}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v %s", script, err, out)
		}
		return string(out)
	}
	redacted := run(`redact_stream "$1" "$2" 80 <"$3"`, config, pg, logPath)
	lines := strings.Split(strings.TrimRight(redacted, "\n"), "\n")
	if len(lines) > 81 {
		t.Fatalf("failure output has %d lines", len(lines))
	}
	for _, line := range lines {
		if len(line) > 256 {
			t.Fatalf("failure line not bounded: %d bytes", len(line))
		}
	}
	for _, secret := range []string{fixtureSecret, pgSecret, liveSecret} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("failure output leaked %q", secret)
		}
	}
	live := "=== RUN   TestCalendarLiveGoogleEdit\n    calendar_live_test.go:40: event " + providerID + " token " + liveSecret + "\n--- FAIL: TestCalendarLiveGoogleEdit (1.20s)\n--- PASS: TestCalendarLiveGoogleRSVP (0.50s)\nFAIL\nFAIL\tgithub.com/allhappy-labs/plainpost/services/internal/acceptance\t1.8s\n"
	livePath := filepath.Join(dir, "go-live.log")
	if err := os.WriteFile(livePath, []byte(live), 0o600); err != nil {
		t.Fatal(err)
	}
	opaque := run(`opaque_live_log "$1"`, livePath)
	if strings.Contains(opaque, providerID) || strings.Contains(opaque, liveSecret) || !strings.Contains(opaque, "--- FAIL: TestCalendarLiveGoogleEdit (1.20s)") || !strings.Contains(opaque, "--- PASS: TestCalendarLiveGoogleRSVP") {
		t.Fatalf("live log is not opaque: %q", opaque)
	}
	artifacts := filepath.Join(dir, "artifacts")
	if err := os.MkdirAll(artifacts, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifacts, "leak.log"), []byte("x "+liveSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", `source "$1" && scan_secrets "$2" "$3" "$4"`, "_", calendarE2ERunnerPath(t), config, pg, artifacts)
	if out, err := cmd.CombinedOutput(); err == nil || strings.Contains(string(out), liveSecret) {
		t.Fatalf("privacy scan missed a live credential or printed it: %v %q", err, out)
	}
	// Both modes route through these helpers.
	script, err := os.ReadFile(calendarE2ERunnerPath(t))
	if err != nil {
		t.Fatal(err)
	}
	body := string(script)
	if strings.Contains(body, `cp "$log" "$artifacts/go-live.log"`) || !strings.Contains(body, `opaque_live_log "$log" >"$artifacts/go-live.log"`) || !strings.Contains(body, `scan_secrets "$config"`) || !strings.Contains(body, `| redact_stream "$temp_root/calendar-e2e.json" "$temp_root/postgres-url" 80 >&2`) {
		t.Fatal("runner does not route failure output and the live log through redaction and the privacy scan")
	}
}
