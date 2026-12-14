package nodetest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
)

// DefaultHost is the fake Node's address as the client sees it (the vectors' audience).
const DefaultHost = "node.example.ts.net:8443"

// ErrUnreachable is the cause inside the *net.OpError a refused request returns: a dial failure, so a
// transport classifies it as "nothing was sent".
var ErrUnreachable = errors.New("nodetest: node unreachable")

// Config configures a Node.
type Config struct {
	// Host is host:port as the client addresses it (DefaultHost when empty). The Node's certificate is
	// for its host; Dialer reaches the listener whatever address is dialled.
	Host string
	// Clock times held delta reads and the signed request's freshness (a NewClock(Epoch) when nil).
	Clock nodeclient.Clock
	// Verify, when set, makes the Node check every request's signed header as sessionauth's middleware
	// does: the signature against the custody key, the binding, the body digest, freshness, and one
	// strictly rising sequence per client (node-sequence-consumed/-rejected). Nil records the header only.
	Verify *Verification
}

// Verification is the session the Node accepts (sessionauth.LocalVerifierConfig plus the client's key).
type Verification struct {
	NodeAccountID string
	NodeID        string
	Audience      string
	// PublicKey is the client's uncompressed P-256 key (Custody.PublicKey).
	PublicKey []byte
	// MaxIssuedAge bounds issuedAt around the Node's clock (5 minutes when zero, as the Node).
	MaxIssuedAge time.Duration
}

// Arrival is one request as it reached (or, Reached false, was refused before) the Node.
type Arrival struct {
	Method, Path string
	// Sequence and BodySHA256 are the signed header's ("" without one); Header is the header as sent.
	Sequence   string
	BodySHA256 string
	Header     string
	Body       []byte
	Reached    bool
	// Replay: the exact signed request (client, sequence, transcript digest) arrived before.
	Replay bool
}

// Request is the arrival's "<METHOD> <path>" with the vectors' suffixes: " (unreachable)" when refused
// before dispatch, " (replay)" for an exact re-send.
func (a Arrival) Request() string {
	route := a.Method + " " + a.Path
	switch {
	case !a.Reached:
		return route + " (unreachable)"
	case a.Replay:
		return route + " (replay)"
	}
	return route
}

// Node is a scripted Sync Node over httptest's TLS server with HTTP/2 (the port of the Swift
// FakeNodeMailServer, served over real HTTPS). Lane scripts (Script) answer requests in order before
// anything else; otherwise the Node routes the mail-mode, mutation, search, user-record and
// scheduled-job routes over its in-memory state, with the Swift fake's failure knobs.
type Node struct {
	t      testing.TB
	server *httptest.Server
	host   string
	clock  nodeclient.Clock
	verify *Verification
	roots  *x509.CertPool

	mu         sync.Mutex
	closed     bool
	transports []*http.Transport
	misuse     []string

	// recording
	arrivals []Arrival
	seen     map[string]bool // client|sequence|digest of signed requests that reached the Node
	// session verification
	lastSequence map[string]sequenceCursor
	// clockOffset is how far the Node's own clock is from the shared one (SetClockOffset): its signed-request
	// freshness and the Date of its answers read clock.Now()+clockOffset.
	clockOffset time.Duration

	// scripting
	script         []Answer
	scriptDefault  *Answer
	failures       map[string][]Answer
	beforeDispatch map[string]int
	gates          map[string]*Gate
	healthy        bool

	mail      mailState
	mutations mutationState
	records   recordState
	uploads   uploadState
}

type sequenceCursor struct {
	last   uint64
	digest [32]byte
}

