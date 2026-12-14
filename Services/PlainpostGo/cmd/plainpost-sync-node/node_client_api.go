package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/centrallink"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// nodeClientAPI is main's atomic client-service snapshot. Stable projection,
// attachment, Google, and status work remain callable during a recoverable
// owner reload; only durable provider-changing mutations acquire the dynamic
// generation lease and are fenced/drained for replacement.
type nodeClientAPI struct {
	servicesMu sync.RWMutex
	reads      clientapi.HTTPService
	controls   clientapi.HTTPService
	handler    http.Handler

	// admissionMu serializes the small admission decision with the dynamic
	// generation read lease. replacementMu protects the owner-bound service for
	// the full lifetime of a dispatch or reload, so replacement drains old
	// provider I/O. Every queued replacement marks pending before it waits for
	// that exclusive lease, preventing an earlier replacement from reopening a
	// short-lived generation between durable configurations.
	admissionMu      sync.Mutex
	replacementMu    sync.RWMutex
	replacementCount uint64
	mutation         clientapi.HTTPService

	// driverMu guards driverContext, the configured base of every published
	// generation's recorded-mutation driver (nodeClientAPIDependencies.Context).
	driverMu      sync.Mutex
	driverContext context.Context

	// stopJobs stops the platform's scheduler worker and waits for its running jobs
	// (shutdown); nil when there is none.
	stopJobs func(context.Context) error
	// jobs pauses the platform's scheduler worker and counts its running jobs
	// (a hand-over's reversible drain).
	jobs nodeJobControl
	// workMu guards the pause: whether it is in force, and the published mutation
	// generation and calendar workers it applies to. A generation published under
	// a pause starts paused, or its recorded-mutation driver could start a run
	// after the drain's last look.
	workMu       sync.Mutex
	workPaused   bool
	workMutation mutationRunPauser
	workCalendar calendarWorkerPauser

	// retryMu guards the background retry of a failed replacement (retrying: one
	// is running) and stopped, set at shutdown so none starts or goes on.
	retryMu  sync.Mutex
	retrying bool
	stopped  bool

	assemblyMu         sync.RWMutex
	mutationAuthority  clientapi.MutationAuthority
	currentAuthority   accounttrust.HeadReader
	assemblyAccount    identity.AccountID
	assemblyRepository *nodepostgres.Repository
	assemblyRuntime    nodeClientAPIRuntime
	assemblyScheduler  *scheduler.Registry
	assemblyLimits     clientapi.SendingLimits
	newMutationService func(clientapi.RuntimeMutationDependencies) (*clientapi.Service, error)
	assemblyArchive    clientapi.ArchiveFolderStarter
	// assemblyRecordedWake is the recorded-mutation driver's dispatcher
	// signal (multi mode), for every generation's service.
	assemblyRecordedWake *duework.Signal
	// trustFeatures are the capabilities of the trust routes, listed only
	// when the Node orders its account's trust.
	trustFeatures []string
	// trustHead reports the head in /v1/status, and trustSignal wakes held
	// delta requests when it moves; both only when the Node orders its trust.
	trustHead   func(context.Context) (clientapi.TrustHeadCheckpoint, error)
	trustSignal bool
	// centralLink reports the Node's Central link in /v1/status (Batch 7).
	centralLink *centrallink.Manager
}

// SetCentralLink publishes the link manager whose state /v1/status reports.
func (api *nodeClientAPI) SetCentralLink(manager *centrallink.Manager) {
	if api == nil {
		return
	}
	api.assemblyMu.Lock()
	api.centralLink = manager
	api.assemblyMu.Unlock()
}

type trustHeadSignalService interface {
	EnableTrustHeadSignal()
	NotifyTrustHeadChanged()
}

// SetTrustHead publishes the trust head source for /v1/status and turns on
// the trust-head signal of held mail delta requests (§4.3). Only a Node that
// orders its account's trust calls it.
func (api *nodeClientAPI) SetTrustHead(source func(context.Context) (clientapi.TrustHeadCheckpoint, error)) {
	if api == nil || source == nil {
		return
	}
	api.assemblyMu.Lock()
	api.trustHead, api.trustSignal = source, true
	api.assemblyMu.Unlock()
	for _, service := range api.services() {
		if signal, ok := service.(trustHeadSignalService); ok {
			signal.EnableTrustHeadSignal()
		}
	}
}

// NotifyTrustHeadChanged wakes held mail delta requests after the head
// moved.
func (api *nodeClientAPI) NotifyTrustHeadChanged() {
	if api == nil {
		return
	}
	for _, service := range api.services() {
		if signal, ok := service.(trustHeadSignalService); ok {
			signal.NotifyTrustHeadChanged()
		}
	}
}

func (api *nodeClientAPI) services() []clientapi.HTTPService {
	api.servicesMu.RLock()
	defer api.servicesMu.RUnlock()
	return []clientapi.HTTPService{api.reads, api.controls, api.mutation}
}

// SetTrustFeatures publishes the trust routes' capabilities.
func (api *nodeClientAPI) SetTrustFeatures(features []string) {
	if api == nil {
		return
	}
	api.assemblyMu.Lock()
	api.trustFeatures = append([]string(nil), features...)
	api.assemblyMu.Unlock()
}

// CloseDeviceWaits answers the held mail delta requests of a device the
// trust chain just removed.
func (api *nodeClientAPI) CloseDeviceWaits(device identity.DeviceID) {
	if api == nil {
		return
	}
	api.servicesMu.RLock()
	services := []clientapi.HTTPService{api.reads, api.controls, api.mutation}
	api.servicesMu.RUnlock()
	for _, service := range services {
		if closer, ok := service.(interface{ CloseDeviceWaits(identity.DeviceID) }); ok {
			closer.CloseDeviceWaits(device)
		}
	}
}

// SetCurrentAuthority publishes the Node's trust head store, the same one
// the session authorizer reads. Policy and calendar checks never validate
// against caller-supplied trust history alone.
func (api *nodeClientAPI) SetCurrentAuthority(store accounttrust.HeadReader) {
	if api == nil {
		return
	}
	api.assemblyMu.Lock()
	api.currentAuthority = store
	api.assemblyMu.Unlock()
}

func (api *nodeClientAPI) CurrentAuthority() accounttrust.HeadReader {
	if api == nil {
		return nil
	}
	api.assemblyMu.RLock()
	store := api.currentAuthority
	api.assemblyMu.RUnlock()
	return store
}

type nodeClientAPIDependencies struct {
	// Context is the base the published generation's recorded-mutation driver
	// detaches from (context.WithoutCancel), so the driver keeps its tenant.
	// Without one the driver does not start.
	Context        context.Context
	Reads          clientapi.HTTPService
	Controls       clientapi.HTTPService
	Mutation       clientapi.HTTPService
	ClientAPIReady func(context.Context) error
	MutationReady  func(context.Context) error
	// Hosted is what a hosted Node refuses; the zero value refuses nothing.
	Hosted clientapi.HostedPolicy
}

func newNodeClientAPI(dependencies nodeClientAPIDependencies) *nodeClientAPI {
	api := &nodeClientAPI{}
	if dependencies.Reads != nil || dependencies.Controls != nil || dependencies.Mutation != nil || dependencies.ClientAPIReady != nil || dependencies.MutationReady != nil {
		api.Configure(dependencies)
	}
	return api
}

// Configure publishes the post-bootstrap stable service snapshot and the
// exact runtime admission functions. It is intentionally unavailable before
// that point; the deferred HTTP handler never falls back to the former 404.
func (api *nodeClientAPI) Configure(dependencies nodeClientAPIDependencies) {
	if api == nil {
		return
	}
	api.servicesMu.Lock()
	api.reads = dependencies.Reads
	api.controls = dependencies.Controls
	// The version handshake stands in front of every client route: a hosted Node is the multi-tenant one.
	api.handler = clientapi.HandshakeMiddleware(dependencies.Hosted.Multi, 0)(clientapi.NewHTTPHandler(clientapi.HTTPDependencies{Service: api, ClientAPIReady: dependencies.ClientAPIReady, MutationReady: dependencies.MutationReady, Hosted: dependencies.Hosted}))
	api.servicesMu.Unlock()
	api.publishWorkCalendar(dependencies.Reads)
	api.driverMu.Lock()
	api.driverContext = dependencies.Context
	api.driverMu.Unlock()
	api.replacementMu.Lock()
	api.mutation = dependencies.Mutation
	api.publishWorkGeneration(dependencies.Mutation)
	startRecordedDriver(dependencies.Context, dependencies.Mutation)
	api.replacementMu.Unlock()
	api.assemblyMu.RLock()
	signal := api.trustSignal
	api.assemblyMu.RUnlock()
	if signal {
		for _, service := range api.services() {
			if value, ok := service.(trustHeadSignalService); ok {
				value.EnableTrustHeadSignal()
			}
		}
	}
}

