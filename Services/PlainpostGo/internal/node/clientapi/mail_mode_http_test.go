package clientapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestMailModeRoutesAreUnavailableWithoutCapabilityAndNotFoundOnlyForUnknownPaths(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t) // does not implement MailModeService
	for path, want := range map[string]int{"/v1/mail/capabilities": http.StatusServiceUnavailable, "/v1/mail/nope": http.StatusNotFound} {
		response := httptest.NewRecorder()
		authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != want {
			t.Fatalf("%s status = %d, want %d", path, response.Code, want)
		}
	}
}

// mailModeHTTPServiceSpy adds MailModeService to the closed legacy spy so the
// route matrix can be exercised without a repository.
type mailModeHTTPServiceSpy struct {
	*clientAPIHTTPServiceSpy
	calls           map[string]int
	accountSnapshot AccountSnapshotRequest
	allDeltas       DeltaRequest
	accountsErr     error
}

func newMailModeHTTPServiceSpy(t *testing.T) *mailModeHTTPServiceSpy {
	return &mailModeHTTPServiceSpy{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t), calls: map[string]int{}}
}

func (spy *mailModeHTTPServiceSpy) MailCapabilities(context.Context, sessionauth.Principal) (MailCapabilities, error) {
	spy.calls["capabilities"]++
	return MailCapabilities{MultiAccount: true}, nil
}
func (spy *mailModeHTTPServiceSpy) MailAccounts(context.Context, sessionauth.Principal) (MailAccountsResult, error) {
	spy.calls["accounts"]++
	return MailAccountsResult{Accounts: []MailAccount{}, PrimaryState: MailPrimaryNone}, spy.accountsErr
}
func (spy *mailModeHTTPServiceSpy) ImportGoogleToken(context.Context, sessionauth.Principal, GoogleTokenImportRequest) (ProviderImportResult, error) {
	spy.calls["google"]++
	return ProviderImportResult{}, serviceProblem(ProblemUnavailable)
}
func (spy *mailModeHTTPServiceSpy) GoogleProviderCapabilities(context.Context, sessionauth.Principal) (GoogleProviderCapabilities, error) {
	spy.calls["googleCapabilities"]++
	return GoogleProviderCapabilities{}, nil
}
func (spy *mailModeHTTPServiceSpy) AuthorizeGoogleProvider(context.Context, sessionauth.Principal, GoogleAuthorizeRequest) (ProviderImportResult, error) {
	spy.calls["googleAuthorize"]++
	return ProviderImportResult{}, serviceProblem(ProblemUnavailable)
}
func (spy *mailModeHTTPServiceSpy) MicrosoftProviderCapabilities(context.Context, sessionauth.Principal) (MicrosoftProviderCapabilities, error) {
	spy.calls["microsoftCapabilities"]++
	return MicrosoftProviderCapabilities{Scopes: provider.MicrosoftConsentScopes()}, nil
}
func (spy *mailModeHTTPServiceSpy) AuthorizeMicrosoftProvider(context.Context, sessionauth.Principal, MicrosoftAuthorizeRequest) (ProviderImportResult, error) {
	spy.calls["microsoftAuthorize"]++
	return ProviderImportResult{}, serviceProblem(ProblemUnavailable)
}
func (spy *mailModeHTTPServiceSpy) ImportIMAPProvider(context.Context, sessionauth.Principal, IMAPProviderImportRequest) (ProviderImportResult, error) {
	spy.calls["imap"]++
	return ProviderImportResult{}, serviceProblem(ProblemUnavailable)
}
func (spy *mailModeHTTPServiceSpy) RemoveProvider(context.Context, sessionauth.Principal, ProviderRemoveRequest) (ProviderRemoveResult, error) {
	spy.calls["remove"]++
	return ProviderRemoveResult{}, serviceProblem(ProblemUnavailable)
}
func (spy *mailModeHTTPServiceSpy) MirrorCoordinates(context.Context, sessionauth.Principal, MirrorCoordinatesRequest) (MirrorCoordinatesResult, error) {
	spy.calls["coordinates"]++
	return MirrorCoordinatesResult{}, serviceProblem(ProblemUnavailable)
}
func (spy *mailModeHTTPServiceSpy) AccountSnapshot(_ context.Context, _ sessionauth.Principal, request AccountSnapshotRequest) (SnapshotPage, error) {
	spy.calls["snapshot"]++
	spy.accountSnapshot = request
	return SnapshotPage{Messages: []Message{}, Revision: "3"}, nil
}
func (spy *mailModeHTTPServiceSpy) AllAccountDeltas(_ context.Context, _ sessionauth.Principal, request DeltaRequest) (MailDeltaPage, error) {
	spy.calls["deltas"]++
	spy.allDeltas = request
	return MailDeltaPage{Changes: []Change{}, Revision: "3", WaitingAccounts: []identity.LogicalMailboxID{mailModeTestLogical(72)}}, nil
}

var _ MailModeService = (*mailModeHTTPServiceSpy)(nil)

func mailModeHTTPHandler(t *testing.T, service HTTPService, ready func(context.Context) error) http.Handler {
	t.Helper()
	return sessionauth.Middleware(clientAPIHTTPVerifier{principal: clientAPIHTTPPrincipal(t)}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: ready, MutationReady: clientAPIHTTPReady}))
}

