package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/changefeed"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Production has exactly one immutable Gmail opener. Runtime session creation
// and temporary Google Setup discovery receive that identical pointer, so the
// process cannot create independently configurable OAuth paths.
func TestNodeRuntimeAssemblySharesOneOpenerWithRuntimeAndGoogleSetup(t *testing.T) {
	opener := &provider.Opener{}
	var runtimeOpener *provider.Opener
	var googleOpener provider.GoogleSetupSessionOpener
	openers := 0
	google := &nodeAssemblyGoogleSetup{}
	assembly, err := newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{
		Config:       config.Config{GoogleOAuthClientID: "client.apps.googleusercontent.com", GoogleOAuthRedirectURI: "https://node.example.test/oauth/google", GmailOAuth: true},
		Repository:   &nodepostgres.Repository{},
		SecretStore:  nodeAssemblySecretStore{},
		Reconfigurer: nodeAssemblyReconfigurer{},
		Factories: nodeRuntimeAssemblyFactories{
			NewOpener: func(_, desktop provider.GoogleOAuthRuntimeConfig) (*provider.Opener, error) {
				if desktop.ClientID != "" || desktop.ClientSecretLoader != nil {
					t.Fatalf("desktop OAuth config = %#v, want absent without a Desktop client", desktop)
				}
				openers++
				return opener, nil
			},
			NewRuntime: func(dependencies nodesync.RuntimeDependencies) (nodeClientAPIRuntime, error) {
				value, ok := dependencies.SessionFactory.(*provider.Opener)
				if !ok {
					t.Fatalf("runtime SessionFactory = %T, want *provider.Opener", dependencies.SessionFactory)
				}
				if dependencies.GoogleOAuth.ClientID != "client.apps.googleusercontent.com" || dependencies.GoogleOAuth.ClientSecretLoader != nil {
					t.Fatalf("runtime OAuth config = %#v, want configured public-client policy", dependencies.GoogleOAuth)
				}
				runtimeOpener = value
				return &nodeClientAssemblyRuntime{}, nil
			},
			NewGoogleSetup: func(googleConfig provider.GoogleOAuthConfig, _ *http.Client, loader provider.GoogleClientSecretLoader, _ secrets.SecretStore, _ provider.GoogleSetupRepository, _ provider.GoogleRuntimeReconfigurer, sessionOpener provider.GoogleSetupSessionOpener) (clientapi.GoogleSetup, error) {
				if googleConfig != (provider.GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}) || loader != nil {
					t.Fatalf("Google setup config/loader = %#v/%p, want configured public client and nil loader", googleConfig, loader)
				}
				googleOpener = sessionOpener
				return google, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("runtime assembly = %v", err)
	}
	if openers != 1 || assembly.Opener != opener || runtimeOpener != opener || googleOpener != opener || assembly.Google != google {
		t.Fatalf("opener graph = opens %d assembly=%p runtime=%p google=%p setup=%#v", openers, assembly.Opener, runtimeOpener, googleOpener, assembly.Google)
	}
}

// Runtime.AfterBootstrap receives the attachment repository it just started.
// The assembler must build one capability service around that exact returned
// repository, then bind the authenticated Fence, current owner snapshot, and
// recovery wake only to the dynamic mutation service. Zero owners remain a
// valid stable assembly, and later assignment-driven reconfigure rebuilds the
// dynamic service from a fresh owner snapshot.
func TestNodeClientAPIAfterBootstrapAssemblyUsesExactOwnersCapabilityAndFence(t *testing.T) {
	account, err := identity.ParseAccountID("40000000-0000-4000-8000-000000000981")
	if err != nil {
		t.Fatal(err)
	}
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	sentinel, err := nodesync.NewSessionOwner(logical, nodeAssemblyProviderSession{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sentinel.Close() })
	runtime := &nodeClientAssemblyRuntime{nextOwners: []*nodesync.SessionOwner{sentinel}}
	authority := &nodeClientAssemblyAuthority{}
	api.SetMutationAuthority(authority)
	currentAuthority := &staticTrustHead{Revision: 1}
	api.SetCurrentAuthority(currentAuthority)
	attachments := &attachment.Repository{}
	capability := &attachment.CapabilityService{}
	stable := &clientapi.Service{}
	mutation := &clientapi.Service{}
	capabilityCalls, stableCalls, mutationCalls := 0, 0, 0
	var gotAttachmentRepository attachment.AttachmentRepository
	var gotStable clientapi.RuntimeServiceDependencies
	var gotMutation clientapi.RuntimeMutationDependencies
	builders := nodeClientAPIAssemblyBuilders{
		NewCapability: func(_ attachment.CapabilityStore, repository attachment.AttachmentRepository) (clientapi.AttachmentCapabilities, error) {
			capabilityCalls++
			gotAttachmentRepository = repository
			return capability, nil
		},
		NewStable: func(dependencies clientapi.RuntimeServiceDependencies) (*clientapi.Service, error) {
			stableCalls++
			gotStable = dependencies
			return stable, nil
		},
		NewMutation: func(dependencies clientapi.RuntimeMutationDependencies) (*clientapi.Service, error) {
			mutationCalls++
			gotMutation = dependencies
			return mutation, nil
		},
	}
	if api.handler != nil {
		t.Fatal("deferred API handler configured before Runtime.AfterBootstrap")
	}
	importer := &provider.ProviderImport{}
	platform := &nodePlatform{Scheduler: scheduler.NewRegistry()}
	changes := changefeed.New()
	if err := assembleNodeClientAPI(nodeClientAPIAssemblyDependencies{API: api, Account: account, Repository: &nodepostgres.Repository{}, SecretStore: nodeAssemblySecretStore{}, Attachments: attachments, Runtime: runtime, Google: &nodeAssemblyGoogleSetup{}, ProviderImport: importer, Platform: platform, Changes: changes}, builders); err != nil {
		t.Fatalf("after-bootstrap assembly = %v", err)
	}
	if gotStable.ProviderImport != importer {
		t.Fatalf("stable service provider import = %#v, want the assembled importer", gotStable.ProviderImport)
	}
	if gotStable.Changes != changes {
		t.Fatalf("stable service change feed = %p, want the process feed %p", gotStable.Changes, changes)
	}
	if capabilityCalls != 1 || gotAttachmentRepository != attachments || stableCalls != 1 || gotStable.Attachments != capability || gotStable.StrictReady != runtime || gotStable.CurrentAuthority != currentAuthority || mutationCalls != 1 || len(gotMutation.Owners) != 0 || gotMutation.Authority != authority || gotMutation.DraftCleanup != runtime || gotMutation.WakeRecovery == nil || api.handler == nil {
		t.Fatalf("bootstrap graph = capability=%d repo=%p stable=%d deps=%#v mutation=%d deps=%#v handler=%T", capabilityCalls, gotAttachmentRepository, stableCalls, gotStable, mutationCalls, gotMutation, api.handler)
	}
	if gotMutation.Scheduler != platform.Scheduler {
		t.Fatalf("mutation service scheduler = %p, want the platform registry %p", gotMutation.Scheduler, platform.Scheduler)
	}
	gotMutation.WakeRecovery()
	if runtime.wakes != 1 {
		t.Fatalf("mutation wake calls = %d, want one runtime wake", runtime.wakes)
	}

	if err := api.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("assignment-driven reconfigure = %v", err)
	}
	if gotMutation.Scheduler != platform.Scheduler {
		t.Fatalf("a reconfigured mutation service lost the scheduler registry: %p", gotMutation.Scheduler)
	}
	if runtime.reconfigureCalls != 1 || mutationCalls != 2 || gotMutation.Authority != authority || len(gotMutation.Owners) != 1 || gotMutation.Owners[0] != sentinel {
		t.Fatalf("reconfigure graph = runtime=%d mutation=%d deps=%#v", runtime.reconfigureCalls, mutationCalls, gotMutation)
	}
}

