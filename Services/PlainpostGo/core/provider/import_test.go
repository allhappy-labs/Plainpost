package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestImportGoogleTokenRefusesIdentityMismatchWithoutStoringSecret(t *testing.T) {
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	importer := newTestProviderImport(t, store, repository, &fakeGoogle{profileEmail: "mallory@example.test"})
	_, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//refresh")})
	if !errors.Is(err, ErrAuthentication) {
		t.Fatalf("err = %v, want authentication", err)
	}
	if store.puts != 0 || repository.commits != 0 {
		t.Fatalf("mismatch persisted puts=%d commits=%d", store.puts, repository.commits)
	}
}

func TestImportGoogleTokenIsIdempotentAndReplacesRotatedCredential(t *testing.T) {
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	google := &fakeGoogle{profileEmail: "ada@example.test"} // pointer: refreshCalls() observes calls made by the importer
	importer := newTestProviderImport(t, store, repository, google)
	request := GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//first")}
	first, err := importer.ImportGoogleToken(context.Background(), testAccount(t), request)
	if err != nil || first.State != "created" {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	again, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: request.Logical, ExpectedIdentity: request.ExpectedIdentity, RefreshToken: []byte("1//first")})
	if err != nil || again.State != "unchanged" || google.refreshCalls() != 1 {
		t.Fatalf("again=%+v err=%v refreshes=%d", again, err, google.refreshCalls())
	}
	replaced, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: request.Logical, ExpectedIdentity: request.ExpectedIdentity, RefreshToken: []byte("1//second")})
	if err != nil || replaced.State != "replaced" {
		t.Fatalf("replaced=%+v err=%v", replaced, err)
	}
	if len(first.Mailboxes) != 4 || !sameImportMailboxes(first.Mailboxes, again.Mailboxes) || !sameImportMailboxes(first.Mailboxes, replaced.Mailboxes) {
		t.Fatalf("mailboxes first=%+v again=%+v replaced=%+v", first.Mailboxes, again.Mailboxes, replaced.Mailboxes)
	}
	record := repository.records[request.Logical]
	if record.Session.Provider != ProviderGmail || record.Session.GoogleOAuthClient != GoogleOAuthClientDesktop || record.Session.IMAPUsername != "ada@example.test" || record.ProviderKind != ProviderGmail {
		t.Fatalf("committed session = %+v", record)
	}
	document := store.value(t, testAccount(t), request.Logical, host.SecretKindProviderOAuthCredential)
	credential, err := parseGmailCredential(document, time.Now())
	if err != nil || credential.RefreshToken != "1//second" || credential.AccessToken == "" {
		t.Fatalf("stored credential refresh=%q err=%v", credential.RefreshToken, err)
	}
	if bytes.Contains([]byte(fmt.Sprintf("%v %+v %#v", request, request, request)), []byte("1//first")) {
		t.Fatal("GoogleTokenImport formatting revealed the refresh token")
	}
}

func TestImportGoogleTokenDigestIsKeyedOverIdentityAndToken(t *testing.T) {
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	importer := newTestProviderImport(t, store, repository, &fakeGoogle{profileEmail: "Ada@Example.test"})
	if _, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//refresh")}); err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, testDigestKey)
	mac.Write([]byte("google\x00ada@example.test\x001//refresh"))
	stored := repository.records[testLogical(t)]
	if want := mac.Sum(nil); !bytes.Equal(stored.Digest[:], want) {
		t.Fatalf("digest = %x, want %x", repository.records[testLogical(t)].Digest, want)
	}
}

func TestImportGoogleTokenConflictsWhenIdentityBelongsToAnotherLogicalMailbox(t *testing.T) {
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	google := &fakeGoogle{profileEmail: "ada@example.test"}
	importer := newTestProviderImport(t, store, repository, google)
	if _, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//first")}); err != nil {
		t.Fatal(err)
	}
	puts := store.puts
	other := testLogicalByte(t, 9)
	_, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: other, ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//first")})
	if !errors.Is(err, ErrConflict) || google.refreshCalls() != 1 || store.puts != puts {
		t.Fatalf("err=%v refreshes=%d puts=%d", err, google.refreshCalls(), store.puts)
	}
	// A different identity for an already imported logical mailbox conflicts too.
	_, err = importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "grace@example.test", RefreshToken: []byte("1//grace")})
	if !errors.Is(err, ErrConflict) || google.refreshCalls() != 1 {
		t.Fatalf("identity change err=%v refreshes=%d", err, google.refreshCalls())
	}
}

