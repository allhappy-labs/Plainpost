package ffi

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The account requests through the ABI: RegisterAccount, the SecretStore host requests a fake vault answers,
// SendSMTP/SendGraph/OAuthRefresh with accountID against the in-core SMTP and HTTP fixtures, AccountState
// events, and the errors.

// vaultHost answers secretGet/secretPut/secretDelete from a map, and records each in order.
type vaultHost struct {
	mu      sync.Mutex
	handle  int64
	secrets map[string]string
	log     []string
	// silent: never answer (the host timeout test).
	silent bool
	// onPut runs before a put is answered.
	onPut func(value string)
	// failDeletes: the next deletes answer host_failed (a locked or busy vault).
	failDeletes int
}

func refKey(ref api.SecretRef) string {
	if ref.CalendarConnectionID != nil {
		return ref.AccountID + "/" + string(ref.Kind) + "/" + *ref.CalendarConnectionID
	}
	return ref.AccountID + "/" + string(ref.Kind)
}

func (v *vaultHost) answer(request []byte, token uint64) {
	var asked api.HostRequest
	if err := json.Unmarshal(request, &asked); err != nil {
		HostReply(v.handle, token, []byte(`{"ok":false,"error":{"code":"host_failed","message":"unreadable"}}`))
		return
	}
	v.mu.Lock()
	if v.silent {
		v.mu.Unlock()
		return
	}
	var result api.HostResult
	switch {
	case asked.HostSecretGet != nil:
		key := refKey(asked.HostSecretGet.Ref)
		v.log = append(v.log, "get "+key)
		value, ok := v.secrets[key]
		answer := &api.HostSecretGetResult{Found: ok}
		if ok {
			revision := int64(len(value))
			answer.Value, answer.Revision = &value, &revision
		}
		result.HostSecretGetResult = answer
	case asked.HostSecretPut != nil:
		put := asked.HostSecretPut
		key := refKey(put.Ref)
		v.log = append(v.log, "put "+key+" "+put.Value)
		onPut := v.onPut
		v.mu.Unlock()
		if onPut != nil {
			onPut(put.Value)
		}
		v.mu.Lock()
		current, ok := v.secrets[key]
		written := put.Revision == nil || (ok && int64(len(current)) == *put.Revision)
		if written {
			v.secrets[key] = put.Value
		}
		result.HostSecretPutResult = &api.HostSecretPutResult{Written: written}
	case asked.HostSecretProbe != nil: // CR-5: present or absent, never the value
		key := refKey(asked.HostSecretProbe.Ref)
		v.log = append(v.log, "probe "+key)
		state := api.HostSecretProbeResultStateAbsent
		if value, ok := v.secrets[key]; ok && value != "" {
			state = api.HostSecretProbeResultStatePresent
		}
		result.HostSecretProbeResult = &api.HostSecretProbeResult{State: state}
	case asked.HostSecretDelete != nil:
		key := refKey(asked.HostSecretDelete.Ref)
		v.log = append(v.log, "delete "+key)
		if v.failDeletes > 0 {
			v.failDeletes--
			v.mu.Unlock()
			HostReply(v.handle, token, []byte(`{"ok":false,"error":{"code":"host_failed","message":"vault locked"}}`))
			return
		}
		delete(v.secrets, key)
		result.HostSecretDeleteResult = &api.HostSecretDeleteResult{}
	}
	v.mu.Unlock()
	reply, _ := json.Marshal(api.HostResponse{Ok: true, Result: &result})
	HostReply(v.handle, token, reply)
}

// secret, value, set, count and snapshot read and write the vault under its lock: a host answer on another
// goroutine (a background deletion the core never waits for) can be touching the map while a test reads it.
func (v *vaultHost) secret(key string) (string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	value, ok := v.secrets[key]
	return value, ok
}

func (v *vaultHost) value(key string) string {
	value, _ := v.secret(key)
	return value
}

func (v *vaultHost) set(key, value string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.secrets[key] = value
}

func (v *vaultHost) count() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.secrets)
}

func (v *vaultHost) snapshot() map[string]string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return maps.Clone(v.secrets)
}