func TestMailModeHTTPRoutesEnforceMethodBodyAdmissionAndCanonicalFamilies(t *testing.T) {
	logical := clientMailbox(t, 71)
	snapshotBody := mustEncodeClientAPIHTTP(t, EncodeAccountSnapshotRequestV1, AccountSnapshotRequest{Limit: 5, LogicalMailboxID: logical})
	deltaBody := mustEncodeClientAPIHTTP(t, EncodeDeltaRequestV1, DeltaRequest{Limit: 7})
	googleBody := mustEncodeClientAPIHTTP(t, EncodeGoogleTokenImportRequestV1, GoogleTokenImportRequest{ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: logical, RefreshToken: "synthetic-refresh-marker"})
	removeBody := mustEncodeClientAPIHTTP(t, EncodeProviderRemoveRequestV1, ProviderRemoveRequest{ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: logical})
	coordinatesBody := mustEncodeClientAPIHTTP(t, EncodeMirrorCoordinatesRequestV1, MirrorCoordinatesRequest{MessageIDs: []string{"m1"}})

	serve := func(service HTTPService, ready func(context.Context) error, method, path string, body []byte, contentType string) *httptest.ResponseRecorder {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		request := httptest.NewRequest(method, path, reader)
		if contentType != "" {
			request.Header.Set("Content-Type", contentType)
		}
		response := httptest.NewRecorder()
		mailModeHTTPHandler(t, service, ready).ServeHTTP(response, request)
		return response
	}

	spy := newMailModeHTTPServiceSpy(t)
	response := serve(spy, clientAPIHTTPReady, http.MethodGet, "/v1/mail/capabilities", nil, "")
	if response.Code != http.StatusOK {
		t.Fatalf("capabilities = %d %s", response.Code, response.Body.String())
	}
	if capabilities, err := DecodeMailCapabilitiesV1(response.Body.Bytes()); err != nil || !capabilities.MultiAccount {
		t.Fatalf("capabilities family = %#v, %v", capabilities, err)
	}
	if response := serve(spy, clientAPIHTTPReady, http.MethodGet, "/v1/mail/accounts", nil, ""); response.Code != http.StatusOK {
		t.Fatalf("accounts = %d", response.Code)
	} else if accounts, err := DecodeMailAccountsResultV1(response.Body.Bytes()); err != nil || len(accounts.Accounts) != 0 {
		t.Fatalf("accounts family = %#v, %v", accounts, err)
	}
	if response := serve(spy, clientAPIHTTPReady, http.MethodPost, "/v1/mail/snapshot", snapshotBody, "application/json"); response.Code != http.StatusOK || spy.accountSnapshot.LogicalMailboxID != logical || spy.accountSnapshot.Limit != 5 {
		t.Fatalf("account snapshot = %d request=%#v", response.Code, spy.accountSnapshot)
	}
	if response := serve(spy, clientAPIHTTPReady, http.MethodPost, "/v1/mail/deltas", deltaBody, "application/json"); response.Code != http.StatusOK || spy.allDeltas.Limit != 7 {
		t.Fatalf("all-account deltas = %d request=%#v", response.Code, spy.allDeltas)
	} else if page, err := DecodeMailDeltaPageV1(response.Body.Bytes()); err != nil || len(page.WaitingAccounts) != 1 {
		t.Fatalf("all-account delta family = %#v, %v", page, err)
	}
	for path, body := range map[string][]byte{"/v1/mail/providers/google/import": googleBody, "/v1/mail/providers/remove": removeBody, "/v1/mail/mirror/coordinates": coordinatesBody} {
		response := serve(spy, clientAPIHTTPReady, http.MethodPost, path, body, "application/json")
		assertClientAPIProblem(t, response, http.StatusServiceUnavailable, ProblemUnavailable)
		if strings.Contains(response.Body.String(), "synthetic-refresh-marker") {
			t.Fatalf("%s echoed a credential", path)
		}
	}
	if spy.calls["google"] != 1 || spy.calls["remove"] != 1 || spy.calls["coordinates"] != 1 {
		t.Fatalf("unserved routes did not reach the service once: %#v", spy.calls)
	}

	before := len(spy.calls)
	calls := spy.calls["capabilities"] + spy.calls["snapshot"]
	for _, test := range []struct {
		name, method, path, contentType string
		body                            []byte
		ready                           func(context.Context) error
		status                          int
	}{
		{name: "wrong method", method: http.MethodPost, path: "/v1/mail/capabilities", contentType: "application/json", body: []byte("{}"), ready: clientAPIHTTPReady, status: http.StatusMethodNotAllowed},
		{name: "get body", method: http.MethodGet, path: "/v1/mail/capabilities", body: []byte("x"), ready: clientAPIHTTPReady, status: http.StatusBadRequest},
		{name: "media type", method: http.MethodPost, path: "/v1/mail/snapshot", contentType: "text/plain", body: snapshotBody, ready: clientAPIHTTPReady, status: http.StatusUnsupportedMediaType},
		{name: "not admitted", method: http.MethodGet, path: "/v1/mail/capabilities", ready: func(context.Context) error { return errors.New("not ready") }, status: http.StatusServiceUnavailable},
		{name: "non-canonical", method: http.MethodPost, path: "/v1/mail/snapshot", contentType: "application/json", body: append([]byte(" "), snapshotBody...), ready: clientAPIHTTPReady, status: http.StatusBadRequest},
		{name: "legacy family on account route", method: http.MethodPost, path: "/v1/mail/snapshot", contentType: "application/json", body: mustEncodeClientAPIHTTP(t, EncodeSnapshotRequestV1, SnapshotRequest{Limit: 5}), ready: clientAPIHTTPReady, status: http.StatusBadRequest},
		{name: "unknown nested path", method: http.MethodGet, path: "/v1/mail/accounts/extra", ready: clientAPIHTTPReady, status: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := serve(spy, test.ready, test.method, test.path, test.body, test.contentType)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
		})
	}
	if len(spy.calls) != before || spy.calls["capabilities"]+spy.calls["snapshot"] != calls {
		t.Fatalf("rejected requests reached the service: %#v", spy.calls)
	}
	spy.accountsErr = serviceProblem(ProblemUnauthorized)
	assertClientAPIProblem(t, serve(spy, clientAPIHTTPReady, http.MethodGet, "/v1/mail/accounts", nil, ""), http.StatusForbidden, ProblemUnauthorized)
}

// fakeProviderImporter records what the service passes to the provider
// importer. It deliberately copies secrets into exported test-only fields so
// the translation can be asserted.
type fakeProviderImporter struct {
	google                 bool
	googleRequest          provider.GoogleTokenImport
	googleToken            string
	imapRequest            provider.IMAPImport
	imapPassword           string
	removeLogical          identity.LogicalMailboxID
	removeIdentity         string
	outcome                provider.ImportOutcome
	removed                bool
	err                    error
	googleCalls, imapCalls int
	authorize              bool
	authorizeRequest       provider.GoogleAuthorizationImport
	authorizeCode          string
	authorizeVerifier      string
	authorizeCalls         int
	gmailPasswordRequest   provider.GmailPasswordImport
	gmailPassword          string
	gmailPasswordCalls     int
	microsoft              bool
	microsoftRequest       provider.MicrosoftAuthorizationImport
	microsoftCode          string
	microsoftCalls         int
	microsoftImporter      provider.CredentialImporter
}

func (importer *fakeProviderImporter) ImportMicrosoftAuthorization(ctx context.Context, _ identity.AccountID, request provider.MicrosoftAuthorizationImport) (provider.ImportOutcome, error) {
	importer.microsoftCalls++
	importer.microsoftImporter = provider.CredentialImporterFrom(ctx)
	importer.microsoftRequest, importer.microsoftCode = request, string(request.Code)
	return importer.outcome, importer.err
}
func (importer *fakeProviderImporter) MicrosoftAuthorizeConfigured() bool { return importer.microsoft }
func (importer *fakeProviderImporter) MicrosoftClientID() string {
	if importer.microsoft {
		return microsoftRouteClient
	}
	return ""
}

func (importer *fakeProviderImporter) ImportGoogleAuthorization(_ context.Context, _ identity.AccountID, request provider.GoogleAuthorizationImport) (provider.ImportOutcome, error) {
	importer.authorizeCalls++
	importer.authorizeRequest, importer.authorizeCode, importer.authorizeVerifier = request, string(request.Code), string(request.Verifier)
	return importer.outcome, importer.err
}
func (importer *fakeProviderImporter) GoogleAuthorizeConfigured() bool { return importer.authorize }

