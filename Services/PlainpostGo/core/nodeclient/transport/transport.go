// Package transport is the core's HTTPS client to the Sync Node (phase 6 plan, decision 3): Go
// net/http with every check Swift's NodeTLSClient and URLSessionNodeHTTPTransport make, so the
// session lane (core/nodeclient/session) can put signed requests on the wire itself. It signs and
// sequences nothing: the lane hands it a request with its Plainpost-Signed-Request header.
//
// Checks (NodeTLSClient.swift): https only, and the response's scheme, host and explicit port equal
// the request's; redirects are never followed (CheckRedirect → ErrUseLastResponse) and a 3xx answer is
// refused; methods GET, POST, PUT, DELETE; the per-route response caps (1 MiB, 8 MiB for the trust
// chain, recovery chain, data export and calendar window; 50 MiB for a stream); a request body of at
// most 1 MiB; TLS 1.2 minimum (URLSession's; the Node demands 1.3 itself); dial and TLS handshake
// within 15 s; HTTP/2 (ForceAttemptHTTP2, because a custom dialer and TLS config otherwise turn it
// off; URLSession negotiates h2 and the lane relies on its lower-cased header names).
//
// Timeout classes (URLSessionNodeHTTPTransport): a request's headers within 20 s and the whole request
// within 25 s; a held long-poll (POST /v1/mail/deltas with waitMilliseconds, GET
// /v1/trust/join-offers/…?waitMilliseconds=…) its wait plus 10 s, derived from the signed request
// itself so a replay keeps the same allowance; a draft upload or held draft piece 120 s.
//
// Errors say what reached the Node, which is what the lane settles by:
//   - nothing was sent (a dial, DNS or TLS failure, or a refusal before the request's headers were
//     written): wraps nodeclient.ErrNodeUnreachable;
//   - the request was refused before sending (a bad endpoint, method, cap or body): wraps
//     nodeclient.ErrInvalidValue;
//   - cancelled before anything was written: the context's error alone;
//   - anything after the headers were written (a lost answer, a timeout, a cancel, a failed check on
//     the answer): wraps nodeclient.ErrTransportFailureAfterDispatch (and the cause: the context's
//     error, or nodeclient.ErrInvalidResponse for a failed check).
package transport

import (
	"context"
	"crypto/x509"
	"io"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
)

// The caps and timeouts (NodeTLSClient, NodeSessionLimits, URLSessionNodeHTTPTransport).
const (
	MaxResponseBytes      = 1 << 20  // NodeTLSClient.maximumResponseBytes
	MaxLargeResponseBytes = 8 << 20  // the trust chain, recovery chain, data export and calendar window
	MaxAttachmentBytes    = 50 << 20 // NodeTLSClient.maximumAttachmentResponseBytes (a stream)
	MaxRequestBodyBytes   = 1 << 20  // NodeSessionLimits.maximumRequestBodyBytes

	HeaderTimeout   = 20 * time.Second  // timeoutIntervalForRequest
	RequestTimeout  = 25 * time.Second  // timeoutIntervalForResource
	LongPollExtra   = 10 * time.Second  // a long-poll's wait plus this
	TransferTimeout = 120 * time.Second // NodeTLSClient.transferTimeout
	DialTimeout     = 15 * time.Second  // dial and TLS handshake (A6's handover finding)

	// A streamed answer (an attachment) is bounded by progress: it ends when no byte arrives for StreamIdleTimeout,
	// and in any case after the time its cap takes at StreamMinimumRate. The whole-request limit of an ordinary
	// call would need 16.8 Mbit/s sustained for 50 MiB, more than a self-hosted Node's upstream often has (MR-5).
	StreamIdleTimeout = 30 * time.Second
	StreamMinimumRate = 32 << 10 // bytes a second
)

// Config builds a Client.
type Config struct {
	// Dialer dials the Node (nil: core/provider's nosigpipe dialer with DialTimeout). P6-x1 may give
	// iOS a Network.Dial host port behind it; nodetest's Node returns one that reaches its listener.
	Dialer nodeclient.Dialer
	// RootCAs trusts the Node's certificate (nil: the system roots, as NodeTLSClient pins nothing).
	RootCAs *x509.CertPool
	// Wrap, when set, wraps the http.Transport (tests: nodetest.Node.WrapTransport refuses requests
	// before dispatch as a dial error).
	Wrap func(http.RoundTripper) http.RoundTripper
	// Client is who every request says is asking (the version handshake's Plainpost-Client and
	// Plainpost-Features): nil is this core with no app version (nodeclient.HandshakeClient("")); the host's
	// lane names its app's version, and a test names another client, or none (the zero value sends no header).
	Client *handshake.Client
}

// Request is one request to put on the wire.
type Request struct {
	// Endpoint is https://host:port (custody's).
	Endpoint string
	Method   string
	// Path is the request URI as signed: path and query.
	Path   string
	Body   []byte
	Header http.Header
	// MaxBytes caps the answer's body: 0 is the route's cap (ResponseCap; MaxAttachmentBytes for a
	// Stream); a larger one than that is refused (ErrInvalidValue).
	MaxBytes int64
}

// Response is a buffered answer.
type Response struct {
	Status     int
	Header     http.Header
	Body       []byte
	ProtoMajor int
}

// StreamResponse is an answer's head; Body reads its body, failing (with ErrTransportFailureAfterDispatch
// and ErrInvalidResponse) past the cap. The caller closes Body.
type StreamResponse struct {
	Status     int
	Header     http.Header
	Body       io.ReadCloser
	ProtoMajor int
}

// ResponseCap is the route's buffered answer cap (NodeTLSClient.maximumBufferedResponseBytes).
func ResponseCap(method, path string) int64 { return responseCap(method, path) }

// Timeout is the request's whole-request limit: a long-poll's wait plus LongPollExtra, TransferTimeout
// for a draft upload or held draft piece, else RequestTimeout.
func Timeout(method, path string, body []byte) time.Duration {
	return defaultBounds.class(method, path, body).total
}

// Client is the Node HTTPS client; safe for concurrent use.
type Client struct {
	transport *http.Transport
	client    *http.Client
	bounds    bounds
	// clientHeader and featuresHeader are the handshake's request headers; an empty one is not sent.
	clientHeader, featuresHeader string
}

// New builds a client.
func New(config Config) *Client { return newClient(config, defaultBounds) }

// CloseIdleConnections drops the idle connections (a lane closing, the Node unreachable).
func (c *Client) CloseIdleConnections() { c.transport.CloseIdleConnections() }

// Send puts request on the wire and buffers the answer under its cap.
func (c *Client) Send(ctx context.Context, request Request) (Response, error) {
	return c.send(ctx, request)
}

// Stream puts request on the wire and answers once the head arrives (the lane commits the sequence
// before the body is read).
func (c *Client) Stream(ctx context.Context, request Request) (StreamResponse, error) {
	return c.stream(ctx, request)
}
