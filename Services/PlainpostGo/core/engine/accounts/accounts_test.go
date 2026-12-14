package accounts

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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// world is one test's fakes: a vault, a scripted token endpoint and Graph, a providertest IMAP/SMTP server,
// and one log of what happened in order (token calls, vault writes, SMTP/IMAP dials, Graph posts).
type world struct {
	t       *testing.T
	mu      sync.Mutex
	log     []string
	secrets map[host.SecretRef][]byte
	failPut error

	tokens []string // token answers in order (JSON); the last repeats
	graph  []int    // Graph sendMail statuses in order; the last repeats
	posts  int

	server *providertest.Server
	anchor []byte
	states []string
	engine *Engine
}

func (w *world) note(entry string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, entry)
}

func (w *world) entries() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.log...)
}

func revision(value []byte) uint64 {
	sum := sha256.Sum256(value)
	return binary.BigEndian.Uint64(sum[:8]) >> 11
}

func (w *world) Get(_ context.Context, ref host.SecretRef) ([]byte, error) {
	value, _, err := w.GetRevision(context.Background(), ref)
	return value, err
}

func (w *world) GetRevision(_ context.Context, ref host.SecretRef) ([]byte, uint64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	value, ok := w.secrets[ref]
	if !ok {
		return nil, 0, host.ErrSecretNotFound
	}
	return append([]byte(nil), value...), revision(value), nil
}

func (w *world) Put(ctx context.Context, ref host.SecretRef, value []byte) error {
	w.note("put " + string(value))
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failPut != nil {
		return w.failPut
	}
	w.secrets[ref] = append([]byte(nil), value...)
	return nil
}

func (w *world) PutIfRevision(ctx context.Context, ref host.SecretRef, value []byte, rev uint64) error {
	w.note("put " + string(value))
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failPut != nil {
		return w.failPut
	}
	current, ok := w.secrets[ref]
	if !ok || revision(current) != rev {
		return host.ErrSecretConflict
	}
	w.secrets[ref] = append([]byte(nil), value...)
	return nil
}

func (w *world) Delete(_ context.Context, ref host.SecretRef) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.secrets, ref)
	return nil
}

// RoundTrip answers the token endpoints and Graph from the script.
func (w *world) RoundTrip(request *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(request.Body)
	answer := func(status int, text string) *http.Response {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(text)), Request: request}
	}
	switch {
	case strings.HasSuffix(request.URL.Path, "/token"):
		form, _ := url.ParseQuery(string(body))
		w.note("token " + form.Get("refresh_token") + " " + form.Get("scope"))
		w.mu.Lock()
		next := w.tokens[0]
		if len(w.tokens) > 1 {
			w.tokens = w.tokens[1:]
		}
		w.mu.Unlock()
		status := 200
		if strings.HasPrefix(next, "!") {
			parts := strings.SplitN(next[1:], " ", 2)
			status, _ = strconv.Atoi(parts[0])
			next = parts[1]
		}
		return answer(status, next), nil
	case strings.HasSuffix(request.URL.Path, "/me/sendMail"):
		w.note("graph " + strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "))
		w.mu.Lock()
		w.posts++
		status := w.graph[0]
		if len(w.graph) > 1 {
			w.graph = w.graph[1:]
		}
		w.mu.Unlock()
		return answer(status, ""), nil
	}
	return answer(404, ""), nil
}

func answer(access, refresh, scope string) string {
	text := fmt.Sprintf(`{"access_token":%q,"token_type":"Bearer","expires_in":3600`, access)
	if refresh != "" {
		text += fmt.Sprintf(`,"refresh_token":%q`, refresh)
	}
	if scope != "" {
		text += fmt.Sprintf(`,"scope":%q`, scope)
	}
	return text + "}"
}

