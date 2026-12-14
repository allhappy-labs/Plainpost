package acceptance

// Calendar release-acceptance fixtures (Task 13b). Everything external to the
// Node is either an independent CalDAV implementation started by
// Scripts/test-calendar-e2e.sh, or an in-process fixture owned by this file:
//
//   - davProxy: a TLS-terminating reverse proxy in front of an independent
//     server. It only forwards; it records exact calls and injects faults
//     (held requests, dropped acknowledgements, status replies).
//   - smtpSink: a STARTTLS SMTP server reached through the production SMTP wire
//     client. It never relays mail.
//   - googleFixture: a Google Calendar API/OAuth provider fixture.
//
// The Node under test is the real clientapi service and calendar runtime over a
// live PostgreSQL schema. Only the account authority, mailbox session owner and
// verified-alias source are fixture inputs, because they belong to mail setup.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	calendarE2EConfigEnv     = "PLAINPOST_CALENDAR_E2E_CONFIG"
	calendarE2EArtifactsEnv  = "PLAINPOST_CALENDAR_E2E_ARTIFACTS"
	calendarE2ERequireEnv    = "PLAINPOST_CALENDAR_REQUIRE_INTEROP"
	calendarE2EPGContainer   = "PLAINPOST_CALENDAR_E2E_PG_CONTAINER"
	calendarAcceptanceEpoch  = 2
	calendarAcceptanceClient = "20000000-0000-4000-8000-000000013b01"
	calendarAcceptanceNodeID = "30000000-0000-4000-8000-000000013b02"
	calendarFixtureOAuthID   = "plainpost-calendar-fixture-client"
	calendarFixtureRedirect  = "http://127.0.0.1:53682/oauth/calendar/google"
	calendarFixtureSecret    = "plainpost-calendar-fixture-desktop-secret"
)

// calendarServerProfile is written by the e2e runner to an owner-only file.
// Passwords are random per run and are never logged.
type calendarServerProfile struct {
	ID             string               `json:"id"`
	Implementation string               `json:"implementation"`
	Version        string               `json:"version"`
	Image          string               `json:"image"`
	Mode           string               `json:"mode"`
	Upstream       string               `json:"upstream"`
	Users          []calendarServerUser `json:"users"`
}

type calendarServerUser struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Email    string `json:"email"`
	Calendar string `json:"calendar"`
}

type calendarE2EConfig struct {
	Servers []calendarServerProfile `json:"servers"`
}

func loadCalendarE2EConfig(t *testing.T) calendarE2EConfig {
	t.Helper()
	path := os.Getenv(calendarE2EConfigEnv)
	if path == "" {
		if os.Getenv(calendarE2ERequireEnv) == "1" {
			t.Fatalf("%s is required when %s=1", calendarE2EConfigEnv, calendarE2ERequireEnv)
		}
		t.Skip("independent CalDAV servers are not configured")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("calendar e2e config must be an owner-only regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read calendar e2e config")
	}
	var config calendarE2EConfig
	if json.Unmarshal(raw, &config) != nil || len(config.Servers) == 0 {
		t.Fatal("invalid calendar e2e config")
	}
	return config
}

func calendarServer(t *testing.T, mode string) calendarServerProfile {
	t.Helper()
	for _, server := range loadCalendarE2EConfig(t).Servers {
		if server.Mode == mode {
			return server
		}
	}
	t.Fatalf("calendar e2e config has no %s server", mode)
	return calendarServerProfile{}
}

func (p calendarServerProfile) user(t *testing.T, name string) calendarServerUser {
	t.Helper()
	for _, u := range p.Users {
		if u.Username == name {
			return u
		}
	}
	t.Fatalf("server %s has no fixture user %s", p.ID, name)
	return calendarServerUser{}
}

// ---------------------------------------------------------------------------
// Evidence artifacts contain only non-secret identifiers, outcomes and counts.

var calendarEvidenceMu sync.Mutex

