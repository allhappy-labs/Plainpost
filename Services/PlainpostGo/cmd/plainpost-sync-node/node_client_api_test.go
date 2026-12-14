package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// A failed provider reload must fence the owner-dependent mutation path, but
// must not turn a recoverable provider fault into an outage for durable local
// projections or the stable provisioning control path.
func TestNodeClientAPIReconfigureFencesOnlyMutationAndRetries(t *testing.T) {
	reads := &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "41"}}
	controls := &nodeClientAPIServiceStub{google: clientapi.GoogleProvisionResult{DiscoveredMailboxes: []clientapi.DiscoveredMailbox{}, ProviderIdentity: "mail@example.test"}}
	oldMutation := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "old", State: "pending"}}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: reads, Controls: controls, Mutation: oldMutation})

	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- api.ReplaceMutation(context.Background(), func(context.Context) error {
			close(entered)
			<-release
			return errors.New("provider reload unavailable")
		}, func(context.Context) (clientapi.HTTPService, error) {
			return nil, errors.New("mutation service builder ran after reload failure")
		})
	}()
	<-entered

	if _, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("mutation during reload = %v, want unavailable", err)
	}
	page, err := api.Snapshot(context.Background(), sessionauth.Principal{}, clientapi.SnapshotRequest{Limit: 1})
	if err != nil || page.Revision != "41" || reads.snapshotCalls != 1 {
		t.Fatalf("cached snapshot during reload = %#v, %v; calls %d", page, err, reads.snapshotCalls)
	}
	result, err := api.ConfigureGoogleAccount(context.Background(), sessionauth.Principal{}, clientapi.GoogleProvisionRequest{})
	if err != nil || result.ProviderIdentity != "mail@example.test" || controls.googleCalls != 1 {
		t.Fatalf("stable provision control during reload = %#v, %v; calls %d", result, err, controls.googleCalls)
	}

	close(release)
	if err := <-done; err == nil {
		t.Fatal("failed provider reload succeeded")
	}
	if _, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("mutation after failed reload = %v, want unavailable", err)
	}

	newMutation := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "new", State: "pending"}}
	if err := api.ReplaceMutation(context.Background(), func(context.Context) error { return nil }, func(context.Context) (clientapi.HTTPService, error) { return newMutation, nil }); err != nil {
		t.Fatalf("retry reload = %v", err)
	}
	resultMutation, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{})
	if err != nil || resultMutation.IdempotencyKey != "new" || oldMutation.mutationCalls != 0 || newMutation.mutationCalls != 1 {
		t.Fatalf("mutation after successful retry = %#v, %v; old/new calls %d/%d", resultMutation, err, oldMutation.mutationCalls, newMutation.mutationCalls)
	}
}

// Assignment reaches provider.Setup, which synchronously invokes the runtime
// reconfigurer. It must therefore use the stable control path, not retain the
// mutation snapshot's read lease and deadlock trying to acquire its write
// lease.
func TestNodeClientAPIAssignmentCanReconfigureInlineWithoutSelfDeadlock(t *testing.T) {
	reads := &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "42"}}
	oldMutation := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "old", State: "pending"}}
	controls := &nodeClientAPIServiceStub{}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: reads, Controls: controls, Mutation: oldMutation})
	newMutation := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "new", State: "pending"}}
	controls.assignFn = func(ctx context.Context, _ sessionauth.Principal, _ clientapi.MailboxAssignmentsRequest) (clientapi.MailboxAssignmentsResult, error) {
		if err := api.ReplaceMutation(ctx, func(context.Context) error { return nil }, func(context.Context) (clientapi.HTTPService, error) { return newMutation, nil }); err != nil {
			return clientapi.MailboxAssignmentsResult{}, err
		}
		return clientapi.MailboxAssignmentsResult{Assignments: []clientapi.DiscoveredMailbox{}}, nil
	}

	done := make(chan error, 1)
	go func() {
		_, err := api.AssignMailbox(context.Background(), sessionauth.Principal{}, clientapi.MailboxAssignmentsRequest{})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("inline assignment reconfigure = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("assignment self-deadlocked while reconfiguring mutation ownership")
	}
	if controls.assignmentCalls != 1 {
		t.Fatalf("assignment calls = %d, want 1", controls.assignmentCalls)
	}
	result, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{})
	if err != nil || result.IdempotencyKey != "new" || newMutation.mutationCalls != 1 {
		t.Fatalf("mutation after inline reconfigure = %#v, %v; calls %d", result, err, newMutation.mutationCalls)
	}
}

