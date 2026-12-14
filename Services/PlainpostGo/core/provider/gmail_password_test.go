package provider_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const gmailTestAppPassword = "abcdabcdabcdabcd"

var gmailTestRoles = map[provider.SpecialUse]string{
	provider.SpecialUseInbox: "INBOX", provider.SpecialUseSent: "[Gmail]/Sent Mail",
	provider.SpecialUseDrafts: "[Gmail]/Drafts", provider.SpecialUseTrash: "[Gmail]/Trash",
}

// A Gmail account moved with an app password stays a Gmail account: its
// session opens without any Google OAuth client, signs in with LOGIN and
// AUTH PLAIN, and negotiates X-GM-EXT-1 exactly like an OAuth Gmail session.
func TestImportGmailAppPasswordKeepsTheGmailKind(t *testing.T) {
	logs := captureGmailTestLogs(t)
	server := providertest.Start(t, providertest.Options{Gmail: true, User: "me@gmail.com", Password: gmailTestAppPassword})
	server.Deliver("INBOX", []byte("Message-ID: <first@example.test>\r\nFrom: Ada <ada@example.test>\r\nTo: me@gmail.com\r\nSubject: hello\r\nDate: Mon, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nhello there\r\n"))
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))

	harness := newGmailPasswordHarness(t)
	account, logical := gmailTestAccount(t)
	outcome, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "me@gmail.com", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
	})
	if err != nil || outcome.State != provider.ImportStateCreated || outcome.ProviderIdentity != "me@gmail.com" {
		t.Fatalf("ImportGmailAppPassword = %+v, %v", outcome, err)
	}
	record, found, err := harness.repository.LoadProviderImport(context.Background(), account, logical)
	if err != nil || !found {
		t.Fatalf("stored import found=%v err=%v", found, err)
	}
	if record.ProviderKind != provider.ProviderGmail || record.Session.Provider != provider.ProviderGmail || record.Session.GmailAuthentication != provider.GmailAppPassword ||
		record.Session.IMAPUsername != "me@gmail.com" || record.Session.SMTPUsername != "me@gmail.com" || record.Session.Generic != nil {
		t.Fatalf("stored record = %+v", record)
	}
	roles := map[provider.SpecialUse]string{}
	for _, mailbox := range record.Catalog.Mailboxes {
		roles[mailbox.SpecialUse] = mailbox.ID
	}
	for role, path := range gmailTestRoles {
		if roles[role] != path {
			t.Fatalf("role %s = %q, want %q (catalog %+v)", role, roles[role], path, record.Catalog)
		}
	}
	if roles[provider.SpecialUseAll] != "[Gmail]/All Mail" || roles[provider.SpecialUseJunk] != "[Gmail]/Spam" {
		t.Fatalf("optional Gmail roles = %+v", roles)
	}
	if value := harness.store.value(t, account, logical, host.SecretKindProviderPassword); string(value) != gmailTestAppPassword {
		t.Fatalf("stored provider_password = %q", value)
	}
	if harness.store.has(t, account, logical, host.SecretKindProviderOAuthCredential) {
		t.Fatal("an app-password import stored an OAuth credential")
	}

	// The stored configuration opens without any Google OAuth client.
	opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.ValidateSessionConfig(record.Session); err != nil {
		t.Fatalf("ValidateSessionConfig = %v", err)
	}
	session, err := opener.Open(context.Background(), record.Session, harness.store)
	if err != nil {
		t.Fatalf("Open(app-password Gmail) = %v", err)
	}
	defer session.Close()
	if capabilities := session.Capabilities(); capabilities.Provider != provider.ProviderGmail || capabilities.Authentication != provider.AuthenticationAppPassword || capabilities.SentPolicy != provider.SentProviderManaged {
		t.Fatalf("profile capabilities = %+v", capabilities)
	}
	if _, err := session.DiscoverMailboxes(context.Background()); err != nil {
		t.Fatalf("DiscoverMailboxes = %v", err)
	}
	// X-GM-EXT-1 was negotiated after login: Gmail labels and Gmail trash.
	if capabilities := session.Capabilities(); capabilities.LabelMode != provider.LabelGmailLabels || capabilities.DeleteMode != provider.DeleteGmailTrash || capabilities.MoveMode != provider.MoveNative {
		t.Fatalf("negotiated capabilities = %+v", capabilities)
	}
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: server.UIDValidity("INBOX")}
	page, err := session.Synchronize(context.Background(), provider.SyncRequest{Mailbox: inbox, Mode: provider.SyncBaseline, PageSize: 10})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil {
		t.Fatalf("Synchronize = %+v, %v", page, err)
	}
	message := page.Changes[0].Message
	if message.ProviderStableID == "" || message.ProviderThreadID == "" || message.RFCMessageID != "<first@example.test>" {
		t.Fatalf("synchronized message = %+v", message)
	}
	submit := provider.Operation{ID: "submit", Kind: provider.OperationSubmit, Submit: &provider.SubmitOperation{
		EnvelopeFrom: "me@gmail.com", Recipients: []string{"ada@example.test"}, MessageID: "<sent@example.test>",
		Message: []byte("Message-ID: <sent@example.test>\r\nFrom: me@gmail.com\r\nTo: ada@example.test\r\nSubject: hi\r\n\r\nbody\r\n"),
	}}
	if outcome, err := session.Apply(context.Background(), submit); err != nil || outcome.State != provider.OutcomeApplied || outcome.SentCopy != provider.SentCopyProviderManaged {
		t.Fatalf("Apply(submit) = %+v, %v", outcome, err)
	}
	if submissions := server.Submissions(); len(submissions) != 1 || !bytes.Contains(submissions[0].Message, []byte("Subject: hi")) {
		t.Fatalf("SMTP submissions = %+v", submissions)
	}

	commands := server.Commands()
	if !containsCommand(commands, "X-GM-LABELS") {
		t.Fatalf("the sync page did not fetch X-GM-LABELS: %q", commands)
	}
	if !containsCommand(commands, "LOGIN") || !containsCommand(commands, "AUTH PLAIN") || containsCommand(commands, "XOAUTH2") {
		t.Fatalf("app-password sign-in commands = %q", commands)
	}
	assertNoGmailTestSecret(t, logs.String(), strings.Join(commands, "\n"), fmt.Sprintf("%+v %#v", record, outcome))
}

