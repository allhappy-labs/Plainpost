package provider_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	microsoftTestLoopback = "http://127.0.0.1:53682/oauth/mail/microsoft"
	microsoftTestVerifier = "verifier-vvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvv"
)

const microsoftTestGraphAccess = "synthetic-graph-access"

// fakeMicrosoftTokens answers the token endpoint (each code once, as Entra does)
// and Graph's /me. A Graph token call rotates the refresh token, as Entra may.
type fakeMicrosoftTokens struct {
	mu       sync.Mutex
	spent    map[string]bool
	forms    []url.Values
	graph    []url.Values
	response string
	status   int
	// graphScope is the Graph grant; empty is User.Read and Mail.Send.
	graphScope string
	// graphStatus answers Graph token calls with this status when set.
	graphStatus int
	// me is /me's JSON answer; empty names microsoftTestAddress.
	me    string
	meHit int
}

func (tokens *fakeMicrosoftTokens) RoundTrip(request *http.Request) (*http.Response, error) {
	tokens.mu.Lock()
	defer tokens.mu.Unlock()
	if strings.HasSuffix(request.URL.Path, "/v1.0/me") {
		tokens.meHit++
		if request.URL.Host != "graph.microsoft.com" || request.URL.Query().Get("$select") != "id,mail,userPrincipalName" || request.Header.Get("Authorization") != "Bearer "+microsoftTestGraphAccess {
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: request}, nil
		}
		answer := tokens.me
		if answer == "" {
			answer = fmt.Sprintf(`{"id":%q,"mail":null,"userPrincipalName":%q}`, microsoftTestUserID, strings.ToUpper(microsoftTestAddress))
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(answer)), Request: request}, nil
	}
	body, _ := io.ReadAll(request.Body)
	form, _ := url.ParseQuery(string(body))
	if form.Get("grant_type") == "refresh_token" && strings.Contains(form.Get("scope"), "graph.microsoft.com") {
		tokens.graph = append(tokens.graph, form)
		if tokens.graphStatus != 0 {
			return &http.Response{StatusCode: tokens.graphStatus, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)), Request: request}, nil
		}
		scope := tokens.graphScope
		if scope == "" {
			scope = "https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send"
		}
		answer := fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"token_type":"Bearer","expires_in":3600,"scope":%q}`, microsoftTestGraphAccess, "rotated-"+form.Get("refresh_token"), scope)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(answer)), Request: request}, nil
	}
	tokens.forms = append(tokens.forms, form)
	status, answer := tokens.status, tokens.response
	code := form.Get("code")
	switch {
	case status != 0:
	case tokens.spent[code]:
		status, answer = http.StatusBadRequest, `{"error":"invalid_grant"}`
	default:
		if tokens.spent == nil {
			tokens.spent = map[string]bool{}
		}
		tokens.spent[code] = true
		status = http.StatusOK
		if answer == "" {
			answer = fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"token_type":"Bearer","expires_in":3600,"scope":"%s"}`, microsoftTestAccess, "refresh-"+code, strings.Join(microsoftTestScopes(), " "))
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(answer)), Request: request}, nil
}

func (tokens *fakeMicrosoftTokens) count() int {
	tokens.mu.Lock()
	defer tokens.mu.Unlock()
	return len(tokens.forms)
}

type microsoftHarness struct {
	gmailPasswordHarness
	tokens *fakeMicrosoftTokens
}

func newMicrosoftHarness(t *testing.T, clientID string, secret provider.GoogleClientSecretLoader) microsoftHarness {
	t.Helper()
	opener := microsoftTestOpener(t)
	store := newGmailTestSecretStore()
	repository := &gmailTestImportRepository{records: map[identity.LogicalMailboxID]provider.ProviderImportRecord{}}
	tokens := &fakeMicrosoftTokens{}
	importer, err := provider.NewProviderImport(provider.ProviderImportDependencies{
		Microsoft: provider.MicrosoftOAuthRuntimeConfig{ClientID: clientID, ClientSecretLoader: secret}, HTTP: &http.Client{Transport: tokens},
		Opener: opener, Secrets: store, Repository: repository, Reconfigurer: gmailTestReconfigurer{}, Digest: provider.NewProviderImportDigest(store),
	})
	if err != nil {
		t.Fatal(err)
	}
	return microsoftHarness{gmailPasswordHarness{importer: importer, store: store, repository: repository}, tokens}
}

