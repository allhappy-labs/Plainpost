package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// routeProbe is the stable service behind the real nodeClientAPI: it implements the
// optional capabilities the HTTP routes ask their service for and counts what reaches it.
type routeProbe struct {
	*nodeClientAPIServiceStub
	reached map[string]int
}

func (probe *routeProbe) hit(name string) { probe.reached[name]++ }

func (probe *routeProbe) ReadHeldDraft(context.Context, sessionauth.Principal, clientapi.HeldDraftReadRequest) (clientapi.HeldDraft, error) {
	probe.hit("held")
	return clientapi.HeldDraft{DraftID: "drf_a", Revision: "6", RFC5322: []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nHi")}, nil
}

func (probe *routeProbe) ReadScheduledJobs(context.Context, sessionauth.Principal, clientapi.ScheduledJobsReadRequest) (clientapi.ScheduledJobsResult, error) {
	probe.hit("jobs")
	return clientapi.ScheduledJobsResult{}, nil
}

func (probe *routeProbe) ReadBulkMailJob(_ context.Context, _ sessionauth.Principal, request clientapi.BulkMailJobReadRequest) (clientapi.BulkMailJobResult, error) {
	probe.hit("bulkJob")
	return clientapi.BulkMailJobResult{JobID: request.JobID, State: "done", Messages: []clientapi.BulkMailMessageOutcome{{MessageID: "m1", Outcome: "done"}}}, nil
}

func (probe *routeProbe) UserRecordChanges(context.Context, sessionauth.Principal, clientapi.UserRecordChangesRequest) (clientapi.UserRecordChangesResult, error) {
	probe.hit("userRecordChanges")
	return clientapi.UserRecordChangesResult{}, nil
}

func (probe *routeProbe) PutUserRecord(context.Context, sessionauth.Principal, string, string, clientapi.UserRecordWriteRequest) (clientapi.UserRecordResult, error) {
	probe.hit("userRecordPut")
	return clientapi.UserRecordResult{Kind: "mail_rule.v1", RecordID: "rule-1", Revision: 3}, nil
}

func (probe *routeProbe) DeleteUserRecord(context.Context, sessionauth.Principal, string, string, clientapi.UserRecordWriteRequest) (clientapi.UserRecordResult, error) {
	probe.hit("userRecordDelete")
	return clientapi.UserRecordResult{Kind: "template.v1", RecordID: "tpl-1", Revision: 5, Deleted: true}, nil
}

func (probe *routeProbe) ReadNotificationPolicy(context.Context, sessionauth.Principal, clientapi.NotificationPolicyReadRequest) (clientapi.NotificationPolicyResult, error) {
	probe.hit("policyRead")
	return clientapi.NotificationPolicyResult{Mode: clientapi.NotificationPolicyRichPreview, Version: 1, ScopeVersion: 1}, nil
}

func (probe *routeProbe) UpdateNotificationPolicy(context.Context, sessionauth.Principal, clientapi.NotificationPolicyUpdateRequest) (clientapi.NotificationPolicyResult, error) {
	probe.hit("policyUpdate")
	return clientapi.NotificationPolicyResult{Mode: clientapi.NotificationPolicyRichPreview, Version: 1, ScopeVersion: 1}, nil
}

func (probe *routeProbe) RequestProviderSync(context.Context, sessionauth.Principal, clientapi.ProviderSyncRequest) error {
	probe.hit("providerSync")
	return nil
}

func (probe *routeProbe) Capabilities(context.Context, sessionauth.Principal) (clientapi.NodeCapabilities, error) {
	probe.hit("capabilities")
	return clientapi.NodeCapabilities{Features: []string{"scheduler.v1"}}, nil
}

func (probe *routeProbe) MailUnreadCounts(context.Context, sessionauth.Principal) (clientapi.MailUnreadCounts, error) {
	probe.hit("unreadCounts")
	return clientapi.MailUnreadCounts{Accounts: []clientapi.AccountUnreadCounts{{
		LogicalMailboxID: identity.LogicalMailboxID(bytes.Repeat([]byte{9}, 32)),
		Mailboxes:        []clientapi.MailboxUnreadCount{{Inbox: true, MailboxPath: "INBOX", Unread: 134}},
	}}}, nil
}

func (probe *routeProbe) MailboxPage(_ context.Context, _ sessionauth.Principal, request clientapi.MailboxPageRequest) (clientapi.SnapshotPage, error) {
	probe.hit("mailboxPage")
	if request.MailboxPath != "Archive" || request.Before == nil || request.Before.MessageID != "m9" {
		return clientapi.SnapshotPage{}, fmt.Errorf("mailbox page request %+v", request)
	}
	return clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "4"}, nil
}

