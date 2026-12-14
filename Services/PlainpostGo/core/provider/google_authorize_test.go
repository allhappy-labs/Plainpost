package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	authorizeTestClientID = "desktop.apps.googleusercontent.com"
	authorizeTestSecret   = "desktop-secret"
	authorizeTestRedirect = "http://127.0.0.1:49152/oauth/mail/google"
	authorizeTestVerifier = "verifier-marker-abcdefghijklmnopqrstuvwxyz0123"
)

// fakeGoogleEndpoints is the Google token endpoint and Gmail profile behind
// the real HTTP adapter. Each authorization code is redeemable once, as at
// Google; a second redemption is invalid_grant.
type fakeGoogleEndpoints struct {
	mu        sync.Mutex
	scope     string
	email     string
	noRefresh bool
	redeemed  map[string]bool
	exchanges int
	forms     []map[string]string
}

func (google *fakeGoogleEndpoints) client() *http.Client {
	return &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		google.mu.Lock()
		defer google.mu.Unlock()
		switch request.URL.String() {
		case googleTokenEndpoint:
			if err := request.ParseForm(); err != nil {
				return nil, err
			}
			form := map[string]string{}
			for key := range request.PostForm {
				form[key] = request.PostForm.Get(key)
			}
			google.forms = append(google.forms, form)
			google.exchanges++
			code := form["code"]
			if form["grant_type"] != "authorization_code" || form["client_id"] != authorizeTestClientID || form["client_secret"] != authorizeTestSecret ||
				form["redirect_uri"] != authorizeTestRedirect || form["code_verifier"] != authorizeTestVerifier || google.redeemed[code] {
				return googleJSONResponse(http.StatusBadRequest, `{"error":"invalid_grant"}`), nil
			}
			if google.redeemed == nil {
				google.redeemed = map[string]bool{}
			}
			google.redeemed[code] = true
			scope := google.scope
			if scope == "" {
				scope = gmailMailScope
			}
			refresh := `,"refresh_token":"1//node-refresh-for-` + code + `"`
			if google.noRefresh {
				refresh = ""
			}
			return googleJSONResponse(http.StatusOK, `{"access_token":"ya29.access-for-`+code+`","expires_in":3599,"scope":"`+scope+`","token_type":"Bearer"`+refresh+`}`), nil
		case googleProfileEndpoint:
			email := google.email
			if email == "" {
				email = "Ada@example.test"
			}
			return googleJSONResponse(http.StatusOK, `{"emailAddress":"`+email+`","messagesTotal":1}`), nil
		}
		return nil, errors.New("unexpected endpoint")
	})}
}

func (google *fakeGoogleEndpoints) exchangeCount() int {
	google.mu.Lock()
	defer google.mu.Unlock()
	return google.exchanges
}

func googleJSONResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(body)}}
}

