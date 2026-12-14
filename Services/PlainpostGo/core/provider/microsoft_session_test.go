package provider_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	microsoftTestClientID = "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21"
	microsoftTestAddress  = "ada@contoso.example"
	microsoftTestUserID   = "00000000-0000-0000-0000-0000000000aa"
	microsoftTestAccess   = "synthetic-microsoft-access"
	microsoftTestRefresh  = "synthetic-microsoft-refresh"
)

func microsoftTestScopes() []string {
	return []string{"https://outlook.office.com/IMAP.AccessAsUser.All", "https://outlook.office.com/SMTP.Send"}
}

func microsoftTestCredentialDocument(t *testing.T, access string, expires time.Time) []byte {
	t.Helper()
	return microsoftTestCredentialDocumentFor(t, access, expires, microsoftTestAddress, microsoftTestAddress)
}

// microsoftTestCredentialDocumentFor is a v2 document whose subject signed in
// as subject and which opens mailbox.
func microsoftTestCredentialDocumentFor(t *testing.T, access string, expires time.Time, subject, mailbox string) []byte {
	t.Helper()
	document, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "provider": "microsoft", "tokenType": "Bearer", "accessToken": access, "refreshToken": microsoftTestRefresh,
		"expiresAt": expires.UTC().Truncate(time.Second).Format(time.RFC3339), "scopes": microsoftTestScopes(),
		"subject": map[string]string{"issuer": "microsoft", "id": microsoftTestUserID, "address": subject},
		"mailbox": mailbox, "grant": "delegated",
	})
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func microsoftTestOpener(t *testing.T) *provider.Opener {
	t.Helper()
	opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	opener, err = opener.WithMicrosoftOAuth(provider.MicrosoftOAuthRuntimeConfig{ClientID: microsoftTestClientID})
	if err != nil {
		t.Fatal(err)
	}
	return opener
}

func microsoftTestConfig(t *testing.T) provider.SessionConfig {
	t.Helper()
	account, logical := gmailTestAccount(t)
	profile := provider.MicrosoftGenericProfile(microsoftTestAddress, "Sent", "Trash")
	return provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: microsoftTestAddress, SMTPUsername: microsoftTestAddress, Generic: &profile}
}

func microsoftTestServer(t *testing.T) *providertest.Server {
	t.Helper()
	server := providertest.Start(t, providertest.Options{XOAuth2: true, User: microsoftTestAddress, Password: microsoftTestAccess})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithMicrosoftEndpointsForTest(imap, smtp))
	return server
}