// New starts a Node; t's cleanup closes it.
func New(t testing.TB, config Config) *Node {
	t.Helper()
	host := config.Host
	if host == "" {
		host = DefaultHost
	}
	clock := config.Clock
	if clock == nil {
		clock = NewClock(Epoch)
	}
	hostname, _, err := net.SplitHostPort(host)
	if err != nil {
		t.Fatalf("nodetest: host %q: %v", host, err)
	}
	certificate, roots, err := selfSigned(hostname)
	if err != nil {
		t.Fatalf("nodetest: certificate: %v", err)
	}
	node := &Node{t: t, host: host, clock: clock, verify: config.Verify, roots: roots, healthy: true,
		seen: map[string]bool{}, lastSequence: map[string]sequenceCursor{}, failures: map[string][]Answer{},
		beforeDispatch: map[string]int{}, gates: map[string]*Gate{}}
	node.mail.init()
	node.mutations.init()
	node.records.init()
	node.uploads.init()
	server := httptest.NewUnstartedServer(http.HandlerFunc(node.serve))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	node.server = server
	t.Cleanup(node.Close)
	return node
}

// Close stops the server and every client transport the Node made. It reports scripting misuse (an
// unreachable answer that reached the server) as a test error.
func (n *Node) Close() {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return
	}
	n.closed = true
	transports, misuse := n.transports, n.misuse
	n.mu.Unlock()
	n.mail.wake()
	for _, gate := range n.openGates() {
		gate.Release()
	}
	for _, transport := range transports {
		transport.CloseIdleConnections()
	}
	n.server.Close()
	for _, message := range misuse {
		n.t.Errorf("nodetest: %s", message)
	}
}

func (n *Node) openGates() []*Gate {
	n.mu.Lock()
	defer n.mu.Unlock()
	gates := make([]*Gate, 0, len(n.gates))
	for _, gate := range n.gates {
		gates = append(gates, gate)
	}
	return gates
}

// URL is https://host:port.
func (n *Node) URL() string { return "https://" + n.host }

// Host is host:port, the signed requests' audience.
func (n *Node) Host() string { return n.host }

// RootCAs trusts the Node's certificate.
func (n *Node) RootCAs() *x509.CertPool { return n.roots }

// Dialer reaches the Node's listener whatever address is dialled; it refuses while the Node is unhealthy.
func (n *Node) Dialer() nodeclient.Dialer { return nodeDialer{node: n} }

type nodeDialer struct{ node *Node }

func (d nodeDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	d.node.mu.Lock()
	healthy := d.node.healthy && !d.node.closed
	d.node.mu.Unlock()
	if !healthy {
		return nil, &net.OpError{Op: "dial", Net: network, Err: ErrUnreachable}
	}
	var dialer net.Dialer
	return dialer.DialContext(ctx, "tcp", d.node.server.Listener.Addr().String())
}

