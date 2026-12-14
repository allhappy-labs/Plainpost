package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestProviderSetupExchangesOnlyExactGooglePKCECoordinates(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888888")
	repository := &recordingSetupRepository{}
	setup, err := NewSetup(SetupDependencies{
		Google:       GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"},
		HTTP:         setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "USER@Example.Test"}},
		Secrets:      newSetupSecretStore(),
		Repository:   repository,
		Reconfigurer: noopGoogleSetupReconfigurer{},
		Discover: func(context.Context, identity.AccountID, string, googleCredential) (MailboxCatalog, error) {
			return MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewSetup() = %v", err)
	}
	result, err := setup.ProvisionGoogle(context.Background(), account, GoogleAuthorizationCode{AuthorizationCode: "synthetic-authorization-code", ClientID: "client.apps.googleusercontent.com", CodeVerifier: strings.Repeat("a", 64), RedirectURI: "https://node.example.test/oauth/google"})
	if err != nil {
		t.Fatalf("ProvisionGoogle() = %v", err)
	}
	if result.ProviderIdentity != "user@example.test" || len(result.Mailboxes) != 1 || result.Mailboxes[0].Handle == "" {
		t.Fatalf("ProvisionGoogle() = %#v", result)
	}
	if repository.pending.ProviderIdentity != "user@example.test" || repository.pending.Active {
		t.Fatalf("pending state = %#v", repository.pending)
	}
	if setupHTTPRecord.clientID != "client.apps.googleusercontent.com" || setupHTTPRecord.redirectURI != "https://node.example.test/oauth/google" || setupHTTPRecord.codeVerifier != strings.Repeat("a", 64) || setupHTTPRecord.scope != gmailMailScope || setupHTTPRecord.endpoint != googleTokenEndpoint || setupHTTPRecord.profileEndpoint != googleProfileEndpoint {
		t.Fatalf("Google exchange = %#v", setupHTTPRecord)
	}

	for _, mutate := range []func(*GoogleAuthorizationCode){
		func(request *GoogleAuthorizationCode) { request.ClientID = "other.apps.googleusercontent.com" },
		func(request *GoogleAuthorizationCode) {
			request.RedirectURI = "https://other.example.test/oauth/google"
		},
		func(request *GoogleAuthorizationCode) { request.CodeVerifier = strings.Repeat("b", 42) },
	} {
		request := GoogleAuthorizationCode{AuthorizationCode: "synthetic-authorization-code", ClientID: "client.apps.googleusercontent.com", CodeVerifier: strings.Repeat("a", 64), RedirectURI: "https://node.example.test/oauth/google"}
		mutate(&request)
		if _, err := setup.ProvisionGoogle(context.Background(), account, request); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ProvisionGoogle(%#v) = %v, want ErrInvalid", request, err)
		}
	}
}

func TestGoogleOAuthConfigEnforcesFrozenRedirectBytes(t *testing.T) {
	const prefix = "https://node.example.test/"
	exact := prefix + strings.Repeat("a", 2048-len(prefix))
	over := exact + "a"
	invalidUTF8 := prefix + string([]byte{0xff})
	for _, tc := range []struct {
		name string
		uri  string
		want error
	}{
		{name: "2048 bytes accepted", uri: exact},
		{name: "2049 bytes rejected", uri: over, want: ErrInvalid},
		{name: "invalid UTF-8 rejected", uri: invalidUTF8, want: ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewSetup(SetupDependencies{
				Google:       GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: tc.uri},
				HTTP:         setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}},
				Secrets:      newSetupSecretStore(),
				Repository:   &recordingSetupRepository{},
				Reconfigurer: noopGoogleSetupReconfigurer{},
				Discover: func(context.Context, identity.AccountID, string, googleCredential) (MailboxCatalog, error) {
					return MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, nil
				},
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("NewSetup(%d-byte redirect) = %v, want %v", len(tc.uri), err, tc.want)
			}
		})
	}
}

func TestNewGoogleSetupUsesTemporaryScopedSessionBeforePendingPersistence(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888899")
	store := newSetupSecretStore()
	repository := &recordingSetupRepository{}
	session := &recordingGoogleSetupSession{catalog: MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}}
	opener := &recordingGoogleSetupOpener{session: session, durable: store}
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.String() {
		case googleTokenEndpoint:
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"synthetic-access-token-marker","refresh_token":"synthetic-refresh-token-marker","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
		case googleProfileEndpoint:
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"emailAddress":"user@example.test"}`)}}, nil
		default:
			return nil, errors.New("unexpected endpoint")
		}
	})}
	setup, err := NewGoogleSetup(GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}, client, nil, store, repository, noopGoogleSetupReconfigurer{}, opener)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); err != nil {
		t.Fatal(err)
	}
	if opener.calls != 1 || opener.config.Account != account || opener.config.Logical == (identity.LogicalMailboxID{}) || opener.config.Provider != ProviderGmail || !session.closed {
		t.Fatalf("temporary provider session = %#v %#v", opener, session)
	}
	if opener.durableWritesAtOpen != 0 || repository.saveCalls != 1 || store.puts != 1 {
		t.Fatalf("temporary discovery reached durable setup state too early: opener=%#v repo=%#v store=%#v", opener, repository, store)
	}
}

func TestNewGoogleSetupDoesNotPersistWhenTemporarySessionCloseFails(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888897")
	store := newSetupSecretStore()
	repository := &recordingSetupRepository{}
	session := &recordingGoogleSetupSession{catalog: MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, closeErr: errors.New("close failed")}
	opener := &recordingGoogleSetupOpener{session: session, durable: store}
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() == googleTokenEndpoint {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"synthetic-access-token-marker","refresh_token":"synthetic-refresh-token-marker","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"emailAddress":"user@example.test"}`)}}, nil
	})}
	setup, err := NewGoogleSetup(GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}, client, nil, store, repository, noopGoogleSetupReconfigurer{}, opener)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ProvisionGoogle() = %v", err)
	}
	if !session.closed || repository.saveCalls != 0 || store.puts != 0 {
		t.Fatalf("close failure persisted setup: session=%#v repo=%#v store=%#v", session, repository, store)
	}
}

