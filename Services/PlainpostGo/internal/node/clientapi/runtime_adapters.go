package clientapi

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/changefeed"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/search"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// GoogleSetup is the safe provider-setup capability used by the stable client
// service. It exposes discovery handles only; provider identifiers and OAuth
// credentials remain in provider.Setup.
type GoogleSetup interface {
	ProvisionGoogle(context.Context, identity.AccountID, provider.GoogleAuthorizationCode) (provider.GoogleProvisionResult, error)
	AssignGoogleMailboxes(context.Context, identity.AccountID, []provider.GoogleMailboxAssignment) ([]provider.GoogleDiscoveredMailbox, error)
}

// RuntimeReadiness is strict provider/runtime readiness. It is intentionally
// separate from the HTTP admission gate: a transient provider failure makes a
// status response degraded without discarding safe cached reads.
type RuntimeReadiness interface {
	Ready(context.Context) error
}

// StatusDiagnostics is the production-owned, secret-free status projection.
// Implementations must read values from runtime/storage; callers must not
// manufacture health labels when the source is unavailable.
type StatusDiagnostics struct {
	Version      string
	Reachability string
	SyncLag      string
	Storage      string
	Backup       string
	Endpoint     string
	UpdateStatus string
}

type RuntimeDiagnostics interface {
	Read(context.Context, identity.AccountID, uint64) (StatusDiagnostics, error)
}

// RuntimeServiceDependencies construct the stable client API once per process
// lifecycle. Google is optional so a node without configured Google OAuth can
// still serve its local read and status surfaces; only Google routes fail
// unavailable in that configuration.
type RuntimeServiceDependencies struct {
	Calendar         *CalendarRuntime
	Repository       *postgres.Repository
	SecretStore      secrets.SecretStore
	Attachments      AttachmentCapabilities
	CurrentAuthority accounttrust.HeadReader
	Google           GoogleSetup
	StrictReady      RuntimeReadiness
	// ServingReady, optional, is the Node's readiness: the runtime runs and
	// serves clients. Mail accounts use it so one account's blocked mailbox
	// never degrades another account; nil falls back to StrictReady.
	ServingReady RuntimeReadiness
	Diagnostics  RuntimeDiagnostics
	Operations   Operations
	ProviderSync func(context.Context, identity.AccountID) error
	// ProviderImport is optional: nil leaves the provider import and removal
	// routes unavailable.
	ProviderImport ProviderImporter
	// Features is the Node's capability list (cmd nodeFeatures()).
	Features []string
	// Changes wakes held POST /v1/mail/deltas requests when a projection
	// commits; nil answers them at once.
	Changes *changefeed.Feed
	// Hosted is what a hosted Node refuses; the zero value refuses nothing.
	Hosted HostedPolicy
	// SearchBodyIndexDefault is PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT: the
	// body index setting of an account that stores no choice. It must be the
	// value the repository's projection commit uses
	// (Repository.SetSearchBodyIndexDefault).
	SearchBodyIndexDefault bool
	// ProviderSearch, optional, searches message text at a mail account's
	// provider for search v2; nil leaves every account whose body index is
	// off unanswered (bodySearched false).
	ProviderSearch search.ProviderSearcher
	// ProviderSearchGate, optional, is the tenant node runtime's search v2
	// provider-load gate (one call per mail account, back-off, the cursor
	// chain's cached answer); nil asks the providers ungated.
	ProviderSearchGate *search.ProviderGate
}