func microsoftAuthorizeRequest(t *testing.T, code string) provider.MicrosoftAuthorizationImport {
	t.Helper()
	_, logical := gmailTestAccount(t)
	return provider.MicrosoftAuthorizationImport{Logical: logical, ExpectedIdentity: microsoftTestAddress, Code: []byte(code), Verifier: []byte(microsoftTestVerifier), RedirectURI: microsoftTestLoopback}
}

func TestAuthorizeRedeemsAndStoresTheCredential(t *testing.T) {
	logs := captureGmailTestLogs(t)
	server := microsoftTestServer(t)
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	account, logical := gmailTestAccount(t)
	if !harness.importer.MicrosoftAuthorizeConfigured() || harness.importer.MicrosoftClientID() != microsoftTestClientID {
		t.Fatal("the importer does not offer Microsoft")
	}
	outcome, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one"))
	if err != nil || outcome.State != provider.ImportStateCreated || outcome.ProviderIdentity != microsoftTestAddress {
		t.Fatalf("authorize = %+v, %v", outcome, err)
	}
	form := harness.tokens.forms[0]
	if form.Get("grant_type") != "authorization_code" || form.Get("code") != "code-one" || form.Get("code_verifier") != microsoftTestVerifier ||
		form.Get("redirect_uri") != microsoftTestLoopback || form.Get("client_id") != microsoftTestClientID || form.Has("client_secret") {
		t.Fatalf("token form = %v", form)
	}
	record, found, err := harness.repository.LoadProviderImport(context.Background(), account, logical)
	if err != nil || !found {
		t.Fatalf("stored found=%v err=%v", found, err)
	}
	profile := record.Session.Generic
	if record.ProviderKind != provider.ProviderGeneric || record.Session.Provider != provider.ProviderGeneric || profile == nil || profile.OAuth != provider.GenericOAuthMicrosoft ||
		profile.Authentication != provider.AuthenticationOAuthBearer || profile.SentPolicy != provider.SentProviderManaged || profile.ProviderIdentity != microsoftTestAddress ||
		profile.Overrides.SentID != "Sent" || profile.Overrides.TrashID != "Trash" || record.Session.IMAPUsername != microsoftTestAddress || record.Session.SMTPUsername != microsoftTestAddress {
		t.Fatalf("stored record = %+v %+v", record, profile)
	}
	if err := provider.ValidateSessionConfig(record.Session); err != nil {
		t.Fatalf("ValidateSessionConfig = %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal(harness.store.value(t, account, logical, host.SecretKindProviderOAuthCredential), &document); err != nil {
		t.Fatal(err)
	}
	// The Graph token call rotated the refresh token: the newest one is stored.
	if document["provider"] != "microsoft" || document["refreshToken"] != "rotated-refresh-code-one" {
		t.Fatalf("stored credential = %v", document)
	}
	if len(harness.tokens.graph) != 1 || harness.tokens.graph[0].Get("refresh_token") != "refresh-code-one" ||
		harness.tokens.graph[0].Get("scope") != "https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send" ||
		form.Get("scope") != "https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send" {
		t.Fatalf("token calls: exchange %v, graph %v", form, harness.tokens.graph)
	}
	if harness.tokens.meHit != 1 {
		t.Fatalf("/me reads = %d", harness.tokens.meHit)
	}
	if harness.store.has(t, account, logical, host.SecretKindProviderPassword) {
		t.Fatal("a token was stored as a password")
	}
	// The identity (/me) and the login were proven before anything was stored;
	// Mail.Send proves sending, so SMTP was not signed in to.
	if commands := server.Commands(); !containsCommand(commands, "AUTHENTICATE") || containsCommand(commands, "AUTH XOAUTH2") {
		t.Fatalf("commands = %q", commands)
	}
	// The stored account opens and signs in again from the stored credential.
	session, err := microsoftTestOpener(t).Open(context.Background(), record.Session, harness.store)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	defer session.Close()
	if _, err := session.DiscoverMailboxes(context.Background()); err != nil {
		t.Fatalf("DiscoverMailboxes = %v", err)
	}
	assertNoGmailTestSecret(t, logs.String(), strings.Join(server.Commands(), "\n"), fmt.Sprintf("%+v", record))
	if strings.Contains(logs.String(), "refresh-code-one") || strings.Contains(logs.String(), microsoftTestAccess) || strings.Contains(logs.String(), microsoftTestGraphAccess) {
		t.Fatal("a token reached the log")
	}
}

// Graph /me names someone else (a delegated or shared mailbox the user can also
// reach): refused as a mismatch before the mailbox is touched or anything stored.
func TestAuthorizeRefusesAGraphIdentityMismatch(t *testing.T) {
	server := microsoftTestServer(t)
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	harness.tokens.me = `{"id":"00000000-0000-0000-0000-0000000000aa","mail":"boss@contoso.example","userPrincipalName":"ada@contoso.example"}`
	account, logical := gmailTestAccount(t)
	_, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one"))
	var providerErr *provider.ProviderError
	if !errors.As(err, &providerErr) || providerErr.Tag != provider.TagConflict || providerErr.Detail != provider.DetailSignInMismatch {
		t.Fatalf("mismatch = %#v", err)
	}
	if harness.store.has(t, account, logical, host.SecretKindProviderOAuthCredential) || len(server.Commands()) != 0 {
		t.Fatalf("a mismatched sign-in went on: commands %q", server.Commands())
	}
}

// Under shared_mailbox.v1 a member's delegated grant opens a shared mailbox
// they hold Full Access to: the credential names the member as its subject and
// the shared mailbox as its mailbox, sending is proven over SMTP (Graph
// /me/sendMail would send as the member), and the metadata records who
// imported it.
func TestAuthorizeOpensASharedMailboxUnderThePolicy(t *testing.T) {
	server := microsoftTestServer(t)
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	harness.tokens.me = `{"id":"00000000-0000-0000-0000-0000000000bb","mail":"Grace@Contoso.example"}`
	account, logical := gmailTestAccount(t)
	request := microsoftAuthorizeRequest(t, "code-one")
	request.Policy = provider.CredentialPolicy{SharedMailbox: true}
	device := identity.DeviceID{7}
	ctx := provider.WithCredentialImporter(context.Background(), provider.CredentialImporter{DeviceID: device})
	outcome, err := harness.importer.ImportMicrosoftAuthorization(ctx, account, request)
	if err != nil || outcome.State != provider.ImportStateCreated || outcome.ProviderIdentity != microsoftTestAddress {
		t.Fatalf("authorize = %+v, %v", outcome, err)
	}
	var document struct {
		SchemaVersion int                        `json:"schemaVersion"`
		Subject       provider.CredentialSubject `json:"subject"`
		Mailbox       string                     `json:"mailbox"`
		Grant         string                     `json:"grant"`
	}
	if err := json.Unmarshal(harness.store.value(t, account, logical, host.SecretKindProviderOAuthCredential), &document); err != nil {
		t.Fatal(err)
	}
	subject := provider.CredentialSubject{Issuer: "microsoft", ID: "00000000-0000-0000-0000-0000000000bb", Address: "Grace@Contoso.example"}
	if document.SchemaVersion != 2 || document.Subject != subject || document.Mailbox != microsoftTestAddress || document.Grant != "delegated" {
		t.Fatalf("stored credential = %+v", document)
	}
	if commands := server.Commands(); !containsCommand(commands, "AUTH XOAUTH2") {
		t.Fatalf("a shared mailbox's sending was not proven over SMTP: %q", commands)
	}
	committed := harness.repository.records[logical].Credential
	if committed.Provider != provider.CredentialProviderMicrosoft || committed.Subject != subject || committed.Grant != provider.GrantDelegated || committed.ImportedBy.DeviceID != device {
		t.Fatalf("credential metadata = %+v", committed)
	}
}

// A Graph answer without the user's ID names nobody stable: refused.
func TestAuthorizeRefusesAGraphUserWithoutID(t *testing.T) {
	microsoftTestServer(t)
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	harness.tokens.me = `{"mail":"ada@contoso.example"}`
	account, logical := gmailTestAccount(t)
	if _, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one")); !errors.Is(err, provider.ErrAuthentication) {
		t.Fatalf("authorize = %v, want authentication", err)
	}
	if harness.store.has(t, account, logical, host.SecretKindProviderOAuthCredential) {
		t.Fatal("a credential without a subject was stored")
	}
}

