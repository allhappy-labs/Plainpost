package clientapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// readTrackingBody records whether a handler read the request body.
type readTrackingBody struct {
	reader io.Reader
	read   bool
}

func (b *readTrackingBody) Read(p []byte) (int, error) {
	b.read = true
	return b.reader.Read(p)
}

type gmailOAuthRoute struct {
	method, path string
	body         []byte
	reached      func(*mailModeHTTPServiceSpy) int
}

func gmailOAuthRoutesForTest(t *testing.T) []gmailOAuthRoute {
	t.Helper()
	logical := clientMailbox(t, 71)
	return []gmailOAuthRoute{
		{http.MethodPost, "/v1/providers/google", mustEncodeClientAPIHTTP(t, EncodeGoogleProvisionRequestV1, GoogleProvisionRequest{AuthorizationCode: "authorization-code-marker", ClientID: "client-id", CodeVerifier: strings.Repeat("a", 43), RedirectURI: "https://plainpost.example.test/oauth"}),
			func(spy *mailModeHTTPServiceSpy) int { return spy.googleCalls }},
		{http.MethodPost, "/v1/mail/providers/google/authorize", mustEncodeClientAPIHTTP(t, EncodeGoogleAuthorizeRequestV1, GoogleAuthorizeRequest{AuthorizationCode: "4/authorization-code-marker", CodeVerifier: strings.Repeat("v", 43), ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: logical, RedirectURI: "http://127.0.0.1:49152/oauth/mail/google"}),
			func(spy *mailModeHTTPServiceSpy) int { return spy.calls["googleAuthorize"] }},
		{http.MethodPost, "/v1/mail/providers/google/import", mustEncodeClientAPIHTTP(t, EncodeGoogleTokenImportRequestV1, GoogleTokenImportRequest{ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: logical, RefreshToken: "1//refresh-token-marker"}),
			func(spy *mailModeHTTPServiceSpy) int { return spy.calls["google"] }},
		{http.MethodGet, "/v1/mail/providers/google/capabilities", nil,
			func(spy *mailModeHTTPServiceSpy) int { return spy.calls["googleCapabilities"] }},
	}
}

// hostedHTTPHandler answers each request through a fresh session sequence
// window, so one handler serves several requests from the test verifier.
func hostedHTTPHandler(principal sessionauth.Principal, service HTTPService, hosted HostedPolicy, ready func(context.Context) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessionauth.Middleware(clientAPIHTTPVerifier{principal: principal}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: ready, MutationReady: clientAPIHTTPReady, Hosted: hosted})).ServeHTTP(w, r)
	})
}

func serveHosted(handler http.Handler, method, path string, body io.Reader) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, body)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestHostedNodeRefusesEveryGmailOAuthRoute(t *testing.T) {
	want, err := EncodeProblemV1(Problem{Category: ProblemInvalidRequest, Reason: ReasonProviderMethodUnavailable})
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range gmailOAuthRoutesForTest(t) {
		t.Run(route.path, func(t *testing.T) {
			spy := newMailModeHTTPServiceSpy(t)
			handler := hostedHTTPHandler(clientAPIHTTPPrincipal(t), spy, HostedPolicy{RefuseGmailOAuth: true}, clientAPIHTTPReady)
			var body io.Reader
			if route.body != nil {
				body = bytes.NewReader(route.body)
			}
			response := serveHosted(handler, route.method, route.path, body)
			assertClientAPIProblemBecause(t, response, http.StatusForbidden, ProblemInvalidRequest, ReasonProviderMethodUnavailable)
			if !bytes.Equal(response.Body.Bytes(), want) {
				t.Fatalf("body = %s, want %s", response.Body.Bytes(), want)
			}
			if route.reached(spy) != 0 {
				t.Fatal("a refused route reached the service")
			}

			// Behind the session middleware, the refusal never reads the body
			// that carries the code or token.
			if route.body != nil {
				tracked := &readTrackingBody{reader: bytes.NewReader(route.body)}
				request := httptest.NewRequest(route.method, route.path, tracked)
				request.Header.Set("Content-Type", "application/json")
				request = request.WithContext(sessionauth.WithPrincipalForTesting(request.Context(), clientAPIHTTPPrincipal(t)))
				direct := httptest.NewRecorder()
				newTestHTTPHandler(HTTPDependencies{Service: spy, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady, Hosted: HostedPolicy{RefuseGmailOAuth: true}}).ServeHTTP(direct, request)
				if direct.Code != http.StatusForbidden || tracked.read || route.reached(spy) != 0 {
					t.Fatalf("direct refusal = %d, body read %v", direct.Code, tracked.read)
				}
			}

			// The refusal comes after the method and admission checks.
			wrong := http.MethodGet
			if route.method == http.MethodGet {
				wrong = http.MethodPost
			}
			if response := serveHosted(handler, wrong, route.path, bytes.NewReader([]byte("{}"))); response.Code != http.StatusMethodNotAllowed {
				t.Fatalf("wrong method = %d", response.Code)
			}
			notReady := hostedHTTPHandler(clientAPIHTTPPrincipal(t), spy, HostedPolicy{RefuseGmailOAuth: true}, func(context.Context) error { return io.EOF })
			var again io.Reader
			if route.body != nil {
				again = bytes.NewReader(route.body)
			}
			assertClientAPIProblem(t, serveHosted(notReady, route.method, route.path, again), http.StatusServiceUnavailable, ProblemUnavailable)
		})
	}
}