func newWorld(t *testing.T, options providertest.Options) *world {
	t.Helper()
	w := &world{t: t, secrets: map[host.SecretRef][]byte{}}
	certificate, der := testCertificate(t)
	w.anchor = der
	server, err := providertest.Serve(options, providertest.ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0", Certificate: &certificate})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	w.server = server
	dialer := net.Dialer{Timeout: 5 * time.Second}
	w.engine = New(Deps{
		Secrets: w,
		HTTP:    &http.Client{Transport: w},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			w.note("dial")
			return dialer.DialContext(ctx, network, address)
		},
		OnState: func(accountID string, state State, _ string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.states = append(w.states, accountID+" "+string(state))
		},
		AllowAnyOAuthServer: true,
	})
	return w
}

func (w *world) stateLog() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.states...)
}

func ref(t *testing.T, account string, kind host.SecretKind) host.SecretRef {
	t.Helper()
	r, err := host.NewDeviceSecretRef(account, kind)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (w *world) account(auth AuthKind) Account {
	imap, smtp := w.server.Endpoints()
	account := Account{
		ID: "acc_me_example_com", Email: "me@example.com", Username: "me@example.com",
		IMAP: Endpoint{Host: imap.Host, Port: imap.Port, Security: IMAPSecuritySSL},
		SMTP: Endpoint{Host: smtp.Host, Port: smtp.Port, Security: string(provider.SMTPSecuritySTARTTLS)},
		Auth: auth,
	}
	switch auth {
	case AuthPassword:
		account.IMAPPassword = ref(w.t, account.ID, host.SecretKindIMAPPassword)
		account.SMTPPassword = ref(w.t, account.ID, host.SecretKindSMTPPassword)
	case AuthOAuthGoogle:
		account.RefreshToken = ref(w.t, account.ID, host.SecretKindGoogleRefreshToken)
		account.ClientID = "client.apps.googleusercontent.com"
	case AuthOAuthMicrosoft:
		account.RefreshToken = ref(w.t, account.ID, host.SecretKindMicrosoftRefreshToken)
		account.ClientID = "00000000-0000-0000-0000-000000000001"
	}
	return account
}

func (w *world) register(auth AuthKind, secrets map[host.SecretKind]string) Account {
	w.t.Helper()
	account := w.account(auth)
	for kind, value := range secrets {
		w.secrets[ref(w.t, account.ID, kind)] = []byte(value)
	}
	if err := w.engine.Register(account); err != nil {
		w.t.Fatal(err)
	}
	return account
}

func (w *world) send(t *testing.T, message string) (SendResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return w.engine.Send(ctx, "acc_me_example_com", "me@example.com", []string{"you@example.com"}, []byte(message), SendOptions{TrustAnchorsDER: [][]byte{w.anchor}})
}

const testMessage = "From: me@example.com\r\nTo: you@example.com\r\nSubject: hi\r\n\r\nbody\r\n"

func providerFailureOf(t *testing.T, err error) *failure.ProviderFailure {
	t.Helper()
	var refused *ProviderError
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want a ProviderError", err)
	}
	return refused.Failure
}

func equalLog(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("log =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// A refused access token is dropped and refreshed once; the rotated refresh token is persisted before the
// retry dials the server.
func TestRejectedTokenRefreshesPersistsRotationThenRetriesOnce(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "A2"})
	w.tokens = []string{answer("A1", "", ""), answer("A2", "R2", googleMailScope)}
	w.register(AuthOAuthGoogle, map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "R1"})
	if _, err := w.send(t, testMessage); err != nil {
		t.Fatal(err)
	}
	equalLog(t, w.entries(), []string{"token R1 ", "dial", "token R1 ", "put R2", "dial"})
	if got := string(w.secrets[ref(t, "acc_me_example_com", host.SecretKindGoogleRefreshToken)]); got != "R2" {
		t.Fatalf("stored refresh token = %q, want R2", got)
	}
	if len(w.server.Submissions()) != 1 {
		t.Fatalf("submissions = %d, want 1", len(w.server.Submissions()))
	}
	// The cached token serves the next send without a token call.
	if _, err := w.send(t, testMessage); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.Join(w.entries(), "|"), "token"); n != 2 {
		t.Fatalf("token calls = %d, want 2 (the second send uses the cache)", n)
	}
}