func writeCalendarEvidence(t *testing.T, name string, value any) {
	t.Helper()
	dir := os.Getenv(calendarE2EArtifactsEnv)
	if dir == "" {
		return
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	calendarEvidenceMu.Lock()
	defer calendarEvidenceMu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// Test PKI: one private CA per test issues loopback certificates.

type calendarTestPKI struct {
	pool *x509.CertPool
	cert tls.Certificate
}

func newCalendarTestPKI(t *testing.T) calendarTestPKI {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Plainpost calendar acceptance CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "127.0.0.1"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return calendarTestPKI{pool: pool, cert: tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}
}

// ---------------------------------------------------------------------------
// davProxy: TLS fault injection in front of an independent CalDAV server.

type davCall struct {
	Method, Path, Depth, IfMatch, IfNoneMatch, IfScheduleTagMatch string
	Status                                                        int
	Body                                                          []byte
	Dropped                                                       bool
}

type davFault struct {
	// Status replies without forwarding.
	Status int
	// DropResponse forwards the request, then severs the connection before any
	// response byte, so the upstream effect is applied but unacknowledged.
	DropResponse bool
	// Entered receives once when the request reaches the proxy; Hold blocks
	// forwarding until it is closed.
	Entered chan struct{}
	Hold    chan struct{}
}

type davFaultRule struct {
	method, pathContains string
	fault                davFault
}

type davProxy struct {
	t        *testing.T
	server   *httptest.Server
	upstream *url.URL
	pki      calendarTestPKI
	mu       sync.Mutex
	calls    []davCall
	faults   []davFaultRule
	dav      []string
	stop     chan struct{}
}

func newDAVProxy(t *testing.T, profile calendarServerProfile, pki calendarTestPKI) *davProxy {
	t.Helper()
	upstream, err := url.Parse(profile.Upstream)
	if err != nil || upstream.Scheme != "http" || upstream.Hostname() != "127.0.0.1" {
		t.Fatalf("server %s upstream must be a loopback http URL", profile.ID)
	}
	p := &davProxy{t: t, upstream: upstream, pki: pki, stop: make(chan struct{})}
	forward := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	p.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
		call := davCall{Method: r.Method, Path: r.URL.Path, Depth: r.Header.Get("Depth"), IfMatch: r.Header.Get("If-Match"), IfNoneMatch: r.Header.Get("If-None-Match"), IfScheduleTagMatch: r.Header.Get("If-Schedule-Tag-Match"), Body: body}
		fault := p.takeFault(r.Method, r.URL.Path)
		if fault.Entered != nil {
			fault.Entered <- struct{}{}
		}
		if fault.Hold != nil {
			select {
			case <-fault.Hold:
			case <-p.stop:
			}
		}
		if fault.Status != 0 {
			call.Status = fault.Status
			p.record(call)
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(fault.Status)
			return
		}
		target := *upstream
		target.Path = r.URL.Path
		target.RawPath = r.URL.RawPath
		target.RawQuery = r.URL.RawQuery
		out, err := http.NewRequestWithContext(context.WithoutCancel(r.Context()), r.Method, target.String(), bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		for key, values := range r.Header {
			if strings.EqualFold(key, "Connection") || strings.EqualFold(key, "Keep-Alive") {
				continue
			}
			out.Header[key] = append([]string(nil), values...)
		}
		out.Host = upstream.Host
		resp, err := forward.Do(out)
		if err != nil {
			call.Status = http.StatusBadGateway
			p.record(call)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		call.Status = resp.StatusCode
		if fault.DropResponse {
			call.Dropped = true
			p.record(call)
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("dav proxy cannot sever the acknowledgement")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		p.record(call)
		if dav := resp.Header.Get("DAV"); dav != "" {
			p.mu.Lock()
			p.dav = append(p.dav, dav)
			p.mu.Unlock()
		}
		for key, values := range resp.Header {
			if strings.EqualFold(key, "Content-Length") || strings.EqualFold(key, "Connection") || strings.EqualFold(key, "Set-Cookie") {
				continue
			}
			w.Header()[key] = append([]string(nil), values...)
		}
		if location := resp.Header.Get("Location"); location != "" {
			// A TLS-terminating reverse proxy rewrites upstream absolute redirects
			// to its own public origin (nginx proxy_redirect default behaviour).
			if u, err := url.Parse(location); err == nil && u.IsAbs() && u.Scheme == "http" && u.Hostname() == "127.0.0.1" {
				u.Scheme = "https"
				u.Host = strings.TrimPrefix(p.server.URL, "https://")
				w.Header().Set("Location", u.String())
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(data)
	}))
	p.server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pki.cert}}
	p.server.StartTLS()
	t.Cleanup(p.server.Close)
	// Runs before Close: a failed test never leaves a held request blocking it.
	t.Cleanup(func() { close(p.stop) })
	return p
}

func (p *davProxy) takeFault(method, path string) davFault {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, rule := range p.faults {
		if rule.method == method && strings.Contains(path, rule.pathContains) {
			p.faults = append(p.faults[:i], p.faults[i+1:]...)
			return rule.fault
		}
	}
	return davFault{}
}

func (p *davProxy) record(call davCall) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, call)
}

// inject arms a one-shot fault for the next matching request.
func (p *davProxy) inject(method, pathContains string, fault davFault) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.faults = append(p.faults, davFaultRule{method: method, pathContains: pathContains, fault: fault})
}

func (p *davProxy) snapshotCalls() []davCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]davCall(nil), p.calls...)
}

func (p *davProxy) count(method, pathContains string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, call := range p.calls {
		if call.Method == method && strings.Contains(call.Path, pathContains) {
			n++
		}
	}
	return n
}

func (p *davProxy) writes() []davCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []davCall{}
	for _, call := range p.calls {
		switch call.Method {
		case "PUT", "POST", "DELETE", "PROPPATCH", "MKCOL", "MKCALENDAR", "MOVE", "COPY":
			out = append(out, call)
		}
	}
	return out
}

// lastPutName returns the resource name of the last PUT whose body has the UID.
func (p *davProxy) lastPutName(t *testing.T, uid string) string {
	t.Helper()
	name := ""
	for _, call := range p.writes() {
		if call.Method == "PUT" && strings.Contains(unfoldICS(string(call.Body)), "UID:"+uid+"@") {
			name = call.Path[strings.LastIndex(call.Path, "/")+1:]
		}
	}
	if name == "" {
		t.Fatalf("no PUT carried UID %s", uid)
	}
	return name
}