func (importer *fakeProviderImporter) ImportGoogleToken(_ context.Context, _ identity.AccountID, request provider.GoogleTokenImport) (provider.ImportOutcome, error) {
	importer.googleCalls++
	importer.googleRequest, importer.googleToken = request, string(request.RefreshToken)
	return importer.outcome, importer.err
}
func (importer *fakeProviderImporter) ImportIMAP(_ context.Context, _ identity.AccountID, request provider.IMAPImport) (provider.ImportOutcome, error) {
	importer.imapCalls++
	importer.imapRequest, importer.imapPassword = request, string(request.Password)
	return importer.outcome, importer.err
}
func (importer *fakeProviderImporter) Remove(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string) (bool, error) {
	importer.removeLogical, importer.removeIdentity = logical, providerIdentity
	return importer.removed, importer.err
}
func (importer *fakeProviderImporter) GoogleImportConfigured() bool { return importer.google }

func TestMailModeProviderRoutesImportReplaceAndRemoveThroughImporter(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	logical := clientMailbox(t, 73)
	archive := "Archive"
	importer := &fakeProviderImporter{google: true, outcome: provider.ImportOutcome{State: "created", ProviderIdentity: "ada@example.test", Mailboxes: []provider.GoogleDiscoveredMailbox{{DisplayName: "Inbox", Handle: strings.Repeat("A", 43), Role: "inbox"}}}}
	service := &Service{providerImport: importer}
	serve := func(method, path string, body []byte) *httptest.ResponseRecorder {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		request := httptest.NewRequest(method, path, reader)
		if body != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		mailModeHTTPHandler(t, service, clientAPIHTTPReady).ServeHTTP(response, request)
		return response
	}

	response := serve(http.MethodGet, "/v1/mail/capabilities", nil)
	if capabilities, err := DecodeMailCapabilitiesV1(response.Body.Bytes()); err != nil || !capabilities.GoogleImport || !capabilities.IMAPImport || !capabilities.MultiAccount || capabilities.MirrorCoordinates {
		t.Fatalf("capabilities = %#v, %v", capabilities, err)
	}
	importer.google = false
	if capabilities, err := DecodeMailCapabilitiesV1(serve(http.MethodGet, "/v1/mail/capabilities", nil).Body.Bytes()); err != nil || capabilities.GoogleImport || !capabilities.IMAPImport {
		t.Fatalf("capabilities without Desktop client = %#v, %v", capabilities, err)
	}

	googleBody := mustEncodeClientAPIHTTP(t, EncodeGoogleTokenImportRequestV1, GoogleTokenImportRequest{ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: logical, RefreshToken: "1//synthetic-refresh-marker"})
	response = serve(http.MethodPost, "/v1/mail/providers/google/import", googleBody)
	result, err := DecodeProviderImportResultV1(response.Body.Bytes())
	if response.Code != http.StatusOK || err != nil || result.State != ProviderImportCreated || result.LogicalMailboxID != logical || len(result.Assignments) != 1 || *result.Assignments[0].LogicalMailboxID != logical {
		t.Fatalf("google import = %d %#v %v", response.Code, result, err)
	}
	if importer.googleToken != "1//synthetic-refresh-marker" || importer.googleRequest.ExpectedIdentity != "ada@example.test" || importer.googleRequest.Logical != logical {
		t.Fatalf("importer received %v", importer.googleRequest)
	}

	imapBody := mustEncodeClientAPIHTTP(t, EncodeIMAPProviderImportRequestV1, IMAPProviderImportRequest{
		ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: logical, Username: "ada-login", Password: "synthetic-password-marker",
		IMAP: MailEndpoint{Host: "imap.example.test", Port: 993, Security: "implicit_tls"}, SMTP: MailEndpoint{Host: "smtp.example.test", Port: 587, Security: "starttls"},
		Roles: MailboxRolePaths{Archive: &archive, Drafts: "Drafts", Inbox: "INBOX", Sent: "Sent Items", Trash: "Deleted Items"},
	})
	importer.outcome.State = "replaced"
	response = serve(http.MethodPost, "/v1/mail/providers/imap/import", imapBody)
	if result, err := DecodeProviderImportResultV1(response.Body.Bytes()); response.Code != http.StatusOK || err != nil || result.State != ProviderImportReplaced {
		t.Fatalf("imap import = %d %#v %v", response.Code, result, err)
	}
	request := importer.imapRequest
	profile := request.Profile
	if importer.imapPassword != "synthetic-password-marker" || request.Username != "ada-login" || request.ExpectedIdentity != "ada@example.test" || profile.ProviderIdentity != "ada@example.test" ||
		profile.IMAP != (provider.Endpoint{Host: "imap.example.test", Port: 993, Security: provider.TransportImplicitTLS}) || profile.SMTP != (provider.Endpoint{Host: "smtp.example.test", Port: 587, Security: provider.TransportSTARTTLS}) ||
		profile.Authentication != provider.AuthenticationPassword || profile.SentPolicy != provider.SentAppendRequired || profile.Overrides != (provider.MailboxOverrides{SentID: "Sent Items", TrashID: "Deleted Items"}) ||
		len(request.Roles) != 5 || request.Roles[provider.SpecialUseArchive] != "Archive" || request.Roles[provider.SpecialUseInbox] != "INBOX" {
		t.Fatalf("IMAP translation = %v roles=%v", request, request.Roles)
	}

	removeBody := mustEncodeClientAPIHTTP(t, EncodeProviderRemoveRequestV1, ProviderRemoveRequest{ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: logical})
	for removed, want := range map[bool]string{true: "removed", false: "absent"} {
		importer.removed = removed
		response := serve(http.MethodPost, "/v1/mail/providers/remove", removeBody)
		if result, err := DecodeProviderRemoveResultV1(response.Body.Bytes()); response.Code != http.StatusOK || err != nil || result.State != want || result.LogicalMailboxID != logical || importer.removeIdentity != "ada@example.test" || importer.removeLogical != logical {
			t.Fatalf("remove(%v) = %d %#v %v", removed, response.Code, result, err)
		}
	}

	for _, test := range []struct {
		err      error
		status   int
		category NodeSyncProblem
	}{
		{err: provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil), status: http.StatusForbidden, category: ProblemUnauthorized},
		{err: provider.NewError(provider.TagConflict, provider.RetryNever, 0, nil), status: http.StatusConflict, category: ProblemConflict},
		{err: provider.NewError(provider.TagUnavailable, provider.RetryNever, 0, context.Canceled), status: http.StatusServiceUnavailable, category: ProblemUnavailable},
	} {
		importer.err = test.err
		for path, body := range map[string][]byte{"/v1/mail/providers/google/import": googleBody, "/v1/mail/providers/imap/import": imapBody, "/v1/mail/providers/remove": removeBody} {
			response := serve(http.MethodPost, path, body)
			// An import names why the provider refused; a removal never
			// reaches the provider. The Google import says the Node lacks its
			// Desktop client (turned off above) when it is unavailable.
			var reason ProblemReason
			switch {
			case path == "/v1/mail/providers/remove":
			case test.category == ProblemUnauthorized:
				reason = ReasonProviderAuthentication
			case test.category == ProblemUnavailable && path == "/v1/mail/providers/google/import":
				reason = ReasonNodeMisconfigured
			}
			assertClientAPIProblemBecause(t, response, test.status, test.category, reason)
		}
	}
	for _, secret := range []string{"synthetic-refresh-marker", "synthetic-password-marker", "ada@example.test", "imap.example.test", "Deleted Items"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log leaked %q: %s", secret, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "route=google_import") || !strings.Contains(logs.String(), "category=unauthorized") {
		t.Fatalf("provider routes did not log their fixed vocabulary: %s", logs.String())
	}

	// Without an assembled importer every provider route is unavailable.
	service.providerImport = nil
	if capabilities, err := DecodeMailCapabilitiesV1(serve(http.MethodGet, "/v1/mail/capabilities", nil).Body.Bytes()); err != nil || capabilities.GoogleImport || capabilities.IMAPImport {
		t.Fatalf("capabilities without importer = %#v, %v", capabilities, err)
	}
	for path, body := range map[string][]byte{"/v1/mail/providers/google/import": googleBody, "/v1/mail/providers/imap/import": imapBody, "/v1/mail/providers/remove": removeBody} {
		assertClientAPIProblem(t, serve(http.MethodPost, path, body), http.StatusServiceUnavailable, ProblemUnavailable)
	}
}