func TestProviderSetupRedactsOAuthFailuresAndBoundsResponses(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888889")
	marker := "synthetic-provider-response-marker"
	for _, tc := range []struct {
		name     string
		response setupTokenResponse
		profile  setupProfileResponse
	}{
		{name: "provider error redacted", response: setupTokenResponse{ErrorDetail: marker}},
		{name: "oversized access token", response: setupTokenResponse{AccessToken: strings.Repeat("a", 16<<10+1), RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), Scope: gmailMailScope}},
		{name: "wrong scope", response: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), Scope: "https://wrong.example/"}},
		{name: "missing refresh token", response: setupTokenResponse{AccessToken: "synthetic-access-token-marker", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), Scope: gmailMailScope}},
		{name: "oversized refresh token", response: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: strings.Repeat("r", 16<<10+1), TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), Scope: gmailMailScope}},
		{name: "wrong token type", response: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Basic", ExpiresAt: time.Now().Add(time.Hour), Scope: gmailMailScope}},
		{name: "expired token", response: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Now().Add(-time.Second), Scope: gmailMailScope}},
		{name: "oversized profile", response: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: strings.Repeat("a", 513) + "@example.test"}},
	} {
		profile := tc.profile
		if profile.EmailAddress == "" {
			profile.EmailAddress = "user@example.test"
		}
		setup, err := NewSetup(SetupDependencies{Google: GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}, HTTP: setupGoogleHTTP{token: tc.response, profile: profile}, Secrets: newSetupSecretStore(), Repository: &recordingSetupRepository{}, Reconfigurer: noopGoogleSetupReconfigurer{}, Discover: func(context.Context, identity.AccountID, string, googleCredential) (MailboxCatalog, error) {
			return MailboxCatalog{}, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = setup.ProvisionGoogle(context.Background(), account, GoogleAuthorizationCode{AuthorizationCode: "synthetic-authorization-code", ClientID: "client.apps.googleusercontent.com", CodeVerifier: strings.Repeat("a", 64), RedirectURI: "https://node.example.test/oauth/google"})
		if !errors.Is(err, ErrAuthentication) || strings.Contains(err.Error(), marker) {
			t.Fatalf("ProvisionGoogle(%s) = %v", tc.name, err)
		}
	}
}

func TestProviderSetupPersistsOpaqueBoundedDiscoveryWithoutActivation(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888890")
	store := newSetupSecretStore()
	repository := &recordingSetupRepository{}
	setup := setupForProvision(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{
		{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox},
		{ID: "[Gmail]/Drafts", DisplayName: "Drafts", Selectable: true, SpecialUse: SpecialUseDrafts},
		{ID: "non-selectable", DisplayName: "Non selectable", Selectable: false, SpecialUse: SpecialUseNone},
	}})
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Mailboxes) != 2 || repository.pending.Active || repository.assignCalls != 0 || repository.pending.CredentialPresent {
		t.Fatalf("provision persistence = %#v", repository.pending)
	}
	seen := map[string]struct{}{}
	for _, row := range result.Mailboxes {
		if len(row.Handle) != 43 || row.Handle == "INBOX" || row.DisplayName == "" {
			t.Fatalf("discovery row leaked or unbounded identity: %#v", row)
		}
		if _, duplicate := seen[row.Handle]; duplicate {
			t.Fatalf("duplicate discovery handle %q", row.Handle)
		}
		seen[row.Handle] = struct{}{}
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	credentialDocument, exists := store.values[pendingRef]
	if !exists {
		t.Fatal("provision did not persist account-scoped pending credential")
	}
	credential, err := parseGmailCredential(credentialDocument, time.Now())
	if err != nil || credential.RefreshToken != "synthetic-refresh-token-marker" {
		t.Fatalf("pending refresh credential = %#v, %v", credential, err)
	}
	if store.puts != 1 {
		t.Fatalf("credential persistence = %#v", store)
	}

	tooMany := MailboxCatalog{Mailboxes: make([]ProviderMailboxDescriptor, maxCatalogRows+1)}
	for index := range tooMany.Mailboxes {
		tooMany.Mailboxes[index] = ProviderMailboxDescriptor{ID: "mailbox" + strings.Repeat("x", index%3), DisplayName: "mailbox", Selectable: true, SpecialUse: SpecialUseNone}
	}
	setup = setupForProvision(t, &recordingSetupRepository{}, newSetupSecretStore(), tooMany)
	if _, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); !errors.Is(err, ErrResourceLimit) {
		t.Fatalf("unbounded discovery = %v", err)
	}
	exact := MailboxCatalog{Mailboxes: make([]ProviderMailboxDescriptor, 200)}
	for index := range exact.Mailboxes {
		exact.Mailboxes[index] = ProviderMailboxDescriptor{ID: "exact-" + string(rune('a'+index%26)) + strings.Repeat("x", index/26), DisplayName: "", Selectable: true, SpecialUse: SpecialUseNone}
	}
	setup = setupForProvision(t, &recordingSetupRepository{}, newSetupSecretStore(), exact)
	if result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); err != nil || len(result.Mailboxes) != 200 {
		t.Fatalf("exact Google setup catalog = %#v, %v", result, err)
	}
	over := append(append([]ProviderMailboxDescriptor(nil), exact.Mailboxes...), ProviderMailboxDescriptor{ID: "over-cap", DisplayName: "", Selectable: true, SpecialUse: SpecialUseNone})
	setup = setupForProvision(t, &recordingSetupRepository{}, newSetupSecretStore(), MailboxCatalog{Mailboxes: over})
	if _, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); !errors.Is(err, ErrResourceLimit) {
		t.Fatalf("over-cap Google setup catalog = %v", err)
	}
}

func TestProviderSetupRejectsDuplicateProviderIdentityAndRollsBackSecretFailure(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888891")
	for _, tc := range []struct {
		name          string
		repo          *recordingSetupRepository
		store         *setupSecretStore
		want          error
		deletePending bool
	}{
		{name: "duplicate identity", repo: &recordingSetupRepository{savePendingErr: ErrConflict}, store: newSetupSecretStore(), want: ErrConflict, deletePending: true},
		{name: "ambiguous catalog persistence retains pending secret", repo: &recordingSetupRepository{savePendingErr: errors.New("catalog unavailable")}, store: newSetupSecretStore(), want: ErrUnavailable},
		{name: "pending secret failure", repo: &recordingSetupRepository{}, store: &setupSecretStore{putErr: errors.New("secret unavailable")}, want: ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := setupForProvision(t, tc.repo, tc.store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}})
			_, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
			if !errors.Is(err, tc.want) || tc.repo.activeConfigWrites != 0 {
				t.Fatalf("ProvisionGoogle() = %v, repository = %#v", err, tc.repo)
			}
			if tc.repo.savePendingErr != nil && (tc.store.deletes == 1) != tc.deletePending {
				t.Fatalf("pending secret ambiguity handling deletes = %d", tc.store.deletes)
			}
		})
	}
}

// pendingGoogleProvisionReconciler is the wished-for durable recovery seam.
// A restart must use its safe discovery result rather than treating every
// retained pending credential as a terminal conflict.
type pendingGoogleProvisionReconciler interface {
	ResolvePendingGoogleProvision(context.Context, identity.AccountID) (GoogleDiscovery, bool, error)
}

func TestProviderSetupRestartResumesCommittedPendingDiscoveryWithoutOAuthReplay(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888873")
	repository := &recordingSetupRepository{commitThenSaveErr: errors.New("lost save response")}
	store := newSetupSecretStore()
	http := &countingGoogleHTTP{setupGoogleHTTP: setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}}}
	first := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{})
	var _ pendingGoogleProvisionReconciler = repository

	if _, err := first.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("initial ambiguous provision = %v", err)
	}

	restarted := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{})
	result, err := restarted.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatalf("restart did not resume committed safe discovery: %v", err)
	}
	if result.ProviderIdentity != "user@example.test" || len(result.Mailboxes) != 1 || result.Mailboxes[0].Handle == "" || result.Mailboxes[0].Role != "inbox" {
		t.Fatalf("resumed public discovery = %#v", result)
	}
	if repository.resolveProvisionCalls != 1 || http.exchangeCalls() != 1 || http.profileCalls() != 1 {
		t.Fatalf("restart replayed OAuth or skipped durable reconciliation: resolves=%d exchanges=%d profiles=%d", repository.resolveProvisionCalls, http.exchangeCalls(), http.profileCalls())
	}
}

func TestProviderSetupRetainsMalformedPendingCredentialBeforeResumingCommittedDiscovery(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888869")
	repository := &recordingSetupRepository{commitThenSaveErr: errors.New("lost save response")}
	store := newSetupSecretStore()
	http := &countingGoogleHTTP{setupGoogleHTTP: setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}}}
	if _, err := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{}).ProvisionGoogle(context.Background(), account, setupGoogleRequest()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("initial ambiguous provision = %v", err)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	malformed := []byte("synthetic-malformed-pending-credential-marker")
	store.values[pendingRef] = append([]byte(nil), malformed...)

	_, err = setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{}).ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if !errors.Is(err, ErrAuthentication) || strings.Contains(err.Error(), string(malformed)) {
		t.Fatalf("malformed pending reconciliation = %v", err)
	}
	if repository.resolveProvisionCalls != 0 || store.deletes != 0 || string(store.values[pendingRef]) != string(malformed) || http.exchangeCalls() != 1 || http.profileCalls() != 1 {
		t.Fatalf("malformed pending credential was trusted, deleted, or replayed: resolves=%d deletes=%d exchanges=%d profiles=%d", repository.resolveProvisionCalls, store.deletes, http.exchangeCalls(), http.profileCalls())
	}
}

func TestProviderSetupRestartDeletesOrphanPendingCredentialBeforeFreshProvision(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888872")
	repository := &recordingSetupRepository{savePendingErr: errors.New("save transaction unavailable")}
	store := newSetupSecretStore()
	http := &countingGoogleHTTP{setupGoogleHTTP: setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}}}
	first := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{})
	if _, err := first.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("initial rolled-back provision = %v", err)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := store.values[pendingRef]; !exists || repository.pending.ProviderIdentity != "" {
		t.Fatalf("initial rollback did not leave only the ambiguous pending credential: saved=%d deletes=%d", repository.saveCalls, store.deletes)
	}

	repository.savePendingErr = nil
	restarted := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{})
	result, err := restarted.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatalf("restart did not discard orphan before a fresh provision: %v", err)
	}
	if result.ProviderIdentity != "user@example.test" || len(result.Mailboxes) != 1 || result.Mailboxes[0].Handle == "" || repository.resolveProvisionCalls != 1 || store.deletes != 1 || http.exchangeCalls() != 2 || http.profileCalls() != 2 {
		t.Fatalf("orphan recovery did not delete before bounded fresh provisioning: resolves=%d deletes=%d exchanges=%d profiles=%d", repository.resolveProvisionCalls, store.deletes, http.exchangeCalls(), http.profileCalls())
	}
}