func (p *davProxy) observedDAV() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]bool{}
	out := []string{}
	for _, v := range p.dav {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func (p *davProxy) endpoint() string { return p.server.URL + "/" }

// network is the Node's CalDAV policy for this fixture: the production checked
// dialer with an explicit loopback exception and the fixture CA as trust root.
func (p *davProxy) network() func(*url.URL) (*http.Client, error) {
	return func(endpoint *url.URL) (*http.Client, error) {
		return caldav.NewHTTPClientWithTLS(endpoint, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, p.pki.pool)
	}
}

// ---------------------------------------------------------------------------
// davDirect is an independent client talking straight to the server (never via
// the proxy or Node code), used to seed provider state and read it back.

type davDirect struct {
	t        *testing.T
	upstream string
	user     calendarServerUser
	client   *http.Client
}

func (p calendarServerProfile) direct(t *testing.T, user calendarServerUser) davDirect {
	return davDirect{t: t, upstream: strings.TrimRight(p.Upstream, "/"), user: user, client: &http.Client{Timeout: 30 * time.Second}}
}

func (d davDirect) do(method, path string, body []byte, headers map[string]string) (*http.Response, []byte) {
	d.t.Helper()
	req, err := http.NewRequest(method, d.upstream+path, bytes.NewReader(body))
	if err != nil {
		d.t.Fatal(err)
	}
	req.SetBasicAuth(d.user.Username, d.user.Password)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := d.client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		d.t.Fatalf("independent %s %s: %v", method, path, err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, data
}

func (d davDirect) put(name, ics string) string {
	d.t.Helper()
	resp, _ := d.do("PUT", d.user.Calendar+name, []byte(ics), map[string]string{"Content-Type": "text/calendar; charset=utf-8", "If-None-Match": "*"})
	if resp.StatusCode != 201 && resp.StatusCode != 204 {
		d.t.Fatalf("independent seed PUT %s = %d", name, resp.StatusCode)
	}
	_, etag := d.get(name)
	return etag
}

func (d davDirect) replace(name, ics, etag string) string {
	d.t.Helper()
	resp, _ := d.do("PUT", d.user.Calendar+name, []byte(ics), map[string]string{"Content-Type": "text/calendar; charset=utf-8", "If-Match": etag})
	if resp.StatusCode != 204 && resp.StatusCode != 201 {
		d.t.Fatalf("independent replace PUT %s = %d", name, resp.StatusCode)
	}
	_, next := d.get(name)
	return next
}

func (d davDirect) get(name string) (string, string) {
	d.t.Helper()
	resp, data := d.do("GET", d.user.Calendar+name, nil, nil)
	if resp.StatusCode != 200 {
		d.t.Fatalf("independent GET %s = %d", name, resp.StatusCode)
	}
	return unfoldICS(string(data)), resp.Header.Get("ETag")
}

func (d davDirect) header(name, key string) string {
	d.t.Helper()
	resp, _ := d.do("GET", d.user.Calendar+name, nil, nil)
	if resp.StatusCode != 200 {
		d.t.Fatalf("independent GET %s = %d", name, resp.StatusCode)
	}
	return resp.Header.Get(key)
}

func (d davDirect) status(path string) int {
	d.t.Helper()
	resp, _ := d.do("GET", path, nil, nil)
	return resp.StatusCode
}

// list returns the calendar object hrefs of the user's calendar (Depth 1).
func (d davDirect) list() []string {
	d.t.Helper()
	resp, data := d.do("PROPFIND", d.user.Calendar, []byte(`<d:propfind xmlns:d="DAV:"><d:prop><d:getetag/></d:prop></d:propfind>`), map[string]string{"Depth": "1", "Content-Type": "application/xml"})
	if resp.StatusCode != 207 {
		d.t.Fatalf("independent PROPFIND = %d", resp.StatusCode)
	}
	out := []string{}
	for _, part := range strings.Split(string(data), "href>")[1:] {
		href := strings.TrimSuffix(strings.SplitN(part, "<", 2)[0], "")
		if strings.HasSuffix(href, ".ics") {
			out = append(out, href)
		}
	}
	return out
}

func unfoldICS(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n ", ""), "\n\t", "")
}

// ---------------------------------------------------------------------------
// smtpSink: STARTTLS + AUTH PLAIN SMTP peer. It never relays.

type smtpMode int

const (
	smtpAccept smtpMode = iota
	smtpReject
	smtpDropAfterData
)

type smtpMessage struct {
	From string
	To   []string
	Data []byte
}

type smtpSink struct {
	t        *testing.T
	listener net.Listener
	pki      calendarTestPKI
	mu       sync.Mutex
	mode     smtpMode
	accepted []smtpMessage
	dataSeen int
	sessions int
	down     bool
}

func newSMTPSink(t *testing.T, pki calendarTestPKI) *smtpSink {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &smtpSink{t: t, listener: l, pki: pki}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *smtpSink) setMode(mode smtpMode) {
	s.mu.Lock()
	s.mode = mode
	s.mu.Unlock()
}

// setDown makes the peer refuse service before any SMTP dialogue.
func (s *smtpSink) setDown(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
}

func (s *smtpSink) snapshot() (accepted []smtpMessage, dataSeen, sessions int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]smtpMessage(nil), s.accepted...), s.dataSeen, s.sessions
}

func (s *smtpSink) serve(conn net.Conn) {
	defer conn.Close()
	var r *bufio.Reader
	var w io.Writer
	reset := func(c net.Conn) { r, w = bufio.NewReader(c), c }
	reset(conn)
	// Anything may knock on a loopback port: a dev host's port discovery sends HTTP
	// and TLS probes to every listener its child processes open. SMTP is server-first,
	// so a client that speaks before the banner isn't one; a session is what says
	// EHLO. Only a refused peer, which never gets that far, is counted on silence.
	_ = conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	_, spoke := r.Peek(1)
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if spoke == nil {
		return
	}
	s.mu.Lock()
	down := s.down
	if down {
		s.sessions++
	}
	s.mu.Unlock()
	if down {
		return
	}
	greeted := false
	reply := func(line string) { _, _ = io.WriteString(w, line+"\r\n") }
	reply("220 plainpost-calendar-sink ESMTP")
	secured := false
	authed := false
	msg := smtpMessage{}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if upper := strings.ToUpper(line); !greeted && (strings.HasPrefix(upper, "EHLO") || strings.HasPrefix(upper, "HELO")) {
			greeted = true
			s.mu.Lock()
			s.sessions++
			s.mu.Unlock()
		}
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		switch {
		case verb == "EHLO":
			if secured {
				reply("250-plainpost-calendar-sink")
				reply("250 AUTH PLAIN")
			} else {
				reply("250-plainpost-calendar-sink")
				reply("250 STARTTLS")
			}
		case verb == "STARTTLS" && !secured:
			reply("220 ready")
			tlsConn := tls.Server(conn, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{s.pki.cert}})
			if tlsConn.Handshake() != nil {
				return
			}
			conn = tlsConn
			reset(tlsConn)
			secured = true
		case verb == "AUTH" && secured:
			authed = strings.HasPrefix(strings.ToUpper(line), "AUTH PLAIN ")
			if !authed {
				reply("535 denied")
				continue
			}
			reply("235 authenticated")
		case verb == "MAIL" && authed:
			msg = smtpMessage{From: strings.Trim(strings.TrimPrefix(line[len("MAIL FROM:"):], " "), "<>")}
			reply("250 ok")
		case verb == "RCPT" && authed:
			msg.To = append(msg.To, strings.Trim(strings.TrimPrefix(line[len("RCPT TO:"):], " "), "<>"))
			reply("250 ok")
		case verb == "DATA" && authed:
			reply("354 go ahead")
			var data bytes.Buffer
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				data.WriteString(strings.TrimPrefix(l, "."))
			}
			msg.Data = data.Bytes()
			s.mu.Lock()
			s.dataSeen++
			mode := s.mode
			if mode == smtpAccept {
				s.accepted = append(s.accepted, msg)
			}
			s.mu.Unlock()
			switch mode {
			case smtpDropAfterData:
				// The message was fully received, but the acknowledgement is lost.
				return
			case smtpReject:
				reply("554 5.7.1 rejected by fixture policy")
			default:
				reply("250 2.0.0 queued")
			}
		case verb == "RSET":
			reply("250 ok")
		case verb == "QUIT":
			reply("221 bye")
			return
		default:
			reply("502 unsupported")
		}
	}
}

