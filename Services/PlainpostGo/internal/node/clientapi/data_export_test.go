package clientapi

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var exportNow = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)

type dataExportReaderStub struct {
	records   []userrecord.Record
	jobs      []postgres.ActiveScheduledJob
	followUps []postgres.FollowUp
	snoozes   []postgres.Snooze
	objects   []convobjects.Object

	recordsErr error
	calls      map[string]int
}

func (stub *dataExportReaderStub) count(name string) {
	if stub.calls == nil {
		stub.calls = map[string]int{}
	}
	stub.calls[name]++
}

func (stub *dataExportReaderStub) LiveUserRecords(context.Context, identity.AccountID, int) ([]userrecord.Record, error) {
	stub.count("records")
	return stub.records, stub.recordsErr
}

func (stub *dataExportReaderStub) ActiveScheduledJobs(context.Context, identity.AccountID) ([]postgres.ActiveScheduledJob, error) {
	stub.count("jobs")
	return stub.jobs, nil
}

func (stub *dataExportReaderStub) OpenFollowUps(context.Context, identity.AccountID) ([]postgres.FollowUp, error) {
	stub.count("followUps")
	return stub.followUps, nil
}

func (stub *dataExportReaderStub) LiveConversationObjects(context.Context, identity.AccountID, int) ([]convobjects.Object, error) {
	stub.count("conversationObjects")
	return stub.objects, nil
}

func (stub *dataExportReaderStub) LiveSnoozes(context.Context, identity.AccountID) ([]postgres.Snooze, error) {
	stub.count("snoozes")
	return stub.snoozes, nil
}

type exportAccountsStub struct{ rows []postgres.MailAccountRow }

func (stub exportAccountsStub) LoadMailAccounts(context.Context, identity.AccountID) ([]postgres.MailAccountRow, error) {
	return stub.rows, nil
}

func exportService(reader *dataExportReaderStub, rows []postgres.MailAccountRow, settings postgres.SearchSettings) *Service {
	return &Service{
		dataExport:             reader,
		accounts:               exportAccountsStub{rows: rows},
		searchSettings:         &searchSettingsStoreStub{settings: settings},
		searchBodyIndexDefault: true,
		now:                    func() time.Time { return exportNow },
	}
}

func serveDataExport(t *testing.T, service HTTPService, principal sessionauth.Principal, method string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	var request *http.Request
	if body == nil {
		request = httptest.NewRequest(method, dataExportPath, nil)
	} else {
		request = httptest.NewRequest(method, dataExportPath, bytes.NewReader(body))
	}
	response := httptest.NewRecorder()
	sessionauth.Middleware(clientAPIHTTPVerifier{principal: principal}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady})).ServeHTTP(response, request)
	return response
}

// exportAdminPrincipal is the default HTTP test principal as an admin device: the export is
// admin only.
func exportAdminPrincipal(t *testing.T) sessionauth.Principal {
	t.Helper()
	principal := clientAPIHTTPPrincipal(t)
	principal.Role = sessionauth.RoleAdmin
	return principal
}

func exportProblem(t *testing.T, response *httptest.ResponseRecorder, status int, category NodeSyncProblem, reason ProblemReason) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("status = %d %s, want %d", response.Code, response.Body.String(), status)
	}
	problem, err := DecodeProblemV1(response.Body.Bytes())
	if err != nil || problem.Category != category || problem.Reason != reason {
		t.Fatalf("problem = %#v, %v; want %s/%s", problem, err, category, reason)
	}
}

const exportConversationKey = "cv1_1111111111111111111111111111111111111111"