func TestAcceptanceResponseDropHandlerIsAllowlistedAndOneShot(t *testing.T) {
	t.Setenv("PLAINPOST_ENV", "acceptance")
	t.Setenv("PLAINPOST_ACCEPTANCE_DROP_RESPONSES", "assignment:initial,status:initial,POST /v1/private")
	_ = writeAcceptanceResponseDropPhase(t, "initial", map[string]string{
		http.MethodPut + " /v1/mailboxes/assignments": "armed",
		http.MethodGet + " /v1/status":                "done",
	})
	called := 0
	assignmentResponses := []int{http.StatusBadRequest, http.StatusNoContent, http.StatusNoContent, http.StatusNoContent}
	handler := newAcceptanceResponseDropHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		called++
		if request.Method == http.MethodPut && request.URL.Path == "/v1/mailboxes/assignments" {
			writer.WriteHeader(assignmentResponses[0])
			assignmentResponses = assignmentResponses[1:]
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))

	request := httptest.NewRequest(http.MethodPut, "/v1/mailboxes/assignments", nil)
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, request)
	dropper, ok := handler.(*acceptanceResponseDropHandler)
	if !ok {
		t.Fatal("acceptance configuration did not install the response-drop handler")
	}
	dropper.mu.Lock()
	assignmentStillArmed := acceptanceResponseDropRouteState(t, dropper.phaseFile, http.MethodPut+" /v1/mailboxes/assignments") == "armed"
	dropper.mu.Unlock()
	if !assignmentStillArmed {
		t.Fatal("a validation rejection consumed the assignment response-drop fault")
	}
	if !serveAcceptanceResponseDrop(t, handler, httptest.NewRecorder(), request) {
		t.Fatal("qualifying response was not aborted")
	}
	replay := httptest.NewRecorder()
	handler.ServeHTTP(replay, request)
	status := httptest.NewRecorder()
	handler.ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	private := httptest.NewRecorder()
	handler.ServeHTTP(private, httptest.NewRequest(http.MethodPost, "/v1/private", nil))

	if called != 5 {
		t.Fatalf("handler calls = %d, want every request to reach the application", called)
	}
	if first.Code != http.StatusBadRequest || replay.Code != http.StatusNoContent || status.Code != http.StatusNoContent || private.Code != http.StatusNoContent {
		t.Fatalf("unexpected fallback response codes: %d, %d, %d, %d", first.Code, replay.Code, status.Code, private.Code)
	}
	dropper.mu.Lock()
	assignmentReplayConsumed := acceptanceResponseDropRouteState(t, dropper.phaseFile, http.MethodPut+" /v1/mailboxes/assignments") == "done"
	dropper.mu.Unlock()
	if !assignmentReplayConsumed {
		t.Fatal("accepted assignment replay was not observed after the dropped response")
	}

	// A production environment ignores the acceptance-only knob entirely.
	t.Setenv("PLAINPOST_ENV", "production")
	production := newAcceptanceResponseDropHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { writer.WriteHeader(http.StatusNoContent) }))
	response := httptest.NewRecorder()
	production.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/v1/mailboxes/assignments", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("production response-drop knob changed response: %d", response.Code)
	}
}

func TestAcceptanceResponseDropDoesNotClaimNonQualifyingResponse(t *testing.T) {
	t.Setenv("PLAINPOST_ENV", "acceptance")
	t.Setenv("PLAINPOST_ACCEPTANCE_DROP_RESPONSES", "status:initial")
	writeAcceptanceResponseDropPhase(t, "initial", map[string]string{http.MethodGet + " /v1/status": "armed"})
	responses := []int{http.StatusBadRequest, http.StatusNoContent}
	handler := newAcceptanceResponseDropHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(responses[0])
		responses = responses[1:]
	}))
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if !serveAcceptanceResponseDrop(t, handler, httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/status", nil)) {
		t.Fatal("qualifying response was not aborted after non-qualifying response")
	}
	dropper := handler.(*acceptanceResponseDropHandler)
	dropper.mu.Lock()
	armed := acceptanceResponseDropRouteState(t, dropper.phaseFile, http.MethodGet+" /v1/status") == "armed"
	evidence := len(dropper.evidence)
	dropper.mu.Unlock()
	if first.Code != http.StatusBadRequest || armed || evidence != 1 {
		t.Fatalf("non-qualifying response state = code:%d armed:%t evidence:%d", first.Code, armed, evidence)
	}
}

func TestAcceptanceResponseDropAbortsHTTP1AndHTTP2(t *testing.T) {
	for _, test := range []struct {
		name     string
		enableH2 bool
	}{
		{name: "http1", enableH2: false},
		{name: "http2", enableH2: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("PLAINPOST_ENV", "acceptance")
			t.Setenv("PLAINPOST_ACCEPTANCE_DROP_RESPONSES", "status")
			writeAcceptanceResponseDropPhase(t, "initial", map[string]string{http.MethodGet + " /v1/status": "armed"})
			calls := 0
			observedProtocol := 0
			handler := newAcceptanceResponseDropHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls++
				observedProtocol = request.ProtoMajor
				switch calls {
				case 2:
					writer.Header().Set("Content-Type", "application/problem+json")
					writer.WriteHeader(http.StatusConflict)
					_, _ = writer.Write([]byte(`{"type":"urn:plainpost:node-sequence-consumed","status":409}`))
				default:
					writer.WriteHeader(http.StatusNoContent)
				}
			}))
			server := httptest.NewUnstartedServer(handler)
			server.EnableHTTP2 = test.enableH2
			server.StartTLS()
			defer server.Close()
			client := server.Client()
			request := func(sequence string) *http.Request {
				request, err := http.NewRequest(http.MethodGet, server.URL+"/v1/status", nil)
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Plainpost-Signed-Request", `{"sequence":"`+sequence+`","bodySHA256":"http-body"}`)
				return request
			}
			response, err := client.Do(request("1"))
			if err == nil {
				_ = response.Body.Close()
				t.Fatalf("%s dropped response unexpectedly succeeded", test.name)
			}
			replay, err := client.Do(request("1"))
			if err != nil {
				t.Fatalf("%s exact replay = %v", test.name, err)
			}
			if replay.StatusCode != http.StatusConflict {
				_ = replay.Body.Close()
				t.Fatalf("%s exact replay status = %d", test.name, replay.StatusCode)
			}
			_ = replay.Body.Close()
			fresh, err := client.Do(request("2"))
			if err != nil {
				t.Fatalf("%s fresh commit = %v", test.name, err)
			}
			if fresh.StatusCode != http.StatusNoContent {
				_ = fresh.Body.Close()
				t.Fatalf("%s fresh commit status = %d", test.name, fresh.StatusCode)
			}
			_ = fresh.Body.Close()
			dropper := handler.(*acceptanceResponseDropHandler)
			dropper.mu.Lock()
			defer dropper.mu.Unlock()
			if len(dropper.evidence) != 3 || dropper.evidence[0].outcome != "dropped" || dropper.evidence[1].outcome != "exact-replay" || dropper.evidence[2].outcome != "replay-accepted" {
				t.Fatalf("%s evidence = %#v", test.name, dropper.evidence)
			}
			expectedProtocol := 1
			if test.enableH2 {
				expectedProtocol = 2
			}
			if observedProtocol != expectedProtocol {
				t.Fatalf("%s protocol = HTTP/%d, want HTTP/%d", test.name, observedProtocol, expectedProtocol)
			}
		})
	}
}