// NewRuntimeService constructs read/search/attachment/Google/status behavior
// without attaching a provider-owner mutation generation. The main process
// atomically swaps that dynamic dependency separately during reconfiguration.
func NewRuntimeService(dependencies RuntimeServiceDependencies) (*Service, error) {
	service, err := NewService(dependencies.Repository, dependencies.SecretStore, dependencies.Attachments)
	if err != nil {
		return nil, err
	}
	if dependencies.StrictReady == nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	service.google = dependencies.Google
	service.calendar = dependencies.Calendar
	service.currentAuthority = dependencies.CurrentAuthority
	service.policyStore = dependencies.Repository
	service.assignments = postgresMailboxAssignmentReader{repository: dependencies.Repository}
	service.accounts = dependencies.Repository
	service.drafts = postgresDraftStateReader{repository: dependencies.Repository}
	service.status = postgresRuntimeStatus{repository: dependencies.Repository, strict: dependencies.StrictReady}
	service.serving = dependencies.ServingReady
	if dependencies.Diagnostics != nil {
		service.diagnostics = dependencies.Diagnostics
	} else {
		service.diagnostics = postgresRuntimeDiagnostics{repository: dependencies.Repository}
	}
	service.operations = dependencies.Operations
	service.providerSync = dependencies.ProviderSync
	service.providerImport = dependencies.ProviderImport
	service.hosted = dependencies.Hosted
	service.features = append([]string(nil), dependencies.Features...)
	service.changes = dependencies.Changes
	service.searchBodyIndexDefault = dependencies.SearchBodyIndexDefault
	if dependencies.Repository != nil {
		service.mailboxLimit = dependencies.Repository.MailboxLimit
	}
	service.providerSearch = dependencies.ProviderSearch
	service.providerSearchGate = dependencies.ProviderSearchGate
	service.userRecords = dependencies.Repository
	if dependencies.Repository != nil {
		service.conversationObjects = dependencies.Repository
	}
	service.scheduledJobReads = dependencies.Repository
	if dependencies.Repository != nil {
		service.bulkMailJobs = dependencies.Repository
	}
	service.dataExport = dependencies.Repository
	if dependencies.Repository != nil {
		service.heldDrafts = heldDraftReader{store: dependencies.Repository}
		service.draftUploads = dependencies.Repository
	}
	return service, nil
}

type runtimeStatus interface {
	ProjectionHead(context.Context, identity.AccountID) (uint64, error)
	Ready(context.Context) error
}

type postgresRuntimeStatus struct {
	repository *postgres.Repository
	strict     RuntimeReadiness
}

type projectionDiagnosticsRepository interface {
	ClientProjectionDiagnostics(context.Context, identity.AccountID) (time.Time, uint64, uint64, error)
}

type postgresRuntimeDiagnostics struct {
	repository projectionDiagnosticsRepository
}

func (diagnostics postgresRuntimeDiagnostics) Read(ctx context.Context, account identity.AccountID, head uint64) (StatusDiagnostics, error) {
	if diagnostics.repository == nil {
		return StatusDiagnostics{}, errors.New("runtime diagnostics are unavailable")
	}
	updatedAt, usedBytes, limitBytes, err := diagnostics.repository.ClientProjectionDiagnostics(ctx, account)
	if err != nil {
		return StatusDiagnostics{}, err
	}
	version := "unknown-build"
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		version = info.Main.Version
	}
	syncLag := "unknown"
	if !updatedAt.IsZero() {
		seconds := time.Since(updatedAt).Seconds()
		if seconds < 0 {
			seconds = 0
		}
		syncLag = strconv.FormatInt(int64(seconds), 10) + "s"
	}
	storage := fmt.Sprintf("%d/%d bytes", usedBytes, limitBytes)
	if limitBytes == 0 {
		storage = "unavailable"
	}
	_ = head // head is already read by the status transaction boundary.
	// An authenticated status response proves the node is reachable. Provider
	// health remains represented by the strict runtime readiness state above;
	// this field describes the node transport, not provider synchronization.
	return StatusDiagnostics{Version: version, Reachability: "reachable", SyncLag: syncLag, Storage: storage, Backup: "unknown", Endpoint: "unknown", UpdateStatus: "unknown"}, nil
}

func (status postgresRuntimeStatus) ProjectionHead(ctx context.Context, account identity.AccountID) (uint64, error) {
	if status.repository == nil {
		return 0, postgres.ErrProjectionUnavailable
	}
	return status.repository.ClientStatusProjectionHead(ctx, account)
}

func (status postgresRuntimeStatus) Ready(ctx context.Context) error {
	if status.strict == nil {
		return errors.New("sync runtime readiness is unavailable")
	}
	return status.strict.Ready(ctx)
}