func newAuthorizeTestImporter(t *testing.T, google *fakeGoogleEndpoints, store *importRecordingSecretStore, repository *recordingImportRepository, desktop GoogleOAuthRuntimeConfig) *ProviderImport {
	t.Helper()
	opener, err := NewOpenerWithClients(GoogleOAuthRuntimeConfig{ClientID: "web.apps.googleusercontent.com"}, desktop)
	if err != nil {
		t.Fatal(err)
	}
	importer, err := NewProviderImport(ProviderImportDependencies{
		Desktop: desktop, HTTP: google.client(), Opener: opener, Secrets: store, Repository: repository, Reconfigurer: &recordingImportReconfigurer{}, Digest: testDigest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if importer.discoverGoogle != nil {
		importer.discoverGoogle = func(_ context.Context, _ identity.AccountID, providerIdentity string, credential oauthCredential) (MailboxCatalog, error) {
			if providerIdentity != "ada@example.test" || !strings.HasPrefix(credential.AccessToken, "ya29.access-for-") || !strings.HasPrefix(credential.RefreshToken, "1//node-refresh-for-") {
				return MailboxCatalog{}, NewError(TagAuthentication, RetryNever, 0, nil)
			}
			return testGmailCatalog(), nil
		}
	}
	return importer
}

func authorizeTestDesktop() GoogleOAuthRuntimeConfig {
	return GoogleOAuthRuntimeConfig{ClientID: authorizeTestClientID, ClientSecretLoader: func() ([]byte, error) { return []byte(authorizeTestSecret), nil }}
}

func authorizeTestRequest(t *testing.T, code string) GoogleAuthorizationImport {
	t.Helper()
	return GoogleAuthorizationImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", Code: []byte(code), Verifier: []byte(authorizeTestVerifier), RedirectURI: authorizeTestRedirect}
}

func TestImportGoogleAuthorizationRedeemsTheCodeWithTheNodesDesktopClient(t *testing.T) {
	google := &fakeGoogleEndpoints{}
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	importer := newAuthorizeTestImporter(t, google, store, repository, authorizeTestDesktop())
	if !importer.GoogleAuthorizeConfigured() {
		t.Fatal("Desktop client and secret configured but authorize unavailable")
	}

	outcome, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-one"))
	if err != nil || outcome.State != ImportStateCreated || outcome.ProviderIdentity != "ada@example.test" || len(outcome.Mailboxes) != 4 {
		t.Fatalf("outcome=%+v err=%v", outcome, err)
	}
	form := google.forms[0]
	if form["grant_type"] != "authorization_code" || form["code"] != "4/code-one" || form["code_verifier"] != authorizeTestVerifier || form["redirect_uri"] != authorizeTestRedirect ||
		form["client_id"] != authorizeTestClientID || form["client_secret"] != authorizeTestSecret {
		t.Fatalf("token exchange form = %v", form)
	}
	record := repository.records[testLogical(t)]
	if record.ProviderKind != ProviderGmail || record.Session.Provider != ProviderGmail || record.Session.GoogleOAuthClient != GoogleOAuthClientDesktop ||
		record.Session.IMAPUsername != "ada@example.test" || record.Session.SMTPUsername != "ada@example.test" {
		t.Fatalf("committed record = %+v", record)
	}
	credential, err := parseGmailCredential(store.value(t, testAccount(t), testLogical(t), host.SecretKindProviderOAuthCredential), time.Now())
	if err != nil || credential.RefreshToken != "1//node-refresh-for-4/code-one" || credential.AccessToken != "ya29.access-for-4/code-one" {
		t.Fatalf("sealed credential refresh=%q err=%v", credential.RefreshToken, err)
	}
	// The digest is the token-import digest, so importing the same refresh
	// token later is recognized as unchanged.
	mac := hmac.New(sha256.New, testDigestKey)
	mac.Write([]byte("google\x00ada@example.test\x001//node-refresh-for-4/code-one"))
	if !bytes.Equal(record.Digest[:], mac.Sum(nil)) {
		t.Fatalf("digest = %x", record.Digest)
	}
	if fmt.Sprint(outcome) != fmt.Sprint(ImportOutcome{State: outcome.State, ProviderIdentity: outcome.ProviderIdentity, Mailboxes: outcome.Mailboxes}) || strings.Contains(fmt.Sprintf("%+v", outcome), "node-refresh") {
		t.Fatalf("outcome carries the refresh token: %+v", outcome)
	}

	// A fresh authorization of the same account replaces the credential.
	replaced, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-two"))
	if err != nil || replaced.State != ImportStateReplaced {
		t.Fatalf("replaced=%+v err=%v", replaced, err)
	}
}

func TestImportGoogleAuthorizationRefusesGrantsWithoutMailScopeOrRefreshToken(t *testing.T) {
	for _, test := range []struct {
		name   string
		google *fakeGoogleEndpoints
	}{
		{name: "gmail readonly scope", google: &fakeGoogleEndpoints{scope: "https://www.googleapis.com/auth/gmail.readonly"}},
		{name: "calendar only", google: &fakeGoogleEndpoints{scope: "https://www.googleapis.com/auth/calendar"}},
		{name: "no offline grant", google: &fakeGoogleEndpoints{noRefresh: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newRecordingSecretStore()
			repository := newRecordingImportRepository()
			importer := newAuthorizeTestImporter(t, test.google, store, repository, authorizeTestDesktop())
			_, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code"))
			if !errors.Is(err, ErrAuthentication) || store.puts != 0 || repository.commits != 0 {
				t.Fatalf("err=%v puts=%d commits=%d", err, store.puts, repository.commits)
			}
		})
	}
}

func TestImportGoogleAuthorizationRefusesAnotherGoogleIdentity(t *testing.T) {
	google := &fakeGoogleEndpoints{email: "mallory@example.test"}
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	importer := newAuthorizeTestImporter(t, google, store, repository, authorizeTestDesktop())
	_, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code"))
	if !errors.Is(err, ErrAuthentication) || store.puts != 0 || repository.commits != 0 {
		t.Fatalf("err=%v puts=%d commits=%d", err, store.puts, repository.commits)
	}
}

func TestImportGoogleAuthorizationAcceptsOnlyLoopbackRedirects(t *testing.T) {
	google := &fakeGoogleEndpoints{}
	importer := newAuthorizeTestImporter(t, google, newRecordingSecretStore(), newRecordingImportRepository(), authorizeTestDesktop())
	for _, redirect := range []string{
		"https://127.0.0.1:49152/oauth/google", "http://localhost:49152/oauth/google", "http://example.test:49152/oauth/google",
		"http://127.0.0.1:443/oauth/google", "http://127.0.0.1:49152", "http://127.0.0.1:49152/oauth?x=1", "http://127.0.0.1:49152/#x",
		"http://user@127.0.0.1:49152/", "http://127.0.0.1:049152/", "http://[::2]:49152/", "com.plainpost.app:/oauth",
	} {
		request := authorizeTestRequest(t, "4/code")
		request.RedirectURI = redirect
		if ValidGoogleLoopbackRedirectURI(redirect) {
			t.Fatalf("%q validated", redirect)
		}
		if _, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), request); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%q err=%v, want invalid", redirect, err)
		}
	}
	for _, redirect := range []string{"http://127.0.0.1:1024/", "http://[::1]:65535/oauth/mail/google", authorizeTestRedirect} {
		if !ValidGoogleLoopbackRedirectURI(redirect) {
			t.Fatalf("%q refused", redirect)
		}
	}
	request := authorizeTestRequest(t, "4/code")
	request.Verifier = []byte("too-short")
	if _, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), request); !errors.Is(err, ErrInvalid) {
		t.Fatalf("short verifier err=%v", err)
	}
	if google.exchangeCount() != 0 {
		t.Fatalf("invalid requests reached Google %d times", google.exchangeCount())
	}
}

