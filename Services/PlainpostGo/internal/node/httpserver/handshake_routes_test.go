package httpserver

import (
	"net/http"
	"testing"
)

// The routes served before authentication answer the version handshake first (Dependencies.Handshake): a client the
// Node does not serve reaches neither a credential check nor a limiter, so its answer is the same whatever it
// presented, and a wrong credential behind it spends none of its source's failure budget.
func TestTheRoutesBeforeAuthenticationAnswerTheHandshakeFirst(t *testing.T) {
	node := &fakeNodeBootstrap{}
	joined := 0
	join := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		joined++
		writer.WriteHeader(http.StatusUnprocessableEntity)
	})
	admitted := false
	handshake := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if !admitted {
				writer.WriteHeader(http.StatusUpgradeRequired)
				return
			}
			next.ServeHTTP(writer, request)
		})
	}
	handler := NewClient(Dependencies{NodeBootstrap: node, Join: join, Handshake: handshake})
	paths := []string{bootstrapPresentationPath, bootstrapGenesisPath, "/v1/join/requests", "/v1/join/requests/offer-1", "/v1/recovery/chain", "/v1/recovery/use"}
	// Far more refusals than a source's failure budget, with a credential the Node would not take.
	for attempt := 0; attempt < 3*bootstrapFailuresPerWindow; attempt++ {
		for _, path := range paths {
			if response := postNodeBootstrap(handler, path, nil, "Plainpost-Bootstrap-v1 wrong"); response.Code != http.StatusUpgradeRequired {
				t.Fatalf("%s from a client that must update = %d; want the handshake's answer", path, response.Code)
			}
		}
	}
	if node.presents != 0 || node.geneses != 0 || joined != 0 {
		t.Fatalf("a client that must update reached a route: presented %d, geneses %d, joined %d", node.presents, node.geneses, joined)
	}

	admitted = true
	if response := postNodeBootstrap(handler, bootstrapPresentationPath, nil, nodeBootstrapAuthorization()); response.Code != http.StatusOK {
		t.Fatalf("the presentation after the refusals = %d; want the failure budget unspent", response.Code)
	}
	if response := postNodeBootstrap(handler, "/v1/join/requests", []byte(`{}`), ""); response.Code != http.StatusUnprocessableEntity || joined != 1 {
		t.Fatalf("a join from an admitted client = %d, joined %d", response.Code, joined)
	}
}