// SetMutationAuthority publishes the exact trust authorizer constructed by
// deferredClientAuth. It must happen before Runtime starts: the dynamic
// mutation service is otherwise deliberately impossible to assemble.
func (api *nodeClientAPI) SetMutationAuthority(authority clientapi.MutationAuthority) {
	if api == nil {
		return
	}
	api.assemblyMu.Lock()
	api.mutationAuthority = authority
	api.assemblyMu.Unlock()
}

func (api *nodeClientAPI) MutationAuthority() clientapi.MutationAuthority {
	if api == nil {
		return nil
	}
	api.assemblyMu.RLock()
	authority := api.mutationAuthority
	api.assemblyMu.RUnlock()
	return authority
}

func (api *nodeClientAPI) configureAssembly(account identity.AccountID, repository *nodepostgres.Repository, runtime nodeClientAPIRuntime, jobs *scheduler.Registry, limits clientapi.SendingLimits, build func(clientapi.RuntimeMutationDependencies) (*clientapi.Service, error), archive clientapi.ArchiveFolderStarter, recordedWake *duework.Signal) {
	if api == nil {
		return
	}
	api.assemblyMu.Lock()
	api.assemblyAccount = account
	api.assemblyRepository = repository
	api.assemblyRuntime = runtime
	api.assemblyScheduler = jobs
	api.assemblyLimits = limits
	api.newMutationService = build
	api.assemblyArchive = archive
	api.assemblyRecordedWake = recordedWake
	api.assemblyMu.Unlock()
}

// Reconfigure is the Google setup callback. It has no dynamic read lease, so
// AssignMailbox can call it inline. ReplaceMutation fences new mutation
// dispatches, drains any old provider call, reloads runtime owners, and binds
// a fresh service to Runtime's detached current-owner snapshot.
func (api *nodeClientAPI) Reconfigure(ctx context.Context, account identity.AccountID) error {
	if api == nil || ctx == nil {
		return errors.New("node client mutation replacement is unavailable")
	}
	api.assemblyMu.RLock()
	configuredAccount := api.assemblyAccount
	repository := api.assemblyRepository
	runtime := api.assemblyRuntime
	jobs := api.assemblyScheduler
	limits := api.assemblyLimits
	build := api.newMutationService
	authority := api.mutationAuthority
	archive := api.assemblyArchive
	recordedWake := api.assemblyRecordedWake
	api.assemblyMu.RUnlock()
	if account.IsZero() || account != configuredAccount || repository == nil || runtime == nil || build == nil || authority == nil {
		return errors.New("node client mutation replacement is unavailable")
	}
	return api.ReplaceMutation(ctx, func(reloadCtx context.Context) error {
		return runtime.Reconfigure(reloadCtx, account)
	}, func(context.Context) (clientapi.HTTPService, error) {
		service, err := build(clientapi.RuntimeMutationDependencies{
			ArchiveFolder: archive,
			Repository:    repository,
			Account:       account,
			Authority:     authority,
			Owners:        runtime.CurrentSessionOwners(),
			DraftCleanup:  runtime,
			WakeRecovery:  runtime.WakeRecovery,
			BeginMutation: runtime.BeginMutation,
			Scheduler:     jobs,
			SendingLimits: limits,
			RecordedWake:  recordedWake,
			// As the first assembly: an applied move or delete reconciles the folder it left.
			MailboxReconcile: runtime.RequestMailboxReconcile,
		})
		if err != nil {
			return nil, err
		}
		return service, nil
	})
}

func (api *nodeClientAPI) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if api == nil {
		logRequestDiagnostic("client-api-handler", errors.New("node client API owner is unavailable"))
		clientapi.NewHTTPHandler(clientapi.HTTPDependencies{}).ServeHTTP(writer, request)
		return
	}
	api.servicesMu.RLock()
	handler := api.handler
	api.servicesMu.RUnlock()
	if handler == nil {
		logRequestDiagnostic("client-api-handler", errors.New("node client API handler is unavailable"))
		clientapi.NewHTTPHandler(clientapi.HTTPDependencies{}).ServeHTTP(writer, request)
		return
	}
	handler.ServeHTTP(writer, request)
}

func (api *nodeClientAPI) Snapshot(ctx context.Context, principal sessionauth.Principal, request clientapi.SnapshotRequest) (clientapi.SnapshotPage, error) {
	service := api.readService()
	if service == nil {
		err := errors.New("node client reads are unavailable")
		logRequestDiagnostic("client-api-snapshot", err)
		return clientapi.SnapshotPage{}, err
	}
	page, err := service.Snapshot(ctx, principal, request)
	if err != nil {
		logRequestDiagnostic("client-api-snapshot", err)
	}
	return page, err
}

func (api *nodeClientAPI) Deltas(ctx context.Context, principal sessionauth.Principal, request clientapi.DeltaRequest) (clientapi.DeltaPage, error) {
	service := api.readService()
	if service == nil {
		return clientapi.DeltaPage{}, errors.New("node client reads are unavailable")
	}
	return service.Deltas(ctx, principal, request)
}

// SearchV2 forwards search v2 (provider_search.v1) to the stable read
// service.
func (api *nodeClientAPI) SearchV2(ctx context.Context, principal sessionauth.Principal, request clientapi.SearchRequest) (clientapi.SearchPage, bool, error) {
	service, ok := api.readService().(clientapi.SearchV2Service)
	if !ok {
		return clientapi.SearchPage{}, false, errors.New("node client reads are unavailable")
	}
	return service.SearchV2(ctx, principal, request)
}

func (api *nodeClientAPI) Message(ctx context.Context, principal sessionauth.Principal, request clientapi.MessageRequest) (*clientapi.MessageResult, error) {
	service := api.readService()
	if service == nil {
		return nil, errors.New("node client reads are unavailable")
	}
	return service.Message(ctx, principal, request)
}

func (api *nodeClientAPI) OpenAttachment(ctx context.Context, principal sessionauth.Principal, request clientapi.AttachmentRequest) (*clientapi.AttachmentOpenResult, error) {
	service := api.readService()
	if service == nil {
		return nil, errors.New("node client reads are unavailable")
	}
	return service.OpenAttachment(ctx, principal, request)
}

func (api *nodeClientAPI) ReadDraftState(ctx context.Context, principal sessionauth.Principal, id string) (clientapi.DraftState, error) {
	service := api.readService()
	reader, ok := service.(clientapi.DraftStateReader)
	if !ok {
		return clientapi.DraftState{}, errors.New("node client draft state is unavailable")
	}
	return reader.ReadDraftState(ctx, principal, id)
}

func (api *nodeClientAPI) ConfigureGoogleAccount(ctx context.Context, principal sessionauth.Principal, request clientapi.GoogleProvisionRequest) (clientapi.GoogleProvisionResult, error) {
	service := api.controlService()
	if service == nil {
		return clientapi.GoogleProvisionResult{}, errors.New("node client controls are unavailable")
	}
	return service.ConfigureGoogleAccount(ctx, principal, request)
}

func (api *nodeClientAPI) AssignMailbox(ctx context.Context, principal sessionauth.Principal, request clientapi.MailboxAssignmentsRequest) (clientapi.MailboxAssignmentsResult, error) {
	service := api.controlService()
	if service == nil {
		return clientapi.MailboxAssignmentsResult{}, errors.New("node client controls are unavailable")
	}
	return service.AssignMailbox(ctx, principal, request)
}