func TestSelfHostedNodeServesGmailOAuthRoutesUnchanged(t *testing.T) {
	for _, route := range gmailOAuthRoutesForTest(t) {
		t.Run(route.path, func(t *testing.T) {
			spy := newMailModeHTTPServiceSpy(t)
			handler := hostedHTTPHandler(clientAPIHTTPPrincipal(t), spy, HostedPolicy{}, clientAPIHTTPReady)
			var body io.Reader
			if route.body != nil {
				body = bytes.NewReader(route.body)
			}
			response := serveHosted(handler, route.method, route.path, body)
			if route.reached(spy) != 1 {
				t.Fatalf("route did not reach the service: %d %s", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), string(ReasonProviderMethodUnavailable)) {
				t.Fatalf("self-hosted route refused: %s", response.Body.String())
			}
		})
	}
}

func TestHostedNodeStillServesIMAPImportAndCalendar(t *testing.T) {
	p := clientAPIHTTPPrincipalForPolicy()
	logical := clientMailbox(t, 73)
	archive := "Archive"
	imapBody := mustEncodeClientAPIHTTP(t, EncodeIMAPProviderImportRequestV1, IMAPProviderImportRequest{
		ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: logical, Username: "ada-login", Password: "synthetic-password-marker",
		IMAP: MailEndpoint{Host: "imap.example.test", Port: 993, Security: "implicit_tls"}, SMTP: MailEndpoint{Host: "smtp.example.test", Port: 587, Security: "starttls"},
		Roles: MailboxRolePaths{Archive: &archive, Drafts: "Drafts", Inbox: "INBOX", Sent: "Sent Items", Trash: "Deleted Items"},
	})
	for _, refuse := range []bool{true, false} {
		importer := &fakeProviderImporter{google: true}
		store := &invitationAPIStore{}
		runtime := NewCalendarRuntime(store, &store.calendarAPIStoreStub, &calendarSecretStub{}, CalendarOAuthConfig{ClientID: "calendar-client", ClientSecret: func() ([]byte, error) { return []byte("secret"), nil }, RefuseGmailScopes: refuse})
		assembleCalendarOwners(t, runtime, p.AccountID)
		service := calendarTestService()
		service.calendar = runtime
		service.providerImport = importer
		service.hosted = HostedPolicy{RefuseGmailOAuth: refuse}
		handler := hostedHTTPHandler(p, service, HostedPolicy{RefuseGmailOAuth: refuse}, clientAPIHTTPReady)

		serveHosted(handler, http.MethodPost, "/v1/mail/providers/imap/import", bytes.NewReader(imapBody))
		if importer.imapCalls != 1 {
			t.Fatalf("refuse=%v: IMAP import did not reach the importer", refuse)
		}
		response := serveHosted(handler, http.MethodGet, "/v1/calendar/capabilities", nil)
		if response.Code != http.StatusOK {
			t.Fatalf("refuse=%v: calendar capabilities = %d %s", refuse, response.Code, response.Body.String())
		}
		response = serveHosted(handler, http.MethodGet, "/v1/mail/capabilities", nil)
		capabilities, err := DecodeMailCapabilitiesV1(response.Body.Bytes())
		if err != nil || capabilities.GoogleImport == refuse || !capabilities.IMAPImport {
			t.Fatalf("refuse=%v: mail capabilities = %d %#v %v", refuse, response.Code, capabilities, err)
		}
	}
}