func fullExportFixture(t *testing.T) (*Service, DataExport) {
	t.Helper()
	logical := clientMailbox(t, 1)
	due := time.Date(2026, 10, 30, 9, 0, 0, 0, time.UTC)
	reader := &dataExportReaderStub{
		records: []userrecord.Record{{Kind: userrecord.KindTemplate, RecordID: "tpl-1", Revision: 4, Payload: []byte(`{"name":"Hi","a":{"z":1,"b":2.50}}`)}},
		jobs: []postgres.ActiveScheduledJob{
			{JobView: scheduler.JobView{ID: "send-1", Kind: scheduler.KindScheduledSend, DueAt: due, State: "scheduled", Payload: []byte(`{"body":"BODY-TEXT"}`)}, LogicalMailbox: logical},
			{JobView: scheduler.JobView{ID: "fol-1", Kind: scheduler.KindFollowUp, DueAt: due, State: "scheduled"}, LogicalMailbox: logical},
			{JobView: scheduler.JobView{ID: "snz-1", Kind: scheduler.KindSnoozeReturn, DueAt: due, State: "scheduled"}, LogicalMailbox: logical},
			{JobView: scheduler.JobView{ID: "rem-1", Kind: "reminder_later", DueAt: due, State: "running"}, LogicalMailbox: logical},
		},
		followUps: []postgres.FollowUp{{FollowUpID: "fu-1", LogicalMailbox: logical, DraftID: "drf_BODY-TEXT", RFCMessageID: "<rfc5322@x>", Recipient: "Grace", Subject: "Plans", DueAt: due, State: postgres.FollowUpDue}},
		snoozes:   []postgres.Snooze{{JobID: "snz-job", LogicalMailbox: logical, ThreadID: "thr-1", WakeAt: due, Subject: "Lunch", Sender: "grace@example.test", State: postgres.SnoozeActive, FolderPath: "Snoozed"}},
		objects: []convobjects.Object{{ObjectID: "a.6f1d2c3b-4a5e-4f60-8172-839405162738", Scope: identity.EncodeLogicalMailboxID(logical), ConversationKey: exportConversationKey,
			Keys: []string{exportConversationKey}, ObjectKind: "comment", Owner: "mem_ada", Visibility: convobjects.VisibilityScope, Revision: "7", BaseRevision: "0",
			Actor: []byte(`{"by":"ACTOR-NOT-EXPORTED"}`), CreatedAt: due, UpdatedAt: due, Payload: []byte(`{"bodyMarkdown":"On it","mentions":[]}`)}},
	}
	rows := []postgres.MailAccountRow{{
		LogicalMailboxID: logical, Primary: true, ProviderIdentity: "ada@example.test", ProviderKind: provider.ProviderGmail,
		Assignments: []postgres.MailboxAssignment{
			{LogicalMailboxID: logical, MailboxHandle: "Sent", DisplayName: "Sent", Role: provider.SpecialUseSent},
			{LogicalMailboxID: logical, MailboxHandle: "INBOX", DisplayName: "Inbox", Role: provider.SpecialUseInbox},
		},
	}}
	settings := postgres.SearchSettings{Default: true, Accounts: []postgres.SearchAccountSetting{{Logical: logical, Override: postgres.SearchOverrideInherit, Effective: true}}}
	want := DataExport{
		ExportedAt:  exportNow,
		UserRecords: []ExportedUserRecord{{RecordKind: userrecord.KindTemplate, RecordID: "tpl-1", Revision: 4, Payload: []byte(`{"a":{"b":2.50,"z":1},"name":"Hi"}`)}},
		ConversationObjects: []ExportedConversationObject{{Scope: identity.EncodeLogicalMailboxID(logical), ObjectID: "a.6f1d2c3b-4a5e-4f60-8172-839405162738",
			ConversationKey: exportConversationKey, Keys: []string{exportConversationKey}, ObjectKind: "comment", Owner: "mem_ada", Visibility: "scope", Revision: 7,
			CreatedAt: due, UpdatedAt: due, Payload: []byte(`{"bodyMarkdown":"On it","mentions":[]}`)}},
		PendingJobs: ExportedPendingJobs{
			FollowUps:      []ExportedFollowUp{{DueAt: due, ID: "fu-1", LogicalMailboxID: logical, Recipient: "Grace", State: "due", Subject: "Plans"}},
			Reminders:      []ExportedReminder{{DueAt: due, ID: "rem-1", Kind: "reminder_later", LogicalMailboxID: logical, State: "running"}},
			ScheduledSends: []ExportedScheduledSend{{DueAt: due, ID: "send-1", LogicalMailboxID: logical, State: "scheduled"}},
			Snoozes:        []ExportedSnooze{{ID: "snz-job", LogicalMailboxID: logical, Sender: "grace@example.test", State: "active", Subject: "Lunch", ThreadID: "thr-1", WakeAt: due}},
		},
		Accounts:       []ExportedAccount{{Address: "ada@example.test", ID: logical, Provider: "gmail", Primary: true, Assignments: []ExportedAssignment{{Path: "INBOX", Role: "inbox"}, {Path: "Sent", Role: "sent"}}}},
		SearchSettings: SearchSettingsResult{BodyIndex: true, Accounts: []SearchAccountState{{LogicalMailboxID: logical, Override: SearchOverrideInherit, BodyIndex: true}}},
	}
	return exportService(reader, rows, settings), want
}