func TestAcceptanceResponseDropRequiresCanonicalSequenceConsumedProblem(t *testing.T) {
	t.Setenv("PLAINPOST_ENV", "acceptance")
	t.Setenv("PLAINPOST_ACCEPTANCE_DROP_RESPONSES", "status:initial")
	writeAcceptanceResponseDropPhase(t, "initial", map[string]string{http.MethodGet + " /v1/status": "armed"})
	responses := []struct {
		status int
		body   string
	}{
		{http.StatusNoContent, ""},
		{http.StatusConflict, "not-json"},
		{http.StatusConflict, `{"type":"urn:plainpost:other","status":409}`},
		{http.StatusConflict, `{"type":"urn:plainpost:node-sequence-consumed","status":400}`},
		{http.StatusConflict, `{"type":"urn:plainpost:node-sequence-consumed","status":409}`},
		{http.StatusNoContent, ""},
	}
	index := 0
	handler := newAcceptanceResponseDropHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		response := responses[index]
		index++
		if response.body != "" {
			writer.Header().Set("Content-Type", "application/problem+json")
		}
		writer.WriteHeader(response.status)
		if response.body != "" {
			_, _ = writer.Write([]byte(response.body))
		}
	}))
	if !serveAcceptanceResponseDrop(t, handler, httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/status", nil)) {
		t.Fatal("qualifying response was not aborted")
	}
	for range 3 {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
		if response.Code != http.StatusConflict {
			t.Fatalf("non-canonical replay status = %d", response.Code)
		}
	}
	canonical := httptest.NewRecorder()
	handler.ServeHTTP(canonical, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if canonical.Code != http.StatusConflict {
		t.Fatalf("canonical replay status = %d", canonical.Code)
	}
	fresh := httptest.NewRecorder()
	handler.ServeHTTP(fresh, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if fresh.Code != http.StatusNoContent {
		t.Fatalf("fresh status = %d", fresh.Code)
	}
	dropper := handler.(*acceptanceResponseDropHandler)
	dropper.mu.Lock()
	defer dropper.mu.Unlock()
	if len(dropper.evidence) != 3 || dropper.evidence[0].cycle != "initial" || dropper.evidence[1].cycle != "initial" || dropper.evidence[2].cycle != "initial" || dropper.evidence[0].outcome != "dropped" || dropper.evidence[1].outcome != "exact-replay" || dropper.evidence[2].outcome != "replay-accepted" {
		t.Fatalf("canonical evidence = %#v", dropper.evidence)
	}
}

func TestAcceptanceResponseDropSupportsCommittedMutationReplay(t *testing.T) {
	t.Setenv("PLAINPOST_ENV", "acceptance")
	t.Setenv("PLAINPOST_ACCEPTANCE_DROP_RESPONSES", "mutation:initial")
	phaseFile := filepath.Join(t.TempDir(), "response-drop-phase")
	if err := os.WriteFile(phaseFile, []byte("phase=initial\nPOST /v1/mutations=armed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_ACCEPTANCE_DROP_PHASE_FILE", phaseFile)
	seen := make(map[string]int)
	handler := newAcceptanceResponseDropHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var signed struct {
			Sequence string `json:"sequence"`
		}
		if err := json.Unmarshal([]byte(request.Header.Get("Plainpost-Signed-Request")), &signed); err != nil {
			t.Fatalf("decode signed request: %v", err)
		}
		seen[signed.Sequence]++
		switch {
		case signed.Sequence == "7" && seen[signed.Sequence] == 1:
			writer.WriteHeader(http.StatusOK)
		case signed.Sequence == "7":
			writer.Header().Set("Content-Type", "application/problem+json")
			writer.WriteHeader(http.StatusConflict)
			_, _ = writer.Write([]byte(`{"type":"urn:plainpost:node-sequence-consumed","status":409}`))
		case signed.Sequence == "8":
			writer.WriteHeader(http.StatusOK)
		default:
			writer.WriteHeader(http.StatusBadRequest)
		}
	}))
	request := func(sequence string) *http.Request {
		request := httptest.NewRequest(http.MethodPost, "/v1/mutations", strings.NewReader(`{"operation":"set-read"}`))
		request.Header.Set("Plainpost-Signed-Request", `{"sequence":"`+sequence+`","bodySHA256":"mutation-body"}`)
		return request
	}
	if !serveAcceptanceResponseDrop(t, handler, httptest.NewRecorder(), request("7")) {
		t.Fatal("committed mutation response was not aborted")
	}
	exact := httptest.NewRecorder()
	handler.ServeHTTP(exact, request("7"))
	if exact.Code != http.StatusConflict {
		t.Fatalf("exact mutation replay status = %d, want 409", exact.Code)
	}
	fresh := httptest.NewRecorder()
	handler.ServeHTTP(fresh, request("8"))
	if fresh.Code != http.StatusOK {
		t.Fatalf("fresh retained mutation replay status = %d, want 200", fresh.Code)
	}
	dropper := handler.(*acceptanceResponseDropHandler)
	dropper.mu.Lock()
	defer dropper.mu.Unlock()
	if acceptanceResponseDropRouteState(t, dropper.phaseFile, http.MethodPost+" /v1/mutations") != "done" {
		t.Fatalf("mutation response-drop route = %q, want done", acceptanceResponseDropRouteState(t, dropper.phaseFile, http.MethodPost+" /v1/mutations"))
	}
	if len(dropper.evidence) != 3 || dropper.evidence[0].outcome != "dropped" || dropper.evidence[1].outcome != "exact-replay" || dropper.evidence[2].outcome != "replay-accepted" {
		t.Fatalf("mutation response-drop evidence = %#v", dropper.evidence)
	}
	if dropper.evidence[0].sequence != "7" || dropper.evidence[1].sequence != "7" || dropper.evidence[2].sequence != "8" {
		t.Fatalf("mutation response-drop sequence evidence = %#v", dropper.evidence)
	}
}