// Transport is an HTTP/2 transport to the Node (TLS 1.2 minimum, the Node's roots, Dialer), wrapped so
// pre-dispatch refusals happen (WrapTransport). Close closes it.
func (n *Node) Transport() http.RoundTripper {
	transport := &http.Transport{
		DialContext:       n.Dialer().DialContext,
		TLSClientConfig:   &tls.Config{RootCAs: n.roots, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true,
	}
	n.mu.Lock()
	n.transports = append(n.transports, transport)
	n.mu.Unlock()
	return n.WrapTransport(transport)
}

// Client is an http.Client over Transport that follows no redirect.
func (n *Node) Client() *http.Client {
	return &http.Client{Transport: n.Transport(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// WrapTransport puts the Node's pre-dispatch refusals in front of base: while the Node is unhealthy, when
// the script's next answer is {fail: unreachable}, and for FailBeforeDispatch prefixes, the request is
// recorded as not reached and fails as a dial error (*net.OpError wrapping ErrUnreachable) without being
// sent. A transport under test installs it over its own http.Transport (which dials through Dialer).
func (n *Node) WrapTransport(base http.RoundTripper) http.RoundTripper {
	return roundTripper{node: n, base: base}
}

type roundTripper struct {
	node *Node
	base http.RoundTripper
}

func (rt roundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if rt.node.refuseBeforeDispatch(request) {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: ErrUnreachable}
	}
	return rt.base.RoundTrip(request)
}

func (n *Node) refuseBeforeDispatch(request *http.Request) bool {
	path := request.URL.RequestURI()
	n.mu.Lock()
	defer n.mu.Unlock()
	refuse := !n.healthy || n.closed
	if !refuse && len(n.script) > 0 && n.script[0].Fail == FailUnreachable {
		n.script = n.script[1:]
		refuse = true
	}
	if !refuse {
		for prefix, count := range n.beforeDispatch {
			if count > 0 && strings.HasPrefix(request.URL.Path, prefix) {
				n.beforeDispatch[prefix] = count - 1
				refuse = true
				break
			}
		}
	}
	if !refuse {
		return false
	}
	var body []byte
	if request.GetBody != nil {
		if reader, err := request.GetBody(); err == nil {
			body, _ = io.ReadAll(reader)
			_ = reader.Close()
		}
	}
	arrival := Arrival{Method: request.Method, Path: path, Header: request.Header.Get(SignedRequestHeader), Body: body}
	if signed, err := DecodeSignedRequestHeader(arrival.Header); err == nil {
		arrival.Sequence, arrival.BodySHA256 = strconv.FormatUint(signed.Sequence, 10), b64(signed.BodySHA256[:])
	}
	n.arrivals = append(n.arrivals, arrival)
	return true
}

// SetHealthy: while false every request is refused before it is sent (as a TLS session to an unreachable
// Node), and turning it off drops the open connections.
func (n *Node) SetHealthy(value bool) {
	n.mu.Lock()
	n.healthy = value
	transports := append([]*http.Transport(nil), n.transports...)
	n.mu.Unlock()
	if !value {
		for _, transport := range transports {
			transport.CloseIdleConnections()
		}
		n.server.CloseClientConnections()
	}
}

// Healthy reports SetHealthy's value.
func (n *Node) Healthy() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.healthy
}

// Arrivals is every request so far, in order.
func (n *Node) Arrivals() []Arrival {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]Arrival(nil), n.arrivals...)
}

// Requests is Arrivals as "<METHOD> <path>" strings with their suffixes.
func (n *Node) Requests() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]string, len(n.arrivals))
	for index, arrival := range n.arrivals {
		out[index] = arrival.Request()
	}
	return out
}

// ClearRequests forgets the recorded arrivals (replay detection keeps its memory).
func (n *Node) ClearRequests() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.arrivals = nil
}

// Count is the number of reached requests whose path starts with prefix.
func (n *Node) Count(prefix string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, arrival := range n.arrivals {
		if arrival.Reached && strings.HasPrefix(arrival.Path, prefix) {
			count++
		}
	}
	return count
}

// Script queues answers for the next requests, in order, ahead of the Node's routes (lane-v1's wire).
// Once the queue is empty the routes answer again.
func (n *Node) Script(answers ...Answer) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.script = append(n.script, answers...)
}

// ScriptDefault answers every request with answer once the script is used up (and, with Verify, the
// signed request passed), instead of the routes (lane-v1's wire: 200 with body {}); nil gives the routes
// back.
func (n *Node) ScriptDefault(answer *Answer) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.scriptDefault = answer
}

// ScriptLeft is the number of scripted answers not yet used.
func (n *Node) ScriptLeft() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.script)
}

// FailRoute answers the next times requests whose path starts with prefix with answer.
func (n *Node) FailRoute(prefix string, answer Answer, times int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for range times {
		n.failures[prefix] = append(n.failures[prefix], answer)
	}
}

// StopFailing drops prefix's queued failures.
func (n *Node) StopFailing(prefix string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.failures, prefix)
}

// FailBeforeDispatch refuses the next times requests whose path starts with prefix before they are sent.
func (n *Node) FailBeforeDispatch(prefix string, times int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.beforeDispatch[prefix] += times
}

// Hold suspends the next request whose path starts with prefix until the gate is released (or the
// request's context ends).
func (n *Node) Hold(prefix string) *Gate {
	gate := newGate()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.gates[prefix] = gate
	return gate
}

