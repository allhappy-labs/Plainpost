package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/provider/nosigpipe"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
)

// maxHeldWait is the longest wait the Node holds a delta read or a join-offer poll for
// (MaxDeltaWaitMilliseconds, accounttrust.MaxOfferWait). A larger one is no long-poll: the Node refuses it.
const maxHeldWait = 25 * time.Second

// bounds are the client's time limits; tests shorten them (newClient).
type bounds struct {
	dial, header, request, longPollExtra, transfer time.Duration
	// streamIdle is how long a streamed answer may go without a byte (zero: StreamIdleTimeout).
	streamIdle time.Duration
}

var defaultBounds = bounds{dial: DialTimeout, header: HeaderTimeout, request: RequestTimeout, longPollExtra: LongPollExtra, transfer: TransferTimeout,
	streamIdle: StreamIdleTimeout}

func (b bounds) idle() time.Duration {
	if b.streamIdle > 0 {
		return b.streamIdle
	}
	return StreamIdleTimeout
}

// streamClass is a streamed answer's limits: the head within the header limit, the whole answer within the time
// maxBytes takes at StreamMinimumRate (never under the transfer limit). Its body also ends when it stalls for the
// idle limit (cappedBody).
func (b bounds) streamClass(maxBytes int64) timeoutClass {
	total := b.header + time.Duration(maxBytes/StreamMinimumRate)*time.Second
	return timeoutClass{total: max(total, b.transfer), header: b.header}
}

// timeoutClass is one request's limits: the whole request, and the wait for the answer's first byte.
type timeoutClass struct{ total, header time.Duration }

func (b bounds) class(method, path string, body []byte) timeoutClass {
	if wait, ok := heldWait(method, path, body); ok {
		total := wait + b.longPollExtra
		return timeoutClass{total: total, header: total}
	}
	if method == http.MethodPost && (path == "/v1/draft-uploads/chunk" || path == "/v1/held-drafts/chunk") {
		return timeoutClass{total: b.transfer, header: b.transfer}
	}
	return timeoutClass{total: b.request, header: b.header}
}

// heldWait is a long-poll's wait, read from the signed request itself (so a replay keeps it): a delta
// read's body waitMilliseconds, or a join-offer poll's waitMilliseconds query.
func heldWait(method, path string, body []byte) (time.Duration, bool) {
	var milliseconds int64
	switch {
	case method == http.MethodPost && path == "/v1/mail/deltas":
		var request struct {
			WaitMilliseconds *int64 `json:"waitMilliseconds"`
		}
		if json.Unmarshal(body, &request) != nil || request.WaitMilliseconds == nil {
			return 0, false
		}
		milliseconds = *request.WaitMilliseconds
	case method == http.MethodGet && strings.HasPrefix(path, "/v1/trust/join-offers/"):
		_, query, found := strings.Cut(path, "?")
		if !found {
			return 0, false
		}
		values, err := url.ParseQuery(query)
		if err != nil || len(values["waitMilliseconds"]) != 1 {
			return 0, false
		}
		parsed, err := strconv.ParseInt(values.Get("waitMilliseconds"), 10, 64)
		if err != nil {
			return 0, false
		}
		milliseconds = parsed
	default:
		return 0, false
	}
	wait := time.Duration(milliseconds) * time.Millisecond
	if milliseconds <= 0 || wait > maxHeldWait {
		return 0, false
	}
	return wait, true
}

func responseCap(method, path string) int64 {
	route, _, _ := strings.Cut(path, "?")
	switch {
	case method == http.MethodGet && route == "/v1/trust/chain",
		method == http.MethodPost && path == "/v1/recovery/chain",
		method == http.MethodGet && path == "/v1/account/data-export",
		method == http.MethodPost && path == "/v1/calendar/window":
		return MaxLargeResponseBytes
	}
	return MaxResponseBytes
}

func newClient(config Config, b bounds) *Client {
	var dialer nodeclient.Dialer = config.Dialer
	if dialer == nil {
		dialer = nosigpipe.Dialer(net.Dialer{Timeout: b.dial, KeepAlive: 30 * time.Second})
	}
	bound := b.dial
	transport := &http.Transport{
		// Dial within the bound whatever the dialer does (a host dial port may not honour a deadline).
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, bound)
			defer cancel()
			type dialed struct {
				conn net.Conn
				err  error
			}
			done := make(chan dialed, 1)
			go func() {
				conn, err := dialer.DialContext(ctx, network, address)
				done <- dialed{conn, err}
			}()
			select {
			case result := <-done:
				return result.conn, result.err
			case <-ctx.Done():
				go func() {
					if result := <-done; result.conn != nil {
						_ = result.conn.Close()
					}
				}()
				return nil, &net.OpError{Op: "dial", Net: network, Err: ctx.Err()}
			}
		},
		TLSClientConfig:     &tls.Config{RootCAs: config.RootCAs, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: bound,
		ForceAttemptHTTP2:   true,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConnsPerHost: 4,
	}
	var roundTripper http.RoundTripper = transport
	if config.Wrap != nil {
		roundTripper = config.Wrap(transport)
	}
	client := &http.Client{Transport: roundTripper, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	declared := nodeclient.HandshakeClient("")
	if config.Client != nil {
		declared = *config.Client
	}
	// A client that cannot be written (the zero value) sends no handshake at all.
	clientHeader, ok := declared.ClientValue()
	featuresHeader, featuresOK := declared.FeaturesValue()
	if !ok || !featuresOK {
		clientHeader, featuresHeader = "", ""
	}
	return &Client{transport: transport, client: client, bounds: b, clientHeader: clientHeader, featuresHeader: featuresHeader}
}

