package device

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

var gmailAccount = accounts.Account{ID: "acc", Email: "me@gmail.com", Auth: accounts.AuthPassword,
	IMAP: accounts.Endpoint{Host: "imap.gmail.com"}}

func TestClassifyFailure(t *testing.T) {
	oauth := gmailAccount
	oauth.Auth = accounts.AuthOAuthGoogle
	for _, c := range []struct {
		name       string
		err        error
		account    accounts.Account
		problem    string
		actionable bool
		action     string
		reason     string
	}{
		{"refused app password", provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil), gmailAccount,
			problemPasswordRefused, true, actionUpdatePassword, "Gmail refused the app password for me@gmail.com."},
		{"refused token", &accounts.ProviderError{Failure: &failure.ProviderFailure{Kind: failure.AuthFailed}}, oauth,
			problemSignInExpired, true, actionSignInAgain, "Gmail needs you to sign in to me@gmail.com again."},
		{"broken handshake", provider.NewError(provider.TagTLS, provider.RetryNever, 0, nil), gmailAccount,
			problemCertificate, false, actionCheckServerSettings, "Plainpost couldn't make a secure connection to Gmail."},
		// Issue #51: a certificate this side refused doesn't heal on its own, so it shows at once.
		{"refused certificate", provider.NewError(provider.TagTLS, provider.RetryNever, 0, provider.ErrCertificateRefused),
			gmailAccount, problemCertificate, true, actionCheckServerSettings,
			"Plainpost didn't connect to Gmail: its certificate isn't trusted. Check the server settings."},
		{"missing password", &accounts.CredentialError{Err: host.ErrSecretNotFound}, gmailAccount,
			problemCredentialMissing, true, actionUpdatePassword, "Plainpost doesn't have the password for me@gmail.com."},
		{"unavailable", provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil), gmailAccount,
			problemServerUnavailable, false, actionRetry, "Gmail is unavailable right now."},
		{"rate limited", provider.NewError(provider.TagRateLimited, provider.RetrySafe, time.Minute, nil), gmailAccount,
			problemRateLimited, false, actionRetry, ""},
		{"unknown", errors.New("boom"), gmailAccount, problemOther, false, actionRetry, ""},
	} {
		class, ok := classifyFailure(c.err, c.account)
		if !ok || class.problem != c.problem || class.actionable != c.actionable || class.action != c.action ||
			(c.reason != "" && class.reason != c.reason) {
			t.Errorf("%s: %+v %v", c.name, class, ok)
		}
	}
	for _, err := range []error{context.Canceled, ErrCheckpointed, sqlite.ErrSourceChanged, accounts.ErrUnknownAccount} {
		if _, ok := classifyFailure(err, gmailAccount); ok {
			t.Errorf("%v is classed as a failure", err)
		}
	}
}

// The state machine: a transient failure retries quietly until it has lasted 3 passes over 5 minutes; an actionable
// one fails at once; a success clears either.
func TestHealthStateMachine(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	transient := failureClass{problem: problemOffline, action: actionRetry, reason: "offline"}
	record, delay := healthAfterFailure(sqlite.SyncHealthRecord{State: healthOK}, transient, now)
	if record.State != healthRetrying || record.Failures != 1 || delay != healthFirstRetry || record.Since != unixSeconds(now) {
		t.Fatalf("first failure: %+v, %v", record, delay)
	}
	record, delay = healthAfterFailure(record, transient, now.Add(30*time.Second))
	record, delay = healthAfterFailure(record, transient, now.Add(90*time.Second))
	if record.State != healthRetrying || record.Failures != 3 || delay != 2*time.Minute {
		t.Fatalf("three quick failures: %+v, %v (they stay quiet under 5 minutes)", record, delay)
	}
	record, _ = healthAfterFailure(record, transient, now.Add(5*time.Minute))
	if record.State != healthFailing || record.Problem != problemOffline || record.Since != unixSeconds(now) {
		t.Fatalf("after 5 minutes: %+v", record)
	}
	record = healthAfterSuccess(record, now.Add(6*time.Minute))
	if record.State != healthOK || record.Failures != 0 || record.Problem != "" || record.LastSuccessAt == 0 {
		t.Fatalf("after a success: %+v", record)
	}
	actionable := failureClass{problem: problemPasswordRefused, actionable: true, action: actionUpdatePassword}
	record, delay = healthAfterFailure(record, actionable, now.Add(7*time.Minute))
	if record.State != healthFailing || delay != 0 {
		t.Fatalf("a refused password: %+v, %v", record, delay)
	}
	if got := healthRetryDelay(10); got != healthMaxRetry {
		t.Fatalf("retry delay caps at %v, got %v", healthMaxRetry, got)
	}
}

