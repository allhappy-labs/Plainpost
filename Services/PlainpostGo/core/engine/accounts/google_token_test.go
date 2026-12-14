package accounts

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
)

// The Google Calendar grant (calendar_grant.go, SPEC-H 8.1): the calendar's own refresh token and refresher, apart
// from the mail's, the one-time migration from the mail grant, and the code exchange that installs a new grant.

type googleTokenVault struct {
	mu      sync.Mutex
	value   map[host.SecretRef][]byte
	deleted []host.SecretKind
}

func (v *googleTokenVault) Get(_ context.Context, ref host.SecretRef) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	got, ok := v.value[ref]
	if !ok {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), got...), nil
}
func (v *googleTokenVault) Put(_ context.Context, ref host.SecretRef, value []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.value[ref] = append([]byte(nil), value...)
	return nil
}
func (v *googleTokenVault) Delete(_ context.Context, ref host.SecretRef) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.value[ref]; !ok {
		return host.ErrSecretNotFound
	}
	delete(v.value, ref)
	v.deleted = append(v.deleted, ref.Kind())
	return nil
}
func (v *googleTokenVault) get(ref host.SecretRef) (string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	got, ok := v.value[ref]
	return string(got), ok
}

const gtAccount = "acc_me_example_com"

// googleWorld is one Gmail account and a token endpoint that answers each grant by its refresh token (or code):
// answers[key] in order, the last repeating. A body starting with "!" is a 400.
type googleWorld struct {
	engine  *Engine
	vault   *googleTokenVault
	mu      sync.Mutex
	answers map[string][]string
	calls   []string
	// hold, when set, runs inside each token request before it answers.
	hold func()
}

func gtRef(t *testing.T, kind host.SecretKind) host.SecretRef {
	t.Helper()
	ref, err := host.NewDeviceSecretRef(gtAccount, kind)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func newGoogleWorld(t *testing.T, auth AuthKind, secrets map[host.SecretKind]string, answers map[string][]string) *googleWorld {
	t.Helper()
	w := &googleWorld{vault: &googleTokenVault{value: map[host.SecretRef][]byte{}}, answers: answers}
	for kind, value := range secrets {
		w.vault.value[gtRef(t, kind)] = []byte(value)
	}
	transport := roundTripper(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		key := form.Get("refresh_token")
		if form.Get("grant_type") == "authorization_code" {
			key = "code:" + form.Get("code")
		}
		w.mu.Lock()
		w.calls = append(w.calls, key)
		list := w.answers[key]
		n := 0
		for _, c := range w.calls[:len(w.calls)-1] {
			if c == key {
				n++
			}
		}
		w.mu.Unlock()
		if hold := w.hold; hold != nil {
			hold()
		}
		status, text := 400, `{"error":"invalid_grant"}`
		if len(list) > 0 {
			if n >= len(list) {
				n = len(list) - 1
			}
			status, text = 200, list[n]
			if strings.HasPrefix(text, "!") {
				status, text = 400, text[1:]
			}
			if text == "503" {
				status, text = 503, `{"error":"temporarily_unavailable"}`
			}
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(text)), Request: r}, nil
	})
	w.engine = New(Deps{Secrets: w.vault, HTTP: &http.Client{Transport: transport}, Now: time.Now})
	account := Account{ID: gtAccount, Email: "me@example.com", Username: "me@example.com",
		IMAP: Endpoint{Host: "imap.gmail.com", Port: 993, Security: IMAPSecuritySSL}, SMTP: Endpoint{Host: "smtp.gmail.com", Port: 465, Security: "implicitTLS"},
		Auth: auth, ClientID: "client.apps.googleusercontent.com"}
	if auth == AuthOAuthGoogle {
		account.RefreshToken = gtRef(t, host.SecretKindGoogleRefreshToken)
	} else {
		account.IMAPPassword, account.SMTPPassword = gtRef(t, host.SecretKindIMAPPassword), gtRef(t, host.SecretKindSMTPPassword)
	}
	if err := w.engine.Register(account); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *googleWorld) tokenCalls() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.calls...)
}

