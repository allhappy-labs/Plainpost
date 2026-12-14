package provider

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/provider-failure-v1: each outcome is produced for
// real (a transcript replayed through SubmitSMTP, a local peer for the other
// SMTP conditions, a local HTTP server for Graph and OAuth) and the
// ProviderFailure the stateless entry point reports is compared whole. The
// Swift error name (expect.swift) is the adapter's, read in P3-d.

type providerFailureVectorInput struct {
	Transcript string `json:"transcript"`
	SMTP       *struct {
		Condition string            `json:"condition"`
		Mechanism SMTPAuthMechanism `json:"mechanism"`
	} `json:"smtp"`
	Graph *struct {
		Transport string `json:"transport"`
	} `json:"graph"`
	OAuth *struct {
		Provider   OAuthProvider `json:"provider"`
		Call       string        `json:"call"`
		Status     int           `json:"status"`
		Body       string        `json:"body"`
		RetryAfter string        `json:"retryAfter"`
		Transport  string        `json:"transport"`
	} `json:"oauth"`
}

type providerFailureVectorExpect struct {
	Failure failure.ProviderFailure `json:"failure"`
	Swift   string                  `json:"swift"`
}

func TestVectorProviderFailure(t *testing.T) {
	result := contracttest.Run(t, "provider-failure-v1", "provider-failure-v1.json", func(t *testing.T, c contracttest.Case) {
		var input providerFailureVectorInput
		var want providerFailureVectorExpect
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &want)
		var got *failure.ProviderFailure
		switch {
		case input.Transcript != "":
			got = transcriptProviderFailure(t, input.Transcript)
		case input.SMTP != nil:
			got = smtpConditionFailure(t, input.SMTP.Condition, input.SMTP.Mechanism)
		case input.Graph != nil:
			base := graphVectorServer(t, graphSendVectorInput{Transport: input.Graph.Transport})
			restore := WithMicrosoftGraphEndpointForTest(base)
			defer restore()
			_, got = SendGraph(context.Background(), &http.Client{}, GraphSendRequest{AccessToken: "synthetic-graph-token", Message: []byte("Subject: graph\r\n\r\nbody"), SaveToSentItems: true})
		case input.OAuth != nil:
			o := input.OAuth
			got = oauthConditionFailure(t, o.Provider, o.Call, o.Status, o.Body, o.RetryAfter, o.Transport)
		default:
			t.Fatal("case has no input")
		}
		if got == nil {
			t.Fatal("no failure")
		}
		if !reflect.DeepEqual(*got, want.Failure) {
			t.Fatalf("failure = %+v\nwant      %+v", *got, want.Failure)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no provider-failure-v1 case ran")
	}
}

// transcriptProviderFailure replays a smtp-transcripts.json case (a submit
// case, or a `cases` transcript as a STARTTLS PLAIN submit) through SubmitSMTP.
func transcriptProviderFailure(t *testing.T, id string) *failure.ProviderFailure {
	t.Helper()
	document := loadSMTPTranscriptFixtureDocument(t)
	for _, fixture := range document.SubmitCases {
		if fixture.ID == id {
			return replaySMTPSubmitCase(t, fixture).failure
		}
	}
	for _, legacy := range document.Cases {
		if legacy.ID != id {
			continue
		}
		fixture := smtpSubmitCase{ID: legacy.ID, Script: legacy.Script}
		fixture.Request.Security, fixture.Request.Mechanism = SMTPSecuritySTARTTLS, SMTPAuthPlain
		return replaySMTPSubmitCase(t, fixture).failure
	}
	t.Fatalf("no transcript %q", id)
	return nil
}

// smtpConditionFailure produces an SMTP outcome no transcript can: a refused
// connection, an untrusted certificate, a silent server, a cancelled caller, an
// unframable credential.
func smtpConditionFailure(t *testing.T, condition string, mechanism SMTPAuthMechanism) *failure.ProviderFailure {
	t.Helper()
	request := SMTPSubmitRequest{
		Host: "127.0.0.1", Security: SMTPSecuritySTARTTLS, Mechanism: mechanism, Username: "synthetic-user", Secret: "synthetic-secret",
		From: "sender@example.invalid", To: []string{"recipient@example.invalid"}, Message: []byte("Subject: fixture\r\n\r\nbody"),
		CommandTimeout: 5 * time.Second,
	}
	ctx := context.Background()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port, _ := strconv.Atoi(strings.Split(listener.Addr().String(), ":")[1])
	request.Port = uint16(port)
	serve := func(handle func(net.Conn)) {
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			handle(conn)
		}()
	}
	switch condition {
	case "connectRefused":
		_ = listener.Close()
	case "tlsUntrusted":
		certificate := submitVectorCertificate(t)
		request.Security = SMTPSecurityImplicitTLS
		request.TrustAnchorsDER = [][]byte{submitVectorCertificate(t).Certificate[0]}
		serve(func(conn net.Conn) {
			_ = tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{certificate}}).Handshake()
		})
	case "greetingTimeout":
		request.CommandTimeout = 200 * time.Millisecond
		serve(func(conn net.Conn) { _, _ = io.Copy(io.Discard, conn) })
	case "cancelledBeforeData":
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		serve(func(conn net.Conn) { _, _ = io.Copy(io.Discard, conn) })
		time.AfterFunc(100*time.Millisecond, cancel)
	case "invalidCredentialCharacters":
		// A token can't hold a space; a password can hold anything but NUL.
		request.Secret = "synthetic secret"
		if mechanism == SMTPAuthPlain {
			request.Secret = "synthetic\x00secret"
		}
	default:
		t.Fatalf("unknown condition %q", condition)
	}
	_, providerFailure := SubmitSMTP(ctx, request)
	return providerFailure
}

