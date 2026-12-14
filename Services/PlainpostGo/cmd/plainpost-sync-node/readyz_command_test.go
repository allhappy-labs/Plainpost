package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestReadyzCommandPrintsTheAdminDetailForBothOutcomes(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/readyz" {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"ready":false,"failed_stage":"initialize"}` + "\n"))
		}))
		parsed, err := url.Parse(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("PLAINPOST_NODE_ADMIN_ADDR", parsed.Host)
		var output strings.Builder
		err = runNodeReadyzCommand(context.Background(), &output)
		server.Close()
		if (status == http.StatusOK) != (err == nil) {
			t.Fatalf("status %d: readyz command error = %v", status, err)
		}
		if !strings.Contains(output.String(), `"failed_stage":"initialize"`) {
			t.Fatalf("status %d: readyz output = %q, want the detail body", status, output.String())
		}
	}
}

func TestReadyzCommandUsesOnlyALoopbackAdminAddress(t *testing.T) {
	t.Setenv("PLAINPOST_NODE_ADMIN_ADDR", "0.0.0.0:8081")
	if err := runNodeReadyzCommand(context.Background(), &strings.Builder{}); err == nil {
		t.Fatal("readyz command accepted a non-loopback admin address")
	}
}