func TestImportGmailAppPasswordRejectedPasswordIsProviderAuthentication(t *testing.T) {
	logs := captureGmailTestLogs(t)
	server := providertest.Start(t, providertest.Options{Gmail: true, User: "me@gmail.com", Password: gmailTestAppPassword})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
	harness := newGmailPasswordHarness(t)
	account, logical := gmailTestAccount(t)
	const wrong = "zyxwzyxwzyxwzyxw"
	_, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "me@gmail.com", Password: []byte(wrong), Roles: gmailTestRoles,
	})
	var providerErr *provider.ProviderError
	if !errors.As(err, &providerErr) || providerErr.Tag != provider.TagAuthentication {
		t.Fatalf("rejected password err = %v, want %s", err, provider.TagAuthentication)
	}
	if _, found, _ := harness.repository.LoadProviderImport(context.Background(), account, logical); found || harness.repository.commitCount() != 0 {
		t.Fatal("a rejected password was committed")
	}
	if harness.store.has(t, account, logical, host.SecretKindProviderPassword) {
		t.Fatal("a rejected password was stored")
	}
	if !containsCommand(server.Commands(), "LOGIN") {
		t.Fatalf("the Node never tried LOGIN: %q", server.Commands())
	}
	for _, text := range []string{logs.String(), err.Error(), strings.Join(server.Commands(), "\n")} {
		if strings.Contains(text, wrong) {
			t.Fatalf("the rejected password leaked: %q", text)
		}
	}
}