func TestAcceptanceResponseDropSupportsTwoCountedStatusCycles(t *testing.T) {
	t.Setenv("PLAINPOST_ENV", "acceptance")
	t.Setenv("PLAINPOST_ACCEPTANCE_DROP_RESPONSES", "status:initial,status:restart")
	phaseFile := writeAcceptanceResponseDropPhase(t, "initial", map[string]string{http.MethodGet + " /v1/status": "armed"})
	call := 0
	var initialEvidence []acceptanceResponseDropEvidence
	handler := newAcceptanceResponseDropHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		call++
		switch call {
		case 2, 6:
			writer.WriteHeader(http.StatusConflict)
			_, _ = writer.Write([]byte(`{"type":"urn:plainpost:node-sequence-consumed","status":409}`))
		default:
			writer.WriteHeader(http.StatusNoContent)
		}
	}))
	for index, writer := range []http.ResponseWriter{
		httptest.NewRecorder(), httptest.NewRecorder(), httptest.NewRecorder(),
		httptest.NewRecorder(), httptest.NewRecorder(), httptest.NewRecorder(),
	} {
		if index == 3 {
			initialHandler := handler.(*acceptanceResponseDropHandler)
			initialHandler.mu.Lock()
			initialEvidence = append(initialEvidence, initialHandler.evidence...)
			initialHandler.mu.Unlock()
			ordinary := httptest.NewRecorder()
			handler.ServeHTTP(ordinary, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
			if ordinary.Code != http.StatusNoContent {
				t.Fatalf("ordinary post-initial status = %d, want %d", ordinary.Code, http.StatusNoContent)
			}
			writeAcceptanceResponseDropPhaseAtPath(t, phaseFile, "restart", map[string]string{http.MethodGet + " /v1/status": "armed"})
			// A restarted Node reconstructs the handler from the persisted phase;
			// it must not recreate the completed initial cycle from process memory.
			handler = newAcceptanceResponseDropHandler(handler.(*acceptanceResponseDropHandler).next)
		}
		request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
		sequence := []int{1, 1, 2, 3, 3, 4}[index]
		request.Header.Set("Plainpost-Signed-Request", `{"sequence":"`+strconv.Itoa(sequence)+`","bodySHA256":"cycle-body"}`)
		aborted := serveAcceptanceResponseDrop(t, handler, writer, request)
		if index == 0 || index == 3 {
			if !aborted {
				t.Fatalf("cycle %d qualifying response was not aborted", index)
			}
		}
	}
	dropper := handler.(*acceptanceResponseDropHandler)
	dropper.mu.Lock()
	defer dropper.mu.Unlock()
	evidence := append(initialEvidence, dropper.evidence...)
	if len(evidence) != 6 {
		t.Fatalf("counted cycle evidence = %#v", evidence)
	}
	for index, expected := range []string{"initial", "initial", "initial", "restart", "restart", "restart"} {
		if evidence[index].cycle != expected {
			t.Fatalf("cycle %d = %q, want %q", index, evidence[index].cycle, expected)
		}
	}
	for _, start := range []int{0, 3} {
		if evidence[start].outcome != "dropped" || evidence[start+1].outcome != "exact-replay" || evidence[start+2].outcome != "replay-accepted" {
			t.Fatalf("cycle outcomes at %d = %#v", start, evidence[start:start+3])
		}
		if evidence[start].sequence != evidence[start+1].sequence || evidence[start].bodySHA256 != evidence[start+1].bodySHA256 {
			t.Fatalf("cycle %d did not preserve exact replay request: %#v", start, evidence[start:start+2])
		}
		if evidence[start+2].sequence == evidence[start].sequence {
			t.Fatalf("cycle %d did not advance sequence: %#v", start, evidence[start:start+3])
		}
	}
	if acceptanceResponseDropRouteState(t, dropper.phaseFile, http.MethodGet+" /v1/status") != "done" {
		t.Fatalf("counted cycles remain armed: phase=%q", acceptanceResponseDropPhaseName(t, dropper.phaseFile))
	}
}