func (api *nodeClientAPI) ReadMailboxAssignments(ctx context.Context, principal sessionauth.Principal) (clientapi.MailboxAssignmentsResult, error) {
	service := api.controlService()
	if service == nil {
		return clientapi.MailboxAssignmentsResult{}, errors.New("node client controls are unavailable")
	}
	return service.ReadMailboxAssignments(ctx, principal)
}

func (api *nodeClientAPI) Status(ctx context.Context, principal sessionauth.Principal, request clientapi.StatusRequest) (clientapi.StatusResult, error) {
	service := api.controlService()
	if service == nil {
		return clientapi.StatusResult{}, errors.New("node client controls are unavailable")
	}
	result, err := service.Status(ctx, principal, request)
	if err != nil {
		return result, err
	}
	api.assemblyMu.RLock()
	source, link := api.trustHead, api.centralLink
	api.assemblyMu.RUnlock()
	if source != nil {
		head, headErr := source(ctx)
		if headErr != nil {
			return clientapi.StatusResult{}, headErr
		}
		result.TrustHead = &head
	}
	// Only displayed by the apps; a link that can't be read leaves the
	// member out rather than failing the status.
	if link != nil {
		if object, ok := link.StatusObject(ctx); ok {
			result.CentralLink = object
		}
	}
	return result, nil
}

// Capabilities forwards to the stable control service; a service without the
// capability leaves /v1/capabilities unavailable.
func (api *nodeClientAPI) Capabilities(ctx context.Context, principal sessionauth.Principal) (clientapi.NodeCapabilities, error) {
	service, ok := api.controlService().(clientapi.CapabilitiesService)
	if !ok {
		return clientapi.NodeCapabilities{}, errors.New("node capabilities are unavailable")
	}
	result, err := service.Capabilities(ctx, principal)
	if err != nil {
		return result, err
	}
	api.assemblyMu.RLock()
	extra := api.trustFeatures
	api.assemblyMu.RUnlock()
	if len(extra) > 0 {
		result.Features = append(append([]string(nil), result.Features...), extra...)
		sort.Strings(result.Features)
	}
	return result, nil
}

var _ clientapi.CapabilitiesService = (*nodeClientAPI)(nil)

func (api *nodeClientAPI) userRecordService() (clientapi.UserRecordService, error) {
	service, ok := api.controlService().(clientapi.UserRecordService)
	if !ok {
		return nil, errors.New("node user records are unavailable")
	}
	return service, nil
}

func (api *nodeClientAPI) UserRecordChanges(ctx context.Context, principal sessionauth.Principal, request clientapi.UserRecordChangesRequest) (clientapi.UserRecordChangesResult, error) {
	service, err := api.userRecordService()
	if err != nil {
		return clientapi.UserRecordChangesResult{}, err
	}
	return service.UserRecordChanges(ctx, principal, request)
}

func (api *nodeClientAPI) PutUserRecord(ctx context.Context, principal sessionauth.Principal, kind, recordID string, request clientapi.UserRecordWriteRequest) (clientapi.UserRecordResult, error) {
	service, err := api.userRecordService()
	if err != nil {
		return clientapi.UserRecordResult{}, err
	}
	return service.PutUserRecord(ctx, principal, kind, recordID, request)
}

func (api *nodeClientAPI) DeleteUserRecord(ctx context.Context, principal sessionauth.Principal, kind, recordID string, request clientapi.UserRecordWriteRequest) (clientapi.UserRecordResult, error) {
	service, err := api.userRecordService()
	if err != nil {
		return clientapi.UserRecordResult{}, err
	}
	return service.DeleteUserRecord(ctx, principal, kind, recordID, request)
}

var _ clientapi.UserRecordService = (*nodeClientAPI)(nil)

func (api *nodeClientAPI) conversationObjectService() (clientapi.ConversationObjectService, error) {
	service, ok := api.controlService().(clientapi.ConversationObjectService)
	if !ok {
		return nil, errors.New("node conversation objects are unavailable")
	}
	return service, nil
}

func (api *nodeClientAPI) ConversationObjectChanges(ctx context.Context, principal sessionauth.Principal, request convobjects.ChangesRequest) (convobjects.ChangesResult, error) {
	service, err := api.conversationObjectService()
	if err != nil {
		return convobjects.ChangesResult{}, err
	}
	return service.ConversationObjectChanges(ctx, principal, request)
}

func (api *nodeClientAPI) WriteConversationObject(ctx context.Context, principal sessionauth.Principal, request convobjects.WriteRequest) (convobjects.WriteResult, error) {
	service, err := api.conversationObjectService()
	if err != nil {
		return convobjects.WriteResult{}, err
	}
	return service.WriteConversationObject(ctx, principal, request)
}

var _ clientapi.ConversationObjectService = (*nodeClientAPI)(nil)

func (api *nodeClientAPI) ReadScheduledJobs(ctx context.Context, principal sessionauth.Principal, request clientapi.ScheduledJobsReadRequest) (clientapi.ScheduledJobsResult, error) {
	reader, ok := api.controlService().(clientapi.ScheduledJobReader)
	if !ok {
		return clientapi.ScheduledJobsResult{}, errors.New("node scheduled jobs are unavailable")
	}
	return reader.ReadScheduledJobs(ctx, principal, request)
}

var _ clientapi.ScheduledJobReader = (*nodeClientAPI)(nil)

func (api *nodeClientAPI) ReadBulkMailJob(ctx context.Context, principal sessionauth.Principal, request clientapi.BulkMailJobReadRequest) (clientapi.BulkMailJobResult, error) {
	reader, ok := api.controlService().(clientapi.BulkMailJobReader)
	if !ok {
		return clientapi.BulkMailJobResult{}, errors.New("node bulk mail jobs are unavailable")
	}
	return reader.ReadBulkMailJob(ctx, principal, request)
}

var _ clientapi.BulkMailJobReader = (*nodeClientAPI)(nil)

func (api *nodeClientAPI) ReadHeldDraft(ctx context.Context, principal sessionauth.Principal, request clientapi.HeldDraftReadRequest) (clientapi.HeldDraft, error) {
	reader, ok := api.controlService().(clientapi.HeldDraftReader)
	if !ok {
		return clientapi.HeldDraft{}, errors.New("node held drafts are unavailable")
	}
	return reader.ReadHeldDraft(ctx, principal, request)
}

var _ clientapi.HeldDraftReader = (*nodeClientAPI)(nil)

func (api *nodeClientAPI) ReadHeldDraftChunk(ctx context.Context, principal sessionauth.Principal, request clientapi.HeldDraftChunkRequest) (clientapi.HeldDraftChunk, error) {
	reader, ok := api.controlService().(clientapi.HeldDraftChunkReader)
	if !ok {
		return clientapi.HeldDraftChunk{}, errors.New("node held drafts are unavailable")
	}
	return reader.ReadHeldDraftChunk(ctx, principal, request)
}

var _ clientapi.HeldDraftChunkReader = (*nodeClientAPI)(nil)

func (api *nodeClientAPI) ReadDraftUpload(ctx context.Context, principal sessionauth.Principal, request clientapi.DraftUploadReadRequest) (clientapi.DraftUploadStatus, error) {
	uploads, ok := api.controlService().(clientapi.DraftUploadService)
	if !ok {
		return clientapi.DraftUploadStatus{}, errors.New("node draft uploads are unavailable")
	}
	return uploads.ReadDraftUpload(ctx, principal, request)
}

func (api *nodeClientAPI) PutDraftUploadChunk(ctx context.Context, principal sessionauth.Principal, chunk clientapi.DraftUploadChunk) (clientapi.DraftUploadStatus, error) {
	uploads, ok := api.controlService().(clientapi.DraftUploadService)
	if !ok {
		return clientapi.DraftUploadStatus{}, errors.New("node draft uploads are unavailable")
	}
	return uploads.PutDraftUploadChunk(ctx, principal, chunk)
}

var _ clientapi.DraftUploadService = (*nodeClientAPI)(nil)

func (api *nodeClientAPI) ReadNotificationPolicy(ctx context.Context, principal sessionauth.Principal, request clientapi.NotificationPolicyReadRequest) (clientapi.NotificationPolicyResult, error) {
	service, ok := api.controlService().(clientapi.NotificationPolicyService)
	if !ok {
		return clientapi.NotificationPolicyResult{}, errors.New("node notification policy is unavailable")
	}
	return service.ReadNotificationPolicy(ctx, principal, request)
}