// oauthConditionFailure answers one stateless OAuth, profile or /me call from
// a local server (every request is redirected to it) and returns its failure.
func oauthConditionFailure(t *testing.T, provider OAuthProvider, call string, status int, body, retryAfter, transport string) *failure.ProviderFailure {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	target, _ := url.Parse(server.URL)
	if transport == "refused" {
		server.Close()
	}
	client := &http.Client{Transport: redirectingTransport{target: target}}
	ctx := context.Background()
	clientID := "synthetic-client.apps.googleusercontent.com"
	if provider == OAuthMicrosoft {
		clientID = "00000000-0000-4000-8000-000000000000"
	}
	var providerFailure *failure.ProviderFailure
	switch call {
	case "exchange":
		_, providerFailure = OAuthExchange(ctx, client, OAuthExchangeRequest{
			Provider: provider, Code: "synthetic-code", Verifier: strings.Repeat("v", 43), RedirectURI: "com.example.app:/oauth", ClientID: clientID,
		})
	case "refresh":
		_, providerFailure = OAuthRefresh(ctx, client, OAuthRefreshRequest{Provider: provider, RefreshToken: "synthetic-refresh", ClientID: clientID})
	case "profile":
		_, providerFailure = GoogleProfile(ctx, client, "synthetic-access")
	case "verify":
		_, providerFailure = MicrosoftVerify(ctx, client, "synthetic-access")
	default:
		t.Fatalf("unknown call %q", call)
	}
	return providerFailure
}

// redirectingTransport sends every request to target over plain HTTP.
type redirectingTransport struct{ target *url.URL }

func (transport redirectingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.URL.Scheme, clone.URL.Host = transport.target.Scheme, transport.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

// The schema's kinds are exactly failure.Kinds(): a kind added on one side
// fails here.
func TestProviderFailureKindsMatchTheSchema(t *testing.T) {
	raw, err := os.ReadFile("../../../../Protocol/provider-failure-v1/vectors.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs struct {
			Failure struct {
				Properties struct {
					Kind struct {
						Enum []string `json:"enum"`
					} `json:"kind"`
				} `json:"properties"`
			} `json:"failure"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, kind := range failure.Kinds() {
		kinds = append(kinds, string(kind))
	}
	if !reflect.DeepEqual(kinds, schema.Defs.Failure.Properties.Kind.Enum) {
		t.Fatalf("failure.Kinds() = %v, schema %v", kinds, schema.Defs.Failure.Properties.Kind.Enum)
	}
}
