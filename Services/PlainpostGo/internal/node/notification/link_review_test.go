package notification

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

type refusalHeaders struct{ refused atomic.Int32 }

func (headers *refusalHeaders) AuthorizeRelayHeaders(context.Context, string, string, []byte) (http.Header, error) {
	header := http.Header{}
	header.Set("Authorization", "PlainpostLink none")
	return header, nil
}

func (headers *refusalHeaders) RelayRefused(int, string) { headers.refused.Add(1) }

// Under the Central link a refusal is retryable and tells the Node (resync,
// resume).
func TestLinkRelayRefusalIsRetryableAndReported(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(status) }))
		headers := &refusalHeaders{}
		relay, err := NewLinkHTTPRelay(server.URL, headers, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := relay.Submit(context.Background(), Submission{Envelope: []byte("opaque")}); !errors.Is(err, ErrRetryable) {
			t.Fatalf("link relay %d = %v, want retryable", status, err)
		}
		if headers.refused.Load() != 1 {
			t.Fatalf("link relay %d didn't report the refusal", status)
		}
		server.Close()
	}
}