func TestDataExportCarriesEverySection(t *testing.T) {
	service, want := fullExportFixture(t)
	raw, err := service.DataExport(context.Background(), exportAdminPrincipal(t))
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeDataExportV1(raw)
	if err != nil {
		t.Fatalf("decode: %v\n%s", err, raw)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("export = %#v\nwant %#v", got, want)
	}
	if strings.Contains(string(raw), "ACTOR-NOT-EXPORTED") {
		t.Fatalf("the export carries a write's actor: %s", raw)
	}
	if !strings.Contains(string(raw), `"kind":"node-account.data-export.v1"`) || !strings.Contains(string(raw), `"payload":{"a":{"b":2.50,"z":1},"name":"Hi"}`) {
		t.Fatalf("document = %s", raw)
	}
	again, err := EncodeDataExportV1(got)
	if err != nil || !bytes.Equal(again, raw) {
		t.Fatalf("re-encoded = %s, %v", again, err)
	}
}

func TestDataExportNeverCarriesCredentialsOrBodies(t *testing.T) {
	service, _ := fullExportFixture(t)
	reader := service.dataExport.(*dataExportReaderStub)
	reader.jobs[0].LastError = "password rejected"
	service.accounts = exportAccountsStub{rows: []postgres.MailAccountRow{{
		LogicalMailboxID: clientMailbox(t, 1), Primary: true, ProviderIdentity: "ada@example.test", ProviderKind: provider.ProviderGeneric,
		BlockedErrorTag: "pw-SECRET token",
	}}}
	raw, err := service.DataExport(context.Background(), exportAdminPrincipal(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"pw-SECRET", "BODY-TEXT", "rfc5322", "password", "token", "Snoozed"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("document carries %q: %s", forbidden, raw)
		}
	}
}

// capExport is a one-record export whose payload is padded by pad bytes.
func capExport(pad int) *Service {
	reader := &dataExportReaderStub{records: []userrecord.Record{{Kind: userrecord.KindTemplate, RecordID: "big", Revision: 1, Payload: []byte(`{"p":"` + strings.Repeat("x", pad) + `"}`)}}}
	return exportService(reader, nil, postgres.SearchSettings{Default: true})
}

func TestDataExportAtTheCapIsServedAndOneByteOverIsRefused(t *testing.T) {
	principal := exportAdminPrincipal(t)
	base, err := capExport(0).DataExport(context.Background(), principal)
	if err != nil {
		t.Fatal(err)
	}
	pad := MaxDataExportBytes - len(base)
	response := serveDataExport(t, capExport(pad), principal, http.MethodGet, nil)
	if response.Code != http.StatusOK || response.Body.Len() != MaxDataExportBytes {
		t.Fatalf("at the cap = %d with %d bytes, want 200 with %d", response.Code, response.Body.Len(), MaxDataExportBytes)
	}
	if _, err := DecodeDataExportV1(response.Body.Bytes()); err != nil {
		t.Fatalf("the document at the cap does not decode: %v", err)
	}
	over := serveDataExport(t, capExport(pad+1), principal, http.MethodGet, nil)
	exportProblem(t, over, http.StatusConflict, ProblemConflict, ReasonDataExportTooLarge)
	if over.Body.Len() >= 1024 {
		t.Fatalf("the refusal is %d bytes, want a small problem document", over.Body.Len())
	}
}

func TestDataExportStopsReadingPastTheBound(t *testing.T) {
	reader := &dataExportReaderStub{recordsErr: postgres.ErrDataExportTooLarge}
	service := exportService(reader, nil, postgres.SearchSettings{Default: true})
	response := serveDataExport(t, service, exportAdminPrincipal(t), http.MethodGet, nil)
	exportProblem(t, response, http.StatusConflict, ProblemConflict, ReasonDataExportTooLarge)
	if reader.calls["records"] != 1 || reader.calls["jobs"] != 0 || reader.calls["followUps"] != 0 || reader.calls["snoozes"] != 0 {
		t.Fatalf("reader calls = %v", reader.calls)
	}
}

type blockingExportService struct {
	HTTPService
	started chan struct{}
	release chan struct{}
}