func storeMicrosoftTestCredential(t *testing.T, store *gmailTestSecretStore, account identity.AccountID, logical identity.LogicalMailboxID) {
	t.Helper()
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ref, microsoftTestCredentialDocument(t, microsoftTestAccess, time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
}

// A credential opens only the mailbox it names (credential-v2): one stored
// for another mailbox is an authentication failure, never a session.
func TestMicrosoftSessionOpensOnlyTheMailboxItsCredentialNames(t *testing.T) {
	store := newGmailTestSecretStore()
	config := microsoftTestConfig(t)
	ref, err := host.NewMailboxSecretRef(config.Account, config.Logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ref, microsoftTestCredentialDocumentFor(t, microsoftTestAccess, time.Now().Add(time.Hour), microsoftTestAddress, "grace@contoso.example")); err != nil {
		t.Fatal(err)
	}
	if session, err := microsoftTestOpener(t).Open(context.Background(), config, store); !errors.Is(err, provider.ErrAuthentication) {
		if session != nil {
			_ = session.Close()
		}
		t.Fatalf("Open = %v, want authentication", err)
	}
}

func TestGenericProfileAcceptsMicrosoftOAuthOnlyWithFixedEndpoints(t *testing.T) {
	config := microsoftTestConfig(t)
	if err := provider.ValidateSessionConfig(config); err != nil {
		t.Fatalf("Microsoft profile = %v", err)
	}
	if config.Generic.IMAP != (provider.Endpoint{Host: "outlook.office365.com", Port: 993, Security: provider.TransportImplicitTLS}) ||
		config.Generic.SMTP != (provider.Endpoint{Host: "smtp.office365.com", Port: 587, Security: provider.TransportSTARTTLS}) {
		t.Fatalf("Microsoft endpoints = %+v %+v", config.Generic.IMAP, config.Generic.SMTP)
	}
	for name, change := range map[string]func(*provider.GenericProfile){
		"another IMAP host":  func(profile *provider.GenericProfile) { profile.IMAP.Host = "imap.attacker.example" },
		"another SMTP host":  func(profile *provider.GenericProfile) { profile.SMTP.Host = "smtp.attacker.example" },
		"another SMTP port":  func(profile *provider.GenericProfile) { profile.SMTP.Port = 465 },
		"unknown OAuth":      func(profile *provider.GenericProfile) { profile.OAuth = "google" },
		"password with kind": func(profile *provider.GenericProfile) { profile.Authentication = provider.AuthenticationPassword },
	} {
		t.Run(name, func(t *testing.T) {
			changed := microsoftTestConfig(t)
			change(changed.Generic)
			if err := provider.ValidateSessionConfig(changed); !errors.Is(err, provider.ErrInvalid) {
				t.Fatalf("ValidateSessionConfig = %v, want invalid", err)
			}
		})
	}
}

func TestGenericProfileRefusesBearerWithoutOAuth(t *testing.T) {
	config := microsoftTestConfig(t)
	config.Generic.OAuth = ""
	if err := provider.ValidateSessionConfig(config); !errors.Is(err, provider.ErrInvalid) {
		t.Fatalf("a bearer generic profile without OAuth = %v, want invalid", err)
	}
}

func TestProfileForMicrosoftUsesTheOAuthSecretKind(t *testing.T) {
	server := microsoftTestServer(t)
	_ = server
	store := newGmailTestSecretStore()
	config := microsoftTestConfig(t)
	// Only a provider_oauth_credential opens the session.
	ref, err := host.NewMailboxSecretRef(config.Account, config.Logical, host.SecretKindProviderPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ref, []byte(microsoftTestAccess)); err != nil {
		t.Fatal(err)
	}
	if _, err := microsoftTestOpener(t).Open(context.Background(), config, store); !errors.Is(err, provider.ErrAuthentication) {
		t.Fatalf("Open with only a password = %v, want authentication", err)
	}
	storeMicrosoftTestCredential(t, store, config.Account, config.Logical)
	session, err := microsoftTestOpener(t).Open(context.Background(), config, store)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	defer session.Close()
	capabilities := session.Capabilities()
	if capabilities.Provider != provider.ProviderGeneric || capabilities.Authentication != provider.AuthenticationOAuthBearer || capabilities.SentPolicy != provider.SentProviderManaged {
		t.Fatalf("capabilities = %+v", capabilities)
	}
}

func TestMicrosoftSessionNeedsTheMicrosoftClient(t *testing.T) {
	store := newGmailTestSecretStore()
	config := microsoftTestConfig(t)
	storeMicrosoftTestCredential(t, store, config.Account, config.Logical)
	opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{ClientID: "google.apps.example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := opener.Open(context.Background(), config, store); !errors.Is(err, provider.ErrAuthentication) {
		t.Fatalf("Open without a Microsoft client = %v, want authentication", err)
	}
}

func TestMicrosoftSessionAuthenticatesIMAPWithXOAUTH2(t *testing.T) {
	server := microsoftTestServer(t)
	store := newGmailTestSecretStore()
	config := microsoftTestConfig(t)
	storeMicrosoftTestCredential(t, store, config.Account, config.Logical)
	session, err := microsoftTestOpener(t).Open(context.Background(), config, store)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	defer session.Close()
	if _, err := session.DiscoverMailboxes(context.Background()); err != nil {
		t.Fatalf("DiscoverMailboxes = %v", err)
	}
	commands := server.Commands()
	if !containsCommand(commands, "AUTHENTICATE") || containsCommand(commands, "LOGIN") {
		t.Fatalf("IMAP sign-in commands = %q", commands)
	}
	if strings.Contains(strings.Join(commands, "\n"), microsoftTestAccess) {
		t.Fatal("the bearer token reached the command log")
	}
	if server.Logins() == 0 {
		t.Fatal("the fake accepted no XOAUTH2 login")
	}
}

// Without Graph's Mail.Send the message goes over SMTP XOAUTH2.
func TestMicrosoftSessionAuthenticatesSMTPWithXOAUTH2(t *testing.T) {
	server := microsoftTestServer(t)
	providertest.StartMicrosoft(t, providertest.MicrosoftOptions{ExchangeToken: microsoftTestAccess, NoMailSend: true})
	store := newGmailTestSecretStore()
	config := microsoftTestConfig(t)
	storeMicrosoftTestCredential(t, store, config.Account, config.Logical)
	session, err := microsoftTestOpener(t).Open(context.Background(), config, store)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	defer session.Close()
	submit := provider.Operation{ID: "submit", Kind: provider.OperationSubmit, Submit: &provider.SubmitOperation{
		EnvelopeFrom: microsoftTestAddress, Recipients: []string{"grace@example.test"}, MessageID: "<sent@example.test>",
		Message: []byte("Message-ID: <sent@example.test>\r\nFrom: " + microsoftTestAddress + "\r\nTo: grace@example.test\r\nSubject: hi\r\n\r\nbody\r\n"),
	}}
	outcome, err := session.Apply(context.Background(), submit)
	if err != nil || outcome.State != provider.OutcomeApplied || outcome.SentCopy != provider.SentCopyProviderManaged {
		t.Fatalf("Apply(submit) = %+v, %v", outcome, err)
	}
	if commands := server.Commands(); !containsCommand(commands, "AUTH XOAUTH2") || containsCommand(commands, "AUTH PLAIN") {
		t.Fatalf("SMTP sign-in commands = %q", commands)
	}
	if len(server.Submissions()) != 1 {
		t.Fatalf("submissions = %+v", server.Submissions())
	}
}

// An expired token refreshes at the Microsoft endpoint, the rotated refresh token is stored, and
// the mailbox signs in with the new access token.
func TestMicrosoftSessionRefreshesAnExpiredToken(t *testing.T) {
	const newAccess, newRefresh = "synthetic-rotated-access", "synthetic-rotated-refresh"
	server := providertest.Start(t, providertest.Options{XOAuth2: true, User: microsoftTestAddress, Password: newAccess})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithMicrosoftEndpointsForTest(imap, smtp))
	calls := 0
	tokens := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls++
		_ = request.ParseForm()
		if request.PostForm.Get("refresh_token") != microsoftTestRefresh || request.PostForm.Get("client_id") != microsoftTestClientID || request.PostForm.Get("grant_type") != "refresh_token" {
			t.Errorf("refresh form = %v", request.PostForm)
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(writer, `{"access_token":%q,"refresh_token":%q,"token_type":"Bearer","expires_in":3600,"scope":%q}`, newAccess, newRefresh, strings.Join(microsoftTestScopes(), " "))
	}))
	t.Cleanup(tokens.Close)
	t.Cleanup(provider.WithMicrosoftTokenEndpointForTest(tokens.URL))
	store := newGmailTestSecretStore()
	config := microsoftTestConfig(t)
	ref, err := host.NewMailboxSecretRef(config.Account, config.Logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ref, microsoftTestCredentialDocument(t, "synthetic-expired-access", time.Now().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	session, err := microsoftTestOpener(t).Open(context.Background(), config, store)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	defer session.Close()
	if _, err := session.DiscoverMailboxes(context.Background()); err != nil {
		t.Fatalf("DiscoverMailboxes = %v", err)
	}
	if calls != 1 {
		t.Fatalf("token calls = %d", calls)
	}
	var stored map[string]any
	if err := json.Unmarshal(store.value(t, config.Account, config.Logical, host.SecretKindProviderOAuthCredential), &stored); err != nil {
		t.Fatal(err)
	}
	if stored["refreshToken"] != newRefresh || stored["accessToken"] != newAccess || stored["provider"] != "microsoft" {
		t.Fatalf("stored = %v", stored)
	}
}

func TestGmailAndPasswordProfilesAreUnchanged(t *testing.T) {
	account, logical := gmailTestAccount(t)
	password := provider.GenericProfile{
		IMAP: provider.Endpoint{Host: "imap.example.test", Port: 993, Security: provider.TransportImplicitTLS}, SMTP: provider.Endpoint{Host: "smtp.example.test", Port: 587, Security: provider.TransportSTARTTLS},
		Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentAppendRequired, ProviderIdentity: "ada@example.test",
	}
	raw, err := json.Marshal(password)
	if err != nil || strings.Contains(string(raw), "oauth") {
		t.Fatalf("password profile JSON = %s, %v", raw, err)
	}
	if err := provider.ValidateSessionConfig(provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: "ada", SMTPUsername: "ada", Generic: &password}); err != nil {
		t.Fatalf("password profile = %v", err)
	}
	if capabilities := provider.ProfileCapabilities(provider.SessionConfig{Provider: provider.ProviderGeneric, Generic: &password}); capabilities.Authentication != provider.AuthenticationPassword {
		t.Fatalf("password capabilities = %+v", capabilities)
	}
	if capabilities := provider.ProfileCapabilities(provider.SessionConfig{Provider: provider.ProviderGmail}); capabilities.Authentication != provider.AuthenticationOAuthBearer {
		t.Fatalf("Gmail capabilities = %+v", capabilities)
	}
}
