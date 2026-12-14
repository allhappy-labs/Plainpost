package ffi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The provider requests through the ABI logic: the role allow-list, call refusals, SendSMTP against
// the in-core fixture server (implicit TLS, STARTTLS, onThisMac; PLAIN and XOAUTH2; a failure per
// phase), parallel sends, message files, cancellation, timeouts, and SendGraph/OAuth/detection
// against local fakes.

// networkRequests is one well-formed request of every network kind.
var networkRequests = map[string]string{
	api.SendSMTPKind:        `{"kind":"SendSMTP","endpoint":{"host":"127.0.0.1","port":9,"security":"startTLS"},"auth":{"kind":"plain","username":"u","password":"p"},"envelope":{"from":"a@example.invalid","to":["b@example.invalid"]},"message":{"inlineBase64":"aGk="}}`,
	api.SendGraphKind:       `{"kind":"SendGraph","accessToken":"t","message":{"inlineBase64":"aGk="},"saveToSentItems":true}`,
	api.OAuthExchangeKind:   `{"kind":"OAuthExchange","provider":"google","code":"c","verifier":"` + strings.Repeat("v", 43) + `","redirectURI":"x:/y","clientID":"bad"}`,
	api.OAuthRefreshKind:    `{"kind":"OAuthRefresh","provider":"google","refreshToken":"r","clientID":"bad"}`,
	api.GoogleProfileKind:   `{"kind":"GoogleProfile","accessToken":"bad\ntoken"}`,
	api.MicrosoftVerifyKind: `{"kind":"MicrosoftVerify","accessToken":"bad\ntoken"}`,
	api.DetectProviderKind:  `{"kind":"DetectProvider","email":"someone@icloud.com"}`,
	api.VerifyIMAPKind:      `{"kind":"VerifyIMAP","endpoint":{"host":"127.0.0.1","port":9,"security":"ssl"},"auth":{"kind":"plain","username":"u","password":"p"}}`,
}

func TestReaderNetworkAllowListIsPinned(t *testing.T) {
	var allowed []string
	for kind, ok := range readerNetworkAllowList {
		if ok {
			allowed = append(allowed, kind)
		}
	}
	sort.Strings(allowed)
	if want := []string{"DetectProvider", "GoogleProfile", "OAuthExchange"}; !reflect.DeepEqual(allowed, want) {
		t.Fatalf("reader allow-list = %v, want %v (plan, Changes to the spec #4)", allowed, want)
	}
	if len(networkRequests) != len(defaultNetworkTimeouts) {
		t.Fatalf("%d network kinds tested, %d have timeouts", len(networkRequests), len(defaultNetworkTimeouts))
	}
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"role": "reader"}, events.host())
	var callID uint64
	for kind, request := range networkRequests {
		callID++
		submitJSON(handle, callID, `{"request":`+request+`}`)
		response := events.callResult(t, callID)
		forbidden := !response.Ok && response.Error.Code == api.CoreErrorCodeForbidden
		if forbidden == readerNetworkAllowList[kind] {
			t.Errorf("reader submit %s: %+v (allowed %v)", kind, response.Error, readerNetworkAllowList[kind])
		}
	}
}

func TestNetworkRequestsAreRefusedOnCall(t *testing.T) {
	for _, role := range []string{"writer", "reader"} {
		handle, _ := openCore(t, map[string]any{"role": role}, Host{})
		for kind, request := range networkRequests {
			response := decodeResponse(t, Call(handle, []byte(`{"request":`+request+`}`)))
			if response.Ok || response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
				t.Errorf("%s call %s = %+v, want unsupported_request", role, kind, response)
			}
		}
	}
}

// fixture starts an in-core SMTP fixture and returns its port and certificate (base64 DER).
func startFixture(t *testing.T, handle int64, security, mechanism, failAt string) (int64, int64, string) {
	t.Helper()
	request := map[string]any{"kind": "DebugStartSMTPFixture", "security": security, "mechanism": mechanism, "username": "user@example.invalid", "secret": "synthetic-secret"}
	if failAt != "" {
		request["failAt"] = failAt
	}
	raw, _ := json.Marshal(map[string]any{"request": request})
	response := decodeResponse(t, Call(handle, raw))
	if !response.Ok || response.Result.DebugSMTPFixtureStarted == nil {
		t.Fatalf("fixture didn't start: %+v", response.Error)
	}
	started := response.Result.DebugSMTPFixtureStarted
	return started.FixtureID, started.Port, started.CertificateDER
}

