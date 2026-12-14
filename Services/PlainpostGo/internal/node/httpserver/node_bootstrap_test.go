package httpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
)

type fakeNodeBootstrap struct {
	presentErr  error
	genesisErr  error
	genesisBody []byte
	geneses     int
	presents    int
}

func (fake *fakeNodeBootstrap) PresentNode(context.Context, enrollment.BootstrapCredential) ([]byte, error) {
	fake.presents++
	if fake.presentErr != nil {
		return nil, fake.presentErr
	}
	return []byte("{\"kind\":\"sync-node.node-presentation.v1\"}\n"), nil
}

func (fake *fakeNodeBootstrap) Genesis(_ context.Context, _ enrollment.BootstrapCredential, body []byte) ([]byte, error) {
	fake.geneses++
	fake.genesisBody = append([]byte(nil), body...)
	if fake.genesisErr != nil {
		return nil, fake.genesisErr
	}
	return []byte(`{"kind":"node.genesis-result.v1"}`), nil
}

func nodeBootstrapAuthorization() string {
	return "Plainpost-Bootstrap-v1 " + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 16)) + "." + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
}

func postNodeBootstrap(handler http.Handler, path string, body []byte, authorization string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "https://node.example"+path, bytes.NewReader(body))
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.RemoteAddr = "100.64.0.9:5555"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestNodeBootstrapPresentsTheNode(t *testing.T) {
	node := &fakeNodeBootstrap{}
	handler := NewClient(Dependencies{NodeBootstrap: node})
	response := postNodeBootstrap(handler, bootstrapPresentationPath, nil, nodeBootstrapAuthorization())
	if response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte("node-presentation")) {
		t.Fatalf("v3 presentation = %d %s", response.Code, response.Body)
	}
	if response := postNodeBootstrap(NewClient(Dependencies{}), bootstrapPresentationPath, nil, nodeBootstrapAuthorization()); response.Code != http.StatusNotFound {
		t.Fatalf("presentation without a Node bootstrap = %d", response.Code)
	}
}

func TestBootstrapGenesisRouteMapsOutcomes(t *testing.T) {
	for name, testCase := range map[string]struct {
		err    error
		status int
	}{
		"activated":       {nil, http.StatusOK},
		"unavailable":     {enrollment.ErrBootstrapUnavailable, http.StatusNotFound},
		"refused":         {enrollment.ErrRejected, http.StatusConflict},
		"second genesis":  {enrollment.ErrConflict, http.StatusConflict},
		"store uncertain": {errors.New("store"), http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			node := &fakeNodeBootstrap{genesisErr: testCase.err}
			handler := NewClient(Dependencies{NodeBootstrap: node})
			response := postNodeBootstrap(handler, bootstrapGenesisPath, []byte(`{"kind":"node.genesis-request.v2"}`), nodeBootstrapAuthorization())
			if response.Code != testCase.status || node.geneses != 1 || string(node.genesisBody) != `{"kind":"node.genesis-request.v2"}` {
				t.Fatalf("genesis = %d (calls %d)", response.Code, node.geneses)
			}
		})
	}
	node := &fakeNodeBootstrap{}
	handler := NewClient(Dependencies{NodeBootstrap: node})
	if response := postNodeBootstrap(handler, bootstrapGenesisPath, []byte(`{}`), ""); response.Code != http.StatusNotFound || node.geneses != 0 {
		t.Fatalf("genesis without a capability = %d", response.Code)
	}
	if response := NewClient(Dependencies{}); postNodeBootstrap(response, bootstrapGenesisPath, []byte(`{}`), nodeBootstrapAuthorization()).Code != http.StatusNotFound {
		t.Fatal("genesis on a Node without a Node bootstrap was not 404")
	}
}

func TestJoinRoutesAreServedBeforeAuthenticationWithoutASourceLockout(t *testing.T) {
	calls := 0
	join := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls++
		writer.WriteHeader(http.StatusUnprocessableEntity)
	})
	handler := NewClient(Dependencies{Join: join, ClientAPI: http.NotFoundHandler(), Authenticate: func(http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusUnauthorized) })
	}, AdmissionReady: func(context.Context) error { return nil }})
	// Every client may share one address behind the port publisher: failures
	// from it never stop the next join (the Node caps failures per offer).
	for attempt := 0; attempt < 3*bootstrapFailuresPerWindow; attempt++ {
		if response := postNodeBootstrap(handler, "/v1/join/requests", []byte(`{}`), ""); response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("join attempt %d = %d", attempt, response.Code)
		}
	}
	if calls != 3*bootstrapFailuresPerWindow {
		t.Fatalf("join calls = %d", calls)
	}
}

// The recovery routes run before authentication and are bounded like the join
// routes, on their own so a burst of either can't stop the other.
func TestRecoveryChainIsRateLimited(t *testing.T) {
	entered, release := make(chan struct{}, bootstrapConcurrentRequests), make(chan struct{})
	join := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		writer.WriteHeader(http.StatusOK)
	})
	handler := NewClient(Dependencies{Join: join, ClientAPI: http.NotFoundHandler(), Authenticate: func(http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusUnauthorized) })
	}, AdmissionReady: func(context.Context) error { return nil }})
	done := make(chan int, bootstrapConcurrentRequests)
	for index := 0; index < bootstrapConcurrentRequests; index++ {
		go func() { done <- postNodeBootstrap(handler, "/v1/recovery/chain", []byte(`{}`), "").Code }()
	}
	for index := 0; index < bootstrapConcurrentRequests; index++ {
		<-entered
	}
	if response := postNodeBootstrap(handler, "/v1/recovery/use", []byte(`{}`), ""); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("over the bound = %d", response.Code)
	}
	close(release)
	for index := 0; index < bootstrapConcurrentRequests; index++ {
		if code := <-done; code != http.StatusOK {
			t.Fatalf("within the bound = %d", code)
		}
	}
}

// A Node still restoring or not admitting answers no recovery route: the chain
// it would serve may not be its current one.
func TestRecoveryRoutesWaitForTheAdmissionGate(t *testing.T) {
	calls := 0
	join := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls++
		writer.WriteHeader(http.StatusOK)
	})
	handler := NewClient(Dependencies{Join: join, ClientAPI: http.NotFoundHandler(), Authenticate: func(http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusUnauthorized) })
	}, AdmissionReady: func(context.Context) error { return errors.New("restoring") }})
	for _, path := range []string{"/v1/recovery/chain", "/v1/recovery/use"} {
		if response := postNodeBootstrap(handler, path, []byte(`{}`), ""); response.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s while restoring = %d", path, response.Code)
		}
	}
	if calls != 0 {
		t.Fatalf("the routes ran %d times", calls)
	}
}