func TestImportGmailAppPasswordStripsSpacesAndRejectsMalformed(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Gmail: true, User: "me@gmail.com", Password: gmailTestAppPassword})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
	harness := newGmailPasswordHarness(t)
	account, logical := gmailTestAccount(t)

	for _, malformed := range []string{"", "short", "ABCDABCDABCDABCD", "abcdabcdabcdabcd1", "abcdabcdabcdabc1", "abcdabcdabcdabc", "abcd-abcd-abcd-abcd", "abcd\tabcd abcd abcd", "abcdabcdabcdabcdabcd"} {
		password := []byte(malformed)
		_, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
			Logical: logical, ExpectedIdentity: "me@gmail.com", Password: password, Roles: gmailTestRoles,
		})
		if !errors.Is(err, provider.ErrInvalid) {
			t.Fatalf("password %q err = %v, want invalid", malformed, err)
		}
		if len(password) != 0 && !bytes.Equal(password, make([]byte, len(password))) {
			t.Fatalf("password %q was not wiped", malformed)
		}
	}
	for _, identity := range []string{"Me@gmail.com", "me", "me@gmail.com\n"} {
		_, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
			Logical: logical, ExpectedIdentity: identity, Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
		})
		if !errors.Is(err, provider.ErrInvalid) {
			t.Fatalf("identity %q err = %v, want invalid", identity, err)
		}
	}
	if commands := server.Commands(); len(commands) != 0 {
		t.Fatalf("a malformed request reached the provider: %q", commands)
	}

	spaced := []byte("abcd abcd abcd abcd")
	outcome, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "me@gmail.com", Password: spaced, Roles: gmailTestRoles,
	})
	if err != nil || outcome.State != provider.ImportStateCreated {
		t.Fatalf("spaced password = %+v, %v", outcome, err)
	}
	if !bytes.Equal(spaced, make([]byte, len(spaced))) {
		t.Fatal("the request password was not wiped")
	}
	if value := harness.store.value(t, account, logical, host.SecretKindProviderPassword); string(value) != gmailTestAppPassword {
		t.Fatalf("stored password = %q, want the password without spaces", value)
	}
	// The same password again, written either way, is unchanged.
	again, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "me@gmail.com", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
	})
	if err != nil || again.State != provider.ImportStateUnchanged {
		t.Fatalf("repeat = %+v, %v", again, err)
	}
}

// A Workspace address is accepted when its IMAP login on imap.gmail.com
// succeeds; role paths the account doesn't have are a conflict.
func TestImportGmailAppPasswordAcceptsWorkspaceAndChecksRoles(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Gmail: true, User: "ada@company.example", Password: gmailTestAppPassword})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
	harness := newGmailPasswordHarness(t)
	account, logical := gmailTestAccount(t)
	wrongRoles := map[provider.SpecialUse]string{}
	for role, path := range gmailTestRoles {
		wrongRoles[role] = path
	}
	wrongRoles[provider.SpecialUseSent] = "Sent"
	if _, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "ada@company.example", Password: []byte(gmailTestAppPassword), Roles: wrongRoles,
	}); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("roles the account doesn't have err = %v, want conflict", err)
	}
	outcome, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "ada@company.example", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
	})
	if err != nil || outcome.State != provider.ImportStateCreated || outcome.ProviderIdentity != "ada@company.example" {
		t.Fatalf("Workspace import = %+v, %v", outcome, err)
	}
}

// An unreachable provider is unavailable, never an authentication failure.
func TestImportGmailAppPasswordProviderDownIsUnavailable(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Gmail: true, User: "me@gmail.com", Password: gmailTestAppPassword, Down: true})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
	harness := newGmailPasswordHarness(t)
	account, logical := gmailTestAccount(t)
	if _, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "me@gmail.com", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
	}); !errors.Is(err, provider.ErrUnavailable) {
		t.Fatalf("provider down err = %v, want unavailable", err)
	}
	server.SetDown(false)
	if outcome, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "me@gmail.com", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
	}); err != nil || outcome.State != provider.ImportStateCreated {
		t.Fatalf("provider back up = %+v, %v", outcome, err)
	}
}