func (api *nodeClientAPI) UpdateNotificationPolicy(ctx context.Context, principal sessionauth.Principal, request clientapi.NotificationPolicyUpdateRequest) (clientapi.NotificationPolicyResult, error) {
	service, ok := api.controlService().(clientapi.NotificationPolicyService)
	if !ok {
		return clientapi.NotificationPolicyResult{}, errors.New("node notification policy is unavailable")
	}
	return service.UpdateNotificationPolicy(ctx, principal, request)
}

var _ clientapi.NotificationPolicyService = (*nodeClientAPI)(nil)

// SearchSettings and PutSearchSettings forward to the stable control service;
// one without them keeps GET and PUT /v1/search/settings unavailable.
func (api *nodeClientAPI) SearchSettings(ctx context.Context, principal sessionauth.Principal) (clientapi.SearchSettingsResult, error) {
	service, ok := api.controlService().(clientapi.SearchSettingsService)
	if !ok {
		return clientapi.SearchSettingsResult{}, errors.New("node search settings are unavailable")
	}
	return service.SearchSettings(ctx, principal)
}

func (api *nodeClientAPI) PutSearchSettings(ctx context.Context, principal sessionauth.Principal, request clientapi.SearchSettingsUpdateRequest) (clientapi.SearchSettingsResult, error) {
	service, ok := api.controlService().(clientapi.SearchSettingsService)
	if !ok {
		return clientapi.SearchSettingsResult{}, errors.New("node search settings are unavailable")
	}
	return service.PutSearchSettings(ctx, principal, request)
}

var _ clientapi.SearchSettingsService = (*nodeClientAPI)(nil)

// DeviceActivity forwards to the stable control service; one without it keeps
// GET /v1/devices/activity unavailable.
func (api *nodeClientAPI) DeviceActivity(ctx context.Context, principal sessionauth.Principal) (clientapi.DeviceActivityResult, error) {
	service, ok := api.controlService().(clientapi.DeviceActivityService)
	if !ok {
		return clientapi.DeviceActivityResult{}, errors.New("node device activity is unavailable")
	}
	return service.DeviceActivity(ctx, principal)
}

var _ clientapi.DeviceActivityService = (*nodeClientAPI)(nil)

// DataExport forwards to the stable control service; one without it keeps
// GET /v1/account/data-export unavailable.
func (api *nodeClientAPI) DataExport(ctx context.Context, principal sessionauth.Principal) ([]byte, error) {
	service, ok := api.controlService().(clientapi.DataExportService)
	if !ok {
		return nil, errors.New("node data export is unavailable")
	}
	return service.DataExport(ctx, principal)
}

var _ clientapi.DataExportService = (*nodeClientAPI)(nil)

func (api *nodeClientAPI) RequestProviderSync(ctx context.Context, principal sessionauth.Principal, request clientapi.ProviderSyncRequest) error {
	service := api.controlService()
	syncer, ok := service.(clientapi.ProviderSyncService)
	if !ok {
		return errors.New("node provider sync is unavailable")
	}
	return syncer.RequestProviderSync(ctx, principal, request)
}

func (api *nodeClientAPI) Backup(ctx context.Context, principal sessionauth.Principal, request clientapi.BackupRequest) (clientapi.BackupOperationResult, error) {
	service := api.controlService()
	if service == nil {
		return clientapi.BackupOperationResult{}, errors.New("node client controls are unavailable")
	}
	return service.Backup(ctx, principal, request)
}

func (api *nodeClientAPI) Erase(ctx context.Context, principal sessionauth.Principal, request clientapi.EraseRequest) (clientapi.EraseOperationResult, error) {
	service := api.controlService()
	if service == nil {
		return clientapi.EraseOperationResult{}, errors.New("node client controls are unavailable")
	}
	return service.Erase(ctx, principal, request)
}

// ApplyMutation holds the dynamic generation read lease while the generation admits the
// mutation and answers (at most clientapi's 4-second answer wait); the mutation itself runs
// detached and may outlast it. A replacement first marks itself pending under the
// admission lock, so calls arriving after that mark fail immediately rather than queue
// behind the old or replacement generation, and it drains the old generation's detached
// runs itself (ReplaceMutation).
func (api *nodeClientAPI) ApplyMutation(ctx context.Context, principal sessionauth.Principal, request clientapi.MutationRequest) (clientapi.MutationResult, error) {
	if api == nil {
		return clientapi.MutationResult{}, errors.New("node client mutation is unavailable")
	}
	api.admissionMu.Lock()
	if api.replacementCount != 0 {
		api.admissionMu.Unlock()
		return clientapi.MutationResult{}, errors.New("node client mutation is unavailable")
	}
	api.replacementMu.RLock()
	service := api.mutation
	api.admissionMu.Unlock()
	if service == nil {
		api.replacementMu.RUnlock()
		return clientapi.MutationResult{}, errors.New("node client mutation is unavailable")
	}
	result, err := service.ApplyMutation(ctx, principal, request)
	api.replacementMu.RUnlock()
	return result, err
}

// startRecordedDriver starts a published generation's recorded-mutation driver
// (clientapi.Service.StartRecordedDriver): the Node finishes the mutations it recorded,
// including those a restart or an earlier generation left behind. The driver
// detaches from ctx but keeps its tenant; without ctx it does not start, which
// is logged: the generation's recorded mutations then wait for a later one.
func startRecordedDriver(ctx context.Context, service clientapi.HTTPService) {
	driven, ok := service.(interface{ StartRecordedDriver(context.Context) })
	if !ok {
		return
	}
	if ctx == nil {
		slog.Warn("sync node recorded mutation driver not started", "reason", "no configured context")
		return
	}
	driven.StartRecordedDriver(ctx)
}

// mutationRunDrainer is a mutation service whose runs outlive their requests
// (clientapi.Service.DrainMutationRuns).
type mutationRunDrainer interface {
	DrainMutationRuns(context.Context) error
}

// nodeJobControl is nodePlatform's half of a hand-over's reversible drain.
type nodeJobControl interface {
	PauseJobs(paused bool)
	JobsInFlight() int64
}

// mutationRunPauser is a mutation service whose detached runs can be paused
// (clientapi.Service).
type mutationRunPauser interface {
	PauseMutationRuns()
	ResumeMutationRuns()
	ActiveMutationRuns() int
}

// calendarWorkerPauser is a service with durable calendar workers
// (clientapi.Service).
type calendarWorkerPauser interface {
	PauseCalendarWorkers(paused bool)
	CalendarWorkersInFlight() int
}

// PauseWork refuses new detached mutation runs, scheduled job claims and calendar
// work, and leaves what is running alone: a hand-over's drain. ResumeWork undoes it
// all, which DrainRunsBeforeRuntimeStop could not. Only the hand-over attempt that
// owns the node's drain (tenantNode.quiesce) calls them.
func (api *nodeClientAPI) PauseWork() { api.setWorkPaused(true) }

// ResumeWork ends PauseWork.
func (api *nodeClientAPI) ResumeWork() { api.setWorkPaused(false) }

func (api *nodeClientAPI) setWorkPaused(paused bool) {
	if api == nil {
		return
	}
	api.workMu.Lock()
	defer api.workMu.Unlock()
	api.workPaused = paused
	if api.jobs != nil {
		api.jobs.PauseJobs(paused)
	}
	if api.workCalendar != nil {
		api.workCalendar.PauseCalendarWorkers(paused)
	}
	if api.workMutation != nil {
		if paused {
			api.workMutation.PauseMutationRuns()
		} else {
			api.workMutation.ResumeMutationRuns()
		}
	}
}

// publishWorkGeneration makes service the generation the pause applies to, paused
// if the pause is in force. It runs before the generation's driver starts.
func (api *nodeClientAPI) publishWorkGeneration(service clientapi.HTTPService) {
	api.workMu.Lock()
	defer api.workMu.Unlock()
	api.workMutation, _ = service.(mutationRunPauser)
	if api.workPaused && api.workMutation != nil {
		api.workMutation.PauseMutationRuns()
	}
}