// RuntimeMutationDependencies are deliberately complete: clientapi builds the
// private resolver/verifier/mutation graph itself so main never reaches into
// signed semantic routing or verifier internals.
type RuntimeMutationDependencies struct {
	Repository   *postgres.Repository
	Account      identity.AccountID
	Authority    MutationAuthority
	Owners       []*nodesession.Owner
	DraftCleanup mutation.DraftCleanup
	WakeRecovery func()
	// BeginMutation is the runtime's counted mutation admission (see
	// sync.Runtime.BeginMutation).
	BeginMutation func(context.Context) (func(), error)
	// Scheduler holds the feature job handlers; nil leaves scheduled-job
	// operations unavailable.
	Scheduler *scheduler.Registry
	// SendingLimits are the per-tenant caps; the zero value leaves them off.
	SendingLimits SendingLimits
	// ArchiveFolder sets up an Archive folder for an archive on an account without
	// one; nil leaves such an archive not found.
	ArchiveFolder ArchiveFolderStarter
	// RecordedWake is the dispatcher's signal for the recorded-mutation driver
	// (duework.Recorded, multi mode); nil keeps the driver's own interval.
	RecordedWake *duework.Signal
	// MailboxReconcile is the runtime's RequestMailboxReconcile: an applied move or
	// delete asks for a reconcile of the folder the message left, as the rules
	// worker does after its moves; nil leaves it to the periodic reconcile.
	MailboxReconcile func(identity.AccountID, provider.MailboxRef) bool
}

// NewRuntimeMutationService builds the owner-generation-bound dynamic client
// service for main to atomically swap. It owns both the private mutation graph
// and the one post-dispatch recovery wake boundary, so main never reaches into
// Service internals or risks wrapping a second wake around a mutation call.
//
// A configured account with zero current owners is normal during setup/reload.
// The returned service is deliberately usable as an HTTPService but its
// mutation route fails unavailable without waking recovery: no durable apply
// was attempted. Every other dependency is still required so an incomplete
// dynamic assembly can never look healthy merely because owners are absent.
func NewRuntimeMutationService(dependencies RuntimeMutationDependencies) (*Service, error) {
	if dependencies.Repository == nil || dependencies.Account.IsZero() || dependencies.Authority == nil || dependencies.DraftCleanup == nil || dependencies.WakeRecovery == nil || dependencies.BeginMutation == nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	var jobs *scheduledJobApplier
	if dependencies.Scheduler != nil {
		jobs = &scheduledJobApplier{store: dependencies.Repository, authority: dependencies.Authority, registry: dependencies.Scheduler, limits: dependencies.SendingLimits, counts: dependencies.Repository}
	}
	if len(dependencies.Owners) == 0 {
		return &Service{mutations: unavailableMutationApplier{}, scheduledJobs: jobs}, nil
	}
	resolver, err := newMutationSemanticResolver(dependencies.Repository, time.Now)
	if err != nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	resolver.archiveFolders = dependencies.ArchiveFolder
	verifier, err := newMutationVerifier(dependencies.Authority, resolver)
	if err != nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	service, err := mutation.New(dependencies.Repository, dependencies.Account, verifier, dependencies.Owners, dependencies.DraftCleanup)
	if err != nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	service.SetRecipientLimit(dependencies.SendingLimits.RecipientsPerMessage)
	if reconcile := dependencies.MailboxReconcile; reconcile != nil {
		account := dependencies.Account
		service.SetAfterMembershipChange(func(source provider.MailboxRef) { reconcile(account, source) })
	}
	return &Service{mutations: service, wakeRecovery: dependencies.WakeRecovery, beginMutation: dependencies.BeginMutation, scheduledJobs: jobs, operationLimit: dependencies.SendingLimits.Operations, recordedWake: dependencies.RecordedWake}, nil
}

type unavailableMutationApplier struct{}

func (unavailableMutationApplier) Apply(context.Context, sessionauth.Principal, []byte) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, mutation.ErrProviderUnavailable
}