// invalid is a refusal before anything was sent.
func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", nodeclient.ErrInvalidValue, fmt.Sprintf(format, args...))
}

// afterDispatch wraps a failure once the request was written.
func afterDispatch(cause error) error {
	return fmt.Errorf("%w: %w", nodeclient.ErrTransportFailureAfterDispatch, cause)
}

func invalidResponse(format string, args ...any) error {
	return afterDispatch(fmt.Errorf("%w: %s", nodeclient.ErrInvalidResponse, fmt.Sprintf(format, args...)))
}

// parseEndpoint accepts https://host:port only (custody's endpoint; a bare "/" path is allowed).
func parseEndpoint(endpoint string) (*url.URL, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.Port() == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawPath != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.Opaque != "" {
		return nil, invalid("endpoint %q isn't https://host:port", endpoint)
	}
	return parsed, nil
}

// checkAnswer is NodeTLSClient's check on an answer: no redirect, and the same scheme, host and port.
func checkAnswer(endpoint *url.URL, status int, final *url.URL) error {
	if status >= 300 && status <= 399 {
		return invalidResponse("a %d redirect", status)
	}
	if final == nil || final.Scheme != "https" || final.Hostname() != endpoint.Hostname() || final.Port() != endpoint.Port() {
		return invalidResponse("the answer came from another origin")
	}
	return nil
}

// exchange is one request on the wire, up to its answer's head.
type exchange struct {
	response   *http.Response
	cancel     context.CancelCauseFunc
	stopHeader func() bool
	parent     context.Context
}

// finish ends the exchange's context and timer.
func (e *exchange) finish() {
	e.stopHeader()
	e.cancel(context.Canceled)
}

// bodyError maps an error reading the answer's body (it was dispatched).
func (e *exchange) bodyError(requestCtx context.Context, err error) error {
	if parentErr := e.parent.Err(); parentErr != nil {
		return afterDispatch(parentErr)
	}
	if cause := context.Cause(requestCtx); cause != nil && !errors.Is(cause, context.Canceled) {
		return afterDispatch(fmt.Errorf("%w: %w", cause, err))
	}
	return afterDispatch(err)
}

var errHeaderTimeout = fmt.Errorf("%w: no answer within the header limit", context.DeadlineExceeded)

var errStreamStalled = fmt.Errorf("%w: the stream stalled", context.DeadlineExceeded)