func (v *vaultHost) entries() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.log...)
}

type accountWorld struct {
	t      *testing.T
	handle int64
	events *recorder
	vault  *vaultHost
	callID uint64
}

func newAccountWorld(t *testing.T, config map[string]any) *accountWorld {
	t.Helper()
	full := map[string]any{"debugHooks": true, "allowTestAnchors": true}
	for key, value := range config {
		full[key] = value
	}
	events := newRecorder()
	// Registered before the core opens, so it runs after the core's Close (cleanups run last in, first out): every
	// host answer the core asked for ends before the test does, and none touches the vault of the next one.
	t.Cleanup(events.joinHost)
	handle, _ := openCore(t, full, Host{})
	vault := &vaultHost{handle: handle, secrets: map[string]string{}}
	events.onHost = vault.answer
	replace(t, handle, events.host())
	return &accountWorld{t: t, handle: handle, events: events, vault: vault}
}

func (w *accountWorld) call(request string) api.ResponseEnvelope {
	w.t.Helper()
	return decodeResponse(w.t, Call(w.handle, []byte(`{"request":`+request+`}`)))
}

func (w *accountWorld) submit(request string) api.ResponseEnvelope {
	w.t.Helper()
	return w.submitWithin(request, 10*time.Second)
}

// submitWithin is submit with its own bound on the CallResult wait.
func (w *accountWorld) submitWithin(request string, within time.Duration) api.ResponseEnvelope {
	w.t.Helper()
	w.callID++
	submitJSON(w.handle, w.callID, `{"request":`+request+`}`)
	return w.events.callResultWithin(w.t, w.callID, within)
}

func (w *accountWorld) ok(response api.ResponseEnvelope) api.Result {
	w.t.Helper()
	if !response.Ok || response.Result == nil {
		w.t.Fatalf("response = %+v", response.Error)
	}
	return *response.Result
}

// smtpFixture starts the in-core SMTP fixture taking secret over XOAUTH2 (or PLAIN), and returns its port
// and certificate.
func (w *accountWorld) smtpFixture(mechanism, secret string) (int64, string, int64) {
	w.t.Helper()
	started := w.ok(w.call(fmt.Sprintf(`{"kind":"DebugStartSMTPFixture","security":"implicitTLS","mechanism":%q,"username":"me@example.com","secret":%q}`, mechanism, secret))).DebugSMTPFixtureStarted
	return started.Port, started.CertificateDER, started.FixtureID
}

func (w *accountWorld) register(authKind, refKind string, port int64) {
	w.t.Helper()
	refs := fmt.Sprintf(`{"refreshToken":{"accountID":"acc_me","kind":%q}}`, refKind)
	client := `,"oauthClient":{"clientID":"00000000-0000-0000-0000-000000000001"}`
	if authKind == "password" {
		refs = `{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}`
		client = ""
	}
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":"127.0.0.1","port":993,"security":"ssl"},"smtp":{"host":"127.0.0.1","port":%d,"security":"implicitTLS"}},`+
		`"authKind":%q,"secretRefs":%s%s}`, port, authKind, refs, client)))
}

func tokenAnswer(access, refresh, scope string) string {
	fields := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600}
	if refresh != "" {
		fields["refresh_token"] = refresh
	}
	if scope != "" {
		fields["scope"] = scope
	}
	body, _ := json.Marshal(fields)
	text, _ := json.Marshal(string(body))
	return fmt.Sprintf(`{"status":200,"body":%s}`, text)
}

func (w *accountWorld) httpFixture(routes ...string) int64 {
	w.t.Helper()
	return w.ok(w.call(`{"kind":"DebugStartHTTPFixture","routes":[` + strings.Join(routes, ",") + `]}`)).DebugHTTPFixtureStarted.FixtureID
}

func (w *accountWorld) httpRequests(fixtureID int64) []api.DebugHTTPFixtureRequest {
	w.t.Helper()
	return w.ok(w.call(fmt.Sprintf(`{"kind":"DebugHTTPFixtureReport","fixtureID":%d}`, fixtureID))).DebugHTTPFixtureReportResult.Requests
}