func (service *Service) ConfigureGoogleAccount(ctx context.Context, principal sessionauth.Principal, request GoogleProvisionRequest) (GoogleProvisionResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return GoogleProvisionResult{}, err
	}
	if err := request.validate(); err != nil {
		return GoogleProvisionResult{}, serviceProblem(ProblemInvalidRequest)
	}
	if service == nil || service.google == nil {
		return GoogleProvisionResult{}, serviceProblem(ProblemUnavailable)
	}
	result, err := service.google.ProvisionGoogle(ctx, principal.AccountID, provider.GoogleAuthorizationCode{
		AuthorizationCode: request.AuthorizationCode,
		ClientID:          request.ClientID,
		CodeVerifier:      request.CodeVerifier,
		RedirectURI:       request.RedirectURI,
	})
	if err != nil {
		return GoogleProvisionResult{}, mapGoogleSetupError(err)
	}
	if len(result.Mailboxes) > int(MaxPageSize) {
		return GoogleProvisionResult{}, serviceProblem(ProblemConflict)
	}
	public := GoogleProvisionResult{ProviderIdentity: result.ProviderIdentity, DiscoveredMailboxes: make([]DiscoveredMailbox, 0, len(result.Mailboxes))}
	for _, mailbox := range result.Mailboxes {
		mapped, ok := mapDiscoveredMailbox(mailbox.DisplayName, mailbox.Handle, mailbox.Role, nil)
		if !ok {
			return GoogleProvisionResult{}, serviceProblem(ProblemConflict)
		}
		public.DiscoveredMailboxes = append(public.DiscoveredMailboxes, mapped)
	}
	if err := public.validate(); err != nil {
		return GoogleProvisionResult{}, serviceProblem(ProblemConflict)
	}
	return public, nil
}

func (service *Service) AssignMailbox(ctx context.Context, principal sessionauth.Principal, request MailboxAssignmentsRequest) (MailboxAssignmentsResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return MailboxAssignmentsResult{}, err
	}
	if err := request.validate(); err != nil || len(request.Assignments) == 0 {
		return MailboxAssignmentsResult{}, serviceProblem(ProblemInvalidRequest)
	}
	if service != nil && service.hosted.RefuseGmailOAuth {
		// Assignment promotes a pending Gmail OAuth credential.
		return MailboxAssignmentsResult{}, errProviderMethodUnavailable()
	}
	if service == nil || service.google == nil {
		return MailboxAssignmentsResult{}, serviceProblem(ProblemUnavailable)
	}
	logical := request.Assignments[0].LogicalMailboxID
	requested := make(map[string]identity.LogicalMailboxID, len(request.Assignments))
	assignments := make([]provider.GoogleMailboxAssignment, 0, len(request.Assignments))
	for _, assignment := range request.Assignments {
		if assignment.LogicalMailboxID != logical {
			return MailboxAssignmentsResult{}, serviceProblem(ProblemInvalidRequest)
		}
		if _, exists := requested[assignment.MailboxHandle]; exists {
			return MailboxAssignmentsResult{}, serviceProblem(ProblemInvalidRequest)
		}
		requested[assignment.MailboxHandle] = logical
		assignments = append(assignments, provider.GoogleMailboxAssignment{LogicalMailboxID: logical, Handle: assignment.MailboxHandle})
	}
	discovered, err := service.google.AssignGoogleMailboxes(ctx, principal.AccountID, assignments)
	if err != nil {
		return MailboxAssignmentsResult{}, mapGoogleSetupError(err)
	}
	if len(discovered) != len(requested) {
		return MailboxAssignmentsResult{}, serviceProblem(ProblemConflict)
	}
	public := MailboxAssignmentsResult{Assignments: make([]DiscoveredMailbox, 0, len(discovered))}
	seen := make(map[string]struct{}, len(discovered))
	for _, mailbox := range discovered {
		assigned, found := requested[mailbox.Handle]
		if !found {
			return MailboxAssignmentsResult{}, serviceProblem(ProblemConflict)
		}
		if _, duplicate := seen[mailbox.Handle]; duplicate {
			return MailboxAssignmentsResult{}, serviceProblem(ProblemConflict)
		}
		seen[mailbox.Handle] = struct{}{}
		mapped, ok := mapDiscoveredMailbox(mailbox.DisplayName, mailbox.Handle, mailbox.Role, &assigned)
		if !ok {
			return MailboxAssignmentsResult{}, serviceProblem(ProblemConflict)
		}
		public.Assignments = append(public.Assignments, mapped)
	}
	if err := public.validate(); err != nil {
		return MailboxAssignmentsResult{}, serviceProblem(ProblemConflict)
	}
	return public, nil
}

