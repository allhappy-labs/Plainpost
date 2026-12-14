package main

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func okResult() cycleResult {
	return cycleResult{Outcome: "ok", SendLate: 7 * time.Second, RemindLate: 95 * time.Second, Send: checkMeasured, Remind: checkMeasured}
}

func TestMetricsExposition(t *testing.T) {
	m := newMetrics("eu-1")
	m.record(okResult(), time.Unix(1_800_000_000, 0))
	text := string(m.exposition())
	for _, line := range []string{
		`plainpost_canary_cycles_total{canary="eu-1",outcome="ok"} 1`,
		`plainpost_canary_cycles_total{canary="eu-1",outcome="send_failed"} 0`,
		`plainpost_canary_send_later_late_seconds_bucket{canary="eu-1",le="5"} 0`,
		`plainpost_canary_send_later_late_seconds_bucket{canary="eu-1",le="10"} 1`,
		`plainpost_canary_send_later_late_seconds_bucket{canary="eu-1",le="300"} 1`,
		`plainpost_canary_send_later_late_seconds_bucket{canary="eu-1",le="+Inf"} 1`,
		`plainpost_canary_send_later_late_seconds_sum{canary="eu-1"} 7`,
		`plainpost_canary_send_later_late_seconds_count{canary="eu-1"} 1`,
		`plainpost_canary_remind_me_late_seconds_bucket{canary="eu-1",le="90"} 0`,
		`plainpost_canary_remind_me_late_seconds_bucket{canary="eu-1",le="120"} 1`,
		`plainpost_canary_remind_me_late_seconds_bucket{canary="eu-1",le="+Inf"} 1`,
		`plainpost_canary_remind_me_late_seconds_sum{canary="eu-1"} 95`,
		`plainpost_canary_remind_me_late_seconds_count{canary="eu-1"} 1`,
		`plainpost_canary_last_late_seconds{canary="eu-1",check="send_later"} 7`,
		`plainpost_canary_last_late_seconds{canary="eu-1",check="remind_me"} 95`,
		`plainpost_canary_last_success_timestamp_seconds{canary="eu-1",check="send_later"} 1.8e+09`,
		"# TYPE plainpost_canary_send_later_late_seconds histogram",
		"# TYPE plainpost_canary_cycles_total counter",
		"# TYPE plainpost_canary_last_late_seconds gauge",
	} {
		if !strings.Contains(text, line+"\n") {
			t.Errorf("exposition lacks %q\n%s", line, text)
		}
	}
}

func TestMetricsGaugesAreAbsentUntilACheckCompletes(t *testing.T) {
	m := newMetrics("eu-1")
	text := string(m.exposition())
	if strings.Contains(text, "last_late_seconds{") || strings.Contains(text, "last_success_timestamp_seconds{") {
		t.Fatalf("gauges before any cycle:\n%s", text)
	}
	m.record(cycleResult{Outcome: "error"}, time.Unix(1, 0))
	m.record(cycleResult{Outcome: "remind_failed", SendLate: 4 * time.Second, Send: checkMeasured}, time.Unix(2, 0))
	text = string(m.exposition())
	if !strings.Contains(text, `last_late_seconds{canary="eu-1",check="send_later"} 4`) || strings.Contains(text, `check="remind_me"`) {
		t.Fatalf("a remind_failed cycle completed only the send check:\n%s", text)
	}
	if !strings.Contains(text, `cycles_total{canary="eu-1",outcome="error"} 1`) || !strings.Contains(text, `cycles_total{canary="eu-1",outcome="remind_failed"} 1`) {
		t.Fatalf("outcome counters:\n%s", text)
	}
}

func TestMetricsLabelsAreOnlyCanaryOutcomeCheckLe(t *testing.T) {
	m := newMetrics("eu-1")
	m.record(okResult(), time.Unix(1_800_000_000, 0))
	labelName := regexp.MustCompile(`([a-z_]+)="`)
	allowed := map[string]bool{"canary": true, "outcome": true, "check": true, "le": true}
	scanner := bufio.NewScanner(strings.NewReader(string(m.exposition())))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") || !strings.Contains(line, "{") {
			continue
		}
		for _, match := range labelName.FindAllStringSubmatch(line[strings.Index(line, "{"):strings.Index(line, "}")], -1) {
			if !allowed[match[1]] {
				t.Errorf("label %q in %q", match[1], line)
			}
		}
	}
}

func TestMetricsHandlerServesOnlyGETMetrics(t *testing.T) {
	m := newMetrics("eu-1")
	handler := m.handler()
	for path, want := range map[string]int{"/metrics": 200, "/other": 404} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != want {
			t.Errorf("GET %s = %d; want %d", path, recorder.Code, want)
		}
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics = %d", recorder.Code)
	}
}

func TestMetricsCountAChecksThatNeverFiredAsInfinite(t *testing.T) {
	m := newMetrics("eu-1")
	m.record(okResult(), time.Unix(1_800_000_000, 0))
	m.record(cycleResult{Outcome: "remind_failed", SendLate: 4 * time.Second, Send: checkMeasured, Remind: checkMissed}, time.Unix(1_800_000_900, 0))
	m.record(cycleResult{Outcome: "send_failed", Send: checkMissed}, time.Unix(1_800_001_800, 0))
	text := string(m.exposition())
	for _, line := range []string{
		`plainpost_canary_send_later_late_seconds_bucket{canary="eu-1",le="300"} 2`,
		`plainpost_canary_send_later_late_seconds_bucket{canary="eu-1",le="+Inf"} 3`,
		`plainpost_canary_send_later_late_seconds_sum{canary="eu-1"} 11`,
		`plainpost_canary_send_later_late_seconds_count{canary="eu-1"} 3`,
		`plainpost_canary_remind_me_late_seconds_bucket{canary="eu-1",le="300"} 1`,
		`plainpost_canary_remind_me_late_seconds_bucket{canary="eu-1",le="+Inf"} 2`,
		`plainpost_canary_remind_me_late_seconds_count{canary="eu-1"} 2`,
		// the last check never fired: lateness reads the longest wait, over every alert threshold
		`plainpost_canary_last_late_seconds{canary="eu-1",check="send_later"} 360`,
		`plainpost_canary_last_late_seconds{canary="eu-1",check="remind_me"} 420`,
		// last success stays at the last check that fired
		`plainpost_canary_last_success_timestamp_seconds{canary="eu-1",check="send_later"} 1.800000900e+09`,
	} {
		want := line
		if strings.Contains(line, "1.800000900e+09") {
			want = strings.Replace(line, "1.800000900e+09", "1.8000009e+09", 1)
		}
		if !strings.Contains(text, want+"\n") {
			t.Errorf("exposition lacks %q\n%s", want, text)
		}
	}
}