func (service *blockingExportService) DataExport(_ context.Context, principal sessionauth.Principal) ([]byte, error) {
	if principal.AccountID == clientAPIHTTPPrincipal2().AccountID {
		return []byte(`{}`), nil
	}
	if principal.AccountID == exportPrincipal(3).AccountID {
		service.started <- struct{}{}
		<-service.release
		return []byte(`{}`), nil
	}
	service.started <- struct{}{}
	<-service.release
	return []byte(`{}`), nil
}

func clientAPIHTTPPrincipal2() sessionauth.Principal {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000802")
	other := clientAPIHTTPPrincipalForPolicy()
	other.AccountID = account
	other.Role = sessionauth.RoleAdmin
	return other
}

func exportPrincipal(n int) sessionauth.Principal {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-00000000090" + string(rune('0'+n)))
	other := clientAPIHTTPPrincipalForPolicy()
	other.AccountID = account
	other.Role = sessionauth.RoleAdmin
	return other
}

// At most maxConcurrentDataExports run in a process, whatever their accounts.
func TestDataExportsAreCappedPerProcess(t *testing.T) {
	service := &blockingExportService{HTTPService: newClientAPIHTTPServiceSpy(t), started: make(chan struct{}, 8), release: make(chan struct{})}
	done := make(chan int, 2)
	go func() { done <- serveDataExport(t, service, exportAdminPrincipal(t), http.MethodGet, nil).Code }()
	go func() { done <- serveDataExport(t, service, exportPrincipal(3), http.MethodGet, nil).Code }()
	<-service.started
	<-service.started
	exportProblem(t, serveDataExport(t, service, exportPrincipal(4), http.MethodGet, nil), http.StatusServiceUnavailable, ProblemUnavailable, "")
	close(service.release)
	if a, b := <-done, <-done; a != http.StatusOK || b != http.StatusOK {
		t.Fatalf("exports = %d, %d", a, b)
	}
	if code := serveDataExport(t, service, exportPrincipal(4), http.MethodGet, nil).Code; code != http.StatusOK {
		t.Fatalf("export after the others finished = %d", code)
	}
}

// A payload string with NUL is the user's own: the Node serves it and the strict reader accepts it.
func TestDataExportCarriesAPayloadWithNUL(t *testing.T) {
	service, _ := fullExportFixture(t)
	service.dataExport.(*dataExportReaderStub).records[0].Payload = []byte(`{"name":"a\u0000b"}`)
	raw, err := service.DataExport(context.Background(), exportAdminPrincipal(t))
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeDataExportV1(raw)
	if err != nil || string(got.UserRecords[0].Payload) != `{"name":"a\u0000b"}` {
		t.Fatalf("decode = %#v, %v", got, err)
	}
}

func TestDataExportRefusesAnUnknownProviderKind(t *testing.T) {
	service, _ := fullExportFixture(t)
	service.accounts = exportAccountsStub{rows: []postgres.MailAccountRow{{LogicalMailboxID: clientMailbox(t, 1), Primary: true, ProviderKind: provider.ProviderICloud}}}
	if _, err := service.DataExport(context.Background(), exportAdminPrincipal(t)); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("err = %v", err)
	}
}

func TestDataExportOneAtATimePerAccount(t *testing.T) {
	service := &blockingExportService{HTTPService: newClientAPIHTTPServiceSpy(t), started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan int)
	go func() { done <- serveDataExport(t, service, exportAdminPrincipal(t), http.MethodGet, nil).Code }()
	<-service.started
	exportProblem(t, serveDataExport(t, service, exportAdminPrincipal(t), http.MethodGet, nil), http.StatusServiceUnavailable, ProblemUnavailable, "")
	if code := serveDataExport(t, service, clientAPIHTTPPrincipal2(), http.MethodGet, nil).Code; code != http.StatusOK {
		t.Fatalf("another account's export = %d", code)
	}
	close(service.release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("first export = %d", code)
	}
	// The slot is free again.
	service.release = make(chan struct{})
	close(service.release)
	go func() { <-service.started }()
	if code := serveDataExport(t, service, exportAdminPrincipal(t), http.MethodGet, nil).Code; code != http.StatusOK {
		t.Fatalf("export after the first finished = %d", code)
	}
}

