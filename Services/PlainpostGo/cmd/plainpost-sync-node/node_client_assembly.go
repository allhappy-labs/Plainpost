package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"log/slog"
	"net/http"
	"os"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/changefeed"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/search"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// nodeClientAPIRuntime is the intentionally narrow bridge from main's API
// assembler to the runtime lifecycle. It exposes no provider session or
// durable configuration internals beyond the detached current-owner snapshot.
type nodeClientAPIRuntime interface {
	nodeRuntime
	ClientAPIReady(context.Context) error
	MutationReady(context.Context) error
	RequestProviderSync(context.Context, identity.AccountID) error
	RequestMailboxReconcile(identity.AccountID, provider.MailboxRef) bool
	CurrentSessionOwners() []*nodesync.SessionOwner
	AttachmentPartSource() attachment.PartSource
	WakeRecovery()
	BeginMutation(context.Context) (func(), error)
	EnsureDraftCleanup(context.Context, identity.AccountID, mail.DraftID, mutation.DraftCleanupExpectation) error
	Reconfigure(context.Context, identity.AccountID) error
}

type nodeClientAPIAssemblyDependencies struct {
	Lifetime      context.Context
	CalendarOAuth clientapi.CalendarOAuthConfig
	// Hosted is what a hosted Node refuses (PLAINPOST_NODE_GMAIL_OAUTH=off);
	// the zero value refuses nothing.
	Hosted clientapi.HostedPolicy
	// Tenancy is the process's mode: it selects the capability list.
	Tenancy          tenant.Mode
	API              *nodeClientAPI
	Account          identity.AccountID
	Repository       *nodepostgres.Repository
	SecretStore      secrets.SecretStore
	Attachments      attachment.AttachmentRepository
	Runtime          nodeClientAPIRuntime
	Google           clientapi.GoogleSetup
	ProviderImport   clientapi.ProviderImporter
	Operations       clientapi.Operations
	CurrentAuthority accounttrust.HeadReader
	// SearchBodyIndexDefault is PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT,
	// which GET /v1/search/settings reports for an account with no choice.
	SearchBodyIndexDefault bool
	// Platform carries the feature registries; nil leaves the platform
	// features (scheduled jobs) unavailable.
	Platform *nodePlatform
	// NotificationEvents relays typed notification events (nil when no
	// publisher is configured).
	NotificationEvents nodeNotificationEventDrainer
	// NodeIdentity reads the installation identity's Node device ID (zero while it
	// can't be read): the author of the records the Node writes for devices.
	NodeIdentity func(context.Context) identity.DeviceID
	// Changes is the process's projection change feed (nil: delta requests
	// never wait).
	Changes *changefeed.Feed
	// Wakes are the tenant's wake channels (multi mode); nil keeps every
	// worker's ticker.
	Wakes *duework.Wakes
}

// nodeClientAPIAssemblyBuilders keep the production graph concrete while
// allowing its pointer/ownership contracts to be tested without an OAuth or
// attachment backend. They remain package-private and production defaults are
// the only values used by initializeNode.
type nodeClientAPIAssemblyBuilders struct {
	NewCapability func(attachment.CapabilityStore, attachment.AttachmentRepository) (clientapi.AttachmentCapabilities, error)
	NewStable     func(clientapi.RuntimeServiceDependencies) (*clientapi.Service, error)
	NewMutation   func(clientapi.RuntimeMutationDependencies) (*clientapi.Service, error)
}

func productionNodeClientAPIAssemblyBuilders() nodeClientAPIAssemblyBuilders {
	return nodeClientAPIAssemblyBuilders{
		NewCapability: func(store attachment.CapabilityStore, repository attachment.AttachmentRepository) (clientapi.AttachmentCapabilities, error) {
			return attachment.NewCapabilityService(store, repository)
		},
		NewStable:   clientapi.NewRuntimeService,
		NewMutation: clientapi.NewRuntimeMutationService,
	}
}