func fixtureMessages(t *testing.T, handle, fixtureID int64) []api.DebugSMTPFixtureMessage {
	t.Helper()
	response := decodeResponse(t, Call(handle, []byte(fmt.Sprintf(`{"request":{"kind":"DebugSMTPFixtureReport","fixtureID":%d}}`, fixtureID))))
	if !response.Ok {
		t.Fatalf("report: %+v", response.Error)
	}
	return response.Result.DebugSMTPFixtureReportResult.Messages
}

type smtpCase struct {
	security, mechanism string
	port                int64
	anchor              string
	message             map[string]any
	extra               map[string]any
}

func sendSMTPRequest(c smtpCase) string {
	auth := map[string]any{"kind": "plain", "username": "user@example.invalid", "password": "synthetic-secret"}
	if c.mechanism == "xoauth2" {
		auth = map[string]any{"kind": "xoauth2", "username": "user@example.invalid", "accessToken": "synthetic-secret"}
	}
	message := c.message
	if message == nil {
		message = map[string]any{"inlineBase64": base64.StdEncoding.EncodeToString([]byte("Subject: fixture\n\n.dot line\nbody\n"))}
	}
	request := map[string]any{
		"kind": "SendSMTP", "endpoint": map[string]any{"host": "127.0.0.1", "port": c.port, "security": c.security},
		"auth": auth, "envelope": map[string]any{"from": "user@example.invalid", "to": []string{"recipient@example.invalid"}},
		"message": message, "timeouts": map[string]any{"commandSeconds": 10, "finalReplySeconds": 10},
	}
	if c.anchor != "" {
		request["trustAnchorsDER"] = []string{c.anchor}
	}
	for key, value := range c.extra {
		request[key] = value
	}
	raw, _ := json.Marshal(map[string]any{"request": request})
	return string(raw)
}

func submitAndWait(t *testing.T, handle int64, events *recorder, callID uint64, request string) api.ResponseEnvelope {
	t.Helper()
	submitJSON(handle, callID, request)
	return events.callResult(t, callID)
}

func TestSendSMTPThroughFixtures(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"debugHooks": true, "allowTestAnchors": true}, events.host())
	callID := uint64(100)
	for _, security := range []string{"implicitTLS", "startTLS", "onThisMac"} {
		for _, mechanism := range []string{"plain", "xoauth2"} {
			fixtureID, port, der := startFixture(t, handle, security, mechanism, "")
			anchor := der
			if security == "onThisMac" {
				anchor = ""
			}
			callID++
			response := submitAndWait(t, handle, events, callID, sendSMTPRequest(smtpCase{security: security, mechanism: mechanism, port: port, anchor: anchor}))
			if !response.Ok || response.Result.SendSMTPResult == nil {
				t.Fatalf("%s/%s: %+v", security, mechanism, response.Error)
			}
			if !strings.HasPrefix(response.Result.SendSMTPResult.FinalReply, "250") {
				t.Errorf("%s/%s final reply %q", security, mechanism, response.Result.SendSMTPResult.FinalReply)
			}
			messages := fixtureMessages(t, handle, fixtureID)
			if len(messages) != 1 {
				t.Fatalf("%s/%s: %d messages", security, mechanism, len(messages))
			}
			data, _ := base64.StdEncoding.DecodeString(messages[0].DataBase64)
			if want := "Subject: fixture\r\n\r\n.dot line\r\nbody\r\n"; string(data) != want {
				t.Errorf("%s/%s data %q, want %q (CRLF, dot-stuffed on the wire)", security, mechanism, data, want)
			}
			if messages[0].From != "user@example.invalid" || !reflect.DeepEqual(messages[0].To, []string{"recipient@example.invalid"}) {
				t.Errorf("%s/%s envelope %+v", security, mechanism, messages[0])
			}
		}
	}
}