func TestProviderSetupRetainsPendingCredentialWhenProvisionReconciliationIsUncertain(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888871")
	repository := &recordingSetupRepository{commitThenSaveErr: errors.New("lost save response")}
	store := newSetupSecretStore()
	http := &countingGoogleHTTP{setupGoogleHTTP: setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}}}
	if _, err := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{}).ProvisionGoogle(context.Background(), account, setupGoogleRequest()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("initial ambiguous provision = %v", err)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	before := append([]byte(nil), store.values[pendingRef]...)
	repository.reconcileErr = errors.New("reconciliation unavailable")

	_, err = setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{}).ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "synthetic-access-token-marker") || strings.Contains(err.Error(), "synthetic-refresh-token-marker") {
		t.Fatalf("uncertain reconciliation = %v", err)
	}
	if repository.resolveProvisionCalls != 1 || store.deletes != 0 || string(store.values[pendingRef]) != string(before) || http.exchangeCalls() != 1 || http.profileCalls() != 1 {
		t.Fatalf("uncertain reconciliation changed private state or replayed OAuth: resolves=%d deletes=%d exchanges=%d profiles=%d", repository.resolveProvisionCalls, store.deletes, http.exchangeCalls(), http.profileCalls())
	}
}

func TestProviderSetupDoesNotFreshProvisionWhenOrphanCredentialCleanupFails(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888870")
	repository := &recordingSetupRepository{savePendingErr: errors.New("save transaction unavailable")}
	store := newSetupSecretStore()
	http := &countingGoogleHTTP{setupGoogleHTTP: setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}}}
	if _, err := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{}).ProvisionGoogle(context.Background(), account, setupGoogleRequest()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("initial rolled-back provision = %v", err)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	before := append([]byte(nil), store.values[pendingRef]...)
	repository.savePendingErr = nil
	store.deleteErr = errors.New("pending cleanup unavailable")

	_, err = setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{}).ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("orphan cleanup failure = %v", err)
	}
	if repository.resolveProvisionCalls != 1 || store.deletes != 1 || string(store.values[pendingRef]) != string(before) || http.exchangeCalls() != 1 || http.profileCalls() != 1 {
		t.Fatalf("orphan cleanup failure changed private state or started OAuth: resolves=%d deletes=%d exchanges=%d profiles=%d", repository.resolveProvisionCalls, store.deletes, http.exchangeCalls(), http.profileCalls())
	}
}

func TestProviderSetupRetainsKnownPrecommitPendingCredentialWhenCleanupFails(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888868")
	repository := &recordingSetupRepository{savePendingErr: ErrConflict}
	store := newSetupSecretStore()
	store.deleteErr = errors.New("pending cleanup unavailable")
	http := &countingGoogleHTTP{setupGoogleHTTP: setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}}}
	first := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{})
	if _, err := first.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "synthetic-access-token-marker") || strings.Contains(err.Error(), "synthetic-refresh-token-marker") {
		t.Fatalf("known precommit cleanup failure = %v", err)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	retained := append([]byte(nil), store.values[pendingRef]...)
	if len(retained) == 0 || store.deletes != 1 || http.exchangeCalls() != 1 || http.profileCalls() != 1 {
		t.Fatalf("known precommit cleanup failure did not retain pending credential: deletes=%d exchanges=%d profiles=%d", store.deletes, http.exchangeCalls(), http.profileCalls())
	}

	repository.savePendingErr = nil
	store.deleteErr = nil
	restarted := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{})
	result, err := restarted.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatalf("retry after known precommit cleanup failure = %v", err)
	}
	if result.ProviderIdentity != "user@example.test" || repository.resolveProvisionCalls != 1 || store.deletes != 2 || http.exchangeCalls() != 2 || http.profileCalls() != 2 {
		t.Fatalf("retry did not prove orphan then clean up before fresh provision: resolves=%d deletes=%d exchanges=%d profiles=%d", repository.resolveProvisionCalls, store.deletes, http.exchangeCalls(), http.profileCalls())
	}
}

func TestProviderSetupDeletesProvenOrphanPendingCredentialBeforeProvisioning(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888884")
	repository := &recordingSetupRepository{}
	store := newSetupSecretStore()
	http := &countingGoogleHTTP{setupGoogleHTTP: setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}}}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	original, err := marshalGmailCredential(oauthCredential{AccessToken: "synthetic-existing-access-token", RefreshToken: "synthetic-existing-refresh-token", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(original)
	store.values[pendingRef] = append([]byte(nil), original...)
	setup := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{})
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatalf("provision after a proven orphan = %v", err)
	}
	if result.ProviderIdentity != "user@example.test" || repository.resolveProvisionCalls != 1 || repository.saveCalls != 1 || store.puts != 1 || store.deletes != 1 || http.exchangeCalls() != 1 || http.profileCalls() != 1 {
		t.Fatalf("proven orphan was not reconciled before provisioning: resolves=%d saves=%d puts=%d deletes=%d exchanges=%d profiles=%d", repository.resolveProvisionCalls, repository.saveCalls, store.puts, store.deletes, http.exchangeCalls(), http.profileCalls())
	}
	if got := store.values[pendingRef]; string(got) == string(original) {
		t.Fatal("proven orphan credential survived fresh provisioning")
	}
}

func TestProviderSetupRetainsPromotedCredentialOnAmbiguousAssignmentFailure(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888886")
	logical := setupLogical(t, 9)
	repository := &recordingSetupRepository{assignErr: errors.New("commit outcome unavailable")}
	store := newSetupSecretStore()
	setup := setupForProvision(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}})
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ambiguous assignment = %v", err)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := store.values[pendingRef]; !exists {
		t.Fatal("ambiguous assignment removed pending credential")
	}
	if _, exists := store.values[mailboxRef]; !exists {
		t.Fatal("ambiguous assignment removed possibly committed mailbox credential")
	}
}

func TestProviderSetupSerializesConcurrentAssignmentWithoutDeletingCommittedCredential(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888887")
	logical := setupLogical(t, 10)
	repository := &recordingSetupRepository{assignEntered: make(chan struct{}, 1), assignGate: make(chan struct{})}
	store := newSetupSecretStore()
	setup := setupForProvision(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}})
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	assignment := []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
	results := make(chan error, 2)
	go func() {
		_, err := setup.AssignGoogleMailboxes(context.Background(), account, assignment)
		results <- err
	}()
	select {
	case <-repository.assignEntered:
	case <-time.After(time.Second):
		t.Fatal("first assignment did not reach repository")
	}
	go func() {
		_, err := setup.AssignGoogleMailboxes(context.Background(), account, assignment)
		results <- err
	}()
	select {
	case <-repository.assignEntered:
		t.Fatal("second assignment bypassed the setup assignment lane")
	case <-time.After(100 * time.Millisecond):
	}
	close(repository.assignGate)
	first, second := <-results, <-results
	if first != nil || second != nil || repository.assignCalls != 1 {
		t.Fatalf("concurrent assignment outcomes = %v, %v", first, second)
	}
	mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := store.values[mailboxRef]; !exists {
		t.Fatal("losing assignment removed committed mailbox credential")
	}
}

func TestProviderSetupDiscoveryFailurePrecedesEveryDurableWrite(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888898")
	repository := &recordingSetupRepository{}
	store := newSetupSecretStore()
	setup, err := NewSetup(SetupDependencies{
		Google:  GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"},
		HTTP:    setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}},
		Secrets: store, Repository: repository,
		Reconfigurer: noopGoogleSetupReconfigurer{},
		Discover: func(context.Context, identity.AccountID, string, googleCredential) (MailboxCatalog, error) {
			return MailboxCatalog{}, ErrUnavailable
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ProvisionGoogle() = %v", err)
	}
	if store.puts != 0 || repository.saveCalls != 0 || repository.activeConfigWrites != 0 {
		t.Fatalf("discovery failure persisted setup state: secrets=%#v repository=%#v", store, repository)
	}
}