// assembleNodeClientAPI is called only from the Runtime.AfterBootstrap path,
// after session owners exist and attachment policy has returned its one live
// repository. A nil/zero owner set is deliberately accepted by clientapi's
// dynamic constructor and leaves mutations unavailable while stable reads and
// setup controls remain usable.
func assembleNodeClientAPI(dependencies nodeClientAPIAssemblyDependencies, builders nodeClientAPIAssemblyBuilders) error {
	if dependencies.API == nil || dependencies.Account.IsZero() || dependencies.Repository == nil || dependencies.SecretStore == nil || dependencies.Attachments == nil || dependencies.Runtime == nil || builders.NewCapability == nil || builders.NewStable == nil || builders.NewMutation == nil {
		return errors.New("node client API assembly is unavailable")
	}
	authority := dependencies.API.MutationAuthority()
	if authority == nil {
		return errors.New("node mutation authority is unavailable")
	}
	capabilities, err := builders.NewCapability(dependencies.Repository, dependencies.Attachments)
	if err != nil || capabilities == nil {
		return errors.New("node attachment capability service is unavailable")
	}
	currentAuthorityStore := dependencies.CurrentAuthority
	if currentAuthorityStore == nil {
		currentAuthorityStore = dependencies.API.CurrentAuthority()
	}
	calendarRuntime := clientapi.NewCalendarRuntime(dependencies.Repository, dependencies.Repository, dependencies.SecretStore, dependencies.CalendarOAuth, dependencies.Runtime.AttachmentPartSource())
	calendarRuntime.SetSendingLimits(platformSendingLimits(dependencies.Platform))
	clientapi.ConfigureCalendarDelivery(calendarRuntime, dependencies.Account, currentAuthorityStore, dependencies.Repository, dependencies.Runtime.CurrentSessionOwners, dependencies.Runtime.MutationReady)
	stable, err := builders.NewStable(clientapi.RuntimeServiceDependencies{Calendar: calendarRuntime, Repository: dependencies.Repository, SecretStore: dependencies.SecretStore, Attachments: capabilities, CurrentAuthority: currentAuthorityStore, Google: dependencies.Google, ProviderImport: dependencies.ProviderImport, StrictReady: dependencies.Runtime, ServingReady: readinessFunc(dependencies.Runtime.ServingReady), Operations: dependencies.Operations, ProviderSync: dependencies.Runtime.RequestProviderSync, Features: nodeFeatures(dependencies.Tenancy), Changes: dependencies.Changes, Hosted: dependencies.Hosted, SearchBodyIndexDefault: dependencies.SearchBodyIndexDefault,
		ProviderSearch: nodeProviderSearcher(dependencies.Account, dependencies.Runtime.CurrentSessionOwners, dependencies.Repository.ProviderSearchMailboxes),
		// One provider-load gate per tenant node runtime, in memory.
		ProviderSearchGate: search.NewProviderGate(search.ProviderGateConfig{Limit: platformOperationLimit(dependencies.Platform), Limited: clientapi.CountProviderSearchLimited})})
	if err != nil || stable == nil {
		return errors.New("node stable client API is unavailable")
	}
	mutationService, err := builders.NewMutation(clientapi.RuntimeMutationDependencies{Repository: dependencies.Repository, Account: dependencies.Account, Authority: authority, Owners: dependencies.Runtime.CurrentSessionOwners(), DraftCleanup: dependencies.Runtime, WakeRecovery: dependencies.Runtime.WakeRecovery, BeginMutation: dependencies.Runtime.BeginMutation, Scheduler: platformScheduler(dependencies.Platform), SendingLimits: platformSendingLimits(dependencies.Platform), ArchiveFolder: platformArchiveFolders(dependencies.Platform), RecordedWake: dependencies.Wakes.Signal(duework.Recorded),
		MailboxReconcile: dependencies.Runtime.RequestMailboxReconcile})
	if err != nil || mutationService == nil {
		return errors.New("node mutation client API is unavailable")
	}
	if dependencies.Lifetime != nil {
		if calendarRuntime.Worker != nil {
			calendarRuntime.Worker.Wake = dependencies.Wakes.Signal(duework.Calendar)
		}
		if calendarRuntime.Reconciler != nil {
			calendarRuntime.Reconciler.Wake = dependencies.Wakes.Signal(duework.Invitations)
		}
		calendarRuntime.StartWorkers(dependencies.Lifetime, dependencies.Account)
		dependencies.Platform.startWorkers(dependencies.Lifetime, nodePlatformWorkerDependencies{
			Account: dependencies.Account, Repository: dependencies.Repository,
			Owners: dependencies.Runtime.CurrentSessionOwners, Ready: dependencies.Runtime.MutationReady,
			Events: dependencies.NotificationEvents, Cleanup: dependencies.Runtime,
			JunkRoles: imapJunkRoles(dependencies.ProviderImport), NodeIdentity: dependencies.NodeIdentity,
			Reconfigure: dependencies.API.Reconfigure, ProviderSync: dependencies.Runtime.RequestProviderSync, MailboxSync: runtimeMailboxSync(dependencies.Runtime),
			MailboxReconcile: dependencies.Runtime.RequestMailboxReconcile,
			Wakes:            dependencies.Wakes,
			Active:           schedulerActive(dependencies.Hosted.Lifecycle),
			LifecycleActive:  lifecycleWorkActive(dependencies.Hosted.Lifecycle),
		})
	}
	dependencies.API.configureAssembly(dependencies.Account, dependencies.Repository, dependencies.Runtime, platformScheduler(dependencies.Platform), platformSendingLimits(dependencies.Platform), builders.NewMutation, platformArchiveFolders(dependencies.Platform), dependencies.Wakes.Signal(duework.Recorded))
	dependencies.API.Configure(nodeClientAPIDependencies{Context: dependencies.Lifetime, Reads: stable, Controls: stable, Mutation: mutationService, ClientAPIReady: dependencies.Runtime.ClientAPIReady, MutationReady: dependencies.Runtime.MutationReady, Hosted: dependencies.Hosted})
	return nil
}