// Auth configuration must publish the actual currentauthority Fence as the
// only mutation-verification capability before Runtime can invoke its
// AfterBootstrap callback. The coordinator retains that exact object for the
// clientapi dynamic mutation constructor; no second verifier is assembled.
func TestDeferredClientAuthPublishesExactFenceToNodeClientAPIBeforeBootstrap(t *testing.T) {
	fence := &accounttrust.Authorizer{}
	auth := &deferredClientAuth{}
	auth.publishConfigured(&nodeClientHTTPVerifier{}, sessionauth.NewSequenceWindow(), fence, fence)
	if got := auth.MutationAuthority(); got != fence {
		t.Fatalf("published mutation authority = %p, want exact fence %p", got, fence)
	}
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	api.SetMutationAuthority(auth.MutationAuthority())
	if got := api.MutationAuthority(); got != fence {
		t.Fatalf("node API mutation authority = %p, want exact fence %p", got, fence)
	}
}

// The callback installed into RuntimeDependencies is the only point that can
// start attachment policy and configure the deferred HTTP API. It must use the
// repository returned from that Start call, and it must run only after the
// auth Fence has already been published to the coordinator.
func TestCapturedRuntimeAfterBootstrapStartsAttachmentsThenConfiguresDeferredAPI(t *testing.T) {
	account, err := identity.ParseAccountID("40000000-0000-4000-8000-000000000982")
	if err != nil {
		t.Fatal(err)
	}
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	fence := &accounttrust.Authorizer{}
	api.SetMutationAuthority(fence)
	attachments := &nodeAssemblyAttachmentLifecycle{repository: &attachment.Repository{}}
	source := nodeAssemblyPartSource{}
	runtime := &nodeClientAssemblyRuntime{}
	var calendarRuntime *clientapi.CalendarRuntime
	callback := newNodeClientAfterBootstrap(nodeClientAfterBootstrapDependencies{API: api, Attachments: attachments, Source: source, Assembly: nodeClientAPIAssemblyDependencies{API: api, Account: account, Repository: &nodepostgres.Repository{}, SecretStore: nodeAssemblySecretStore{}, Runtime: runtime, Google: &nodeAssemblyGoogleSetup{}}, Builders: nodeClientAPIAssemblyBuilders{
		NewCapability: func(_ attachment.CapabilityStore, repository attachment.AttachmentRepository) (clientapi.AttachmentCapabilities, error) {
			if repository != attachments.repository {
				t.Fatalf("capability repository = %p, want Start result %p", repository, attachments.repository)
			}
			return &attachment.CapabilityService{}, nil
		},
		NewStable: func(dependencies clientapi.RuntimeServiceDependencies) (*clientapi.Service, error) {
			calendarRuntime = dependencies.Calendar
			return &clientapi.Service{}, nil
		},
		NewMutation: func(dependencies clientapi.RuntimeMutationDependencies) (*clientapi.Service, error) {
			if dependencies.Authority != fence {
				t.Fatalf("mutation authority = %p, want published fence %p", dependencies.Authority, fence)
			}
			return &clientapi.Service{}, nil
		},
	}})
	var captured func(context.Context, identity.AccountID) error
	_, err = newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{Config: config.Config{}, Repository: &nodepostgres.Repository{}, SecretStore: nodeAssemblySecretStore{}, AfterBootstrap: callback, Factories: nodeRuntimeAssemblyFactories{
		NewOpener: func(_, _ provider.GoogleOAuthRuntimeConfig) (*provider.Opener, error) { return &provider.Opener{}, nil },
		NewRuntime: func(dependencies nodesync.RuntimeDependencies) (nodeClientAPIRuntime, error) {
			captured = dependencies.AfterBootstrap
			return runtime, nil
		},
	}})
	if err != nil {
		t.Fatalf("runtime assembly = %v", err)
	}
	if captured == nil || api.handler != nil || attachments.starts != 0 {
		t.Fatalf("before callback: handler=%T starts=%d captured=%t", api.handler, attachments.starts, captured != nil)
	}
	err = captured(context.Background(), account)
	// The callback starts calendar workers bound to its lifetime; stop and wait
	// for them so they cannot write to a later test's slog sink.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if stopErr := calendarRuntime.StopWorkers(ctx); stopErr != nil {
			t.Errorf("stop calendar workers = %v", stopErr)
		}
	})
	if err != nil {
		t.Fatalf("captured after bootstrap = %v", err)
	}
	if attachments.starts != 1 || attachments.account != account || attachments.source != source || api.handler == nil {
		t.Fatalf("after bootstrap: starts=%d account=%v source=%T handler=%T", attachments.starts, attachments.account, attachments.source, api.handler)
	}
}