func TestSendSMTPFailurePerPhase(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"debugHooks": true, "allowTestAnchors": true}, events.host())
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	closedPort := int64(closed.Addr().(*net.TCPAddr).Port)
	_ = closed.Close()
	cases := []struct {
		name, mechanism, failAt string
		noAnchor, closedPort    bool
		want                    api.ProviderFailure
	}{
		{name: "connect refused", mechanism: "plain", closedPort: true, want: api.ProviderFailure{Kind: "unavailable", Phase: phase("connect")}},
		{name: "untrusted certificate", mechanism: "plain", noAnchor: true, want: api.ProviderFailure{Kind: "tls", Phase: phase("tls")}},
		{name: "plain credential refused", mechanism: "plain", failAt: "authRejected", want: api.ProviderFailure{Kind: "authFailed", Phase: phase("auth"), SMTPCode: i64(535), EnhancedCode: str("5.7.8"), Message: str("535 5.7.8 Authentication credentials invalid")}},
		{name: "xoauth2 challenge", mechanism: "xoauth2", failAt: "xoauth2Challenge", want: api.ProviderFailure{Kind: "authFailed", Phase: phase("auth"), SMTPCode: i64(535), EnhancedCode: str("5.7.8"), Message: str("535 5.7.8 Username and Password not accepted")}},
		{name: "recipient refused", mechanism: "plain", failAt: "rcptRejected", want: api.ProviderFailure{Kind: "recipientRejected", Phase: phase("rcpt"), SMTPCode: i64(550), EnhancedCode: str("5.1.1"), Address: str("recipient@example.invalid"), Message: str("550 5.1.1 No such user")}},
		{name: "message refused", mechanism: "plain", failAt: "finalRejected", want: api.ProviderFailure{Kind: "rejected", Phase: phase("final"), SMTPCode: i64(554), EnhancedCode: str("5.6.0"), Message: str("554 5.6.0 Message rejected")}},
		{name: "dropped before the final reply", mechanism: "plain", failAt: "dropBeforeFinal", want: api.ProviderFailure{Kind: "uncertain", Phase: phase("final")}},
	}
	for index, c := range cases {
		_, port, der := startFixture(t, handle, "implicitTLS", c.mechanism, c.failAt)
		if c.closedPort {
			port = closedPort
		}
		if c.noAnchor {
			der = ""
		}
		response := submitAndWait(t, handle, events, uint64(200+index), sendSMTPRequest(smtpCase{security: "implicitTLS", mechanism: c.mechanism, port: port, anchor: der}))
		if response.Ok || response.Error.Code != api.CoreErrorCodeProviderFailure || response.Error.ProviderFailure == nil {
			t.Fatalf("%s: %+v", c.name, response)
		}
		if got := *response.Error.ProviderFailure; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: failure = %s, want %s", c.name, describe(got), describe(c.want))
		}
	}
}

func TestParallelSendsDontRace(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"debugHooks": true, "allowTestAnchors": true}, events.host())
	fixtureID, port, der := startFixture(t, handle, "startTLS", "plain", "")
	const sends = 16
	var wg sync.WaitGroup
	for i := range sends {
		wg.Add(1)
		go func() {
			defer wg.Done()
			submitJSON(handle, uint64(300+i), sendSMTPRequest(smtpCase{security: "startTLS", mechanism: "plain", port: port, anchor: der}))
		}()
	}
	wg.Wait()
	for i := range sends {
		if response := events.callResult(t, uint64(300+i)); !response.Ok {
			t.Errorf("send %d: %+v", i, response.Error)
		}
	}
	if got := len(fixtureMessages(t, handle, fixtureID)); got != sends {
		t.Fatalf("fixture got %d messages, want %d", got, sends)
	}
}

