package centrallink

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// API-3: a TLS "Central" answering 307 to a plain-HTTP server had the link
// client replay the PUT, its body, the link proof and Authorization there,
// and the target's 2xx counted as success. A redirect is now unavailable,
// whichever http.Client the caller passed, and nothing reaches the target.
func TestClientRefusesARedirectToPlainHTTP(t *testing.T) {
	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	central := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, target.URL+request.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer central.Close()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(message []byte) ([]byte, error) { return ed25519.Sign(key, message), nil }
	for name, httpClient := range map[string]*http.Client{"caller's client": central.Client(), "default client": nil} {
		t.Run(name, func(t *testing.T) {
			client, err := NewClient(httpClient, sign, rand.Reader, nil)
			if err != nil {
				t.Fatal(err)
			}
			if httpClient == nil {
				// The default client trusts the system roots only; give its
				// copy the test server's roots.
				client.http.Transport = central.Client().Transport
			}
			record := Record{Origin: central.URL, LinkID: [16]byte{1}, Credential: [32]byte{2}}
			if err := client.Delete(context.Background(), record); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("Delete() = %v, want ErrUnavailable", err)
			}
			if _, err := client.send(context.Background(), central.URL+"/v1/links/self/recipients", http.MethodPut, http.Header{}, []byte(`{}`)); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("PUT = %v, want ErrUnavailable", err)
			}
			if reached.Load() != 0 {
				t.Fatal("the plain-HTTP redirect target was reached")
			}
		})
	}
	if central.Client().CheckRedirect != nil {
		t.Fatal("the caller's client was changed")
	}
	if !strings.HasPrefix(target.URL, "http://") {
		t.Fatal("target is not plain HTTP")
	}
}