func TestAfterBootstrapReportsAttachmentStartStageAndCauseOnlyToAcceptanceDiagnostics(t *testing.T) {
	resetStartupStageLogLimiter(t)
	previous := slog.Default()
	var logs lockedLogBuffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	account, err := identity.ParseAccountID("40000000-0000-4000-8000-000000000983")
	if err != nil {
		t.Fatal(err)
	}
	attachments := &nodeAssemblyAttachmentLifecycle{startErr: errors.New("persistent attachment checkpoint unavailable")}
	callback := newNodeClientAfterBootstrap(nodeClientAfterBootstrapDependencies{API: newNodeClientAPI(nodeClientAPIDependencies{}), Attachments: attachments, Source: nodeAssemblyPartSource{}})
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "")
	if err := callback(context.Background(), account); err == nil {
		t.Fatal("attachment start unexpectedly succeeded")
	}
	if !strings.Contains(logs.String(), "stage=attachment-start") || strings.Contains(logs.String(), "persistent attachment checkpoint unavailable") {
		t.Fatalf("attachment start failure = %q, want the stage without the cause", logs.String())
	}
	resetStartupStageLogLimiter(t)
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	if err := callback(context.Background(), account); err == nil {
		t.Fatal("attachment start unexpectedly succeeded")
	}
	if !strings.Contains(logs.String(), "stage=attachment-start") || !strings.Contains(logs.String(), "persistent attachment checkpoint unavailable") {
		t.Fatalf("attachment diagnostic = %q", logs.String())
	}
}

func TestAfterBootstrapReportsAttachmentQuotaBelowUsagePlainly(t *testing.T) {
	account, err := identity.ParseAccountID("40000000-0000-4000-8000-000000000984")
	if err != nil {
		t.Fatal(err)
	}
	below := &attachment.QuotaBelowUsageError{ConfiguredBytes: 104857600, StoredBytes: 157286400}
	attachments := &nodeAssemblyAttachmentLifecycle{startErr: below}
	callback := newNodeClientAfterBootstrap(nodeClientAfterBootstrapDependencies{API: newNodeClientAPI(nodeClientAPIDependencies{}), Attachments: attachments, Source: nodeAssemblyPartSource{}})
	err = callback(context.Background(), account)
	if !errors.Is(err, attachment.ErrQuotaBelowUsage) {
		t.Fatalf("attachment start = %v, want ErrQuotaBelowUsage", err)
	}
	message := err.Error()
	for _, want := range []string{"configured attachment quota", "below the bytes already stored", "104857600", "157286400"} {
		if !strings.Contains(message, want) {
			t.Fatalf("startup error %q does not say %q", message, want)
		}
	}
	if strings.Contains(message, "unavailable") || strings.Contains(message, account.String()) {
		t.Fatalf("startup error %q is generic or names the account", message)
	}
}

