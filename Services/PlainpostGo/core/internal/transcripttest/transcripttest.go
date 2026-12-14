// Package transcripttest records and replays the HTTP transcripts of the calendar
// provider clients (P7-v4): Protocol/provider-fixtures/fixtures/caldav-transcripts-v1.json
// and google-calendar-transcripts-v1.json.
//
// Capture (PLAINPOST_VECTOR_CAPTURE=1, read by the callers' tests, never here) wraps a
// test fake in a Recorder: a handler for an httptest CalDAV server, or a RoundTripper
// for Google's fixed endpoints. Every request the real client sends and every answer
// the fake gives is kept, then scrubbed: the loopback origin becomes {{origin}} and
// each synthetic credential its placeholder, so a fixture holds no token, password or
// test host. Replay serves the scrubbed exchanges in order and requires each request
// the client sends to be the recorded one, after expanding the placeholders again.
package transcripttest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

// Request is one recorded request. Target is the request URI (path and query) for a
// server transcript and the full URL for a transport transcript. Headers holds only
// the headers the family names (Recorder.RequestHeaders).
type Request struct {
	Method  string            `json:"method"`
	Target  string            `json:"target"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
}

// Response is one recorded answer: exactly the status, headers and body the fake set.
type Response struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
}

// Exchange is one request and its answer.
type Exchange struct {
	Request  Request  `json:"request"`
	Response Response `json:"response"`
}

// Scrubber swaps live values (the test server's origin, synthetic credentials) for
// placeholders and back. Longer values are replaced first.
type Scrubber struct{ pairs [][2]string }

// NewScrubber takes live value → placeholder pairs.
func NewScrubber(pairs map[string]string) *Scrubber {
	s := &Scrubber{}
	for live, placeholder := range pairs {
		if live != "" {
			s.pairs = append(s.pairs, [2]string{live, placeholder})
		}
	}
	sort.Slice(s.pairs, func(i, j int) bool {
		if len(s.pairs[i][0]) != len(s.pairs[j][0]) {
			return len(s.pairs[i][0]) > len(s.pairs[j][0])
		}
		return s.pairs[i][0] < s.pairs[j][0]
	})
	return s
}

// Scrub replaces every live value with its placeholder.
func (s *Scrubber) Scrub(v string) string {
	for _, p := range s.pairs {
		v = strings.ReplaceAll(v, p[0], p[1])
	}
	return v
}

// Expand replaces every placeholder with its live value.
func (s *Scrubber) Expand(v string) string {
	for _, p := range s.pairs {
		v = strings.ReplaceAll(v, p[1], p[0])
	}
	return v
}

// Leaks names the live values still present in data.
func (s *Scrubber) Leaks(data string) []string {
	var found []string
	for _, p := range s.pairs {
		if strings.Contains(data, p[0]) {
			found = append(found, p[1])
		}
	}
	return found
}

func pickHeaders(h http.Header, names []string, scrub func(string) string) map[string]string {
	out := map[string]string{}
	for _, name := range names {
		if values := h.Values(name); len(values) > 0 {
			out[http.CanonicalHeaderKey(name)] = scrub(strings.Join(values, ", "))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func allHeaders(h http.Header, scrub func(string) string) map[string]string {
	names := make([]string, 0, len(h))
	for name := range h {
		names = append(names, name)
	}
	return pickHeaders(h, names, scrub)
}

func readBody(r io.ReadCloser) []byte {
	if r == nil {
		return nil
	}
	data, _ := io.ReadAll(r)
	r.Close()
	return data
}

// Recorder keeps the exchanges between a client and a fake.
type Recorder struct {
	Scrubber       *Scrubber
	RequestHeaders []string
	mu             sync.Mutex
	exchanges      []Exchange
}

// Exchanges returns what was recorded, scrubbed.
func (r *Recorder) Exchanges() []Exchange {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Exchange(nil), r.exchanges...)
}

func (r *Recorder) request(req *http.Request, body []byte, target string) Request {
	s := r.Scrubber.Scrub
	return Request{Method: req.Method, Target: s(target), Headers: pickHeaders(req.Header, r.RequestHeaders, s), Body: s(string(body))}
}

type capture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *capture) Header() http.Header         { return c.header }
func (c *capture) Write(b []byte) (int, error) { return c.body.Write(b) }
func (c *capture) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

// Handler wraps a fake server handler. The fake's answer is captured whole and then
// written to the client unchanged.
func (r *Recorder) Handler(fake http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		body := readBody(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		c := &capture{header: http.Header{}}
		fake(c, req)
		if c.status == 0 {
			c.status = 200
		}
		r.mu.Lock()
		r.exchanges = append(r.exchanges, Exchange{Request: r.request(req, body, req.URL.RequestURI()), Response: Response{Status: c.status, Headers: allHeaders(c.header, r.Scrubber.Scrub), Body: r.Scrubber.Scrub(c.body.String())}})
		r.mu.Unlock()
		for k, v := range c.header {
			w.Header()[k] = v
		}
		w.WriteHeader(c.status)
		w.Write(c.body.Bytes())
	}
}

// RoundTripFunc is a fake transport.
type RoundTripFunc func(*http.Request) (*http.Response, error)

func (f RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Transport wraps a fake transport. A fake that fails the round trip is not
// recordable: transcripts hold answers only.
func (r *Recorder) Transport(t testing.TB, fake RoundTripFunc) http.RoundTripper {
	return RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := readBody(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		resp, err := fake(req)
		if err != nil || resp == nil {
			t.Errorf("transcript fake failed a round trip (%v): only answers can be recorded", err)
			return nil, errors.New("unrecordable")
		}
		data := readBody(resp.Body)
		r.mu.Lock()
		r.exchanges = append(r.exchanges, Exchange{Request: r.request(req, body, req.URL.String()), Response: Response{Status: resp.StatusCode, Headers: allHeaders(resp.Header, r.Scrubber.Scrub), Body: r.Scrubber.Scrub(string(data))}})
		r.mu.Unlock()
		resp.Body = io.NopCloser(bytes.NewReader(data))
		return resp, nil
	})
}

// Replayer serves recorded exchanges in order.
type Replayer struct {
	t              testing.TB
	scrubber       *Scrubber
	requestHeaders []string
	mu             sync.Mutex
	exchanges      []Exchange
	next           int
	failed         bool
}

// NewReplayer takes the scrubbed exchanges and the scrubber that expands them.
func NewReplayer(t testing.TB, s *Scrubber, requestHeaders []string, exchanges []Exchange) *Replayer {
	return &Replayer{t: t, scrubber: s, requestHeaders: requestHeaders, exchanges: exchanges}
}

func (p *Replayer) answer(req *http.Request, body []byte, target string) (Response, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	got := Request{Method: req.Method, Target: target, Headers: pickHeaders(req.Header, p.requestHeaders, func(v string) string { return v }), Body: string(body)}
	if p.next >= len(p.exchanges) {
		p.failed = true
		p.t.Errorf("request %d is beyond the transcript's %d exchange(s): %s %s", p.next+1, len(p.exchanges), got.Method, p.scrubber.Scrub(got.Target))
		return Response{}, false
	}
	recorded := p.exchanges[p.next]
	p.next++
	want := Request{Method: recorded.Request.Method, Target: p.scrubber.Expand(recorded.Request.Target), Body: p.scrubber.Expand(recorded.Request.Body)}
	if recorded.Request.Headers != nil {
		want.Headers = map[string]string{}
		for k, v := range recorded.Request.Headers {
			want.Headers[k] = p.scrubber.Expand(v)
		}
	}
	if !equalRequest(got, want) {
		p.failed = true
		g, _ := json.MarshalIndent(scrubRequest(p.scrubber, got), "", "  ")
		w, _ := json.MarshalIndent(recorded.Request, "", "  ")
		p.t.Errorf("request %d differs from the transcript\n got: %s\nwant: %s", p.next, g, w)
		return Response{}, false
	}
	return recorded.Response, true
}

func scrubRequest(s *Scrubber, r Request) Request {
	r.Target, r.Body = s.Scrub(r.Target), s.Scrub(r.Body)
	for k, v := range r.Headers {
		r.Headers[k] = s.Scrub(v)
	}
	return r
}

func equalRequest(a, b Request) bool {
	if a.Method != b.Method || a.Target != b.Target || a.Body != b.Body || len(a.Headers) != len(b.Headers) {
		return false
	}
	for k, v := range a.Headers {
		if b.Headers[k] != v {
			return false
		}
	}
	return true
}

func (p *Replayer) headers(resp Response) http.Header {
	h := http.Header{}
	for k, v := range resp.Headers {
		h.Set(k, p.scrubber.Expand(v))
	}
	return h
}

// Handler serves the transcript as a server. A request off the transcript fails
// the test and is answered 599.
func (p *Replayer) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		body := readBody(req.Body)
		resp, ok := p.answer(req, body, req.URL.RequestURI())
		if !ok {
			w.WriteHeader(599)
			return
		}
		for k, v := range p.headers(resp) {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.Status)
		io.WriteString(w, p.scrubber.Expand(resp.Body))
	}
}

// Transport serves the transcript as a transport.
func (p *Replayer) Transport() http.RoundTripper {
	return RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := readBody(req.Body)
		resp, ok := p.answer(req, body, req.URL.String())
		if !ok {
			return &http.Response{StatusCode: 599, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		}
		return &http.Response{StatusCode: resp.Status, Header: p.headers(resp), Body: io.NopCloser(strings.NewReader(p.scrubber.Expand(resp.Body))), Request: req}, nil
	})
}

// Finish fails the test unless every exchange was served.
func (p *Replayer) Finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.failed && p.next != len(p.exchanges) {
		p.t.Errorf("the client sent %d request(s); the transcript has %d", p.next, len(p.exchanges))
	}
}

// ErrorOutcome is an error as the transcripts pin it: its message chain, the
// calendar sentinels and delivery types it is, and its provider status.
type ErrorOutcome struct {
	Chain             []string `json:"chain"`
	Is                []string `json:"is,omitempty"`
	Status            int      `json:"status,omitempty"`
	RetryAfterSeconds *int64   `json:"retryAfterSeconds,omitempty"`
	DeliveryOwner     string   `json:"deliveryOwner,omitempty"`
}

func chain(err error) []string {
	out := []string{err.Error()}
	switch u := err.(type) {
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			out = append(out, chain(e)...)
		}
	case interface{ Unwrap() error }:
		if e := u.Unwrap(); e != nil {
			out = append(out, chain(e)...)
		}
	}
	return out
}

// DescribeError normalizes err; status reads the package's own status type.
func DescribeError(err error, status func(error) int) *ErrorOutcome {
	if err == nil {
		return nil
	}
	o := &ErrorOutcome{Chain: chain(err)}
	for _, s := range []struct {
		name string
		err  error
	}{{"conflict", calendar.ErrConflict}, {"notFound", calendar.ErrNotFound}, {"alreadyCreated", calendar.ErrAlreadyCreated}, {"schedulingUnavailable", calendar.ErrSchedulingUnavailable}, {"invalid", calendar.ErrInvalid}, {"deadline", context.DeadlineExceeded}} {
		if errors.Is(err, s.err) {
			o.Is = append(o.Is, s.name)
		}
	}
	var nd *calendar.NotDispatchedError
	if errors.As(err, &nd) {
		o.Is = append(o.Is, "notDispatched")
	}
	var de *calendar.DeliveryError
	if errors.As(err, &de) {
		o.Is = append(o.Is, "delivery")
		o.DeliveryOwner = string(de.Owner)
		if de.Attempted {
			o.Is = append(o.Is, "attempted")
		}
	}
	var retry interface{ RetryDelay() time.Duration }
	if errors.As(err, &retry) {
		o.Is = append(o.Is, "backoff")
		seconds := int64(retry.RetryDelay().Seconds())
		o.RetryAfterSeconds = &seconds
	}
	if status != nil {
		o.Status = status(err)
	}
	return o
}

// Document is one vector file of the family, as written by a capture.
type Document struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schemaVersion"`
	Description   string `json:"description"`
	Source        string `json:"source"`
	Cases         []Case `json:"cases"`
}