func TestSendSMTPReadsATmpFile(t *testing.T) {
	events := newRecorder()
	handle, dir := openCore(t, map[string]any{"debugHooks": true}, events.host())
	fixtureID, port, _ := startFixture(t, handle, "onThisMac", "plain", "")
	tmp := filepath.Join(dir, TmpDirName)
	if info, err := os.Lstat(tmp); err != nil || !info.IsDir() {
		t.Fatalf("open didn't make %s: %v", tmp, err)
	}
	big := "Subject: big\r\n\r\n" + strings.Repeat("0123456789abcdef\r\n", 8<<10) // 144 KiB, over the inline cap
	path := filepath.Join(tmp, "writer-big.eml")
	if err := os.WriteFile(path, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	response := submitAndWait(t, handle, events, 400, sendSMTPRequest(smtpCase{security: "onThisMac", mechanism: "plain", port: port, message: map[string]any{"path": path}}))
	if !response.Ok {
		t.Fatalf("tmp file send: %+v", response.Error)
	}
	messages := fixtureMessages(t, handle, fixtureID)
	if data, _ := base64.StdEncoding.DecodeString(messages[0].DataBase64); string(data) != big {
		t.Fatalf("fixture got %d bytes, want %d", len(data), len(big))
	}
	if !exists(path) {
		t.Fatal("the core deleted the host's file: the host deletes it")
	}

	// Refused: elsewhere, a subdirectory, another role's name, a symlink, a non-regular file, too much inline.
	other := filepath.Join(t.TempDir(), "writer-x.eml")
	_ = os.WriteFile(other, []byte(big), 0o600)
	_ = os.Mkdir(filepath.Join(tmp, "sub"), 0o700)
	_ = os.WriteFile(filepath.Join(tmp, "sub", "writer-x.eml"), []byte(big), 0o600)
	_ = os.WriteFile(filepath.Join(tmp, "reader-x.eml"), []byte(big), 0o600)
	_ = os.Symlink(other, filepath.Join(tmp, "writer-link.eml"))
	_ = os.Mkdir(filepath.Join(tmp, "writer-dir.eml"), 0o700)
	refused := map[string]map[string]any{
		"outside tmp":      {"path": other},
		"dotdot":           {"path": tmp + "/../tmp/writer-big.eml"},
		"subdirectory":     {"path": filepath.Join(tmp, "sub", "writer-x.eml")},
		"other role":       {"path": filepath.Join(tmp, "reader-x.eml")},
		"symlink":          {"path": filepath.Join(tmp, "writer-link.eml")},
		"directory":        {"path": filepath.Join(tmp, "writer-dir.eml")},
		"missing":          {"path": filepath.Join(tmp, "writer-missing.eml")},
		"relative":         {"path": "tmp/writer-big.eml"},
		"inline over 64 K": {"inlineBase64": base64.StdEncoding.EncodeToString(make([]byte, 64<<10+1))},
	}
	callID := uint64(410)
	for name, message := range refused {
		callID++
		response := submitAndWait(t, handle, events, callID, sendSMTPRequest(smtpCase{security: "onThisMac", mechanism: "plain", port: port, message: message}))
		if response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
			t.Errorf("%s: %+v, want invalid_request", name, response)
		}
	}
}

func TestSymlinkedTmpDirIsRefused(t *testing.T) {
	dir := t.TempDir()
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(dir, TmpDirName)); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(elsewhere, "writer-a.eml"), []byte("Subject: x\r\n\r\nx"), 0o600)
	c := &core{config: api.Config{DataDir: dir, Role: api.CoreRoleWriter}}
	if _, err := c.readMessageFile(filepath.Join(dir, TmpDirName, "writer-a.eml")); err == nil {
		t.Fatal("a symlinked tmp directory was read")
	}
}