func sendFor(der string) string {
	anchors := ""
	if der != "" {
		anchors = fmt.Sprintf(`,"trustAnchorsDER":[%q]`, der)
	}
	return `{"kind":"SendSMTP","accountID":"acc_me","envelope":{"from":"me@example.com","to":["you@example.com"]},` +
		`"message":{"inlineBase64":"U3ViamVjdDogaGkNClRvOiB5b3VAZXhhbXBsZS5jb20NCg0KYm9keQ0K"}` + anchors + `}`
}

const googleTokenHost = `"host":"oauth2.googleapis.com","path":"/token"`

func TestAccountSendRefreshesPersistsRotationBeforeRetry(t *testing.T) {
	w := newAccountWorld(t, nil)
	port, der, smtpID := w.smtpFixture("xoauth2", "A2")
	httpID := w.httpFixture(`{` + googleTokenHost + `,"answers":[` + tokenAnswer("A1", "", "") + `,` + tokenAnswer("A2", "R2", "https://mail.google.com/") + `]}`)
	w.vault.set("acc_me/googleRefreshToken", "R1")
	// At the moment the rotation is persisted, the SMTP fixture has taken no message: the retry comes after.
	var messagesAtPut = -1
	w.vault.onPut = func(string) {
		report := decodeResponse(t, Call(w.handle, []byte(fmt.Sprintf(`{"request":{"kind":"DebugSMTPFixtureReport","fixtureID":%d}}`, smtpID))))
		messagesAtPut = len(report.Result.DebugSMTPFixtureReportResult.Messages)
	}
	w.register("oauthGoogle", "googleRefreshToken", port)
	result := w.ok(w.submit(sendFor(der))).SendSMTPResult
	if result == nil || result.DeliveredVia == nil || *result.DeliveredVia != api.SendSMTPResultDeliveredViaSMTP {
		t.Fatalf("result = %+v", result)
	}
	if got := strings.Join(w.vault.entries(), "|"); got != "get acc_me/googleRefreshToken|get acc_me/googleRefreshToken|put acc_me/googleRefreshToken R2" {
		t.Fatalf("vault log = %s", got)
	}
	if messagesAtPut != 0 || w.vault.value("acc_me/googleRefreshToken") != "R2" {
		t.Fatalf("messages at put = %d, stored = %q", messagesAtPut, w.vault.value("acc_me/googleRefreshToken"))
	}
	if requests := w.httpRequests(httpID); len(requests) != 2 || *requests[0].RefreshToken != "R1" || *requests[1].RefreshToken != "R1" {
		t.Fatalf("token requests = %+v", requests)
	}
}

func TestAccountSendNeedsSignInEvent(t *testing.T) {
	w := newAccountWorld(t, nil)
	port, der, _ := w.smtpFixture("xoauth2", "A1")
	w.httpFixture(`{` + googleTokenHost + `,"answers":[{"status":400,"body":"{\"error\":\"invalid_grant\"}"}]}`)
	w.vault.set("acc_me/googleRefreshToken", "R1")
	w.register("oauthGoogle", "googleRefreshToken", port)
	response := w.submit(sendFor(der))
	if response.Ok || response.Error.Code != api.CoreErrorCodeProviderFailure || response.Error.ProviderFailure.Kind != api.ProviderFailureKindAuthFailed {
		t.Fatalf("response = %+v", response.Error)
	}
	event := w.events.waitFor(t, "AccountState", func(e api.EventEnvelope) bool { return e.Event.AccountState != nil })
	if state := event.Event.AccountState; state.AccountID != "acc_me" || state.State != api.AccountStateStateNeedsSignIn {
		t.Fatalf("AccountState = %+v", state)
	}
}

