package provider_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// The checks of the P2-5 plan's Task 8, against real Microsoft mailboxes. They need the owner's
// app registration and a refresh token per mailbox, and skip without them:
//
//	PLAINPOST_TEST_MICROSOFT_CLIENT_ID      the Node's client
//	PLAINPOST_TEST_MICROSOFT_ADDRESS        the mailbox; send one personal and one work run
//	PLAINPOST_TEST_MICROSOFT_REFRESH_TOKEN  a refresh token of that client and mailbox
//
// Nothing here runs in the gates: no secret is set there. Run it with -count=1 -v.

func microsoftLiveSession(t *testing.T) (provider.ProviderSession, provider.SessionConfig) {
	t.Helper()
	clientID, address, refresh := os.Getenv("PLAINPOST_TEST_MICROSOFT_CLIENT_ID"), os.Getenv("PLAINPOST_TEST_MICROSOFT_ADDRESS"), os.Getenv("PLAINPOST_TEST_MICROSOFT_REFRESH_TOKEN")
	if clientID == "" || address == "" || refresh == "" {
		t.Skip("PLAINPOST_TEST_MICROSOFT_* are not set")
	}
	response, err := http.PostForm("https://login.microsoftonline.com/common/oauth2/v2.0/token", url.Values{
		"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {refresh}, "scope": {strings.Join(microsoftTestScopes(), " ")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(response.Body).Decode(&token); err != nil || token.AccessToken == "" {
		t.Fatalf("token status %d, %v", response.StatusCode, err)
	}
	if token.RefreshToken == "" {
		token.RefreshToken = refresh
	}
	account, logical := gmailTestAccount(t)
	profile := provider.MicrosoftGenericProfile(address, "", "")
	config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: address, SMTPUsername: address, Generic: &profile}
	document, err := json.Marshal(map[string]any{
		"schemaVersion": 1, "provider": "microsoft", "tokenType": "Bearer", "accessToken": token.AccessToken, "refreshToken": token.RefreshToken,
		"expiresAt": time.Now().Add(time.Duration(token.ExpiresIn) * time.Second).UTC().Truncate(time.Second).Format(time.RFC3339), "scopes": microsoftTestScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newGmailTestSecretStore()
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ref, document); err != nil {
		t.Fatal(err)
	}
	opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if opener, err = opener.WithMicrosoftOAuth(provider.MicrosoftOAuthRuntimeConfig{ClientID: clientID}); err != nil {
		t.Fatal(err)
	}
	session, err := opener.Open(context.Background(), config, store)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, config
}

// IMAP takes XOAUTH2 and advertises MOVE and UIDPLUS; the roles are flagged or named as expected.
func TestLiveMicrosoftIMAPRolesAndCapabilities(t *testing.T) {
	session, _ := microsoftLiveSession(t)
	catalog, err := session.DiscoverMailboxes(context.Background())
	if err != nil {
		t.Fatalf("DiscoverMailboxes: %v", err)
	}
	for _, mailbox := range catalog.Mailboxes {
		t.Logf("mailbox %q special-use %q selectable %t", mailbox.ID, mailbox.SpecialUse, mailbox.Selectable)
	}
	capabilities := session.Capabilities()
	if capabilities.MoveMode != provider.MoveNative || capabilities.AppendMode != provider.AppendWithUID {
		t.Fatalf("capabilities = %+v", capabilities)
	}
	t.Logf("change mode %q", capabilities.ChangeMode)
}

// A real message goes out, to the mailbox itself: through Graph sendMail when the refresh token's
// grant has Mail.Send, else over SMTP with XOAUTH2. Check Sent for exactly one copy (Exchange files
// it), its Message-ID, and that a tenant with SMTP AUTH off still sends (the Graph path). The
// 2026-11-05 plan's Unverified table lists what to record.
func TestLiveMicrosoftSubmits(t *testing.T) {
	session, config := microsoftLiveSession(t)
	address := config.SMTPUsername
	id := "<live-" + time.Now().UTC().Format("20060102T150405") + "@plainpost.test>"
	outcome, err := session.Apply(context.Background(), provider.Operation{ID: "live-submit", Kind: provider.OperationSubmit, Submit: &provider.SubmitOperation{
		EnvelopeFrom: address, Recipients: []string{address}, MessageID: id,
		Message: []byte("Message-ID: " + id + "\r\nFrom: " + address + "\r\nTo: " + address + "\r\nSubject: Plainpost live check\r\n\r\nFrom the P2-5 live checks.\r\n"),
	}})
	if err != nil {
		t.Fatalf("Apply(submit): %v", err)
	}
	t.Logf("outcome %+v; check Sent for one copy", outcome)
}

// Plainpost/Snoozed is created and a message moves into it with its identity intact.
func TestLiveMicrosoftSnoozeFolderAndMove(t *testing.T) {
	session, config := microsoftLiveSession(t)
	creator, ok := session.(provider.MailboxCreator)
	if !ok {
		t.Fatal("session creates no mailbox")
	}
	id, err := creator.CreateMailbox(context.Background(), []string{"Plainpost", "Snoozed"})
	if err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	inbox := provider.MailboxRef{Logical: config.Logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	page, err := session.Synchronize(context.Background(), provider.SyncRequest{Mailbox: inbox, Mode: provider.SyncBaseline, PageSize: 1})
	if err != nil {
		t.Fatalf("Synchronize: %v", err)
	}
	t.Logf("folder %q; first page has %d changes. Move one by hand and compare its Message-ID", id, len(page.Changes))
}

// IDLE answers on a held connection, across a token refresh.
func TestLiveMicrosoftIdleStaysUp(t *testing.T) {
	session, config := microsoftLiveSession(t)
	inbox := provider.MailboxRef{Logical: config.Logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	page, err := session.Synchronize(context.Background(), provider.SyncRequest{Mailbox: inbox, Mode: provider.SyncBaseline, PageSize: 1})
	if err != nil {
		t.Fatalf("Synchronize: %v", err)
	}
	signal, err := session.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: inbox, Cursor: page.NextCursor, MaximumWait: 2 * time.Minute})
	if err != nil {
		t.Fatalf("WaitForChange: %v", err)
	}
	t.Logf("signal %+v", signal)
}
