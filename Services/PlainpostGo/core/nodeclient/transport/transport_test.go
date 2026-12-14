package transport

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
)

// tlsServer is an HTTPS + HTTP/2 test server and a client that trusts it (the default dialer).
func tlsServer(t *testing.T, handler http.HandlerFunc, b bounds) (*httptest.Server, *Client, string) {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client := newClient(Config{RootCAs: roots}, b)
	t.Cleanup(client.CloseIdleConnections)
	return server, client, server.URL
}

func nodeClient(t *testing.T) (*nodetest.Node, *Client) {
	t.Helper()
	node := nodetest.New(t, nodetest.Config{})
	client := New(Config{Dialer: node.Dialer(), RootCAs: node.RootCAs(), Wrap: node.WrapTransport})
	t.Cleanup(client.CloseIdleConnections)
	return node, client
}

func TestResponseCapPerRoute(t *testing.T) {
	cases := []struct {
		method, path string
		want         int64
	}{
		{"GET", "/v1/status", MaxResponseBytes},
		{"GET", "/v1/trust/chain", MaxLargeResponseBytes},
		{"GET", "/v1/trust/chain?after=3", MaxLargeResponseBytes},
		{"POST", "/v1/trust/chain", MaxResponseBytes},
		{"POST", "/v1/recovery/chain", MaxLargeResponseBytes},
		{"GET", "/v1/account/data-export", MaxLargeResponseBytes},
		{"POST", "/v1/calendar/window", MaxLargeResponseBytes},
		{"GET", "/v1/calendar/window", MaxResponseBytes},
		{"POST", "/v1/mutations", MaxResponseBytes},
	}
	for _, c := range cases {
		if got := ResponseCap(c.method, c.path); got != c.want {
			t.Errorf("ResponseCap(%s %s) = %d, want %d", c.method, c.path, got, c.want)
		}
	}
	// lane-v1's responseCap cases agree (the session's reader pins them too).
	raw, err := os.ReadFile("../../../../../Protocol/node-client-v1/fixtures/lane-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			ID    string `json:"id"`
			Input struct {
				Kind, Method, Path string
			} `json:"input"`
			Expect struct {
				Bytes int64 `json:"bytes"`
			} `json:"expect"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, c := range fixture.Cases {
		if c.Input.Kind != "responseCap" {
			continue
		}
		seen++
		if got := ResponseCap(c.Input.Method, c.Input.Path); got != c.Expect.Bytes {
			t.Errorf("%s: %d, want %d", c.ID, got, c.Expect.Bytes)
		}
	}
	if seen == 0 {
		t.Fatal("lane-v1 has no responseCap cases")
	}
}

func TestTimeoutClasses(t *testing.T) {
	delta := func(wait int) []byte {
		return []byte(`{"after":"c1","limit":1,"waitMilliseconds":` + strconv.Itoa(wait) + `}`)
	}
	cases := []struct {
		name         string
		method, path string
		body         []byte
		want         time.Duration
	}{
		{"default", "GET", "/v1/status", nil, RequestTimeout},
		{"held delta", "POST", "/v1/mail/deltas", delta(25000), 35 * time.Second},
		{"short held delta", "POST", "/v1/mail/deltas", delta(1500), 11500 * time.Millisecond},
		{"delta without wait", "POST", "/v1/mail/deltas", []byte(`{"after":"c1","limit":1}`), RequestTimeout},
		{"delta with zero wait", "POST", "/v1/mail/deltas", delta(0), RequestTimeout},
		{"delta over the Node's maximum", "POST", "/v1/mail/deltas", delta(25001), RequestTimeout},
		{"undecodable delta", "POST", "/v1/mail/deltas", []byte(`nope`), RequestTimeout},
		{"join-offer poll", "GET", "/v1/trust/join-offers/abc?waitMilliseconds=20000", nil, 30 * time.Second},
		{"join-offer read", "GET", "/v1/trust/join-offers/abc", nil, RequestTimeout},
		{"join-offer bad wait", "GET", "/v1/trust/join-offers/abc?waitMilliseconds=x", nil, RequestTimeout},
		{"draft upload piece", "POST", "/v1/draft-uploads/chunk", []byte("{}"), TransferTimeout},
		{"held draft piece", "POST", "/v1/held-drafts/chunk", []byte("{}"), TransferTimeout},
		{"held draft read", "POST", "/v1/held-drafts/read", []byte("{}"), RequestTimeout},
	}
	for _, c := range cases {
		if got := Timeout(c.method, c.path, c.body); got != c.want {
			t.Errorf("%s: Timeout = %v, want %v", c.name, got, c.want)
		}
	}
	if class := defaultBounds.class("GET", "/v1/status", nil); class.header != HeaderTimeout {
		t.Errorf("default header limit %v", class.header)
	}
	if class := defaultBounds.class("POST", "/v1/mail/deltas", delta(25000)); class.header != class.total {
		t.Errorf("a long-poll's header limit %v isn't its whole limit %v", class.header, class.total)
	}
}

func TestHTTP2AgainstTheNode(t *testing.T) {
	node, client := nodeClient(t)
	response, err := client.Send(context.Background(), Request{Endpoint: node.URL(), Method: "GET", Path: "/v1/status"})
	if err != nil {
		t.Fatal(err)
	}
	if response.ProtoMajor != 2 || response.Status != 200 {
		t.Fatalf("proto %d status %d", response.ProtoMajor, response.Status)
	}
	// Headers arrive lower-cased over HTTP/2 and Go canonicalizes them on read.
	node.Script(nodetest.Answer{Status: 409, SessionProblem: "node-sequence-rejected", LastSequence: 7})
	response, err = client.Send(context.Background(), Request{Endpoint: node.URL(), Method: "GET", Path: "/v1/status"})
	if err != nil || response.Status != 409 || response.Header.Get("Plainpost-Node-Last-Sequence") != "7" {
		t.Fatalf("%v %+v", err, response)
	}
}

func TestRefusedBeforeDispatchIsUnreachable(t *testing.T) {
	node, client := nodeClient(t)
	node.Script(nodetest.Answer{Fail: nodetest.FailUnreachable})
	_, err := client.Send(context.Background(), Request{Endpoint: node.URL(), Method: "POST", Path: "/v1/search", Body: []byte("{}")})
	if !errors.Is(err, nodeclient.ErrNodeUnreachable) || errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("scripted unreachable: %v", err)
	}
	node.SetHealthy(false)
	_, err = client.Send(context.Background(), Request{Endpoint: node.URL(), Method: "GET", Path: "/v1/status"})
	if !errors.Is(err, nodeclient.ErrNodeUnreachable) {
		t.Fatalf("unhealthy: %v", err)
	}
	if got := node.Requests(); len(got) != 2 || got[0] != "POST /v1/search (unreachable)" || got[1] != "GET /v1/status (unreachable)" {
		t.Fatalf("requests %q", got)
	}
}

func TestLostAnswerIsAfterDispatch(t *testing.T) {
	node, client := nodeClient(t)
	node.Script(nodetest.Answer{Fail: nodetest.FailAfterDispatch})
	_, err := client.Send(context.Background(), Request{Endpoint: node.URL(), Method: "POST", Path: "/v1/search", Body: []byte("{}")})
	if !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) || errors.Is(err, nodeclient.ErrNodeUnreachable) {
		t.Fatalf("lost answer: %v", err)
	}
	// Cancelled while the Node holds the request: after dispatch, and the context's error.
	gate := node.Hold("/v1/status")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.Send(ctx, Request{Endpoint: node.URL(), Method: "GET", Path: "/v1/status"})
		done <- err
	}()
	<-gate.Arrived()
	cancel()
	err = <-done
	if !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel after dispatch: %v", err)
	}
	gate.Release()
	// Cancelled before anything was written: the context's error alone, and nothing arrives.
	node.ClearRequests()
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	_, err = client.Send(cancelled, Request{Endpoint: node.URL(), Method: "GET", Path: "/v1/status"})
	if !errors.Is(err, context.Canceled) || errors.Is(err, nodeclient.ErrNodeUnreachable) || errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("cancel before dispatch: %v", err)
	}
	if got := node.Requests(); len(got) != 0 {
		t.Fatalf("requests %q", got)
	}
}

func TestRedirectIsRefusedAndNotFollowed(t *testing.T) {
	var followed atomic.Int32
	_, client, base := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed.Add(1)
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}, defaultBounds)
	_, err := client.Send(context.Background(), Request{Endpoint: base, Method: "GET", Path: "/v1/status"})
	if !errors.Is(err, nodeclient.ErrInvalidResponse) || !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("redirect: %v", err)
	}
	if followed.Load() != 0 {
		t.Fatal("the redirect was followed")
	}
}

func TestAnswerFromAnotherOriginIsRefused(t *testing.T) {
	endpoint, _ := url.Parse("https://node.example.ts.net:8443")
	for _, final := range []string{"https://other.example:8443/v1/status", "https://node.example.ts.net:9443/v1/status", "http://node.example.ts.net:8443/v1/status"} {
		parsed, _ := url.Parse(final)
		if err := checkAnswer(endpoint, 200, parsed); !errors.Is(err, nodeclient.ErrInvalidResponse) || !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
			t.Errorf("%s: %v", final, err)
		}
	}
	same, _ := url.Parse("https://node.example.ts.net:8443/v1/status?x=1")
	if err := checkAnswer(endpoint, 200, same); err != nil {
		t.Fatal(err)
	}
	if err := checkAnswer(endpoint, 200, nil); err == nil {
		t.Fatal("an answer with no URL passed")
	}
}

func TestCapsPerRoute(t *testing.T) {
	_, client, base := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		size, _ := strconv.Atoi(r.Header.Get("X-Size"))
		_, _ = w.Write(bytes.Repeat([]byte{'x'}, size))
	}, defaultBounds)
	send := func(path string, size int, maxBytes int64) error {
		header := http.Header{"X-Size": []string{strconv.Itoa(size)}}
		response, err := client.Send(context.Background(), Request{Endpoint: base, Method: "GET", Path: path, Header: header, MaxBytes: maxBytes})
		if err == nil && len(response.Body) != size {
			t.Fatalf("%s: %d bytes, want %d", path, len(response.Body), size)
		}
		return err
	}
	for _, route := range []struct {
		path string
		cap  int
	}{{"/v1/status", MaxResponseBytes}, {"/v1/trust/chain", MaxLargeResponseBytes}} {
		if err := send(route.path, route.cap, 0); err != nil {
			t.Fatalf("%s at its cap: %v", route.path, err)
		}
		if err := send(route.path, route.cap+1, 0); !errors.Is(err, nodeclient.ErrInvalidResponse) || !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
			t.Fatalf("%s over its cap: %v", route.path, err)
		}
	}
	if err := send("/v1/status", 11, 10); !errors.Is(err, nodeclient.ErrInvalidResponse) {
		t.Fatalf("over a smaller asked cap: %v", err)
	}
}

func TestRefusalsBeforeSending(t *testing.T) {
	var hits atomic.Int32
	_, client, base := tlsServer(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) }, defaultBounds)
	big := bytes.Repeat([]byte{'x'}, MaxRequestBodyBytes+1)
	cases := []struct {
		name    string
		request Request
		stream  bool
	}{
		{"http", Request{Endpoint: "http://127.0.0.1:1", Method: "GET", Path: "/v1/status"}, false},
		{"no port", Request{Endpoint: "https://node.example.ts.net", Method: "GET", Path: "/v1/status"}, false},
		{"endpoint path", Request{Endpoint: base + "/v1", Method: "GET", Path: "/v1/status"}, false},
		{"endpoint query", Request{Endpoint: base + "?x=1", Method: "GET", Path: "/v1/status"}, false},
		{"endpoint user", Request{Endpoint: "https://u@127.0.0.1:1", Method: "GET", Path: "/v1/status"}, false},
		{"method", Request{Endpoint: base, Method: "PATCH", Path: "/v1/status"}, false},
		{"relative path", Request{Endpoint: base, Method: "GET", Path: "v1/status"}, false},
		{"body", Request{Endpoint: base, Method: "POST", Path: "/v1/search", Body: big}, false},
		{"negative cap", Request{Endpoint: base, Method: "GET", Path: "/v1/status", MaxBytes: -1}, false},
		{"cap over the route's", Request{Endpoint: base, Method: "GET", Path: "/v1/status", MaxBytes: MaxResponseBytes + 1}, false},
		{"stream cap over 50 MiB", Request{Endpoint: base, Method: "GET", Path: "/v1/mail/attachments/a/b", MaxBytes: MaxAttachmentBytes + 1}, true},
	}
	for _, c := range cases {
		var err error
		if c.stream {
			_, err = client.Stream(context.Background(), c.request)
		} else {
			_, err = client.Send(context.Background(), c.request)
		}
		if !errors.Is(err, nodeclient.ErrInvalidValue) || errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d refused requests reached the server", hits.Load())
	}
}

// TestTimeoutClassesBound checks each class's limit on the wire, with shortened bounds.
func TestTimeoutClassesBound(t *testing.T) {
	short := bounds{dial: time.Second, header: 200 * time.Millisecond, request: 300 * time.Millisecond, longPollExtra: 600 * time.Millisecond, transfer: 900 * time.Millisecond}
	_, client, base := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		hold, _ := time.ParseDuration(r.Header.Get("X-Hold"))
		select {
		case <-time.After(hold):
			_, _ = w.Write([]byte("{}"))
		case <-r.Context().Done():
		}
	}, short)
	send := func(method, path string, body []byte, hold time.Duration) error {
		_, err := client.Send(context.Background(), Request{Endpoint: base, Method: method, Path: path, Body: body,
			Header: http.Header{"X-Hold": []string{hold.String()}}})
		return err
	}
	// The default class: no answer within the header limit.
	start := time.Now()
	err := send("GET", "/v1/status", nil, 2*time.Second)
	if !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("default class: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("default class took %v", elapsed)
	}
	// A held delta read (wait 100 ms + 600 ms) and a draft piece (900 ms) outlast the default's 200/300 ms.
	if err := send("POST", "/v1/mail/deltas", []byte(`{"after":"c","limit":1,"waitMilliseconds":100}`), 450*time.Millisecond); err != nil {
		t.Fatalf("long-poll class: %v", err)
	}
	if err := send("POST", "/v1/draft-uploads/chunk", []byte("{}"), 450*time.Millisecond); err != nil {
		t.Fatalf("transfer class: %v", err)
	}
	// And each ends at its own bound.
	if err := send("POST", "/v1/mail/deltas", []byte(`{"after":"c","limit":1,"waitMilliseconds":100}`), 3*time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("long-poll past its bound: %v", err)
	}
}

func TestDialIsBounded(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	dialer := dialFunc(func(context.Context, string, string) (net.Conn, error) {
		<-block // a dialer that ignores its context
		return nil, errors.New("unblocked")
	})
	client := newClient(Config{Dialer: dialer}, bounds{dial: 100 * time.Millisecond, header: time.Minute, request: time.Minute, longPollExtra: time.Minute, transfer: time.Minute})
	start := time.Now()
	_, err := client.Send(context.Background(), Request{Endpoint: "https://node.example.ts.net:8443", Method: "GET", Path: "/v1/status"})
	if !errors.Is(err, nodeclient.ErrNodeUnreachable) {
		t.Fatalf("hung dial: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the dial bound took %v", elapsed)
	}
	if defaultBounds.dial != 15*time.Second || DialTimeout != 15*time.Second {
		t.Fatal("the dial bound isn't 15 s")
	}
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

func (f dialFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return f(ctx, network, address)
}

func TestFiftyMiBStream(t *testing.T) {
	_, client, base := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		size := MaxAttachmentBytes
		if r.URL.Path == "/v1/mail/attachments/a/over" {
			size++
		}
		chunk := bytes.Repeat([]byte{'a'}, 1<<20)
		for size > 0 {
			n := min(size, len(chunk))
			if _, err := w.Write(chunk[:n]); err != nil {
				return
			}
			size -= n
		}
	}, defaultBounds)
	stream := func(path string) (int64, error) {
		response, err := client.Stream(context.Background(), Request{Endpoint: base, Method: "GET", Path: path})
		if err != nil {
			return 0, err
		}
		defer response.Body.Close()
		if response.Status != 200 || response.ProtoMajor != 2 {
			t.Fatalf("head %d proto %d", response.Status, response.ProtoMajor)
		}
		return io.Copy(io.Discard, response.Body)
	}
	if n, err := stream("/v1/mail/attachments/a/exact"); err != nil || n != MaxAttachmentBytes {
		t.Fatalf("50 MiB: %d %v", n, err)
	}
	if _, err := stream("/v1/mail/attachments/a/over"); !errors.Is(err, nodeclient.ErrInvalidResponse) || !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("50 MiB + 1: %v", err)
	}
}

func TestContentTypeAndHeaders(t *testing.T) {
	seen := make(chan http.Header, 2)
	_, client, base := tlsServer(t, func(w http.ResponseWriter, r *http.Request) { seen <- r.Header.Clone() }, defaultBounds)
	if _, err := client.Send(context.Background(), Request{Endpoint: base, Method: "POST", Path: "/v1/search", Body: []byte("{}"),
		Header: http.Header{"Plainpost-Signed-Request": []string{"signed"}}}); err != nil {
		t.Fatal(err)
	}
	header := <-seen
	if header.Get("Content-Type") != "application/json" || header.Get("Plainpost-Signed-Request") != "signed" {
		t.Fatalf("headers %v", header)
	}
	if _, err := client.Send(context.Background(), Request{Endpoint: base, Method: "GET", Path: "/v1/status"}); err != nil {
		t.Fatal(err)
	}
	if header := <-seen; header.Get("Content-Type") != "" {
		t.Fatalf("a bodiless request has Content-Type %q", header.Get("Content-Type"))
	}
}

// MR-5: a streamed answer (an attachment) is bounded by progress, not by the 25 s whole-request limit of an ordinary
// call: a 50 MiB attachment over a home upstream needs minutes. A stream that keeps arriving outlives the request
// limit; one that stalls ends after the idle limit.
func TestAStreamIsBoundedByProgressNotByTheRequestLimit(t *testing.T) {
	b := bounds{dial: time.Second, header: time.Second, request: 150 * time.Millisecond, longPollExtra: time.Second,
		transfer: time.Second, streamIdle: 400 * time.Millisecond}
	_, client, base := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		for piece := 0; piece < 8; piece++ {
			if _, err := w.Write(bytes.Repeat([]byte{'a'}, 1024)); err != nil {
				return
			}
			flusher.Flush()
			if r.URL.Path == "/v1/mail/attachments/a/stalls" && piece == 2 {
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
				return
			}
			time.Sleep(60 * time.Millisecond)
		}
	}, b)
	read := func(path string) (int64, error) {
		response, err := client.Stream(context.Background(), Request{Endpoint: base, Method: "GET", Path: path})
		if err != nil {
			return 0, err
		}
		defer response.Body.Close()
		return io.Copy(io.Discard, response.Body)
	}
	if n, err := read("/v1/mail/attachments/a/slow"); err != nil || n != 8*1024 {
		t.Fatalf("a stream slower than the request limit: %d bytes, %v", n, err)
	}
	started := time.Now()
	n, err := read("/v1/mail/attachments/a/stalls")
	if !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a stalled stream: %d bytes, %v", n, err)
	}
	if took := time.Since(started); took > 3*time.Second {
		t.Fatalf("the stalled stream ended after %s, want about the idle limit", took)
	}
}

// Every request says who is asking (the version handshake): this core by default, the host's app version when the
// lane names it, another client when a test does, and nothing for the zero client.
func TestEveryRequestCarriesTheHandshake(t *testing.T) {
	seen := make(chan [2]string, 4)
	handler := func(w http.ResponseWriter, r *http.Request) {
		seen <- [2]string{r.Header.Get(handshake.ClientHeader), r.Header.Get(handshake.FeaturesHeader)}
		w.WriteHeader(http.StatusNoContent)
	}
	server, own, url := tlsServer(t, handler, defaultBounds)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	app := nodeclient.HandshakeClient("1.4.0")
	versioned := newClient(Config{RootCAs: roots, Client: &app}, defaultBounds)
	named := newClient(Config{RootCAs: roots, Client: &handshake.Client{Platform: "android", Version: "0.9", Level: 7, Features: []string{"a.v1", "b.v1"}}}, defaultBounds)
	silent := newClient(Config{RootCAs: roots, Client: &handshake.Client{}}, defaultBounds)
	ownHeader, _ := nodeclient.HandshakeClient("").ClientValue()
	appHeader, _ := app.ClientValue()
	ownFeatures, _ := nodeclient.HandshakeClient("").FeaturesValue()
	if want := handshake.BulkMailListingSummary + " " + handshake.DeltaAccountReset + " " + handshake.MutationRecorded + " " + handshake.UserRecordGeneration; ownFeatures != want {
		t.Fatalf("this core names %q, want %q", ownFeatures, want)
	}
	for _, c := range []struct {
		client *Client
		want   [2]string
	}{
		{own, [2]string{ownHeader, ownFeatures}},
		{versioned, [2]string{appHeader, ownFeatures}},
		{named, [2]string{"android/0.9 protocol=7", "a.v1 b.v1"}},
		{silent, [2]string{"", ""}},
	} {
		t.Cleanup(c.client.CloseIdleConnections)
		if _, err := c.client.Send(context.Background(), Request{Endpoint: url, Method: "GET", Path: "/v1/status"}); err != nil {
			t.Fatal(err)
		}
		if got := <-seen; got != c.want {
			t.Fatalf("handshake headers = %q, want %q", got, c.want)
		}
	}
	if declared, reading := handshake.ParseClient(appHeader, true, handshake.MutationRecorded); reading != handshake.Declared || declared.Level != handshake.Level || declared.Version != "1.4.0" {
		t.Fatalf("this core declares %q", appHeader)
	}
}