// The outer base admission is published only after restore and auth setup in
// runNode. It keeps database and key-store failure fail-closed but deliberately
// excludes strict Runtime.Ready so blocked durable recovery can authenticate an
// exact mutation and let its own post-auth gate decide admission.
func TestNodeClientBaseAdmissionRequiresDatabaseAndSecretStoreNotStrictRuntime(t *testing.T) {
	if err := newNodeClientBaseAdmission(alwaysReady{}, alwaysReady{}).Ready(context.Background()); err != nil {
		t.Fatalf("base admission = %v", err)
	}
	databaseDown := errors.New("database unavailable")
	if err := newNodeClientBaseAdmission(failingCheck{err: databaseDown}, alwaysReady{}).Ready(context.Background()); !errors.Is(err, databaseDown) {
		t.Fatalf("database base admission = %v", err)
	}
	keysDown := errors.New("key store unavailable")
	if err := newNodeClientBaseAdmission(alwaysReady{}, failingCheck{err: keysDown}).Ready(context.Background()); !errors.Is(err, keysDown) {
		t.Fatalf("secret-store base admission = %v", err)
	}
	// A strict provider baseline failure is intentionally not supplied to this
	// constructor: it belongs only to /readyz and Status' degraded state.
}

func TestNodeClientBaseAdmissionDiagnosticsClassify503CausesWithoutErrorText(t *testing.T) {
	previous := slog.Default()
	var logs lockedLogBuffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	baseCases := []struct {
		name          string
		repositoryErr error
		secretErr     error
		ctx           context.Context
		want          []string
		secret        string
	}{
		{name: "repository", repositoryErr: errors.New("repository-private-marker"), ctx: context.Background(), want: []string{"stage=base-client-admission", "dependency=repository", "failure_class=repository_not_ready", "context_class=active"}, secret: "repository-private-marker"},
		{name: "secret store", secretErr: errors.New("secret-private-marker"), ctx: context.Background(), want: []string{"stage=base-client-admission", "dependency=secret-store", "failure_class=secret_store_not_ready", "context_class=active"}, secret: "secret-private-marker"},
		{name: "deadline", repositoryErr: context.DeadlineExceeded, ctx: context.Background(), want: []string{"stage=base-client-admission", "dependency=repository", "failure_class=timeout", "context_class=deadline"}},
	}
	for _, fixture := range baseCases {
		t.Run(fixture.name, func(t *testing.T) {
			before := logs.Len()
			if err := newNodeClientBaseAdmission(failingCheck{err: fixture.repositoryErr}, failingCheck{err: fixture.secretErr}).Ready(fixture.ctx); err == nil {
				t.Fatal("base admission unexpectedly succeeded")
			}
			value := logs.String()[before:]
			for _, marker := range fixture.want {
				if !strings.Contains(value, marker) {
					t.Fatalf("diagnostic = %q, missing %q", value, marker)
				}
			}
			if fixture.secret != "" && strings.Contains(value, fixture.secret) {
				t.Fatalf("diagnostic leaked dependency error text: %q", value)
			}
		})
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	before := logs.Len()
	if err := newNodeClientBaseAdmission(alwaysReady{}, alwaysReady{}).Ready(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled base admission = %v, want context canceled", err)
	}
	value := logs.String()[before:]
	for _, marker := range []string{"stage=base-client-admission", "dependency=request", "failure_class=canceled", "context_class=canceled"} {
		if !strings.Contains(value, marker) {
			t.Fatalf("cancel diagnostic = %q, missing %q", value, marker)
		}
	}
}

type nodeAssemblySecretStore struct{}

func (nodeAssemblySecretStore) Put(context.Context, secrets.SecretRef, []byte) error { return nil }
func (nodeAssemblySecretStore) Get(context.Context, secrets.SecretRef) ([]byte, error) {
	return nil, secrets.ErrNotFound
}
func (nodeAssemblySecretStore) Delete(context.Context, secrets.SecretRef) error  { return nil }
func (nodeAssemblySecretStore) Rotate(context.Context, secrets.KeyVersion) error { return nil }

type nodeAssemblyReconfigurer struct{}

func (nodeAssemblyReconfigurer) Reconfigure(context.Context, identity.AccountID) error { return nil }

type nodeAssemblyGoogleSetup struct{}

func (nodeAssemblyGoogleSetup) ProvisionGoogle(context.Context, identity.AccountID, provider.GoogleAuthorizationCode) (provider.GoogleProvisionResult, error) {
	return provider.GoogleProvisionResult{Mailboxes: []provider.GoogleDiscoveredMailbox{}}, nil
}
func (nodeAssemblyGoogleSetup) AssignGoogleMailboxes(context.Context, identity.AccountID, []provider.GoogleMailboxAssignment) ([]provider.GoogleDiscoveredMailbox, error) {
	return []provider.GoogleDiscoveredMailbox{}, nil
}

type nodeClientAssemblyRuntime struct {
	reconfigureCalls int
	wakes            int
	owners           []*nodesync.SessionOwner
	nextOwners       []*nodesync.SessionOwner
}

func (*nodeClientAssemblyRuntime) Run(context.Context) error            { select {} }
func (*nodeClientAssemblyRuntime) Ready(context.Context) error          { return nil }
func (*nodeClientAssemblyRuntime) ServingReady(context.Context) error   { return nil }
func (*nodeClientAssemblyRuntime) ClientAPIReady(context.Context) error { return nil }
func (*nodeClientAssemblyRuntime) MutationReady(context.Context) error  { return nil }
func (*nodeClientAssemblyRuntime) RequestProviderSync(context.Context, identity.AccountID) error {
	return nil
}
func (*nodeClientAssemblyRuntime) RequestMailboxReconcile(identity.AccountID, provider.MailboxRef) bool {
	return false
}
func (*nodeClientAssemblyRuntime) AttachmentPartSource() attachment.PartSource {
	return nodeAssemblyPartSource{}
}
func (runtime *nodeClientAssemblyRuntime) CurrentSessionOwners() []*nodesync.SessionOwner {
	return append([]*nodesync.SessionOwner(nil), runtime.owners...)
}
func (runtime *nodeClientAssemblyRuntime) WakeRecovery() { runtime.wakes++ }
func (*nodeClientAssemblyRuntime) BeginMutation(context.Context) (func(), error) {
	return func() {}, nil
}
func (*nodeClientAssemblyRuntime) EnsureDraftCleanup(context.Context, identity.AccountID, mail.DraftID, mutation.DraftCleanupExpectation) error {
	return nil
}
func (runtime *nodeClientAssemblyRuntime) Reconfigure(context.Context, identity.AccountID) error {
	runtime.reconfigureCalls++
	runtime.owners = append([]*nodesync.SessionOwner(nil), runtime.nextOwners...)
	return nil
}

type nodeClientAssemblyAuthority struct{}

func (*nodeClientAssemblyAuthority) VerifyNodeSyncMutation(context.Context, sessionauth.Principal, []byte, []byte) error {
	return nil
}

type nodeAssemblyProviderSession struct{}

func (nodeAssemblyProviderSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (nodeAssemblyProviderSession) Synchronize(context.Context, provider.SyncRequest) (provider.SyncPage, error) {
	return provider.SyncPage{}, errors.New("not used")
}
func (nodeAssemblyProviderSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (nodeAssemblyProviderSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, errors.New("not used")
}
func (nodeAssemblyProviderSession) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{}, errors.New("not used")
}
func (nodeAssemblyProviderSession) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{Provider: provider.ProviderGmail, Authentication: provider.AuthenticationOAuthBearer, IMAPTransport: provider.TransportImplicitTLS, SMTPTransport: provider.TransportImplicitTLS, ChangeMode: provider.ChangeIdle, MoveMode: provider.MoveNative, DeleteMode: provider.DeleteGmailTrash, LabelMode: provider.LabelGmailLabels, AppendMode: provider.AppendWithUID, SentPolicy: provider.SentProviderManaged}
}
func (nodeAssemblyProviderSession) Close() error { return nil }

type nodeAssemblyAttachmentLifecycle struct {
	repository attachment.AttachmentRepository
	startErr   error
	starts     int
	account    identity.AccountID
	source     attachment.PartSource
}

func (lifecycle *nodeAssemblyAttachmentLifecycle) Ready(context.Context) error { return nil }
func (lifecycle *nodeAssemblyAttachmentLifecycle) Start(_ context.Context, account identity.AccountID, source attachment.PartSource) (attachment.AttachmentRepository, error) {
	lifecycle.starts++
	lifecycle.account, lifecycle.source = account, source
	if lifecycle.startErr != nil {
		return nil, lifecycle.startErr
	}
	return lifecycle.repository, nil
}
func (*nodeAssemblyAttachmentLifecycle) Stop() error  { return nil }
func (*nodeAssemblyAttachmentLifecycle) Close() error { return nil }

type nodeAssemblyPartSource struct{}

func (nodeAssemblyPartSource) FetchPart(context.Context, identity.LogicalMailboxID, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}

// The production graph assembles every calendar read/edit/response owner, so
// the capability is advertised whenever the Node composes calendar; there is no
// operator switch in front of it.
func TestNodeClientAPIAssemblyAssemblesEveryCalendarOwner(t *testing.T) {
	account, err := identity.ParseAccountID("40000000-0000-4000-8000-000000000984")
	if err != nil {
		t.Fatal(err)
	}
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	api.SetMutationAuthority(&nodeClientAssemblyAuthority{})
	api.SetCurrentAuthority(staticTrustHead{Revision: 1})
	var calendarRuntime *clientapi.CalendarRuntime
	builders := nodeClientAPIAssemblyBuilders{
		NewCapability: func(attachment.CapabilityStore, attachment.AttachmentRepository) (clientapi.AttachmentCapabilities, error) {
			return &attachment.CapabilityService{}, nil
		},
		NewStable: func(dependencies clientapi.RuntimeServiceDependencies) (*clientapi.Service, error) {
			calendarRuntime = dependencies.Calendar
			return &clientapi.Service{}, nil
		},
		NewMutation: func(clientapi.RuntimeMutationDependencies) (*clientapi.Service, error) {
			return &clientapi.Service{}, nil
		},
	}
	dependencies := nodeClientAPIAssemblyDependencies{API: api, Account: account, Repository: &nodepostgres.Repository{}, SecretStore: nodeAssemblySecretStore{}, Attachments: &attachment.Repository{}, Runtime: &nodeClientAssemblyRuntime{}, Google: &nodeAssemblyGoogleSetup{}}
	if err := assembleNodeClientAPI(dependencies, builders); err != nil {
		t.Fatalf("assembly: %v", err)
	}
	if calendarRuntime == nil || !calendarRuntime.Assembled() {
		t.Fatalf("calendar runtime=%p assembled=%v", calendarRuntime, calendarRuntime != nil && calendarRuntime.Assembled())
	}
}

// Imported Gmail refresh tokens were issued by the Desktop-app client. The
// single opener and the runtime's default opener both receive that client
// next to, never instead of, the web Gmail client.
func TestNodeRuntimeAssemblyPassesDesktopOAuthClientToOpenerAndRuntime(t *testing.T) {
	cfg := config.Config{GoogleCalendarOAuthClientID: "desktop-client.apps.googleusercontent.com", GoogleCalendarOAuthClientSecretFile: "/run/secrets/desktop"}
	var openerWeb, openerDesktop, runtimeDesktop provider.GoogleOAuthRuntimeConfig
	_, err := newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{Config: cfg, Repository: &nodepostgres.Repository{}, SecretStore: nodeAssemblySecretStore{}, Factories: nodeRuntimeAssemblyFactories{
		NewOpener: func(web, desktop provider.GoogleOAuthRuntimeConfig) (*provider.Opener, error) {
			openerWeb, openerDesktop = web, desktop
			return &provider.Opener{}, nil
		},
		NewRuntime: func(dependencies nodesync.RuntimeDependencies) (nodeClientAPIRuntime, error) {
			runtimeDesktop = dependencies.GoogleDesktopOAuth
			return &nodeClientAssemblyRuntime{}, nil
		},
	}})
	if err != nil {
		t.Fatalf("runtime assembly = %v", err)
	}
	if openerWeb.ClientID != "" || openerDesktop.ClientID != "desktop-client.apps.googleusercontent.com" || openerDesktop.ClientSecretLoader == nil {
		t.Fatalf("opener clients = web %q desktop %q loader=%t", openerWeb.ClientID, openerDesktop.ClientID, openerDesktop.ClientSecretLoader != nil)
	}
	if runtimeDesktop.ClientID != openerDesktop.ClientID || runtimeDesktop.ClientSecretLoader == nil {
		t.Fatalf("runtime desktop client = %q loader=%t", runtimeDesktop.ClientID, runtimeDesktop.ClientSecretLoader != nil)
	}
}