// ENG-6: a rotation the vault can't take doesn't lose the rotated token, which the provider made the only live
// one: the send goes out with the new access token, the rotated token is kept on the entry and sent by the next
// refresh while the vault stays locked, and written before the refresh once the vault takes it.
func TestARotationTheVaultCantTakeIsKeptAndWrittenBeforeTheNextRefresh(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "A2"})
	w.tokens = []string{answer("A1", "", ""), answer("A2", "R2", ""), answer("A3", "", ""), answer("A4", "R3", "")}
	w.register(AuthOAuthGoogle, map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "R1"})
	refreshRef := ref(t, "acc_me_example_com", host.SecretKindGoogleRefreshToken)
	stored := func() string {
		w.mu.Lock()
		defer w.mu.Unlock()
		return string(w.secrets[refreshRef])
	}
	locked := errors.New("vault locked")
	w.mu.Lock()
	w.failPut = locked
	w.mu.Unlock()
	if _, err := w.send(t, testMessage); err != nil {
		t.Fatalf("the send failed on the vault: %v", err)
	}
	equalLog(t, w.entries(), []string{"token R1 ", "dial", "token R1 ", "put R2", "dial"})
	if len(w.server.Submissions()) != 1 {
		t.Fatal("the message didn't go out")
	}
	if got := stored(); got != "R1" {
		t.Fatalf("stored = %q, want R1 (the vault was locked)", got)
	}

	// The vault is still locked: the next refresh tries the write again, then sends the kept R2, not the dead R1.
	got, err := w.engine.Refresh(context.Background(), "acc_me_example_com", provider.OAuthGoogle, false)
	if err != nil || got.AccessToken != "A3" {
		t.Fatalf("refresh = %+v, %v", got, err)
	}
	equalLog(t, w.entries()[5:], []string{"put R2", "token R2 "})

	// The vault takes writes again: R2 is written before the refresh, which then reads it and stores R3.
	w.mu.Lock()
	w.failPut = nil
	w.mu.Unlock()
	got, err = w.engine.Refresh(context.Background(), "acc_me_example_com", provider.OAuthGoogle, false)
	if err != nil || got.AccessToken != "A4" {
		t.Fatalf("refresh = %+v, %v", got, err)
	}
	equalLog(t, w.entries()[7:], []string{"put R2", "token R2 ", "put R3"})
	if got := stored(); got != "R3" {
		t.Fatalf("stored = %q, want R3", got)
	}
}

// A rotation whose record changed meanwhile (another writer) is dropped, not written over it.
func TestRotationCompareAndSwapLosesToANewerRecord(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "A1"})
	w.register(AuthOAuthGoogle, map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "R1"})
	refreshRef := ref(t, "acc_me_example_com", host.SecretKindGoogleRefreshToken)
	w.tokens = []string{answer("A1", "R2", "")}
	// The token endpoint answers after another writer stored R9.
	w.engine.deps.HTTP = &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
		w.mu.Lock()
		w.secrets[refreshRef] = []byte("R9")
		w.mu.Unlock()
		return w.RoundTrip(request)
	})}
	if _, err := w.send(t, testMessage); err != nil {
		t.Fatal(err)
	}
	if got := string(w.secrets[refreshRef]); got != "R9" {
		t.Fatalf("stored = %q, want the other writer's R9", got)
	}
}