// /me reads mail first, then userPrincipalName; neither an address is no proof.
func TestAuthorizeReadsTheFirstAddressOfMe(t *testing.T) {
	for name, tc := range map[string]struct {
		me   string
		want error
	}{
		"mail wins":                       {me: `{"id":"00000000-0000-0000-0000-0000000000aa","mail":"Ada@Contoso.example","userPrincipalName":"other@contoso.example"}`},
		"upn when mail absent":            {me: `{"id":"00000000-0000-0000-0000-0000000000aa","userPrincipalName":"ada@contoso.example"}`},
		"upn when mail is not an address": {me: `{"id":"00000000-0000-0000-0000-0000000000aa","mail":"not an address","userPrincipalName":"ada@contoso.example"}`},
		"no address":                      {me: `{"id":"00000000-0000-0000-0000-0000000000aa","mail":null,"userPrincipalName":"ada_contoso#EXT#"}`, want: provider.ErrAuthentication},
	} {
		t.Run(name, func(t *testing.T) {
			microsoftTestServer(t)
			harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
			harness.tokens.me = tc.me
			account, _ := gmailTestAccount(t)
			_, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one"))
			if (tc.want == nil && err != nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("authorize = %v, want %v", err, tc.want)
			}
		})
	}
}

// Consent always asks for User.Read; a Graph grant without it, or no Graph token
// at all, cannot prove who signed in.
func TestAuthorizeNeedsAGraphTokenWithUserRead(t *testing.T) {
	for name, change := range map[string]func(*fakeMicrosoftTokens){
		"no User.Read": func(tokens *fakeMicrosoftTokens) { tokens.graphScope = "https://graph.microsoft.com/Mail.Send" },
		"refused":      func(tokens *fakeMicrosoftTokens) { tokens.graphStatus = http.StatusBadRequest },
		"outlook scope": func(tokens *fakeMicrosoftTokens) {
			tokens.graphScope = "https://outlook.office.com/IMAP.AccessAsUser.All"
		},
	} {
		t.Run(name, func(t *testing.T) {
			microsoftTestServer(t)
			harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
			change(harness.tokens)
			account, logical := gmailTestAccount(t)
			if _, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one")); !errors.Is(err, provider.ErrAuthentication) {
				t.Fatalf("authorize = %v, want authentication", err)
			}
			if harness.store.has(t, account, logical, host.SecretKindProviderOAuthCredential) {
				t.Fatal("stored a credential without a proven identity")
			}
		})
	}
}