// platformOperationLimit is the tenant node's provider-operation bucket; nil
// is no limit.
func platformOperationLimit(platform *nodePlatform) *provider.OperationLimiter {
	return platformSendingLimits(platform).Operations
}

func platformSendingLimits(platform *nodePlatform) clientapi.SendingLimits {
	if platform == nil {
		return clientapi.SendingLimits{}
	}
	return platform.sendingLimits
}

func platformScheduler(platform *nodePlatform) *scheduler.Registry {
	if platform == nil {
		return nil
	}
	return platform.Scheduler
}

type nodeClientAfterBootstrapDependencies struct {
	API         *nodeClientAPI
	Attachments nodeAttachmentLifecycle
	Source      attachment.PartSource
	Assembly    nodeClientAPIAssemblyDependencies
	Builders    nodeClientAPIAssemblyBuilders
}

// newNodeClientAfterBootstrap makes attachment startup and API publication one
// ordered callback. The handler remains deferred until Start returned the exact
// repository used by the shared capability service.
func newNodeClientAfterBootstrap(dependencies nodeClientAfterBootstrapDependencies) func(context.Context, identity.AccountID) error {
	return func(ctx context.Context, account identity.AccountID) error {
		if dependencies.API == nil || dependencies.Attachments == nil || dependencies.Source == nil || account.IsZero() || (!dependencies.Assembly.Account.IsZero() && dependencies.Assembly.Account != account) {
			return errors.New("node post-bootstrap API assembly is unavailable")
		}
		repository, err := dependencies.Attachments.Start(ctx, account, dependencies.Source)
		if err != nil || repository == nil {
			if err != nil {
				logStartupDiagnostic("attachment-start", err)
			} else {
				logStartupDiagnostic("attachment-start", errors.New("attachment lifecycle returned no repository"))
			}
			// A lowered quota is an operator configuration error, not an outage:
			// say what to fix. The numbers are byte counts only.
			var below *attachment.QuotaBelowUsageError
			if errors.As(err, &below) {
				return fmt.Errorf("node attachment startup failed: the configured attachment quota (%d bytes) is below the bytes already stored (%d bytes); raise PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES to at least that: %w", below.ConfiguredBytes, below.StoredBytes, attachment.ErrQuotaBelowUsage)
			}
			return errors.New("node attachment startup is unavailable")
		}
		logClientAuthStage("attachment-start-end")
		assembly := dependencies.Assembly
		assembly.Account = account
		assembly.Lifetime = ctx
		assembly.Attachments = repository
		err = assembleNodeClientAPI(assembly, dependencies.Builders)
		if err != nil {
			logStartupDiagnostic("client-api-assembly", err)
		}
		return err
	}
}

// nodeRuntimeAssembly combines the process-wide immutable OAuth opener with
// the two consumers that must share it: Runtime's session factory and optional
// temporary Google Setup discovery. A nil Google setup is intentional when
// OAuth is unconfigured; stable reads/status stay available.
type nodeRuntimeAssembly struct {
	Opener  *provider.Opener
	Runtime nodeClientAPIRuntime
	Google  clientapi.GoogleSetup
	// ProviderImport serves provider credential import and removal. It is nil
	// only when the runtime cannot be reconfigured.
	ProviderImport clientapi.ProviderImporter
}