// HoldDeciding is Hold for a request the Node still decides after release even if the client went away meanwhile
// (SetHealthy(false) drops the connection): its answer is lost, as FakeNodeMailServer's held mutation's is.
// Finished is closed once the Node has decided it.
func (n *Node) HoldDeciding(prefix string) *Gate {
	gate := n.Hold(prefix)
	gate.deciding = true
	return gate
}

// Gate is a held request.
type Gate struct {
	arrived, released, finished chan struct{}
	arriveOnce                  sync.Once
	releaseOnce                 sync.Once
	finishOnce                  sync.Once
	deciding                    bool
}

func newGate() *Gate {
	return &Gate{arrived: make(chan struct{}), released: make(chan struct{}), finished: make(chan struct{})}
}

// Finished is closed once the held request's handler returned (HoldDeciding: the Node decided it).
func (g *Gate) Finished() <-chan struct{} { return g.finished }

func (g *Gate) finish() { g.finishOnce.Do(func() { close(g.finished) }) }

// Arrived is closed once the held request reached the Node.
func (g *Gate) Arrived() <-chan struct{} { return g.arrived }

// Release lets the held request go on.
func (g *Gate) Release() { g.releaseOnce.Do(func() { close(g.released) }) }

func (g *Gate) arrive(ctx context.Context) error {
	g.arriveOnce.Do(func() { close(g.arrived) })
	if g.deciding {
		<-g.released
		return nil
	}
	select {
	case <-g.released:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetClockOffset moves the Node's clock offset from the client's (the shared Clock): a device whose clock is wrong
// by -offset. The Node's freshness check and the Date of every answer follow it (ENG-4).
func (n *Node) SetClockOffset(offset time.Duration) {
	n.mu.Lock()
	n.clockOffset = offset
	n.mu.Unlock()
}

// now is the Node's own clock.
func (n *Node) now() time.Time {
	n.mu.Lock()
	offset := n.clockOffset
	n.mu.Unlock()
	return n.clock.Now().Add(offset)
}

// serve is the Node: record, hold, script, verify, fail, route.
func (n *Node) serve(writer http.ResponseWriter, request *http.Request) {
	// Like net/http's own, but on the Node's clock: the client reads a wrong device clock from it.
	writer.Header().Set("Date", n.now().UTC().Format(http.TimeFormat))
	body, err := io.ReadAll(io.LimitReader(request.Body, 64<<20))
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	path := request.URL.RequestURI()
	header := request.Header.Get(SignedRequestHeader)
	signed, signedErr := DecodeSignedRequestHeader(header)
	arrival := Arrival{Method: request.Method, Path: path, Header: header, Body: body, Reached: true}
	var replayKey string
	if signedErr == nil {
		arrival.Sequence, arrival.BodySHA256 = strconv.FormatUint(signed.Sequence, 10), b64(signed.BodySHA256[:])
		digest := RequestDigest(signed)
		replayKey = signed.ClientID + "|" + arrival.Sequence + "|" + b64(digest[:])
	}

	n.mu.Lock()
	if replayKey != "" {
		arrival.Replay = n.seen[replayKey]
		n.seen[replayKey] = true
	}
	n.arrivals = append(n.arrivals, arrival)
	var gate *Gate
	for prefix, candidate := range n.gates {
		if strings.HasPrefix(request.URL.Path, prefix) {
			gate = candidate
			delete(n.gates, prefix)
			break
		}
	}
	n.mu.Unlock()
	if gate != nil {
		defer gate.finish()
		if gate.arrive(request.Context()) != nil {
			panic(http.ErrAbortHandler)
		}
	}

	n.mu.Lock()
	if len(n.script) > 0 {
		answer := n.script[0]
		n.script = n.script[1:]
		if answer.Fail == FailUnreachable {
			n.misuse = append(n.misuse, "a scripted {fail: unreachable} reached the server: install WrapTransport over the client's transport")
		}
		n.mu.Unlock()
		n.writeAnswer(writer, answer, body)
		return
	}
	n.mu.Unlock()

	if n.verify != nil {
		if !n.verifySigned(writer, request, header, body) {
			return
		}
	}
	n.mu.Lock()
	fallback := n.scriptDefault
	n.mu.Unlock()
	if fallback != nil {
		n.writeAnswer(writer, *fallback, body)
		return
	}

	n.mu.Lock()
	var failure *Answer
	keys := make([]string, 0, len(n.failures))
	for prefix := range n.failures {
		keys = append(keys, prefix)
	}
	sort.Strings(keys)
	for _, prefix := range keys {
		if queue := n.failures[prefix]; strings.HasPrefix(request.URL.Path, prefix) && len(queue) > 0 {
			answer := queue[0]
			failure = &answer
			if len(queue) == 1 {
				delete(n.failures, prefix)
			} else {
				n.failures[prefix] = queue[1:]
			}
			break
		}
	}
	n.mu.Unlock()
	if failure != nil {
		n.writeAnswer(writer, *failure, body)
		return
	}
	n.route(writer, request, body)
}

// verifySigned is sessionauth's middleware over Verification; false when it answered.
func (n *Node) verifySigned(writer http.ResponseWriter, request *http.Request, header string, body []byte) bool {
	reject := func(category string, status int) bool {
		writeSessionProblem(writer, category, status, 0)
		return false
	}
	signed, err := DecodeSignedRequestHeader(header)
	v := n.verify
	if err != nil || signed.AccountID != v.NodeAccountID || signed.NodeID != v.NodeID || signed.Audience != v.Audience ||
		signed.Method != request.Method || signed.Path != request.URL.RequestURI() || sha256.Sum256(body) != signed.BodySHA256 ||
		signed.ClientID == signed.NodeID || !account.VerifyP256Signature(v.PublicKey, RequestTranscript(signed), signed.Signature) {
		return reject("node-auth-rejected", http.StatusUnauthorized)
	}
	digest := RequestDigest(signed)
	stream := signed.ClientID + "|" + strconv.FormatUint(signed.TrustEpoch, 10)
	maxAge := v.MaxIssuedAge
	if maxAge <= 0 || maxAge > 5*time.Minute {
		maxAge = 5 * time.Minute
	}
	now := n.now().UTC().Truncate(time.Second)
	n.mu.Lock()
	cursor, has := n.lastSequence[stream]
	if signed.IssuedAt.Before(now.Add(-maxAge)) || signed.IssuedAt.After(now.Add(maxAge)) {
		n.mu.Unlock()
		if has && cursor.last == signed.Sequence && cursor.digest == digest {
			return reject("node-sequence-consumed", http.StatusConflict)
		}
		return reject("node-auth-rejected", http.StatusUnauthorized)
	}
	if has && cursor.last == signed.Sequence && cursor.digest == digest {
		n.mu.Unlock()
		return reject("node-sequence-consumed", http.StatusConflict)
	}
	if has && signed.Sequence <= cursor.last {
		n.mu.Unlock()
		writeSessionProblem(writer, "node-sequence-rejected", http.StatusConflict, cursor.last)
		return false
	}
	n.lastSequence[stream] = sequenceCursor{last: signed.Sequence, digest: digest}
	n.mu.Unlock()
	return true
}

// LastSequence is the last sequence the Node consumed for client under trust epoch 1 (Verify only).
func (n *Node) LastSequence(clientID string, trustEpoch uint64) (uint64, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	cursor, ok := n.lastSequence[clientID+"|"+strconv.FormatUint(trustEpoch, 10)]
	return cursor.last, ok
}

func (n *Node) route(writer http.ResponseWriter, request *http.Request, body []byte) {
	path := request.URL.Path
	if request.URL.RawQuery != "" {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	switch {
	case path == "/v1/status":
		n.serveStatus(writer, request)
	case path == "/v1/capabilities":
		n.serveCapabilities(writer, request)
	case strings.HasPrefix(path, "/v1/mail/"):
		n.serveMail(writer, request, body)
	case path == "/v1/mutations":
		n.serveMutation(writer, request, body)
	case strings.HasPrefix(path, "/v1/drafts/"):
		n.serveDraftState(writer, request)
	case path == "/v1/search":
		n.serveSearch(writer, request, body)
	case strings.HasPrefix(path, "/v1/user-records/"):
		n.serveUserRecords(writer, request, body)
	case path == "/v1/scheduled-jobs/read":
		n.serveScheduledJobs(writer, request, body)
	case path == "/v1/bulk-mail-jobs/read":
		n.serveBulkMailJob(writer, request, body)
	case path == "/v1/draft-uploads/read":
		n.serveDraftUpload(writer, request, body, false)
	case path == "/v1/draft-uploads/chunk":
		n.serveDraftUpload(writer, request, body, true)
	default:
		writeStatus(writer, http.StatusNotFound, nil, nil)
	}
}

func requireMethod(writer http.ResponseWriter, request *http.Request, method string) bool {
	if request.Method != method {
		writer.Header().Set("Allow", method)
		writeProblem(writer, ProblemInvalidRequest, "")
		return false
	}
	return true
}

func writeJSON(writer http.ResponseWriter, raw []byte) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(raw)
}

func writeStatus(writer http.ResponseWriter, status int, header map[string]string, body []byte) {
	for key, value := range header {
		writer.Header().Set(key, value)
	}
	writer.WriteHeader(status)
	_, _ = writer.Write(body)
}

func writeProblem(writer http.ResponseWriter, category, reason string) {
	writer.Header().Set("Content-Type", "application/problem+json")
	writer.WriteHeader(ProblemStatus(category))
	_, _ = writer.Write(encodeProblem(category, reason))
}

func writeSessionProblem(writer http.ResponseWriter, category string, status int, last uint64) {
	writer.Header().Set("Content-Type", "application/problem+json")
	if last > 0 {
		writer.Header().Set(LastSequenceHeader, strconv.FormatUint(last, 10))
	}
	writer.WriteHeader(status)
	if category == "about-blank" {
		_, _ = writer.Write([]byte(`{"type":"about:blank","status":` + strconv.Itoa(status) + `}`))
		return
	}
	_, _ = writer.Write(sessionProblem(category, status))
}

// Failure is a scripted transport failure.
type Failure string

const (
	// FailAfterDispatch: the request reaches the Node and its answer is lost (the stream is reset).
	FailAfterDispatch Failure = "afterDispatch"
	// FailUnreachable: the request never leaves the device (WrapTransport refuses it).
	FailUnreachable Failure = "unreachable"
)

// Answer is one scripted answer (lane-v1's wire vocabulary; ParseAnswer reads it from a fixture).
type Answer struct {
	Status int
	Body   []byte
	Header map[string]string
	// MutationState answers a mutation result for the request's own idempotency key.
	MutationState string
	// SessionProblem is a middleware problem document (node-sequence-consumed, node-sequence-rejected,
	// node-auth-rejected, node-request-too-large, node-sequence-unavailable, about-blank); LastSequence
	// goes in Plainpost-Node-Last-Sequence.
	SessionProblem string
	LastSequence   uint64
	// MalformedMutation answers 200 with a body that is not a mutation result.
	MalformedMutation bool
	Fail              Failure
}

// ProblemAnswer is a node-sync problem with its HTTP status.
func ProblemAnswer(category, reason string) Answer {
	return Answer{Status: ProblemStatus(category), Body: encodeProblem(category, reason),
		Header: map[string]string{"Content-Type": "application/problem+json"}}
}

// sessionProblemStatus is each middleware problem's status.
func sessionProblemStatus(name string) (int, bool) {
	switch name {
	case "node-sequence-consumed", "node-sequence-rejected":
		return http.StatusConflict, true
	case "node-auth-rejected":
		return http.StatusUnauthorized, true
	case "node-request-too-large":
		return http.StatusRequestEntityTooLarge, true
	case "node-sequence-unavailable", "about-blank":
		return http.StatusServiceUnavailable, true
	}
	return 0, false
}

// ParseAnswer reads one answer of lane-v1's script vocabulary: {status, body?, headers?},
// {mutationState}, {problem, lastSequence?, status?}, {malformedMutation}, {fail}. An unknown member or
// value is an error (a reader refuses vocabulary it doesn't know).
func ParseAnswer(raw json.RawMessage) (Answer, error) {
	var w struct {
		Status            *int              `json:"status"`
		Body              *string           `json:"body"`
		Headers           map[string]string `json:"headers"`
		MutationState     string            `json:"mutationState"`
		Problem           string            `json:"problem"`
		LastSequence      uint64            `json:"lastSequence"`
		MalformedMutation bool              `json:"malformedMutation"`
		Fail              string            `json:"fail"`
	}
	if err := decodeStrict(raw, &w); err != nil {
		return Answer{}, fmt.Errorf("nodetest: answer %s: %w", raw, err)
	}
	switch {
	case w.Fail != "":
		if w.Fail != string(FailAfterDispatch) && w.Fail != string(FailUnreachable) {
			return Answer{}, fmt.Errorf("nodetest: unknown failure %q", w.Fail)
		}
		return Answer{Fail: Failure(w.Fail)}, nil
	case w.Problem != "":
		status, known := sessionProblemStatus(w.Problem)
		if w.Status != nil {
			status = *w.Status
		} else if !known {
			return Answer{}, fmt.Errorf("nodetest: problem %q needs a status", w.Problem)
		}
		return Answer{Status: status, SessionProblem: w.Problem, LastSequence: w.LastSequence}, nil
	case w.MutationState != "":
		return Answer{MutationState: w.MutationState}, nil
	case w.MalformedMutation:
		return Answer{MalformedMutation: true}, nil
	case w.Status != nil:
		answer := Answer{Status: *w.Status, Header: w.Headers}
		if w.Body != nil {
			answer.Body = []byte(*w.Body)
		}
		return answer, nil
	}
	return Answer{}, fmt.Errorf("nodetest: answer %s names no kind", raw)
}

func (n *Node) writeAnswer(writer http.ResponseWriter, answer Answer, body []byte) {
	switch {
	case answer.Fail != "":
		// Reached the Node, answer lost: reset the stream. (An unreachable answer here is misuse, noted.)
		panic(http.ErrAbortHandler)
	case answer.SessionProblem != "":
		writeSessionProblem(writer, answer.SessionProblem, answer.Status, answer.LastSequence)
	case answer.MutationState != "":
		key := "unknown"
		if operation, _, err := decodeMutationBody(body); err == nil {
			key = operation.IdempotencyKey
		}
		writeJSON(writer, encodeMutationResult(key, answer.MutationState))
	case answer.MalformedMutation:
		writeStatus(writer, http.StatusOK, map[string]string{"Content-Type": "application/json"}, []byte("not json"))
	default:
		status := answer.Status
		if status == 0 {
			status = http.StatusOK
		}
		writeStatus(writer, status, answer.Header, answer.Body)
	}
}

// selfSigned makes a CA and a leaf for hostname (and 127.0.0.1).
func selfSigned(hostname string) (tls.Certificate, *x509.CertPool, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	notBefore := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	notAfter := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "nodetest CA"},
		NotBefore: notBefore, NotAfter: notAfter, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leafTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: hostname},
		NotBefore: notBefore, NotAfter: notAfter, DNSNames: []string{hostname}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return tls.Certificate{Certificate: [][]byte{leafDER, caDER}, PrivateKey: leafKey}, roots, nil
}

// readJSONBody refuses a non-JSON or oversized body as the Node does (invalid_request).
func readJSON(writer http.ResponseWriter, body []byte, v any) bool {
	if len(bytes.TrimSpace(body)) == 0 || decodeStrict(body, v) != nil {
		writeProblem(writer, ProblemInvalidRequest, "")
		return false
	}
	return true
}