// R4 go-core 7: the caller cancelling right after the provider rotated (its answer is in) still stores the rotated
// token: the old one is already dead.
func TestRotationIsPersistedThoughTheCallerCancels(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "A1"})
	w.register(AuthOAuthGoogle, map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "R1"})
	refreshRef := ref(t, "acc_me_example_com", host.SecretKindGoogleRefreshToken)
	w.tokens = []string{answer("A1", "R2", "")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.engine.deps.HTTP = &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
		response, err := w.RoundTrip(request)
		cancel() // the answer is in: the provider has rotated
		return response, err
	})}
	_, _ = w.engine.Send(ctx, "acc_me_example_com", "me@example.com", []string{"you@example.com"}, []byte(testMessage), SendOptions{TrustAnchorsDER: [][]byte{w.anchor}})
	w.mu.Lock()
	got := string(w.secrets[refreshRef])
	w.mu.Unlock()
	if got != "R2" {
		t.Fatalf("stored refresh token = %q, want the rotated R2", got)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// A refreshed token the server refuses too marks the account needsSignIn; then nothing more goes out.
func TestRefreshedTokenRefusedAgainNeedsSignIn(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "never"})
	w.tokens = []string{answer("A1", "", ""), answer("A2", "", "")}
	w.register(AuthOAuthGoogle, map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "R1"})
	_, err := w.send(t, testMessage)
	if f := providerFailureOf(t, err); f.Kind != failure.AuthFailed {
		t.Fatalf("failure = %+v", f)
	}
	equalLog(t, w.stateLog(), []string{"acc_me_example_com needsSignIn"})
	before := len(w.entries())
	_, err = w.send(t, testMessage)
	if f := providerFailureOf(t, err); f.Kind != failure.AuthFailed || f.Message != NeedsSignInMessage {
		t.Fatalf("failure = %+v, want needs_sign_in", f)
	}
	if len(w.entries()) != before {
		t.Fatalf("a needsSignIn account did I/O: %v", w.entries()[before:])
	}
	// A new sign-in (RegisterAccount again) clears it.

	if err := w.engine.Register(w.account(AuthOAuthGoogle)); err != nil {
		t.Fatal(err)
	}
	equalLog(t, w.stateLog(), []string{"acc_me_example_com needsSignIn", "acc_me_example_com ok"})
}

func TestRefreshRefusalNeedsSignInButTransientDoesNot(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "A1"})
	w.tokens = []string{`!503 {"error":"server_error"}`}
	w.register(AuthOAuthGoogle, map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "R1"})
	_, err := w.send(t, testMessage)
	if f := providerFailureOf(t, err); f.Kind != failure.Unavailable {
		t.Fatalf("failure = %+v", f)
	}
	if len(w.stateLog()) != 0 {
		t.Fatalf("states = %v, want none for a transient refusal", w.stateLog())
	}
	w.tokens = []string{`!400 {"error":"invalid_grant"}`}
	_, err = w.send(t, testMessage)
	if f := providerFailureOf(t, err); f.Kind != failure.AuthFailed || f.Message != "invalid_grant" {
		t.Fatalf("failure = %+v", f)
	}
	equalLog(t, w.stateLog(), []string{"acc_me_example_com needsSignIn"})
}