func (s *smtpSink) endpoint() smtpwire.Endpoint {
	port, _ := strconv.Atoi(strings.TrimPrefix(s.listener.Addr().String(), "127.0.0.1:"))
	return smtpwire.Endpoint{Host: "127.0.0.1", Port: uint16(port)}
}

// smtpMailSession is the provider session wrapped by the Node's mailbox owner
// (nodesession.Owner). Submission uses the production SMTP wire client and the
// provider runtime's own outcome mapping, provider.SMTPSubmissionOutcome.
// Remaining difference from the live provider runtime: the socket is not
// registered with the runtime for interruption, and the Sent-copy APPEND path
// is unavailable (profiles use provider-managed Sent; an APPEND request fails
// closed). allowed, when set, is checked before any connection is opened.
type smtpMailSession struct {
	endpoint         smtpwire.Endpoint
	username, secret string
	tlsConfig        func(string) *tls.Config
	allowed          func(recipients []string) error
	sentPolicy       provider.SentPolicy
}

func (s *smtpSink) session() smtpMailSession {
	pool := s.pki.pool
	return smtpMailSession{endpoint: s.endpoint(), username: "calendar-fixture", secret: "fixture-secret", sentPolicy: provider.SentProviderManaged, tlsConfig: func(string) *tls.Config { return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool} }}
}

func (m smtpMailSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used by calendar delivery")
}
func (m smtpMailSession) Synchronize(context.Context, provider.SyncRequest) (provider.SyncPage, error) {
	return provider.SyncPage{}, errors.New("not used by calendar delivery")
}
func (m smtpMailSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used by calendar delivery")
}
func (m smtpMailSession) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{}, errors.New("not used by calendar delivery")
}
func (m smtpMailSession) Capabilities() provider.ProviderCapabilities {
	policy := m.sentPolicy
	if policy == "" {
		policy = provider.SentProviderManaged
	}
	return provider.ProviderCapabilities{Provider: provider.ProviderGeneric, Authentication: provider.AuthenticationPassword, IMAPTransport: provider.TransportImplicitTLS, SMTPTransport: provider.TransportSTARTTLS, ChangeMode: provider.ChangePoll, MoveMode: provider.MoveUnsupported, DeleteMode: provider.DeleteUnsupported, LabelMode: provider.LabelFolderMembership, AppendMode: provider.AppendUnsupported, SentPolicy: policy}
}
func (m smtpMailSession) Close() error { return nil }
func (m smtpMailSession) Apply(ctx context.Context, operation provider.Operation) (provider.OperationOutcome, error) {
	if operation.Kind != provider.OperationSubmit || operation.Submit == nil {
		return provider.OperationOutcome{}, provider.NewError(provider.TagProtocol, provider.RetryNever, 0, nil)
	}
	submit := operation.Submit
	recipients := submit.EnvelopeRecipients()
	if m.allowed != nil {
		if err := m.allowed(recipients); err != nil {
			// Refused before dialing: a provably undispatched, permanent failure.
			return provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeRecipientRejected, SentCopy: provider.SentCopyNotApplicable}, nil
		}
	}
	result, err := smtpwire.Submit(ctx, m.endpoint, m.username, m.secret, false, submit.EnvelopeFrom, recipients, submit.Message, smtpwire.Options{
		DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSConfig:   m.tlsConfig,
	})
	outcome, appendSent, mapped := provider.SMTPSubmissionOutcome(provider.ProviderGeneric, m.Capabilities().SentPolicy, result, err)
	if mapped != nil {
		return provider.OperationOutcome{}, mapped
	}
	if appendSent {
		return provider.OperationOutcome{}, errors.New("acceptance mailbox session cannot APPEND a Sent copy")
	}
	return outcome, nil
}

// ---------------------------------------------------------------------------
// The Node under test.

type calendarAcceptanceNode struct {
	t           *testing.T
	repo        *postgres.Repository
	secrets     *secrets.PostgresSecretStore
	service     *clientapi.Service
	runtime     *clientapi.CalendarRuntime
	principal   sessionauth.Principal
	mailbox     identity.LogicalMailboxID
	identity    string
	sink        *smtpSink
	owner       *nodesession.Owner
	ownerOnline atomic.Bool
	authority   accounttrust.HeadReader
	options     calendarNodeOptions
	schema      string
	databaseURL string
	revision    uint64
	cursor      string
}

