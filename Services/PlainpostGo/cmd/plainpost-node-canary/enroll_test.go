package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
)

// statusDevice answers GET /v1/status from a script of statuses (the last
// one repeats) and counts the asks.
type statusDevice struct {
	statuses []int
	body     []byte // every answer's body
	err      error
	asked    int
	paths    []string
}

func (s *statusDevice) Do(_ context.Context, method, path string, _ []byte) (devicesim.Response, error) {
	s.paths = append(s.paths, method+" "+path)
	s.asked++
	if s.err != nil {
		return devicesim.Response{}, s.err
	}
	status := s.statuses[min(s.asked-1, len(s.statuses)-1)]
	return devicesim.Response{Status: status, Body: s.body}, nil
}

// fakeTime is a clock that sleep advances.
type fakeTime struct{ now time.Time }

func (f *fakeTime) clock() time.Time { return f.now }
func (f *fakeTime) sleep(_ context.Context, d time.Duration) error {
	f.now = f.now.Add(d)
	return nil
}

// A Node answers genesis before the new account's runtime admits client
// requests (activation pending: 503 unavailable). enroll reports enrolled
// only once the Node serves the account, so the runbook's next step
// (import-imap) is not refused.
func TestWaitServingWaitsOutActivation(t *testing.T) {
	d := &statusDevice{statuses: []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusOK}}
	clock := &fakeTime{now: time.Unix(1_800_000_000, 0)}
	waited, err := waitServing(context.Background(), d, clock.clock, clock.sleep, enrollServeWait)
	if err != nil {
		t.Fatalf("waitServing: %v", err)
	}
	if d.asked != 3 || d.paths[0] != "GET /v1/status" {
		t.Fatalf("asked %d times (%v), want 3 GET /v1/status", d.asked, d.paths)
	}
	if waited != 2*enrollServePoll {
		t.Fatalf("waited %s, want %s", waited, 2*enrollServePoll)
	}
}

func TestWaitServingGivesUpAtItsBound(t *testing.T) {
	d := &statusDevice{statuses: []int{http.StatusServiceUnavailable}}
	clock := &fakeTime{now: time.Unix(1_800_000_000, 0)}
	_, err := waitServing(context.Background(), d, clock.clock, clock.sleep, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("waitServing on a Node that never serves: %v, want an error naming 503", err)
	}
	if clock.now.Sub(time.Unix(1_800_000_000, 0)) > 5*time.Second+enrollServePoll {
		t.Fatalf("waited %s past a 5 s bound", clock.now.Sub(time.Unix(1_800_000_000, 0)))
	}
}

// The give-up message carries the Node's last problem, so the operator sees
// why it was unavailable.
func TestWaitServingTimeoutNamesTheProblem(t *testing.T) {
	d := &statusDevice{statuses: []int{http.StatusServiceUnavailable}, body: []byte(`{"category":"unavailable","kind":"node-sync.problem.v1"}`)}
	clock := &fakeTime{now: time.Unix(1_800_000_000, 0)}
	_, err := waitServing(context.Background(), d, clock.clock, clock.sleep, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), `"category":"unavailable"`) {
		t.Fatalf("waitServing on a Node stuck at 503: %v, want the problem's category in the error", err)
	}
}

func TestWaitServingFailsAtOnceOnARefusal(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		d := &statusDevice{statuses: []int{status}}
		clock := &fakeTime{now: time.Unix(1_800_000_000, 0)}
		if _, err := waitServing(context.Background(), d, clock.clock, clock.sleep, enrollServeWait); err == nil || d.asked != 1 {
			t.Fatalf("status %d: %v after %d asks, want an error at once", status, err, d.asked)
		}
	}
}

func TestWaitServingRetriesTransportFailures(t *testing.T) {
	d := &statusDevice{err: errors.New("connection reset")}
	clock := &fakeTime{now: time.Unix(1_800_000_000, 0)}
	if _, err := waitServing(context.Background(), d, clock.clock, clock.sleep, 3*time.Second); err == nil || d.asked < 2 {
		t.Fatalf("transport failure: %v after %d asks, want retries then an error", err, d.asked)
	}
}