func TestPasswordIsNeverRetried(t *testing.T) {
	w := newWorld(t, providertest.Options{Password: "right"})
	w.register(AuthPassword, map[host.SecretKind]string{host.SecretKindIMAPPassword: "right", host.SecretKindSMTPPassword: "wrong"})
	_, err := w.send(t, testMessage)
	if f := providerFailureOf(t, err); f.Kind != failure.AuthFailed {
		t.Fatalf("failure = %+v", f)
	}
	equalLog(t, w.entries(), []string{"dial"})
	if len(w.stateLog()) != 0 {
		t.Fatalf("states = %v: a refused password doesn't mark the account", w.stateLog())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	w.server.Deliver("INBOX", []byte(testMessage))
	w.server.Deliver("INBOX", []byte(testMessage))
	verified, err := w.engine.VerifyAccount(ctx, "acc_me_example_com", VerifyOptions{TrustAnchorsDER: [][]byte{w.anchor}})
	if err != nil || verified.MailboxCount == 0 || verified.BaselineUID != 2 {
		t.Fatalf("VerifyAccount = %+v, %v; want mailboxes and baseline UID 2", verified, err)
	}
}

func TestMissingSecretIsUnavailableThenOK(t *testing.T) {
	w := newWorld(t, providertest.Options{Password: "right"})
	w.register(AuthPassword, map[host.SecretKind]string{host.SecretKindIMAPPassword: "right"})
	_, err := w.send(t, testMessage)
	var missing *CredentialError
	if !errors.As(err, &missing) || !errors.Is(err, host.ErrSecretNotFound) {
		t.Fatalf("err = %v, want a missing credential", err)
	}
	w.secrets[ref(t, "acc_me_example_com", host.SecretKindSMTPPassword)] = []byte("right")
	if _, err := w.send(t, testMessage); err != nil {
		t.Fatal(err)
	}
	equalLog(t, w.stateLog(), []string{"acc_me_example_com unavailable", "acc_me_example_com ok"})
}

func TestVerifyIMAPInlineRefusedLogin(t *testing.T) {
	w := newWorld(t, providertest.Options{Password: "right"})
	imap, _ := w.server.Endpoints()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, f := VerifyIMAP(ctx, Endpoint{Host: imap.Host, Port: imap.Port, Security: IMAPSecuritySSL}, "me", "wrong", false, nil, VerifyOptions{TrustAnchorsDER: [][]byte{w.anchor}})
	if f == nil || f.Kind != failure.AuthFailed {
		t.Fatalf("failure = %+v, want authFailed", f)
	}
	_, f = VerifyIMAP(ctx, Endpoint{Host: imap.Host, Port: imap.Port, Security: IMAPSecuritySSL}, "me", "right", false, nil, VerifyOptions{})
	if f == nil || f.Kind != failure.TLS {
		t.Fatalf("failure = %+v, want tls without the anchor", f)
	}
}

const mailSendScope = "https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send"

func TestGraphFirst401RetriesOnceWithAFreshToken(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "E1"})
	w.tokens = []string{answer("G1", "", mailSendScope), answer("G2", "R2", mailSendScope)}
	w.graph = []int{401, 202}
	w.register(AuthOAuthMicrosoft, map[host.SecretKind]string{host.SecretKindMicrosoftRefreshToken: "R1"})
	result, err := w.send(t, testMessage)
	if err != nil || !result.ViaGraph || result.FinalReply != "Graph 202" {
		t.Fatalf("send = %+v, %v", result, err)
	}
	equalLog(t, w.entries(), []string{"token R1 " + microsoftGraphScope, "graph G1", "token R1 " + microsoftGraphScope, "put R2", "graph G2"})
}

func TestGraphSecond401IsAuthFailedWithoutSMTP(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "E1"})
	w.tokens = []string{answer("G1", "", mailSendScope), answer("G2", "", mailSendScope)}
	w.graph = []int{401, 401}
	w.register(AuthOAuthMicrosoft, map[host.SecretKind]string{host.SecretKindMicrosoftRefreshToken: "R1"})
	_, err := w.send(t, testMessage)
	if f := providerFailureOf(t, err); f.Kind != failure.AuthFailed || f.HTTPStatus != 401 {
		t.Fatalf("failure = %+v", f)
	}
	if w.posts != 2 || strings.Contains(strings.Join(w.entries(), "|"), "dial") {
		t.Fatalf("log = %v, want two posts and no SMTP", w.entries())
	}
}

func TestGraphRefusalFallsBackToSMTP(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "E1"})
	w.tokens = []string{answer("G1", "", mailSendScope), answer("E1", "", microsoftExchangeScope)}
	w.graph = []int{403}
	w.register(AuthOAuthMicrosoft, map[host.SecretKind]string{host.SecretKindMicrosoftRefreshToken: "R1"})
	result, err := w.send(t, testMessage)
	if err != nil || result.ViaGraph {
		t.Fatalf("send = %+v, %v; want SMTP", result, err)
	}
	equalLog(t, w.entries(), []string{"token R1 " + microsoftGraphScope, "graph G1", "token R1 " + microsoftExchangeScope, "dial"})
}