// Every Gmail configuration stored before app passwords (GmailAuthentication
// "") encodes exactly as it did: the new field adds no key.
func TestStoredOAuthGmailConfigIsUnchanged(t *testing.T) {
	account, _ := identity.ParseAccountID("75757575-7575-4575-8575-757575757575")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x75}, 32))
	raw, err := json.Marshal(provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGmail, IMAPUsername: "ada@gmail.com", SMTPUsername: "ada@gmail.com", GoogleOAuthClient: provider.GoogleOAuthClientDesktop})
	const today = `{"Account":[117,117,117,117,117,117,69,117,133,117,117,117,117,117,117,117],"Logical":[117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117,117],"Provider":"gmail","IMAPUsername":"ada@gmail.com","SMTPUsername":"ada@gmail.com","Generic":null,"GoogleOAuthClient":"desktop","CredentialGeneration":0}`
	if err != nil || string(raw) != today {
		t.Fatalf("OAuth Gmail config JSON = %s, %v\nwant %s", raw, err, today)
	}
	// An OAuth Gmail session still needs its Google OAuth client and its OAuth
	// credential, and an app-password Gmail session reads provider_password.
	config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGmail, IMAPUsername: "ada@gmail.com", SMTPUsername: "ada@gmail.com"}
	opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := opener.Open(context.Background(), config, newGmailTestSecretStore()); !errors.Is(err, provider.ErrAuthentication) {
		t.Fatalf("OAuth Gmail without a client err = %v, want authentication", err)
	}
	for _, invalid := range []provider.SessionConfig{
		{Account: account, Logical: logical, Provider: provider.ProviderGmail, IMAPUsername: "ada@gmail.com", SMTPUsername: "ada@gmail.com", GmailAuthentication: "password"},
		{Account: account, Logical: logical, Provider: provider.ProviderGmail, IMAPUsername: "ada@gmail.com", SMTPUsername: "ada@gmail.com", GmailAuthentication: provider.GmailAppPassword, GoogleOAuthClient: provider.GoogleOAuthClientDesktop},
		{Account: account, Logical: logical, Provider: provider.ProviderICloud, IMAPUsername: "ada@icloud.com", SMTPUsername: "ada@icloud.com", GmailAuthentication: provider.GmailAppPassword},
	} {
		if err := provider.ValidateSessionConfig(invalid); !errors.Is(err, provider.ErrInvalid) {
			t.Fatalf("ValidateSessionConfig(%+v) = %v, want invalid", invalid, err)
		}
	}
}

// The redaction methods keep the password out of every format and log.
func TestGmailPasswordImportNeverFormatsItsPassword(t *testing.T) {
	request := provider.GmailPasswordImport{ExpectedIdentity: "me@gmail.com", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles}
	logs := captureGmailTestLogs(t)
	slog.Info("request", "value", request)
	assertNoGmailTestSecret(t, fmt.Sprintf("%v %+v %#v %s", request, request, request, request), logs.String())
	if strings.Contains(fmt.Sprintf("%v", request), "me@gmail.com") {
		t.Fatal("the request formatted its identity")
	}
}

type gmailPasswordHarness struct {
	importer   *provider.ProviderImport
	store      *gmailTestSecretStore
	repository *gmailTestImportRepository
}

func newGmailPasswordHarness(t *testing.T) gmailPasswordHarness {
	t.Helper()
	opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	store := newGmailTestSecretStore()
	repository := &gmailTestImportRepository{records: map[identity.LogicalMailboxID]provider.ProviderImportRecord{}}
	// No Desktop client: a Node with Gmail OAuth off still takes app passwords.
	importer, err := provider.NewProviderImport(provider.ProviderImportDependencies{
		Opener: opener, Secrets: store, Repository: repository, Reconfigurer: gmailTestReconfigurer{}, Digest: provider.NewProviderImportDigest(store),
	})
	if err != nil {
		t.Fatal(err)
	}
	if importer.GoogleImportConfigured() || importer.GoogleAuthorizeConfigured() {
		t.Fatal("the harness importer has a Google OAuth client")
	}
	return gmailPasswordHarness{importer: importer, store: store, repository: repository}
}