func TestOpenSweepsOldTmpFilesOfItsRole(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, TmpDirName)
	_ = os.Mkdir(tmp, 0o700)
	old := time.Now().Add(-2 * time.Hour)
	files := map[string]bool{ // name → kept
		"writer-old.eml":   false,
		"writer-fresh.eml": true,
		"reader-old.eml":   true, // the other role's
		"other-old.txt":    true,
	}
	for name := range files {
		path := filepath.Join(tmp, name)
		_ = os.WriteFile(path, []byte("x"), 0o600)
		if name != "writer-fresh.eml" {
			_ = os.Chtimes(path, old, old)
		}
	}
	raw, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": dir})
	handle := Open(raw, Host{})
	if handle <= 0 {
		t.Fatalf("open = %d", handle)
	}
	Close(handle)
	for name, kept := range files {
		if exists(filepath.Join(tmp, name)) != kept {
			t.Errorf("%s kept = %v, want %v", name, !kept, kept)
		}
	}
}

// silentServer accepts connections and never says anything.
func silentServer(t *testing.T) int64 {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		mu.Lock()
		for _, conn := range conns {
			_ = conn.Close()
		}
		mu.Unlock()
	})
	return int64(listener.Addr().(*net.TCPAddr).Port)
}

func TestCancelSubmitEndsASend(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	port := silentServer(t)
	submitJSON(handle, 500, sendSMTPRequest(smtpCase{security: "onThisMac", mechanism: "plain", port: port}))
	started := time.Now()
	time.Sleep(100 * time.Millisecond)
	if response := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"CancelSubmit","callID":500}}`))); !response.Ok {
		t.Fatalf("CancelSubmit: %+v", response.Error)
	}
	response := events.callResult(t, 500)
	if response.Ok || response.Error.ProviderFailure == nil || response.Error.ProviderFailure.Kind != "cancelled" {
		t.Fatalf("cancelled send = %+v", response)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the cancel took %v", elapsed)
	}
}

func TestRequestTimeoutEndsASend(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	port := silentServer(t)
	started := time.Now()
	response := submitAndWait(t, handle, events, 510, sendSMTPRequest(smtpCase{security: "onThisMac", mechanism: "plain", port: port, extra: map[string]any{"timeoutSeconds": 1}}))
	if response.Ok || response.Error.ProviderFailure == nil || response.Error.ProviderFailure.Kind != "timeout" {
		t.Fatalf("timed-out send = %+v", response)
	}
	if elapsed := time.Since(started); elapsed < time.Second || elapsed > 5*time.Second {
		t.Fatalf("answered after %v, want about 1 s", elapsed)
	}
}

func TestCloseCancelsARunningSend(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	port := silentServer(t)
	submitJSON(handle, 520, sendSMTPRequest(smtpCase{security: "onThisMac", mechanism: "plain", port: port}))
	time.Sleep(100 * time.Millisecond)
	started := time.Now()
	Close(handle)
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("Close waited %v for a send", elapsed)
	}
	if response := events.callResult(t, 520); response.Ok || response.Error.ProviderFailure.Kind != "cancelled" {
		t.Fatalf("send during close = %+v", response)
	}
}

// httpFake answers the core's fixed provider endpoints (Google, Microsoft, Graph) from handler,
// over TLS, by sending every request the core's HTTP client makes to one local server.
func httpFake(t *testing.T, handle int64, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	target, _ := url.Parse(server.URL)
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, target.Host)
		},
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "example.com", MinVersion: tls.VersionTLS12},
	}
	c := lookup(handle)
	c.provider.http = &http.Client{Transport: transport}
}

func TestOAuthAndGraphThroughAFake(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	var mu sync.Mutex
	var seen []string
	httpFake(t, handle, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.Host+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Host == "oauth2.googleapis.com" && strings.Contains(string(body), "grant_type=refresh_token"):
			_, _ = io.WriteString(w, `{"access_token":"synthetic-access","token_type":"Bearer","expires_in":3599,"scope":"https://mail.google.com/"}`)
		case r.Host == "oauth2.googleapis.com":
			_, _ = io.WriteString(w, `{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","token_type":"Bearer","expires_in":3599,"scope":"https://mail.google.com/"}`)
		case r.Host == "gmail.googleapis.com":
			_, _ = io.WriteString(w, `{"emailAddress":"Someone@Gmail.com"}`)
		case r.Host == "login.microsoftonline.com":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
		case r.Host == "graph.microsoft.com" && r.URL.Path == "/v1.0/me":
			_, _ = io.WriteString(w, `{"mail":"someone@contoso.example","userPrincipalName":"someone@contoso.example"}`)
		case r.Host == "graph.microsoft.com" && r.URL.Path == "/v1.0/me/sendMail":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	const googleClient = "1234567890-abcdefghijklmnopqrstuvwxyz012345.apps.googleusercontent.com"
	exchange := submitAndWait(t, handle, events, 600, `{"request":{"kind":"OAuthExchange","provider":"google","code":"4/synthetic-code","verifier":"`+strings.Repeat("v", 43)+`","redirectURI":"com.example.app:/oauth2redirect","clientID":"`+googleClient+`"}}`)
	if !exchange.Ok || exchange.Result.OAuthTokens == nil || exchange.Result.OAuthTokens.RefreshToken == nil || *exchange.Result.OAuthTokens.RefreshToken != "synthetic-refresh" {
		t.Fatalf("exchange = %+v %+v", exchange.Result, exchange.Error)
	}
	tokens := exchange.Result.OAuthTokens
	if !reflect.DeepEqual(tokens.Scopes, []string{"https://mail.google.com/"}) || tokens.ExpiresAtUnixSeconds < time.Now().Unix()+3000 {
		t.Errorf("tokens = %+v", tokens)
	}
	refresh := submitAndWait(t, handle, events, 601, `{"request":{"kind":"OAuthRefresh","provider":"google","refreshToken":"synthetic-refresh","clientID":"`+googleClient+`"}}`)
	if !refresh.Ok || refresh.Result.OAuthTokens.RefreshToken != nil {
		t.Fatalf("refresh (not rotated) = %+v %+v", refresh.Result, refresh.Error)
	}
	// The address comes back as Gmail wrote it; the apps lower-case it (GoogleOAuthTokenClient).
	profile := submitAndWait(t, handle, events, 602, `{"request":{"kind":"GoogleProfile","accessToken":"synthetic-access"}}`)
	if !profile.Ok || profile.Result.GoogleProfileResult.EmailAddress != "Someone@Gmail.com" {
		t.Fatalf("profile = %+v %+v", profile.Result, profile.Error)
	}
	microsoft := submitAndWait(t, handle, events, 603, `{"request":{"kind":"OAuthRefresh","provider":"microsoft","refreshToken":"synthetic-refresh","clientID":"00000000-0000-0000-0000-000000000001","resource":"graph"}}`)
	if microsoft.Ok || microsoft.Error.ProviderFailure == nil {
		t.Fatalf("microsoft refresh = %+v", microsoft)
	}
	if got, want := *microsoft.Error.ProviderFailure, (api.ProviderFailure{Kind: "authFailed", Phase: phase("http"), HTTPStatus: i64(400), RequestWritten: boolean(true), Message: str("invalid_grant")}); !reflect.DeepEqual(got, want) {
		t.Errorf("microsoft refresh failure = %s, want %s", describe(got), describe(want))
	}
	verify := submitAndWait(t, handle, events, 604, `{"request":{"kind":"MicrosoftVerify","accessToken":"synthetic-graph"}}`)
	if !verify.Ok || verify.Result.MicrosoftVerifyResult.EmailAddress != "someone@contoso.example" {
		t.Fatalf("verify = %+v %+v", verify.Result, verify.Error)
	}
	graph := submitAndWait(t, handle, events, 605, `{"request":{"kind":"SendGraph","accessToken":"synthetic-graph","message":{"inlineBase64":"`+base64.StdEncoding.EncodeToString([]byte("Subject: g\r\n\r\nbody"))+`"},"saveToSentItems":true}}`)
	if !graph.Ok || graph.Result.SendGraphResult == nil {
		t.Fatalf("graph = %+v", graph)
	}
	if got := *graph.Result.SendGraphResult; got.Status != 429 || !got.RequestWritten || got.RetryAfterSeconds == nil || *got.RetryAfterSeconds != 30 {
		t.Errorf("graph result = %+v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 6 {
		t.Errorf("fake saw %v", seen)
	}
}

type fakeResolver struct{ mx map[string][]*net.MX }

func (f fakeResolver) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	if records, ok := f.mx[strings.TrimSuffix(name, ".")]; ok {
		return records, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

func (fakeResolver) LookupSRV(_ context.Context, _, _, name string) (string, []*net.SRV, error) {
	return "", nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

func TestDetectProviderThroughFakeDNS(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"role": "reader"}, events.host())
	c := lookup(handle)
	c.provider.detect.DNS = fakeResolver{mx: map[string][]*net.MX{"workspace.example": {{Host: "aspmx.l.google.com.", Pref: 1}}}}
	c.provider.detect.HTTP = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("no HTTP in this test")
	})}
	response := submitAndWait(t, handle, events, 700, `{"request":{"kind":"DetectProvider","email":"someone@workspace.example"}}`)
	if !response.Ok || response.Result.DetectProviderResult == nil {
		t.Fatalf("detect = %+v", response)
	}
	result := response.Result.DetectProviderResult
	if !result.Found || result.Profile.Route != api.SetupRouteGoogle || result.Profile.Workspace == nil || !*result.Profile.Workspace {
		t.Fatalf("detect result = %+v", result)
	}
	unknown := submitAndWait(t, handle, events, 701, `{"request":{"kind":"DetectProvider","email":"someone@nothing.example"}}`)
	if !unknown.Ok || unknown.Result.DetectProviderResult.Found || unknown.Result.DetectProviderResult.Profile.Settings.IMAP.Host != "imap.nothing.example" {
		t.Fatalf("unknown domain = %+v", unknown.Result)
	}
}