func TestProviderSetupAssignsOneLogicalMailboxWithRolesAndReconfiguresAfterCommit(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888892")
	logical := setupLogical(t, 1)
	repository := &recordingSetupRepository{}
	store := newSetupSecretStore()
	reconfigurer := &recordingSetupReconfigurer{}
	setup := setupForProvisionWithReconfigurer(t, repository, store, setupFullCatalog(), reconfigurer)
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	assignments := make([]GoogleMailboxAssignment, len(result.Mailboxes))
	for index, row := range result.Mailboxes {
		assignments[index] = GoogleMailboxAssignment{LogicalMailboxID: logical, Handle: row.Handle}
	}
	assigned, err := setup.AssignGoogleMailboxes(context.Background(), account, assignments)
	if err != nil {
		t.Fatalf("AssignGoogleMailboxes() = %v", err)
	}
	if repository.assignCalls != 1 || !repository.pending.Active || repository.pending.AuthorityEpoch != 1 || reconfigurer.calls != 1 || len(assigned) != 9 {
		t.Fatalf("assignment state = %#v; reconfiguration = %#v", repository.pending, reconfigurer)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if store.puts != 2 || store.deletes != 1 || repository.pending.ProviderEpochsIndependent == false || !repository.pending.RolesPersisted {
		t.Fatalf("activation did not preserve mailbox state: %#v", repository.pending)
	}
	if _, exists := store.values[pendingRef]; exists {
		t.Fatal("successful assignment retained pending credential")
	}
	if _, exists := store.values[mailboxRef]; !exists {
		t.Fatal("successful assignment did not promote mailbox credential")
	}
	roles := map[string]int{}
	for _, row := range assigned {
		if row.Handle == "" {
			t.Fatalf("assignment leaked provider state: %#v", row)
		}
		roles[row.Role]++
	}
	for _, role := range []string{"inbox", "sent", "drafts", "trash", "junk", "archive", "all"} {
		if roles[role] != 1 {
			t.Fatalf("assigned role %q count = %d", role, roles[role])
		}
	}
	if roles["other"] != 2 {
		t.Fatalf("assigned other role count = %d", roles["other"])
	}
}

func TestProviderSetupRejectsImplicitAndCrossLogicalAssignment(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888893")
	first, second := setupLogical(t, 1), setupLogical(t, 2)
	repository := &recordingSetupRepository{}
	setup := setupForProvision(t, repository, newSetupSecretStore(), MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{
		{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox},
		{ID: "[Gmail]/Drafts", DisplayName: "Drafts", Selectable: true, SpecialUse: SpecialUseDrafts},
		{ID: "non-selectable", DisplayName: "Non selectable", Selectable: false, SpecialUse: SpecialUseNone},
	}})
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Mailboxes) != 2 {
		t.Fatalf("nonselectable mailbox leaked into public discovery: %#v", result.Mailboxes)
	}
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("implicit assignment = %v", err)
	}
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, []GoogleMailboxAssignment{{LogicalMailboxID: first, Handle: result.Mailboxes[0].Handle}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("omitted selectable handle = %v", err)
	}
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, []GoogleMailboxAssignment{{LogicalMailboxID: first, Handle: result.Mailboxes[0].Handle}, {LogicalMailboxID: second, Handle: result.Mailboxes[1].Handle}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cross-logical assignment = %v", err)
	}
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, []GoogleMailboxAssignment{{LogicalMailboxID: first, Handle: result.Mailboxes[0].Handle}, {LogicalMailboxID: first, Handle: result.Mailboxes[1].Handle}, {LogicalMailboxID: first, Handle: strings.Repeat("z", 43)}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("forged nonselectable/unknown handle = %v", err)
	}
	if repository.assignCalls != 0 {
		t.Fatalf("invalid assignment wrote durable state: %#v", repository)
	}
}

func TestProviderSetupAssignmentFailureMatrixPreservesPendingCredential(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888895")
	logical := setupLogical(t, 1)
	cases := []struct {
		name        string
		configure   func(*recordingSetupRepository, *setupSecretStore, GoogleProvisionResult)
		assignments func(GoogleProvisionResult) []GoogleMailboxAssignment
	}{
		{
			name: "promoted mailbox secret failure does not write database",
			configure: func(_ *recordingSetupRepository, store *setupSecretStore, _ GoogleProvisionResult) {
				store.failPutAt = 2
			},
			assignments: func(result GoogleProvisionResult) []GoogleMailboxAssignment {
				return []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
			},
		},
		{
			name: "database assignment failure removes promoted secret",
			configure: func(repository *recordingSetupRepository, _ *setupSecretStore, _ GoogleProvisionResult) {
				repository.assignErr = ErrConflict
			},
			assignments: func(result GoogleProvisionResult) []GoogleMailboxAssignment {
				return []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
			},
		},
		{
			name:      "duplicate handle",
			configure: func(_ *recordingSetupRepository, _ *setupSecretStore, _ GoogleProvisionResult) {},
			assignments: func(result GoogleProvisionResult) []GoogleMailboxAssignment {
				return []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}, {LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
			},
		},
		{
			name: "unknown handle",
			configure: func(repository *recordingSetupRepository, _ *setupSecretStore, _ GoogleProvisionResult) {
				repository.prepareErr = ErrNotFound
			},
			assignments: func(_ GoogleProvisionResult) []GoogleMailboxAssignment {
				return []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: strings.Repeat("z", 43)}}
			},
		},
		{
			name: "stale handle",
			configure: func(repository *recordingSetupRepository, _ *setupSecretStore, _ GoogleProvisionResult) {
				repository.prepareErr = ErrConflict
			},
			assignments: func(result GoogleProvisionResult) []GoogleMailboxAssignment {
				return []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
			},
		},
		{
			name: "foreign handle",
			configure: func(repository *recordingSetupRepository, _ *setupSecretStore, _ GoogleProvisionResult) {
				repository.prepareErr = ErrPermission
			},
			assignments: func(result GoogleProvisionResult) []GoogleMailboxAssignment {
				return []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repository := &recordingSetupRepository{}
			store := newSetupSecretStore()
			reconfigurer := &recordingSetupReconfigurer{}
			setup := setupForProvisionWithReconfigurer(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, reconfigurer)
			result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
			if err != nil {
				t.Fatal(err)
			}
			pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
			if err != nil {
				t.Fatal(err)
			}
			mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
			if err != nil {
				t.Fatal(err)
			}
			if pendingRef == mailboxRef {
				t.Fatal("pending and mailbox credential secret refs collide")
			}
			tc.configure(repository, store, result)
			if _, err := setup.AssignGoogleMailboxes(context.Background(), account, tc.assignments(result)); err == nil {
				t.Fatal("AssignGoogleMailboxes accepted failed assignment")
			}
			if _, exists := store.values[pendingRef]; !exists {
				t.Fatal("failed assignment deleted pending credential")
			}
			if repository.assignCalls != 0 || reconfigurer.calls != 0 {
				t.Fatalf("failed assignment changed configuration or runtime: %#v %#v", repository, reconfigurer)
			}
			if tc.name == "database assignment failure removes promoted secret" {
				if _, exists := store.values[mailboxRef]; exists {
					t.Fatal("failed database assignment retained promoted mailbox credential")
				}
			}
		})
	}
}

func TestProviderSetupDoesNotOverwriteConfiguredOrOrphanMailboxCredential(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888885")
	logical := setupLogical(t, 11)
	for _, tc := range []struct {
		name      string
		configure func(*recordingSetupRepository)
	}{
		{name: "already configured logical mailbox", configure: func(repository *recordingSetupRepository) { repository.configuredLogical = logical }},
		{name: "orphan mailbox secret", configure: func(*recordingSetupRepository) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository := &recordingSetupRepository{}
			store := newSetupSecretStore()
			setup := setupForProvision(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}})
			result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
			if err != nil {
				t.Fatal(err)
			}
			mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
			if err != nil {
				t.Fatal(err)
			}
			original := []byte("existing-mailbox-credential-marker")
			store.values[mailboxRef] = append([]byte(nil), original...)
			tc.configure(repository)
			if _, err := setup.AssignGoogleMailboxes(context.Background(), account, []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}); !errors.Is(err, ErrConflict) {
				t.Fatalf("existing mailbox credential assignment = %v", err)
			}
			if got := store.values[mailboxRef]; string(got) != string(original) || repository.assignCalls != 0 {
				t.Fatalf("existing mailbox credential was clobbered: credential=%q repository=%#v", got, repository)
			}
		})
	}
}

func TestProviderSetupReportsUnavailableWhenDefinitiveAssignmentCredentialCleanupFails(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888867")
	logical := setupLogical(t, 20)
	repository := &recordingSetupRepository{assignErr: ErrConflict}
	store := newSetupSecretStore()
	http := &countingGoogleHTTP{setupGoogleHTTP: setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}}}
	first := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{})
	result, err := first.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	assignment := []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
	mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	store.deleteErr = errors.New("mailbox credential cleanup unavailable")
	store.deleteErrRef = mailboxRef
	if _, err := first.AssignGoogleMailboxes(context.Background(), account, assignment); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "synthetic-access-token-marker") || strings.Contains(err.Error(), "synthetic-refresh-token-marker") {
		t.Fatalf("definitive assignment cleanup failure = %v", err)
	}
	retained := append([]byte(nil), store.values[mailboxRef]...)
	if len(retained) == 0 || repository.assignCalls != 0 {
		t.Fatalf("cleanup uncertainty did not retain only the retryable credential: assignments=%d bytes=%d", repository.assignCalls, len(retained))
	}

	repository.assignErr = nil
	store.deleteErr = nil
	store.deleteErrRef = host.SecretRef{}
	restarted := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{})
	assigned, err := restarted.AssignGoogleMailboxes(context.Background(), account, assignment)
	if err != nil || len(assigned) != 1 || repository.assignCalls != 1 || http.exchangeCalls() != 1 || http.profileCalls() != 1 {
		t.Fatalf("restart did not safely activate retained credential: assigned=%#v err=%v assignments=%d exchanges=%d profiles=%d", assigned, err, repository.assignCalls, http.exchangeCalls(), http.profileCalls())
	}
	if current := store.values[mailboxRef]; len(current) == 0 || string(current) != string(retained) {
		t.Fatal("restart did not preserve the retained canonical mailbox credential")
	}
}

