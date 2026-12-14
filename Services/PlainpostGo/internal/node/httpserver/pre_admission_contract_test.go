package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// The client tells a response that never reached authentication (so never
// consumed a sequence) by its exact "about:blank" problem. These are the
// answers a signed request gets while the Node is not admitting requests; a
// client that read them as application answers advanced its sequence for
// requests the Node never counted.
func TestPreAdmissionAnswersMatchTheSharedDispositionFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-session-v1", "fixtures", "middleware-disposition-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		PreAdmission []struct {
			Name   string `json:"name"`
			Type   string `json:"type"`
			Status int    `json:"status"`
		} `json:"preAdmission"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, problem := range fixture.PreAdmission {
		want[problem.Name] = `{"type":"` + problem.Type + `","status":` + strconv.Itoa(problem.Status) + "}\n"
	}
	authenticated := false
	authenticate := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { authenticated = true })
	}
	api := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	closed := func(context.Context) error { return errors.New("restoring") }

	for _, test := range []struct {
		name    string
		handler http.Handler
		method  string
	}{
		{"admission-unavailable", NewClient(Dependencies{Ready: closed, AdmissionReady: closed, ClientAPI: api, Authenticate: authenticate}), http.MethodPost},
		{"route-not-found", NewClient(Dependencies{}), http.MethodPost},
		{"method-not-allowed", NewClient(Dependencies{}), http.MethodPut},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := "/v1/mail/deltas"
			if test.name == "method-not-allowed" {
				path = "/readyz"
			}
			response := httptest.NewRecorder()
			test.handler.ServeHTTP(response, httptest.NewRequest(test.method, path, nil))
			if body, ok := want[test.name]; !ok || response.Body.String() != body || authenticated {
				t.Fatalf("status=%d body=%q want=%q authenticated=%t", response.Code, response.Body.String(), body, authenticated)
			}
		})
	}
}