func gmailTestAccount(t *testing.T) (identity.AccountID, identity.LogicalMailboxID) {
	t.Helper()
	account, err := identity.ParseAccountID("6a6a6a6a-6a6a-4a6a-8a6a-6a6a6a6a6a6a")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x6a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return account, logical
}

func containsCommand(commands []string, fragment string) bool {
	for _, command := range commands {
		if strings.Contains(strings.ToUpper(command), strings.ToUpper(fragment)) {
			return true
		}
	}
	return false
}

func assertNoGmailTestSecret(t *testing.T, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if strings.Contains(text, gmailTestAppPassword) || strings.Contains(text, "abcd abcd") {
			t.Fatalf("the app password leaked: %q", text)
		}
	}
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func captureGmailTestLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	buffer := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buffer, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buffer
}

type gmailTestSecretStore struct {
	mu     sync.Mutex
	values map[host.SecretRef][]byte
}

func newGmailTestSecretStore() *gmailTestSecretStore {
	return &gmailTestSecretStore{values: map[host.SecretRef][]byte{}}
}

func (store *gmailTestSecretStore) Put(_ context.Context, ref host.SecretRef, value []byte) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.values[ref] = append([]byte(nil), value...)
	return nil
}

func (store *gmailTestSecretStore) Get(_ context.Context, ref host.SecretRef) ([]byte, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	value, ok := store.values[ref]
	if !ok {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), value...), nil
}

func (store *gmailTestSecretStore) Delete(_ context.Context, ref host.SecretRef) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	delete(store.values, ref)
	return nil
}

func (store *gmailTestSecretStore) has(t *testing.T, account identity.AccountID, logical identity.LogicalMailboxID, kind host.SecretKind) bool {
	t.Helper()
	ref, err := host.NewMailboxSecretRef(account, logical, kind)
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	_, ok := store.values[ref]
	return ok
}

func (store *gmailTestSecretStore) value(t *testing.T, account identity.AccountID, logical identity.LogicalMailboxID, kind host.SecretKind) []byte {
	t.Helper()
	ref, err := host.NewMailboxSecretRef(account, logical, kind)
	if err != nil {
		t.Fatal(err)
	}
	value, err := store.Get(context.Background(), ref)
	if err != nil {
		t.Fatalf("secret %s: %v", kind, err)
	}
	return value
}

type gmailTestReconfigurer struct{}

func (gmailTestReconfigurer) Reconfigure(context.Context, identity.AccountID) error { return nil }

type gmailTestImportRepository struct {
	mu      sync.Mutex
	records map[identity.LogicalMailboxID]provider.ProviderImportRecord
	commits int
}

func (*gmailTestImportRepository) ReserveProviderImport(context.Context, identity.AccountID, identity.LogicalMailboxID) error {
	return nil
}

func (repository *gmailTestImportRepository) LoadProviderImport(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID) (provider.ProviderImportRecord, bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	record, ok := repository.records[logical]
	return record, ok, nil
}

func (repository *gmailTestImportRepository) LookupProviderImportByIdentity(_ context.Context, _ identity.AccountID, providerIdentity string) (provider.ProviderImportRecord, bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	for _, record := range repository.records {
		if provider.CanonicalGmailIdentity(record.ProviderIdentity) == provider.CanonicalGmailIdentity(providerIdentity) {
			return record, true, nil
		}
	}
	return provider.ProviderImportRecord{}, false, nil
}