// A hosted Calendar setup whose Google grant carries a Gmail scope is refused
// with the Gmail OAuth problem and never stores the exchanged credential.
func TestHostedCalendarSetupWithGmailScopeIsRefused(t *testing.T) {
	p := clientAPIHTTPPrincipalForPolicy()
	google := &http.Client{Transport: calendarTokenTransport("https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/calendar.calendarlist.readonly https://mail.google.com/")}
	oauth := CalendarOAuthConfig{ClientID: "calendar-client", ClientSecret: func() ([]byte, error) { return []byte("secret"), nil }, RefuseGmailScopes: true}
	store := &calendarSetupStoreStub{}
	secret := &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}
	prepare := NewCalendarRuntimeWithNetwork(store, store, secret, oauth, CalendarNetwork{Google: google}).Prepare
	service := calendarTestService()
	service.calendar = completeCalendarOwners(&CalendarRuntime{Store: store, Setup: store, Secrets: secret, GoogleOAuth: oauth, Prepare: prepare})
	request := CalendarConnectionRequest{Command: CalendarConnectionCommand{OperationID: "hosted-gmail-scope", Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: strings.Repeat("x", 43), ClientID: "calendar-client", RedirectURI: testCalendarLoopbackRedirect}}}}
	body, err := encodeCalendarFamily("connection-command", request)
	if err != nil {
		t.Fatal(err)
	}
	response := serveHosted(hostedHTTPHandler(p, service, HostedPolicy{RefuseGmailOAuth: true}, clientAPIHTTPReady), http.MethodPost, "/v1/calendar/connections/configure", bytes.NewReader(body))
	// 400, not 403: the apps read a calendar 403 as expired authorization.
	if response.Code != http.StatusBadRequest || response.Body.String() != `{"category":"invalid_request","kind":"node-calendar.problem.v1"}` {
		t.Fatalf("configure = %d %s", response.Code, response.Body.String())
	}
	digestKey, err := secrets.NewAccountSecretRef(p.AccountID, secrets.SecretKindCalendarSetupDigestKey)
	if err != nil {
		t.Fatal(err)
	}
	for ref := range secret.values {
		if ref != digestKey {
			t.Fatalf("a refused grant left a secret: %#v", ref)
		}
	}
	if store.record.State != calendar.StepState("failed") {
		t.Fatalf("setup state = %q, want failed", store.record.State)
	}
}

// calendarTokenTransport answers the Google token exchange with scope and any
// Calendar API read with one primary calendar.
type calendarTokenTransport string