func TestAcceptanceResponseDropPreservesStrictReplayConflictAndLogsFreshCommit(t *testing.T) {
	t.Setenv("PLAINPOST_ENV", "acceptance")
	t.Setenv("PLAINPOST_ACCEPTANCE_DROP_RESPONSES", "assignment:initial")
	writeAcceptanceResponseDropPhase(t, "initial", map[string]string{http.MethodPut + " /v1/mailboxes/assignments": "armed"})
	seen := make(map[string]int)
	handler := newAcceptanceResponseDropHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var signed struct {
			Sequence string `json:"sequence"`
		}
		if err := json.Unmarshal([]byte(request.Header.Get("Plainpost-Signed-Request")), &signed); err != nil {
			t.Fatalf("decode signed request: %v", err)
		}
		seen[signed.Sequence]++
		switch {
		case signed.Sequence == "7" && seen[signed.Sequence] == 1:
			writer.WriteHeader(http.StatusNoContent)
		case signed.Sequence == "7":
			writer.Header().Set("Content-Type", "application/problem+json")
			writer.WriteHeader(http.StatusConflict)
			_, _ = writer.Write([]byte(`{"type":"urn:plainpost:node-sequence-consumed","status":409}`))
		case signed.Sequence == "8":
			writer.WriteHeader(http.StatusNoContent)
		default:
			writer.WriteHeader(http.StatusBadRequest)
		}
	}))
	request := func(sequence string) *http.Request {
		request := httptest.NewRequest(http.MethodPut, "/v1/mailboxes/assignments", nil)
		request.Header.Set("Plainpost-Signed-Request", `{"sequence":"`+sequence+`","bodySHA256":"same-body"}`)
		return request
	}
	if !serveAcceptanceResponseDrop(t, handler, httptest.NewRecorder(), request("7")) {
		t.Fatal("qualifying assignment response was not aborted")
	}
	replay, fresh := &strictDropWriter{}, &strictDropWriter{}
	handler.ServeHTTP(replay, request("7"))
	handler.ServeHTTP(fresh, request("8"))
	if replay.code != http.StatusConflict || fresh.code != http.StatusNoContent {
		t.Fatalf("strict replay/fresh statuses = %d/%d", replay.code, fresh.code)
	}
	dropper := handler.(*acceptanceResponseDropHandler)
	dropper.mu.Lock()
	defer dropper.mu.Unlock()
	if acceptanceResponseDropRouteState(t, dropper.phaseFile, http.MethodPut+" /v1/mailboxes/assignments") != "done" {
		t.Fatal("fresh committed sequence did not clear the replay arm")
	}
	if len(dropper.evidence) != 3 {
		t.Fatalf("response-drop evidence count = %d, want dropped/exact-replay/replay-accepted", len(dropper.evidence))
	}
	if dropper.evidence[0].sequence != "7" || dropper.evidence[1].sequence != "7" || dropper.evidence[2].sequence != "8" {
		t.Fatalf("response-drop sequence evidence = %#v", dropper.evidence)
	}
	if dropper.evidence[0].bodySHA256 != "same-body" || dropper.evidence[1].bodySHA256 != "same-body" || dropper.evidence[2].bodySHA256 != "same-body" {
		t.Fatalf("response-drop body digest evidence = %#v", dropper.evidence)
	}
}

func writeAcceptanceResponseDropPhase(t *testing.T, phase string, routes map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "response-drop-phase")
	writeAcceptanceResponseDropPhaseAtPath(t, path, phase, routes)
	t.Setenv("PLAINPOST_ACCEPTANCE_DROP_PHASE_FILE", path)
	return path
}

func writeAcceptanceResponseDropPhaseAtPath(t *testing.T, path, phase string, routes map[string]string) {
	t.Helper()
	lines := []string{"phase=" + phase}
	for _, route := range []string{http.MethodGet + " /v1/status", http.MethodPut + " /v1/mailboxes/assignments", http.MethodPost + " /v1/mutations"} {
		if state, ok := routes[route]; ok {
			lines = append(lines, route+"="+state)
		}
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func acceptanceResponseDropRouteState(t *testing.T, path, route string) string {
	t.Helper()
	phase, err := readAcceptanceResponseDropPhase(path)
	if err != nil {
		t.Fatal(err)
	}
	return phase.routes[route]
}

func acceptanceResponseDropPhaseName(t *testing.T, path string) string {
	t.Helper()
	phase, err := readAcceptanceResponseDropPhase(path)
	if err != nil {
		t.Fatal(err)
	}
	return phase.name
}

type strictDropWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func serveAcceptanceResponseDrop(t *testing.T, handler http.Handler, writer http.ResponseWriter, request *http.Request) (aborted bool) {
	t.Helper()
	defer func() {
		if recovered := recover(); recovered != nil {
			if recovered != http.ErrAbortHandler {
				panic(recovered)
			}
			aborted = true
		}
	}()
	handler.ServeHTTP(writer, request)
	return false
}

func (writer *strictDropWriter) Header() http.Header {
	if writer.header == nil {
		writer.header = make(http.Header)
	}
	return writer.header
}

func (writer *strictDropWriter) WriteHeader(code int) { writer.code = code }
func (writer *strictDropWriter) Write(body []byte) (int, error) {
	if writer.code == 0 {
		writer.code = http.StatusOK
	}
	return writer.body.Write(body)
}

// Reconfiguration must drain an already-dispatched owner call before it can
// retire that owner, then fence later calls until the replacement is fully
// built. Otherwise provider I/O could overlap a changed session owner.
func TestNodeClientAPIReconfigureDrainsOldMutationBeforeSwap(t *testing.T) {
	mutationEntered := make(chan struct{})
	releaseMutation := make(chan struct{})
	var enterOnce sync.Once
	oldMutation := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "old", State: "pending"}}
	oldMutation.mutationFn = func(context.Context, sessionauth.Principal, clientapi.MutationRequest) (clientapi.MutationResult, error) {
		enterOnce.Do(func() { close(mutationEntered) })
		<-releaseMutation
		return oldMutation.mutation, nil
	}
	api := newNodeClientAPI(nodeClientAPIDependencies{
		Reads:    &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "43"}},
		Controls: &nodeClientAPIServiceStub{},
		Mutation: oldMutation,
	})

	oldDone := make(chan error, 1)
	go func() {
		_, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{})
		oldDone <- err
	}()
	<-mutationEntered

	reloadEntered := make(chan struct{})
	releaseReload := make(chan struct{})
	replaceDone := make(chan error, 1)
	replaceStarted := make(chan struct{})
	newMutation := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "new", State: "pending"}}
	go func() {
		close(replaceStarted)
		replaceDone <- api.ReplaceMutation(context.Background(), func(context.Context) error {
			close(reloadEntered)
			<-releaseReload
			return nil
		}, func(context.Context) (clientapi.HTTPService, error) { return newMutation, nil })
	}()
	<-replaceStarted
	select {
	case <-reloadEntered:
		t.Fatal("reload began before the in-flight old mutation drained")
	case <-time.After(50 * time.Millisecond):
	}
	secondDone := make(chan struct {
		result clientapi.MutationResult
		err    error
	}, 1)
	go func() {
		result, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{})
		secondDone <- struct {
			result clientapi.MutationResult
			err    error
		}{result: result, err: err}
	}()
	select {
	case outcome := <-secondDone:
		if clientapi.ProblemCategory(outcome.err) != clientapi.ProblemUnavailable {
			t.Fatalf("mutation queued behind pending reconfigure = %#v, %v; want unavailable before old drain", outcome.result, outcome.err)
		}
	case <-time.After(time.Second):
		t.Fatal("mutation queued behind reconfigure instead of failing unavailable")
	}

	close(releaseMutation)
	if err := <-oldDone; err != nil {
		t.Fatalf("old mutation = %v", err)
	}
	<-reloadEntered
	if _, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("mutation after reconfigure began = %v, want unavailable", err)
	}
	close(releaseReload)
	if err := <-replaceDone; err != nil {
		t.Fatalf("reconfigure = %v", err)
	}
	result, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{})
	if err != nil || result.IdempotencyKey != "new" || oldMutation.mutationCalls != 1 || newMutation.mutationCalls != 1 {
		t.Fatalf("post-swap mutation = %#v, %v; old/new calls %d/%d", result, err, oldMutation.mutationCalls, newMutation.mutationCalls)
	}
}