func (service *Service) ReadMailboxAssignments(ctx context.Context, principal sessionauth.Principal) (MailboxAssignmentsResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return MailboxAssignmentsResult{}, err
	}
	if service == nil || service.assignments == nil {
		return MailboxAssignmentsResult{}, serviceProblem(ProblemUnavailable)
	}
	rows, err := service.assignments.LoadPrimaryMailboxAssignments(ctx, principal.AccountID)
	if err != nil {
		return MailboxAssignmentsResult{}, mapGoogleSetupError(err)
	}
	result := MailboxAssignmentsResult{Assignments: make([]DiscoveredMailbox, 0, len(rows))}
	for _, row := range rows {
		mapped, ok := mapMailboxAssignment(row)
		if !ok {
			return MailboxAssignmentsResult{}, serviceProblem(ProblemConflict)
		}
		result.Assignments = append(result.Assignments, mapped)
	}
	if err := result.validate(); err != nil {
		return MailboxAssignmentsResult{}, serviceProblem(ProblemConflict)
	}
	return result, nil
}

func mapMailboxAssignment(row postgres.MailboxAssignment) (DiscoveredMailbox, bool) {
	logical := row.LogicalMailboxID
	result, ok := mapDiscoveredMailbox(row.DisplayName, row.MailboxHandle, string(row.Role), &logical)
	if ok && row.AuthorityEpoch != 0 {
		result.AuthorityEpoch = strconv.FormatUint(row.AuthorityEpoch, 10)
	}
	return result, ok
}

func mapDiscoveredMailbox(displayName, handle, rawRole string, logical *identity.LogicalMailboxID) (DiscoveredMailbox, bool) {
	role := rawRole
	if rawRole == string(provider.SpecialUseNone) {
		// Durable Gmail folders have no special-use role. The public client
		// vocabulary deliberately collapses that provider detail to `other`.
		role = "other"
	}
	result := DiscoveredMailbox{DisplayName: displayName, MailboxHandle: handle, Role: role}
	if logical != nil {
		copy := *logical
		result.LogicalMailboxID = &copy
	}
	return result, validateDiscoveredMailboxes([]DiscoveredMailbox{result}) == nil
}

func mapGoogleSetupError(err error) error {
	reason := providerProblemReason(err)
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return serviceProblemBecause(ProblemUnavailable, reason)
	case errors.Is(err, provider.ErrMailboxLimit):
		refusedMailboxes.Add(1)
		return serviceProblemBecause(ProblemConflict, ReasonMailboxLimitReached)
	case errors.Is(err, provider.ErrInvalid), errors.Is(err, provider.ErrResourceLimit):
		return serviceProblem(ProblemInvalidRequest)
	case errors.Is(err, provider.ErrAuthentication), errors.Is(err, provider.ErrPermission):
		return serviceProblemBecause(ProblemUnauthorized, reason)
	case errors.Is(err, provider.ErrConflict), errors.Is(err, provider.ErrNotFound):
		var providerErr *provider.ProviderError
		if errors.As(err, &providerErr) && providerErr.Tag == provider.TagConflict && providerErr.Detail == provider.DetailSignInMismatch {
			return serviceProblemBecause(ProblemConflict, ReasonProviderSignInMismatch)
		}
		return serviceProblem(ProblemConflict)
	default:
		return serviceProblemBecause(ProblemUnavailable, reason)
	}
}

// providerProblemReason is the closed reason of a provider-caused failure, or
// "" when the failure is not the provider's (or the Node can't tell).
func providerProblemReason(err error) ProblemReason {
	var providerErr *provider.ProviderError
	if !errors.As(err, &providerErr) {
		return ""
	}
	switch providerErr.Tag {
	case provider.TagAuthentication, provider.TagPermission:
		return ReasonProviderAuthentication
	case provider.TagTLS:
		return ReasonProviderTLS
	case provider.TagProtocol:
		return ReasonProviderProtocol
	case provider.TagRateLimited:
		return ReasonProviderRateLimited
	case provider.TagUnavailable:
		return failureDetailReason(providerErr.Detail)
	}
	return ""
}