func TestImportGoogleAuthorizationIsUnavailableWithoutTheDesktopClientAndSecret(t *testing.T) {
	for name, desktop := range map[string]GoogleOAuthRuntimeConfig{
		"no desktop client": {},
		"public client":     {ClientID: authorizeTestClientID},
		"unreadable secret": {ClientID: authorizeTestClientID, ClientSecretLoader: func() ([]byte, error) { return nil, errors.New("missing") }},
	} {
		t.Run(name, func(t *testing.T) {
			google := &fakeGoogleEndpoints{}
			importer := newAuthorizeTestImporter(t, google, newRecordingSecretStore(), newRecordingImportRepository(), desktop)
			if importer.GoogleAuthorizeConfigured() {
				t.Fatal("authorize reported available")
			}
			if _, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code")); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("err=%v, want unavailable", err)
			}
			if google.exchangeCount() != 0 {
				t.Fatal("an unconfigured Node redeemed a code")
			}
		})
	}
}

// NL-2: the answer to a redeemed request is lost and the Node restarts before the app retries. The new process has
// no memory of the redemption; the one stored with the import's commit answers, and the spent code is not redeemed
// again (which told the user to sign in again though the Node held the account).
func TestImportGoogleAuthorizationAnswersAReplayedRequestAfterARestart(t *testing.T) {
	google := &fakeGoogleEndpoints{}
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	repository.replayNow = func() time.Time { return now }
	importer := newAuthorizeTestImporter(t, google, store, repository, authorizeTestDesktop())
	importer.clock = func() time.Time { return now }
	first, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-one"))
	if err != nil || first.State != ImportStateCreated {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	commits := repository.commits

	restarted := newAuthorizeTestImporter(t, google, store, repository, authorizeTestDesktop())
	restarted.clock = func() time.Time { return now }
	now = now.Add(time.Minute)
	again, err := restarted.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-one"))
	if err != nil || again.State != ImportStateCreated || !sameImportMailboxes(first.Mailboxes, again.Mailboxes) || google.exchangeCount() != 1 || repository.commits != commits {
		t.Fatalf("replay after the restart=%+v err=%v exchanges=%d commits=%d", again, err, google.exchangeCount(), repository.commits)
	}
	// Another request (another code) is no replay: it goes to Google.
	if _, err := restarted.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-two")); err != nil || google.exchangeCount() != 2 {
		t.Fatalf("another code: err=%v exchanges=%d", err, google.exchangeCount())
	}
	// Past the window the stored redemption no longer answers either: Google decides.
	now = now.Add(googleAuthorizationReplayWindow)
	afterWindow := newAuthorizeTestImporter(t, google, store, repository, authorizeTestDesktop())
	afterWindow.clock = func() time.Time { return now }
	if _, err := afterWindow.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-one")); !errors.Is(err, ErrAuthentication) || google.exchangeCount() != 3 {
		t.Fatalf("expired replay err=%v exchanges=%d", err, google.exchangeCount())
	}
}