// Provider credential import shares the one opener and the Desktop-app client
// and is assembled only when the runtime can be reconfigured; Google import is
// offered only when the Desktop client is configured.
func TestNodeRuntimeAssemblyBuildsProviderImportWithSharedOpenerAndDesktopClient(t *testing.T) {
	opener := &provider.Opener{}
	var got provider.ProviderImportDependencies
	calls := 0
	factories := nodeRuntimeAssemblyFactories{
		NewOpener: func(_, _ provider.GoogleOAuthRuntimeConfig) (*provider.Opener, error) { return opener, nil },
		NewRuntime: func(nodesync.RuntimeDependencies) (nodeClientAPIRuntime, error) {
			return &nodeClientAssemblyRuntime{}, nil
		},
		NewProviderImport: func(dependencies provider.ProviderImportDependencies) (clientapi.ProviderImporter, error) {
			calls++
			got = dependencies
			return provider.NewProviderImport(dependencies)
		},
	}
	repository := &nodepostgres.Repository{}
	cfg := config.Config{GoogleCalendarOAuthClientID: "desktop-client.apps.googleusercontent.com", GmailOAuth: true}
	assembly, err := newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{Config: cfg, Repository: repository, SecretStore: nodeAssemblySecretStore{}, Reconfigurer: nodeAssemblyReconfigurer{}, Factories: factories})
	if err != nil {
		t.Fatalf("runtime assembly = %v", err)
	}
	if calls != 1 || assembly.ProviderImport == nil || got.Opener != opener || got.Repository != repository || got.Reconfigurer == nil || got.Digest == nil || got.HTTP == nil || got.Desktop.ClientID != "desktop-client.apps.googleusercontent.com" || !assembly.ProviderImport.GoogleImportConfigured() {
		t.Fatalf("provider import graph calls=%d deps=%#v assembly=%#v", calls, got, assembly.ProviderImport)
	}
	// The Node redeems authorization codes only with the Desktop client's
	// secret: a public Desktop client offers token import but not authorize.
	if assembly.ProviderImport.GoogleAuthorizeConfigured() {
		t.Fatal("authorize offered without the Desktop secret")
	}
	secretFile := filepath.Join(t.TempDir(), "desktop-secret")
	if err := os.WriteFile(secretFile, []byte("desktop-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	withSecret := cfg
	withSecret.GoogleCalendarOAuthClientSecretFile = secretFile
	assembly, err = newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{Config: withSecret, Repository: repository, SecretStore: nodeAssemblySecretStore{}, Reconfigurer: nodeAssemblyReconfigurer{}, Factories: factories})
	if err != nil {
		t.Fatalf("runtime assembly with Desktop secret = %v", err)
	}
	if !assembly.ProviderImport.GoogleAuthorizeConfigured() {
		t.Fatal("authorize unavailable with the Desktop client and secret")
	}

	assembly, err = newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{Config: config.Config{}, Repository: repository, SecretStore: nodeAssemblySecretStore{}, Reconfigurer: nodeAssemblyReconfigurer{}, Factories: factories})
	if err != nil || assembly.ProviderImport == nil || assembly.ProviderImport.GoogleImportConfigured() {
		t.Fatalf("assembly without Desktop client = %#v, %v; want IMAP-only import", assembly.ProviderImport, err)
	}

	calls = 0
	assembly, err = newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{Config: cfg, Repository: repository, SecretStore: nodeAssemblySecretStore{}, Factories: factories})
	if err != nil || assembly.ProviderImport != nil || calls != 0 {
		t.Fatalf("assembly without reconfigurer = %#v, calls=%d, %v; want no import", assembly.ProviderImport, calls, err)
	}
}

