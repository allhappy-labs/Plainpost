package main

import (
	"bytes"
	"context"
	"errors"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/snooze"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Node registers snooze with every dependency it needs on the real assembly. A nil sync
// fence leaves a return whose folder isn't synced yet retrying until the rescue, a nil
// silencer means returns never push, nil sender checks mean nothing ever wakes: each is a
// silent failure, so each is asserted here. Snooze is not advertised before Task 11.
func TestNodeRegistersSnoozeWithEveryDependency(t *testing.T) {
	repository := &nodepostgres.Repository{}
	platform := newNodePlatform(repository)

	registered, ok := platform.Scheduler.Handler(scheduler.KindSnoozeReturn)
	handler, isReturn := registered.(*snooze.ReturnHandler)
	if !ok || !isReturn {
		t.Fatalf("snooze_return resolves to %T, %t", registered, ok)
	}
	if handler.Sync == nil || handler.Silencer == nil || handler.Status == nil || handler.Snoozes == nil || handler.Folders == nil ||
		handler.Actions == nil || handler.Tx == nil || handler.Events == nil || handler.Nudge == nil || handler.Now == nil {
		t.Fatalf("return handler dependencies = %#v", handler)
	}
	if _, isPlatform := handler.Sync.(platformRuntime); !isPlatform {
		t.Fatalf("the return's sync fence is %T, want the platform's runtime handle", handler.Sync)
	}
	if silencer, isRepository := handler.Silencer.(*nodepostgres.Repository); !isRepository || silencer != repository {
		t.Fatalf("the return's silencer is %T", handler.Silencer)
	}
	if queue, isQueue := handler.Actions.(ingest.ActionQueue); !isQueue || queue.Lane == nil {
		t.Fatalf("the return queues on %T, want the platform's action queue", handler.Actions)
	}

	var names []string
	var wake *snooze.WakeHook
	for _, hook := range platform.Ingest.Hooks() {
		names = append(names, hook.Name())
		if found, isWake := hook.(*snooze.WakeHook); isWake {
			wake = found
		}
	}
	if !slices.Equal(names, []string{"follow_up_replies", "rules", snooze.WakeHookName}) {
		t.Fatalf("ingest hooks = %v", names)
	}
	if wake == nil || wake.Senders == nil || wake.Snoozes == nil || wake.Jobs == nil || wake.Now == nil {
		t.Fatalf("wake hook = %#v", wake)
	}
	if senders, isRepository := wake.Senders.(*nodepostgres.Repository); !isRepository || senders != repository {
		t.Fatalf("the wake hook's sender checks are %T", wake.Senders)
	}

	worker := platform.snoozeFolders
	if worker == nil || worker.Status == nil || worker.Now == nil || worker.Snoozes == nil || worker.Actions == nil || worker.Jobs == nil || worker.Tx == nil {
		t.Fatalf("folder worker = %#v", worker)
	}
	ensurer, isEnsurer := worker.Ensurer.(*snooze.FolderEnsurer)
	if !isEnsurer || ensurer.Folders == nil || ensurer.Lane == nil || ensurer.SyncsNewFolders == nil || ensurer.Timeout <= 0 {
		t.Fatalf("folder ensurer = %#v", worker.Ensurer)
	}
	if _, isPlatform := ensurer.Runtime.(platformRuntime); !isPlatform {
		t.Fatalf("the ensurer reconfigures %T, want the platform's runtime handle", ensurer.Runtime)
	}

	for _, capability := range snooze.Capabilities {
		if !slices.Contains(nodeFeatures(tenant.Single), capability) {
			t.Fatalf("%s is not advertised although snooze is assembled", capability)
		}
	}
}

// Snooze reaches the runtime the workers were started with: before that, its reconfiguration
// and sync fence are unavailable (the ensurer and the return retry), and the folder ensurer's
// lane reports that nothing started.
func TestNodeSnoozeUsesTheStartedRuntime(t *testing.T) {
	platform := newNodePlatform(nil)
	account, box := laneTestIDs(t)
	if err := platform.syncRuntime.Reconfigure(context.Background(), account); !errors.Is(err, errPlatformRuntimeUnavailable) {
		t.Fatalf("reconfigure before the workers = %v", err)
	}
	if err := platform.syncRuntime.RequestProviderSync(context.Background(), account); !errors.Is(err, errPlatformRuntimeUnavailable) {
		t.Fatalf("sync before the workers = %v", err)
	}
	ensurer := platform.snoozeFolders.Ensurer.(*snooze.FolderEnsurer)
	if err := ensurer.Lane(context.Background(), account, box, nil); !errors.Is(err, ingest.ErrMailboxUnavailable) {
		t.Fatalf("the ensurer's lane before the workers = %v", err)
	}

	var reconfigured, synced []identity.AccountID
	lifetime, cancel := context.WithCancel(context.Background())
	cancel() // the scheduler worker started here returns at once
	platform.startWorkers(lifetime, nodePlatformWorkerDependencies{
		Account: account, Repository: &nodepostgres.Repository{},
		Reconfigure: func(_ context.Context, id identity.AccountID) error {
			reconfigured = append(reconfigured, id)
			return nil
		},
		ProviderSync: func(_ context.Context, id identity.AccountID) error { synced = append(synced, id); return nil },
	})
	if err := platform.syncRuntime.Reconfigure(context.Background(), account); err != nil || len(reconfigured) != 1 {
		t.Fatalf("reconfigure = %v, %v", err, reconfigured)
	}
	if err := platform.syncRuntime.RequestProviderSync(context.Background(), account); err != nil || len(synced) != 1 {
		t.Fatalf("sync = %v, %v", err, synced)
	}
	// A later lifetime started without them never reaches the earlier lifetime's runtime.
	next, cancelNext := context.WithCancel(context.Background())
	cancelNext()
	platform.startWorkers(next, nodePlatformWorkerDependencies{Account: account, Repository: &nodepostgres.Repository{}})
	if err := platform.syncRuntime.Reconfigure(context.Background(), account); !errors.Is(err, errPlatformRuntimeUnavailable) || len(reconfigured) != 1 {
		t.Fatalf("reconfigure in a lifetime without a runtime = %v, %v", err, reconfigured)
	}
	if err := platform.syncRuntime.RequestProviderSync(context.Background(), account); !errors.Is(err, errPlatformRuntimeUnavailable) || len(synced) != 1 {
		t.Fatalf("sync in a lifetime without a runtime = %v, %v", err, synced)
	}
}

// Every route a snooze client uses, through the real nodeClientAPI handler (a missing forwarder
// answers 503 although the services implement it): scheduling, Change Time, Unsnooze and Undo
// are signed mutations, and the Snoozed mailbox lists the snooze_return jobs.
func TestRealNodeClientAPIServesTheSnoozeRoutes(t *testing.T) {
	probe := &routeProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}, reached: map[string]int{}}
	mutation := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "op-1", State: "applied"}}
	ready := func(context.Context) error { return nil }
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: probe, Controls: probe, Mutation: mutation, ClientAPIReady: ready, MutationReady: ready})
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000801")
	client, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000803")
	verifier := &routeVerifier{principal: sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: 2}}
	handler := sessionauth.Middleware(verifier, sessionauth.NewSequenceWindow())(api)

	const mailboxID = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
	operation, err := clientapi.EncodeOperationV2(clientapi.Operation{Signature: bytes.Repeat([]byte{1}, 64), Unsigned: clientapi.UnsignedOperation{Actor: activity.Human(),
		AccountID: account.String(), ClientID: client.String(), NodeID: node.String(), TrustEpoch: "2", AuthorityEpoch: "1",
		LogicalMailboxID: identity.LogicalMailboxID(bytes.Repeat([]byte{9}, 32)), IdempotencyKey: "op-1", IssuedAt: "2026-10-17T09:00:00Z",
		Variant: clientapi.OperationVariant{Kind: "schedule_job", JobID: "sjob-1", JobKind: scheduler.KindSnoozeReturn, DueAt: "2026-10-19T09:00:00Z",
			JobPayload: []byte(`{"message_id":"m2"}`)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	schedule, err := clientapi.EncodeMutationRequestV1(clientapi.MutationRequest{CanonicalOperation: operation})
	if err != nil {
		t.Fatal(err)
	}
	routes := []struct{ name, method, path, body string }{
		{"jobs", http.MethodPost, "/v1/scheduled-jobs/read", `{"jobKind":"snooze_return","kind":"node-sync.scheduled-jobs-read-request.v1","logicalMailboxID":"` + mailboxID + `"}`},
		{"mutation", http.MethodPost, "/v1/mutations", string(schedule)},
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
	if probe.reached["jobs"] != 1 || mutation.mutationCalls != 1 {
		t.Errorf("reached the services: jobs %d, mutations %d", probe.reached["jobs"], mutation.mutationCalls)
	}
}