func TestAccountGraphRetriesOnceOn401(t *testing.T) {
	w := newAccountWorld(t, nil)
	scope := "https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send"
	httpID := w.httpFixture(
		`{"host":"login.microsoftonline.com","path":"/common/oauth2/v2.0/token","answers":[`+tokenAnswer("G1", "", scope)+`,`+tokenAnswer("G2", "R2", scope)+`]}`,
		`{"host":"graph.microsoft.com","path":"/v1.0/me/sendMail","answers":[{"status":401},{"status":202}]}`)
	w.vault.set("acc_me/microsoftRefreshToken", "R1")
	w.register("oauthMicrosoft", "microsoftRefreshToken", 587)
	result := w.ok(w.submit(sendFor(""))).SendSMTPResult
	if result == nil || *result.DeliveredVia != api.SendSMTPResultDeliveredViaGraph || result.FinalReply != "Graph 202" {
		t.Fatalf("result = %+v", result)
	}
	var trail []string
	for _, request := range w.httpRequests(httpID) {
		trail = append(trail, request.Path+" "+deref(request.Bearer))
	}
	if got := strings.Join(trail, "|"); got != "/common/oauth2/v2.0/token |/v1.0/me/sendMail G1|/common/oauth2/v2.0/token |/v1.0/me/sendMail G2" {
		t.Fatalf("requests = %s", got)
	}
	if w.vault.value("acc_me/microsoftRefreshToken") != "R2" {
		t.Fatal("rotation not stored")
	}
}

func TestAccountSecretHostTimeout(t *testing.T) {
	w := newAccountWorld(t, map[string]any{"hostTimeoutMs": 100})
	w.vault.silent = true
	w.register("password", "", 465)
	response := w.submit(sendFor(""))
	if response.Ok || response.Error.Code != api.CoreErrorCodeHostTimeout {
		t.Fatalf("response = %+v, want host_timeout", response.Error)
	}
}

func TestAccountErrorsAndRemove(t *testing.T) {
	w := newAccountWorld(t, nil)
	if response := w.submit(sendFor("")); response.Error == nil || response.Error.Code != api.CoreErrorCodeUnknownAccount {
		t.Fatalf("unknown account: %+v", response.Error)
	}
	w.register("password", "", 465)
	if response := w.submit(sendFor("")); response.Error == nil || response.Error.Code != api.CoreErrorCodeCredentialUnavailable {
		t.Fatalf("missing secret: %+v", response.Error)
	}
	w.events.waitFor(t, "AccountState unavailable", func(e api.EventEnvelope) bool {
		return e.Event.AccountState != nil && e.Event.AccountState.State == api.AccountStateStateUnavailable
	})
	// Both forms at once, or neither, is invalid.
	if response := w.submit(`{"kind":"SendGraph","accessToken":"t","accountID":"acc_me","message":{"inlineBase64":"aGk="},"saveToSentItems":true}`); response.Error == nil || response.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("both forms: %+v", response.Error)
	}
	if response := w.call(`{"kind":"RemoveAccount","accountID":"acc_me","deleteSecrets":true}`); response.Error == nil || response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
		t.Fatalf("deleteSecrets on call: %+v", response.Error)
	}
	w.vault.set("acc_me/imapPassword", "x")
	w.ok(w.submit(`{"kind":"RemoveAccount","accountID":"acc_me","deleteSecrets":true}`))
	if w.vault.count() != 0 || !strings.Contains(strings.Join(w.vault.entries(), "|"), "delete acc_me/smtpPassword") {
		t.Fatalf("vault = %v, log %v", w.vault.snapshot(), w.vault.entries())
	}
	// A registration whose refs don't fit is refused.
	bad := w.call(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",` +
		`"servers":{"imap":{"host":"imap.gmail.com","port":993,"security":"ssl"},"smtp":{"host":"smtp.gmail.com","port":465,"security":"implicitTLS"}},` +
		`"authKind":"oauthGoogle","secretRefs":{"refreshToken":{"accountID":"acc_other","kind":"googleRefreshToken"}},"oauthClient":{"clientID":"c"}}`)
	if bad.Error == nil || bad.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("bad registration: %+v", bad.Error)
	}
}