func TestProviderSetupReportsRuntimeFailureWithoutClaimingActiveProcess(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888894")
	logical := setupLogical(t, 1)
	repository := &recordingSetupRepository{}
	store := newSetupSecretStore()
	reconfigurer := &recordingSetupReconfigurer{err: errors.New("runtime unavailable")}
	setup := setupForProvisionWithReconfigurer(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, reconfigurer)
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("AssignGoogleMailboxes() = %v", err)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if !repository.pending.Active || repository.pending.RuntimeClaimedActive {
		t.Fatalf("runtime failure durable state = %#v", repository.pending)
	}
	if store.deletes != 1 {
		t.Fatalf("runtime failure pending credential deletes = %d", store.deletes)
	}
	if _, exists := store.values[pendingRef]; exists {
		t.Fatal("runtime failure retained pending credential after durable assignment")
	}
	if _, exists := store.values[mailboxRef]; !exists {
		t.Fatal("runtime failure removed durable promoted credential")
	}
}

func TestProviderSetupReconfiguresAfterCommittedAssignmentWhenPendingCleanupFails(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888883")
	logical := setupLogical(t, 12)
	repository := &recordingSetupRepository{}
	store := newSetupSecretStore()
	store.deleteErr = errors.New("pending cleanup unavailable")
	reconfigurer := &recordingSetupReconfigurer{}
	setup := setupForProvisionWithReconfigurer(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, reconfigurer)
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("pending cleanup failure assignment = %v", err)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if !repository.pending.Active || reconfigurer.calls != 1 {
		t.Fatalf("committed assignment skipped runtime reconfiguration: repository=%#v runtime=%#v", repository.pending, reconfigurer)
	}
	if _, exists := store.values[pendingRef]; !exists {
		t.Fatal("cleanup failure deleted pending credential")
	}
	if _, exists := store.values[mailboxRef]; !exists {
		t.Fatal("cleanup failure deleted active credential")
	}
}

func TestProviderSetupResumesOnlyExactCommittedAssignmentAfterPostCommitFailure(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888882")
	logical := setupLogical(t, 13)
	for _, tc := range []struct {
		name                    string
		configure               func(*recordingSetupRepository, *setupSecretStore, *recordingSetupReconfigurer)
		recover                 func(*recordingSetupRepository, *setupSecretStore, *recordingSetupReconfigurer)
		wantFirstReconfigureOps int
		wantTotalReconfigureOps int
	}{
		{
			name: "pending cleanup failure",
			configure: func(_ *recordingSetupRepository, store *setupSecretStore, _ *recordingSetupReconfigurer) {
				store.deleteErr = errors.New("pending cleanup unavailable")
			},
			recover: func(_ *recordingSetupRepository, store *setupSecretStore, _ *recordingSetupReconfigurer) {
				store.deleteErr = nil
			},
			wantFirstReconfigureOps: 1,
			wantTotalReconfigureOps: 2,
		},
		{
			name: "runtime reconfiguration failure after pending cleanup",
			configure: func(_ *recordingSetupRepository, _ *setupSecretStore, reconfigurer *recordingSetupReconfigurer) {
				reconfigurer.err = errors.New("runtime unavailable")
			},
			recover: func(_ *recordingSetupRepository, _ *setupSecretStore, reconfigurer *recordingSetupReconfigurer) {
				reconfigurer.err = nil
			},
			wantFirstReconfigureOps: 1,
			wantTotalReconfigureOps: 2,
		},
		{
			name: "ambiguous assign response after durable commit",
			configure: func(repository *recordingSetupRepository, _ *setupSecretStore, _ *recordingSetupReconfigurer) {
				repository.commitThenAssignErr = errors.New("lost assign response")
			},
			recover: func(repository *recordingSetupRepository, _ *setupSecretStore, _ *recordingSetupReconfigurer) {
				repository.commitThenAssignErr = nil
			},
			wantFirstReconfigureOps: 0,
			wantTotalReconfigureOps: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository := &recordingSetupRepository{}
			store := newSetupSecretStore()
			reconfigurer := &recordingSetupReconfigurer{}
			setup := setupForProvisionWithReconfigurer(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, reconfigurer)
			result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
			if err != nil {
				t.Fatal(err)
			}
			assignment := []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
			tc.configure(repository, store, reconfigurer)
			if _, err := setup.AssignGoogleMailboxes(context.Background(), account, assignment); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("first AssignGoogleMailboxes() = %v", err)
			}
			if !repository.pending.Active || repository.assignCalls != 1 || reconfigurer.calls != tc.wantFirstReconfigureOps {
				t.Fatalf("first committed assignment state = %#v reconfigure=%#v", repository, reconfigurer)
			}
			tc.recover(repository, store, reconfigurer)
			resumed, err := setup.AssignGoogleMailboxes(context.Background(), account, assignment)
			if err != nil || len(resumed) != len(result.Mailboxes) || repository.assignCalls != 1 || reconfigurer.calls != tc.wantTotalReconfigureOps {
				t.Fatalf("exact assignment resume = %#v, %v; repository=%#v reconfigure=%#v", resumed, err, repository, reconfigurer)
			}
			altered := append([]GoogleMailboxAssignment(nil), assignment...)
			altered[0].Handle, err = newGoogleMailboxHandle()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := setup.AssignGoogleMailboxes(context.Background(), account, altered); !errors.Is(err, ErrConflict) || repository.assignCalls != 1 {
				t.Fatalf("altered committed assignment = %v; repository=%#v", err, repository)
			}
		})
	}
}

func TestProviderSetupDoesNotResumeCommittedAssignmentWithoutActiveCredential(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888878")
	logical := setupLogical(t, 15)
	repository := &recordingSetupRepository{}
	store := newSetupSecretStore()
	reconfigurer := &recordingSetupReconfigurer{}
	setup := setupForProvisionWithReconfigurer(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, reconfigurer)
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	assignment := []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, assignment); err != nil {
		t.Fatal(err)
	}
	mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	delete(store.values, mailboxRef)
	store.mu.Unlock()
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, assignment); !errors.Is(err, ErrConflict) {
		t.Fatalf("resume without active credential = %v", err)
	}
	if repository.resolveCalls != 1 || repository.assignCalls != 1 || reconfigurer.calls != 1 {
		t.Fatalf("missing active credential replayed durable assignment: repository=%#v reconfigure=%#v", repository, reconfigurer)
	}
}

func TestProviderSetupRetriesUncommittedAmbiguousAssignmentOnlyWithMatchingCredential(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888877")
	logical := setupLogical(t, 16)
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *setupSecretStore, host.SecretRef)
		want   error
	}{
		{name: "matching canonical credential retries", want: nil},
		{
			name: "mismatched credential conflicts without overwrite",
			mutate: func(t *testing.T, store *setupSecretStore, ref host.SecretRef) {
				t.Helper()
				document, err := marshalGmailCredential(oauthCredential{AccessToken: "different-access-token-marker", RefreshToken: "different-refresh-token-marker", ExpiresAt: time.Date(2031, 1, 2, 3, 4, 5, 0, time.UTC)})
				if err != nil {
					t.Fatal(err)
				}
				store.values[ref] = document
			},
			want: ErrConflict,
		},
		{
			name: "corrupt credential conflicts without overwrite",
			mutate: func(_ *testing.T, store *setupSecretStore, ref host.SecretRef) {
				store.values[ref] = []byte("not-a-gmail-credential")
			},
			want: ErrConflict,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository := &recordingSetupRepository{assignErr: errors.New("assign response unavailable")}
			store := newSetupSecretStore()
			setup := setupForProvision(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}})
			result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
			if err != nil {
				t.Fatal(err)
			}
			assignment := []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
			if _, err := setup.AssignGoogleMailboxes(context.Background(), account, assignment); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("first ambiguous no-commit assignment = %v", err)
			}
			mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
			if err != nil {
				t.Fatal(err)
			}
			before := append([]byte(nil), store.values[mailboxRef]...)
			if tc.mutate != nil {
				tc.mutate(t, store, mailboxRef)
				before = append([]byte(nil), store.values[mailboxRef]...)
			}
			repository.assignErr = nil
			_, err = setup.AssignGoogleMailboxes(context.Background(), account, assignment)
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("exact retry = %v, want %v", err, tc.want)
			}
			if tc.want == nil {
				if repository.assignCalls != 1 || store.puts != 2 {
					t.Fatalf("matching credential did not reuse safe promotion: repository=%#v secrets=%#v", repository, store)
				}
			} else if repository.assignCalls != 0 || string(store.values[mailboxRef]) != string(before) {
				t.Fatalf("mismatched credential was changed or assigned: repository=%#v secrets=%#v", repository, store)
			}
		})
	}
}