type nodeRuntimeAssemblyDependencies struct {
	Config         config.Config
	Repository     *nodepostgres.Repository
	SecretStore    secrets.SecretStore
	Reconfigurer   provider.GoogleRuntimeReconfigurer
	AfterBootstrap func(context.Context, identity.AccountID) error
	Publisher      nodesync.Publisher
	Factories      nodeRuntimeAssemblyFactories
	// Tenant, in multi mode, restricts the runtime's and Google setup's
	// provider sessions to contexts of that tenant (tenantSessionFactory).
	Tenant tenant.ID
	// ProcessLock is the runtime's ownership lock (nil: single mode's
	// advisory lock).
	ProcessLock nodesync.ProcessLock
	// TenantLimits, in multi mode, reads the tenant's own limits: its daily
	// download budget lowers the configured one (nil: the configured one).
	TenantLimits func(context.Context) tenant.Limits
}

// tenantSessionFactory is a multi-mode provider session factory: it opens a
// session only for a context of its own tenant, so no session, and none of
// the secret reads it makes, runs untenanted or for another tenant (the
// provider's session registry keys by the context's tenant).
type tenantSessionFactory struct {
	opener nodesync.ProviderSessionFactory
	tenant tenant.ID
}

func (factory tenantSessionFactory) Open(ctx context.Context, config provider.SessionConfig, store host.SecretStore) (provider.ProviderSession, error) {
	id, ok := tenant.IDFrom(ctx)
	if !ok || factory.tenant.IsZero() {
		return nil, provider.NewError(provider.TagInvalid, provider.RetryNever, 0, tenant.ErrNoTenant)
	}
	if id != factory.tenant {
		return nil, provider.NewError(provider.TagInvalid, provider.RetryNever, 0, tenant.ErrTenantMismatch)
	}
	if factory.opener == nil {
		return nil, errors.New("provider session factory is unavailable")
	}
	return factory.opener.Open(ctx, config, store)
}

type nodeRuntimeAssemblyFactories struct {
	NewOpener         func(web, desktop provider.GoogleOAuthRuntimeConfig) (*provider.Opener, error)
	NewRuntime        func(nodesync.RuntimeDependencies) (nodeClientAPIRuntime, error)
	NewGoogleSetup    func(provider.GoogleOAuthConfig, *http.Client, provider.GoogleClientSecretLoader, secrets.SecretStore, provider.GoogleSetupRepository, provider.GoogleRuntimeReconfigurer, provider.GoogleSetupSessionOpener) (clientapi.GoogleSetup, error)
	NewProviderImport func(provider.ProviderImportDependencies) (clientapi.ProviderImporter, error)
}

func productionNodeRuntimeAssemblyFactories() nodeRuntimeAssemblyFactories {
	return nodeRuntimeAssemblyFactories{
		NewOpener: provider.NewOpenerWithClients,
		NewRuntime: func(dependencies nodesync.RuntimeDependencies) (nodeClientAPIRuntime, error) {
			return nodesync.NewRuntime(dependencies)
		},
		NewGoogleSetup: func(google provider.GoogleOAuthConfig, client *http.Client, loader provider.GoogleClientSecretLoader, store secrets.SecretStore, repository provider.GoogleSetupRepository, reconfigurer provider.GoogleRuntimeReconfigurer, opener provider.GoogleSetupSessionOpener) (clientapi.GoogleSetup, error) {
			return provider.NewGoogleSetup(google, client, loader, secrets.CorePort(store), repository, reconfigurer, opener)
		},
		NewProviderImport: func(dependencies provider.ProviderImportDependencies) (clientapi.ProviderImporter, error) {
			return provider.NewProviderImport(dependencies)
		},
	}
}