// mirrorCoordinateReaderStub serves rows only for its own account, like the
// account-scoped repository read.
type mirrorCoordinateReaderStub struct {
	account   identity.AccountID
	rows      map[mail.MessageID]postgres.MirrorCoordinateRow
	err       error
	calls     int
	requested []mail.MessageID
}

func (stub *mirrorCoordinateReaderStub) MirrorCoordinates(_ context.Context, account identity.AccountID, ids []mail.MessageID) ([]postgres.MirrorCoordinateRow, error) {
	stub.calls++
	stub.requested = append([]mail.MessageID(nil), ids...)
	if stub.err != nil {
		return nil, stub.err
	}
	var result []postgres.MirrorCoordinateRow
	if account != stub.account {
		return result, nil
	}
	for _, id := range ids {
		if row, ok := stub.rows[id]; ok {
			result = append(result, row)
		}
	}
	return result, nil
}

func TestMailModeMirrorCoordinatesRouteServesTheAccountsCoordinatesWithinBounds(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	principal := clientAPIHTTPPrincipal(t)
	primary, secondary := clientMailbox(t, 81), clientMailbox(t, 82)
	stub := &mirrorCoordinateReaderStub{account: principal.AccountID, rows: map[mail.MessageID]postgres.MirrorCoordinateRow{
		"m1": {MessageID: "m1", RFCMessageID: "<m1@example.test>", Memberships: []postgres.MirrorMembershipRow{
			{LogicalMailbox: primary, MailboxPath: "INBOX", UIDValidity: 7, UID: 42, Flags: []mail.MessageFlag{mail.FlagSeen, mail.FlagFlagged}},
			{LogicalMailbox: secondary, MailboxPath: "Entwürfe", UIDValidity: 4294967295, UID: 1},
		}},
		"m2": {MessageID: "m2", Memberships: []postgres.MirrorMembershipRow{{LogicalMailbox: primary, MailboxPath: "[Gmail]/All Mail", UIDValidity: 3, UID: 9}}},
	}}
	service := &Service{coordinates: stub}
	serve := func(method string, body []byte) *httptest.ResponseRecorder {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		request := httptest.NewRequest(method, "/v1/mail/mirror/coordinates", reader)
		if body != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		mailModeHTTPHandler(t, service, clientAPIHTTPReady).ServeHTTP(response, request)
		return response
	}
	encodeIDs := func(ids ...string) []byte {
		return mustEncodeClientAPIHTTP(t, EncodeMirrorCoordinatesRequestV1, MirrorCoordinatesRequest{MessageIDs: ids})
	}

	capabilitiesResponse := httptest.NewRecorder()
	mailModeHTTPHandler(t, service, clientAPIHTTPReady).ServeHTTP(capabilitiesResponse, httptest.NewRequest(http.MethodGet, "/v1/mail/capabilities", nil))
	if capabilities, err := DecodeMailCapabilitiesV1(capabilitiesResponse.Body.Bytes()); err != nil || !capabilities.MirrorCoordinates || !capabilities.MultiAccount {
		t.Fatalf("capabilities with an assembled coordinate reader = %#v, %v", capabilities, err)
	}
	calls := stub.calls

	response := serve(http.MethodPost, encodeIDs("m1", "m2", "missing"))
	result, err := DecodeMirrorCoordinatesResultV1(response.Body.Bytes())
	if response.Code != http.StatusOK || err != nil || len(result.Records) != 2 {
		t.Fatalf("coordinates = %d %s (%v)", response.Code, response.Body.String(), err)
	}
	first, second := result.Records[0], result.Records[1]
	if first.MessageID != "m1" || first.RFCMessageID == nil || *first.RFCMessageID != "<m1@example.test>" || len(first.Memberships) != 2 ||
		first.Memberships[0].LogicalMailboxID != primary || first.Memberships[0].MailboxPath != "INBOX" || first.Memberships[0].UIDValidity != 7 || first.Memberships[0].UID != 42 || strings.Join(first.Memberships[0].Flags, ",") != "flagged,seen" ||
		first.Memberships[1].MailboxPath != "Entwürfe" || first.Memberships[1].UIDValidity != 4294967295 || len(first.Memberships[1].Flags) != 0 {
		t.Fatalf("first record = %#v", first)
	}
	if second.MessageID != "m2" || second.RFCMessageID != nil || !strings.Contains(response.Body.String(), `"rfcMessageID":null`) {
		t.Fatalf("second record = %#v body=%s", second, response.Body.String())
	}
	if stub.calls != calls+1 || len(stub.requested) != 3 {
		t.Fatalf("reader calls=%d requested=%v", stub.calls, stub.requested)
	}

	// Another account's principal sees nothing and learns nothing.
	foreign := principal
	foreign.AccountID, err = identity.ParseAccountID("10000000-0000-4000-8000-000000000802")
	if err != nil {
		t.Fatal(err)
	}
	if foreignResult, err := service.MirrorCoordinates(context.Background(), foreign, MirrorCoordinatesRequest{MessageIDs: []string{"m1", "m2"}}); err != nil || len(foreignResult.Records) != 0 {
		t.Fatalf("foreign account coordinates = %#v, %v", foreignResult, err)
	}

	tooMany := make([]string, 201)
	for index := range tooMany {
		tooMany[index] = fmt.Sprintf("m%03d", index)
	}
	tooManyBody := []byte(`{"kind":"node-sync.mirror-coordinates-request.v1","messageIDs":["` + strings.Join(tooMany, `","`) + `"]}`)
	calls = stub.calls
	for _, test := range []struct {
		name, method string
		body         []byte
		status       int
	}{
		{name: "wrong method", method: http.MethodGet, status: http.StatusMethodNotAllowed},
		{name: "put", method: http.MethodPut, body: encodeIDs("m1"), status: http.StatusMethodNotAllowed},
		{name: "201 IDs", method: http.MethodPost, body: tooManyBody, status: http.StatusBadRequest},
		{name: "no IDs", method: http.MethodPost, body: []byte(`{"kind":"node-sync.mirror-coordinates-request.v1","messageIDs":[]}`), status: http.StatusBadRequest},
		{name: "unsorted", method: http.MethodPost, body: []byte(`{"kind":"node-sync.mirror-coordinates-request.v1","messageIDs":["m2","m1"]}`), status: http.StatusBadRequest},
		{name: "duplicate", method: http.MethodPost, body: []byte(`{"kind":"node-sync.mirror-coordinates-request.v1","messageIDs":["m1","m1"]}`), status: http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			if response := serve(test.method, test.body); response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
		})
	}
	if stub.calls != calls {
		t.Fatalf("rejected requests reached the coordinate reader: %d calls", stub.calls-calls)
	}
	if exactly200 := serve(http.MethodPost, encodeIDs(tooMany[:200]...)); exactly200.Code != http.StatusOK {
		t.Fatalf("200 IDs = %d %s", exactly200.Code, exactly200.Body.String())
	}

	// A result over the 1 MiB family cap is a conflict: the client halves the
	// batch. So is a store conflict, or two memberships at one mailbox path.
	large := map[mail.MessageID]postgres.MirrorCoordinateRow{}
	for _, id := range tooMany[:200] {
		row := postgres.MirrorCoordinateRow{MessageID: mail.MessageID(id)}
		for index := range 10 {
			row.Memberships = append(row.Memberships, postgres.MirrorMembershipRow{LogicalMailbox: primary, MailboxPath: fmt.Sprintf("%d%s", index, strings.Repeat("p", 500)), UIDValidity: 1, UID: 1})
		}
		large[row.MessageID] = row
	}
	stub.rows = large
	assertClientAPIProblem(t, serve(http.MethodPost, encodeIDs(tooMany[:200]...)), http.StatusConflict, ProblemConflict)
	if half := serve(http.MethodPost, encodeIDs(tooMany[:100]...)); half.Code != http.StatusOK || half.Body.Len() > maxCanonicalFamilyBytes {
		t.Fatalf("half batch = %d (%d bytes)", half.Code, half.Body.Len())
	}
	stub.rows = map[mail.MessageID]postgres.MirrorCoordinateRow{"m1": {MessageID: "m1", Memberships: []postgres.MirrorMembershipRow{
		{LogicalMailbox: primary, MailboxPath: "INBOX", UIDValidity: 7, UID: 1}, {LogicalMailbox: primary, MailboxPath: "INBOX", UIDValidity: 7, UID: 2},
	}}}
	assertClientAPIProblem(t, serve(http.MethodPost, encodeIDs("m1")), http.StatusConflict, ProblemConflict)
	stub.err = mail.ErrConflict
	assertClientAPIProblem(t, serve(http.MethodPost, encodeIDs("m1")), http.StatusConflict, ProblemConflict)
	stub.err = errors.New("database is down")
	assertClientAPIProblem(t, serve(http.MethodPost, encodeIDs("m1")), http.StatusServiceUnavailable, ProblemUnavailable)

	for _, private := range []string{"m1", "INBOX", "Entwürfe", "<m1@example.test>", "database is down", "ppppp"} {
		if strings.Contains(logs.String(), private) {
			t.Fatalf("log leaked %q: %s", private, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "route=mirror_coordinates") || !strings.Contains(logs.String(), "category=conflict") || !strings.Contains(logs.String(), "category=unavailable") {
		t.Fatalf("mirror route did not log its fixed vocabulary: %s", logs.String())
	}

	// Without an assembled reader the capability is off and the route is unavailable.
	service.coordinates = nil
	stub.err = nil
	assertClientAPIProblem(t, serve(http.MethodPost, encodeIDs("m1")), http.StatusServiceUnavailable, ProblemUnavailable)
	if capabilities, err := service.MailCapabilities(context.Background(), principal); err != nil || capabilities.MirrorCoordinates {
		t.Fatalf("capabilities without a coordinate reader = %#v, %v", capabilities, err)
	}
}

type rejectingHTTPVerifier struct{}

func (rejectingHTTPVerifier) Verify(*http.Request, []byte) (sessionauth.Principal, uint64, [32]byte, error) {
	return sessionauth.Principal{}, 0, [32]byte{}, errors.New("unsigned")
}

func TestMailModeGoogleAuthorizeRouteImportsWithTheNodesOwnAuthorization(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	logical := clientMailbox(t, 74)
	importer := &fakeProviderImporter{google: true, authorize: true, outcome: provider.ImportOutcome{State: "created", ProviderIdentity: "ada@example.test", Mailboxes: []provider.GoogleDiscoveredMailbox{{DisplayName: "Inbox", Handle: strings.Repeat("A", 43), Role: "inbox"}}}}
	service := &Service{providerImport: importer}
	// Each request gets a fresh sequence window: the test verifier signs every
	// request with sequence 1.
	serve := func(handler func() http.Handler, method, path string, body []byte) *httptest.ResponseRecorder {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		request := httptest.NewRequest(method, path, reader)
		if body != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		handler().ServeHTTP(response, request)
		return response
	}
	handler := func() http.Handler { return mailModeHTTPHandler(t, service, clientAPIHTTPReady) }

	// Capabilities: available only with the Node's Desktop client and secret.
	response := serve(handler, http.MethodGet, "/v1/mail/providers/google/capabilities", nil)
	capabilities, err := DecodeGoogleProviderCapabilitiesV1(response.Body.Bytes())
	if response.Code != http.StatusOK || err != nil || !capabilities.GoogleAuthorize || response.Body.String() != `{"googleAuthorize":true,"kind":"node-sync.google-provider-capabilities.v1"}` {
		t.Fatalf("google capabilities = %d %+v %v", response.Code, capabilities, err)
	}

	request := GoogleAuthorizeRequest{
		AuthorizationCode: "4/synthetic-code-marker", CodeVerifier: "verifier-marker-" + strings.Repeat("v", 30),
		ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: logical, RedirectURI: "http://127.0.0.1:49152/oauth/mail/google",
	}
	body := mustEncodeClientAPIHTTP(t, EncodeGoogleAuthorizeRequestV1, request)
	response = serve(handler, http.MethodPost, "/v1/mail/providers/google/authorize", body)
	result, err := DecodeProviderImportResultV1(response.Body.Bytes())
	if response.Code != http.StatusOK || err != nil || result.State != ProviderImportCreated || result.LogicalMailboxID != logical || result.ProviderIdentity != "ada@example.test" || len(result.Assignments) != 1 {
		t.Fatalf("google authorize = %d %s %v", response.Code, response.Body.String(), err)
	}
	got := importer.authorizeRequest
	if importer.authorizeCode != "4/synthetic-code-marker" || importer.authorizeVerifier != request.CodeVerifier || got.RedirectURI != request.RedirectURI || got.ExpectedIdentity != "ada@example.test" || got.Logical != logical {
		t.Fatalf("importer received %v", got)
	}
	for _, secret := range []string{"refresh", "synthetic-code-marker", "verifier-marker"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatalf("result carried %q: %s", secret, response.Body.String())
		}
	}

	// A non-loopback redirect never reaches the importer.
	calls := importer.authorizeCalls
	wire := strings.Replace(string(body), "http://127.0.0.1:49152/oauth/mail/google", "https://plainpost.example/oauth/google", 1)
	assertClientAPIProblem(t, serve(handler, http.MethodPost, "/v1/mail/providers/google/authorize", []byte(wire)), http.StatusBadRequest, ProblemInvalidRequest)
	if importer.authorizeCalls != calls {
		t.Fatal("a non-loopback redirect reached the importer")
	}

	// Google's refusals (spent or replayed code, missing scope, another
	// identity) are "sign in again"; an identity bound elsewhere conflicts.
	for _, test := range []struct {
		err      error
		status   int
		category NodeSyncProblem
		reason   ProblemReason
	}{
		{err: provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil), status: http.StatusForbidden, category: ProblemUnauthorized, reason: ReasonProviderAuthentication},
		{err: provider.NewError(provider.TagConflict, provider.RetryNever, 0, nil), status: http.StatusConflict, category: ProblemConflict},
		{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil), status: http.StatusServiceUnavailable, category: ProblemUnavailable},
		{err: &provider.ProviderError{Tag: provider.TagUnavailable, Detail: provider.DetailDNS}, status: http.StatusServiceUnavailable, category: ProblemUnavailable, reason: ReasonProviderDNS},
		{err: &provider.ProviderError{Tag: provider.TagUnavailable, Detail: provider.DetailNodeConfiguration}, status: http.StatusServiceUnavailable, category: ProblemUnavailable, reason: ReasonNodeMisconfigured},
	} {
		importer.err = test.err
		response := serve(handler, http.MethodPost, "/v1/mail/providers/google/authorize", body)
		assertClientAPIProblemBecause(t, response, test.status, test.category, test.reason)
		if strings.Contains(response.Body.String(), "synthetic-code-marker") || strings.Contains(response.Body.String(), "verifier-marker") {
			t.Fatalf("problem echoed a credential: %s", response.Body.String())
		}
	}
	importer.err = nil

	// Without the Desktop client and secret the capability is false and the
	// route is unavailable because the Node is not set up for it.
	importer.authorize = false
	importer.err = provider.NewError(provider.TagUnavailable, provider.RetryNever, 0, nil)
	if capabilities, err := DecodeGoogleProviderCapabilitiesV1(serve(handler, http.MethodGet, "/v1/mail/providers/google/capabilities", nil).Body.Bytes()); err != nil || capabilities.GoogleAuthorize {
		t.Fatalf("capabilities without Desktop client = %+v, %v", capabilities, err)
	}
	assertClientAPIProblemBecause(t, serve(handler, http.MethodPost, "/v1/mail/providers/google/authorize", body), http.StatusServiceUnavailable, ProblemUnavailable, ReasonNodeMisconfigured)
	service.providerImport = nil
	if capabilities, err := DecodeGoogleProviderCapabilitiesV1(serve(handler, http.MethodGet, "/v1/mail/providers/google/capabilities", nil).Body.Bytes()); err != nil || capabilities.GoogleAuthorize {
		t.Fatalf("capabilities without importer = %+v, %v", capabilities, err)
	}
	assertClientAPIProblem(t, serve(handler, http.MethodPost, "/v1/mail/providers/google/authorize", body), http.StatusServiceUnavailable, ProblemUnavailable)
	service.providerImport = importer

	// The route sits behind the signed device session like every /v1/mail route.
	calls = importer.authorizeCalls
	unsigned := func() http.Handler {
		return sessionauth.Middleware(rejectingHTTPVerifier{}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady}))
	}
	for _, call := range []struct {
		method, path string
		body         []byte
	}{{http.MethodPost, "/v1/mail/providers/google/authorize", body}, {http.MethodGet, "/v1/mail/providers/google/capabilities", nil}} {
		if response := serve(unsigned, call.method, call.path, call.body); response.Code != http.StatusUnauthorized {
			t.Fatalf("unsigned %s = %d", call.path, response.Code)
		}
	}
	if importer.authorizeCalls != calls {
		t.Fatal("an unsigned request reached the importer")
	}
	if response := serve(handler, http.MethodGet, "/v1/mail/providers/google/authorize", nil); response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET authorize = %d", response.Code)
	}

	for _, secret := range []string{"synthetic-code-marker", "verifier-marker", "ada@example.test", "49152"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log leaked %q: %s", secret, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "route=google_authorize") {
		t.Fatalf("authorize route did not log its fixed vocabulary: %s", logs.String())
	}
}