func TestImportGoogleTokenInvalidGrantIsAuthenticationThroughDesktopClient(t *testing.T) {
	var clientIDs []string
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != googleTokenEndpoint {
			return nil, errors.New("unexpected endpoint")
		}
		if err := request.ParseForm(); err != nil {
			return nil, err
		}
		clientIDs = append(clientIDs, request.PostForm.Get("client_id"))
		if request.PostForm.Get("grant_type") != "refresh_token" || request.PostForm.Get("refresh_token") != "1//revoked" || request.PostForm.Get("client_secret") != "desktop-secret" {
			return nil, errors.New("unexpected refresh form")
		}
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"error":"invalid_grant"}`)}}, nil
	})}
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	opener, err := NewOpenerWithClients(GoogleOAuthRuntimeConfig{ClientID: "web.apps.googleusercontent.com"}, GoogleOAuthRuntimeConfig{ClientID: "desktop.apps.googleusercontent.com", ClientSecretLoader: func() ([]byte, error) { return []byte("desktop-secret"), nil }})
	if err != nil {
		t.Fatal(err)
	}
	importer, err := NewProviderImport(ProviderImportDependencies{
		Desktop: GoogleOAuthRuntimeConfig{ClientID: "desktop.apps.googleusercontent.com", ClientSecretLoader: func() ([]byte, error) { return []byte("desktop-secret"), nil }},
		HTTP:    client, Opener: opener, Secrets: store, Repository: repository, Reconfigurer: &recordingImportReconfigurer{}, Digest: testDigest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !importer.GoogleImportConfigured() {
		t.Fatal("Desktop client configured but Google import unavailable")
	}
	_, err = importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//revoked")})
	if !errors.Is(err, ErrAuthentication) || store.puts != 0 || repository.commits != 0 || len(clientIDs) != 1 || clientIDs[0] != "desktop.apps.googleusercontent.com" {
		t.Fatalf("err=%v puts=%d commits=%d clients=%v", err, store.puts, repository.commits, clientIDs)
	}

	withoutDesktop, err := NewProviderImport(ProviderImportDependencies{HTTP: client, Opener: opener, Secrets: store, Repository: repository, Reconfigurer: &recordingImportReconfigurer{}, Digest: testDigest})
	if err != nil {
		t.Fatal(err)
	}
	if withoutDesktop.GoogleImportConfigured() {
		t.Fatal("Google import reported without a Desktop client")
	}
	if _, err := withoutDesktop.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//x")}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("import without Desktop client err=%v, want unavailable", err)
	}
}

func TestImportGoogleTokenRequiresMailScopeAndSelectableRoles(t *testing.T) {
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	google := &fakeGoogle{profileEmail: "ada@example.test", scope: "https://www.googleapis.com/auth/calendar"}
	importer := newTestProviderImport(t, store, repository, google)
	if _, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//x")}); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("calendar-only grant err=%v", err)
	}
	google.scope = "https://www.googleapis.com/auth/calendar https://mail.google.com/"
	importer.discoverGoogle = func(context.Context, identity.AccountID, string, oauthCredential) (MailboxCatalog, error) {
		catalog := testGmailCatalog()
		catalog.Mailboxes[3].Selectable = false // trash
		return catalog, nil
	}
	if _, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//x")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing trash err=%v, want conflict", err)
	}
	if store.puts != 0 || repository.commits != 0 {
		t.Fatalf("refused import persisted puts=%d commits=%d", store.puts, repository.commits)
	}
	importer.discoverGoogle = func(context.Context, identity.AccountID, string, oauthCredential) (MailboxCatalog, error) {
		return testGmailCatalog(), nil
	}
	outcome, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//x")})
	if err != nil || outcome.State != "created" {
		t.Fatalf("merged calendar+mail grant outcome=%+v err=%v", outcome, err)
	}
}

func TestImportIMAPVerifiesLoginAndRolePaths(t *testing.T) {
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	importer := newTestProviderImport(t, store, repository, &fakeGoogle{profileEmail: "ada@example.test"})
	var loginPassword string
	var loginConfig SessionConfig
	importer.discoverGeneric = func(_ context.Context, config SessionConfig, password []byte) (MailboxCatalog, error) {
		loginConfig, loginPassword = config, string(password)
		return testIMAPCatalog(), nil
	}
	outcome, err := importer.ImportIMAP(context.Background(), testAccount(t), testIMAPImport(t))
	if err != nil || outcome.State != "created" || len(outcome.Mailboxes) != 5 || outcome.ProviderIdentity != "ada@example.test" {
		t.Fatalf("outcome=%+v err=%v", outcome, err)
	}
	if loginPassword != "imap-password" || loginConfig.Provider != ProviderGeneric || loginConfig.IMAPUsername != "ada-login" || loginConfig.Generic == nil || loginConfig.Generic.IMAP.Host != "imap.example.test" {
		t.Fatalf("login config=%+v", loginConfig)
	}
	record := repository.records[testLogical(t)]
	roles := map[SpecialUse]string{}
	for _, mailbox := range record.Catalog.Mailboxes {
		roles[mailbox.SpecialUse] = mailbox.ID
	}
	if record.ProviderKind != ProviderGeneric || record.Session.Generic.Overrides.SentID != "Sent Items" || roles[SpecialUseArchive] != "Archive" || roles[SpecialUseTrash] != "Deleted Items" {
		t.Fatalf("committed record = %+v", record)
	}
	if value := store.value(t, testAccount(t), testLogical(t), host.SecretKindProviderPassword); string(value) != "imap-password" {
		t.Fatal("stored IMAP password differs")
	}
	unchanged, err := importer.ImportIMAP(context.Background(), testAccount(t), testIMAPImport(t))
	if err != nil || unchanged.State != "unchanged" {
		t.Fatalf("repeat outcome=%+v err=%v", unchanged, err)
	}
	rotated := testIMAPImport(t)
	rotated.Password = []byte("new-password")
	if replaced, err := importer.ImportIMAP(context.Background(), testAccount(t), rotated); err != nil || replaced.State != "replaced" {
		t.Fatalf("rotated outcome=%+v err=%v", replaced, err)
	}
}

func TestImportIMAPRefusalsPersistNothing(t *testing.T) {
	for _, test := range []struct {
		name    string
		mutate  func(*IMAPImport)
		login   error
		catalog func(MailboxCatalog) MailboxCatalog
		want    error
	}{
		{name: "login failure", login: NewError(TagAuthentication, RetryNever, 0, nil), want: ErrAuthentication},
		{name: "profile identity mismatch", mutate: func(request *IMAPImport) { request.Profile.ProviderIdentity = "mallory@example.test" }, want: ErrAuthentication},
		{name: "role path missing", catalog: func(catalog MailboxCatalog) MailboxCatalog {
			catalog.Mailboxes = catalog.Mailboxes[:len(catalog.Mailboxes)-1] // Archive
			return catalog
		}, want: ErrConflict},
		{name: "role path not selectable", catalog: func(catalog MailboxCatalog) MailboxCatalog {
			catalog.Mailboxes[1].Selectable = false
			return catalog
		}, want: ErrConflict},
		{name: "missing required role", mutate: func(request *IMAPImport) { delete(request.Roles, SpecialUseDrafts) }, want: ErrInvalid},
		{name: "unsupported role", mutate: func(request *IMAPImport) { request.Roles[SpecialUseJunk] = "Junk" }, want: ErrInvalid},
		{name: "upper-case host", mutate: func(request *IMAPImport) { request.Profile.IMAP.Host = "IMAP.example.test" }, want: ErrInvalid},
		{name: "underscore host", mutate: func(request *IMAPImport) { request.Profile.SMTP.Host = "smtp_1.example.test" }, want: ErrInvalid},
		{name: "IDN host", mutate: func(request *IMAPImport) { request.Profile.SMTP.Host = "smtp.bücher.example" }, want: ErrInvalid},
		{name: "sent override differs from role", mutate: func(request *IMAPImport) { request.Profile.Overrides.SentID = "Sent" }, want: ErrInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newRecordingSecretStore()
			repository := newRecordingImportRepository()
			importer := newTestProviderImport(t, store, repository, &fakeGoogle{profileEmail: "ada@example.test"})
			importer.discoverGeneric = func(context.Context, SessionConfig, []byte) (MailboxCatalog, error) {
				if test.login != nil {
					return MailboxCatalog{}, test.login
				}
				catalog := testIMAPCatalog()
				if test.catalog != nil {
					catalog = test.catalog(catalog)
				}
				return catalog, nil
			}
			request := testIMAPImport(t)
			if test.mutate != nil {
				test.mutate(&request)
			}
			if _, err := importer.ImportIMAP(context.Background(), testAccount(t), request); !errors.Is(err, test.want) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}
			if store.puts != 0 || repository.commits != 0 || repository.reservations != 0 {
				t.Fatalf("refusal persisted puts=%d commits=%d reservations=%d", store.puts, repository.commits, repository.reservations)
			}
		})
	}
}

func TestImportCancellationBeforeCommitLeavesNoSecret(t *testing.T) {
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	importer := newTestProviderImport(t, store, repository, &fakeGoogle{profileEmail: "ada@example.test"})
	ctx, cancel := context.WithCancel(context.Background())
	repository.beforeCommit = cancel // the caller goes away after the credential was sealed
	_, err := importer.ImportGoogleToken(ctx, testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//x")})
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want unavailable cancellation", err)
	}
	if store.puts != 1 || store.len() != 0 || len(repository.records) != 0 {
		t.Fatalf("puts=%d retained=%d records=%d", store.puts, store.len(), len(repository.records))
	}

	// A cancelled replace restores the previously working credential.
	repository.beforeCommit = nil
	if _, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//working")}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	repository.beforeCommit = cancel
	if _, err := importer.ImportGoogleToken(ctx, testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//abandoned")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled replace err = %v", err)
	}
	credential, err := parseGmailCredential(store.value(t, testAccount(t), testLogical(t), host.SecretKindProviderOAuthCredential), time.Now())
	if err != nil || credential.RefreshToken != "1//working" {
		t.Fatalf("credential after cancelled replace = %q, %v", credential.RefreshToken, err)
	}

	// Cancellation before anything is sealed never writes.
	puts := store.puts
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	if _, err := importer.ImportGoogleToken(ctx, testAccount(t), GoogleTokenImport{Logical: testLogicalByte(t, 5), ExpectedIdentity: "grace@example.test", RefreshToken: []byte("1//y")}); !errors.Is(err, ErrUnavailable) || store.puts != puts {
		t.Fatalf("pre-cancelled err=%v puts=%d", err, store.puts)
	}
}

func TestImportConcurrentImportsForOneAccountSerialize(t *testing.T) {
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	google := &fakeGoogle{profileEmail: "ada@example.test", gate: make(chan struct{})}
	importer := newTestProviderImport(t, store, repository, google)
	importer.discoverGoogle = func(_ context.Context, _ identity.AccountID, providerIdentity string, _ oauthCredential) (MailboxCatalog, error) {
		return testGmailCatalog(), nil
	}
	google.identityFor = func(token string) string { return strings.TrimPrefix(token, "1//") + "@example.test" }
	var wait sync.WaitGroup
	results := make([]error, 3)
	for index, name := range []string{"ada", "grace", "hopper"} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, results[index] = importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogicalByte(t, byte(index+1)), ExpectedIdentity: name + "@example.test", RefreshToken: []byte("1//" + name)})
		}()
	}
	for range 3 {
		google.gate <- struct{}{}
	}
	wait.Wait()
	for _, err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	if google.maxConcurrent() != 1 || len(repository.records) != 3 {
		t.Fatalf("max concurrent imports = %d records=%d", google.maxConcurrent(), len(repository.records))
	}
}

func TestRemoveProviderRequiresIdentityAndErasesCredentials(t *testing.T) {
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	reconfigurer := &recordingImportReconfigurer{}
	importer := newTestProviderImport(t, store, repository, &fakeGoogle{profileEmail: "ada@example.test"})
	importer.reconfigurer = reconfigurer
	repository.store = store
	if removed, err := importer.Remove(context.Background(), testAccount(t), testLogical(t), "ada@example.test"); err != nil || removed {
		t.Fatalf("absent removed=%v err=%v", removed, err)
	}
	if _, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//x")}); err != nil {
		t.Fatal(err)
	}
	calls := reconfigurer.calls
	if removed, err := importer.Remove(context.Background(), testAccount(t), testLogical(t), "grace@example.test"); !errors.Is(err, ErrAuthentication) || removed || store.len() != 1 || reconfigurer.calls != calls {
		t.Fatalf("wrong identity removed=%v err=%v secrets=%d reconfigures=%d", removed, err, store.len(), reconfigurer.calls-calls)
	}
	if removed, err := importer.Remove(context.Background(), testAccount(t), testLogical(t), "ada@example.test"); err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	if store.len() != 0 || len(repository.records) != 0 || reconfigurer.calls != calls+1 || repository.disabledBeforeSecretDelete != true {
		t.Fatalf("after remove secrets=%d records=%d reconfigures=%d disabledFirst=%v", store.len(), len(repository.records), reconfigurer.calls-calls, repository.disabledBeforeSecretDelete)
	}
	if outcome, err := importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//x")}); err != nil || outcome.State != "created" {
		t.Fatalf("re-import after remove outcome=%+v err=%v", outcome, err)
	}
}

func TestProviderImportRedactsCredentialsFromErrorsAndLogs(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	importer := newTestProviderImport(t, store, repository, &fakeGoogle{profileEmail: "mallory@example.test"})
	token := []byte("1//synthetic-refresh-marker")
	request := GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: token}
	slog.Info("request", "value", request)
	_, err := importer.ImportGoogleToken(context.Background(), testAccount(t), request)
	imap := testIMAPImport(t)
	imap.Password = []byte("synthetic-password-marker")
	slog.Info("imap request", "value", imap)
	text := fmt.Sprintf("%v %+v %#v %s %v", request, imap, imap, err, err)
	for _, secret := range []string{"synthetic-refresh-marker", "synthetic-password-marker", "ada@example.test"} {
		if strings.Contains(text, secret) || strings.Contains(logs.String(), secret) {
			t.Fatalf("credential %q leaked: %s | %s", secret, text, logs.String())
		}
	}
	if !bytes.Equal(token, make([]byte, len(token))) {
		t.Fatal("importer did not wipe the refresh token")
	}
}

// --- fakes ---

var testDigestKey = []byte("0123456789abcdef0123456789abcdef")

func testDigest(_ context.Context, _ identity.AccountID, message []byte) ([32]byte, error) {
	mac := hmac.New(sha256.New, testDigestKey)
	mac.Write(message)
	var digest [32]byte
	copy(digest[:], mac.Sum(nil))
	return digest, nil
}

func newTestProviderImport(t *testing.T, store *importRecordingSecretStore, repository *recordingImportRepository, google *fakeGoogle) *ProviderImport {
	t.Helper()
	return newProviderImport(providerImportSeams{
		googleConfigured: true,
		google:           google,
		secrets:          store,
		repository:       repository,
		reconfigurer:     &recordingImportReconfigurer{},
		digest:           testDigest,
		discoverGoogle: func(context.Context, identity.AccountID, string, oauthCredential) (MailboxCatalog, error) {
			return testGmailCatalog(), nil
		},
		discoverGeneric: func(context.Context, SessionConfig, []byte) (MailboxCatalog, error) {
			return testIMAPCatalog(), nil
		},
	})
}

func testAccount(t *testing.T) identity.AccountID {
	t.Helper()
	return setupAccount(t, "12121212-1212-4212-8212-121212121212")
}

func testLogical(t *testing.T) identity.LogicalMailboxID { return testLogicalByte(t, 0x41) }

func testLogicalByte(t *testing.T, value byte) identity.LogicalMailboxID {
	t.Helper()
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{value}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return logical
}

func testGmailCatalog() MailboxCatalog {
	return MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{
		{ID: "INBOX", DisplayName: "INBOX", Selectable: true, SpecialUse: SpecialUseNone},
		{ID: "[Gmail]/Sent Mail", DisplayName: "Sent Mail", Selectable: true, SpecialUse: SpecialUseSent},
		{ID: "[Gmail]/Drafts", DisplayName: "Drafts", Selectable: true, SpecialUse: SpecialUseDrafts},
		{ID: "[Gmail]/Trash", DisplayName: "Trash", Selectable: true, SpecialUse: SpecialUseTrash},
		{ID: "[Gmail]", DisplayName: "[Gmail]", Selectable: false, SpecialUse: SpecialUseNone},
		{ID: "Receipts", DisplayName: "Receipts", Selectable: true, SpecialUse: SpecialUseNone},
	}}
}

func testIMAPCatalog() MailboxCatalog {
	return MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{
		{ID: "INBOX", DisplayName: "INBOX", Selectable: true, SpecialUse: SpecialUseInbox},
		{ID: "Sent Items", DisplayName: "Sent Items", Selectable: true, SpecialUse: SpecialUseNone},
		{ID: "Drafts", DisplayName: "Drafts", Selectable: true, SpecialUse: SpecialUseDrafts},
		{ID: "Deleted Items", DisplayName: "Deleted Items", Selectable: true, SpecialUse: SpecialUseNone},
		{ID: "Archive", DisplayName: "Archive", Selectable: true, SpecialUse: SpecialUseNone},
	}}
}

func testIMAPImport(t *testing.T) IMAPImport {
	t.Helper()
	return IMAPImport{
		Logical:          testLogical(t),
		ExpectedIdentity: "ada@example.test",
		Profile: GenericProfile{
			IMAP:             Endpoint{Host: "imap.example.test", Port: 993, Security: TransportImplicitTLS},
			SMTP:             Endpoint{Host: "smtp.example.test", Port: 587, Security: TransportSTARTTLS},
			Authentication:   AuthenticationPassword,
			SentPolicy:       SentAppendRequired,
			Overrides:        MailboxOverrides{SentID: "Sent Items", TrashID: "Deleted Items"},
			ProviderIdentity: "ada@example.test",
		},
		Username: "ada-login",
		Password: []byte("imap-password"),
		Roles:    map[SpecialUse]string{SpecialUseInbox: "INBOX", SpecialUseSent: "Sent Items", SpecialUseDrafts: "Drafts", SpecialUseTrash: "Deleted Items", SpecialUseArchive: "Archive"},
	}
}

func sameImportMailboxes(left, right []GoogleDiscoveredMailbox) bool {
	return fmt.Sprint(left) == fmt.Sprint(right)
}

type fakeGoogle struct {
	mu           sync.Mutex
	profileEmail string
	scope        string
	gate         chan struct{}
	identityFor  func(string) string
	refreshes    int
	active       int
	maxActive    int
	refreshErr   error
	profileErr   error
}

func (google *fakeGoogle) Refresh(ctx context.Context, refreshToken string) (googleToken, error) {
	google.mu.Lock()
	google.refreshes++
	google.active++
	if google.active > google.maxActive {
		google.maxActive = google.active
	}
	gate, scope, refreshErr := google.gate, google.scope, google.refreshErr
	google.mu.Unlock()
	defer func() {
		google.mu.Lock()
		google.active--
		google.mu.Unlock()
	}()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return googleToken{}, ctx.Err()
		}
	}
	if refreshErr != nil {
		return googleToken{}, refreshErr
	}
	if scope == "" {
		scope = gmailMailScope
	}
	return googleToken{accessToken: "access-for-" + refreshToken, tokenType: "Bearer", expiresAt: time.Now().UTC().Add(time.Hour).Truncate(time.Second), scope: scope}, nil
}

// ExchangeLoopback is unused by token import; authorization tests run the real
// adapter against fake Google endpoints.
func (*fakeGoogle) ExchangeLoopback(context.Context, string, string, string) (googleToken, error) {
	return googleToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
}

func (google *fakeGoogle) Profile(_ context.Context, accessToken string) (googleProfile, error) {
	google.mu.Lock()
	defer google.mu.Unlock()
	if google.profileErr != nil {
		return googleProfile{}, google.profileErr
	}
	if google.identityFor != nil {
		return googleProfile{emailAddress: google.identityFor(strings.TrimPrefix(accessToken, "access-for-"))}, nil
	}
	return googleProfile{emailAddress: google.profileEmail}, nil
}

func (google *fakeGoogle) refreshCalls() int {
	google.mu.Lock()
	defer google.mu.Unlock()
	return google.refreshes
}

func (google *fakeGoogle) maxConcurrent() int {
	google.mu.Lock()
	defer google.mu.Unlock()
	return google.maxActive
}

type importRecordingSecretStore struct {
	mu     sync.Mutex
	puts   int
	values map[host.SecretRef][]byte
}

func newRecordingSecretStore() *importRecordingSecretStore {
	return &importRecordingSecretStore{values: make(map[host.SecretRef][]byte)}
}

func (store *importRecordingSecretStore) Get(_ context.Context, ref host.SecretRef) ([]byte, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	value, ok := store.values[ref]
	if !ok {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), value...), nil
}

func (store *importRecordingSecretStore) Put(_ context.Context, ref host.SecretRef, value []byte) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.puts++
	store.values[ref] = append([]byte(nil), value...)
	return nil
}

func (store *importRecordingSecretStore) Delete(_ context.Context, ref host.SecretRef) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	delete(store.values, ref)
	return nil
}

func (store *importRecordingSecretStore) len() int {
	store.mu.Lock()
	defer store.mu.Unlock()
	return len(store.values)
}

func (store *importRecordingSecretStore) value(t *testing.T, account identity.AccountID, logical identity.LogicalMailboxID, kind host.SecretKind) []byte {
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

type recordingImportReconfigurer struct {
	mu    sync.Mutex
	calls int
}

func (reconfigurer *recordingImportReconfigurer) Reconfigure(context.Context, identity.AccountID) error {
	reconfigurer.mu.Lock()
	defer reconfigurer.mu.Unlock()
	reconfigurer.calls++
	return nil
}

// recordingImportRepository models the durable import contract: one import
// per logical mailbox and per identity, created/unchanged/replaced by digest.
type recordingImportRepository struct {
	mu                         sync.Mutex
	records                    map[identity.LogicalMailboxID]ProviderImportRecord
	disabled                   map[identity.LogicalMailboxID]bool
	commits, reservations      int
	reserveErr                 error
	beforeCommit               func()
	disabledBeforeSecretDelete bool
	store                      *importRecordingSecretStore
	// replayNow, when set, makes the repository keep authorization replays as the Node's does (NL-2).
	replayNow func() time.Time
	replays   map[[32]byte]recordedAuthorizationReplay
}

type recordedAuthorizationReplay struct {
	AuthorizationReplay
	at time.Time
}

func (repository *recordingImportRepository) LoadAuthorizationReplay(_ context.Context, _ identity.AccountID, replay [32]byte, since time.Time) (AuthorizationReplay, bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	stored, ok := repository.replays[replay]
	if !ok || stored.at.Before(since) {
		return AuthorizationReplay{}, false, nil
	}
	return stored.AuthorizationReplay, true, nil
}

func newRecordingImportRepository() *recordingImportRepository {
	return &recordingImportRepository{records: make(map[identity.LogicalMailboxID]ProviderImportRecord), disabled: make(map[identity.LogicalMailboxID]bool)}
}

func (repository *recordingImportRepository) ReserveProviderImport(context.Context, identity.AccountID, identity.LogicalMailboxID) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.reservations++
	return repository.reserveErr
}

func (repository *recordingImportRepository) LoadProviderImport(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID) (ProviderImportRecord, bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	record, ok := repository.records[logical]
	if ok && repository.disabled[logical] {
		return ProviderImportRecord{}, false, ErrConflict
	}
	return record, ok, nil
}

func (repository *recordingImportRepository) LookupProviderImportByIdentity(_ context.Context, _ identity.AccountID, providerIdentity string) (ProviderImportRecord, bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	for _, record := range repository.records {
		if record.ProviderIdentity == providerIdentity {
			return record, true, nil
		}
	}
	return ProviderImportRecord{}, false, nil
}

func (repository *recordingImportRepository) CommitProviderImport(ctx context.Context, record ProviderImportRecord) (string, []GoogleDiscoveredMailbox, error) {
	if repository.beforeCommit != nil {
		repository.beforeCommit()
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.commits++
	mailboxes := make([]GoogleDiscoveredMailbox, 0, len(record.Catalog.Mailboxes))
	for _, mailbox := range record.Catalog.Mailboxes {
		digest := sha256.Sum256(append(record.Logical.Bytes(), mailbox.ID...))
		mailboxes = append(mailboxes, GoogleDiscoveredMailbox{DisplayName: mailbox.DisplayName, Handle: base64.RawURLEncoding.EncodeToString(digest[:]), Role: string(mailbox.SpecialUse)})
	}
	sort.Slice(mailboxes, func(left, right int) bool { return mailboxes[left].Handle < mailboxes[right].Handle })
	record.Mailboxes = mailboxes
	state := "created"
	if previous, ok := repository.records[record.Logical]; ok {
		state = "replaced"
		if previous.Digest == record.Digest {
			state = "unchanged"
		}
	}
	repository.records[record.Logical] = record
	if repository.replayNow != nil && record.AuthorizationReplay != ([32]byte{}) {
		if repository.replays == nil {
			repository.replays = map[[32]byte]recordedAuthorizationReplay{}
		}
		repository.replays[record.AuthorizationReplay] = recordedAuthorizationReplay{
			AuthorizationReplay: AuthorizationReplay{Logical: record.Logical, State: state, CredentialDigest: record.Digest}, at: repository.replayNow()}
	}
	return state, append([]GoogleDiscoveredMailbox(nil), mailboxes...), nil
}

func (repository *recordingImportRepository) DisableProviderImport(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string) (bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	record, ok := repository.records[logical]
	if !ok {
		return false, nil
	}
	if record.ProviderIdentity != providerIdentity {
		return false, ErrAuthentication
	}
	repository.disabled[logical] = true
	return true, nil
}

func (repository *recordingImportRepository) RemoveProviderImport(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string) (bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	record, ok := repository.records[logical]
	if !ok {
		return false, nil
	}
	if record.ProviderIdentity != providerIdentity {
		return false, ErrAuthentication
	}
	// Remove disables the configuration, stops workers and deletes the
	// mailbox-scoped secrets before this transaction runs.
	repository.disabledBeforeSecretDelete = repository.disabled[logical] && (repository.store == nil || repository.store.len() == 0)
	delete(repository.records, logical)
	delete(repository.disabled, logical)
	return true, nil
}

// A generic import takes the account's Junk mailbox from the catalog (the request
// names none), so Node-run rules can move mail to Junk: the \Junk flag first, then a
// mailbox named exactly Junk, then exactly Spam, then one whose last path component
// is either. Two candidates in the deciding tier are ambiguous.
func TestImportIMAPTakesTheJunkMailboxFromTheCatalog(t *testing.T) {
	for _, test := range []struct {
		name  string
		extra []ProviderMailboxDescriptor
		want  string
	}{
		{"flagged", []ProviderMailboxDescriptor{{ID: "Bulk", DisplayName: "Bulk", Selectable: true, SpecialUse: SpecialUseJunk}, {ID: "Spam", DisplayName: "Spam", Selectable: true, SpecialUse: SpecialUseNone}}, "Bulk"},
		{"named", []ProviderMailboxDescriptor{{ID: "SPAM", DisplayName: "SPAM", Selectable: true, SpecialUse: SpecialUseNone}}, "SPAM"},
		{"nested", []ProviderMailboxDescriptor{{ID: "INBOX.Junk", DisplayName: "Junk", Selectable: true, SpecialUse: SpecialUseNone}}, "INBOX.Junk"},
		{"Junk before Spam", []ProviderMailboxDescriptor{{ID: "spam", DisplayName: "spam", Selectable: true, SpecialUse: SpecialUseNone}, {ID: "Junk", DisplayName: "Junk", Selectable: true, SpecialUse: SpecialUseNone}}, "Junk"},
		{"a name before a nested folder", []ProviderMailboxDescriptor{{ID: "INBOX.Junk", DisplayName: "Junk", Selectable: true, SpecialUse: SpecialUseNone}, {ID: "Spam", DisplayName: "Spam", Selectable: true, SpecialUse: SpecialUseNone}}, "Spam"},
		{"two nested is ambiguous", []ProviderMailboxDescriptor{{ID: "INBOX.Junk", DisplayName: "Junk", Selectable: true, SpecialUse: SpecialUseNone}, {ID: "Lists/Spam", DisplayName: "Spam", Selectable: true, SpecialUse: SpecialUseNone}}, ""},
		{"not selectable", []ProviderMailboxDescriptor{{ID: "Junk", DisplayName: "Junk", Selectable: false, SpecialUse: SpecialUseNone}}, ""},
		{"none", nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := newRecordingImportRepository()
			importer := newTestProviderImport(t, newRecordingSecretStore(), repository, &fakeGoogle{profileEmail: "ada@example.test"})
			importer.discoverGeneric = func(context.Context, SessionConfig, []byte) (MailboxCatalog, error) {
				catalog := testIMAPCatalog()
				catalog.Mailboxes = append(catalog.Mailboxes, test.extra...)
				return catalog, nil
			}
			if outcome, err := importer.ImportIMAP(context.Background(), testAccount(t), testIMAPImport(t)); err != nil || outcome.State != "created" {
				t.Fatalf("outcome=%+v err=%v", outcome, err)
			}
			junk := ""
			for _, mailbox := range repository.records[testLogical(t)].Catalog.Mailboxes {
				if mailbox.SpecialUse == SpecialUseJunk {
					junk = mailbox.ID
				}
			}
			if junk != test.want {
				t.Fatalf("Junk mailbox = %q, want %q", junk, test.want)
			}
		})
	}
}

// An account imported without a Junk mailbox gains it on its next identical import,
// once the provider has one; a failed rediscovery keeps the unchanged answer.
func TestImportIMAPRepeatAddsAJunkMailboxTheAccountLacked(t *testing.T) {
	repository := newRecordingImportRepository()
	importer := newTestProviderImport(t, newRecordingSecretStore(), repository, &fakeGoogle{profileEmail: "ada@example.test"})
	withJunk := false
	discoveries := 0
	var discoverErr error
	importer.discoverGeneric = func(context.Context, SessionConfig, []byte) (MailboxCatalog, error) {
		discoveries++
		catalog := testIMAPCatalog()
		if withJunk {
			catalog.Mailboxes = append(catalog.Mailboxes, ProviderMailboxDescriptor{ID: "Junk", DisplayName: "Junk", Selectable: true, SpecialUse: SpecialUseJunk})
		}
		return catalog, discoverErr
	}
	if _, err := importer.ImportIMAP(context.Background(), testAccount(t), testIMAPImport(t)); err != nil {
		t.Fatal(err)
	}
	commits := repository.commits
	if outcome, err := importer.ImportIMAP(context.Background(), testAccount(t), testIMAPImport(t)); err != nil || outcome.State != "unchanged" || repository.commits != commits {
		t.Fatalf("repeat without a Junk mailbox: %+v %v commits=%d", outcome, err, repository.commits)
	}
	discoverErr = NewError(TagUnavailable, RetryNever, 0, nil)
	if outcome, err := importer.ImportIMAP(context.Background(), testAccount(t), testIMAPImport(t)); err != nil || outcome.State != "unchanged" {
		t.Fatalf("repeat with discovery down: %+v %v", outcome, err)
	}
	discoverErr, withJunk = nil, true
	outcome, err := importer.ImportIMAP(context.Background(), testAccount(t), testIMAPImport(t))
	if err != nil || outcome.State != "unchanged" || !importOutcomeHasRole(outcome, SpecialUseJunk) || repository.commits != commits+1 {
		t.Fatalf("repeat once Junk exists: %+v %v commits=%d", outcome, err, repository.commits)
	}
	before := discoveries
	if _, err := importer.ImportIMAP(context.Background(), testAccount(t), testIMAPImport(t)); err != nil || discoveries != before {
		t.Fatalf("a repeat with a Junk role rediscovered: %v (%d discoveries)", err, discoveries-before)
	}
}

// At Node start, a generic account imported without a Junk role gains one from its
// stored credential; Gmail and accounts that already have one are left alone.
func TestEnsureIMAPJunkRoleAddsTheProvidersJunkMailboxOnce(t *testing.T) {
	repository := newRecordingImportRepository()
	store := newRecordingSecretStore()
	importer := newTestProviderImport(t, store, repository, &fakeGoogle{profileEmail: "ada@example.test"})
	withJunk, discoveries := false, 0
	var discoverErr error
	var usedPassword string
	importer.discoverGeneric = func(_ context.Context, _ SessionConfig, password []byte) (MailboxCatalog, error) {
		discoveries++
		usedPassword = string(password)
		catalog := testIMAPCatalog()
		if withJunk {
			catalog.Mailboxes = append(catalog.Mailboxes, ProviderMailboxDescriptor{ID: "Junk", DisplayName: "Junk", Selectable: true, SpecialUse: SpecialUseNone})
		}
		return catalog, discoverErr
	}
	ctx, account, logical := context.Background(), testAccount(t), testLogical(t)
	if _, err := importer.ImportIMAP(ctx, account, testIMAPImport(t)); err != nil {
		t.Fatal(err)
	}
	commits := repository.commits
	if added, err := importer.EnsureIMAPJunkRole(ctx, account, logical); added || err != nil || repository.commits != commits {
		t.Fatalf("provider without Junk: added=%v err=%v commits=%d", added, err, repository.commits)
	}
	discoverErr = NewError(TagUnavailable, RetryNever, 0, nil)
	if added, err := importer.EnsureIMAPJunkRole(ctx, account, logical); added || err == nil {
		t.Fatalf("discovery down: added=%v err=%v, want an error to log", added, err)
	}
	discoverErr, withJunk = nil, true
	added, err := importer.EnsureIMAPJunkRole(ctx, account, logical)
	if !added || err != nil || repository.commits != commits+1 || usedPassword != "imap-password" || !recordHasRole(repository.records[logical], SpecialUseJunk) {
		t.Fatalf("added=%v err=%v commits=%d password=%q record=%+v", added, err, repository.commits, usedPassword, repository.records[logical].Catalog)
	}
	if record := repository.records[logical]; !recordHasRole(record, SpecialUseArchive) || !recordHasRole(record, SpecialUseInbox) {
		t.Fatalf("the upgrade lost a role: %+v", record.Catalog)
	}
	before := discoveries
	if added, err := importer.EnsureIMAPJunkRole(ctx, account, logical); added || err != nil || discoveries != before {
		t.Fatalf("an account with a Junk role: added=%v err=%v discoveries=%d", added, err, discoveries-before)
	}
	if added, err := importer.EnsureIMAPJunkRole(ctx, account, identity.LogicalMailboxID{9}); added || err != nil {
		t.Fatalf("no import: added=%v err=%v", added, err)
	}
}

func TestEnsureIMAPJunkRoleLeavesGmailAlone(t *testing.T) {
	repository := newRecordingImportRepository()
	importer := newTestProviderImport(t, newRecordingSecretStore(), repository, &fakeGoogle{profileEmail: "ada@example.test"})
	importer.discoverGeneric = func(context.Context, SessionConfig, []byte) (MailboxCatalog, error) {
		t.Fatal("Gmail was rediscovered as generic IMAP")
		return MailboxCatalog{}, nil
	}
	request := GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//x")}
	if _, err := importer.ImportGoogleToken(context.Background(), testAccount(t), request); err != nil {
		t.Fatal(err)
	}
	commits := repository.commits
	if added, err := importer.EnsureIMAPJunkRole(context.Background(), testAccount(t), request.Logical); added || err != nil || repository.commits != commits {
		t.Fatalf("Gmail: added=%v err=%v", added, err)
	}
}

// A discovery failure the import reports as "unavailable" leaves the provider's closed
// failure tag in the log (tls, protocol, …), never the host, identity or password.
func TestImportIMAPLogsTheDiscoveryFailureTag(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	importer := newTestProviderImport(t, newRecordingSecretStore(), newRecordingImportRepository(), &fakeGoogle{profileEmail: "ada@example.test"})
	importer.discoverGeneric = func(context.Context, SessionConfig, []byte) (MailboxCatalog, error) {
		return MailboxCatalog{}, NewError(TagTLS, RetryNever, 0, nil)
	}
	request := testIMAPImport(t)
	if _, err := importer.ImportIMAP(context.Background(), testAccount(t), request); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want unavailable", err)
	}
	got := logs.String()
	if !strings.Contains(got, "provider import discovery failed") || !strings.Contains(got, "tag=tls") {
		t.Fatalf("log = %q, want the discovery failure with tag=tls", got)
	}
	for _, secret := range []string{request.ExpectedIdentity, request.Profile.IMAP.Host, string(request.Password)} {
		if secret != "" && strings.Contains(got, secret) {
			t.Fatalf("log reveals %q: %q", secret, got)
		}
	}
}

// The repository's mailbox cap reaches the caller as itself, not as a conflict
// the app would read as another import of the same account.
func TestMailboxLimitPassesThroughTheImport(t *testing.T) {
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	repository.reserveErr = ErrMailboxLimit
	importer := newTestProviderImport(t, store, repository, &fakeGoogle{profileEmail: "ada@example.test"})
	importer.discoverGeneric = func(context.Context, SessionConfig, []byte) (MailboxCatalog, error) { return testIMAPCatalog(), nil }
	if _, err := importer.ImportIMAP(context.Background(), testAccount(t), testIMAPImport(t)); !errors.Is(err, ErrMailboxLimit) {
		t.Fatalf("err=%v, want the mailbox limit", err)
	}
	if repository.commits != 0 {
		t.Fatalf("commits=%d after a refused reservation", repository.commits)
	}
}