func TestProviderSetupLifecycleLaneHonorsCallerDeadlineWithoutEnteringDependencies(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888876")
	logical := setupLogical(t, 17)
	repository := &recordingSetupRepository{assignEntered: make(chan struct{}, 1), assignGate: make(chan struct{})}
	store := newSetupSecretStore()
	setup := setupForProvision(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}})
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	assignment := []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
	first := make(chan error, 1)
	go func() { _, err := setup.AssignGoogleMailboxes(context.Background(), account, assignment); first <- err }()
	select {
	case <-repository.assignEntered:
	case <-time.After(time.Second):
		t.Fatal("first assignment did not acquire lifecycle lane")
	}
	tight, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() { _, err := setup.AssignGoogleMailboxes(tight, account, assignment); second <- err }()
	select {
	case err := <-second:
		if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) || repository.prepareCalls != 1 {
			t.Fatalf("contended lifecycle lane = %v, preparations=%d", err, repository.prepareCalls)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("contended lifecycle lane ignored caller deadline")
	}
	close(repository.assignGate)
	if err := <-first; err != nil {
		t.Fatalf("first assignment = %v", err)
	}
}

func TestProviderSetupWipesSecretBytesReturnedWithGetErrors(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888875")
	logical := setupLogical(t, 18)
	repository := &recordingSetupRepository{}
	store := newSetupSecretStore()
	setup := setupForProvision(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}})
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	store.getErr, store.getErrRef, store.getErrBytes = host.ErrSecretNotFound, mailboxRef, []byte("secret-bytes-returned-with-not-found")
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}); err != nil {
		t.Fatal(err)
	}
	for _, value := range store.getErrBytes {
		if value != 0 {
			t.Fatalf("Get error bytes were retained: %q", store.getErrBytes)
		}
	}
}

func TestProviderSetupBoundsOperationDeadlineAndPreservesTighterCallerDeadline(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888881")
	http := &deadlineRecordingGoogleHTTP{}
	setup := setupWithGoogleHTTP(t, http, &recordingSetupRepository{}, newSetupSecretStore(), noopGoogleSetupReconfigurer{})
	started := time.Now()
	if _, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); err != nil {
		t.Fatal(err)
	}
	deadline, ok := http.exchangeDeadline(0)
	if !ok || deadline.Before(started.Add(13*time.Second)) || deadline.After(started.Add(17*time.Second)) {
		t.Fatalf("default setup deadline = %v, present=%t", deadline, ok)
	}
	tight, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := setupWithGoogleHTTP(t, http, &recordingSetupRepository{}, newSetupSecretStore(), noopGoogleSetupReconfigurer{}).ProvisionGoogle(tight, account, setupGoogleRequest()); err != nil {
		t.Fatal(err)
	}
	tighterDeadline, ok := http.exchangeDeadline(1)
	callerDeadline, callerOK := tight.Deadline()
	if !ok || !callerOK || tighterDeadline.After(callerDeadline) {
		t.Fatalf("tighter caller deadline was widened: exchange=%v caller=%v", tighterDeadline, callerDeadline)
	}
}

func TestProviderSetupCancellationReleasesLifecycleAndParallelProvisioningResumesDurablePending(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888880")
	http := newGatedGoogleHTTP()
	store := newSetupSecretStore()
	repository := &recordingSetupRepository{}
	setup := setupWithGoogleHTTP(t, http, repository, store, noopGoogleSetupReconfigurer{})
	canceled, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := setup.ProvisionGoogle(canceled, account, setupGoogleRequest()); first <- err }()
	http.waitForExchange(t)
	cancel()
	if err := <-first; !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled provision = %v", err)
	}
	http.unblock()
	if _, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest()); err != nil {
		t.Fatalf("provision after canceled network call = %v", err)
	}

	parallelHTTP := newGatedGoogleHTTP()
	parallelStore := newSetupSecretStore()
	parallelRepository := &recordingSetupRepository{}
	parallelSetup := setupWithGoogleHTTP(t, parallelHTTP, parallelRepository, parallelStore, noopGoogleSetupReconfigurer{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := parallelSetup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
			results <- err
		}()
	}
	parallelHTTP.waitForExchange(t)
	parallelHTTP.waitForExchange(t)
	defer parallelHTTP.unblock()
	parallelHTTP.unblock()
	firstResult, secondResult := <-results, <-results
	if firstResult != nil || secondResult != nil {
		t.Fatalf("parallel provision results = %v, %v", firstResult, secondResult)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if document, exists := parallelStore.values[pendingRef]; !exists || len(document) == 0 || parallelRepository.saveCalls != 1 || parallelRepository.resolveProvisionCalls != 1 {
		t.Fatalf("parallel provision did not resume one durable pending discovery: saves=%d resolves=%d", parallelRepository.saveCalls, parallelRepository.resolveProvisionCalls)
	}
}

func TestProviderSetupBoundsAssignmentDependencies(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888879")
	logical := setupLogical(t, 14)
	repository := &recordingSetupRepository{}
	store := newSetupSecretStore()
	reconfigurer := &recordingSetupReconfigurer{}
	setup := setupForProvisionWithReconfigurer(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, reconfigurer)
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}); err != nil {
		t.Fatal(err)
	}
	if !repository.prepareDeadlineOK || !repository.assignDeadlineOK || !store.getDeadlineOK || !store.putDeadlineOK || !store.deleteDeadlineOK || !reconfigurer.deadlineOK {
		t.Fatalf("assignment dependency deadlines: repository=%#v store=%#v reconfigure=%#v", repository, store, reconfigurer)
	}
}

func TestProviderSetupAssignmentUsesPrepareAsItsOnlyReservationGate(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888880")
	logical := setupLogical(t, 15)
	repository := &recordingSetupRepository{validateErr: ErrPermission}
	store := newSetupSecretStore()
	reconfigurer := &recordingSetupReconfigurer{}
	setup := setupForProvisionWithReconfigurer(t, repository, store, MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, reconfigurer)
	result, err := setup.ProvisionGoogle(context.Background(), account, setupGoogleRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.AssignGoogleMailboxes(context.Background(), account, []GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}); err != nil {
		t.Fatalf("assignment through preparation gate = %v", err)
	}
	if repository.validateCalls != 0 || repository.prepareCalls != 1 {
		t.Fatalf("reservation calls: validate=%d prepare=%d", repository.validateCalls, repository.prepareCalls)
	}
}

// The following test doubles deliberately record semantic boundaries, not
// token documents or raw provider identifiers exposed by public values.
type recordingSetupRepository struct {
	mu                    sync.Mutex
	pending               setupPendingState
	savePendingErr        error
	commitThenSaveErr     error
	reconcileErr          error
	assignErr             error
	commitThenAssignErr   error
	validateErr           error
	prepareErr            error
	assignCalls           int
	prepareCalls          int
	resolveCalls          int
	resolveProvisionCalls int
	saveCalls             int
	activeConfigWrites    int
	discovery             GoogleDiscovery
	assignEntered         chan struct{}
	assignGate            chan struct{}
	configuredLogical     identity.LogicalMailboxID
	committedAssignment   PendingGoogleAssignment
	validateCalls         int
	validateDeadlineOK    bool
	prepareDeadlineOK     bool
	assignDeadlineOK      bool
}

type setupPendingState struct {
	ProviderIdentity          string
	Active                    bool
	CredentialPresent         bool
	AuthorityEpoch            uint64
	ProviderEpochsIndependent bool
	RolesPersisted            bool
	RuntimeClaimedActive      bool
}

func (repository *recordingSetupRepository) SavePendingGoogle(_ context.Context, input PendingGoogleProvision) (GoogleDiscovery, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.saveCalls++
	if repository.savePendingErr != nil {
		return GoogleDiscovery{}, repository.savePendingErr
	}
	repository.pending = setupPendingState{ProviderIdentity: input.ProviderIdentity, Active: false}
	repository.discovery = GoogleDiscovery{ProviderIdentity: input.ProviderIdentity, Mailboxes: safeGoogleDiscovery(input.Mailboxes)}
	if repository.commitThenSaveErr != nil {
		return GoogleDiscovery{}, repository.commitThenSaveErr
	}
	return repository.discovery, nil
}

func (repository *recordingSetupRepository) ResolvePendingGoogleProvision(_ context.Context, _ identity.AccountID) (GoogleDiscovery, bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.resolveProvisionCalls++
	if repository.reconcileErr != nil {
		return GoogleDiscovery{}, false, repository.reconcileErr
	}
	if repository.pending.ProviderIdentity == "" || repository.pending.Active || len(repository.discovery.Mailboxes) == 0 {
		return GoogleDiscovery{}, false, nil
	}
	return repository.discovery, true, nil
}