func TestNodeClientAPIBuilderFailureStaysFencedUntilAssignmentRetry(t *testing.T) {
	reads := &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "44"}}
	controls := &nodeClientAPIServiceStub{}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: reads, Controls: controls, Mutation: &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "old", State: "pending"}}})
	if err := api.ReplaceMutation(context.Background(), func(context.Context) error { return nil }, func(context.Context) (clientapi.HTTPService, error) {
		return nil, errors.New("mutation assembly unavailable")
	}); err == nil {
		t.Fatal("mutation builder failure succeeded")
	}
	if _, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("mutation after builder failure = %v, want unavailable", err)
	}
	if _, err := api.Snapshot(context.Background(), sessionauth.Principal{}, clientapi.SnapshotRequest{Limit: 1}); err != nil || reads.snapshotCalls != 1 {
		t.Fatalf("cached snapshot after builder failure = %v; calls %d", err, reads.snapshotCalls)
	}
	newMutation := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "retry", State: "pending"}}
	controls.assignFn = func(ctx context.Context, _ sessionauth.Principal, _ clientapi.MailboxAssignmentsRequest) (clientapi.MailboxAssignmentsResult, error) {
		if err := api.ReplaceMutation(ctx, func(context.Context) error { return nil }, func(context.Context) (clientapi.HTTPService, error) { return newMutation, nil }); err != nil {
			return clientapi.MailboxAssignmentsResult{}, err
		}
		return clientapi.MailboxAssignmentsResult{Assignments: []clientapi.DiscoveredMailbox{}}, nil
	}
	if _, err := api.AssignMailbox(context.Background(), sessionauth.Principal{}, clientapi.MailboxAssignmentsRequest{}); err != nil {
		t.Fatalf("assignment retry = %v", err)
	}
	result, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{})
	if err != nil || result.IdempotencyKey != "retry" {
		t.Fatalf("mutation after assignment retry = %#v, %v", result, err)
	}
}

// A second reload request may arrive while the first is draining/rebuilding.
// It must fence mutation admission immediately, then keep it fenced across
// the first commit so a request cannot reach a short-lived owner generation
// between the two durable runtime configurations.
func TestNodeClientAPIQueuedReplacementNeverReopensMutationBetweenGenerations(t *testing.T) {
	oldMutation := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "old", State: "pending"}}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "45"}}, Controls: &nodeClientAPIServiceStub{}, Mutation: oldMutation})

	firstEntered, releaseFirst := make(chan struct{}), make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- api.ReplaceMutation(context.Background(), func(context.Context) error {
			close(firstEntered)
			<-releaseFirst
			return nil
		}, func(context.Context) (clientapi.HTTPService, error) {
			return &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "first", State: "pending"}}, nil
		})
	}()
	<-firstEntered

	secondAttempted, secondReloaded, releaseSecond := make(chan struct{}), make(chan struct{}), make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		close(secondAttempted)
		secondDone <- api.ReplaceMutation(context.Background(), func(context.Context) error {
			close(secondReloaded)
			<-releaseSecond
			return nil
		}, func(context.Context) (clientapi.HTTPService, error) {
			return &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "second", State: "pending"}}, nil
		})
	}()
	<-secondAttempted
	if _, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("mutation after queued replacement = %v, want unavailable", err)
	}

	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("first replacement = %v", err)
	}
	<-secondReloaded
	if _, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("mutation between replacement generations = %v, want unavailable", err)
	}
	close(releaseSecond)
	if err := <-secondDone; err != nil {
		t.Fatalf("second replacement = %v", err)
	}
	result, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{})
	if err != nil || result.IdempotencyKey != "second" {
		t.Fatalf("mutation after queued replacements = %#v, %v", result, err)
	}
}