func googleAnswer(access, scope string) string {
	return `{"access_token":"` + access + `","expires_in":3599,"token_type":"Bearer","scope":"` + scope + `"}`
}

func googleCodeAnswer(access, refresh, scope string) string {
	return `{"access_token":"` + access + `","refresh_token":"` + refresh + `","expires_in":3599,"token_type":"Bearer","scope":"` + scope + `"}`
}

const (
	googleCalendarScopes = googleCalendarList + " " + googleCalendarEvents
	googleFullGrant      = googleMailScope + " " + googleCalendarScopes
)

var gtCode = GoogleAuthorizationCode{Code: "4/calendar-code", Verifier: strings.Repeat("v", 43), RedirectURI: "com.googleusercontent.apps.client:/oauth2redirect"}

// The calendar refreshes its own grant: the mail signs in with its own token, and neither refresh serves the other.
func TestGoogleCalendarGrantIsApartFromTheMailGrant(t *testing.T) {
	w := newGoogleWorld(t, AuthOAuthGoogle,
		map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "MAIL", host.SecretKindGoogleCalendarRefreshToken: "CAL"},
		map[string][]string{"MAIL": {googleAnswer("M1", googleMailScope)}, "CAL": {googleAnswer("C1", googleCalendarScopes)}})
	var mailToken string
	if err := w.engine.WithIMAPCredential(context.Background(), gtAccount, func(secret string, _ bool) *failure.ProviderFailure {
		mailToken = secret
		return nil
	}); err != nil || mailToken != "M1" {
		t.Fatalf("mail %q %v", mailToken, err)
	}
	got, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true)
	if err != nil || got.AccessToken != "C1" || !got.Calendar {
		t.Fatalf("calendar %+v %v", got, err)
	}
	if again, _ := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true); again.AccessToken != "C1" {
		t.Fatal("the cached calendar token wasn't used")
	}
	if calls := w.tokenCalls(); strings.Join(calls, ",") != "MAIL,CAL" {
		t.Fatalf("token calls = %v", calls)
	}
}

// A calendar-only answer is the calendar's (no mail scope needed); one without both calendar scopes is no calendar;
// a token the Calendar API refused is replaced once, unless a newer one already replaced it.
func TestGoogleCalendarGrantScopesAndRejectedTokens(t *testing.T) {
	w := newGoogleWorld(t, AuthPassword,
		map[host.SecretKind]string{host.SecretKindIMAPPassword: "pw", host.SecretKindSMTPPassword: "pw", host.SecretKindGoogleCalendarRefreshToken: "CAL"},
		map[string][]string{"CAL": {googleAnswer("C1", googleCalendarEvents), googleAnswer("C2", googleCalendarScopes)}})
	got, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", false)
	if err != nil || got.AccessToken != "C1" || got.Calendar {
		t.Fatalf("%+v %v", got, err)
	}
	got, err = w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "C1", false)
	if err != nil || got.AccessToken != "C2" || !got.Calendar {
		t.Fatalf("%+v %v", got, err)
	}
	if got, _ = w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "C1", false); got.AccessToken != "C2" || len(w.tokenCalls()) != 2 {
		t.Fatalf("%+v %v", got, w.tokenCalls())
	}
}

// invalid_grant on the calendar's grant never signs the mail out; the calendar is refused without I/O until a new
// registration (or a new grant) lets it try again.
func TestGoogleCalendarGrantRefusedLeavesMailAlone(t *testing.T) {
	w := newGoogleWorld(t, AuthOAuthGoogle,
		map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "MAIL", host.SecretKindGoogleCalendarRefreshToken: "CAL"},
		map[string][]string{"MAIL": {googleAnswer("M1", googleMailScope)}, "CAL": {`!{"error":"invalid_grant"}`}})
	_, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true)
	var refused *ProviderError
	if !errors.As(err, &refused) || refused.Failure.Message != "invalid_grant" {
		t.Fatal(err)
	}
	if state, _ := w.engine.State(gtAccount); state != StateOK {
		t.Fatalf("state = %s, want ok", state)
	}
	if err := w.engine.WithIMAPCredential(context.Background(), gtAccount, func(string, bool) *failure.ProviderFailure { return nil }); err != nil {
		t.Fatal(err)
	}
	_, err = w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true)
	if !errors.As(err, &refused) || refused.Failure.Message != NeedsSignInMessage {
		t.Fatal(err)
	}
	if calls := w.tokenCalls(); strings.Join(calls, ",") != "CAL,MAIL" {
		t.Fatalf("token calls = %v", calls)
	}
	if _, err := w.engine.GoogleCalendarAccessToken(context.Background(), "nobody", "", true); !errors.Is(err, ErrUnknownAccount) {
		t.Fatal(err)
	}
}