// staticTrustHead is a fixed trust head for tests that only read it.
type staticTrustHead accounttrust.Head

func (head staticTrustHead) Load(context.Context) (accounttrust.Head, error) {
	return accounttrust.Head(head), nil
}

// PLAINPOST_NODE_GMAIL_OAUTH=off reaches both halves of the client API: the
// stable service (googleImport) and the HTTP routes (the Gmail OAuth refusal).
func TestNodeClientAPIAssemblyCarriesHostedPolicy(t *testing.T) {
	account, err := identity.ParseAccountID("40000000-0000-4000-8000-000000000983")
	if err != nil {
		t.Fatal(err)
	}
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	api.SetMutationAuthority(&nodeClientAssemblyAuthority{})
	api.SetCurrentAuthority(&staticTrustHead{Revision: 1})
	var gotStable clientapi.RuntimeServiceDependencies
	builders := nodeClientAPIAssemblyBuilders{
		NewCapability: func(attachment.CapabilityStore, attachment.AttachmentRepository) (clientapi.AttachmentCapabilities, error) {
			return &attachment.CapabilityService{}, nil
		},
		NewStable: func(dependencies clientapi.RuntimeServiceDependencies) (*clientapi.Service, error) {
			gotStable = dependencies
			return &clientapi.Service{}, nil
		},
		NewMutation: func(clientapi.RuntimeMutationDependencies) (*clientapi.Service, error) {
			return &clientapi.Service{}, nil
		},
	}
	hosted := clientapi.HostedPolicy{RefuseGmailOAuth: true}
	if err := assembleNodeClientAPI(nodeClientAPIAssemblyDependencies{API: api, Account: account, Repository: &nodepostgres.Repository{}, SecretStore: nodeAssemblySecretStore{}, Attachments: &attachment.Repository{}, Runtime: &nodeClientAssemblyRuntime{}, Google: &nodeAssemblyGoogleSetup{}, Platform: &nodePlatform{Scheduler: scheduler.NewRegistry()}, Hosted: hosted}, builders); err != nil {
		t.Fatal(err)
	}
	if !gotStable.Hosted.RefuseGmailOAuth {
		t.Fatal("the stable service did not receive the hosted policy")
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/mail/providers/google/capabilities", nil)
	setConformanceHandshake(request.Header)
	request = request.WithContext(sessionauth.WithPrincipalForTesting(request.Context(), sessionauth.Principal{AccountID: account}))
	response := httptest.NewRecorder()
	api.handler.ServeHTTP(response, handshaken(request))
	if response.Code != http.StatusForbidden || response.Body.String() != `{"category":"invalid_request","kind":"node-sync.problem.v1","reason":"provider_method_unavailable"}` {
		t.Fatalf("hosted Gmail capabilities = %d %s", response.Code, response.Body.String())
	}
}

// PLAINPOST_NODE_GMAIL_OAUTH=off builds no Gmail OAuth client, even with a
// Gmail client ID configured: no Google setup, and the importer gets no
// Desktop client (IMAP import stays).
func TestNodeRuntimeAssemblyBuildsNoGmailOAuthClientWhenGmailOAuthIsOff(t *testing.T) {
	var got provider.ProviderImportDependencies
	setups := 0
	cfg := config.Config{GoogleOAuthClientID: "client.apps.googleusercontent.com", GoogleOAuthRedirectURI: "https://node.example.test/oauth/google", GoogleCalendarOAuthClientID: "desktop-client.apps.googleusercontent.com", GmailOAuth: false}
	assembly, err := newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{Config: cfg, Repository: &nodepostgres.Repository{}, SecretStore: nodeAssemblySecretStore{}, Reconfigurer: nodeAssemblyReconfigurer{}, Factories: nodeRuntimeAssemblyFactories{
		NewOpener: func(_, _ provider.GoogleOAuthRuntimeConfig) (*provider.Opener, error) { return &provider.Opener{}, nil },
		NewRuntime: func(nodesync.RuntimeDependencies) (nodeClientAPIRuntime, error) {
			return &nodeClientAssemblyRuntime{}, nil
		},
		NewGoogleSetup: func(provider.GoogleOAuthConfig, *http.Client, provider.GoogleClientSecretLoader, secrets.SecretStore, provider.GoogleSetupRepository, provider.GoogleRuntimeReconfigurer, provider.GoogleSetupSessionOpener) (clientapi.GoogleSetup, error) {
			setups++
			return &nodeAssemblyGoogleSetup{}, nil
		},
		NewProviderImport: func(dependencies provider.ProviderImportDependencies) (clientapi.ProviderImporter, error) {
			got = dependencies
			return provider.NewProviderImport(dependencies)
		},
	}})
	if err != nil {
		t.Fatalf("runtime assembly = %v", err)
	}
	if setups != 0 || assembly.Google != nil {
		t.Fatalf("Gmail setup built with Gmail OAuth off: calls=%d google=%#v", setups, assembly.Google)
	}
	if assembly.ProviderImport == nil || got.Desktop.ClientID != "" || got.Desktop.ClientSecretLoader != nil || assembly.ProviderImport.GoogleImportConfigured() || assembly.ProviderImport.GoogleAuthorizeConfigured() {
		t.Fatalf("importer Desktop client with Gmail OAuth off = %#v", got.Desktop)
	}
}

// PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT reaches the stable service, which
// answers GET /v1/search/settings with it while the account stores no choice
// (preflight F5).
func TestNodeClientAPIAssemblyCarriesTheSearchBodyIndexDefault(t *testing.T) {
	account, err := identity.ParseAccountID("40000000-0000-4000-8000-000000000984")
	if err != nil {
		t.Fatal(err)
	}
	for _, configDefault := range []bool{true, false} {
		api := newNodeClientAPI(nodeClientAPIDependencies{})
		api.SetMutationAuthority(&nodeClientAssemblyAuthority{})
		api.SetCurrentAuthority(&staticTrustHead{Revision: 1})
		var gotStable clientapi.RuntimeServiceDependencies
		builders := nodeClientAPIAssemblyBuilders{
			NewCapability: func(attachment.CapabilityStore, attachment.AttachmentRepository) (clientapi.AttachmentCapabilities, error) {
				return &attachment.CapabilityService{}, nil
			},
			NewStable: func(dependencies clientapi.RuntimeServiceDependencies) (*clientapi.Service, error) {
				gotStable = dependencies
				return &clientapi.Service{}, nil
			},
			NewMutation: func(clientapi.RuntimeMutationDependencies) (*clientapi.Service, error) {
				return &clientapi.Service{}, nil
			},
		}
		if err := assembleNodeClientAPI(nodeClientAPIAssemblyDependencies{API: api, Account: account, Repository: &nodepostgres.Repository{}, SecretStore: nodeAssemblySecretStore{}, Attachments: &attachment.Repository{}, Runtime: &nodeClientAssemblyRuntime{}, Google: &nodeAssemblyGoogleSetup{}, Platform: &nodePlatform{Scheduler: scheduler.NewRegistry()}, SearchBodyIndexDefault: configDefault}, builders); err != nil {
			t.Fatal(err)
		}
		if gotStable.SearchBodyIndexDefault != configDefault {
			t.Fatalf("stable SearchBodyIndexDefault = %t, want %t", gotStable.SearchBodyIndexDefault, configDefault)
		}
		// Search v2's provider searcher is bound to the running account.
		if gotStable.ProviderSearch == nil {
			t.Fatal("stable ProviderSearch is nil")
		}
		other, _ := identity.ParseAccountID("40000000-0000-4000-8000-000000000985")
		if _, err := gotStable.ProviderSearch(context.Background(), other, identity.LogicalMailboxID{}, provider.TextSearch{Query: "zebra", Limit: 1}); !errors.Is(err, mail.ErrConflict) {
			t.Fatalf("ProviderSearch for another account = %v; want ErrConflict", err)
		}
		// Each tenant node runtime gates its provider searches.
		if gotStable.ProviderSearchGate == nil {
			t.Fatal("stable ProviderSearchGate is nil")
		}
	}
}