// publishWorkCalendar is publishWorkGeneration for the calendar workers, which
// belong to the stable service.
func (api *nodeClientAPI) publishWorkCalendar(service clientapi.HTTPService) {
	api.workMu.Lock()
	defer api.workMu.Unlock()
	api.workCalendar, _ = service.(calendarWorkerPauser)
	if api.workPaused && api.workCalendar != nil {
		api.workCalendar.PauseCalendarWorkers(true)
	}
}

// WorkInFlight counts the detached mutation runs, scheduled jobs and calendar work
// running. It only counts, since a lease round calls it at any time: a pause it
// applied could land after a hand-over's ResumeWork and last for good. It never
// blocks, so a generation being replaced counts as work: a request may hold the
// lease, and the replacement drains runs of its own.
func (api *nodeClientAPI) WorkInFlight() int {
	if api == nil {
		return 0
	}
	work := 0
	if api.jobs != nil {
		work += int(api.jobs.JobsInFlight())
	}
	api.workMu.Lock()
	calendar := api.workCalendar
	api.workMu.Unlock()
	if calendar != nil {
		work += calendar.CalendarWorkersInFlight()
	}
	if !api.replacementMu.TryRLock() {
		return work + 1
	}
	defer api.replacementMu.RUnlock()
	if counter, ok := api.mutation.(mutationRunPauser); ok {
		work += counter.ActiveMutationRuns()
	}
	return work
}

// StopJobClaims is shutdown's first step (shutdownNodeServers): the scheduler worker
// claims nothing more, so a send due during the HTTP drain stays pending for the next
// lifetime instead of starting under a shutdown that may cut it. The jobs running go
// on; DrainRunsBeforeRuntimeStop waits for them.
func (api *nodeClientAPI) StopJobClaims() {
	if api != nil && api.jobs != nil {
		api.jobs.PauseJobs(true)
	}
}

// DrainRunsBeforeRuntimeStop is shutdown's: no mutation is admitted any more, and the
// detached mutation runs and scheduled jobs in flight end (each bounded by
// runDrainTimeout) before the runtime's sessions are torn down.
func (api *nodeClientAPI) DrainRunsBeforeRuntimeStop(ctx context.Context) error {
	if api == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, runDrainTimeout)
	defer cancel()
	api.retryMu.Lock()
	api.stopped = true
	api.retryMu.Unlock()
	api.admissionMu.Lock()
	api.replacementCount++
	service := api.mutation
	api.admissionMu.Unlock()
	errs := make(chan error, 2)
	go func() {
		drainer, ok := service.(mutationRunDrainer)
		if !ok {
			errs <- nil
			return
		}
		errs <- drainer.DrainMutationRuns(ctx)
	}()
	go func() {
		if api.stopJobs == nil {
			errs <- nil
			return
		}
		errs <- api.stopJobs(ctx)
	}()
	return errors.Join(<-errs, <-errs)
}

// ReplaceMutation drains the old mutation service, invokes the runtime-owned
// reload, then publishes exactly one newly built owner generation. Stable
// reads and controls deliberately never borrow this lock, preventing setup's
// synchronous Reconfigure callback from self-deadlocking.
//
// A replacement that fails leaves no mutation generation published: every mail
// action answers unavailable. Nothing used to try again, so one failed reload (a
// database error, a request that ran out of time) kept a Node's mail actions off
// until some later import or the next restart (NL-1). A failed replacement is now
// retried in the background until a generation is published.
func (api *nodeClientAPI) ReplaceMutation(ctx context.Context, reload func(context.Context) error, build func(context.Context) (clientapi.HTTPService, error)) error {
	err := api.replaceMutation(ctx, reload, build)
	if err != nil && api != nil && reload != nil && build != nil {
		api.retryReplacement(ctx, reload, build)
	}
	return err
}

// replacementWorkTimeout bounds one replacement's reload and build. They run on
// their own context, not the caller's: the caller is usually a request (a provider
// import, bounded at 30 s), and the drain of the old generation's runs alone may
// take runDrainTimeout. On the request's context the drain used the whole budget
// and the reload then failed before it had done anything.
const replacementWorkTimeout = 2 * time.Minute

// replacementRetryDelay is the wait before the attempt-th background retry.
var replacementRetryDelay = func(attempt int) time.Duration {
	return min(time.Second<<min(attempt-1, 6), time.Minute)
}