func (scope calendarTokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body := `{"items":[{"id":"ada@example.test","primary":true,"accessRole":"owner"}]}`
	if r.URL.Host == "oauth2.googleapis.com" {
		body = `{"access_token":"access","refresh_token":"refresh","expires_in":3600,"scope":"` + string(scope) + `"}`
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// Assigning mailboxes promotes a pending Gmail OAuth credential, so a hosted
// Node refuses the PUT (before decoding) and the service refuses it too; the
// read stays served.
func TestHostedNodeRefusesGmailMailboxAssignment(t *testing.T) {
	logical := clientMailbox(t, 74)
	body := mustEncodeClientAPIHTTP(t, EncodeMailboxAssignmentsRequestV1, MailboxAssignmentsRequest{Assignments: []MailboxAssignment{{LogicalMailboxID: logical, MailboxHandle: strings.Repeat("A", 43)}}})
	for _, refuse := range []bool{true, false} {
		spy := newMailModeHTTPServiceSpy(t)
		handler := hostedHTTPHandler(clientAPIHTTPPrincipal(t), spy, HostedPolicy{RefuseGmailOAuth: refuse}, clientAPIHTTPReady)
		request := httptest.NewRequest(http.MethodPut, "/v1/mailboxes/assignments", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if refuse {
			assertClientAPIProblemBecause(t, response, http.StatusForbidden, ProblemInvalidRequest, ReasonProviderMethodUnavailable)
			if spy.assignmentCalls != 0 {
				t.Fatal("a refused assignment reached the service")
			}
		} else if spy.assignmentCalls != 1 {
			t.Fatalf("self-hosted assignment did not reach the service: %d %s", response.Code, response.Body.String())
		}
		if response := serveHosted(handler, http.MethodGet, "/v1/mailboxes/assignments", nil); spy.assignmentReadCalls != 1 {
			t.Fatalf("refuse=%v: assignment read = %d", refuse, response.Code)
		}
	}
	google := &hostedGoogleSetupSpy{}
	service := &Service{google: google, hosted: HostedPolicy{RefuseGmailOAuth: true}}
	_, err := service.AssignMailbox(context.Background(), clientAPIHTTPPrincipal(t), MailboxAssignmentsRequest{Assignments: []MailboxAssignment{{LogicalMailboxID: logical, MailboxHandle: strings.Repeat("A", 43)}}})
	if ProblemCategory(err) != ProblemInvalidRequest || ProblemReasonOf(err) != ReasonProviderMethodUnavailable || google.assigns != 0 {
		t.Fatalf("hosted AssignMailbox = %v, assigns %d", err, google.assigns)
	}
}

type hostedGoogleSetupSpy struct {
	GoogleSetup
	assigns int
}

func (spy *hostedGoogleSetupSpy) AssignGoogleMailboxes(context.Context, identity.AccountID, []provider.GoogleMailboxAssignment) ([]provider.GoogleDiscoveredMailbox, error) {
	spy.assigns++
	return nil, nil
}

func hostedLifecycle(state tenant.Lifecycle, pausesAt, erasesAt *time.Time) func(context.Context) (HostedStatus, error) {
	return func(context.Context) (HostedStatus, error) {
		return HostedStatus{State: state, PausesAt: pausesAt, ErasesAt: erasesAt}, nil
	}
}

func TestStatusCarriesHostedOnlyInMultiMode(t *testing.T) {
	fixture := loadProtocolVectors(t)["statusResult"]
	decoded, err := DecodeStatusResultV1(fixture)
	if err != nil || decoded.Hosted != nil {
		t.Fatalf("fixture status = %#v, %v", decoded, err)
	}
	if encoded, err := EncodeStatusResultV1(decoded); err != nil || !bytes.Equal(encoded, fixture) {
		t.Fatalf("single-mode status bytes changed:\n%s\nwant\n%s (%v)", encoded, fixture, err)
	}
	principal := clientAPIHTTPPrincipalForPolicy()
	single, err := (&Service{status: &clientAPIStatusStub{head: 2}}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || single.Hosted != nil {
		t.Fatalf("single-mode status = %#v, %v; want no hosted", single, err)
	}
	singleBytes, err := EncodeStatusResultV1(single)
	if err != nil || bytes.Contains(singleBytes, []byte("hosted")) {
		t.Fatalf("single-mode wire = %s, %v", singleBytes, err)
	}

	erases := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	multi, err := (&Service{status: &clientAPIStatusStub{head: 2}, hosted: HostedPolicy{Lifecycle: hostedLifecycle(tenant.Paused, nil, &erases)}}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || multi.Hosted == nil || multi.Hosted.State != tenant.Paused {
		t.Fatalf("multi-mode status = %#v, %v", multi, err)
	}
	wire, err := EncodeStatusResultV1(multi)
	if err != nil || !bytes.Contains(wire, []byte(`"hosted":{"erasesAt":"2026-11-30T00:00:00Z","state":"paused"}`)) {
		t.Fatalf("multi-mode wire = %s, %v", wire, err)
	}
	again, err := DecodeStatusResultV1(wire)
	if err != nil || again.Hosted == nil || again.Hosted.State != tenant.Paused || again.Hosted.PausesAt != nil || again.Hosted.ErasesAt == nil || !again.Hosted.ErasesAt.Equal(erases) {
		t.Fatalf("decoded multi-mode status = %#v, %v", again, err)
	}
	// Both dates, and an active tenant.
	pauses := time.Date(2026, 11, 1, 12, 30, 0, 0, time.UTC)
	both, err := EncodeStatusResultV1(StatusResult{Revision: "2", State: "ready", Assignments: []DiscoveredMailbox{}, Hosted: &HostedStatus{State: tenant.Active, PausesAt: &pauses, ErasesAt: &erases}})
	if err != nil || !bytes.Contains(both, []byte(`"hosted":{"erasesAt":"2026-11-30T00:00:00Z","pausesAt":"2026-11-01T12:30:00Z","state":"active"}`)) {
		t.Fatalf("both dates = %s, %v", both, err)
	}
	// A device never sees "erasing": an erasing tenant reads as suspended.
	erasing, err := (&Service{status: &clientAPIStatusStub{head: 2}, hosted: HostedPolicy{Lifecycle: hostedLifecycle(tenant.Erasing, nil, nil)}}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || erasing.Hosted == nil || erasing.Hosted.State != tenant.Suspended {
		t.Fatalf("erasing status = %#v, %v", erasing.Hosted, err)
	}
	// A lifecycle that can't be read still answers, and says it couldn't: a device must not
	// take it for a Node that isn't hosted, or for a tenant that is no longer paused.
	unread, err := (&Service{status: &clientAPIStatusStub{head: 2}, hosted: HostedPolicy{Lifecycle: func(context.Context) (HostedStatus, error) { return HostedStatus{}, errors.New("directory down") }}}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || unread.Hosted == nil || unread.Hosted.State != hostedStateUnknown {
		t.Fatalf("unreadable lifecycle status = %#v, %v", unread, err)
	}
	unreadWire, err := EncodeStatusResultV1(unread)
	if err != nil || !bytes.Contains(unreadWire, []byte(`"hosted":{"state":"unknown"}`)) {
		t.Fatalf("unreadable lifecycle wire = %s, %v", unreadWire, err)
	}
	if decoded, err := DecodeStatusResultV1(unreadWire); err != nil || decoded.Hosted == nil || decoded.Hosted.State != hostedStateUnknown {
		t.Fatalf("decoded unreadable lifecycle = %#v, %v", decoded, err)
	}
	// So does a record status can't write.
	unwritable := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	refused, err := (&Service{status: &clientAPIStatusStub{head: 2}, hosted: HostedPolicy{Lifecycle: hostedLifecycle(tenant.Paused, nil, &unwritable)}}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || refused.Hosted == nil || refused.Hosted.State != hostedStateUnknown || refused.Hosted.ErasesAt != nil {
		t.Fatalf("unwritable lifecycle status = %#v, %v", refused.Hosted, err)
	}
	// The strict codec refuses what it can't write.
	for _, bad := range []HostedStatus{{State: tenant.Erasing}, {State: "closed"}, {State: tenant.Paused, PausesAt: &time.Time{}}} {
		if _, err := EncodeStatusResultV1(StatusResult{Revision: "2", State: "ready", Assignments: []DiscoveredMailbox{}, Hosted: &bad}); err == nil {
			t.Fatalf("EncodeStatusResultV1 accepted hosted %#v", bad)
		}
	}
	// A status with hosted and a missing rich key is still refused (partial).
	partial := bytes.Replace(wire, []byte(`"backup":"unknown",`), nil, 1)
	if _, err := DecodeStatusResultV1(partial); err == nil {
		t.Fatal("a partial status with hosted was accepted")
	}
	for _, bad := range []string{
		`"hosted":{"state":"erasing"}`,
		`"hosted":{"state":7}`,
		`"hosted":{"pausesAt":"2026-11-01T00:00:00.5Z","state":"paused"}`,
		`"hosted":{"extra":"1","state":"paused"}`,
		`"hosted":null`,
	} {
		raw := bytes.Replace(wire, []byte(`"hosted":{"erasesAt":"2026-11-30T00:00:00Z","state":"paused"}`), []byte(bad), 1)
		if _, err := DecodeStatusResultV1(raw); err == nil {
			t.Fatalf("DecodeStatusResultV1 accepted %s", bad)
		}
	}
}

// The reader vectors that carry "hosted" pin the strict Go codec's answer.
func TestStatusReaderVectorsMatchTheStrictCodec(t *testing.T) {
	var fixture struct {
		ReaderVectors []struct{ Name, Family, Expect, Wire string }
	}
	loadFixture(t, "protocol-v1.json", &fixture)
	seen := 0
	for _, vector := range fixture.ReaderVectors {
		if vector.Family != "statusResult" {
			continue
		}
		seen++
		decoded, err := DecodeStatusResultV1([]byte(vector.Wire))
		strict := err == nil
		if strict {
			encoded, encodeErr := EncodeStatusResultV1(decoded)
			strict = encodeErr == nil && string(encoded) == vector.Wire
		}
		if strict != (vector.Expect == "accept") {
			t.Fatalf("%s: strict round trip = %t (%v); want %s", vector.Name, strict, err, vector.Expect)
		}
	}
	if seen < 6 {
		t.Fatalf("status reader vectors = %d, want the hosted ones too", seen)
	}
}

func scheduledJobMutationBody(t *testing.T, variant OperationVariant) []byte {
	t.Helper()
	principal := clientAPIHTTPPrincipal(t)
	operation := signedScheduleOperation(t, principal)
	operation.Unsigned.Variant = variant
	canonical, err := EncodeOperationV2(operation)
	if err != nil {
		t.Fatal(err)
	}
	body, err := EncodeMutationRequestV1(MutationRequest{CanonicalOperation: canonical})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestPausedTenantRefusesSchedulingButNotCancel(t *testing.T) {
	schedule := scheduledJobMutationBody(t, OperationVariant{Kind: "schedule_job", JobID: "job-1", JobKind: "follow_up", DueAt: "2026-10-19T09:00:00Z", JobPayload: []byte(`{"thread_id":"t"}`)})
	update := scheduledJobMutationBody(t, OperationVariant{Kind: "update_scheduled_job", JobID: "job-1", DueAt: "2026-10-20T09:00:00Z"})
	cancel := scheduledJobMutationBody(t, OperationVariant{Kind: "cancel_scheduled_job", JobID: "job-1"})
	archive := scheduledJobMutationBody(t, OperationVariant{Kind: "archive", MessageIDs: []string{"message-001"}})
	for _, test := range []struct {
		lifecycle tenant.Lifecycle
		reason    ProblemReason
	}{{tenant.Paused, ReasonHostedPaused}, {tenant.Suspended, ReasonHostedSuspended}, {tenant.Erasing, ReasonHostedSuspended}} {
		t.Run(string(test.lifecycle), func(t *testing.T) {
			want, err := EncodeProblemV1(Problem{Category: ProblemUnavailable, Reason: test.reason})
			if err != nil {
				t.Fatal(err)
			}
			spy := newMailModeHTTPServiceSpy(t)
			handler := hostedHTTPHandler(clientAPIHTTPPrincipal(t), spy, HostedPolicy{Lifecycle: hostedLifecycle(test.lifecycle, nil, nil)}, clientAPIHTTPReady)
			for name, body := range map[string][]byte{"schedule_job": schedule, "update_scheduled_job": update} {
				response := serveHosted(handler, http.MethodPost, "/v1/mutations", bytes.NewReader(body))
				if response.Code != http.StatusServiceUnavailable || !bytes.Equal(response.Body.Bytes(), want) {
					t.Fatalf("%s while %s = %d %s; want 503 %s", name, test.lifecycle, response.Code, response.Body, want)
				}
			}
			if spy.mutationCalls != 0 {
				t.Fatalf("a refused scheduling operation reached the service %d times", spy.mutationCalls)
			}
			for name, body := range map[string][]byte{"cancel_scheduled_job": cancel, "archive": archive} {
				if response := serveHosted(handler, http.MethodPost, "/v1/mutations", bytes.NewReader(body)); response.Code != http.StatusOK {
					t.Fatalf("%s while %s = %d %s; want served", name, test.lifecycle, response.Code, response.Body)
				}
			}
			if spy.mutationCalls != 2 {
				t.Fatalf("cancel and a mail mutation reached the service %d times, want 2", spy.mutationCalls)
			}
		})
	}
	for name, policy := range map[string]HostedPolicy{"active": {Lifecycle: hostedLifecycle(tenant.Active, nil, nil)}, "single mode": {}} {
		spy := newMailModeHTTPServiceSpy(t)
		handler := hostedHTTPHandler(clientAPIHTTPPrincipal(t), spy, policy, clientAPIHTTPReady)
		for _, body := range [][]byte{schedule, update, cancel, archive} {
			if response := serveHosted(handler, http.MethodPost, "/v1/mutations", bytes.NewReader(body)); response.Code != http.StatusOK {
				t.Fatalf("%s: mutation = %d %s", name, response.Code, response.Body)
			}
		}
		if spy.mutationCalls != 4 {
			t.Fatalf("%s: %d mutations reached the service, want 4", name, spy.mutationCalls)
		}
	}
	// A lifecycle that can't be read refuses scheduling without a reason.
	spy := newMailModeHTTPServiceSpy(t)
	handler := hostedHTTPHandler(clientAPIHTTPPrincipal(t), spy, HostedPolicy{Lifecycle: func(context.Context) (HostedStatus, error) { return HostedStatus{}, errors.New("directory down") }}, clientAPIHTTPReady)
	if response := serveHosted(handler, http.MethodPost, "/v1/mutations", bytes.NewReader(schedule)); response.Code != http.StatusServiceUnavailable || response.Body.String() != `{"category":"unavailable","kind":"node-sync.problem.v1"}` || spy.mutationCalls != 0 {
		t.Fatalf("schedule with an unreadable lifecycle = %d %s (%d calls)", response.Code, response.Body, spy.mutationCalls)
	}
}

// A directory date with a fraction of a second is truncated, and a hosted
// state the wire can't carry says unknown: /v1/status never fails on it.
func TestStatusNeverFailsOnAHostedDate(t *testing.T) {
	principal := clientAPIHTTPPrincipalForPolicy()
	precise := time.Date(2026, 11, 30, 0, 0, 0, 123456000, time.FixedZone("CET", 3600))
	status, err := (&Service{status: &clientAPIStatusStub{head: 2}, hosted: HostedPolicy{Lifecycle: hostedLifecycle(tenant.Paused, &precise, &precise)}}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || status.Hosted == nil {
		t.Fatalf("status with a sub-second date = %#v, %v", status.Hosted, err)
	}
	wire, err := EncodeStatusResultV1(status)
	if err != nil || !bytes.Contains(wire, []byte(`"hosted":{"erasesAt":"2026-11-29T23:00:00Z","pausesAt":"2026-11-29T23:00:00Z","state":"paused"}`)) {
		t.Fatalf("wire = %s, %v", wire, err)
	}
	far := time.Date(12000, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, hosted := range map[string]HostedStatus{"year past 9999": {State: tenant.Paused, ErasesAt: &far}, "zero date": {State: tenant.Paused, PausesAt: &time.Time{}}, "unknown state": {State: "closing"}} {
		hosted := hosted
		status, err := (&Service{status: &clientAPIStatusStub{head: 2}, hosted: HostedPolicy{Lifecycle: func(context.Context) (HostedStatus, error) { return hosted, nil }}}).Status(context.Background(), principal, StatusRequest{})
		if err != nil || status.Hosted == nil || status.Hosted.State != hostedStateUnknown {
			t.Fatalf("%s: status = %#v, %v; want unknown", name, status.Hosted, err)
		}
		if _, err := EncodeStatusResultV1(status); err != nil {
			t.Fatalf("%s: encode = %v", name, err)
		}
	}
}

// installationOperationSpy counts the installation-wide operations that
// reach the service.
type installationOperationSpy struct {
	*mailModeHTTPServiceSpy
	erases, backups int
}

func (s *installationOperationSpy) Erase(ctx context.Context, p sessionauth.Principal, r EraseRequest) (EraseOperationResult, error) {
	s.erases++
	return s.mailModeHTTPServiceSpy.Erase(ctx, p, r)
}

func (s *installationOperationSpy) Backup(ctx context.Context, p sessionauth.Principal, r BackupRequest) (BackupOperationResult, error) {
	s.backups++
	return s.mailModeHTTPServiceSpy.Backup(ctx, p, r)
}

func testMultiModeRefusesInstallationOperation(t *testing.T, path string, body []byte, reached func(*installationOperationSpy) int) {
	t.Helper()
	want, err := EncodeProblemV1(Problem{Category: ProblemInvalidRequest, Reason: ReasonProviderMethodUnavailable})
	if err != nil {
		t.Fatal(err)
	}
	spy := &installationOperationSpy{mailModeHTTPServiceSpy: newMailModeHTTPServiceSpy(t)}
	// The operation is admin only: the hosted refusal is what an admin reads. A member is
	// refused by the policy point before it (authz_wiring_test.go).
	admin := clientAPIHTTPPrincipal(t)
	admin.Role = sessionauth.RoleAdmin
	member := serveHosted(hostedHTTPHandler(clientAPIHTTPPrincipal(t), spy, HostedPolicy{Multi: true}, clientAPIHTTPReady), http.MethodPost, path, bytes.NewReader(body))
	assertClientAPIProblem(t, member, http.StatusForbidden, ProblemUnauthorized)
	response := serveHosted(hostedHTTPHandler(admin, spy, HostedPolicy{Multi: true}, clientAPIHTTPReady), http.MethodPost, path, bytes.NewReader(body))
	assertClientAPIProblemBecause(t, response, http.StatusForbidden, ProblemInvalidRequest, ReasonProviderMethodUnavailable)
	if !bytes.Equal(response.Body.Bytes(), want) || reached(spy) != 0 {
		t.Fatalf("multi mode = %s, reached %d; want %s and 0", response.Body, reached(spy), want)
	}

	// Refused before decoding: a body that doesn't decode is still a 403, and
	// the body is never read.
	tracked := &readTrackingBody{reader: strings.NewReader("not json")}
	request := httptest.NewRequest(http.MethodPost, path, tracked)
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(sessionauth.WithPrincipalForTesting(request.Context(), admin))
	direct := httptest.NewRecorder()
	newTestHTTPHandler(HTTPDependencies{Service: spy, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady, Hosted: HostedPolicy{Multi: true}}).ServeHTTP(direct, request)
	if direct.Code != http.StatusForbidden || tracked.read || reached(spy) != 0 {
		t.Fatalf("direct refusal = %d, body read %v", direct.Code, tracked.read)
	}

	// The refusal follows the method and admission checks.
	if response := serveHosted(hostedHTTPHandler(admin, spy, HostedPolicy{Multi: true}, clientAPIHTTPReady), http.MethodGet, path, nil); response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("wrong method = %d", response.Code)
	}
	notReady := hostedHTTPHandler(admin, spy, HostedPolicy{Multi: true}, func(context.Context) error { return io.EOF })
	assertClientAPIProblem(t, serveHosted(notReady, http.MethodPost, path, bytes.NewReader(body)), http.StatusServiceUnavailable, ProblemUnavailable)

	// A single-mode Node is unchanged.
	single := serveHosted(hostedHTTPHandler(admin, spy, HostedPolicy{}, clientAPIHTTPReady), http.MethodPost, path, bytes.NewReader(body))
	if single.Code != http.StatusOK || reached(spy) != 1 {
		t.Fatalf("single mode = %d %s, reached %d; want served once", single.Code, single.Body, reached(spy))
	}
}

func TestMultiModeRefusesInstallationErase(t *testing.T) {
	body, err := EncodeEraseRequestV1(EraseRequest{Confirmation: EraseConfirmation})
	if err != nil {
		t.Fatal(err)
	}
	testMultiModeRefusesInstallationOperation(t, "/v1/operations/erase", body, func(s *installationOperationSpy) int { return s.erases })
}

func TestMultiModeRefusesInstallationBackup(t *testing.T) {
	body, err := EncodeBackupRequestV1(BackupRequest{})
	if err != nil {
		t.Fatal(err)
	}
	testMultiModeRefusesInstallationOperation(t, "/v1/operations/backup", body, func(s *installationOperationSpy) int { return s.backups })
}

// The tenant's credential policy (HostedPolicy.Credentials) reaches the
// Microsoft import, and the verified device is named as the importer, never
// a body field. The zero policy is every tenant's today: the signed-in
// account's own mailbox only.
func TestHostedCredentialPolicyReachesTheMicrosoftImport(t *testing.T) {
	p := clientAPIHTTPPrincipalForPolicy()
	body, err := EncodeMicrosoftAuthorizeRequestV1(MicrosoftAuthorizeRequest{AuthorizationCode: "synthetic-code", CodeVerifier: strings.Repeat("v", 43), ExpectedProviderIdentity: "support@contoso.example", LogicalMailboxID: clientMailbox(t, 77), RedirectURI: "http://127.0.0.1:53682/oauth/mail/microsoft"})
	if err != nil {
		t.Fatal(err)
	}
	for _, policy := range []provider.CredentialPolicy{{}, {SharedMailbox: true}} {
		importer := &fakeProviderImporter{microsoft: true, outcome: provider.ImportOutcome{State: "created", ProviderIdentity: "support@contoso.example", Mailboxes: []provider.GoogleDiscoveredMailbox{{DisplayName: "Inbox", Handle: strings.Repeat("A", 43), Role: "inbox"}}}}
		hosted := HostedPolicy{RefuseGmailOAuth: true, Credentials: policy}
		handler := hostedHTTPHandler(p, &Service{providerImport: importer, hosted: hosted}, hosted, clientAPIHTTPReady)
		if response := serveHosted(handler, http.MethodPost, "/v1/mail/providers/microsoft/authorize", bytes.NewReader(body)); response.Code != http.StatusOK {
			t.Fatalf("authorize = %d %s", response.Code, response.Body.String())
		}
		if importer.microsoftRequest.Policy != policy || importer.microsoftImporter.DeviceID != p.ClientID || importer.microsoftImporter.DeviceID.IsZero() {
			t.Fatalf("import got policy %+v importer %+v; want %+v from device %v", importer.microsoftRequest.Policy, importer.microsoftImporter, policy, p.ClientID)
		}
	}
}