// Case is one captured transcript case.
type Case struct {
	ID     string `json:"id"`
	Doc    string `json:"doc"`
	Input  any    `json:"input"`
	Expect any    `json:"expect"`
}

// Write writes the document as indented JSON with a trailing newline, and fails if
// any live value survived scrubbing.
func Write(t testing.TB, path string, doc Document, s *Scrubber, forbidden ...string) {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		t.Fatal(err)
	}
	if leaks := s.Leaks(b.String()); len(leaks) > 0 {
		t.Fatalf("live values survived scrubbing: %v", leaks)
	}
	for _, f := range forbidden {
		if strings.Contains(b.String(), f) {
			t.Fatalf("fixture holds %q", f)
		}
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %d case(s) to %s", len(doc.Cases), path)
}

// MustJSON round-trips v through JSON, for comparing an outcome with an expect.
func MustJSON(t testing.TB, v any) string {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Canonical re-encodes raw JSON with sorted keys and the same indentation as MustJSON.
func Canonical(t testing.TB, raw []byte) string {
	t.Helper()
	var v any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		t.Fatal(fmt.Errorf("canonical: %w", err))
	}
	return MustJSON(t, v)
}

// Probe is a testing.TB that records failures instead of failing, for checking that
// a replay refuses what it must.
type Probe struct {
	testing.TB
	mu     sync.Mutex
	failed bool
}

func (p *Probe) Errorf(string, ...any) { p.mu.Lock(); p.failed = true; p.mu.Unlock() }
func (p *Probe) Error(...any)          { p.mu.Lock(); p.failed = true; p.mu.Unlock() }

// Failed reports whether the replay refused something.
func (p *Probe) Failed() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.failed }