func TestNodeClientAPIFailsClosedForMissingServices(t *testing.T) {
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	if _, err := api.Snapshot(context.Background(), sessionauth.Principal{}, clientapi.SnapshotRequest{Limit: 1}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("nil reads snapshot = %v, want unavailable", err)
	}
	if _, err := api.ConfigureGoogleAccount(context.Background(), sessionauth.Principal{}, clientapi.GoogleProvisionRequest{}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("nil controls provision = %v, want unavailable", err)
	}
	if _, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("nil mutation = %v, want unavailable", err)
	}
}

func TestNodeClientAPIDiagnosticsAreAcceptanceGatedAcrossMissingOwners(t *testing.T) {
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)

	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "")
	newDeferredNodeClientAPI().ServeHTTP(httptest.NewRecorder(), request)
	(&nodeClientAPI{}).ServeHTTP(httptest.NewRecorder(), request)
	if logs.Len() != 0 {
		t.Fatalf("disabled client API diagnostics = %q", logs.String())
	}

	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	newDeferredNodeClientAPI().ServeHTTP(httptest.NewRecorder(), request)
	(&nodeClientAPI{}).ServeHTTP(httptest.NewRecorder(), request)
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: &nodeClientAPIServiceStub{snapshotErr: errors.New("provider protocol")}})
	_, _ = api.Snapshot(context.Background(), sessionauth.Principal{}, clientapi.SnapshotRequest{Limit: 1})
	for _, stage := range []string{"stage=client-api-deferred", "stage=client-api-handler", "stage=client-api-snapshot"} {
		if !strings.Contains(logs.String(), stage) {
			t.Fatalf("enabled client API diagnostics = %q, want %s", logs.String(), stage)
		}
	}
}

type nodeClientAPIServiceStub struct {
	snapshot      clientapi.SnapshotPage
	snapshotErr   error
	draftState    clientapi.DraftState
	draftStateErr error
	mutation      clientapi.MutationResult
	google        clientapi.GoogleProvisionResult

	snapshotCalls, draftStateCalls, mutationCalls, googleCalls, assignmentCalls int
	mutationFn                                                                  func(context.Context, sessionauth.Principal, clientapi.MutationRequest) (clientapi.MutationResult, error)
	assignFn                                                                    func(context.Context, sessionauth.Principal, clientapi.MailboxAssignmentsRequest) (clientapi.MailboxAssignmentsResult, error)
}

func (stub *nodeClientAPIServiceStub) Snapshot(context.Context, sessionauth.Principal, clientapi.SnapshotRequest) (clientapi.SnapshotPage, error) {
	stub.snapshotCalls++
	return stub.snapshot, stub.snapshotErr
}
func (stub *nodeClientAPIServiceStub) ReadDraftState(context.Context, sessionauth.Principal, string) (clientapi.DraftState, error) {
	stub.draftStateCalls++
	return stub.draftState, stub.draftStateErr
}
func (*nodeClientAPIServiceStub) Deltas(context.Context, sessionauth.Principal, clientapi.DeltaRequest) (clientapi.DeltaPage, error) {
	return clientapi.DeltaPage{Changes: []clientapi.Change{}, Revision: "1"}, nil
}
func (*nodeClientAPIServiceStub) Search(context.Context, sessionauth.Principal, clientapi.SearchRequest) (clientapi.SearchPage, error) {
	return clientapi.SearchPage{Messages: []clientapi.Message{}, Revision: "1"}, nil
}
func (*nodeClientAPIServiceStub) Message(context.Context, sessionauth.Principal, clientapi.MessageRequest) (*clientapi.MessageResult, error) {
	return nil, nil
}
func (*nodeClientAPIServiceStub) OpenAttachment(context.Context, sessionauth.Principal, clientapi.AttachmentRequest) (*clientapi.AttachmentOpenResult, error) {
	return nil, nil
}
func (stub *nodeClientAPIServiceStub) ApplyMutation(ctx context.Context, principal sessionauth.Principal, request clientapi.MutationRequest) (clientapi.MutationResult, error) {
	stub.mutationCalls++
	if stub.mutationFn != nil {
		return stub.mutationFn(ctx, principal, request)
	}
	return stub.mutation, nil
}
func (stub *nodeClientAPIServiceStub) ConfigureGoogleAccount(context.Context, sessionauth.Principal, clientapi.GoogleProvisionRequest) (clientapi.GoogleProvisionResult, error) {
	stub.googleCalls++
	return stub.google, nil
}
func (stub *nodeClientAPIServiceStub) AssignMailbox(ctx context.Context, principal sessionauth.Principal, request clientapi.MailboxAssignmentsRequest) (clientapi.MailboxAssignmentsResult, error) {
	stub.assignmentCalls++
	if stub.assignFn != nil {
		return stub.assignFn(ctx, principal, request)
	}
	return clientapi.MailboxAssignmentsResult{Assignments: []clientapi.DiscoveredMailbox{}}, nil
}
func (*nodeClientAPIServiceStub) Status(context.Context, sessionauth.Principal, clientapi.StatusRequest) (clientapi.StatusResult, error) {
	return clientapi.StatusResult{Revision: "1", State: "ready"}, nil
}
func (*nodeClientAPIServiceStub) ReadMailboxAssignments(context.Context, sessionauth.Principal) (clientapi.MailboxAssignmentsResult, error) {
	return clientapi.MailboxAssignmentsResult{Assignments: []clientapi.DiscoveredMailbox{}}, nil
}
func (*nodeClientAPIServiceStub) Backup(context.Context, sessionauth.Principal, clientapi.BackupRequest) (clientapi.BackupOperationResult, error) {
	return clientapi.BackupOperationResult{State: "verified"}, nil
}
func (*nodeClientAPIServiceStub) Erase(context.Context, sessionauth.Principal, clientapi.EraseRequest) (clientapi.EraseOperationResult, error) {
	return clientapi.EraseOperationResult{State: "erased"}, nil
}