func (probe *routeProbe) ViewPage(_ context.Context, _ sessionauth.Principal, request clientapi.ViewPageRequest) (clientapi.SnapshotPage, error) {
	probe.hit("viewPage")
	if request.Filter.Kind != clientapi.ViewFilterUnseen || request.Filter.MailboxPath != "INBOX" || request.After != "c1" {
		return clientapi.SnapshotPage{}, fmt.Errorf("view page request %+v", request)
	}
	return clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "4"}, nil
}

func (probe *routeProbe) SearchSettings(context.Context, sessionauth.Principal) (clientapi.SearchSettingsResult, error) {
	probe.hit("searchSettings")
	return clientapi.SearchSettingsResult{BodyIndex: true, Accounts: []clientapi.SearchAccountState{{
		LogicalMailboxID: identity.LogicalMailboxID(bytes.Repeat([]byte{9}, 32)), Override: clientapi.SearchOverrideOff, Rebuilding: true,
	}}}, nil
}

func (probe *routeProbe) PutSearchSettings(_ context.Context, _ sessionauth.Principal, update clientapi.SearchSettingsUpdateRequest) (clientapi.SearchSettingsResult, error) {
	probe.hit("searchSettingsPut")
	return clientapi.SearchSettingsResult{BodyIndex: update.BodyIndex, Accounts: []clientapi.SearchAccountState{}}, nil
}

func (probe *routeProbe) SearchV2(context.Context, sessionauth.Principal, clientapi.SearchRequest) (clientapi.SearchPage, bool, error) {
	probe.hit("searchV2")
	return clientapi.SearchPage{Messages: []clientapi.Message{}, Owners: []identity.LogicalMailboxID{}, Revision: "3"}, true, nil
}

// routeVerifier authenticates every request as one principal, with a fresh sequence each time.
type routeVerifier struct {
	principal sessionauth.Principal
	next      atomic.Uint64
}

func (verifier *routeVerifier) Verify(*http.Request, []byte) (sessionauth.Principal, uint64, [32]byte, error) {
	sequence := verifier.next.Add(1)
	return verifier.principal, sequence, [32]byte{byte(sequence)}, nil
}

