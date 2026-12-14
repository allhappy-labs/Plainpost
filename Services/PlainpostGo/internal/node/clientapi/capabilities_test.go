package clientapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
)

type capabilitiesRouteService struct {
	*clientAPIHTTPServiceSpy
	features []string
	calls    int
}

func (service *capabilitiesRouteService) Capabilities(_ context.Context, _ sessionauth.Principal) (NodeCapabilities, error) {
	service.calls++
	return NodeCapabilities{Features: service.features}, nil
}

func TestCapabilitiesRouteAnswersTheServiceList(t *testing.T) {
	service := &capabilitiesRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t), features: []string{"scheduler.v1", "user_records.v1"}}
	response := httptest.NewRecorder()
	policyHTTPHandler(service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil))
	if response.Code != http.StatusOK || service.calls != 1 {
		t.Fatalf("status = %d calls = %d body = %s", response.Code, service.calls, response.Body.String())
	}
	if got := response.Body.String(); got != `{"features":["scheduler.v1","user_records.v1"],"kind":"node-sync.capabilities.v1","protocol":{"level":1,"minimum":1}}` {
		t.Fatalf("body = %s", got)
	}
}

func TestCapabilitiesRouteIsGetOnlyAndUnavailableWithoutTheCapability(t *testing.T) {
	service := &capabilitiesRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}
	post := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/capabilities", nil)
	request.Header.Set("Content-Type", "application/json")
	policyHTTPHandler(service).ServeHTTP(post, request)
	if post.Code != http.StatusMethodNotAllowed || service.calls != 0 {
		t.Fatalf("POST status = %d calls = %d", post.Code, service.calls)
	}
	plain := httptest.NewRecorder()
	policyHTTPHandler(newClientAPIHTTPServiceSpy(t)).ServeHTTP(plain, httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil))
	if plain.Code != http.StatusServiceUnavailable {
		t.Fatalf("service without capabilities status = %d", plain.Code)
	}
}

func TestServiceCapabilitiesAreSortedCopies(t *testing.T) {
	service := &Service{features: []string{"user_records.v1", "scheduler.v1"}}
	got, err := service.Capabilities(context.Background(), clientAPIHTTPPrincipalForPolicy())
	if err != nil || len(got.Features) != 2 || got.Features[0] != "scheduler.v1" || got.Features[1] != "user_records.v1" {
		t.Fatalf("capabilities = %#v, %v", got, err)
	}
	got.Features[0] = "mutated.v1"
	if service.features[1] != "scheduler.v1" {
		t.Fatal("Capabilities returned the service's own slice")
	}
}

// The capabilities codec carries the handshake's levels, and refuses a minimum above the Node's own level.
func TestCapabilitiesCarryTheProtocolLevels(t *testing.T) {
	raw, err := EncodeNodeCapabilitiesV1(NodeCapabilities{Features: []string{}, Protocol: &NodeProtocol{Level: 3, Minimum: 2}})
	if err != nil || string(raw) != `{"features":[],"kind":"node-sync.capabilities.v1","protocol":{"level":3,"minimum":2}}` {
		t.Fatalf("EncodeNodeCapabilitiesV1() = %s, %v", raw, err)
	}
	back, err := DecodeNodeCapabilitiesV1(raw)
	if err != nil || back.Protocol == nil || *back.Protocol != (NodeProtocol{Level: 3, Minimum: 2}) {
		t.Fatalf("DecodeNodeCapabilitiesV1() = %#v, %v", back, err)
	}
	for _, protocol := range []NodeProtocol{{Level: 1, Minimum: 2}, {Level: 1, Minimum: 0}, {Level: 10000, Minimum: 1}} {
		if _, err := EncodeNodeCapabilitiesV1(NodeCapabilities{Features: []string{}, Protocol: &protocol}); err == nil {
			t.Fatalf("protocol %+v was written", protocol)
		}
	}
}

// handshakeRouteService records what each request's handshake admitted.
type handshakeRouteService struct {
	*capabilitiesRouteService
	admitted []Admitted
}

func (service *handshakeRouteService) Capabilities(ctx context.Context, principal sessionauth.Principal) (NodeCapabilities, error) {
	if admitted, ok := HandshakeFrom(ctx); ok {
		service.admitted = append(service.admitted, admitted)
	}
	return service.capabilitiesRouteService.Capabilities(ctx, principal)
}

// handshakeHandler is the client routes behind the version handshake, as the Node serves them; a handler per
// request, since each has its own sequence window.
func handshakeHandler(service HTTPService, hosted bool, level uint16) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		sessionauth.Middleware(clientAPIHTTPVerifier{principal: clientAPIHTTPPrincipalForPolicy()}, sessionauth.NewSequenceWindow())(
			HandshakeMiddleware(hosted, level)(NewHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady}))).ServeHTTP(response, request)
	})
}

// A client below the lowest level the Node serves it, or one that names no client at all, is told to update on
// every route and reaches none; a header that cannot be read is an invalid request. Every answer names the Node's
// level.
func TestTheHandshakeStandsInFrontOfEveryRoute(t *testing.T) {
	service := &handshakeRouteService{capabilitiesRouteService: &capabilitiesRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t), features: []string{}}}
	handler := handshakeHandler(service, true, 3)
	for _, c := range []struct {
		client string
		send   bool
		status int
		body   string
	}{
		{"", false, http.StatusUpgradeRequired, `{"category":"invalid_request","kind":"node-sync.problem.v1","minimumProtocol":2,"reason":"client_update_required"}`},
		{"ios/1.3.0 protocol=2", true, http.StatusUpgradeRequired, `{"category":"invalid_request","kind":"node-sync.problem.v1","minimumProtocol":3,"reason":"client_update_required"}`},
		{"android/0.9.0 protocol=1", true, http.StatusUpgradeRequired, `{"category":"invalid_request","kind":"node-sync.problem.v1","minimumProtocol":2,"reason":"client_update_required"}`},
		{"ios 1.3.0", true, http.StatusBadRequest, `{"category":"invalid_request","kind":"node-sync.problem.v1"}`},
	} {
		for _, path := range []string{"/v1/capabilities", "/v1/status", "/v1/mail/capabilities"} {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, path, nil)
			if c.send {
				request.Header.Set(handshake.ClientHeader, c.client)
			}
			handler.ServeHTTP(response, request)
			if response.Code != c.status || response.Body.String() != c.body || response.Header().Get(handshake.NodeHeader) != "protocol=3" {
				t.Fatalf("%s as %q: status %d, %s %q, body %s", path, c.client, response.Code, handshake.NodeHeader, response.Header().Get(handshake.NodeHeader), response.Body.String())
			}
		}
	}
	if len(service.admitted) != 0 {
		t.Fatalf("a refused client reached the service: %+v", service.admitted)
	}
	// Android one level below is served, and told the minimum that applies to it.
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)
	request.Header.Set(handshake.ClientHeader, "android/0.9.0 protocol=2")
	request.Header.Set(handshake.FeaturesHeader, handshake.MutationRecorded)
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.String() != `{"features":[],"kind":"node-sync.capabilities.v1","protocol":{"level":3,"minimum":2}}` {
		t.Fatalf("a client at its minimum: status %d body %s", response.Code, response.Body.String())
	}
	if len(service.admitted) != 1 || service.admitted[0].Client.Platform != "android" || service.admitted[0].Client.Level != 2 || !service.admitted[0].Client.Has(handshake.MutationRecorded) {
		t.Fatalf("the service saw %+v", service.admitted)
	}
}