func newNodeRuntimeAssembly(dependencies nodeRuntimeAssemblyDependencies) (nodeRuntimeAssembly, error) {
	if dependencies.Repository == nil || dependencies.SecretStore == nil || dependencies.Factories.NewOpener == nil || dependencies.Factories.NewRuntime == nil {
		return nodeRuntimeAssembly{}, errors.New("node runtime assembly is unavailable")
	}
	var loader provider.GoogleClientSecretLoader
	if dependencies.Config.GoogleOAuthClientSecretFile != "" {
		loader = dependencies.Config.LoadGoogleOAuthClientSecret
	}
	oauth := provider.GoogleOAuthRuntimeConfig{ClientID: dependencies.Config.GoogleOAuthClientID, ClientSecretLoader: loader}
	// Imported Gmail refresh tokens belong to the Desktop-app client. It is a
	// separate runtime configuration and is empty when that client is absent.
	var desktop provider.GoogleOAuthRuntimeConfig
	if clientID, desktopLoader, ok := dependencies.Config.GoogleDesktopOAuthRuntime(); ok {
		desktop.ClientID = clientID
		if desktopLoader != nil {
			desktop.ClientSecretLoader = desktopLoader
		}
	}
	opener, err := dependencies.Factories.NewOpener(oauth, desktop)
	if err != nil || opener == nil {
		return nodeRuntimeAssembly{}, errors.New("node provider opener is unavailable")
	}
	// The Node's provider HTTP is http.DefaultClient (it honours the environment's proxy settings),
	// as before the core got its own environment-free client.
	opener.SetHTTPClient(http.DefaultClient)
	// Outlook accounts refresh through this Node's own Microsoft client, in the
	// runtime and in the importer's discovery sessions alike.
	var microsoft provider.MicrosoftOAuthRuntimeConfig
	if clientID, microsoftLoader, ok := dependencies.Config.MicrosoftOAuthRuntime(); ok {
		microsoft.ClientID = clientID
		if microsoftLoader != nil {
			microsoft.ClientSecretLoader = microsoftLoader
		}
		if opener, err = opener.WithMicrosoftOAuth(microsoft); err != nil {
			return nodeRuntimeAssembly{}, errors.New("node provider opener is unavailable")
		}
	}
	var sessions nodesync.ProviderSessionFactory = opener
	var setupSessions provider.GoogleSetupSessionOpener = opener
	if !dependencies.Tenant.IsZero() {
		guarded := tenantSessionFactory{opener: opener, tenant: dependencies.Tenant}
		sessions, setupSessions = guarded, guarded
	}
	runtime, err := dependencies.Factories.NewRuntime(nodesync.RuntimeDependencies{Repository: dependencies.Repository, SecretStore: dependencies.SecretStore, SessionFactory: sessions, ProcessLock: dependencies.ProcessLock, Publisher: dependencies.Publisher, GoogleOAuth: oauth, GoogleDesktopOAuth: desktop, MaxLogicalMailboxes: 4096, MaxProviderMailboxViews: 4096, AfterBootstrap: dependencies.AfterBootstrap, Options: nodesync.Options{DailyDownloadBudget: dependencies.Config.IMAPDailyDownloadBudget, TenantDailyDownloadBudget: dependencies.Config.TenantDailyDownloadBudget, TenantDailyDownloadBudgetFor: tenantDownloadBudget(dependencies.TenantLimits, dependencies.Config.TenantDailyDownloadBudget)}})
	if err != nil || runtime == nil {
		return nodeRuntimeAssembly{}, errors.New("node sync runtime is unavailable")
	}
	assembly := nodeRuntimeAssembly{Opener: opener, Runtime: runtime}
	// PLAINPOST_NODE_GMAIL_OAUTH=off: no Gmail OAuth client is built, even when
	// a Gmail client ID is configured. The routes refuse first; this is the
	// second line, so nothing can take a Gmail grant.
	gmailOAuth := dependencies.Config.GmailOAuth
	if dependencies.Reconfigurer != nil && dependencies.Factories.NewProviderImport != nil {
		// Imported Gmail tokens refresh through the same Desktop-app client
		// (PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_*) and the same opener as the
		// runtime; IMAP import needs neither. Without Gmail OAuth the importer
		// gets no Desktop client, so Google import and authorize are absent.
		importDesktop := desktop
		if !gmailOAuth {
			importDesktop = provider.GoogleOAuthRuntimeConfig{}
		}
		importer, err := dependencies.Factories.NewProviderImport(provider.ProviderImportDependencies{
			Desktop: importDesktop, Microsoft: microsoft, HTTP: http.DefaultClient, Opener: setupSessions, Secrets: secrets.CorePort(dependencies.SecretStore),
			Repository: dependencies.Repository, Reconfigurer: dependencies.Reconfigurer, Digest: provider.NewProviderImportDigest(secrets.CorePort(dependencies.SecretStore)),
		})
		if err != nil || importer == nil {
			return nodeRuntimeAssembly{}, errors.New("node provider import is unavailable")
		}
		assembly.ProviderImport = importer
	}
	if dependencies.Config.GoogleOAuthClientID == "" || !gmailOAuth {
		return assembly, nil
	}
	if dependencies.Config.GoogleOAuthRedirectURI == "" || dependencies.Reconfigurer == nil || dependencies.Factories.NewGoogleSetup == nil {
		return nodeRuntimeAssembly{}, errors.New("node Google setup is unavailable")
	}
	google, err := dependencies.Factories.NewGoogleSetup(provider.GoogleOAuthConfig{ClientID: dependencies.Config.GoogleOAuthClientID, RedirectURI: dependencies.Config.GoogleOAuthRedirectURI}, http.DefaultClient, loader, dependencies.SecretStore, dependencies.Repository, dependencies.Reconfigurer, setupSessions)
	if err != nil || google == nil {
		return nodeRuntimeAssembly{}, errors.New("node Google setup is unavailable")
	}
	assembly.Google = google
	return assembly, nil
}