// Migration: a connected calendar (adopt) with no calendar grant takes the mail grant it ran on, once, for an account
// still on Google sign-in and for one whose mail moved to an app password (its google-refresh-token left behind). A
// new setup (no adopt) never does.
func TestGoogleCalendarGrantAdoptsTheMailGrantOnce(t *testing.T) {
	for _, auth := range []AuthKind{AuthOAuthGoogle, AuthPassword} {
		t.Run(string(auth), func(t *testing.T) {
			secrets := map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "MAIL"}
			if auth == AuthPassword {
				secrets[host.SecretKindIMAPPassword], secrets[host.SecretKindSMTPPassword] = "pw", "pw"
			}
			w := newGoogleWorld(t, auth, secrets, map[string][]string{"MAIL": {googleAnswer("C1", googleFullGrant)}})
			_, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", false)
			var missing *CredentialError
			if !errors.As(err, &missing) || !errors.Is(missing.Err, host.ErrSecretNotFound) || len(w.tokenCalls()) != 0 {
				t.Fatalf("a new setup: %v %v", err, w.tokenCalls())
			}
			got, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true)
			if err != nil || got.AccessToken != "C1" || !got.Calendar {
				t.Fatalf("%+v %v", got, err)
			}
			if stored, ok := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken)); !ok || stored != "MAIL" {
				t.Fatalf("calendar grant = %q %v, want the mail's copied", stored, ok)
			}
			if stored, ok := w.vault.get(gtRef(t, host.SecretKindGoogleRefreshToken)); !ok || stored != "MAIL" {
				t.Fatal("the mail grant changed")
			}
			// From now on it is the calendar's: the mail's may go (or change) without the calendar noticing.
			delete(w.vault.value, gtRef(t, host.SecretKindGoogleRefreshToken))
			if got, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "C1", true); err != nil || !got.Calendar {
				t.Fatalf("%+v %v", got, err)
			}
		})
	}
}