func TestDataExportRouteShape(t *testing.T) {
	principal := exportAdminPrincipal(t)
	service, _ := fullExportFixture(t)
	exportProblem(t, serveDataExport(t, service, principal, http.MethodPost, []byte("{}")), http.StatusMethodNotAllowed, ProblemInvalidRequest, "")
	exportProblem(t, serveDataExport(t, service, principal, http.MethodGet, []byte("{}")), http.StatusBadRequest, ProblemInvalidRequest, "")
	response := serveDataExport(t, service, principal, http.MethodGet, nil)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("GET = %d %v", response.Code, response.Header())
	}
	// A service without the capability answers 503.
	exportProblem(t, serveDataExport(t, newClientAPIHTTPServiceSpy(t), principal, http.MethodGet, nil), http.StatusServiceUnavailable, ProblemUnavailable, "")
}

func TestDataExportVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-sync-v1", "fixtures", "data-export-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Kind          string
		SchemaVersion int
		Vectors       []struct{ Family, Expect, Note, JSON string }
	}
	if err := json.Unmarshal(raw, &file); err != nil || file.Kind != "node-sync-v1.data-export-vectors" || file.SchemaVersion != 1 {
		t.Fatalf("vectors: %v", err)
	}
	valid, invalid := 0, 0
	for index, vector := range file.Vectors {
		got, err := DecodeDataExportV1([]byte(vector.JSON))
		switch vector.Expect {
		case "valid":
			valid++
			if err != nil {
				t.Fatalf("vector %d (%s): %v", index, vector.Note, err)
			}
			again, err := EncodeDataExportV1(got)
			if err != nil || string(again) != vector.JSON {
				t.Fatalf("vector %d (%s) re-encoded to %s, %v", index, vector.Note, again, err)
			}
		case "invalid":
			invalid++
			if err == nil {
				t.Fatalf("vector %d (%s) decoded", index, vector.Note)
			}
		default:
			t.Fatalf("vector %d: expect %q", index, vector.Expect)
		}
	}
	if valid < 2 || invalid < 4 {
		t.Fatalf("vectors: %d valid, %d invalid", valid, invalid)
	}
}

// The export is admin only (team-foundations design §2.4): a member, a device without a
// role and one with a role this Node does not know are refused before anything is read.
func TestServiceDataExportRefusesMemberDevice(t *testing.T) {
	service, _ := fullExportFixture(t)
	reader := service.dataExport.(*dataExportReaderStub)
	member := exportAdminPrincipal(t)
	for _, role := range []string{"member", "", "future-role"} {
		member.Role = role
		if raw, err := service.DataExport(context.Background(), member); ProblemCategory(err) != ProblemUnauthorized || raw != nil {
			t.Fatalf("role %q export = %d bytes, problem %q; want unauthorized", role, len(raw), ProblemCategory(err))
		}
	}
	if len(reader.calls) != 0 {
		t.Fatalf("a non-admin export read the store: %v", reader.calls)
	}
	if _, err := service.DataExport(context.Background(), exportAdminPrincipal(t)); err != nil {
		t.Fatalf("admin export: %v", err)
	}
}

type countingExportService struct {
	HTTPService
	calls int
}

func (service *countingExportService) DataExport(context.Context, sessionauth.Principal) ([]byte, error) {
	service.calls++
	return []byte(`{}`), nil
}

// A member's export is refused at the route: no export slot is taken, the service is never
// called and nothing but the problem document is written.
func TestHTTPDataExportRefusesMemberDevice(t *testing.T) {
	service := &countingExportService{HTTPService: newClientAPIHTTPServiceSpy(t)}
	member := exportAdminPrincipal(t)
	// Every slot full and the account's export marked running: a member still gets 403, not
	// 503, so the refusal comes before any slot or export work.
	for range maxConcurrentDataExports {
		dataExportSlots <- struct{}{}
	}
	dataExportRunning.Store(member.AccountID, struct{}{})
	for _, role := range []string{"member", "", "future-role"} {
		member.Role = role
		response := serveDataExport(t, service, member, http.MethodGet, nil)
		exportProblem(t, response, http.StatusForbidden, ProblemUnauthorized, "")
		if response.Header().Get("Content-Type") != "application/problem+json" {
			t.Fatalf("role %q export content type = %q", role, response.Header().Get("Content-Type"))
		}
	}
	dataExportRunning.Delete(member.AccountID)
	for range maxConcurrentDataExports {
		<-dataExportSlots
	}
	if service.calls != 0 {
		t.Fatalf("a non-admin export reached the service %d times", service.calls)
	}
	if code := serveDataExport(t, service, exportAdminPrincipal(t), http.MethodGet, nil).Code; code != http.StatusOK || service.calls != 1 {
		t.Fatalf("admin export = %d, calls %d", code, service.calls)
	}
}