// The real nodeClientAPI answers each optional route through the stable service. A route
// whose forwarder is missing answers 503 although the stable service implements it, so the
// real handler is exercised for every optional interface the HTTP layer asserts.
func TestRealNodeClientAPIServesEveryOptionalRoute(t *testing.T) {
	probe := &routeProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}, reached: map[string]int{}}
	ready := func(context.Context) error { return nil }
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: probe, Controls: probe, ClientAPIReady: ready, MutationReady: ready})
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000801")
	client, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000803")
	verifier := &routeVerifier{principal: sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: 2}}
	handler := sessionauth.Middleware(verifier, sessionauth.NewSequenceWindow())(api)

	mailbox := identity.LogicalMailboxID(bytes.Repeat([]byte{9}, 32))
	policyRead, err := clientapi.EncodeNotificationPolicyReadRequestV1(clientapi.NotificationPolicyReadRequest{LogicalMailboxID: &mailbox})
	if err != nil {
		t.Fatal(err)
	}
	policyUpdate, err := clientapi.EncodeNotificationPolicyUpdateRequestV1(clientapi.NotificationPolicyUpdateRequest{Mode: clientapi.NotificationPolicyRichPreview, ExpectedVersion: 1, IdempotencyKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	const mailboxID = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
	routes := []struct {
		name, method, path, body string
		// reached is what the stable service must have seen. Routes sent a body the decoder
		// rejects still prove the type assertion passed: they answer 400, never 503.
		wantStatus int
		reached    bool
	}{
		{"held", http.MethodPost, "/v1/held-drafts/read", `{"draftID":"drf_a","kind":"node-sync.held-draft-read-request.v1","logicalMailboxID":"` + mailboxID + `"}`, http.StatusOK, true},
		{"jobs", http.MethodPost, "/v1/scheduled-jobs/read", `{"jobKind":"scheduled_send","kind":"node-sync.scheduled-jobs-read-request.v1","logicalMailboxID":"` + mailboxID + `"}`, http.StatusOK, true},
		{"bulkJob", http.MethodPost, "/v1/bulk-mail-jobs/read", `{"jobID":"bk-1","kind":"node-sync.bulk-mail-job-read-request.v1","logicalMailboxID":"` + mailboxID + `"}`, http.StatusOK, true},
		{"userRecordChanges", http.MethodPost, "/v1/user-records/changes", `{"kind":"node-sync.user-record-changes-request.v1","limit":50,"since":"2"}`, http.StatusOK, true},
		{"userRecordPut", http.MethodPut, "/v1/user-records/mail_rule.v1/rule-1", `{"kind":"node-sync.user-record-put-request.v1","operationID":"op-1","payload":"e30"}`, http.StatusOK, true},
		{"userRecordDelete", http.MethodDelete, "/v1/user-records/template.v1/tpl-1", `{"kind":"node-sync.user-record-delete-request.v1","operationID":"op-2"}`, http.StatusOK, true},
		{"policyRead", http.MethodPost, "/v1/notifications/policy/read", string(policyRead), http.StatusOK, true},
		{"policyUpdate", http.MethodPut, "/v1/notifications/policy", string(policyUpdate), http.StatusOK, true},
		{"searchSettingsPut", http.MethodPut, "/v1/search/settings", `{"accounts":[],"bodyIndex":false,"kind":"node-sync.search-settings-update.v1"}`, http.StatusOK, true},
		{"viewPage", http.MethodPost, "/v1/mail/view-page", `{"after":"c1","filter":{"kind":"unseen","mailboxPath":"INBOX"},"kind":"node-sync.view-page-request.v1","limit":50,"logicalMailboxID":"` + mailboxID + `"}`, http.StatusOK, true},
		{"mailboxPage", http.MethodPost, "/v1/mail/mailbox-page", `{"before":{"messageID":"m9","receivedAt":"2026-09-14T12:00:00Z"},"kind":"node-sync.mailbox-page-request.v1","limit":50,"logicalMailboxID":"` + mailboxID + `","mailboxPath":"Archive"}`, http.StatusOK, true},
		{"searchV2", http.MethodPost, "/v1/search", `{"after":"","kind":"node-sync.search-request.v2","limit":1,"logicalMailboxIDs":[],"query":"zebra"}`, http.StatusOK, true},
		{"providerSync", http.MethodPost, "/v1/provider-sync", `{}`, http.StatusBadRequest, false},
	}
	for _, route := range routes {
		request := httptest.NewRequest(route.method, route.path, bytes.NewReader([]byte(route.body)))
		setConformanceHandshake(request.Header)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, handshaken(request))
		if response.Code == http.StatusServiceUnavailable {
			t.Errorf("%s %s answered 503: nodeClientAPI does not forward it to the stable service", route.method, route.path)
			continue
		}
		if response.Code != route.wantStatus {
			t.Errorf("%s %s = %d %s, want %d", route.method, route.path, response.Code, response.Body.String(), route.wantStatus)
		}
		if route.name == "searchV2" && response.Body.String() != `{"bodySearched":true,"kind":"node-sync.search-page.v2","messages":[],"nextCursor":"","owners":[],"revision":"3"}` {
			t.Errorf("POST /v1/search v2 = %s", response.Body.String())
		}
		if route.reached && probe.reached[route.name] != 1 {
			t.Errorf("%s %s never reached the stable service (%v)", route.method, route.path, probe.reached)
		}
	}
	// GET routes with no body.
	for path, name := range map[string]string{"/v1/capabilities": "capabilities", "/v1/mail/unread-counts": "unreadCounts", "/v1/search/settings": "searchSettings"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, handshaken(httptest.NewRequest(http.MethodGet, path, nil)))
		if response.Code != http.StatusOK || probe.reached[name] != 1 {
			t.Errorf("GET %s = %d %s, reached %v", path, response.Code, response.Body.String(), probe.reached)
		}
		if name == "unreadCounts" && !strings.Contains(response.Body.String(), `"mailboxPath":"INBOX","unread":"134"`) {
			t.Errorf("GET %s = %s", path, response.Body.String())
		}
		if name == "searchSettings" && response.Body.String() != `{"accounts":[{"bodyIndex":false,"logicalMailboxID":"CQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQk","override":"off","rebuilding":true}],"bodyIndex":true,"kind":"node-sync.search-settings.v1"}` {
			t.Errorf("GET %s = %s", path, response.Body.String())
		}
	}
}