func (c *Client) start(ctx context.Context, request Request, maxBytes int64, limit int64, streamed bool) (*exchange, *url.URL, context.Context, error) {
	endpoint, err := parseEndpoint(request.Endpoint)
	if err != nil {
		return nil, nil, nil, err
	}
	switch request.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
	default:
		return nil, nil, nil, invalid("method %q", request.Method)
	}
	if !strings.HasPrefix(request.Path, "/") {
		return nil, nil, nil, invalid("path %q doesn't start with /", request.Path)
	}
	if len(request.Body) > MaxRequestBodyBytes {
		return nil, nil, nil, invalid("a %d-byte body", len(request.Body))
	}
	if maxBytes < 0 || maxBytes > limit {
		return nil, nil, nil, invalid("a %d-byte answer cap over the route's %d", maxBytes, limit)
	}
	target, err := url.Parse("https://" + endpoint.Host + request.Path)
	if err != nil || target.Host != endpoint.Host || target.Fragment != "" {
		return nil, nil, nil, invalid("path %q", request.Path)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	class := c.bounds.class(request.Method, request.Path, request.Body)
	if streamed {
		class = c.bounds.streamClass(maxBytes)
	}
	requestCtx, cancel := context.WithCancelCause(ctx)
	requestCtx, cancelDeadline := context.WithDeadlineCause(requestCtx, time.Now().Add(class.total), context.DeadlineExceeded)
	cancelAll := func(cause error) { cancel(cause); cancelDeadline() }
	headerTimer := time.AfterFunc(class.header, func() { cancel(errHeaderTimeout) })
	var dispatched atomic.Bool
	var once sync.Once
	trace := &httptrace.ClientTrace{
		WroteHeaderField:     func(string, []string) { dispatched.Store(true) },
		WroteHeaders:         func() { dispatched.Store(true) },
		GotFirstResponseByte: func() { once.Do(func() { headerTimer.Stop() }) },
	}
	httpRequest, err := http.NewRequestWithContext(httptrace.WithClientTrace(requestCtx, trace), request.Method, target.String(), bytes.NewReader(request.Body))
	if err != nil {
		headerTimer.Stop()
		cancelAll(context.Canceled)
		return nil, nil, nil, invalid("request: %v", err)
	}
	if request.Body == nil || len(request.Body) == 0 {
		httpRequest.Body, httpRequest.GetBody, httpRequest.ContentLength = http.NoBody, func() (io.ReadCloser, error) { return http.NoBody, nil }, 0
	}
	for name, values := range request.Header {
		httpRequest.Header[name] = append([]string(nil), values...)
	}
	if len(request.Body) > 0 && httpRequest.Header.Get("Content-Type") == "" {
		httpRequest.Header.Set("Content-Type", "application/json")
	}
	// Who is asking (the version handshake): unsigned, as it only chooses between answers the session is
	// entitled to anyway.
	if c.clientHeader != "" {
		httpRequest.Header.Set(handshake.ClientHeader, c.clientHeader)
	}
	if c.featuresHeader != "" {
		httpRequest.Header.Set(handshake.FeaturesHeader, c.featuresHeader)
	}
	response, err := c.client.Do(httpRequest)
	if err != nil {
		headerTimer.Stop()
		cause := context.Cause(requestCtx)
		cancelAll(context.Canceled)
		parentErr := ctx.Err()
		if !dispatched.Load() {
			if parentErr != nil {
				return nil, nil, nil, parentErr
			}
			return nil, nil, nil, fmt.Errorf("%w: %w", nodeclient.ErrNodeUnreachable, err)
		}
		switch {
		case parentErr != nil:
			return nil, nil, nil, afterDispatch(parentErr)
		case cause != nil:
			return nil, nil, nil, afterDispatch(fmt.Errorf("%w: %w", cause, err))
		}
		return nil, nil, nil, afterDispatch(err)
	}
	ex := &exchange{response: response, cancel: cancelAll, stopHeader: headerTimer.Stop, parent: ctx}
	var final *url.URL
	if response.Request != nil {
		final = response.Request.URL
	}
	if err := checkAnswer(endpoint, response.StatusCode, final); err != nil {
		_ = response.Body.Close()
		ex.finish()
		return nil, nil, nil, err
	}
	return ex, endpoint, requestCtx, nil
}

func (c *Client) send(ctx context.Context, request Request) (Response, error) {
	limit := responseCap(request.Method, request.Path)
	maxBytes := request.MaxBytes
	if maxBytes == 0 {
		maxBytes = limit
	}
	ex, _, requestCtx, err := c.start(ctx, request, maxBytes, limit, false)
	if err != nil {
		return Response{}, err
	}
	defer ex.finish()
	body, err := io.ReadAll(io.LimitReader(ex.response.Body, maxBytes+1))
	_ = ex.response.Body.Close()
	if err != nil {
		return Response{}, ex.bodyError(requestCtx, err)
	}
	if int64(len(body)) > maxBytes {
		return Response{}, invalidResponse("an answer over its %d-byte cap", maxBytes)
	}
	return Response{Status: ex.response.StatusCode, Header: ex.response.Header, Body: body, ProtoMajor: ex.response.ProtoMajor}, nil
}

func (c *Client) stream(ctx context.Context, request Request) (StreamResponse, error) {
	maxBytes := request.MaxBytes
	if maxBytes == 0 {
		maxBytes = MaxAttachmentBytes
	}
	ex, _, requestCtx, err := c.start(ctx, request, maxBytes, MaxAttachmentBytes, true)
	if err != nil {
		return StreamResponse{}, err
	}
	body := &cappedBody{exchange: ex, ctx: requestCtx, body: ex.response.Body, remaining: maxBytes, limit: maxBytes}
	idle := c.bounds.idle()
	body.stall = time.AfterFunc(idle, func() { ex.cancel(errStreamStalled) })
	body.idle = idle
	return StreamResponse{Status: ex.response.StatusCode, Header: ex.response.Header, Body: body, ProtoMajor: ex.response.ProtoMajor}, nil
}

// cappedBody reads a streamed answer under its cap; every failure is after dispatch.
type cappedBody struct {
	exchange  *exchange
	ctx       context.Context
	body      io.ReadCloser
	remaining int64
	limit     int64
	closeOnce sync.Once
	err       error
	// stall ends the request when no byte arrived for idle; every read that made progress rearms it.
	stall *time.Timer
	idle  time.Duration
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if int64(len(p)) > b.remaining+1 {
		p = p[:b.remaining+1]
	}
	n, err := b.body.Read(p)
	if n > 0 && b.stall != nil {
		b.stall.Reset(b.idle)
	}
	if int64(n) > b.remaining {
		b.err = invalidResponse("an answer over its %d-byte cap", b.limit)
		return 0, b.err
	}
	b.remaining -= int64(n)
	if err != nil && err != io.EOF {
		b.err = b.exchange.bodyError(b.ctx, err)
		return n, b.err
	}
	return n, err
}

func (b *cappedBody) Close() error {
	var err error
	b.closeOnce.Do(func() {
		if b.stall != nil {
			b.stall.Stop()
		}
		err = b.body.Close()
		b.exchange.finish()
	})
	return err
}