// SMTP AUTH off is no reason to refuse an account Graph can send for.
func TestAuthorizeMovesAnAccountWithSMTPAuthOff(t *testing.T) {
	server := providertest.Start(t, providertest.Options{XOAuth2: true, SMTPClientAuthDisabled: true, User: microsoftTestAddress, Password: microsoftTestAccess})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithMicrosoftEndpointsForTest(imap, smtp))
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	account, logical := gmailTestAccount(t)
	if _, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one")); err != nil {
		t.Fatalf("authorize = %v", err)
	}
	if !harness.store.has(t, account, logical, host.SecretKindProviderOAuthCredential) {
		t.Fatal("not stored")
	}
}

func TestAuthorizeSendsTheSecretWhenConfigured(t *testing.T) {
	microsoftTestServer(t)
	harness := newMicrosoftHarness(t, microsoftTestClientID, func() ([]byte, error) { return []byte("synthetic-secret"), nil })
	account, _ := gmailTestAccount(t)
	if _, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one")); err != nil {
		t.Fatal(err)
	}
	if got := harness.tokens.forms[0].Get("client_secret"); got != "synthetic-secret" {
		t.Fatalf("client_secret = %q", got)
	}
}

// The code is redeemable once: an exact repeat inside the window answers from
// memory, and anything else reaches Microsoft, which refuses the spent code.
func TestAuthorizeRefusesAReplayedCode(t *testing.T) {
	microsoftTestServer(t)
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	account, _ := gmailTestAccount(t)
	first, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one"))
	if err != nil || again.State != first.State || harness.tokens.count() != 1 {
		t.Fatalf("repeat = %+v, %v, token calls %d", again, err, harness.tokens.count())
	}
	other := microsoftAuthorizeRequest(t, "code-one")
	other.Verifier = []byte(microsoftTestVerifier + "x")
	if _, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, other); !errors.Is(err, provider.ErrAuthentication) || harness.tokens.count() != 2 {
		t.Fatalf("spent code = %v, token calls %d", err, harness.tokens.count())
	}
}

