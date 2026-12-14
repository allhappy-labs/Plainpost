package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
)

type fakeOperationalSource struct {
	calls int
	err   error
}

func (s *fakeOperationalSource) OperationalCounts(context.Context, time.Time) (nodepostgres.OperationalCounts, error) {
	s.calls++
	return nodepostgres.OperationalCounts{ScheduledJobs: map[[2]string]int{
		{"failed", scheduler.KindScheduledSend}: 3,
		{"scheduled", "experimental_kind"}:      2,
	}, StuckRunning: 1, OutboxPending: 4}, s.err
}

func (s *fakeOperationalSource) MailboxSyncSummary(context.Context) (nodepostgres.MailboxSyncSummary, error) {
	return nodepostgres.MailboxSyncSummary{Total: 5, BaselineIncomplete: 1, Blocked: map[string]int{"auth": 1}, Retrying: map[string]int{"network": 2}}, nil
}

// OPS-6: the database-state gauges, with closed labels and a cached read.
func TestOperationalMetricsRenderTheStateGauges(t *testing.T) {
	clock := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	metrics := &nodeOperationalMetrics{now: func() time.Time { return clock }}
	if lines := metrics.lines(); lines != nil {
		t.Fatalf("metrics before a source = %q, want none", lines)
	}
	source := &fakeOperationalSource{}
	metrics.observe(context.Background(), source)
	text := string(metrics.lines())
	for _, want := range []string{
		`plainpost_node_scheduled_jobs{state="failed",kind="scheduled_send"} 3`,
		`plainpost_node_scheduled_jobs{state="scheduled",kind="other"} 2`,
		`plainpost_node_scheduled_jobs_stuck_running 1`,
		`plainpost_node_notification_outbox_pending 4`,
		`plainpost_node_sync_mailboxes{state="current"} 2`,
		`plainpost_node_sync_mailboxes{state="blocked"} 1`,
		`plainpost_node_sync_mailboxes{state="retrying"} 2`,
		`plainpost_node_operational_state_read_failed 0`,
	} {
		if !strings.Contains(text, want+"\n") {
			t.Fatalf("metrics missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "experimental_kind") || strings.Contains(text, "auth") {
		t.Fatal("a label carries an open value")
	}
	metrics.lines()
	if source.calls != 1 {
		t.Fatalf("source read %d times within the TTL, want once", source.calls)
	}
	clock = clock.Add(operationalStateTTL)
	source.err = errors.New("database down")
	if text := string(metrics.lines()); !strings.Contains(text, "plainpost_node_operational_state_read_failed 1\n") || strings.Contains(text, "plainpost_node_scheduled_jobs{") {
		t.Fatalf("metrics after a failed read:\n%s", text)
	}
}

type fakeCellOperationalSource struct{ calls int }

func (s *fakeCellOperationalSource) CellOperationalCounts(context.Context, time.Time) (nodepostgres.OperationalCounts, nodepostgres.MailboxSyncSummary, error) {
	s.calls++
	return nodepostgres.OperationalCounts{ScheduledJobs: map[[2]string]int{{"running", scheduler.KindFollowUp}: 7}, StuckRunning: 2, OutboxPending: 9},
		nodepostgres.MailboxSyncSummary{Total: 40, BaselineIncomplete: 3, Blocked: map[string]int{"all": 4}, Retrying: map[string]int{"all": 6}}, nil
}

// OPS-6 in multi mode: the cell-wide counts render as the same gauges, with
// the same closed labels, and are read at most once a minute.
func TestOperationalMetricsRenderTheCellGaugesInMultiMode(t *testing.T) {
	clock := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	metrics := &nodeOperationalMetrics{now: func() time.Time { return clock }}
	source := &fakeCellOperationalSource{}
	metrics.observeCell(context.Background(), source)
	text := string(metrics.lines())
	for _, want := range []string{
		`plainpost_node_scheduled_jobs{state="running",kind="follow_up"} 7`,
		`plainpost_node_scheduled_jobs{state="failed",kind="other"} 0`,
		`plainpost_node_scheduled_jobs_stuck_running 2`,
		`plainpost_node_notification_outbox_pending 9`,
		`plainpost_node_sync_mailboxes{state="current"} 30`,
		`plainpost_node_sync_mailboxes{state="retrying"} 6`,
		`plainpost_node_sync_mailboxes{state="blocked"} 4`,
		`plainpost_node_sync_mailboxes{state="baseline_incomplete"} 3`,
		`plainpost_node_operational_state_read_failed 0`,
	} {
		if !strings.Contains(text, want+"\n") {
			t.Fatalf("metrics missing %q:\n%s", want, text)
		}
	}
	clock = clock.Add(operationalStateTTL)
	metrics.lines()
	if source.calls != 1 {
		t.Fatalf("cell counts read %d times within a minute, want once", source.calls)
	}
	clock = clock.Add(cellOperationalStateTTL)
	metrics.lines()
	if source.calls != 2 {
		t.Fatalf("cell counts read %d times after the TTL, want twice", source.calls)
	}
}

// OPS-6: every listener's requests are counted by status class.
func TestCountRequestsByListenerAndCodeClass(t *testing.T) {
	cfg := config.Config{ClientAddress: "0.0.0.0:8080", AdminAddress: "127.0.0.1:8081", MetricsAddress: "127.0.0.1:9090"}
	if listenerName(cfg.AdminAddress, cfg) != "admin" || listenerName("10.0.0.1:7000", cfg) != "other" {
		t.Fatal("listener names")
	}
	index := listenerIndex("admin")
	before2xx, before5xx := httpRequests[index][1].Load(), httpRequests[index][4].Load()
	handler := countRequests("admin", http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/fail" {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = writer.Write([]byte("ok"))
	}))
	for _, path := range []string{"/", "/", "/fail"} {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	if httpRequests[index][1].Load() != before2xx+2 || httpRequests[index][4].Load() != before5xx+1 {
		t.Fatal("requests not counted by status class")
	}
	if text := string(httpRequestMetrics()); !strings.Contains(text, `plainpost_node_http_requests_total{listener="admin",code_class="5xx"}`) {
		t.Fatalf("exposition:\n%s", text)
	}
	server := newServer(cfg.AdminAddress, http.NotFoundHandler(), cfg)
	recorder := httptest.NewRecorder()
	before4xx := httpRequests[index][3].Load()
	server.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	if httpRequests[index][3].Load() != before4xx+1 {
		t.Fatal("newServer does not count its listener's requests")
	}
}

// The metrics listener carries the new families.
func TestNodeMetricsIncludeTheOperationalFamilies(t *testing.T) {
	text := string(nodeMetrics(func() []byte { return nil })())
	for _, want := range []string{"plainpost_node_http_requests_total", "plainpost_node_scheduled_job_runs_total", "plainpost_node_key_arenas", "plainpost_node_attachment_work_limit"} {
		if !strings.Contains(text, want) {
			t.Fatalf("metrics missing %s", want)
		}
	}
}