type calendarNodeOptions struct {
	// mail overrides the SMTP sink session (live runs only).
	mail   *smtpMailSession
	caldav func(*url.URL) (*http.Client, error)
	google *http.Client
	// oauth overrides the fixture Google Desktop-app client (live runs only).
	oauth *clientapi.CalendarOAuthConfig
	// identity is the mapped sending mailbox's provider identity, seeded as a
	// real generic mailbox assignment. Empty seeds no assignment.
	identity string
	// unassembled composes the calendar runtime without its delivery owners, as
	// a Node that does not wire every calendar owner would.
	unassembled bool
	// schema reuses an existing (for example restored) schema.
	schema  string
	account identity.AccountID
	dbURL   string
	// sources are the mail part sources (IMAP boundary) given to the runtime.
	sources []attachment.PartSource
}

type calendarLiveKeySource struct{}

func (calendarLiveKeySource) LoadMasterKeys() (secrets.KeySet, error) {
	return secrets.KeySet{CurrentVersion: 1, Current: [32]byte{0x13, 0xb0}}, nil
}

// currentauthorityFixture is the verified account trust state at the fixture epoch.
func currentauthorityFixture() accounttrust.HeadReader {
	return staticTrustHead{Revision: 1, Checkpoint: trust.TrustCheckpoint{Epoch: calendarAcceptanceEpoch, Revision: 1}, CommitWire: []byte("verified-fixture-commit")}
}

// staticTrustHead is a fixed trust head for the fixture's checks.
type staticTrustHead accounttrust.Head

func (head staticTrustHead) Load(context.Context) (accounttrust.Head, error) {
	return accounttrust.Head(head), nil
}

type calendarAcceptanceReady struct{}

func (calendarAcceptanceReady) Ready(context.Context) error { return nil }

type calendarNoAttachments struct{}

func (calendarNoAttachments) Issue(context.Context, identity.AccountID, identity.LogicalMailboxID, mail.MessageID, mail.Attachment) (string, error) {
	return "", errors.New("attachments are not part of calendar acceptance")
}
func (calendarNoAttachments) Open(context.Context, identity.AccountID, string) (attachment.OpenedCapability, error) {
	return attachment.OpenedCapability{}, errors.New("attachments are not part of calendar acceptance")
}

func calendarPostgresURL(t *testing.T) string {
	t.Helper()
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for calendar acceptance")
	}
	return databaseURL
}

func newCalendarSchema(t *testing.T, databaseURL string) string {
	t.Helper()
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("calendar_acceptance_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		admin.Close()
	})
	return schema
}