func TestAuthorizeRefusesAnOtherRedirect(t *testing.T) {
	microsoftTestServer(t)
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	account, _ := gmailTestAccount(t)
	for _, redirect := range []string{
		"https://attacker.example/oauth/mail/microsoft", "http://127.0.0.1:53682/oauth/mail/google", "http://127.0.0.1:80/oauth/mail/microsoft",
		"http://localhost:53682/oauth/mail/microsoft", "http://[::1]:53682/oauth/mail/microsoft", "http://127.0.0.1:53682/oauth/mail/microsoft?x=1",
		"plainpost:/oauth/google", "plainpost://host/oauth/microsoft", "plain post:/oauth/microsoft", "",
		// The old custom-scheme form, and near misses of msauth.<bundle>://auth.
		"plainpost-oauth:/oauth/microsoft", "msauth.com.example.app:/oauth/microsoft", "msauth.://auth", "msauth.Com.example.app://auth",
		"MSAUTH.com.example.app://auth", "msauth.com.example.app://auth/", "msauth.com.example.app://auth?x=1", "msauth.com.example.app://Auth",
		"msauth.1app://auth", "msauth.com_example://auth", "msauthcom.example://auth", "com.example.app://auth", "msauth.com.example.app:/auth",
		"msauth." + strings.Repeat("a", 122) + "://auth",
	} {
		request := microsoftAuthorizeRequest(t, "code-one")
		request.RedirectURI = redirect
		if _, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, request); !errors.Is(err, provider.ErrInvalid) {
			t.Fatalf("redirect %q = %v, want invalid", redirect, err)
		}
	}
	if harness.tokens.count() != 0 {
		t.Fatal("a refused redirect reached Microsoft")
	}
	for _, redirect := range []string{microsoftTestLoopback, "msauth.com.marynavdovenko.plainpost.ios://auth", "msauth.dev.plain-post+x://auth", "msauth." + strings.Repeat("a", 121) + "://auth"} {
		if !provider.ValidMicrosoftRedirectURI(redirect) {
			t.Fatalf("redirect %q refused", redirect)
		}
	}
}

// Signing in as someone else fails XOAUTH2, because the login names the address
// the app expected: the account is not stored.
func TestAuthorizeReportsIdentityMismatch(t *testing.T) {
	server := providertest.Start(t, providertest.Options{XOAuth2: true, User: "someone-else@contoso.example", Password: microsoftTestAccess})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithMicrosoftEndpointsForTest(imap, smtp))
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	account, logical := gmailTestAccount(t)
	_, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one"))
	var providerErr *provider.ProviderError
	if !errors.As(err, &providerErr) || providerErr.Tag != provider.TagConflict || providerErr.Detail != provider.DetailSignInMismatch {
		t.Fatalf("mismatch = %#v", err)
	}
	if harness.store.has(t, account, logical, host.SecretKindProviderOAuthCredential) {
		t.Fatal("a mismatched sign-in stored its credential")
	}
	if _, found, _ := harness.repository.LoadProviderImport(context.Background(), account, logical); found {
		t.Fatal("a mismatched sign-in was committed")
	}
}