// retryReplacement starts the one background retry of a failed replacement. It
// ends when a replacement publishes a generation (its own or another caller's),
// or when the API's lifetime does.
func (api *nodeClientAPI) retryReplacement(ctx context.Context, reload func(context.Context) error, build func(context.Context) (clientapi.HTTPService, error)) {
	api.driverMu.Lock()
	base := api.driverContext
	api.driverMu.Unlock()
	if base == nil {
		base = context.WithoutCancel(ctx)
	}
	api.retryMu.Lock()
	if api.retrying || api.stopped {
		api.retryMu.Unlock()
		return
	}
	api.retrying = true
	api.retryMu.Unlock()
	go func() {
		defer func() {
			api.retryMu.Lock()
			api.retrying = false
			api.retryMu.Unlock()
		}()
		for attempt := 1; ; attempt++ {
			timer := time.NewTimer(replacementRetryDelay(attempt))
			select {
			case <-base.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			api.retryMu.Lock()
			stopped := api.stopped
			api.retryMu.Unlock()
			api.admissionMu.Lock()
			published := api.mutation != nil
			api.admissionMu.Unlock()
			if stopped || published {
				return
			}
			err := safego.Call(safego.Runtime, func() error { return api.replaceMutation(base, reload, build) })
			if err == nil {
				slog.Info("sync node mail actions are available again after a failed runtime reload", "attempts", attempt)
				return
			}
			slog.Warn("sync node runtime reload failed; mail actions stay unavailable until it succeeds", "attempt", attempt, "error_class", fmt.Sprintf("%T", err))
		}
	}()
}

func (api *nodeClientAPI) replaceMutation(ctx context.Context, reload func(context.Context) error, build func(context.Context) (clientapi.HTTPService, error)) error {
	if api == nil || ctx == nil || reload == nil || build == nil {
		return errors.New("node client mutation replacement is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The replacement's driver starts from the configured context, never the
	// caller's (a request's): the caller may only be of the same tenant.
	api.driverMu.Lock()
	driverCtx := api.driverContext
	api.driverMu.Unlock()
	if driverCtx == nil {
		driverCtx = ctx
	} else {
		configured, _ := tenant.IDFrom(driverCtx)
		caller, _ := tenant.IDFrom(ctx)
		if caller != configured {
			return tenant.ErrTenantMismatch
		}
	}
	api.admissionMu.Lock()
	api.replacementCount++
	api.admissionMu.Unlock()

	api.replacementMu.Lock()
	old := api.mutation
	api.mutation = nil
	// The read lease ends when a request answers, not when its detached run does: wait
	// (bounded) for the old generation's runs before the reload tears their sessions down.
	// One still running after the bound is a recorded mutation the new generation's driver
	// finishes, or one the runtime's admission count keeps the reload waiting for.
	// From here the work is the Node's, not the caller's: the old generation is gone,
	// and giving up half way would leave none published.
	work := context.WithoutCancel(ctx)
	if drainer, ok := old.(mutationRunDrainer); ok {
		drainCtx, cancelDrain := context.WithTimeout(work, runDrainTimeout)
		_ = drainer.DrainMutationRuns(drainCtx)
		cancelDrain()
	}
	workCtx, cancelWork := context.WithTimeout(work, replacementWorkTimeout)
	defer cancelWork()
	err := reload(workCtx)
	var replacement clientapi.HTTPService
	if err == nil {
		replacement, err = build(workCtx)
		if replacement == nil && err == nil {
			err = errors.New("node client mutation replacement is unavailable")
		}
	}
	api.admissionMu.Lock()
	api.replacementCount--
	if err == nil && api.replacementCount == 0 {
		api.mutation = replacement
		api.publishWorkGeneration(replacement)
		startRecordedDriver(driverCtx, replacement)
	}
	api.admissionMu.Unlock()
	api.replacementMu.Unlock()
	return err
}

func (api *nodeClientAPI) readService() clientapi.HTTPService {
	if api == nil {
		return nil
	}
	api.servicesMu.RLock()
	service := api.reads
	api.servicesMu.RUnlock()
	return service
}

func (api *nodeClientAPI) controlService() clientapi.HTTPService {
	if api == nil {
		return nil
	}
	api.servicesMu.RLock()
	service := api.controls
	api.servicesMu.RUnlock()
	return service
}

// deferredNodeClientAPI keeps the listener bound from process start while the
// concrete API remains unavailable until Runtime.AfterBootstrap owns session
// owners and the attachment repository. It is never a route alias or 404
// fallback: post-auth requests receive the frozen unavailable response.
type deferredNodeClientAPI struct {
	mu          sync.RWMutex
	api         http.Handler
	unavailable http.Handler
}

func newDeferredNodeClientAPI() *deferredNodeClientAPI {
	return &deferredNodeClientAPI{unavailable: clientapi.NewHTTPHandler(clientapi.HTTPDependencies{})}
}

func (deferred *deferredNodeClientAPI) Configure(api http.Handler) {
	if deferred == nil || api == nil {
		return
	}
	deferred.mu.Lock()
	deferred.api = api
	deferred.mu.Unlock()
}

func (deferred *deferredNodeClientAPI) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if deferred == nil {
		logRequestDiagnostic("client-api-deferred", errors.New("deferred node client API owner is unavailable"))
		clientapi.NewHTTPHandler(clientapi.HTTPDependencies{}).ServeHTTP(writer, request)
		return
	}
	deferred.mu.RLock()
	api, unavailable := deferred.api, deferred.unavailable
	deferred.mu.RUnlock()
	if api == nil {
		logRequestDiagnostic("client-api-deferred", errors.New("deferred node client API handler is unavailable"))
		if unavailable == nil {
			unavailable = clientapi.NewHTTPHandler(clientapi.HTTPDependencies{})
		}
		unavailable.ServeHTTP(writer, request)
		return
	}
	api.ServeHTTP(writer, request)
}

// nodeClientHTTPDependencies is the one main-owned transport mount. It keeps
// httpserver responsible for probes plus restore/deletion base admission, and
// makes deferredClientAuth the only path that can attach a Principal before
// clientapi's post-auth ClientAPIReady/MutationReady route gates.
type nodeClientHTTPDependencies struct {
	Ready          func(context.Context) error
	Live           func(context.Context) error
	AdmissionReady func(context.Context) error
	API            http.Handler
	Auth           *deferredClientAuth
	NodeBootstrap  httpserver.NodeBootstrap
	// Hosted is the managed tier (a multi-tenant Node), for the version handshake of the routes outside the
	// client API: the trust, link and erase routes, and the bootstrap, join and recovery routes.
	Hosted bool
}

func newNodeClientHTTPHandler(dependencies nodeClientHTTPDependencies) http.Handler {
	var authenticate func(http.Handler) http.Handler
	api := dependencies.API
	var join http.Handler
	// Every route a client calls answers the version handshake, not only the client API's (which applies its
	// own, nodeClientAPI.Configure): the same admission, by the same client class.
	handshake := clientapi.HandshakeMiddleware(dependencies.Hosted, 0)
	if dependencies.Auth != nil {
		authenticate = dependencies.Auth.Middleware
		if api != nil {
			api = dependencies.Auth.TrustRoutes(api, handshake)
		}
		join = dependencies.Auth.JoinRoutes()
	}
	handler := httpserver.NewClient(httpserver.Dependencies{Ready: dependencies.Ready, Live: dependencies.Live, AdmissionReady: dependencies.AdmissionReady, ClientAPI: api, Authenticate: authenticate, NodeBootstrap: dependencies.NodeBootstrap, Handshake: handshake, Join: join})
	return newAcceptanceResponseDropHandler(handler)
}

// acceptanceResponseDropHandler is a bounded, opt-in fault injector for the
// real Node listener. It runs only in the disposable acceptance environment,
// aborts the response after the complete handler has committed its work, and
// consumes each allowlisted route once per persisted lifecycle phase. The
// standard server abort works for both HTTP/1.x and HTTP/2 without relying on
// an HTTP/1-only Hijacker.
type acceptanceResponseDropHandler struct {
	next      http.Handler
	mu        sync.Mutex
	phaseFile string
	allowed   map[string]bool
	inFlight  map[string]bool
	evidence  []acceptanceResponseDropEvidence
}

type acceptanceResponseDropEvidence struct {
	route, cycle, outcome, sequence, bodySHA256 string
}

func newAcceptanceResponseDropHandler(next http.Handler) http.Handler {
	allowed := make(map[string]bool)
	if os.Getenv("PLAINPOST_ENV") == "acceptance" {
		for _, configured := range strings.Split(os.Getenv("PLAINPOST_ACCEPTANCE_DROP_RESPONSES"), ",") {
			parts := strings.SplitN(strings.TrimSpace(configured), ":", 2)
			switch parts[0] {
			case "assignment":
				allowed[http.MethodPut+" /v1/mailboxes/assignments"] = true
			case "status":
				allowed[http.MethodGet+" /v1/status"] = true
			case "mutation":
				allowed[http.MethodPost+" /v1/mutations"] = true
			}
		}
	}
	phaseFile := os.Getenv("PLAINPOST_ACCEPTANCE_DROP_PHASE_FILE")
	if len(allowed) == 0 || phaseFile == "" {
		return next
	}
	return &acceptanceResponseDropHandler{next: next, phaseFile: phaseFile, allowed: allowed, inFlight: make(map[string]bool)}
}

type acceptanceResponseDropPhase struct {
	name   string
	routes map[string]string
}

func readAcceptanceResponseDropPhase(path string) (acceptanceResponseDropPhase, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return acceptanceResponseDropPhase{}, err
	}
	phase := acceptanceResponseDropPhase{routes: make(map[string]string)}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "phase":
			phase.name = value
		default:
			if value == "armed" || value == "replay" || value == "done" {
				phase.routes[key] = value
			}
		}
	}
	if phase.name == "" {
		return acceptanceResponseDropPhase{}, errors.New("acceptance response-drop phase is missing")
	}
	return phase, nil
}