func schemaURL(t *testing.T, databaseURL, schema string) string {
	t.Helper()
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func newCalendarAcceptanceNode(t *testing.T, sink *smtpSink, options calendarNodeOptions) *calendarAcceptanceNode {
	t.Helper()
	ctx := context.Background()
	databaseURL := options.dbURL
	if databaseURL == "" {
		databaseURL = calendarPostgresURL(t)
	}
	schema := options.schema
	if schema == "" {
		schema = newCalendarSchema(t, databaseURL)
	}
	repo, err := postgres.Open(ctx, schemaURL(t, databaseURL, schema))
	if err != nil {
		t.Fatal(err)
	}
	repo.SetContentSealer(contentseal.New(testContentKeys, repo.TenantOf))
	t.Cleanup(repo.Close)
	if err := repo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	account := options.account
	if account.IsZero() {
		account, _ = identity.ParseAccountID(uuid.NewString())
	}
	client, _ := identity.ParseDeviceID(calendarAcceptanceClient)
	nodeID, _ := identity.ParseDeviceID(calendarAcceptanceNodeID)
	principal := sessionauth.Principal{AccountID: account, ClientID: client, NodeID: nodeID, TrustEpoch: calendarAcceptanceEpoch}
	mailbox, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x3b}, 32))
	if err := repo.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	if err := repo.EnsureProviderMailbox(ctx, account, mailbox, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	store, err := repo.NewSecretStore(ctx, calendarLiveKeySource{}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	// Account bootstrap provisions the projection cursor key used by mail reads.
	cursorRef, _ := secrets.NewAccountSecretRef(account, secrets.SecretKindSearchCursorAuthenticationKey)
	if _, err := store.Get(ctx, cursorRef); errors.Is(err, secrets.ErrNotFound) {
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		if err := store.Put(ctx, cursorRef, key); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	n := &calendarAcceptanceNode{t: t, repo: repo, secrets: store, principal: principal, mailbox: mailbox, identity: options.identity, sink: sink, schema: schema, databaseURL: databaseURL, authority: currentauthorityFixture(), options: options}
	session := smtpMailSession{}
	switch {
	case options.mail != nil:
		session = *options.mail
	case sink != nil:
		session = sink.session()
	}
	if options.identity != "" {
		// A real generic mailbox assignment: its ProviderIdentity is both the
		// verified recipient alias and the only identity allowed to send.
		profile := provider.GenericProfile{IMAP: provider.Endpoint{Host: "imap.calendar.test", Port: 993, Security: provider.TransportImplicitTLS}, SMTP: provider.Endpoint{Host: "smtp.calendar.test", Port: 587, Security: provider.TransportSTARTTLS}, Authentication: provider.AuthenticationPassword, SentPolicy: session.Capabilities().SentPolicy, ProviderIdentity: strings.ToLower(options.identity)}
		config := provider.SessionConfig{Account: account, Logical: mailbox, Provider: provider.ProviderGeneric, IMAPUsername: options.identity, SMTPUsername: options.identity, Generic: &profile}
		if err := repo.EnsureGenericProviderSession(ctx, account, mailbox, "INBOX", 1, config); err != nil {
			t.Fatalf("seed mailbox assignment: %v", err)
		}
	}
	owner, err := nodesession.New(mailbox, session)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	n.owner = owner
	n.ownerOnline.Store(true)
	runtime := clientapi.NewCalendarRuntimeWithNetwork(repo, repo, store, options.calendarOAuth(), clientapi.CalendarNetwork{CalDAV: options.caldav, Google: options.google}, options.sources...)
	explicitRefreshes(runtime)
	// Production delivery binding: account trust authority, mapped mailbox
	// assignment (repository), current session owners and mutation readiness.
	owners := func() []*nodesession.Owner {
		if !n.ownerOnline.Load() {
			return nil
		}
		return []*nodesession.Owner{owner}
	}
	if options.unassembled {
		// A Node that never wires delivery hides calendar and admits no new work.
		if runtime.Assembled() {
			t.Fatal("calendar runtime without delivery owners reported assembled")
		}
	} else {
		clientapi.ConfigureCalendarDelivery(runtime, account, n.authority, repo, owners, func(context.Context) error { return nil })
		if runtime.Responses.Authority == nil || runtime.Worker.Mail == nil || runtime.Reconciler == nil || runtime.Reconciler.Authority == nil || !runtime.Assembled() {
			t.Fatal("production calendar delivery binding was not assembled")
		}
	}
	service, err := clientapi.NewRuntimeService(clientapi.RuntimeServiceDependencies{Calendar: runtime, Repository: repo, SecretStore: store, Attachments: calendarNoAttachments{}, CurrentAuthority: n.authority, StrictReady: calendarAcceptanceReady{}})
	if err != nil {
		t.Fatal(err)
	}
	n.runtime, n.service = runtime, service
	return n
}

// calendarOAuth is the Node-configured Google Desktop-app client: the fixture
// client and secret unless a live run supplies its own.
func (o calendarNodeOptions) calendarOAuth() clientapi.CalendarOAuthConfig {
	if o.oauth != nil {
		return *o.oauth
	}
	return clientapi.CalendarOAuthConfig{ClientID: calendarFixtureOAuthID, ClientSecret: func() ([]byte, error) { return []byte(calendarFixtureSecret), nil }}
}

// explicitRefreshes makes every acceptance window load an explicit user refresh:
// scenarios change provider data between loads, so the per-connection refresh
// throttle (covered by its own tests) must not coalesce them.
func explicitRefreshes(runtime *clientapi.CalendarRuntime) {
	if coordinator, ok := runtime.Coordinator.(*calendar.Coordinator); ok {
		coordinator.SetMinRefreshInterval(0)
	}
}

// secondRuntimeService is another runtime lifetime (own Coordinator) over the
// same repository and secrets, as a concurrent process lifetime would be.
func (n *calendarAcceptanceNode) secondRuntimeService(t *testing.T) *clientapi.Service {
	t.Helper()
	runtime := clientapi.NewCalendarRuntimeWithNetwork(n.repo, n.repo, n.secrets, n.options.calendarOAuth(), clientapi.CalendarNetwork{CalDAV: n.options.caldav, Google: n.options.google})
	explicitRefreshes(runtime)
	service, err := clientapi.NewRuntimeService(clientapi.RuntimeServiceDependencies{Calendar: runtime, Repository: n.repo, SecretStore: n.secrets, Attachments: calendarNoAttachments{}, CurrentAuthority: n.authority, StrictReady: calendarAcceptanceReady{}})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

// connectionRows counts every published calendar row for one connection.
func (n *calendarAcceptanceNode) connectionRows(connection string) map[string]int {
	n.t.Helper()
	pool, err := pgxpool.New(context.Background(), schemaURL(n.t, n.databaseURL, n.schema))
	if err != nil {
		n.t.Fatal(err)
	}
	defer pool.Close()
	out := map[string]int{}
	for _, table := range []string{"node_calendar_collections", "node_calendar_resources", "node_calendar_events", "node_calendar_sync_generations", "node_calendar_sync_staging"} {
		var count int
		if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table+" WHERE account_id=$1 AND connection_id=$2", n.principal.AccountID.String(), connection).Scan(&count); err != nil {
			n.t.Fatal(err)
		}
		out[table] = count
	}
	return out
}

func (n *calendarAcceptanceNode) connectionState(connection string) (uint64, bool) {
	n.t.Helper()
	pool, err := pgxpool.New(context.Background(), schemaURL(n.t, n.databaseURL, n.schema))
	if err != nil {
		n.t.Fatal(err)
	}
	defer pool.Close()
	var generation uint64
	var enabled bool
	if err := pool.QueryRow(context.Background(), "SELECT generation::bigint,enabled FROM node_calendar_connections WHERE account_id=$1 AND id=$2", n.principal.AccountID.String(), connection).Scan(&generation, &enabled); err != nil {
		n.t.Fatal(err)
	}
	return generation, enabled
}

func (n *calendarAcceptanceNode) mailboxID() string {
	return base64.RawURLEncoding.EncodeToString(n.mailbox.Bytes())
}

// connectCalDAV performs native setup: discovery runs against the server.
func (n *calendarAcceptanceNode) connectCalDAV(proxy *davProxy, user calendarServerUser, operation string) clientapi.CalendarConnection {
	n.t.Helper()
	return n.connectCalDAVEndpoint(proxy.endpoint(), user, operation)
}

func (n *calendarAcceptanceNode) connectCalDAVEndpoint(endpoint string, user calendarServerUser, operation string) clientapi.CalendarConnection {
	n.t.Helper()
	email, box := user.Email, n.mailboxID()
	result, err := n.service.ConfigureCalendar(context.Background(), n.principal, clientapi.CalendarConnectionCommand{
		OperationID: operation, Kind: "caldav",
		Configuration:    clientapi.CalendarConfiguration{CalDAV: &clientapi.CalendarCalDAVConfiguration{Endpoint: endpoint, Username: user.Username, Password: user.Password, ApprovedRedirectOrigins: []string{}}},
		AttendeeAddress:  &email,
		SendingMailboxID: &box,
	})
	if err != nil || result.State != "confirmed" {
		n.t.Fatalf("CalDAV setup = %+v, %v", result, err)
	}
	return result.Connection
}

func (n *calendarAcceptanceNode) window(start time.Time, days int, zone string) clientapi.CalendarWindowResult {
	n.t.Helper()
	loc, err := time.LoadLocation(zone)
	if err != nil {
		n.t.Fatal(err)
	}
	s := start.In(loc)
	w := calendar.Window{Start: s, End: s.AddDate(0, 0, days), Timezone: zone}
	result, err := n.service.CalendarWindow(context.Background(), n.principal, clientapi.CalendarWindowRequest{Window: w, Refresh: true})
	if err != nil {
		n.t.Fatalf("window read: %v", err)
	}
	return result
}

func eventsWithTitle(result clientapi.CalendarWindowResult, title string) []clientapi.CalendarEvent {
	out := []clientapi.CalendarEvent{}
	for _, e := range result.Events {
		if e.Title == title {
			out = append(out, e)
		}
	}
	return out
}

// eventsTagged selects this execution's events, so a server calendar reused by
// an earlier run can never satisfy or break a count.
func eventsTagged(result clientapi.CalendarWindowResult, tag string) []clientapi.CalendarEvent {
	out := []clientapi.CalendarEvent{}
	for _, e := range result.Events {
		if strings.Contains(e.Title, tag) {
			out = append(out, e)
		}
	}
	return out
}

func (n *calendarAcceptanceNode) submit(q calendar.Command) (calendar.Receipt, error) {
	n.t.Helper()
	result, err := n.service.SubmitCalendar(context.Background(), n.principal, clientapi.CalendarCommandRequest{Command: q})
	return result.Receipt, err
}

func (n *calendarAcceptanceNode) receipt(id string) (calendar.Receipt, bool) {
	n.t.Helper()
	result, err := n.service.CalendarReceipts(context.Background(), n.principal, clientapi.CalendarOperationReadRequest{OperationIDs: []string{id}})
	if err != nil {
		n.t.Fatalf("receipt read: %v", err)
	}
	if len(result.Receipts) == 0 {
		return calendar.Receipt{}, false
	}
	return result.Receipts[0], true
}

// runWorker runs one fresh worker lifetime (a process restart) at a clock.
func (n *calendarAcceptanceNode) runWorker(at time.Time) error {
	n.t.Helper()
	worker := *n.runtime.Worker
	worker.Now = func() time.Time { return at }
	return worker.RunOnce(context.Background())
}

// deliverInvitation projects one received message and returns its invitations
// as the native invitation read reports them.
func (n *calendarAcceptanceNode) deliverInvitation(messageID, from, to, ics string) []clientapi.CalendarInvitation {
	n.t.Helper()
	ctx := context.Background()
	raw := "From: <" + from + ">\r\nTo: <" + to + ">\r\nSubject: Invitation\r\nMessage-ID: <" + messageID + "@fixture.example.test>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=invite\r\n\r\n--invite\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nYou are invited.\r\n--invite\r\nContent-Type: text/calendar; charset=utf-8; method=REQUEST\r\n\r\n" + ics + "\r\n--invite--\r\n"
	normalized, err := provider.NormalizeMIMEMessage(strings.NewReader(raw))
	if err != nil {
		n.t.Fatal(err)
	}
	decoded, err := provider.DecodeCalendarParts(strings.NewReader(raw))
	if err != nil || len(decoded) != 1 || len(normalized.CalendarParts) != 1 {
		n.t.Fatalf("invitation MIME parts = %d/%d %v", len(decoded), len(normalized.CalendarParts), err)
	}
	part := mail.CalendarPart{Path: normalized.CalendarParts[0].Path, Method: normalized.CalendarParts[0].Method, ContentType: normalized.CalendarParts[0].ContentType, Bytes: decoded[0].Bytes}
	n.revision++
	cursor := fmt.Sprintf("c%d", n.revision)
	delta := mail.ProviderDelta{LogicalMailbox: n.mailbox, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedCursor: n.cursor, ExpectedRevision: n.revision - 1, Revision: n.revision, Cursor: cursor,
		Messages:    []mail.Message{{ID: mail.MessageID(messageID), ThreadID: mail.ThreadID("thread-" + messageID), From: []mail.Address{{Mailbox: from}}, To: []mail.Address{{Mailbox: to}}, Subject: "Invitation", ReceivedAt: time.Now(), CalendarParts: []mail.CalendarPart{part}}},
		Memberships: []mail.Membership{{LogicalMailbox: n.mailbox, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, RawID: strconv.FormatUint(n.revision, 10), MessageID: mail.MessageID(messageID)}},
	}
	if _, err := n.repo.CommitProjectionDelta(ctx, n.principal.AccountID, delta); err != nil {
		n.t.Fatalf("commit invitation message: %v", err)
	}
	n.cursor = cursor
	result, err := n.service.CalendarInvitations(ctx, n.principal, clientapi.CalendarInvitationReadRequest{MessageIDs: []string{messageID}})
	if err != nil {
		n.t.Fatalf("invitation read: %v", err)
	}
	return result.Invitations
}

// commitMessage projects one ordinary mail message (no calendar parts).
func (n *calendarAcceptanceNode) commitMessage(messageID, from, to, subject string) {
	n.t.Helper()
	n.revision++
	cursor := fmt.Sprintf("c%d", n.revision)
	delta := mail.ProviderDelta{LogicalMailbox: n.mailbox, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedCursor: n.cursor, ExpectedRevision: n.revision - 1, Revision: n.revision, Cursor: cursor, BaselineComplete: true,
		Messages:    []mail.Message{{ID: mail.MessageID(messageID), ThreadID: mail.ThreadID("thread-" + messageID), Sender: from, Recipients: []string{to}, From: []mail.Address{{Mailbox: from}}, To: []mail.Address{{Mailbox: to}}, Subject: subject, Body: subject, ReceivedAt: time.Now().UTC()}},
		Memberships: []mail.Membership{{LogicalMailbox: n.mailbox, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, RawID: strconv.FormatUint(n.revision, 10), MessageID: mail.MessageID(messageID)}},
	}
	if _, err := n.repo.CommitProjectionDelta(context.Background(), n.principal.AccountID, delta); err != nil {
		n.t.Fatalf("commit mail message: %v", err)
	}
	n.cursor = cursor
}

func (n *calendarAcceptanceNode) readInvitations(messageID string) []clientapi.CalendarInvitation {
	n.t.Helper()
	result, err := n.service.CalendarInvitations(context.Background(), n.principal, clientapi.CalendarInvitationReadRequest{MessageIDs: []string{messageID}})
	if err != nil {
		n.t.Fatalf("invitation read: %v", err)
	}
	return result.Invitations
}

func (n *calendarAcceptanceNode) operationRows() int {
	n.t.Helper()
	pool, err := pgxpool.New(context.Background(), schemaURL(n.t, n.databaseURL, n.schema))
	if err != nil {
		n.t.Fatal(err)
	}
	defer pool.Close()
	var count int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_calendar_operations").Scan(&count); err != nil {
		n.t.Fatal(err)
	}
	return count
}

// scrubbedOperationRows counts retained operations whose frozen payloads were
// scrubbed on disconnect.
func (n *calendarAcceptanceNode) scrubbedOperationRows() int {
	n.t.Helper()
	pool, err := pgxpool.New(context.Background(), schemaURL(n.t, n.databaseURL, n.schema))
	if err != nil {
		n.t.Fatal(err)
	}
	defer pool.Close()
	var count int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_calendar_operations WHERE payload_scrubbed").Scan(&count); err != nil {
		n.t.Fatal(err)
	}
	return count
}