func TestGraphWithoutMailSendGoesStraightToSMTP(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "E1"})
	w.tokens = []string{answer("G1", "", "https://graph.microsoft.com/User.Read"), answer("E1", "", "")}
	w.graph = []int{202}
	w.register(AuthOAuthMicrosoft, map[host.SecretKind]string{host.SecretKindMicrosoftRefreshToken: "R1"})
	if result, err := w.send(t, testMessage); err != nil || result.ViaGraph || w.posts != 0 {
		t.Fatalf("send = %+v, %v, posts %d", result, err, w.posts)
	}
}

func TestSMTPAuthDisabledAfterGraphRefusal(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "E1", SMTPClientAuthDisabled: true})
	w.tokens = []string{answer("G1", "", mailSendScope), answer("E1", "", "")}
	w.graph = []int{400}
	w.register(AuthOAuthMicrosoft, map[host.SecretKind]string{host.SecretKindMicrosoftRefreshToken: "R1"})
	_, err := w.send(t, testMessage)
	if f := providerFailureOf(t, err); f.Kind != failure.AuthFailed || f.EnhancedCode != "5.7.139" {
		t.Fatalf("failure = %+v, want authFailed carrying 5.7.139", f)
	}
	// Too large for Graph, and SMTP AUTH off: the too-large copy.
	big := testMessage + strings.Repeat("a", provider.MicrosoftGraphMaxBodyBytes)
	_, err = w.send(t, big)
	if f := providerFailureOf(t, err); f.Kind != failure.TooLarge || f.EnhancedCode != "5.7.139" {
		t.Fatalf("failure = %+v, want tooLarge carrying 5.7.139", f)
	}
	if len(w.stateLog()) != 0 {
		t.Fatalf("states = %v: SMTP AUTH off isn't a sign-in problem", w.stateLog())
	}
}

func TestGraphThrottledAndUncertain(t *testing.T) {
	for status, kind := range map[int]failure.Kind{429: failure.Unavailable, 500: failure.Uncertain, 408: failure.Uncertain} {
		w := newWorld(t, providertest.Options{XOAuth2: true, Password: "E1"})
		w.tokens = []string{answer("G1", "", mailSendScope)}
		w.graph = []int{status}
		w.register(AuthOAuthMicrosoft, map[host.SecretKind]string{host.SecretKindMicrosoftRefreshToken: "R1"})
		_, err := w.send(t, testMessage)
		if f := providerFailureOf(t, err); f.Kind != kind || f.HTTPStatus != status {
			t.Fatalf("%d: failure = %+v, want %s", status, f, kind)
		}
		if strings.Contains(strings.Join(w.entries(), "|"), "dial") {
			t.Fatalf("%d went to SMTP", status)
		}
	}
}

func TestGraphTokenEndpointDownIsUnavailableNotSMTP(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "E1"})
	w.tokens = []string{`!503 {"error":"temporarily_unavailable"}`}
	w.register(AuthOAuthMicrosoft, map[host.SecretKind]string{host.SecretKindMicrosoftRefreshToken: "R1"})
	_, err := w.send(t, testMessage)
	if f := providerFailureOf(t, err); f.Kind != failure.Unavailable {
		t.Fatalf("failure = %+v", f)
	}
	if strings.Contains(strings.Join(w.entries(), "|"), "dial") || len(w.stateLog()) != 0 {
		t.Fatalf("log %v states %v", w.entries(), w.stateLog())
	}
}

func TestSendGraphAccountForm(t *testing.T) {
	w := newWorld(t, providertest.Options{})
	w.tokens = []string{answer("G1", "", ""), answer("G2", "", "")}
	w.graph = []int{401, 202}
	w.register(AuthOAuthMicrosoft, map[host.SecretKind]string{host.SecretKindMicrosoftRefreshToken: "R1"})
	answer, err := w.engine.SendGraph(context.Background(), "acc_me_example_com", []byte(testMessage))
	if err != nil || answer.Status != 202 || w.posts != 2 {
		t.Fatalf("SendGraph = %+v, %v, posts %d", answer, err, w.posts)
	}
	if _, err := w.engine.SendGraph(context.Background(), "acc_nobody", []byte(testMessage)); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("err = %v", err)
	}
}

