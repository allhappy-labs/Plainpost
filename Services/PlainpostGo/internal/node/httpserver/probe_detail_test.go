package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func probe(t *testing.T, handler http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder
}

func TestHealthReportsLivenessFailureOnClientAndAdmin(t *testing.T) {
	stalled := errors.New("node startup stalled")
	live := func(context.Context) error { return stalled }
	ready := func(context.Context) error { return nil }
	for name, handler := range map[string]http.Handler{
		"client": NewClient(Dependencies{Ready: ready, Live: live}),
		"admin":  NewAdmin(Dependencies{Ready: ready, Live: live}),
	} {
		t.Run(name, func(t *testing.T) {
			if got := probe(t, handler, "/healthz").Code; got != http.StatusServiceUnavailable {
				t.Fatalf("/healthz status = %d, want 503 once liveness fails", got)
			}
		})
	}
	healthy := NewClient(Dependencies{Ready: ready, Live: func(context.Context) error { return nil }})
	if got := probe(t, healthy, "/healthz").Code; got != http.StatusOK {
		t.Fatalf("healthy /healthz status = %d, want 200", got)
	}
	if got := probe(t, NewClient(Dependencies{Ready: ready}), "/healthz").Code; got != http.StatusOK {
		t.Fatalf("/healthz without a liveness check = %d, want process liveness 200", got)
	}
}

func TestAdminReadinessReturnsDetailOnBothOutcomes(t *testing.T) {
	for _, test := range []struct {
		name  string
		ready error
		want  int
	}{
		{name: "ready", want: http.StatusOK},
		{name: "unavailable", ready: errors.New("startup failed"), want: http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var gotReady bool
			admin := NewAdmin(Dependencies{
				Ready: func(context.Context) error { return test.ready },
				ReadyDetail: func(_ context.Context, ready bool) any {
					gotReady = ready
					return map[string]any{"ready": ready, "failed_stage": "initialize"}
				},
			})
			response := probe(t, admin, "/readyz")
			if response.Code != test.want {
				t.Fatalf("/readyz status = %d, want %d", response.Code, test.want)
			}
			if response.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("/readyz content type = %q", response.Header().Get("Content-Type"))
			}
			var body map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body["ready"] != (test.ready == nil) || gotReady != (test.ready == nil) || body["failed_stage"] != "initialize" {
				t.Fatalf("/readyz body = %v, want the detail for ready=%t", body, test.ready == nil)
			}
		})
	}
}

func TestClientReadinessNeverReturnsAdminDetail(t *testing.T) {
	detail := func(context.Context, bool) any { return map[string]any{"failed_stage": "initialize"} }
	client := NewClient(Dependencies{Ready: func(context.Context) error { return errors.New("startup failed") }, ReadyDetail: detail})
	response := probe(t, client, "/readyz")
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("client /readyz = %d %q, want the unchanged problem response", response.Code, response.Header().Get("Content-Type"))
	}
	if json.Valid(response.Body.Bytes()) && string(response.Body.Bytes()) != "" {
		var body map[string]any
		_ = json.Unmarshal(response.Body.Bytes(), &body)
		if _, leaked := body["failed_stage"]; leaked {
			t.Fatalf("client /readyz leaked admin detail: %s", response.Body.String())
		}
	}
}

func TestAdminReadinessDetailIsTimeBound(t *testing.T) {
	admin := NewAdmin(Dependencies{
		Ready:            func(context.Context) error { return nil },
		ReadinessTimeout: 20 * time.Millisecond,
		ReadyDetail: func(ctx context.Context, ready bool) any {
			<-ctx.Done()
			return map[string]any{"ready": ready, "mailboxes_error": "unavailable"}
		},
	})
	started := time.Now()
	response := probe(t, admin, "/readyz")
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("/readyz detail took %s, want it bounded by the readiness timeout", elapsed)
	}
	if response.Code != http.StatusOK {
		t.Fatalf("/readyz status = %d, want readiness to decide the status", response.Code)
	}
}