// ruleRouteProbe records which user record each write reached, and answers capabilities
// with the Node's real feature list.
type ruleRouteProbe struct {
	*routeProbe
	writes []string
}

func (probe *ruleRouteProbe) PutUserRecord(_ context.Context, _ sessionauth.Principal, kind, recordID string, _ clientapi.UserRecordWriteRequest) (clientapi.UserRecordResult, error) {
	probe.writes = append(probe.writes, "PUT "+kind+"/"+recordID)
	return clientapi.UserRecordResult{Kind: kind, RecordID: recordID, Revision: uint64(len(probe.writes))}, nil
}

func (probe *ruleRouteProbe) DeleteUserRecord(_ context.Context, _ sessionauth.Principal, kind, recordID string, _ clientapi.UserRecordWriteRequest) (clientapi.UserRecordResult, error) {
	probe.writes = append(probe.writes, "DELETE "+kind+"/"+recordID)
	return clientapi.UserRecordResult{Kind: kind, RecordID: recordID, Revision: uint64(len(probe.writes)), Deleted: true}, nil
}

func (probe *ruleRouteProbe) Capabilities(context.Context, sessionauth.Principal) (clientapi.NodeCapabilities, error) {
	probe.hit("capabilities")
	return clientapi.NodeCapabilities{Features: nodeFeatures(tenant.Single)}, nil
}

// Every route the rules feature uses, through the real nodeClientAPI handler: devices pull
// rules and the Node's rule status, push and delete rules and existing-mail requests (a
// late Undo deletes one), and read rules.v1 in the capabilities.
func TestRealNodeClientAPIServesTheRulesRoutes(t *testing.T) {
	probe := &ruleRouteProbe{routeProbe: &routeProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}, reached: map[string]int{}}}
	ready := func(context.Context) error { return nil }
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: probe, Controls: probe, ClientAPIReady: ready, MutationReady: ready})
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000801")
	client, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000803")
	verifier := &routeVerifier{principal: sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: 2}}
	handler := sessionauth.Middleware(verifier, sessionauth.NewSequenceWindow())(api)

	const put = `{"kind":"node-sync.user-record-put-request.v1","operationID":"op-%d","payload":"e30"}`
	const del = `{"kind":"node-sync.user-record-delete-request.v1","operationID":"op-%d"}`
	routes := []struct{ method, path, body string }{
		{http.MethodPost, "/v1/user-records/changes", `{"kind":"node-sync.user-record-changes-request.v1","limit":200,"since":"0"}`},
		{http.MethodPut, "/v1/user-records/mail_rule.v1/rule_1", fmt.Sprintf(put, 1)},
		{http.MethodDelete, "/v1/user-records/mail_rule.v1/rule_1", fmt.Sprintf(del, 2)},
		{http.MethodPut, "/v1/user-records/mail_rule_apply.v1/rule_run_1", fmt.Sprintf(put, 3)},
		{http.MethodDelete, "/v1/user-records/mail_rule_apply.v1/rule_run_1", fmt.Sprintf(del, 4)},
	}
	for _, route := range routes {
		request := httptest.NewRequest(route.method, route.path, bytes.NewReader([]byte(route.body)))
		setConformanceHandshake(request.Header)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, handshaken(request))
		if response.Code != http.StatusOK {
			t.Errorf("%s %s = %d %s, want 200", route.method, route.path, response.Code, response.Body.String())
		}
	}
	if probe.reached["userRecordChanges"] != 1 {
		t.Errorf("the pull never reached the stable service (%v)", probe.reached)
	}
	want := []string{"PUT mail_rule.v1/rule_1", "DELETE mail_rule.v1/rule_1", "PUT mail_rule_apply.v1/rule_run_1", "DELETE mail_rule_apply.v1/rule_run_1"}
	if !slices.Equal(probe.writes, want) {
		t.Errorf("writes = %v, want %v", probe.writes, want)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, handshaken(httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"rules.v1"`) {
		t.Errorf("GET /v1/capabilities = %d %s; want rules.v1 listed", response.Code, response.Body.String())
	}
}

// handshaken gives request the version handshake a client sends: without it the client routes answer
// client_update_required.
func handshaken(request *http.Request) *http.Request {
	request.Header.Set(handshake.ClientHeader, "linux/test protocol="+strconv.Itoa(handshake.Level))
	return request
}