func (repository *recordingSetupRepository) AssignPendingGoogle(ctx context.Context, account identity.AccountID, input PendingGoogleAssignment) (GoogleDiscovery, error) {
	if repository.assignEntered != nil {
		select {
		case repository.assignEntered <- struct{}{}:
		default:
		}
	}
	if repository.assignGate != nil {
		<-repository.assignGate
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.assignDeadlineOK = hasSetupDeadline(ctx)
	if repository.assignErr != nil {
		return GoogleDiscovery{}, repository.assignErr
	}
	if repository.pending.Active {
		return GoogleDiscovery{}, ErrConflict
	}
	if account.IsZero() || input.LogicalMailboxID == (identity.LogicalMailboxID{}) || len(input.Handles) == 0 {
		return GoogleDiscovery{}, ErrInvalid
	}
	repository.assignCalls++
	repository.activeConfigWrites++
	repository.pending.Active = true
	repository.pending.AuthorityEpoch = 1
	repository.pending.ProviderEpochsIndependent = true
	repository.pending.RolesPersisted = true
	repository.committedAssignment = PendingGoogleAssignment{LogicalMailboxID: input.LogicalMailboxID, Handles: append([]string(nil), input.Handles...)}
	if repository.commitThenAssignErr != nil {
		return GoogleDiscovery{}, repository.commitThenAssignErr
	}
	return repository.discovery, nil
}

func (repository *recordingSetupRepository) ResolveCommittedGoogleAssignment(ctx context.Context, _ identity.AccountID, assignment PendingGoogleAssignment) (GoogleDiscovery, bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.resolveCalls++
	if !repository.pending.Active || !samePendingGoogleAssignment(assignment, repository.committedAssignment) {
		return GoogleDiscovery{}, false, nil
	}
	if !repository.pending.RolesPersisted || !repository.pending.ProviderEpochsIndependent || len(repository.discovery.Mailboxes) == 0 {
		return GoogleDiscovery{}, false, nil
	}
	return repository.discovery, true, nil
}

func samePendingGoogleAssignment(left, right PendingGoogleAssignment) bool {
	if left.LogicalMailboxID != right.LogicalMailboxID || len(left.Handles) != len(right.Handles) {
		return false
	}
	seen := make(map[string]struct{}, len(left.Handles))
	for _, handle := range left.Handles {
		seen[handle] = struct{}{}
	}
	for _, handle := range right.Handles {
		if _, ok := seen[handle]; !ok {
			return false
		}
	}
	return true
}

func (repository *recordingSetupRepository) ValidatePendingGoogleAssignment(ctx context.Context, _ identity.AccountID, assignment PendingGoogleAssignment) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.validateCalls++
	repository.validateDeadlineOK = hasSetupDeadline(ctx)
	if repository.validateErr != nil {
		return repository.validateErr
	}
	if repository.pending.Active {
		return ErrConflict
	}
	if assignment.LogicalMailboxID == repository.configuredLogical && repository.configuredLogical != (identity.LogicalMailboxID{}) {
		return ErrConflict
	}
	if assignment.LogicalMailboxID == (identity.LogicalMailboxID{}) || len(assignment.Handles) != len(repository.discovery.Mailboxes) {
		return ErrInvalid
	}
	seen := make(map[string]struct{}, len(assignment.Handles))
	available := make(map[string]struct{}, len(repository.discovery.Mailboxes))
	for _, mailbox := range repository.discovery.Mailboxes {
		available[mailbox.Handle] = struct{}{}
	}
	for _, handle := range assignment.Handles {
		if _, exists := available[handle]; !exists {
			return ErrNotFound
		}
		if _, duplicate := seen[handle]; duplicate {
			return ErrInvalid
		}
		seen[handle] = struct{}{}
	}
	return nil
}

func (repository *recordingSetupRepository) PreparePendingGoogleAssignment(ctx context.Context, _ identity.AccountID, assignment PendingGoogleAssignment) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.prepareCalls++
	repository.prepareDeadlineOK = hasSetupDeadline(ctx)
	if repository.prepareErr != nil {
		return repository.prepareErr
	}
	if repository.pending.Active || assignment.LogicalMailboxID == repository.configuredLogical && repository.configuredLogical != (identity.LogicalMailboxID{}) {
		return ErrConflict
	}
	if assignment.LogicalMailboxID == (identity.LogicalMailboxID{}) || len(assignment.Handles) != len(repository.discovery.Mailboxes) {
		return ErrInvalid
	}
	seen := make(map[string]struct{}, len(assignment.Handles))
	available := make(map[string]struct{}, len(repository.discovery.Mailboxes))
	for _, mailbox := range repository.discovery.Mailboxes {
		available[mailbox.Handle] = struct{}{}
	}
	for _, handle := range assignment.Handles {
		if _, exists := available[handle]; !exists {
			return ErrNotFound
		}
		if _, duplicate := seen[handle]; duplicate {
			return ErrInvalid
		}
		seen[handle] = struct{}{}
	}
	return nil
}

type setupSecretStore struct {
	mu                                             sync.Mutex
	values                                         map[host.SecretRef][]byte
	puts, deletes                                  int
	putErr                                         error
	deleteErr                                      error
	deleteErrRef                                   host.SecretRef
	getErr                                         error
	getErrRef                                      host.SecretRef
	getErrBytes                                    []byte
	failPutAt                                      int
	getDeadlineOK, putDeadlineOK, deleteDeadlineOK bool
}

func newSetupSecretStore() *setupSecretStore {
	return &setupSecretStore{values: make(map[host.SecretRef][]byte)}
}
func (store *setupSecretStore) Put(ctx context.Context, ref host.SecretRef, value []byte) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.putDeadlineOK = hasSetupDeadline(ctx)
	store.puts++
	if store.putErr != nil || (store.failPutAt != 0 && store.puts == store.failPutAt) {
		return errors.New("secret unavailable")
	}
	store.values[ref] = append([]byte(nil), value...)
	return nil
}
func (store *setupSecretStore) Get(ctx context.Context, ref host.SecretRef) ([]byte, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.getDeadlineOK = hasSetupDeadline(ctx)
	if store.getErr != nil && ref == store.getErrRef {
		return store.getErrBytes, store.getErr
	}
	value, ok := store.values[ref]
	if !ok {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), value...), nil
}
func (store *setupSecretStore) Delete(ctx context.Context, ref host.SecretRef) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.deleteDeadlineOK = hasSetupDeadline(ctx)
	store.deletes++
	if store.deleteErr != nil && (store.deleteErrRef == (host.SecretRef{}) || store.deleteErrRef == ref) {
		return store.deleteErr
	}
	delete(store.values, ref)
	return nil
}

type setupGoogleHTTP struct {
	token   setupTokenResponse
	profile setupProfileResponse
}
type setupTokenResponse struct {
	AccessToken, RefreshToken, TokenType, Scope, ErrorDetail string
	ExpiresAt                                                time.Time
}
type setupProfileResponse struct{ EmailAddress string }

var setupHTTPRecord struct{ endpoint, profileEndpoint, clientID, redirectURI, codeVerifier, scope string }

func (http setupGoogleHTTP) Exchange(_ context.Context, request googleTokenRequest) (googleToken, error) {
	setupHTTPRecord = struct{ endpoint, profileEndpoint, clientID, redirectURI, codeVerifier, scope string }{endpoint: request.endpoint, profileEndpoint: googleProfileEndpoint, clientID: request.clientID, redirectURI: request.redirectURI, codeVerifier: request.codeVerifier, scope: request.scope}
	if http.token.ErrorDetail != "" {
		return googleToken{}, errors.New(http.token.ErrorDetail)
	}
	return googleToken{accessToken: http.token.AccessToken, refreshToken: http.token.RefreshToken, tokenType: http.token.TokenType, expiresAt: http.token.ExpiresAt, scope: http.token.Scope}, nil
}
func (http setupGoogleHTTP) Profile(_ context.Context, _ string) (googleProfile, error) {
	setupHTTPRecord.profileEndpoint = googleProfileEndpoint
	return googleProfile{emailAddress: http.profile.EmailAddress}, nil
}

type countingGoogleHTTP struct {
	setupGoogleHTTP
	mu        sync.Mutex
	exchanges int
	profiles  int
}

func (http *countingGoogleHTTP) Exchange(ctx context.Context, request googleTokenRequest) (googleToken, error) {
	http.mu.Lock()
	http.exchanges++
	http.mu.Unlock()
	return http.setupGoogleHTTP.Exchange(ctx, request)
}

func (http *countingGoogleHTTP) Profile(ctx context.Context, accessToken string) (googleProfile, error) {
	http.mu.Lock()
	http.profiles++
	http.mu.Unlock()
	return http.setupGoogleHTTP.Profile(ctx, accessToken)
}