// An allowlisted request that crosses the injector without a drop records why
// in closed vocabulary only: phase cycle, route state, in-flight ownership,
// phase read error and the response class. Nothing request-derived is logged.
func TestAcceptanceResponseDropLogsWhyAnAllowlistedRequestWasNotDropped(t *testing.T) {
	t.Setenv("PLAINPOST_ENV", "acceptance")
	t.Setenv("PLAINPOST_ACCEPTANCE_DROP_RESPONSES", "status:initial")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	writeAcceptanceResponseDropPhase(t, "bootstrap", map[string]string{http.MethodGet + " /v1/status": "done"})
	status := http.StatusServiceUnavailable
	handler := newAcceptanceResponseDropHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(status)
	}))
	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	request.Header.Set("Plainpost-Signed-Request", `{"sequence":"secret-sequence-marker"}`)
	handler.ServeHTTP(httptest.NewRecorder(), request)
	dropper := handler.(*acceptanceResponseDropHandler)
	writeAcceptanceResponseDropPhaseAtPath(t, dropper.phaseFile, "initial", map[string]string{http.MethodGet + " /v1/status": "armed"})
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/snapshot", nil))

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	var skipped []map[string]any
	for _, line := range lines {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil && entry["msg"] == "acceptance-response-drop-skipped" {
			skipped = append(skipped, entry)
		}
	}
	if len(skipped) != 2 {
		t.Fatalf("skip diagnostics = %d, want one per allowlisted non-drop: %s", len(skipped), logs.String())
	}
	if skipped[0]["cycle"] != "bootstrap" || skipped[0]["route_state"] != "done" || skipped[0]["in_flight"] != false || skipped[0]["phase_error"] != "none" {
		t.Fatalf("disarmed diagnostic = %#v", skipped[0])
	}
	if skipped[1]["cycle"] != "initial" || skipped[1]["route_state"] != "armed" || skipped[1]["status_class"] != "5xx" {
		t.Fatalf("non-qualifying diagnostic = %#v", skipped[1])
	}
	if strings.Contains(logs.String(), "secret-sequence-marker") {
		t.Fatal("diagnostic logged request-derived data")
	}
}

// slowDrainMutation is a mutation generation whose in-flight runs take a while to end.
type slowDrainMutation struct {
	*nodeClientAPIServiceStub
	drain time.Duration
}

func (service slowDrainMutation) DrainMutationRuns(ctx context.Context) error {
	select {
	case <-time.After(service.drain):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// NL-1: a replacement is the Node's work once it has taken the old generation down. It does not run on its caller's
// budget: a provider import's request context is short, and the drain of the old generation's runs alone can outlast
// it. On the caller's context the reload then failed before it had done anything, and mail actions stayed off.
func TestAReplacementDoesNotRunOnItsCallersBudget(t *testing.T) {
	old := slowDrainMutation{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}, drain: 150 * time.Millisecond}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: &nodeClientAPIServiceStub{}, Controls: &nodeClientAPIServiceStub{}, Mutation: old})
	request, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	replacement := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "new", State: "pending"}}
	err := api.ReplaceMutation(request, func(ctx context.Context) error { return ctx.Err() },
		func(context.Context) (clientapi.HTTPService, error) { return replacement, nil })
	if err != nil {
		t.Fatalf("a replacement whose caller ran out of time = %v, want it finished", err)
	}
	if result, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{}); err != nil || result.IdempotencyKey != "new" {
		t.Fatalf("mutation after the replacement = %#v, %v", result, err)
	}
}

// NL-1: a failed replacement leaves no mutation generation, so every mail action answers unavailable. It is retried
// in the background until one is published; nothing used to retry it, and the Node's mail actions stayed off until
// the next import or restart.
func TestAFailedReplacementIsRetriedUntilMailActionsAreBack(t *testing.T) {
	previous := replacementRetryDelay
	replacementRetryDelay = func(int) time.Duration { return 5 * time.Millisecond }
	t.Cleanup(func() { replacementRetryDelay = previous })
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: &nodeClientAPIServiceStub{}, Controls: &nodeClientAPIServiceStub{}, Mutation: &nodeClientAPIServiceStub{}})
	var reloads atomic.Int32
	replacement := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "new", State: "pending"}}
	err := api.ReplaceMutation(context.Background(), func(context.Context) error {
		if reloads.Add(1) <= 3 {
			return errors.New("provider views could not be loaded")
		}
		return nil
	}, func(context.Context) (clientapi.HTTPService, error) { return replacement, nil })
	if err == nil {
		t.Fatal("the failed reload was not reported to its caller")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		result, err := api.ApplyMutation(context.Background(), sessionauth.Principal{}, clientapi.MutationRequest{})
		if err == nil && result.IdempotencyKey == "new" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mail actions never came back after the failed reload: %v (%d reloads)", err, reloads.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := reloads.Load(); got != 4 {
		t.Fatalf("reloads = %d, want 4: three failures, then the one that published", got)
	}
}