// End to end on the fixture: an unreachable server's pass answers a RetryingError (the ffi's accepted) and records
// retrying; after 3 failures over 5 minutes it answers the failure; back online, the pass records ok.
func TestATransientOutageRetriesQuietlyThenShows(t *testing.T) {
	f := newFixture(t, defaultMailboxes(numbered("in", 2), nil))
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	engine := New(Config{Store: f.store, Accounts: f.accounts, Now: clock})
	t.Cleanup(engine.Close)
	sync := func() error { return engine.SyncNow(context.Background(), Request{AccountID: testAccount}) }
	if err := sync(); err != nil {
		t.Fatal(err)
	}
	f.server.SetDown(true)
	var retrying *RetryingError
	for i := range 3 {
		if err := sync(); !errors.As(err, &retrying) {
			t.Fatalf("failure %d: %v, want a quiet retry", i+1, err)
		}
		mu.Lock()
		now = now.Add(time.Minute)
		mu.Unlock()
	}
	record, _, _ := f.store.SyncHealth(context.Background(), testAccount)
	if record.State != healthRetrying || record.Failures != 3 || record.NextRetryAt == 0 {
		t.Fatalf("record while retrying: %+v", record)
	}
	mu.Lock()
	now = now.Add(3 * time.Minute)
	mu.Unlock()
	err := sync()
	if err == nil || errors.As(err, &retrying) {
		t.Fatalf("after 6 minutes down: %v, want the failure", err)
	}
	record, _, _ = f.store.SyncHealth(context.Background(), testAccount)
	if record.State != healthFailing || record.Reason == "" {
		t.Fatalf("record when failing: %+v", record)
	}
	f.server.SetDown(false)
	if err := sync(); err != nil {
		t.Fatal(err)
	}
	record, _, _ = f.store.SyncHealth(context.Background(), testAccount)
	if record.State != healthOK || record.Failures != 0 {
		t.Fatalf("record after recovering: %+v", record)
	}
}

// A refused password shows at once, with what to do.
func TestARefusedPasswordFailsAtOnce(t *testing.T) {
	f := newFixture(t, defaultMailboxes(numbered("in", 2), nil))
	ref, _ := host.NewDeviceSecretRef(testAccount, host.SecretKindIMAPPassword)
	_ = f.vault.Put(context.Background(), ref, []byte("wrong"))
	err := f.engine.SyncNow(context.Background(), Request{AccountID: testAccount})
	var retrying *RetryingError
	if err == nil || errors.As(err, &retrying) {
		t.Fatalf("SyncNow = %v, want the failure", err)
	}
	record, _, _ := f.store.SyncHealth(context.Background(), testAccount)
	if record.State != healthFailing || record.Problem != problemPasswordRefused || record.Action != actionUpdatePassword ||
		!strings.Contains(record.Reason, "refused the password") {
		t.Fatalf("record: %+v", record)
	}
}

// A moment offline while the password is still refused doesn't turn the refusal into a quiet retry: it stays failing,
// with its reason, until a pass succeeds.
func TestATransientFailureDoesNotHideARefusal(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	refused := failureClass{problem: problemPasswordRefused, actionable: true, action: actionUpdatePassword, reason: "refused"}
	record, _ := healthAfterFailure(sqlite.SyncHealthRecord{State: healthOK}, refused, now)
	offline := failureClass{problem: problemOffline, action: actionRetry, reason: "offline"}
	next, delay := healthAfterFailure(record, offline, now.Add(time.Minute))
	if next.State != healthFailing || next.Problem != problemPasswordRefused || next.Reason != "refused" || next.Since != record.Since || delay != 0 {
		t.Fatalf("after going offline: %+v, %v", next, delay)
	}
	if healthAfterSuccess(next, now.Add(2*time.Minute)).State != healthOK {
		t.Fatal("a success clears it")
	}
}

// A build's OAuth client the provider refuses is no sign-in the user can redo.
func TestClassifyARefusedOAuthClient(t *testing.T) {
	account := gmailAccount
	account.Auth = accounts.AuthOAuthGoogle
	class, ok := classifyFailure(&accounts.ProviderError{Failure: &failure.ProviderFailure{Kind: failure.AuthFailed, HTTPStatus: 401,
		Message: "invalid_client"}}, account)
	if !ok || class.problem != problemOther || class.action != actionNone || !class.actionable || strings.Contains(class.reason, "sign in to") {
		t.Fatalf("%+v", class)
	}
}

// A removed account's health goes, and a pass of it still running doesn't write it back.
func TestForgetAccountDropsTheRecord(t *testing.T) {
	f := newFixture(t, defaultMailboxes(numbered("in", 2), nil))
	f.sync(Request{})
	if _, ok, _ := f.store.SyncHealth(context.Background(), testAccount); !ok {
		t.Fatal("no record after a pass")
	}
	f.engine.ForgetAccount(testAccount)
	if _, ok, _ := f.store.SyncHealth(context.Background(), testAccount); ok {
		t.Fatal("record after ForgetAccount")
	}
	f.engine.saveHealth(context.Background(), testAccount, sqlite.SyncHealthRecord{State: healthOK})
	if _, ok, _ := f.store.SyncHealth(context.Background(), testAccount); ok {
		t.Fatal("a late write brought the record back")
	}
	f.sync(Request{}) // registered still: its next pass records again
	if _, ok, _ := f.store.SyncHealth(context.Background(), testAccount); !ok {
		t.Fatal("no record after the next pass")
	}
}