func (importer *fakeProviderImporter) ImportGmailAppPassword(_ context.Context, _ identity.AccountID, request provider.GmailPasswordImport) (provider.ImportOutcome, error) {
	importer.gmailPasswordCalls++
	importer.gmailPasswordRequest, importer.gmailPassword = request, string(request.Password)
	return importer.outcome, importer.err
}

func (spy *mailModeHTTPServiceSpy) ImportGmailAppPassword(context.Context, sessionauth.Principal, GmailPasswordImportRequest) (ProviderImportResult, error) {
	spy.calls["gmailPassword"]++
	return ProviderImportResult{}, serviceProblem(ProblemUnavailable)
}

func gmailPasswordImportBody(t *testing.T, logical identity.LogicalMailboxID, password string) []byte {
	t.Helper()
	return mustEncodeClientAPIHTTP(t, EncodeGmailPasswordImportRequestV1, GmailPasswordImportRequest{
		ExpectedProviderIdentity: "me@gmail.com", LogicalMailboxID: logical, Password: password,
		Roles: MailboxRolePaths{Drafts: "[Gmail]/Drafts", Inbox: "INBOX", Sent: "[Gmail]/Sent Mail", Trash: "[Gmail]/Trash"},
	})
}

// POST /v1/mail/providers/gmail/password-import is served on every Node: a
// hosted Node (Gmail OAuth off) takes Gmail only this way.
func TestGmailPasswordImportRouteServedOnHostedNode(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	p := clientAPIHTTPPrincipalForPolicy()
	logical := clientMailbox(t, 74)
	body := gmailPasswordImportBody(t, logical, "abcd abcd abcd abcd")
	for _, refuse := range []bool{true, false} {
		importer := &fakeProviderImporter{outcome: provider.ImportOutcome{State: "created", ProviderIdentity: "me@gmail.com", Mailboxes: []provider.GoogleDiscoveredMailbox{{DisplayName: "Inbox", Handle: strings.Repeat("A", 43), Role: "inbox"}}}}
		service := &Service{providerImport: importer, hosted: HostedPolicy{RefuseGmailOAuth: refuse}}
		handler := hostedHTTPHandler(p, service, HostedPolicy{RefuseGmailOAuth: refuse}, clientAPIHTTPReady)

		response := serveHosted(handler, http.MethodPost, "/v1/mail/providers/gmail/password-import", bytes.NewReader(body))
		result, err := DecodeProviderImportResultV1(response.Body.Bytes())
		if response.Code != http.StatusOK || err != nil || result.State != ProviderImportCreated || result.ProviderIdentity != "me@gmail.com" || result.LogicalMailboxID != logical {
			t.Fatalf("refuse=%v: password import = %d %s %v", refuse, response.Code, response.Body.String(), err)
		}
		request := importer.gmailPasswordRequest
		if importer.gmailPasswordCalls != 1 || importer.gmailPassword != "abcd abcd abcd abcd" || request.ExpectedIdentity != "me@gmail.com" || request.Logical != logical ||
			len(request.Roles) != 4 || request.Roles[provider.SpecialUseInbox] != "INBOX" || request.Roles[provider.SpecialUseSent] != "[Gmail]/Sent Mail" ||
			request.Roles[provider.SpecialUseDrafts] != "[Gmail]/Drafts" || request.Roles[provider.SpecialUseTrash] != "[Gmail]/Trash" {
			t.Fatalf("refuse=%v: importer received %v %v", refuse, request, request.Roles)
		}

		// Google's refusal of the password is provider_authentication.
		importer.err = provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil)
		response = serveHosted(handler, http.MethodPost, "/v1/mail/providers/gmail/password-import", bytes.NewReader(body))
		assertClientAPIProblemBecause(t, response, http.StatusForbidden, ProblemUnauthorized, ReasonProviderAuthentication)

		// The Gmail account is already on the Node with Google sign-in: a
		// conflict that says so. Any other conflict carries no reason.
		mismatch := provider.NewError(provider.TagConflict, provider.RetryNever, 0, nil)
		mismatch.Detail = provider.DetailSignInMismatch
		importer.err = mismatch
		response = serveHosted(handler, http.MethodPost, "/v1/mail/providers/gmail/password-import", bytes.NewReader(body))
		assertClientAPIProblemBecause(t, response, http.StatusConflict, ProblemConflict, ReasonProviderSignInMismatch)
		importer.err = provider.NewError(provider.TagConflict, provider.RetryNever, 0, nil)
		response = serveHosted(handler, http.MethodPost, "/v1/mail/providers/gmail/password-import", bytes.NewReader(body))
		assertClientAPIProblemBecause(t, response, http.StatusConflict, ProblemConflict, "")

		// Malformed bodies never reach the importer.
		importer.err = nil
		calls := importer.gmailPasswordCalls
		for _, malformed := range [][]byte{
			[]byte(strings.Replace(string(body), "abcd abcd abcd abcd", "short", 1)),
			[]byte(strings.Replace(string(body), "abcd abcd abcd abcd", "ABCDABCDABCDABCD", 1)),
			[]byte(strings.Replace(string(body), "abcd abcd abcd abcd", "abcdabcdabcdabcd1", 1)),
			[]byte(strings.Replace(string(body), `"kind":"node-sync.gmail-password-import-request.v1"`, `"kind":"node-sync.imap-provider-import-request.v1"`, 1)),
			[]byte("{}"),
		} {
			response := serveHosted(handler, http.MethodPost, "/v1/mail/providers/gmail/password-import", bytes.NewReader(malformed))
			assertClientAPIProblem(t, response, http.StatusBadRequest, ProblemInvalidRequest)
		}
		if importer.gmailPasswordCalls != calls {
			t.Fatalf("refuse=%v: a malformed request reached the importer", refuse)
		}
		if response := serveHosted(handler, http.MethodGet, "/v1/mail/providers/gmail/password-import", nil); response.Code != http.StatusMethodNotAllowed {
			t.Fatalf("refuse=%v: GET = %d", refuse, response.Code)
		}
	}
	for _, secret := range []string{"abcd abcd", "abcdabcd", "me@gmail.com"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log leaked %q: %s", secret, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "route=gmail_password_import") {
		t.Fatalf("the route did not log its fixed vocabulary: %s", logs.String())
	}
}