func TestDetectProviderScriptedHook(t *testing.T) {
	scripted := `{"request":{"kind":"DebugDetectProviderScripted","caseJSON":"{\"email\":\"a@custom.example\",\"world\":{\"mx\":{\"custom.example\":{\"records\":[{\"preference\":10,\"host\":\"mailserver.purelymail.com.\"}]}}}}"}}`
	events := newRecorder()
	plain, _ := openCore(t, map[string]any{"role": "reader"}, events.host())
	if response := submitAndWait(t, plain, events, 800, scripted); response.Ok || response.Error.Code != api.CoreErrorCodeDebugDisabled {
		t.Fatalf("without debugHooks = %+v", response)
	}
	debug, _ := openCore(t, map[string]any{"role": "reader", "debugHooks": true}, events.host())
	if response := decodeResponse(t, Call(debug, []byte(scripted))); response.Ok || response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
		t.Fatalf("call = %+v, want unsupported_request", response)
	}
	response := submitAndWait(t, debug, events, 801, scripted)
	if !response.Ok || response.Result.DebugDetectProviderScriptedResult == nil {
		t.Fatalf("scripted = %+v", response)
	}
	result := response.Result.DebugDetectProviderScriptedResult
	if !result.Found || result.Profile.Route != api.SetupRoutePassword || result.Profile.Settings.IMAP.Host != "imap.purelymail.com" ||
		len(result.DnsQueries) != 1 || result.DnsQueries[0] != "custom.example" || len(result.HTTPRequests) != 0 {
		t.Fatalf("scripted result = %+v", result)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTheCoreHTTPClientIsItsOwn(t *testing.T) {
	handle, _ := openCore(t, nil, Host{})
	c := lookup(handle)
	if c.provider.http.Transport == nil || c.provider.http.Transport == http.DefaultTransport {
		t.Fatal("the core's HTTP client uses net/http's default transport")
	}
	if c.provider.transport.Proxy != nil || c.provider.transport.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatal("the core's transport reads a proxy or allows TLS below 1.2")
	}
	if c.provider.detect.HTTP.Transport != c.provider.transport {
		t.Fatal("detection doesn't share the core's transport")
	}
}

func phase(value string) *api.ProviderFailurePhase {
	p := api.ProviderFailurePhase(value)
	return &p
}
func i64(value int64) *int64   { return &value }
func str(value string) *string { return &value }
func boolean(value bool) *bool { return &value }
func describe(f api.ProviderFailure) string {
	raw, _ := json.Marshal(f)
	return string(raw)
}