// Without Mail.Send, SMTP must send, so it is proven: a work account whose SMTP
// sign-in is off passes the login and fails the probe. It is an authentication
// failure, not a mismatch, and stores nothing.
func TestAuthorizeRefusesAnAccountThatCannotSend(t *testing.T) {
	for name, options := range map[string]providertest.Options{
		"SMTP refuses":          {XOAuth2: true, SMTPRefusesAuth: true, User: microsoftTestAddress, Password: microsoftTestAccess},
		"SMTP AUTH is disabled": {XOAuth2: true, SMTPClientAuthDisabled: true, User: microsoftTestAddress, Password: microsoftTestAccess},
	} {
		t.Run(name, func(t *testing.T) {
			server := providertest.Start(t, options)
			imap, smtp := server.Endpoints()
			t.Cleanup(provider.WithMicrosoftEndpointsForTest(imap, smtp))
			harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
			harness.tokens.graphScope = "https://graph.microsoft.com/User.Read"
			account, logical := gmailTestAccount(t)
			_, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one"))
			if !errors.Is(err, provider.ErrAuthentication) {
				t.Fatalf("no sending = %v, want authentication", err)
			}
			if harness.store.has(t, account, logical, host.SecretKindProviderOAuthCredential) {
				t.Fatal("stored a credential that cannot send")
			}
		})
	}
}

// Without Mail.Send, a working SMTP login is the proof of sending.
func TestAuthorizeProbesSMTPWithoutMailSend(t *testing.T) {
	server := microsoftTestServer(t)
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	harness.tokens.graphScope = "https://graph.microsoft.com/User.Read"
	account, _ := gmailTestAccount(t)
	if _, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one")); err != nil {
		t.Fatalf("authorize = %v", err)
	}
	if !containsCommand(server.Commands(), "AUTH XOAUTH2") {
		t.Fatalf("commands = %q", server.Commands())
	}
}

func TestAuthorizeNeedsARefreshToken(t *testing.T) {
	microsoftTestServer(t)
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	harness.tokens.response = fmt.Sprintf(`{"access_token":%q,"token_type":"Bearer","expires_in":3600}`, microsoftTestAccess)
	account, _ := gmailTestAccount(t)
	if _, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one")); !errors.Is(err, provider.ErrAuthentication) {
		t.Fatalf("no refresh token = %v, want authentication", err)
	}
}

func TestAuthorizeOffWithoutAClient(t *testing.T) {
	store := newGmailTestSecretStore()
	importer, err := provider.NewProviderImport(provider.ProviderImportDependencies{
		Opener: microsoftTestOpener(t), Secrets: store, Repository: &gmailTestImportRepository{records: map[identity.LogicalMailboxID]provider.ProviderImportRecord{}}, Reconfigurer: gmailTestReconfigurer{}, Digest: provider.NewProviderImportDigest(store),
	})
	if err != nil {
		t.Fatal(err)
	}
	if importer.MicrosoftAuthorizeConfigured() || importer.MicrosoftClientID() != "" {
		t.Fatal("Microsoft offered without a client")
	}
	account, _ := gmailTestAccount(t)
	if _, err := importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one")); !errors.Is(err, provider.ErrUnavailable) {
		t.Fatalf("authorize without a client = %v, want unavailable", err)
	}
}

// A password and a token never replace each other in place.
func TestMicrosoftAndPasswordImportsConflict(t *testing.T) {
	server := microsoftTestServer(t)
	imap, smtp := server.Endpoints()
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	account, logical := gmailTestAccount(t)
	if _, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one")); err != nil {
		t.Fatal(err)
	}
	_, err := harness.importer.ImportIMAP(context.Background(), account, provider.IMAPImport{
		Logical: logical, ExpectedIdentity: microsoftTestAddress, Username: microsoftTestAddress, Password: []byte(microsoftTestAccess),
		Profile: provider.GenericProfile{IMAP: imap, SMTP: smtp, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentAppendRequired, ProviderIdentity: microsoftTestAddress, Overrides: provider.MailboxOverrides{SentID: "Sent", TrashID: "Trash"}},
		Roles:   map[provider.SpecialUse]string{provider.SpecialUseInbox: "INBOX", provider.SpecialUseSent: "Sent", provider.SpecialUseDrafts: "Drafts", provider.SpecialUseTrash: "Trash"},
	})
	if !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("a password over a token = %v, want conflict", err)
	}
	if !harness.store.has(t, account, logical, host.SecretKindProviderOAuthCredential) || harness.store.has(t, account, logical, host.SecretKindProviderPassword) {
		t.Fatal("a refused import changed the stored credential")
	}
	if added, err := harness.importer.EnsureIMAPJunkRole(context.Background(), account, logical); err != nil || added {
		t.Fatalf("EnsureIMAPJunkRole on a token account = %v, %v", added, err)
	}
}