func TestGmailPasswordImportRequestCodecIsCanonicalAndRedacted(t *testing.T) {
	logical := mailModeTestLogical(7)
	request := GmailPasswordImportRequest{ExpectedProviderIdentity: "me@gmail.com", LogicalMailboxID: logical, Password: "abcdabcdabcdabcd",
		Roles: MailboxRolePaths{Drafts: "[Gmail]/Drafts", Inbox: "INBOX", Sent: "[Gmail]/Sent Mail", Trash: "[Gmail]/Trash"}}
	encoded, err := EncodeGmailPasswordImportRequestV1(request)
	want := `{"expectedProviderIdentity":"me@gmail.com","kind":"node-sync.gmail-password-import-request.v1","logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","password":"abcdabcdabcdabcd","roles":{"drafts":"[Gmail]/Drafts","inbox":"INBOX","sent":"[Gmail]/Sent Mail","trash":"[Gmail]/Trash"}}`
	if err != nil || string(encoded) != want {
		t.Fatalf("encoded=%s err=%v", encoded, err)
	}
	decoded, err := DecodeGmailPasswordImportRequestV1(encoded)
	if err != nil || decoded.Password != request.Password || decoded.ExpectedProviderIdentity != "me@gmail.com" || decoded.LogicalMailboxID != logical || decoded.Roles.Archive != nil {
		t.Fatalf("decoded=%v err=%v", decoded, err)
	}
	for _, password := range []string{"abcd abcd abcd abcd", " abcdabcdabcdabcd ", "a b c d a b c d a b c d a b c d"} {
		request.Password = password
		if _, err := EncodeGmailPasswordImportRequestV1(request); err != nil {
			t.Fatalf("password %q: %v", password, err)
		}
	}
	for _, password := range []string{"", "abcdabcdabcdabc", "abcdabcdabcdabcda", "ABCDABCDABCDABCD", "abcd-abcd-abcd-abcd", "abcd\tabcdabcdabcd", "abcdabcdabcdabcé"} {
		request.Password = password
		if _, err := EncodeGmailPasswordImportRequestV1(request); err == nil {
			t.Fatalf("password %q encoded", password)
		}
	}
	request.Password = "abcdabcdabcdabcd"
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("import", "gmail", request, "pointer", &request)
	texts := []string{logs.String()}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d", "%T"} {
		texts = append(texts, fmt.Sprintf(verb, request), fmt.Sprintf(verb, &request))
	}
	for _, text := range texts {
		if strings.Contains(text, "abcdabcd") || strings.Contains(text, "gmail.com") {
			t.Fatalf("formatted Gmail password request revealed a secret: %s", text)
		}
	}
	if GmailAppPasswordCapability != "gmail_app_password.v1" {
		t.Fatalf("capability = %q", GmailAppPasswordCapability)
	}
}