func (repository *gmailTestImportRepository) CommitProviderImport(_ context.Context, record provider.ProviderImportRecord) (string, []provider.GoogleDiscoveredMailbox, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.commits++
	state := provider.ImportStateCreated
	if stored, ok := repository.records[record.Logical]; ok {
		state = provider.ImportStateReplaced
		if stored.Digest == record.Digest {
			state = provider.ImportStateUnchanged
		}
	}
	record.Mailboxes = nil
	for _, mailbox := range record.Catalog.Mailboxes {
		record.Mailboxes = append(record.Mailboxes, provider.GoogleDiscoveredMailbox{DisplayName: mailbox.ID, Handle: base64.RawURLEncoding.EncodeToString([]byte(mailbox.ID)), Role: string(mailbox.SpecialUse)})
	}
	repository.records[record.Logical] = record
	return state, record.Mailboxes, nil
}

func (repository *gmailTestImportRepository) DisableProviderImport(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, _ string) (bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	_, ok := repository.records[logical]
	return ok, nil
}

func (repository *gmailTestImportRepository) RemoveProviderImport(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, _ string) (bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	_, ok := repository.records[logical]
	delete(repository.records, logical)
	return ok, nil
}

func (repository *gmailTestImportRepository) commitCount() int {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	return repository.commits
}

// The fake refuses any user name but the expected one, so a successful import
// proves the Node signs in with the address as typed.
func TestImportGmailAppPasswordSignsInWithTheTypedAddress(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Gmail: true, User: "Ada.L@gmail.com", Password: gmailTestAppPassword})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
	harness := newGmailPasswordHarness(t)
	account, logical := gmailTestAccount(t)
	// The identity is lower-case on the wire; the fake expects another spelling.
	if _, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "ada.l@gmail.com", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
	}); !errors.Is(err, provider.ErrAuthentication) {
		t.Fatalf("another user name err = %v, want authentication", err)
	}
	other := providertest.Start(t, providertest.Options{Gmail: true, User: "ada.l@gmail.com", Password: gmailTestAppPassword})
	imap, smtp = other.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
	outcome, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "ada.l@gmail.com", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
	})
	if err != nil || outcome.ProviderIdentity != "ada.l@gmail.com" {
		t.Fatalf("typed address = %+v, %v", outcome, err)
	}
	record, _, _ := harness.repository.LoadProviderImport(context.Background(), account, logical)
	if record.ProviderIdentity != "ada.l@gmail.com" || record.Session.IMAPUsername != "ada.l@gmail.com" || record.Session.SMTPUsername != "ada.l@gmail.com" {
		t.Fatalf("stored record = %+v", record)
	}
	if other.Logins() < 2 {
		t.Fatalf("IMAP and SMTP logins = %d", other.Logins())
	}
}

func TestCanonicalGmailIdentity(t *testing.T) {
	for input, want := range map[string]string{
		"adal@gmail.com": "adal@gmail.com", "ada.l@gmail.com": "adal@gmail.com", "A.da.L+news@GoogleMail.com": "adal@gmail.com",
		"ada+x+y@gmail.com": "ada@gmail.com", "ada.l@company.example": "ada.l@company.example", "ada+tag@company.example": "ada+tag@company.example",
		"ada.l@gmail.com.example": "ada.l@gmail.com.example",
	} {
		if got := provider.CanonicalGmailIdentity(input); got != want {
			t.Fatalf("CanonicalGmailIdentity(%q) = %q, want %q", input, got, want)
		}
	}
}

// A dotted, +tagged or googlemail.com variant of an imported Gmail address is
// the same mailbox: importing it on another logical mailbox conflicts, with no
// sign-in reason (both use app passwords).
func TestImportGmailAppPasswordRefusesAVariantOfAnImportedAddress(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Gmail: true, User: "adal@gmail.com", Password: gmailTestAppPassword})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
	harness := newGmailPasswordHarness(t)
	account, logical := gmailTestAccount(t)
	if _, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "adal@gmail.com", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
	}); err != nil {
		t.Fatal(err)
	}
	other, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x6b}, 32))
	for _, variant := range []string{"ada.l@gmail.com", "adal+news@gmail.com", "adal@googlemail.com"} {
		_, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
			Logical: other, ExpectedIdentity: variant, Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
		})
		var providerErr *provider.ProviderError
		if !errors.As(err, &providerErr) || providerErr.Tag != provider.TagConflict || providerErr.Detail == provider.DetailSignInMismatch {
			t.Fatalf("variant %q err = %#v, want a plain conflict", variant, err)
		}
	}
}