// newNodeClientBaseAdmission is published after successful restore and auth
// construction. It deliberately omits Runtime.Ready/current authority and
// attachment readiness, but live database/key failures still fail closed
// before session authentication can reach a client API route.
func newNodeClientBaseAdmission(repository, store readinessCheck) readinessCheck {
	return nodeClientBaseAdmission{repository: admissionCheck(repository), secretStore: admissionCheck(store)}
}

// admissionReadiness is a dependency whose readiness check has a form for
// request admission (a passed check reused for a short while, so a request
// does not pay for it); see Repository.AdmissionReady and
// PostgresSecretStore.AdmissionReady.
type admissionReadiness interface {
	AdmissionReady(context.Context) error
}

type admissionReadyCheck struct{ check admissionReadiness }

func (check admissionReadyCheck) Ready(ctx context.Context) error {
	return check.check.AdmissionReady(ctx)
}

// admissionCheck is check's AdmissionReady when it has one, else check.
func admissionCheck(check readinessCheck) readinessCheck {
	if admission, ok := check.(admissionReadiness); ok {
		return admissionReadyCheck{check: admission}
	}
	return check
}

type nodeClientBaseAdmission struct {
	repository  readinessCheck
	secretStore readinessCheck
}

func (admission nodeClientBaseAdmission) Ready(ctx context.Context) error {
	if ctx == nil {
		err := errors.New("readiness dependency is unavailable")
		logBaseAdmissionDiagnostic("request", err)
		return err
	}
	if err := ctx.Err(); err != nil {
		logBaseAdmissionDiagnostic("request", err)
		return err
	}
	for _, dependency := range []struct {
		name  string
		check readinessCheck
	}{
		{name: "repository", check: admission.repository},
		{name: "secret-store", check: admission.secretStore},
	} {
		if dependency.check == nil {
			err := errors.New("readiness dependency is unavailable")
			logBaseAdmissionDiagnostic(dependency.name, err)
			return err
		}
		if err := dependency.check.Ready(ctx); err != nil {
			logBaseAdmissionDiagnostic(dependency.name, err)
			return err
		}
	}
	return nil
}

func logBaseAdmissionDiagnostic(dependency string, err error) {
	if os.Getenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS") != "enabled" {
		return
	}
	if dependency != "repository" && dependency != "secret-store" && dependency != "request" {
		return
	}
	failureClass := "dependency_not_ready"
	contextClass := "active"
	switch {
	case errors.Is(err, context.Canceled):
		failureClass, contextClass = "canceled", "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		failureClass, contextClass = "timeout", "deadline"
	case dependency == "repository":
		failureClass = "repository_not_ready"
	case dependency == "secret-store":
		failureClass = "secret_store_not_ready"
	case dependency == "request":
		failureClass = "request_not_ready"
	}
	slog.Info("[DEBUG-sync-node-runtime] client admission", "stage", "base-client-admission", "dependency", dependency, "outcome", "failed", "failure_class", failureClass, "context_class", contextClass)
}

// runtimeMailboxSync is the runtime's RequestMailboxSync when it has one (the sync runtime does; a test's
// runtime may not, and its platform then fences the whole account).
func runtimeMailboxSync(runtime any) func(context.Context, identity.AccountID, identity.LogicalMailboxID, []string) error {
	if scoped, ok := runtime.(interface {
		RequestMailboxSync(context.Context, identity.AccountID, identity.LogicalMailboxID, []string) error
	}); ok {
		return scoped.RequestMailboxSync
	}
	return nil
}