// Exchange's folder names fill any role its server does not flag.
func TestAuthorizeReadsExchangeFolderNames(t *testing.T) {
	server := providertest.Start(t, providertest.Options{XOAuth2: true, User: microsoftTestAddress, Password: microsoftTestAccess, Mailboxes: []providertest.Mailbox{
		{Name: "INBOX"}, {Name: "Archive"}, {Name: "Deleted Items"}, {Name: "Drafts"}, {Name: "Junk Email"}, {Name: "Sent Items"}, {Name: "Conversation History"},
	}})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithMicrosoftEndpointsForTest(imap, smtp))
	harness := newMicrosoftHarness(t, microsoftTestClientID, nil)
	account, logical := gmailTestAccount(t)
	if _, err := harness.importer.ImportMicrosoftAuthorization(context.Background(), account, microsoftAuthorizeRequest(t, "code-one")); err != nil {
		t.Fatal(err)
	}
	record, _, err := harness.repository.LoadProviderImport(context.Background(), account, logical)
	if err != nil {
		t.Fatal(err)
	}
	roles := map[provider.SpecialUse]string{}
	for _, mailbox := range record.Catalog.Mailboxes {
		roles[mailbox.SpecialUse] = mailbox.ID
	}
	want := map[provider.SpecialUse]string{provider.SpecialUseInbox: "INBOX", provider.SpecialUseSent: "Sent Items", provider.SpecialUseDrafts: "Drafts", provider.SpecialUseTrash: "Deleted Items", provider.SpecialUseArchive: "Archive", provider.SpecialUseJunk: "Junk Email"}
	for role, id := range want {
		if roles[role] != id {
			t.Fatalf("role %s = %q, want %q (%+v)", role, roles[role], id, roles)
		}
	}
	if record.Session.Generic.Overrides.SentID != "Sent Items" || record.Session.Generic.Overrides.TrashID != "Deleted Items" {
		t.Fatalf("overrides = %+v", record.Session.Generic.Overrides)
	}
}

func TestMicrosoftAuthorizationImportNeverFormatsItsSecrets(t *testing.T) {
	request := microsoftAuthorizeRequest(t, "synthetic-code-secret")
	logs := captureGmailTestLogs(t)
	slog.Info("request", "value", request)
	for _, text := range []string{fmt.Sprintf("%v %+v %#v %s", request, request, request, request), logs.String()} {
		if strings.Contains(text, "synthetic-code-secret") || strings.Contains(text, microsoftTestVerifier) || strings.Contains(text, microsoftTestAddress) {
			t.Fatalf("formatted: %s", text)
		}
	}
}

func TestProviderImportRefusesAMalformedMicrosoftClient(t *testing.T) {
	store := newGmailTestSecretStore()
	_, err := provider.NewProviderImport(provider.ProviderImportDependencies{
		Microsoft: provider.MicrosoftOAuthRuntimeConfig{ClientID: "not-a-uuid"}, HTTP: http.DefaultClient,
		Opener: microsoftTestOpener(t), Secrets: store, Repository: &gmailTestImportRepository{records: map[identity.LogicalMailboxID]provider.ProviderImportRecord{}}, Reconfigurer: gmailTestReconfigurer{}, Digest: provider.NewProviderImportDigest(store),
	})
	if !errors.Is(err, provider.ErrInvalid) {
		t.Fatalf("malformed client = %v", err)
	}
}
