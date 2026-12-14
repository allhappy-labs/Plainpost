package notification

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// API-3: a relay answer of 307 to a plain-HTTP URL was followed, replaying
// the envelope and the link proof there. A redirect is now a non-200 answer,
// retried, and nothing reaches the target.
func TestHTTPRelayNeverFollowsARedirect(t *testing.T) {
	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	central := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, target.URL+"/v1/notifications", http.StatusTemporaryRedirect)
	}))
	defer central.Close()
	relay, err := NewLinkHTTPRelay(central.URL, linkHeaders(t), central.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relay.Submit(context.Background(), Submission{Envelope: []byte("opaque")}); !errors.Is(err, ErrRetryable) {
		t.Fatalf("Submit() = %v, want ErrRetryable", err)
	}
	if reached.Load() != 0 {
		t.Fatal("the redirect target was reached")
	}
	if central.Client().CheckRedirect != nil {
		t.Fatal("the caller's client was changed")
	}
}
