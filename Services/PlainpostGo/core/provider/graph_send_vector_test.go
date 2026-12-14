package provider

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/graph-send-v1: each case's Graph behaviour is a
// local HTTP server, SendGraph's facts are compared, and the Node's reading of
// them (graphSendOutcome, what sendMicrosoftGraph returns) too. The apps'
// decision (expect.app) is read by the Swift reader (P3-d).

type graphSendVectorInput struct {
	Answer *struct {
		Status     int    `json:"status"`
		RetryAfter string `json:"retryAfter"`
	} `json:"answer"`
	Transport    string `json:"transport"`
	MessageBytes int    `json:"messageBytes"`
}

type graphSendVectorExpect struct {
	Result *struct {
		Status            int   `json:"status"`
		RequestWritten    bool  `json:"requestWritten"`
		RetryAfterSeconds int64 `json:"retryAfterSeconds"`
	} `json:"result"`
	Failure *struct {
		Kind           string `json:"kind"`
		RequestWritten bool   `json:"requestWritten"`
	} `json:"failure"`
	Node string `json:"node"`
	App  string `json:"app"`
}

var graphSendResultNames = map[graphSendResult]string{
	graphSent: "sent", graphNotSent: "notSent", graphUnauthorized: "unauthorized", graphForbidden: "forbidden",
	graphTooLarge: "tooLarge", graphRejected: "rejected", graphUncertain: "uncertain",
}

func TestVectorGraphSend(t *testing.T) {
	result := contracttest.Run(t, "graph-send-v1", "sendmail-v1.json", func(t *testing.T, c contracttest.Case) {
		var input graphSendVectorInput
		var want graphSendVectorExpect
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &want)
		base := graphVectorServer(t, input)
		restore := WithMicrosoftGraphEndpointForTest(base)
		defer restore()
		message := []byte("Subject: graph\r\nTo: to@example.invalid\r\n\r\nbody")
		if input.MessageBytes > 0 {
			message = bytes.Repeat([]byte("a"), input.MessageBytes)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client := &http.Client{}
		got, failure := SendGraph(ctx, client, GraphSendRequest{AccessToken: "synthetic-graph-token", Message: message, SaveToSentItems: true})
		switch {
		case want.Result != nil:
			if failure != nil || got.Status != want.Result.Status || got.RequestWritten != want.Result.RequestWritten || got.RetryAfterSeconds != want.Result.RetryAfterSeconds {
				t.Fatalf("SendGraph = %+v, %+v; want %+v", got, failure, *want.Result)
			}
		case want.Failure != nil:
			if failure == nil || string(failure.Kind) != want.Failure.Kind || failure.RequestWritten != want.Failure.RequestWritten {
				t.Fatalf("SendGraph = %+v, %+v; want failure %+v", got, failure, *want.Failure)
			}
		default:
			t.Fatal("case expects neither result nor failure")
		}
		if want.Node == "" {
			return
		}
		// The Node's reading of the same facts.
		outcome := graphHTTPOutcome{status: got.Status, written: got.RequestWritten}
		if failure != nil {
			outcome = graphHTTPOutcome{written: failure.RequestWritten}
		}
		if name := graphSendResultNames[graphSendOutcome(outcome)]; name != want.Node {
			t.Fatalf("Node outcome = %s, want %s", name, want.Node)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no graph-send-v1 case ran")
	}
}

// graphVectorServer serves /v1.0/me/sendMail as the case says, and returns
// its base URL. A refused connection is a closed listener's address.
func graphVectorServer(t *testing.T, input graphSendVectorInput) string {
	t.Helper()
	switch input.Transport {
	case "refused":
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := listener.Addr().String()
		_ = listener.Close()
		return "http://" + address
	case "dropAfterRequest":
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("no hijacker")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.0/me/sendMail" || r.Header.Get("Authorization") != "Bearer synthetic-graph-token" || r.Header.Get("Content-Type") != "text/plain" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if input.Answer == nil {
			t.Error("case posts but gives no answer")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if input.Answer.RetryAfter != "" {
			w.Header().Set("Retry-After", input.Answer.RetryAfter)
		}
		if input.Answer.Status >= 300 && input.Answer.Status < 400 {
			w.Header().Set("Location", "https://example.invalid/elsewhere")
		}
		w.WriteHeader(input.Answer.Status)
	}))
	t.Cleanup(server.Close)
	return server.URL
}