func failureDetailReason(detail provider.FailureDetail) ProblemReason {
	switch detail {
	case provider.DetailDNS:
		return ReasonProviderDNS
	case provider.DetailUnreachable:
		return ReasonProviderUnreachable
	case provider.DetailTimeout:
		return ReasonProviderTimeout
	case provider.DetailTLS:
		return ReasonProviderTLS
	case provider.DetailProtocol:
		return ReasonProviderProtocol
	case provider.DetailRateLimited:
		return ReasonProviderRateLimited
	case provider.DetailUnavailable:
		return ReasonProviderUnavailable
	case provider.DetailNodeConfiguration:
		return ReasonNodeMisconfigured
	}
	return ""
}

func (service *Service) Status(ctx context.Context, principal sessionauth.Principal, _ StatusRequest) (StatusResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return StatusResult{}, err
	}
	if service == nil || service.status == nil {
		return StatusResult{}, serviceProblem(ProblemUnavailable)
	}
	head, err := service.status.ProjectionHead(ctx, principal.AccountID)
	if err != nil {
		return StatusResult{}, serviceProblem(ProblemUnavailable)
	}
	readyErr := service.status.Ready(ctx)
	if errors.Is(readyErr, context.Canceled) || errors.Is(readyErr, context.DeadlineExceeded) {
		return StatusResult{}, serviceProblem(ProblemUnavailable)
	}
	state := "ready"
	if head == 0 {
		// A newly admitted account has no projection rows until its first
		// mailbox assignment. Keep the authenticated status surface usable so
		// the client can complete provider onboarding, while explicitly marking
		// the projection as degraded.
		state = "degraded"
	}
	if readyErr != nil {
		state = "degraded"
	}
	result := StatusResult{
		Revision: strconv.FormatUint(head, 10), State: state,
	}
	if service.diagnostics != nil {
		diagnostics, diagnosticsErr := service.diagnostics.Read(ctx, principal.AccountID, head)
		if diagnosticsErr != nil {
			return StatusResult{}, serviceProblem(ProblemUnavailable)
		}
		result.Version, result.Reachability, result.SyncLag = diagnostics.Version, diagnostics.Reachability, diagnostics.SyncLag
		result.Storage, result.Backup, result.Endpoint, result.UpdateStatus = diagnostics.Storage, diagnostics.Backup, diagnostics.Endpoint, diagnostics.UpdateStatus
	}
	if diagnosticSource, ok := service.operations.(OperationalDiagnostics); ok {
		if diagnostics, diagnosticsErr := diagnosticSource.Diagnostics(ctx, principal.AccountID); diagnosticsErr == nil {
			if diagnostics.Backup != "" {
				result.Backup = diagnostics.Backup
			}
			if diagnostics.UpdateStatus != "" {
				result.UpdateStatus = diagnostics.UpdateStatus
			}
		}
	}
	if service.assignments != nil {
		// The frozen status family describes the primary provider account only;
		// every account is listed by /v1/mail/accounts.
		rows, assignmentErr := service.assignments.LoadPrimaryMailboxAssignments(ctx, principal.AccountID)
		if assignmentErr == nil {
			result.Assignments = make([]DiscoveredMailbox, 0, len(rows))
			providerIdentity := ""
			allAssignmentsCompose := true
			for _, row := range rows {
				mapped, ok := mapMailboxAssignment(row)
				if !ok {
					return StatusResult{}, serviceProblem(ProblemUnavailable)
				}
				result.Assignments = append(result.Assignments, mapped)
				if row.ProviderIdentity == "" {
					allAssignmentsCompose = false
					continue
				}
				if providerIdentity == "" {
					providerIdentity = row.ProviderIdentity
				}
				if row.ProviderIdentity != providerIdentity {
					// Several identities never make status a conflict; it
					// omits the composing identity instead.
					allAssignmentsCompose = false
				}
			}
			if allAssignmentsCompose {
				result.ProviderIdentity = providerIdentity
			}
		} else if !errors.Is(assignmentErr, provider.ErrNotFound) {
			return StatusResult{}, mapGoogleSetupError(assignmentErr)
		}
	}
	if result.Assignments == nil {
		result.Assignments = []DiscoveredMailbox{}
	}
	result.Hosted = service.hosted.status(ctx)
	return result, nil
}