func updateAcceptanceResponseDropRoute(path, route, state string) error {
	phase, err := readAcceptanceResponseDropPhase(path)
	if err != nil {
		return err
	}
	phase.routes[route] = state
	data := "phase=" + phase.name + "\n"
	for _, key := range []string{http.MethodGet + " /v1/status", http.MethodPut + " /v1/mailboxes/assignments", http.MethodPost + " /v1/mutations"} {
		if value, ok := phase.routes[key]; ok {
			data += key + "=" + value + "\n"
		}
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".response-drop-phase.*")
	if err != nil {
		return err
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.WriteString(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryName, path)
}

func (handler *acceptanceResponseDropHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	key := request.Method + " " + request.URL.Path
	handler.mu.Lock()
	phase, phaseErr := readAcceptanceResponseDropPhase(handler.phaseFile)
	routeState := ""
	if phaseErr == nil {
		routeState = phase.routes[key]
	}
	replayCycle := phase.name
	replay := routeState == "replay"
	inFlight := handler.inFlight[key]
	drop := handler.allowed[key] && routeState == "armed" && !inFlight
	dropCycle := phase.name
	if drop {
		handler.inFlight[key] = true
	}
	handler.mu.Unlock()
	if !drop && !replay {
		if handler.allowed[key] {
			// Bounded diagnostic for an allowlisted request that crossed the
			// injector without a drop. Only closed vocabulary is logged: no
			// path, body, header, sequence or phase file content.
			slog.Error("acceptance-response-drop-skipped", "route", key, "cycle", acceptanceResponseDropCycleLabel(phase.name), "route_state", acceptanceResponseDropStateLabel(routeState), "in_flight", inFlight, "phase_error", acceptanceResponseDropPhaseErrorLabel(phaseErr))
		}
		handler.next.ServeHTTP(writer, request)
		return
	}

	// Capture the response before considering a drop so the application handler
	// runs to completion and commits its authenticated sequence. A response is
	// only called dropped after a qualifying status and after the persisted
	// phase/evidence update succeeds. ErrAbortHandler then aborts the current
	// response on both HTTP/1.x and HTTP/2 before any response is delivered.
	recorder := httptest.NewRecorder()
	handler.next.ServeHTTP(recorder, request)
	if drop {
		if recorder.Code >= http.StatusOK && recorder.Code < http.StatusMultipleChoices {
			handler.mu.Lock()
			delete(handler.inFlight, key)
			if err := updateAcceptanceResponseDropRoute(handler.phaseFile, key, "replay"); err != nil {
				handler.mu.Unlock()
				return
			}
			sequence, digest := acceptanceRequestSequence(request), acceptanceBodyDigest(request)
			handler.evidence = append(handler.evidence, acceptanceResponseDropEvidence{route: key, cycle: dropCycle, outcome: "dropped", sequence: sequence, bodySHA256: digest})
			slog.Error("acceptance-response-drop", "route", key, "cycle", dropCycle, "outcome", "dropped", "sequence", sequence, "body_sha256", digest)
			handler.mu.Unlock()
			panic(http.ErrAbortHandler)
		}
		handler.mu.Lock()
		delete(handler.inFlight, key)
		handler.mu.Unlock()
		slog.Error("acceptance-response-drop-skipped", "route", key, "cycle", acceptanceResponseDropCycleLabel(dropCycle), "route_state", "armed", "in_flight", false, "phase_error", "none", "status_class", acceptanceResponseDropStatusClass(recorder.Code))
	}
	if replay {
		handler.mu.Lock()
		if recorder.Code >= http.StatusOK && recorder.Code < http.StatusMultipleChoices {
			if err := updateAcceptanceResponseDropRoute(handler.phaseFile, key, "done"); err != nil {
				handler.mu.Unlock()
				return
			}
			sequence, digest := acceptanceRequestSequence(request), acceptanceBodyDigest(request)
			handler.evidence = append(handler.evidence, acceptanceResponseDropEvidence{route: key, cycle: replayCycle, outcome: "replay-accepted", sequence: sequence, bodySHA256: digest})
			slog.Error("acceptance-response-drop", "route", key, "cycle", replayCycle, "outcome", "replay-accepted", "sequence", sequence, "body_sha256", digest)
		} else if isCanonicalSequenceConsumedProblem(recorder) {
			sequence, digest := acceptanceRequestSequence(request), acceptanceBodyDigest(request)
			handler.evidence = append(handler.evidence, acceptanceResponseDropEvidence{route: key, cycle: replayCycle, outcome: "exact-replay", sequence: sequence, bodySHA256: digest})
			slog.Error("acceptance-response-drop", "route", key, "cycle", replayCycle, "outcome", "exact-replay", "sequence", sequence, "body_sha256", digest)
		}
		handler.mu.Unlock()
	}
	for key, values := range recorder.Header() {
		for _, value := range values {
			writer.Header().Add(key, value)
		}
	}
	writer.WriteHeader(recorder.Code)
	_, _ = writer.Write(recorder.Body.Bytes())
}

func acceptanceResponseDropCycleLabel(name string) string {
	switch name {
	case "bootstrap", "initial", "restart":
		return name
	case "":
		return "none"
	default:
		return "other"
	}
}

func acceptanceResponseDropStateLabel(state string) string {
	switch state {
	case "armed", "replay", "done":
		return state
	default:
		return "absent"
	}
}

func acceptanceResponseDropPhaseErrorLabel(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, os.ErrNotExist):
		return "missing"
	default:
		return "unreadable"
	}
}

func acceptanceResponseDropStatusClass(code int) string {
	switch {
	case code >= 200 && code < 300:
		return "2xx"
	case code >= 400 && code < 500:
		return "4xx"
	case code >= 500 && code < 600:
		return "5xx"
	default:
		return "other"
	}
}

func isCanonicalSequenceConsumedProblem(response *httptest.ResponseRecorder) bool {
	if response.Code != http.StatusConflict {
		return false
	}
	var problem struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
	}
	decoder := json.NewDecoder(bytes.NewReader(response.Body.Bytes()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&problem); err != nil {
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return false
	}
	return problem.Type == "urn:plainpost:node-sequence-consumed" && problem.Status == http.StatusConflict
}

// acceptanceRequestSequence and acceptanceBodyDigest intentionally expose
// only correlation metadata. They let the disposable harness prove that the
// post-dispatch retry reused the same signed sequence and bytes without ever
// logging a credential or request body.
func acceptanceRequestSequence(request *http.Request) string {
	var signed struct {
		Sequence string `json:"sequence"`
	}
	if request != nil {
		if err := json.Unmarshal([]byte(request.Header.Get("Plainpost-Signed-Request")), &signed); err == nil && signed.Sequence != "" {
			return signed.Sequence
		}
	}
	return "unavailable"
}

func acceptanceBodyDigest(request *http.Request) string {
	var signed struct {
		BodySHA256 string `json:"bodySHA256"`
	}
	if request != nil {
		if err := json.Unmarshal([]byte(request.Header.Get("Plainpost-Signed-Request")), &signed); err == nil && signed.BodySHA256 != "" {
			return signed.BodySHA256
		}
	}
	return "unavailable"
}

// Mail-mode forwarding is explicit so a stable service without the capability
// keeps every /v1/mail/* route unavailable.
func (api *nodeClientAPI) mailModeService() (clientapi.MailModeService, error) {
	service, ok := api.controlService().(clientapi.MailModeService)
	if !ok {
		return nil, errors.New("mail mode capability unavailable")
	}
	return service, nil
}
func (api *nodeClientAPI) MailCapabilities(ctx context.Context, p sessionauth.Principal) (clientapi.MailCapabilities, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.MailCapabilities{}, err
	}
	return service.MailCapabilities(ctx, p)
}
func (api *nodeClientAPI) MailAccounts(ctx context.Context, p sessionauth.Principal) (clientapi.MailAccountsResult, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.MailAccountsResult{}, err
	}
	return service.MailAccounts(ctx, p)
}
func (api *nodeClientAPI) ImportGoogleToken(ctx context.Context, p sessionauth.Principal, q clientapi.GoogleTokenImportRequest) (clientapi.ProviderImportResult, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.ProviderImportResult{}, err
	}
	return service.ImportGoogleToken(ctx, p, q)
}
func (api *nodeClientAPI) GoogleProviderCapabilities(ctx context.Context, p sessionauth.Principal) (clientapi.GoogleProviderCapabilities, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.GoogleProviderCapabilities{}, err
	}
	return service.GoogleProviderCapabilities(ctx, p)
}
func (api *nodeClientAPI) AuthorizeGoogleProvider(ctx context.Context, p sessionauth.Principal, q clientapi.GoogleAuthorizeRequest) (clientapi.ProviderImportResult, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.ProviderImportResult{}, err
	}
	return service.AuthorizeGoogleProvider(ctx, p, q)
}
func (api *nodeClientAPI) ImportIMAPProvider(ctx context.Context, p sessionauth.Principal, q clientapi.IMAPProviderImportRequest) (clientapi.ProviderImportResult, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.ProviderImportResult{}, err
	}
	return service.ImportIMAPProvider(ctx, p, q)
}
func (api *nodeClientAPI) ImportGmailAppPassword(ctx context.Context, p sessionauth.Principal, q clientapi.GmailPasswordImportRequest) (clientapi.ProviderImportResult, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.ProviderImportResult{}, err
	}
	return service.ImportGmailAppPassword(ctx, p, q)
}
func (api *nodeClientAPI) MicrosoftProviderCapabilities(ctx context.Context, p sessionauth.Principal) (clientapi.MicrosoftProviderCapabilities, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.MicrosoftProviderCapabilities{}, err
	}
	return service.MicrosoftProviderCapabilities(ctx, p)
}
func (api *nodeClientAPI) AuthorizeMicrosoftProvider(ctx context.Context, p sessionauth.Principal, q clientapi.MicrosoftAuthorizeRequest) (clientapi.ProviderImportResult, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.ProviderImportResult{}, err
	}
	return service.AuthorizeMicrosoftProvider(ctx, p, q)
}
func (api *nodeClientAPI) RemoveProvider(ctx context.Context, p sessionauth.Principal, q clientapi.ProviderRemoveRequest) (clientapi.ProviderRemoveResult, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.ProviderRemoveResult{}, err
	}
	return service.RemoveProvider(ctx, p, q)
}
func (api *nodeClientAPI) MirrorCoordinates(ctx context.Context, p sessionauth.Principal, q clientapi.MirrorCoordinatesRequest) (clientapi.MirrorCoordinatesResult, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.MirrorCoordinatesResult{}, err
	}
	return service.MirrorCoordinates(ctx, p, q)
}
func (api *nodeClientAPI) AccountSnapshot(ctx context.Context, p sessionauth.Principal, q clientapi.AccountSnapshotRequest) (clientapi.SnapshotPage, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.SnapshotPage{}, err
	}
	return service.AccountSnapshot(ctx, p, q)
}
func (api *nodeClientAPI) AllAccountDeltas(ctx context.Context, p sessionauth.Principal, q clientapi.DeltaRequest) (clientapi.MailDeltaPage, error) {
	service, err := api.mailModeService()
	if err != nil {
		return clientapi.MailDeltaPage{}, err
	}
	return service.AllAccountDeltas(ctx, p, q)
}