func (http *countingGoogleHTTP) exchangeCalls() int {
	http.mu.Lock()
	defer http.mu.Unlock()
	return http.exchanges
}

func (http *countingGoogleHTTP) profileCalls() int {
	http.mu.Lock()
	defer http.mu.Unlock()
	return http.profiles
}

type recordingSetupReconfigurer struct {
	calls      int
	err        error
	deadlineOK bool
}

type recordingGoogleSetupSession struct {
	fakeProviderSession
	catalog  MailboxCatalog
	closed   bool
	closeErr error
}

func (session *recordingGoogleSetupSession) DiscoverMailboxes(context.Context) (MailboxCatalog, error) {
	return session.catalog, nil
}
func (session *recordingGoogleSetupSession) Close() error {
	session.closed = true
	return session.closeErr
}

type recordingGoogleSetupOpener struct {
	calls               int
	config              SessionConfig
	session             *recordingGoogleSetupSession
	durable             *setupSecretStore
	durableWritesAtOpen int
}

func (opener *recordingGoogleSetupOpener) Open(ctx context.Context, config SessionConfig, store host.SecretStore) (ProviderSession, error) {
	opener.calls++
	opener.config = config
	opener.durableWritesAtOpen = opener.durable.puts
	ref, err := host.NewMailboxSecretRef(config.Account, config.Logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		return nil, err
	}
	if _, err := store.Get(ctx, ref); err != nil {
		return nil, err
	}
	return opener.session, nil
}

type noopGoogleSetupReconfigurer struct{}

func (noopGoogleSetupReconfigurer) Reconfigure(context.Context, identity.AccountID) error { return nil }

func (r *recordingSetupReconfigurer) Reconfigure(ctx context.Context, _ identity.AccountID) error {
	r.calls++
	r.deadlineOK = hasSetupDeadline(ctx)
	return r.err
}

func hasSetupDeadline(ctx context.Context) bool {
	_, ok := ctx.Deadline()
	return ok
}

type deadlineRecordingGoogleHTTP struct {
	mu        sync.Mutex
	deadlines []time.Time
}

func (http *deadlineRecordingGoogleHTTP) Exchange(ctx context.Context, _ googleTokenRequest) (googleToken, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return googleToken{}, errors.New("missing setup deadline")
	}
	http.mu.Lock()
	http.deadlines = append(http.deadlines, deadline)
	http.mu.Unlock()
	return setupGoogleToken(), nil
}

func (*deadlineRecordingGoogleHTTP) Profile(context.Context, string) (googleProfile, error) {
	return googleProfile{emailAddress: "user@example.test"}, nil
}

func (http *deadlineRecordingGoogleHTTP) exchangeDeadline(index int) (time.Time, bool) {
	http.mu.Lock()
	defer http.mu.Unlock()
	if index >= len(http.deadlines) {
		return time.Time{}, false
	}
	return http.deadlines[index], true
}

type gatedGoogleHTTP struct {
	entered  chan struct{}
	release  chan struct{}
	closeOne sync.Once
}

func newGatedGoogleHTTP() *gatedGoogleHTTP {
	return &gatedGoogleHTTP{entered: make(chan struct{}, 2), release: make(chan struct{})}
}

func (http *gatedGoogleHTTP) Exchange(ctx context.Context, _ googleTokenRequest) (googleToken, error) {
	select {
	case http.entered <- struct{}{}:
	case <-ctx.Done():
		return googleToken{}, ctx.Err()
	}
	select {
	case <-http.release:
		return setupGoogleToken(), nil
	case <-ctx.Done():
		return googleToken{}, ctx.Err()
	}
}

func (*gatedGoogleHTTP) Profile(context.Context, string) (googleProfile, error) {
	return googleProfile{emailAddress: "user@example.test"}, nil
}

func (http *gatedGoogleHTTP) waitForExchange(t *testing.T) {
	t.Helper()
	select {
	case <-http.entered:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("provision did not reach concurrent Google exchange")
	}
}

func (http *gatedGoogleHTTP) unblock() { http.closeOne.Do(func() { close(http.release) }) }

func setupGoogleToken() googleToken {
	return googleToken{accessToken: "synthetic-access-token-marker", refreshToken: "synthetic-refresh-token-marker", tokenType: "Bearer", expiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), scope: gmailMailScope}
}

func setupForProvision(t *testing.T, repository *recordingSetupRepository, store *setupSecretStore, catalog MailboxCatalog) *Setup {
	return setupForProvisionWithReconfigurer(t, repository, store, catalog, nil)
}

func setupForProvisionWithReconfigurer(t *testing.T, repository *recordingSetupRepository, store *setupSecretStore, catalog MailboxCatalog, reconfigurer GoogleRuntimeReconfigurer) *Setup {
	t.Helper()
	if reconfigurer == nil {
		reconfigurer = noopGoogleSetupReconfigurer{}
	}
	setup, err := NewSetup(SetupDependencies{Google: GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}, HTTP: setupGoogleHTTP{token: setupTokenResponse{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", TokenType: "Bearer", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Scope: gmailMailScope}, profile: setupProfileResponse{EmailAddress: "user@example.test"}}, Secrets: store, Repository: repository, Reconfigurer: reconfigurer, Discover: func(context.Context, identity.AccountID, string, googleCredential) (MailboxCatalog, error) {
		return catalog, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return setup
}

func setupWithGoogleHTTP(t *testing.T, http GoogleHTTP, repository *recordingSetupRepository, store *setupSecretStore, reconfigurer GoogleRuntimeReconfigurer) *Setup {
	t.Helper()
	setup, err := NewSetup(SetupDependencies{Google: GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}, HTTP: http, Secrets: store, Repository: repository, Reconfigurer: reconfigurer, Discover: func(context.Context, identity.AccountID, string, googleCredential) (MailboxCatalog, error) {
		return MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox}}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return setup
}
func setupFullCatalog() MailboxCatalog {
	return MailboxCatalog{Mailboxes: []ProviderMailboxDescriptor{
		{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: SpecialUseInbox},
		{ID: "[Gmail]/Sent Mail", DisplayName: "Sent", Selectable: true, SpecialUse: SpecialUseSent},
		{ID: "[Gmail]/Drafts", DisplayName: "Drafts", Selectable: true, SpecialUse: SpecialUseDrafts},
		{ID: "[Gmail]/Trash", DisplayName: "Trash", Selectable: true, SpecialUse: SpecialUseTrash},
		{ID: "[Gmail]/Spam", DisplayName: "Junk", Selectable: true, SpecialUse: SpecialUseJunk},
		{ID: "[Gmail]/Archive", DisplayName: "Archive", Selectable: true, SpecialUse: SpecialUseArchive},
		{ID: "[Gmail]/All Mail", DisplayName: "All Mail", Selectable: true, SpecialUse: SpecialUseAll},
		{ID: "Projects", DisplayName: "Projects", Selectable: true, SpecialUse: SpecialUseNone},
		{ID: "Receipts", DisplayName: "Receipts", Selectable: true, SpecialUse: SpecialUseNone},
	}}
}
func safeGoogleDiscovery(values []PendingGoogleMailbox) []GoogleDiscoveredMailbox {
	result := make([]GoogleDiscoveredMailbox, len(values))
	for index, value := range values {
		role := string(value.Role)
		if value.Role == SpecialUseNone {
			role = "other"
		}
		result[index] = GoogleDiscoveredMailbox{DisplayName: value.DisplayName, Handle: value.Handle, Role: role}
	}
	return result
}
func setupGoogleRequest() GoogleAuthorizationCode {
	return GoogleAuthorizationCode{AuthorizationCode: "synthetic-authorization-code", ClientID: "client.apps.googleusercontent.com", CodeVerifier: strings.Repeat("a", 64), RedirectURI: "https://node.example.test/oauth/google"}
}
func setupAccount(t *testing.T, raw string) identity.AccountID {
	t.Helper()
	account, err := identity.ParseAccountID(raw)
	if err != nil {
		t.Fatal(err)
	}
	return account
}
func setupLogical(t *testing.T, value byte) identity.LogicalMailboxID {
	t.Helper()
	bytes := make([]byte, 32)
	bytes[0] = value
	logical, err := identity.NewLogicalMailboxID(bytes)
	if err != nil {
		t.Fatal(err)
	}
	return logical
}

// openProviderTestSession mirrors production's immutable opener selection
// without reintroducing a legacy environment-backed Gmail client identifier.
func openProviderTestSession(ctx context.Context, config SessionConfig, store host.SecretStore) (ProviderSession, error) {
	if config.Provider != ProviderGmail {
		return Open(ctx, config, store)
	}
	opener, err := NewOpener(GoogleOAuthRuntimeConfig{ClientID: "test-client.apps.googleusercontent.com"})
	if err != nil {
		return nil, err
	}
	return opener.Open(ctx, config, store)
}