const microsoftRouteClient = "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21"

func TestCapabilitiesSayOffWithoutConfig(t *testing.T) {
	p := clientAPIHTTPPrincipalForPolicy()
	service := &Service{providerImport: &fakeProviderImporter{}}
	response := serveHosted(hostedHTTPHandler(p, service, HostedPolicy{}, clientAPIHTTPReady), http.MethodGet, "/v1/mail/providers/microsoft/capabilities", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("capabilities = %d %s", response.Code, response.Body.String())
	}
	want := `{"authorize":false,"kind":"node-sync.microsoft-provider-capabilities.v1","scopes":["https://graph.microsoft.com/Mail.Send","https://graph.microsoft.com/User.Read","https://outlook.office.com/IMAP.AccessAsUser.All","https://outlook.office.com/SMTP.Send","offline_access"]}`
	if got := response.Body.String(); got != want {
		t.Fatalf("off = %s\nwant %s", got, want)
	}
	// A hosted Node with Gmail OAuth off still offers Outlook.
	service = &Service{providerImport: &fakeProviderImporter{microsoft: true}, hosted: HostedPolicy{RefuseGmailOAuth: true}}
	response = serveHosted(hostedHTTPHandler(p, service, HostedPolicy{RefuseGmailOAuth: true}, clientAPIHTTPReady), http.MethodGet, "/v1/mail/providers/microsoft/capabilities", nil)
	decoded, err := DecodeMicrosoftProviderCapabilitiesV1(response.Body.Bytes())
	if response.Code != http.StatusOK || err != nil || !decoded.Authorize || decoded.ClientID != microsoftRouteClient {
		t.Fatalf("on = %d %s %v", response.Code, response.Body.String(), err)
	}
}