var _ clientapi.MailModeService = (*nodeClientAPI)(nil)

// Scoped read forwarding follows the stable read service, like the legacy
// message and attachment reads. A read service without the capability keeps
// both scoped routes unavailable instead of falling back to account-wide reads.
func (api *nodeClientAPI) scopedReadService() (clientapi.MailScopedReadService, error) {
	service, ok := api.readService().(clientapi.MailScopedReadService)
	if !ok {
		return nil, errors.New("mail scoped reads unavailable")
	}
	return service, nil
}
func (api *nodeClientAPI) ScopedMessage(ctx context.Context, p sessionauth.Principal, logical identity.LogicalMailboxID, q clientapi.MessageRequest) (*clientapi.MessageResult, error) {
	service, err := api.scopedReadService()
	if err != nil {
		return nil, err
	}
	return service.ScopedMessage(ctx, p, logical, q)
}
func (api *nodeClientAPI) OpenScopedAttachment(ctx context.Context, p sessionauth.Principal, logical identity.LogicalMailboxID, q clientapi.AttachmentRequest) (*clientapi.AttachmentOpenResult, error) {
	service, err := api.scopedReadService()
	if err != nil {
		return nil, err
	}
	return service.OpenScopedAttachment(ctx, p, logical, q)
}

var _ clientapi.MailScopedReadService = (*nodeClientAPI)(nil)

// MailboxPage forwards to the mail-mode service, as the account snapshot does; a
// service without it keeps the route unavailable.
func (api *nodeClientAPI) MailboxPage(ctx context.Context, p sessionauth.Principal, q clientapi.MailboxPageRequest) (clientapi.SnapshotPage, error) {
	service, ok := api.controlService().(clientapi.MailboxPageService)
	if !ok {
		return clientapi.SnapshotPage{}, errors.New("mailbox pages unavailable")
	}
	return service.MailboxPage(ctx, p, q)
}

// ViewPage forwards to the mail-mode service, as MailboxPage does; a service
// without it keeps the route unavailable.
func (api *nodeClientAPI) ViewPage(ctx context.Context, p sessionauth.Principal, q clientapi.ViewPageRequest) (clientapi.SnapshotPage, error) {
	service, ok := api.controlService().(clientapi.ViewPageService)
	if !ok {
		return clientapi.SnapshotPage{}, errors.New("view pages unavailable")
	}
	return service.ViewPage(ctx, p, q)
}

// MailUnreadCounts forwards to the stable read service; a read service without
// it keeps the route unavailable.
func (api *nodeClientAPI) MailUnreadCounts(ctx context.Context, p sessionauth.Principal) (clientapi.MailUnreadCounts, error) {
	service, ok := api.readService().(clientapi.MailUnreadCountsService)
	if !ok {
		return clientapi.MailUnreadCounts{}, errors.New("mail unread counts unavailable")
	}
	return service.MailUnreadCounts(ctx, p)
}

// Calendar forwarding is explicit so capability probes cannot outlive missing routes.
func (api *nodeClientAPI) CalendarCapabilities(ctx context.Context, p sessionauth.Principal) (clientapi.CalendarCapabilities, error) {
	service, ok := api.controlService().(clientapi.CalendarService)
	if !ok {
		return clientapi.CalendarCapabilities{}, errors.New("calendar capability unavailable")
	}
	return service.CalendarCapabilities(ctx, p)
}
func (api *nodeClientAPI) CalendarConnections(ctx context.Context, p sessionauth.Principal) (clientapi.CalendarConnectionsResult, error) {
	service, ok := api.controlService().(clientapi.CalendarService)
	if !ok {
		return clientapi.CalendarConnectionsResult{}, errors.New("calendar capability unavailable")
	}
	return service.CalendarConnections(ctx, p)
}
func (api *nodeClientAPI) ConfigureCalendar(ctx context.Context, p sessionauth.Principal, q clientapi.CalendarConnectionCommand) (clientapi.CalendarConnectionResult, error) {
	service, ok := api.controlService().(clientapi.CalendarService)
	if !ok {
		return clientapi.CalendarConnectionResult{}, errors.New("calendar capability unavailable")
	}
	return service.ConfigureCalendar(ctx, p, q)
}
func (api *nodeClientAPI) DisconnectCalendar(ctx context.Context, p sessionauth.Principal, q clientapi.CalendarDisconnectCommand) (clientapi.CalendarConnectionResult, error) {
	service, ok := api.controlService().(clientapi.CalendarService)
	if !ok {
		return clientapi.CalendarConnectionResult{}, errors.New("calendar capability unavailable")
	}
	return service.DisconnectCalendar(ctx, p, q)
}
func (api *nodeClientAPI) CalendarWindow(ctx context.Context, p sessionauth.Principal, q clientapi.CalendarWindowRequest) (clientapi.CalendarWindowResult, error) {
	service, ok := api.controlService().(clientapi.CalendarService)
	if !ok {
		return clientapi.CalendarWindowResult{}, errors.New("calendar capability unavailable")
	}
	return service.CalendarWindow(ctx, p, q)
}
func (api *nodeClientAPI) CalendarEvent(ctx context.Context, p sessionauth.Principal, q clientapi.CalendarEventRequest) (clientapi.CalendarEventResult, error) {
	service, ok := api.controlService().(clientapi.CalendarService)
	if !ok {
		return clientapi.CalendarEventResult{}, errors.New("calendar capability unavailable")
	}
	return service.CalendarEvent(ctx, p, q)
}
func (api *nodeClientAPI) CalendarInvitations(ctx context.Context, p sessionauth.Principal, q clientapi.CalendarInvitationReadRequest) (clientapi.CalendarInvitationReadResult, error) {
	service, ok := api.controlService().(clientapi.CalendarService)
	if !ok {
		return clientapi.CalendarInvitationReadResult{}, errors.New("calendar capability unavailable")
	}
	return service.CalendarInvitations(ctx, p, q)
}
func (api *nodeClientAPI) SubmitCalendar(ctx context.Context, p sessionauth.Principal, q clientapi.CalendarCommandRequest) (clientapi.CalendarCommandResult, error) {
	service, ok := api.controlService().(clientapi.CalendarService)
	if !ok {
		return clientapi.CalendarCommandResult{}, errors.New("calendar capability unavailable")
	}
	return service.SubmitCalendar(ctx, p, q)
}
func (api *nodeClientAPI) CalendarReceipts(ctx context.Context, p sessionauth.Principal, q clientapi.CalendarOperationReadRequest) (clientapi.CalendarOperationReadResult, error) {
	service, ok := api.controlService().(clientapi.CalendarService)
	if !ok {
		return clientapi.CalendarOperationReadResult{}, errors.New("calendar capability unavailable")
	}
	return service.CalendarReceipts(ctx, p, q)
}

var _ clientapi.CalendarService = (*nodeClientAPI)(nil)

func (api *nodeClientAPI) StopCalendarWorkers(ctx context.Context) error {
	if api == nil {
		return nil
	}
	api.servicesMu.RLock()
	reads := api.reads
	api.servicesMu.RUnlock()
	if workers, ok := reads.(calendarWorkerLifecycle); ok {
		return workers.StopCalendarWorkers(ctx)
	}
	return nil
}