func TestRefreshAccountForm(t *testing.T) {
	w := newWorld(t, providertest.Options{})
	w.tokens = []string{answer("A1", "R2", microsoftExchangeScope)}
	w.register(AuthOAuthMicrosoft, map[host.SecretKind]string{host.SecretKindMicrosoftRefreshToken: "R1"})
	tokens, err := w.engine.Refresh(context.Background(), "acc_me_example_com", provider.OAuthMicrosoft, false)
	if err != nil || tokens.AccessToken != "A1" || tokens.RefreshToken != "" || tokens.ExpiresAt.IsZero() {
		t.Fatalf("Refresh = %+v, %v", tokens, err)
	}
	if got := string(w.secrets[ref(t, "acc_me_example_com", host.SecretKindMicrosoftRefreshToken)]); got != "R2" {
		t.Fatalf("stored = %q", got)
	}
	if _, err := w.engine.Refresh(context.Background(), "acc_me_example_com", provider.OAuthGoogle, false); !errors.Is(err, ErrWrongAuth) {
		t.Fatalf("err = %v", err)
	}
}

func TestRegisterValidates(t *testing.T) {
	w := newWorld(t, providertest.Options{})
	bad := w.account(AuthPassword)
	bad.SMTPPassword = ref(t, "acc_other", host.SecretKindSMTPPassword)
	if err := w.engine.Register(bad); !errors.Is(err, ErrInvalidAccount) {
		t.Fatalf("a ref of another account: err = %v", err)
	}
	strict := New(Deps{Secrets: w})
	if err := strict.Register(w.account(AuthOAuthGoogle)); !errors.Is(err, ErrInvalidAccount) {
		t.Fatalf("a Google account on 127.0.0.1: err = %v", err)
	}
	google := w.account(AuthOAuthGoogle)
	google.IMAP = Endpoint{Host: "imap.gmail.com", Port: 993, Security: IMAPSecuritySSL}
	google.SMTP = Endpoint{Host: "smtp.gmail.com", Port: 465, Security: string(provider.SMTPSecurityImplicitTLS)}
	if err := strict.Register(google); err != nil {
		t.Fatal(err)
	}
	if removed, ok, err := strict.Remove(context.Background(), google.ID); err != nil || !ok || removed.ID != google.ID {
		t.Fatal("Remove didn't find it")
	}
	if _, ok := strict.Account(google.ID); ok {
		t.Fatal("still registered")
	}
}

func TestMessageCarryingEnvelope(t *testing.T) {
	message := []byte("To: A <a@example.com>\r\nCc: b@example.com\r\nSubject: x\r\n\r\nbody")
	got, ok := MessageCarryingEnvelope(message, []string{"a@example.com", "B@example.com", "c@example.com", "c@example.com", "xa@example.com"})
	want := "To: A <a@example.com>\r\nCc: b@example.com\r\nSubject: x\r\nBcc: c@example.com, xa@example.com\r\n\r\nbody"
	if !ok || string(got) != want {
		t.Fatalf("got %q", got)
	}
	if got, ok := MessageCarryingEnvelope(message, []string{"a@example.com"}); !ok || !bytes.Equal(got, message) {
		t.Fatal("a message naming every recipient changed")
	}
	if _, ok := MessageCarryingEnvelope([]byte("no header block"), nil); ok {
		t.Fatal("no header block accepted")
	}
	var many []string
	for i := 0; i < 6; i++ {
		many = append(many, fmt.Sprintf("someone-%d@example.com", i))
	}
	folded, _ := MessageCarryingEnvelope([]byte("Subject: x\r\n\r\nb"), many)
	for _, line := range strings.Split(string(folded), "\r\n") {
		if len(line) > 78 {
			t.Fatalf("unfolded line %q", line)
		}
	}
}

func testCertificate(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"}, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, der
}