// Every failed adoption is decided once and never leaves the mail token under the calendar's key: a grant without
// the calendar scopes and a refused one record noCalendarGrant (no adoption, no request after it); a transient
// failure records nothing, and the next sync adopts.
func TestGoogleCalendarGrantAdoptionFailures(t *testing.T) {
	for _, c := range []struct {
		name, answer string
		decided      bool
	}{
		{"mail-only grant", googleAnswer("M1", googleMailScope), true},
		{"refused", `!{"error":"invalid_grant"}`, true},
		{"transient", `!{"error":"temporarily_unavailable"}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			answers := []string{c.answer, googleAnswer("C1", googleFullGrant)}
			if c.name == "transient" {
				answers[0] = "503"
			}
			w := newGoogleWorld(t, AuthOAuthGoogle, map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "MAIL"},
				map[string][]string{"MAIL": answers})
			_, _ = w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true)
			stored, ok := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken))
			if stored == "MAIL" {
				t.Fatal("the mail token was left under the calendar's key")
			}
			if ok != c.decided || (ok && stored != string(noCalendarGrant)) {
				t.Fatalf("calendar key = %q %v, want decided %v", stored, ok, c.decided)
			}
			if mail, _ := w.vault.get(gtRef(t, host.SecretKindGoogleRefreshToken)); mail != "MAIL" {
				t.Fatal("the mail grant changed")
			}
			// The next sync, after a new registration clears any refusal: decided means no adoption and no request.
			account, _ := w.engine.Account(gtAccount)
			_ = w.engine.Register(account)
			calls := len(w.tokenCalls())
			got, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true)
			if c.decided {
				var missing *CredentialError
				if !errors.As(err, &missing) || !errors.Is(missing.Err, host.ErrSecretNotFound) || len(w.tokenCalls()) != calls {
					t.Fatalf("after a decided adoption: %+v %v %v", got, err, w.tokenCalls())
				}
				return
			}
			if err != nil || !got.Calendar {
				t.Fatalf("the retried adoption: %+v %v", got, err)
			}
			if stored, _ := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken)); stored != "MAIL" {
				t.Fatalf("calendar key = %q, want the adopted grant", stored)
			}
		})
	}
}

// No mail grant to adopt: decided at once, without a request.
func TestGoogleCalendarGrantNothingToAdoptIsDecided(t *testing.T) {
	w := newGoogleWorld(t, AuthPassword, map[host.SecretKind]string{host.SecretKindIMAPPassword: "pw", host.SecretKindSMTPPassword: "pw"}, nil)
	_, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true)
	var missing *CredentialError
	if !errors.As(err, &missing) || len(w.tokenCalls()) != 0 {
		t.Fatalf("%v %v", err, w.tokenCalls())
	}
	if stored, _ := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken)); stored != string(noCalendarGrant) {
		t.Fatalf("calendar key = %q", stored)
	}
}

// A disconnect and a sync's adoption never interleave: the disconnect waits for the adoption under the account's lock
// and leaves noCalendarGrant, so the grant isn't copied back and a later sync (or setup) finds no grant.
func TestGoogleCalendarGrantDisconnectDuringAdoption(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	w := newGoogleWorld(t, AuthOAuthGoogle, map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "MAIL"},
		map[string][]string{"MAIL": {googleAnswer("C1", googleFullGrant)}})
	w.hold = func() {
		entered <- struct{}{}
		<-release
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true)
		done <- err
	}()
	<-entered
	forgot := make(chan error, 1)
	go func() { forgot <- w.engine.ForgetGoogleCalendarGrant(context.Background(), gtAccount) }()
	select {
	case <-forgot:
		t.Fatal("the disconnect didn't wait for the adoption")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-forgot; err != nil {
		t.Fatal(err)
	}
	if stored, _ := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken)); stored != string(noCalendarGrant) {
		t.Fatalf("calendar key = %q after the disconnect", stored)
	}
	calls := len(w.tokenCalls())
	if _, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true); err == nil || len(w.tokenCalls()) != calls {
		t.Fatalf("a sync after the disconnect: %v %v", err, w.tokenCalls())
	}
}

// Installing a grant redeems the code as the account's client and keeps it only when both calendar scopes were
// granted; the mail credential is never touched.
func TestInstallGoogleCalendarGrant(t *testing.T) {
	w := newGoogleWorld(t, AuthPassword, map[host.SecretKind]string{host.SecretKindIMAPPassword: "pw", host.SecretKindSMTPPassword: "pw"},
		map[string][]string{
			"code:" + gtCode.Code: {googleCodeAnswer("C1", "CAL", googleCalendarList), googleCodeAnswer("C2", "CAL2", googleCalendarScopes)},
			"CAL2":                {googleAnswer("C3", googleCalendarScopes)},
		})
	got, err := w.engine.InstallGoogleCalendarGrant(context.Background(), gtAccount, gtCode, nil)
	if err != nil || got.Calendar {
		t.Fatalf("partial: %+v %v", got, err)
	}
	if _, ok := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken)); ok {
		t.Fatal("a partial grant was kept")
	}
	// A verify that refuses (another Google account) keeps nothing either.
	refused := errors.New("another account")
	if _, err := w.engine.InstallGoogleCalendarGrant(context.Background(), gtAccount, gtCode, func(context.Context, string) error { return refused }); !errors.Is(err, refused) {
		t.Fatal(err)
	}
	if _, ok := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken)); ok {
		t.Fatal("a refused grant was kept")
	}
	var verified string
	got, err = w.engine.InstallGoogleCalendarGrant(context.Background(), gtAccount, gtCode, func(_ context.Context, token string) error { verified = token; return nil })
	if err != nil || !got.Calendar || got.AccessToken != "C2" || verified != "C2" {
		t.Fatalf("%+v %v", got, err)
	}
	if stored, _ := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken)); stored != "CAL2" {
		t.Fatalf("calendar grant = %q", stored)
	}
	// The installed token is the calendar's cached one; a rejection refreshes the new grant.
	if got, _ := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", false); got.AccessToken != "C2" {
		t.Fatalf("%+v", got)
	}
	if got, _ := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "C2", false); got.AccessToken != "C3" {
		t.Fatalf("%+v", got)
	}
	if stored, _ := w.vault.get(gtRef(t, host.SecretKindIMAPPassword)); stored != "pw" {
		t.Fatal("the mail password changed")
	}
	// Forgetting (a disconnect) decides no grant; deleting (the account's removal) clears the key; so does
	// DeleteAccountSecrets.
	if err := w.engine.ForgetGoogleCalendarGrant(context.Background(), gtAccount); err != nil {
		t.Fatal(err)
	}
	if stored, _ := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken)); stored != string(noCalendarGrant) {
		t.Fatalf("forgotten grant = %q", stored)
	}
	if _, err := w.engine.GoogleCalendarAccessToken(context.Background(), gtAccount, "", true); err == nil {
		t.Fatal("a forgotten grant still answered")
	}
	if err := w.engine.DeleteGoogleCalendarGrant(context.Background(), gtAccount); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken)); ok {
		t.Fatal("deleted grant still stored")
	}
	if err := w.engine.DeleteGoogleCalendarGrant(context.Background(), gtAccount); err != nil {
		t.Fatalf("deleting twice: %v", err)
	}
	w.vault.value[gtRef(t, host.SecretKindGoogleCalendarRefreshToken)] = []byte("CAL3")
	if err := w.engine.DeleteAccountSecrets(context.Background(), gtAccount); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.vault.get(gtRef(t, host.SecretKindGoogleCalendarRefreshToken)); ok {
		t.Fatal("DeleteAccountSecrets left the calendar grant")
	}
}

// Only a Gmail account with the build's Google client has a Google Calendar grant.
func TestGoogleCalendarAccounts(t *testing.T) {
	gmail := Account{Auth: AuthPassword, ClientID: "c", IMAP: Endpoint{Host: "IMAP.gmail.com"}, SMTP: Endpoint{Host: "smtp.gmail.com"}}
	for _, c := range []struct {
		name string
		edit func(*Account)
		want bool
	}{
		{"gmail app password", func(*Account) {}, true},
		{"google sign-in", func(a *Account) { a.Auth = AuthOAuthGoogle }, true},
		{"no client", func(a *Account) { a.ClientID = "" }, false},
		{"another server", func(a *Account) { a.IMAP.Host = "imap.example.com" }, false},
		{"gmail imap, other smtp", func(a *Account) { a.SMTP.Host = "smtp.example.com" }, false},
		{"microsoft", func(a *Account) { a.Auth = AuthOAuthMicrosoft }, false},
	} {
		a := gmail
		c.edit(&a)
		if got := a.GoogleCalendar(); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	w := newGoogleWorld(t, AuthPassword, nil, nil)
	account, _ := w.engine.Account(gtAccount)
	account.ID, account.IMAP.Host = "acc_other", "imap.example.com"
	account.IMAPPassword, _ = host.NewDeviceSecretRef("acc_other", host.SecretKindIMAPPassword)
	account.SMTPPassword, _ = host.NewDeviceSecretRef("acc_other", host.SecretKindSMTPPassword)
	if err := w.engine.Register(account); err != nil {
		t.Fatal(err)
	}
	if _, err := w.engine.GoogleCalendarAccessToken(context.Background(), "acc_other", "", true); !errors.Is(err, ErrWrongAuth) {
		t.Fatal(err)
	}
	if _, err := w.engine.InstallGoogleCalendarGrant(context.Background(), "acc_other", gtCode, nil); !errors.Is(err, ErrWrongAuth) {
		t.Fatal(err)
	}
}