func TestImportGoogleAuthorizationAnswersAReplayedRequestWithoutRedeemingAgain(t *testing.T) {
	google := &fakeGoogleEndpoints{}
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	importer := newAuthorizeTestImporter(t, google, store, repository, authorizeTestDesktop())
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	importer.clock = func() time.Time { return now }

	first, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-one"))
	if err != nil || first.State != ImportStateCreated {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	commits := repository.commits
	// The app retries after losing the response: same code, same verifier.
	again, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-one"))
	if err != nil || again.State != ImportStateCreated || !sameImportMailboxes(first.Mailboxes, again.Mailboxes) || google.exchangeCount() != 1 || repository.commits != commits {
		t.Fatalf("replay=%+v err=%v exchanges=%d commits=%d", again, err, google.exchangeCount(), repository.commits)
	}

	// The same code under another logical mailbox is not a replay: it is
	// refused before Google is asked again.
	other := authorizeTestRequest(t, "4/code-one")
	other.Logical = testLogicalByte(t, 9)
	if _, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), other); !errors.Is(err, ErrConflict) || google.exchangeCount() != 1 {
		t.Fatalf("other logical err=%v exchanges=%d", err, google.exchangeCount())
	}

	// Once the replay window passes, Google decides: a spent code is "sign in again".
	now = now.Add(googleAuthorizationReplayWindow)
	if _, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-one")); !errors.Is(err, ErrAuthentication) || google.exchangeCount() != 2 {
		t.Fatalf("expired replay err=%v exchanges=%d", err, google.exchangeCount())
	}

	// A replay after the credential it sealed was replaced is "sign in again" too.
	now = now.Add(time.Minute)
	if _, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-two")); err != nil {
		t.Fatal(err)
	}
	// Another device imports a different credential for the account.
	repository.mu.Lock()
	record := repository.records[testLogical(t)]
	record.Digest = [32]byte{1}
	repository.records[testLogical(t)] = record
	repository.mu.Unlock()
	exchanges := google.exchangeCount()
	if _, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-two")); !errors.Is(err, ErrAuthentication) || google.exchangeCount() != exchanges {
		t.Fatalf("replay over replaced credential err=%v exchanges=%d", err, google.exchangeCount())
	}
}

func TestImportGoogleAuthorizationConflictsBeforeSpendingTheCode(t *testing.T) {
	google := &fakeGoogleEndpoints{}
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	importer := newAuthorizeTestImporter(t, google, store, repository, authorizeTestDesktop())
	if _, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), authorizeTestRequest(t, "4/code-one")); err != nil {
		t.Fatal(err)
	}
	other := authorizeTestRequest(t, "4/code-two")
	other.Logical = testLogicalByte(t, 9)
	if _, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), other); !errors.Is(err, ErrConflict) {
		t.Fatalf("identity under another logical mailbox err=%v", err)
	}
	grace := authorizeTestRequest(t, "4/code-three")
	grace.ExpectedIdentity = "grace@example.test"
	if _, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), grace); !errors.Is(err, ErrConflict) {
		t.Fatalf("another identity for the logical mailbox err=%v", err)
	}
	if google.exchangeCount() != 1 {
		t.Fatalf("conflicting requests spent their codes: exchanges=%d", google.exchangeCount())
	}
}

func TestImportGoogleAuthorizationRedactsAndWipesTheCodeAndVerifier(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	google := &fakeGoogleEndpoints{email: "mallory@example.test"}
	importer := newAuthorizeTestImporter(t, google, newRecordingSecretStore(), newRecordingImportRepository(), authorizeTestDesktop())
	request := authorizeTestRequest(t, "4/synthetic-code-marker")
	code, verifier := request.Code, request.Verifier
	slog.Info("request", "value", request)
	_, err := importer.ImportGoogleAuthorization(context.Background(), testAccount(t), request)
	if !errors.Is(err, ErrAuthentication) {
		t.Fatalf("err=%v", err)
	}
	text := fmt.Sprintf("%v %+v %#v %s %v", request, request, request, err, err)
	for _, secret := range []string{"synthetic-code-marker", "verifier-marker", "ada@example.test", "49152", "node-refresh"} {
		if strings.Contains(text, secret) || strings.Contains(logs.String(), secret) {
			t.Fatalf("%q leaked: %s | %s", secret, text, logs.String())
		}
	}
	if !bytes.Equal(code, make([]byte, len(code))) || !bytes.Equal(verifier, make([]byte, len(verifier))) {
		t.Fatal("importer did not wipe the code and verifier")
	}
}