// calendarRunTag makes provider object names unique per test execution, so a
// server reused across runs never satisfies an assertion with stale data.
func calendarRunTag(prefix string) string {
	return strings.ReplaceAll(prefix, "-", "") + strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 36)
}

func problemCategory(err error) clientapi.NodeSyncProblem { return clientapi.ProblemCategory(err) }

func participation(v string) *calendar.Participation {
	p := calendar.Participation(v)
	return &p
}

// ---------------------------------------------------------------------------
// googleFixture: Google Calendar API v3 and OAuth token endpoint subset.

type googleFixture struct {
	t         *testing.T
	server    *httptest.Server
	primary   string
	mu        sync.Mutex
	calls     []string
	exchanges int
	events    map[string]string
}

func newGoogleFixture(t *testing.T, primary string, events map[string]string) *googleFixture {
	t.Helper()
	g := &googleFixture{t: t, primary: primary, events: events}
	g.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Header.Get("X-Fixture-Original-Host")
		g.mu.Lock()
		g.calls = append(g.calls, r.Method+" "+host+r.URL.Path)
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		prefix := "/calendar/v3/calendars/" + url.PathEscape(primary) + "/events"
		switch {
		case host == "oauth2.googleapis.com" && r.Method == "POST" && r.URL.Path == "/token":
			_ = r.ParseForm()
			if r.Form.Get("client_id") != calendarFixtureOAuthID || r.Form.Get("client_secret") != calendarFixtureSecret || r.Form.Get("code") == "" || r.Form.Get("redirect_uri") != calendarFixtureRedirect {
				w.WriteHeader(400)
				return
			}
			g.mu.Lock()
			g.exchanges++
			g.mu.Unlock()
			_, _ = io.WriteString(w, `{"access_token":"fixture-access-token","refresh_token":"fixture-refresh-token","expires_in":3600,"scope":"https://www.googleapis.com/auth/calendar.calendarlist.readonly https://www.googleapis.com/auth/calendar.events"}`)
		case host != "www.googleapis.com" || r.Header.Get("Authorization") != "Bearer fixture-access-token":
			w.WriteHeader(401)
		case r.Method == "GET" && r.URL.Path == "/calendar/v3/users/me/calendarList":
			_, _ = fmt.Fprintf(w, `{"items":[{"id":%q,"primary":true,"accessRole":"owner","summary":"Primary","timeZone":"UTC"}]}`, primary)
		case r.Method == "GET" && r.URL.EscapedPath() == prefix:
			items := []string{}
			if r.URL.Query().Get("syncToken") == "" {
				for _, e := range g.events {
					items = append(items, e)
				}
			}
			_, _ = fmt.Fprintf(w, `{"items":[%s],"nextSyncToken":"fixture-sync-1"}`, strings.Join(items, ","))
		case r.Method == "GET" && strings.HasPrefix(r.URL.EscapedPath(), prefix+"/"):
			id, _ := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), prefix+"/"))
			if e, ok := g.events[id]; ok {
				_, _ = io.WriteString(w, e)
				return
			}
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"error":{"code":404,"message":"Not Found"}}`)
		default:
			// Any import, insert or mutation is recorded and refused.
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(g.server.Close)
	return g
}

type googleRewrite struct {
	target *url.URL
	base   http.RoundTripper
}

func (r googleRewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.Header.Set("X-Fixture-Original-Host", req.URL.Hostname())
	out.URL.Scheme, out.URL.Host, out.Host = r.target.Scheme, r.target.Host, r.target.Host
	return r.base.RoundTrip(out)
}

func (g *googleFixture) client() *http.Client {
	target, _ := url.Parse(g.server.URL)
	return &http.Client{Timeout: 30 * time.Second, Transport: googleRewrite{target: target, base: g.server.Client().Transport}}
}

func (g *googleFixture) snapshot() (calls []string, exchanges int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...), g.exchanges
}

// testContentKeys is the package tests' one content key provider: every
// repository a test opens seals under it.
var testContentKeys = tenantkeystest.NewEphemeral()