// A Node with its own Microsoft client gives it to the importer, and both the importer's discovery
// sessions and the runtime open through the one opener that knows it.
func TestNodeRuntimeAssemblyGivesTheMicrosoftClientToTheImporterAndTheRuntime(t *testing.T) {
	const client = "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21"
	var imported provider.ProviderImportDependencies
	var runtimeOpener any
	assembly, err := newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{
		Config:       config.Config{MicrosoftOAuthClientID: client},
		Repository:   &nodepostgres.Repository{},
		SecretStore:  nodeAssemblySecretStore{},
		Reconfigurer: nodeAssemblyReconfigurer{},
		Factories: nodeRuntimeAssemblyFactories{
			NewOpener: provider.NewOpenerWithClients,
			NewRuntime: func(dependencies nodesync.RuntimeDependencies) (nodeClientAPIRuntime, error) {
				runtimeOpener = dependencies.SessionFactory
				return &nodeClientAssemblyRuntime{}, nil
			},
			NewProviderImport: func(dependencies provider.ProviderImportDependencies) (clientapi.ProviderImporter, error) {
				imported = dependencies
				return provider.NewProviderImport(dependencies)
			},
		},
	})
	if err != nil {
		t.Fatalf("runtime assembly = %v", err)
	}
	if imported.Microsoft.ClientID != client || imported.Microsoft.ClientSecretLoader != nil {
		t.Fatalf("importer Microsoft config = %#v", imported.Microsoft)
	}
	if !assembly.ProviderImport.MicrosoftAuthorizeConfigured() || assembly.ProviderImport.MicrosoftClientID() != client {
		t.Fatal("the assembled importer doesn't offer Microsoft")
	}
	if runtimeOpener != any(assembly.Opener) || imported.Opener != provider.GoogleSetupSessionOpener(assembly.Opener) {
		t.Fatalf("opener graph: runtime=%p import=%p assembly=%p", runtimeOpener, imported.Opener, assembly.Opener)
	}
}