// A Gmail account already on the Node with Google sign-in switches to an app
// password in place (issue #50): the same logical mailbox is replaced, signs in
// with LOGIN, holds the password and forgets the Google token. On another
// logical mailbox the same account still conflicts, before any provider
// connection, and says it is the sign-in.
func TestImportGmailAppPasswordSwitchesAnOAuthAccountInPlace(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Gmail: true, User: "me@gmail.com", Password: gmailTestAppPassword})
	imap, smtp := server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
	harness := newGmailPasswordHarness(t)
	account, logical := gmailTestAccount(t)
	oauth := provider.ProviderImportRecord{Account: account, Logical: logical, ProviderIdentity: "me@gmail.com", ProviderKind: provider.ProviderGmail, Digest: [32]byte{1},
		Session: provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGmail, IMAPUsername: "me@gmail.com", SMTPUsername: "me@gmail.com", GoogleOAuthClient: provider.GoogleOAuthClientDesktop}}
	harness.repository.records[logical] = oauth
	tokenRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := harness.store.Put(context.Background(), tokenRef, []byte(`{"refresh_token":"old"}`)); err != nil {
		t.Fatal(err)
	}

	other, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x6b}, 32))
	for _, variant := range []string{"me@gmail.com", "m.e@googlemail.com"} {
		_, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
			Logical: other, ExpectedIdentity: variant, Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
		})
		var providerErr *provider.ProviderError
		if !errors.As(err, &providerErr) || providerErr.Tag != provider.TagConflict || providerErr.Detail != provider.DetailSignInMismatch {
			t.Fatalf("%s on another logical mailbox: err = %#v, want a sign-in mismatch", variant, err)
		}
	}
	if commands := server.Commands(); len(commands) != 0 {
		t.Fatalf("a sign-in mismatch reached the provider: %q", commands)
	}

	outcome, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "me@gmail.com", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
	})
	if err != nil || outcome.State != provider.ImportStateReplaced || outcome.ProviderIdentity != "me@gmail.com" {
		t.Fatalf("switch outcome = %+v, %v; want replaced", outcome, err)
	}
	stored := harness.repository.records[logical]
	if stored.Session.GmailAuthentication != provider.GmailAppPassword || stored.ProviderKind != provider.ProviderGmail || stored.Digest == oauth.Digest {
		t.Fatalf("stored after the switch = %+v", stored.Session)
	}
	if harness.store.has(t, account, logical, host.SecretKindProviderOAuthCredential) {
		t.Fatal("the switch kept the Google token")
	}
	if got := harness.store.value(t, account, logical, host.SecretKindProviderPassword); string(got) != strings.ReplaceAll(gmailTestAppPassword, " ", "") {
		t.Fatalf("stored password = %q", got)
	}
	if commands := server.Commands(); !containsCommand(commands, "LOGIN") || containsCommand(commands, "XOAUTH2") {
		t.Fatalf("the switch did not sign in with the password: %q", commands)
	}
	// A repeat is unchanged: the account is an app-password account now.
	if outcome, err := harness.importer.ImportGmailAppPassword(context.Background(), account, provider.GmailPasswordImport{
		Logical: logical, ExpectedIdentity: "me@gmail.com", Password: []byte(gmailTestAppPassword), Roles: gmailTestRoles,
	}); err != nil || outcome.State != provider.ImportStateUnchanged {
		t.Fatalf("repeat outcome = %+v, %v", outcome, err)
	}
}