func TestMicrosoftAuthorizeRouteHandsTheCodeToTheImporter(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	p := clientAPIHTTPPrincipalForPolicy()
	logical := clientMailbox(t, 75)
	request := MicrosoftAuthorizeRequest{AuthorizationCode: "synthetic-code", CodeVerifier: strings.Repeat("v", 43), ExpectedProviderIdentity: "ada@contoso.example", LogicalMailboxID: logical, RedirectURI: "http://127.0.0.1:53682/oauth/mail/microsoft"}
	body, err := EncodeMicrosoftAuthorizeRequestV1(request)
	if err != nil {
		t.Fatal(err)
	}
	importer := &fakeProviderImporter{microsoft: true, outcome: provider.ImportOutcome{State: "created", ProviderIdentity: "ada@contoso.example", Mailboxes: []provider.GoogleDiscoveredMailbox{{DisplayName: "Inbox", Handle: strings.Repeat("A", 43), Role: "inbox"}}}}
	service := &Service{providerImport: importer, hosted: HostedPolicy{RefuseGmailOAuth: true}}
	handler := hostedHTTPHandler(p, service, HostedPolicy{RefuseGmailOAuth: true}, clientAPIHTTPReady)
	response := serveHosted(handler, http.MethodPost, "/v1/mail/providers/microsoft/authorize", bytes.NewReader(body))
	result, err := DecodeProviderImportResultV1(response.Body.Bytes())
	if response.Code != http.StatusOK || err != nil || result.State != ProviderImportCreated || result.LogicalMailboxID != logical {
		t.Fatalf("authorize = %d %s %v", response.Code, response.Body.String(), err)
	}
	if importer.microsoftCalls != 1 || importer.microsoftCode != "synthetic-code" || importer.microsoftRequest.ExpectedIdentity != "ada@contoso.example" || importer.microsoftRequest.RedirectURI != request.RedirectURI {
		t.Fatalf("importer received %d %q", importer.microsoftCalls, importer.microsoftCode)
	}

	mismatch := provider.NewError(provider.TagConflict, provider.RetryNever, 0, nil)
	mismatch.Detail = provider.DetailSignInMismatch
	importer.err = mismatch
	response = serveHosted(handler, http.MethodPost, "/v1/mail/providers/microsoft/authorize", bytes.NewReader(body))
	assertClientAPIProblemBecause(t, response, http.StatusConflict, ProblemConflict, ReasonProviderSignInMismatch)

	importer.err, importer.microsoft = provider.NewError(provider.TagUnavailable, provider.RetryNever, 0, nil), false
	response = serveHosted(handler, http.MethodPost, "/v1/mail/providers/microsoft/authorize", bytes.NewReader(body))
	assertClientAPIProblemBecause(t, response, http.StatusServiceUnavailable, ProblemUnavailable, ReasonNodeMisconfigured)

	// A Google loopback path, or any other redirect, is a bad request.
	for _, replace := range []string{"/oauth/mail/google", "/elsewhere"} {
		malformed := bytes.Replace(body, []byte("/oauth/mail/microsoft"), []byte(replace), 1)
		if response := serveHosted(handler, http.MethodPost, "/v1/mail/providers/microsoft/authorize", bytes.NewReader(malformed)); response.Code != http.StatusBadRequest {
			t.Fatalf("redirect %s = %d", replace, response.Code)
		}
	}
	if text := fmt.Sprintf("%v %+v %#v", request, request, request) + logs.String(); strings.Contains(text, "synthetic-code") || strings.Contains(text, "ada@contoso.example") {
		t.Fatalf("formatted or logged a secret: %s", text)
	}
}

func TestMicrosoftAuthorizeRequestAcceptsTheIPhoneRedirect(t *testing.T) {
	request := MicrosoftAuthorizeRequest{AuthorizationCode: "synthetic-code", CodeVerifier: strings.Repeat("v", 43), ExpectedProviderIdentity: "ada@contoso.example", LogicalMailboxID: clientMailbox(t, 76), RedirectURI: "msauth.com.marynavdovenko.plainpost.ios://auth"}
	body, err := EncodeMicrosoftAuthorizeRequestV1(request)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeMicrosoftAuthorizeRequestV1(body); err != nil || got.RedirectURI != request.RedirectURI {
		t.Fatalf("decode = %v, %v", got, err)
	}
}
