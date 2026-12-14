package notification

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPRelaySubmitsOpaqueEnvelopeUnderTheLink(t *testing.T) {
	var gotEnvelope []byte
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/v1/notifications" || request.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("request = %s %s content-type=%q", request.Method, request.URL.Path, request.Header.Get("Content-Type"))
		}
		if request.Header.Get("Authorization") != "PlainpostLink credential" || request.Header.Get("Plainpost-Link-Proof") != "proof" {
			t.Fatalf("relay auth headers = authorization=%q proof=%q", request.Header.Get("Authorization"), request.Header.Get("Plainpost-Link-Proof"))
		}
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Kind     string `json:"kind"`
			Envelope string `json:"envelope"`
		}
		if err := json.Unmarshal(body, &wire); err != nil || wire.Kind != relaySubmissionKind {
			t.Fatalf("request body = %s", body)
		}
		gotEnvelope, err = base64.RawURLEncoding.DecodeString(wire.Envelope)
		if err != nil {
			t.Fatal(err)
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"kind":"producer.notification.submit-response.v2","outcome":"accepted"}`)
	}))
	defer server.Close()

	relay, err := NewLinkHTTPRelay(server.URL, linkHeaders(t), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	envelope := []byte("opaque-ciphertext")
	outcome, err := relay.Submit(context.Background(), Submission{Envelope: envelope})
	if err != nil || outcome != OutcomeAccepted {
		t.Fatalf("Submit() = %q, %v", outcome, err)
	}
	if string(gotEnvelope) != string(envelope) {
		t.Fatalf("envelope = %q", gotEnvelope)
	}
}

func TestHTTPRelayMapsPermanentAndRetryableStatuses(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		status int
		want   error
	}{
		{name: "forbidden", status: http.StatusForbidden, want: ErrRetryable},
		{name: "not-found", status: http.StatusNotFound, want: ErrRetryable},
		{name: "malformed", status: http.StatusBadRequest, want: ErrMalformed},
		{name: "unprocessable", status: http.StatusUnprocessableEntity, want: ErrMalformed},
		{name: "expired", status: http.StatusGone, want: ErrExpired},
		{name: "conflict", status: http.StatusConflict, want: ErrConflict},
		{name: "rate-limited", status: http.StatusTooManyRequests, want: ErrRetryable},
		{name: "server-error", status: http.StatusBadGateway, want: ErrRetryable},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(testCase.status)
			}))
			defer server.Close()
			relay, err := NewLinkHTTPRelay(server.URL, linkHeaders(t), server.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = relay.Submit(context.Background(), Submission{Envelope: []byte("opaque")})
			if !errors.Is(err, testCase.want) {
				t.Fatalf("Submit status %d error = %v, want %v", testCase.status, err, testCase.want)
			}
		})
	}
}

func TestHTTPRelayDefaultClientHasBoundedTimeout(t *testing.T) {
	relay, err := NewLinkHTTPRelay("https://central.example.test", linkHeaders(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if relay.client == nil || relay.client.Timeout <= 0 {
		t.Fatalf("default relay client timeout=%v, want bounded timeout", relay.client.Timeout)
	}
}

func TestHTTPRelayRejectsMalformedOutcomeWithoutLeakingResponse(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(writer, `{"outcome":"unexpected","detail":"secret-response"}`)
	}))
	defer server.Close()

	relay, err := NewLinkHTTPRelay(server.URL, linkHeaders(t), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = relay.Submit(context.Background(), Submission{Envelope: []byte("opaque")})
	if err == nil || !errors.Is(err, ErrConflict) || strings.Contains(err.Error(), "secret-response") {
		t.Fatalf("Submit() error = %v", err)
	}
}

type relayHeadersFunc func(context.Context, string, string, []byte) (http.Header, error)

func (function relayHeadersFunc) AuthorizeRelayHeaders(ctx context.Context, method, target string, body []byte) (http.Header, error) {
	return function(ctx, method, target, body)
}

// linkHeaders authorizes every relay request as the link would, checking
// that it is the relay request.
func linkHeaders(t *testing.T) RelayHeaderAuthenticator {
	t.Helper()
	return relayHeadersFunc(func(_ context.Context, method, target string, body []byte) (http.Header, error) {
		if method != http.MethodPost || target != "/v1/notifications" || len(body) == 0 {
			t.Errorf("relay authorization request = %s %s body=%d", method, target, len(body))
		}
		header := http.Header{}
		header.Set("Authorization", "PlainpostLink credential")
		header.Set("Plainpost-Link-Proof", "proof")
		return header, nil
	})
}