// ENG-2: a removal whose secret delete fails answers the error and keeps the account, and the host's retry
// deletes the secrets; even a removal after the entry is gone deletes them.
func TestRemoveAccountRetryAfterAFailedDeleteStillDeletesTheSecrets(t *testing.T) {
	w := newAccountWorld(t, nil)
	w.register("password", "", 465)
	w.vault.set("acc_me/imapPassword", "i")
	w.vault.set("acc_me/smtpPassword", "s")
	w.vault.mu.Lock()
	w.vault.failDeletes = 1 // the IMAP password's delete, the first
	w.vault.mu.Unlock()
	if response := w.submit(`{"kind":"RemoveAccount","accountID":"acc_me","deleteSecrets":true}`); response.Ok {
		t.Fatal("a failed secret delete answered Accepted")
	}
	left := w.vault.value("acc_me/imapPassword")
	if left != "i" {
		t.Fatalf("the failed delete took the password: %q", left)
	}
	// The account stays registered until its secrets are gone: a send still reaches the vault.
	if response := w.submit(sendFor("")); response.Error != nil && response.Error.Code == api.CoreErrorCodeUnknownAccount {
		t.Fatalf("a failed removal dropped the account: %+v", response.Error)
	}
	w.ok(w.submit(`{"kind":"RemoveAccount","accountID":"acc_me","deleteSecrets":true}`))
	remaining := w.vault.count()
	if remaining != 0 {
		t.Fatalf("the retry left secrets: %v", w.vault.entries())
	}
	if response := w.submit(sendFor("")); response.Error == nil || response.Error.Code != api.CoreErrorCodeUnknownAccount {
		t.Fatalf("the account is still registered: %+v", response.Error)
	}

	// A removal with no registry entry left still deletes what the vault holds for the account.
	w.vault.set("acc_me/imapPassword", "x")
	w.ok(w.submit(`{"kind":"RemoveAccount","accountID":"acc_me","deleteSecrets":true}`))
	remaining = w.vault.count()
	if remaining != 0 {
		t.Fatalf("an unregistered removal left secrets: %v", w.vault.entries())
	}
}

func TestAccountOAuthRefreshForm(t *testing.T) {
	w := newAccountWorld(t, nil)
	w.httpFixture(`{` + googleTokenHost + `,"answers":[` + tokenAnswer("A1", "R2", "") + `]}`)
	w.vault.set("acc_me/googleRefreshToken", "R1")
	w.register("oauthGoogle", "googleRefreshToken", 465)
	tokens := w.ok(w.submit(`{"kind":"OAuthRefresh","provider":"google","accountID":"acc_me"}`)).OAuthTokens
	if tokens == nil || tokens.AccessToken != "A1" || tokens.RefreshToken != nil {
		t.Fatalf("tokens = %+v", tokens)
	}
	if w.vault.value("acc_me/googleRefreshToken") != "R2" {
		t.Fatal("rotation not stored")
	}
}

func TestReleaseCoreRefusesOAuthAccountOffItsProvider(t *testing.T) {
	w := newAccountWorld(t, map[string]any{"allowTestAnchors": false})
	response := w.call(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",` +
		`"servers":{"imap":{"host":"evil.example","port":993,"security":"ssl"},"smtp":{"host":"smtp.gmail.com","port":465,"security":"implicitTLS"}},` +
		`"authKind":"oauthGoogle","secretRefs":{"refreshToken":{"accountID":"acc_me","kind":"googleRefreshToken"}},"oauthClient":{"clientID":"c"}}`)
	if response.Error == nil || response.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("response = %+v", response.Error)
	}
}

func TestVerifyIMAPInlineUnreachable(t *testing.T) {
	w := newAccountWorld(t, nil)
	response := w.submit(`{"kind":"VerifyIMAP","endpoint":{"host":"127.0.0.1","port":9,"security":"ssl"},"auth":{"kind":"plain","username":"u","password":"p"},"timeoutSeconds":5}`)
	if response.Ok || response.Error.ProviderFailure == nil || response.Error.ProviderFailure.Kind != api.ProviderFailureKindUnavailable {
		t.Fatalf("response = %+v", response.Error)
	}
	if response := w.call(`{"kind":"VerifyIMAP","accountID":"acc_me"}`); response.Error == nil || response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
		t.Fatalf("call: %+v", response.Error)
	}
}
