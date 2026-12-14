package clientapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"io"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/policy/convkey"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/authz"
	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/bulkmail"
	"github.com/allhappy-labs/plainpost/services/internal/node/changefeed"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/search"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	projectionCursorVersion  byte = 1
	projectionCursorSnapshot byte = 1
	projectionCursorDelta    byte = 2
)

// AttachmentCapabilities is deliberately one shared issue-and-open instance:
// projection mapping cannot create a handle that client opening resolves with
// a different store or authorization policy.
type AttachmentCapabilities interface {
	Issue(context.Context, identity.AccountID, identity.LogicalMailboxID, mail.MessageID, mail.Attachment) (string, error)
	Open(context.Context, identity.AccountID, string) (attachment.OpenedCapability, error)
}

// accountSearch is an account-bound deep search module. It never accepts a
// raw cursor key, and exposes the account only to fence factory substitution.
type accountSearch interface {
	AccountID() identity.AccountID
	// SearchV2 is the index's search merged with the provider's text
	// search (provider_search.v1).
	SearchV2(context.Context, search.RequestV2, search.ProviderSearcher) (search.PageV2, error)
}

// accountSearchFactory is a narrow test seam. Production always constructs
// repositoryAccountSearchFactory below from NewService's single dependency
// graph.
type accountSearchFactory interface {
	ForAccount(context.Context, identity.AccountID) (accountSearch, error)
}

type projectionStore interface {
	Snapshot(context.Context, identity.AccountID, projectionSnapshotRequest) (projectionSnapshotPage, error)
	Deltas(context.Context, identity.AccountID, projectionDeltaRequest) (projectionDeltaPage, error)
	ReadMessage(context.Context, identity.AccountID, mail.MessageID) (projectionMessage, error)
	// ReadMessages is ReadMessage for each ID, in order, in one read.
	ReadMessages(context.Context, identity.AccountID, []mail.MessageID) ([]projectionMessage, error)
	// PrimaryLogicalMailbox names the provider account legacy list routes
	// project. found is false only for an account without logical mailboxes.
	PrimaryLogicalMailbox(context.Context, identity.AccountID) (identity.LogicalMailboxID, bool, error)
}

// mailboxAssignmentReader is the legacy single-account assignment read: the
// primary provider account's assignments only.
type mailboxAssignmentReader interface {
	LoadPrimaryMailboxAssignments(context.Context, identity.AccountID) ([]postgres.MailboxAssignment, error)
}

// mailAccountReader lists every provider account of a Plainpost account.
type mailAccountReader interface {
	LoadMailAccounts(context.Context, identity.AccountID) ([]postgres.MailAccountRow, error)
}

// mailAccountNameReader reads the logical mailboxes the catalog names without describing; *postgres.Repository
// implements it. An account reader without it names none, as a Node before the catalog named any did.
type mailAccountNameReader interface {
	LoadMailAccountNames(context.Context, identity.AccountID) (postgres.MailAccountNames, error)
}

// mirrorCoordinateReader reads provider coordinates of projected messages for
// the mail-mode mirror route; *postgres.Repository implements it.
type mirrorCoordinateReader interface {
	MirrorCoordinates(context.Context, identity.AccountID, []mail.MessageID) ([]postgres.MirrorCoordinateRow, error)
}

type draftStateReader interface {
	ReadDraftState(context.Context, identity.AccountID, string) (DraftState, error)
}

// currentAuthorityLoader reads the Node's trust head. The authenticated
// request's signed commit is not sufficient: checks must match the head this
// Node currently holds.
type currentAuthorityLoader interface {
	Load(context.Context) (accounttrust.Head, error)
}

// errDraftNotFound is kept distinct until the HTTP boundary so a new draft
// can use CAS revision zero without turning an unavailable database into a
// new-draft success.
var errDraftNotFound = errors.New("draft state not found")

// Operations is the account-bound maintenance seam. Implementations own the
// concrete backup coordinator and erase saga; clientapi only supplies the
// authenticated account and exposes bounded, secret-free results.
type Operations interface {
	Backup(context.Context, identity.AccountID) (BackupOperationResult, error)
	Erase(context.Context, identity.AccountID) (EraseOperationResult, error)
}

// OperationalDiagnostics is an optional read-only projection owned by the
// same coordinator as the mutating operation routes.
type OperationalDiagnostics interface {
	Diagnostics(context.Context, identity.AccountID) (StatusDiagnostics, error)
}

// CoordinatorOperations is the production adapter for the existing deep
// backup coordinator and crash-resumable erase saga. It deliberately accepts
// only an opaque destination owner; the HTTP API cannot supply a path.
type CoordinatorOperations struct {
	AccountID         identity.AccountID
	BackupCoordinator *backup.Coordinator
	Destination       backup.Destination
	EraseSaga         interface {
		Stop(context.Context) error
		Purge(context.Context) ([32]byte, error)
		EraseStatus(context.Context) (lifecycle.EraseStatus, error)
	}
	EraseAcknowledge interface {
		AcknowledgeCleanup(context.Context, [32]byte) error
	}
	EraseFinalize interface {
		FinalizeAcknowledged(context.Context) error
	}
	// DestinationFactory creates a fresh, non-existing destination for every
	// capture.  Production uses this instead of a reusable "latest" path so a
	// publication uncertainty can never overwrite a known receipt.
	DestinationFactory func() (backup.Destination, error)
	// RecordReceipt durably records the opaque receipt only after the container
	// has been authenticated. It is intentionally not part of the wire result.
	RecordReceipt func(backup.Destination, backup.Receipt) error
	// VerifyReceipt is the production cryptographic verification boundary. The
	// coordinator already authenticates capture; this second owner proves that
	// the published bytes and manifest still match the receipt before readiness.
	VerifyReceipt func(context.Context, backup.Destination, backup.Receipt) error
	// RecordExternalBackup durably creates an operator obligation for every
	// published backup. It records no path and is required before reporting
	// backup success.
	RecordExternalBackup func(context.Context, identity.AccountID, backup.Receipt) error
	// ReserveExternalBackup records the blocking obligation before capture. The
	// reservation remains in force when capture or publication fails.
	ReserveExternalBackup func(context.Context, identity.AccountID) (backup.ExternalCopyReservation, error)
	// CompleteExternalBackup binds only a verified published receipt to the
	// reservation; it never clears the operator obligation.
	CompleteExternalBackup func(context.Context, identity.AccountID, backup.ExternalCopyReservation, backup.Receipt) error
	LoadReceipt            func() (backup.Destination, backup.Receipt, error)
	// OperationCoordinator is shared by the backup and erase projections for
	// one account. It holds the in-process admission lock for the whole saga.
	OperationCoordinator        *OperationCoordinator
	ExternalBackupStatus        func(context.Context, identity.AccountID) (backup.ExternalCopyStatus, error)
	MarkExternalBackupUncertain func(context.Context, identity.AccountID, backup.ExternalCopyReservation, backup.Receipt) error
	RecoverExternalBackup       func(context.Context, identity.AccountID, backup.Destination, backup.Receipt) error
	CheckpointBindingFor        func(context.Context, identity.AccountID) (lifecycle.CheckpointBinding, error)
	// RequestErase and CompleteErase are set only for a Node that is the
	// account, which is its own deletion authority: RequestErase records the
	// account's decision before anything stops, and CompleteErase runs the
	// cleanup gate against that record once the local purge is done, so the
	// erase finishes with no Central acknowledgement.
	RequestErase func(context.Context) error
	// BeforePurge runs once the erase can no longer be undone (after
	// RequestErase and Stop, right before Purge): the Node deletes its
	// Central link (Batch 7), bounded, never failing the erase. An erase
	// that fails earlier leaves the link as it was. When Central couldn't
	// be reached it returns the Node's signed deletion order wire
	// (linkwire.DeletionOrderResult), which the operator's command prints so
	// it can be carried to Central later.
	BeforePurge   func(context.Context) []byte
	CompleteErase func(context.Context) error
}

// OperationCoordinator serializes backup and erase for one account. Once an
// erase begins, backup admission remains fenced, including after a successful
// terminal erase result. The pointer is intentionally shared by copied
// CoordinatorOperations values held by the production account owner.
type OperationCoordinator struct {
	mu           sync.Mutex
	eraseStarted bool
}

func NewOperationCoordinator() *OperationCoordinator { return &OperationCoordinator{} }

func (coordinator *OperationCoordinator) lock(ctx context.Context, erase bool) (func(), error) {
	if coordinator == nil || ctx == nil || ctx.Err() != nil {
		return nil, errors.New("operation admission unavailable")
	}
	coordinator.mu.Lock()
	if !erase && coordinator.eraseStarted {
		coordinator.mu.Unlock()
		return nil, errors.New("backup blocked by erase")
	}
	if erase {
		coordinator.eraseStarted = true
	}
	return func() { coordinator.mu.Unlock() }, nil
}

func (coordinator *OperationCoordinator) markErased() {
	// eraseStarted is intentionally the permanent fence; no second mutable
	// terminal bit is needed after the saga records its durable result.
}

// Stop and Purge make the production operation wrapper usable as the
// lifecycle.ManagedData owner during startup recovery. This is deliberately
// forwarding-only: clientapi never receives the saga's capability material.
func (operations CoordinatorOperations) Stop(ctx context.Context) error {
	if operations.EraseSaga == nil {
		return errors.New("erase operation unavailable")
	}
	release, err := operations.admit(ctx, true)
	if err != nil {
		return err
	}
	defer release()
	return operations.EraseSaga.Stop(ctx)
}
func (operations CoordinatorOperations) Purge(ctx context.Context) ([32]byte, error) {
	if operations.EraseSaga == nil {
		return [32]byte{}, errors.New("erase operation unavailable")
	}
	release, err := operations.admit(ctx, true)
	if err != nil {
		return [32]byte{}, err
	}
	defer release()
	return operations.EraseSaga.Purge(ctx)
}
func (operations CoordinatorOperations) AcknowledgeCleanup(ctx context.Context, digest [32]byte) error {
	if operations.EraseAcknowledge == nil {
		return errors.New("erase acknowledgement unavailable")
	}
	release, err := operations.admit(ctx, true)
	if err != nil {
		return err
	}
	defer release()
	if err := operations.EraseAcknowledge.AcknowledgeCleanup(ctx, digest); err != nil {
		return err
	}
	if operations.OperationCoordinator != nil {
		operations.OperationCoordinator.markErased()
	}
	return nil
}

func (operations CoordinatorOperations) admit(ctx context.Context, erase bool) (func(), error) {
	if operations.OperationCoordinator == nil {
		return func() {}, nil
	}
	release, err := operations.OperationCoordinator.lock(ctx, erase)
	if err != nil {
		return nil, err
	}
	return release, nil
}

func (operations CoordinatorOperations) FinalizeAcknowledged(ctx context.Context) error {
	if operations.EraseFinalize == nil {
		return errors.New("erase finalization unavailable")
	}
	return operations.EraseFinalize.FinalizeAcknowledged(ctx)
}

func (operations CoordinatorOperations) CheckpointBinding(ctx context.Context) (lifecycle.CheckpointBinding, error) {
	if operations.CheckpointBindingFor == nil || operations.AccountID.IsZero() {
		return lifecycle.CheckpointBinding{}, errors.New("erase checkpoint binding unavailable")
	}
	return operations.CheckpointBindingFor(ctx, operations.AccountID)
}

func (operations CoordinatorOperations) Backup(ctx context.Context, account identity.AccountID) (BackupOperationResult, error) {
	release, err := operations.admit(ctx, false)
	if err != nil {
		return BackupOperationResult{}, err
	}
	defer release()
	if operations.BackupCoordinator == nil || operations.Destination == nil || operations.AccountID != account {
		return BackupOperationResult{}, errors.New("backup operation unavailable")
	}
	destination := operations.Destination
	if operations.DestinationFactory != nil {
		var err error
		destination, err = operations.DestinationFactory()
		if err != nil {
			return BackupOperationResult{}, errors.New("backup destination unavailable")
		}
	}
	if destination == nil {
		return BackupOperationResult{}, errors.New("backup destination unavailable")
	}
	var reservation backup.ExternalCopyReservation
	if operations.ReserveExternalBackup != nil {
		var reserveErr error
		reservation, reserveErr = operations.ReserveExternalBackup(ctx, account)
		if reserveErr != nil {
			return BackupOperationResult{}, backup.SanitizeBackupFailure(backup.FailureStageObligationReserve)
		}
	}
	receipt, err := operations.BackupCoordinator.Backup(ctx, destination)
	if err != nil {
		// A publication uncertainty may have a durable container and receipt.
		// The caller must retain that typed state rather than retrying with a
		// different capture. Record only a valid nonzero receipt.
		if receipt.ContainerDigest != ([32]byte{}) && receipt.ManifestDigest != ([32]byte{}) && operations.RecordReceipt != nil {
			_ = operations.RecordReceipt(destination, receipt)
		}
		if errors.Is(err, backup.ErrPublicationUncertain) && receipt.ContainerDigest != ([32]byte{}) && receipt.ManifestDigest != ([32]byte{}) && operations.MarkExternalBackupUncertain != nil {
			_ = operations.MarkExternalBackupUncertain(ctx, account, reservation, receipt)
		}
		if operations.ReserveExternalBackup == nil && receipt.ContainerDigest != ([32]byte{}) && receipt.ManifestDigest != ([32]byte{}) && operations.RecordExternalBackup != nil {
			_ = operations.RecordExternalBackup(ctx, account, receipt)
		}
		if errors.Is(err, backup.ErrPublicationUncertain) && receipt.ContainerDigest != ([32]byte{}) && receipt.ManifestDigest != ([32]byte{}) {
			return BackupOperationResult{State: BackupOperationUncertain, CompletedAt: time.Now().UTC().Format(time.RFC3339)}, nil
		}
		return BackupOperationResult{}, backup.SanitizeBackupFailure(backup.ClassifyBackupFailure(err))
	}
	if receipt.ContainerDigest == ([32]byte{}) || receipt.ManifestDigest == ([32]byte{}) {
		return BackupOperationResult{}, errors.New("backup operation unavailable")
	}
	if operations.VerifyReceipt != nil {
		if err := operations.VerifyReceipt(ctx, destination, receipt); err != nil {
			return BackupOperationResult{}, errors.New("backup verification unavailable")
		}
	}
	if operations.CompleteExternalBackup != nil {
		if err := operations.CompleteExternalBackup(ctx, account, reservation, receipt); err != nil {
			if operations.MarkExternalBackupUncertain != nil {
				_ = operations.MarkExternalBackupUncertain(ctx, account, reservation, receipt)
			}
			return BackupOperationResult{}, backup.SanitizeBackupFailure(backup.FailureStageObligationComplete)
		}
	}
	if operations.RecordReceipt != nil {
		if err := operations.RecordReceipt(destination, receipt); err != nil {
			return BackupOperationResult{}, errors.New("backup receipt unavailable")
		}
	}
	if operations.ReserveExternalBackup == nil && operations.RecordExternalBackup != nil {
		if err := operations.RecordExternalBackup(ctx, account, receipt); err != nil {
			return BackupOperationResult{}, backup.SanitizeBackupFailure(backup.FailureStageObligationComplete)
		}
	}
	return BackupOperationResult{State: BackupOperationVerified, CompletedAt: time.Now().UTC().Format(time.RFC3339)}, nil
}

// RecoverBackup is the explicit restart path for a publication-uncertain
// backup. It authenticates the persisted receipt and retries parent-directory
// fsync before completing the same reservation; it never captures anew.
func (operations CoordinatorOperations) RecoverBackup(ctx context.Context, account identity.AccountID) (BackupOperationResult, error) {
	release, err := operations.admit(ctx, false)
	if err != nil {
		return BackupOperationResult{}, err
	}
	defer release()
	if operations.AccountID != account || operations.LoadReceipt == nil || operations.RecoverExternalBackup == nil {
		return BackupOperationResult{}, errors.New("backup recovery unavailable")
	}
	destination, receipt, err := operations.LoadReceipt()
	if err != nil || destination == nil {
		return BackupOperationResult{}, errors.New("backup recovery unavailable")
	}
	if err := operations.RecoverExternalBackup(ctx, account, destination, receipt); err != nil {
		return BackupOperationResult{State: BackupOperationUncertain}, err
	}
	return BackupOperationResult{State: BackupOperationVerified, CompletedAt: time.Now().UTC().Format(time.RFC3339)}, nil
}

func (operations CoordinatorOperations) Diagnostics(ctx context.Context, account identity.AccountID) (StatusDiagnostics, error) {
	if ctx == nil || ctx.Err() != nil || operations.AccountID != account || operations.Destination == nil {
		return StatusDiagnostics{}, errors.New("operation diagnostics unavailable")
	}
	backupState := "missing"
	updateStatus := "blocked"
	if operations.LoadReceipt != nil && operations.VerifyReceipt != nil {
		destination, receipt, err := operations.LoadReceipt()
		if err == nil && destination != nil && operations.VerifyReceipt(ctx, destination, receipt) == nil {
			backupState = "verified"
			updateStatus = "ready"
			if operations.ExternalBackupStatus != nil {
				status, statusErr := operations.ExternalBackupStatus(ctx, account)
				if statusErr != nil || status != backup.ExternalCopyNone {
					// A valid local receipt does not clear an external-copy
					// obligation. Keep upgrade readiness blocked until that
					// obligation is explicitly attested.
					backupState = "missing"
					updateStatus = "blocked"
				}
			}
		}
	}
	return StatusDiagnostics{Backup: backupState, UpdateStatus: updateStatus}, nil
}

func (operations CoordinatorOperations) Erase(ctx context.Context, account identity.AccountID) (EraseOperationResult, error) {
	if operations.EraseSaga == nil || operations.AccountID != account {
		return EraseOperationResult{}, errors.New("erase operation unavailable")
	}
	release, err := operations.admit(ctx, true)
	if err != nil {
		return EraseOperationResult{}, err
	}
	defer release()
	if operations.RequestErase != nil {
		if err := operations.RequestErase(ctx); err != nil {
			return EraseOperationResult{}, err
		}
	}
	if err := operations.EraseSaga.Stop(ctx); err != nil {
		return EraseOperationResult{}, err
	}
	var deletionOrder []byte
	if operations.BeforePurge != nil {
		deletionOrder = operations.BeforePurge(ctx)
	}
	if _, err := operations.EraseSaga.Purge(ctx); err != nil {
		return EraseOperationResult{CentralLinkDeletionOrder: deletionOrder}, err
	}
	if operations.CompleteErase != nil {
		// A pending result (an external backup copy still owed) is reported
		// through the status below, as for a Central acknowledgement.
		if err := operations.CompleteErase(ctx); err != nil && !errors.Is(err, lifecycle.ErrErasurePending) {
			return EraseOperationResult{}, err
		}
	}
	status, err := operations.EraseSaga.EraseStatus(ctx)
	if err != nil || (status.RecoveryRequired && status.Phase != lifecycle.ErasePhaseBackupsPurged && status.Phase != lifecycle.ErasePhaseReceiptWritten && status.Phase != lifecycle.ErasePhaseAcknowledged) {
		return EraseOperationResult{}, errors.New("erase operation unavailable")
	}
	state := EraseOperationRecoveryRequired
	// A durable receipt is proof that local work reached the handoff point,
	// not proof that Central accepted it. Preserve recovery_required until the
	// acknowledgement phase, and let an explicit external-copy obligation take
	// priority over every otherwise-successful phase.
	if status.OperatorActionRequired {
		state = EraseOperationOperatorActionRequired
	} else if status.Phase == lifecycle.ErasePhaseAcknowledged && !status.RecoveryRequired {
		state = EraseOperationErased
		if operations.OperationCoordinator != nil {
			operations.OperationCoordinator.markErased()
		}
	}
	return EraseOperationResult{State: state, CentralLinkDeletionOrder: deletionOrder}, nil
}

type BackupOperationResult struct {
	State       BackupOperationState
	CompletedAt string
}

type EraseOperationResult struct {
	State EraseOperationState
	// CentralLinkDeletionOrder is the Node's signed order to delete its
	// Central link when the erase couldn't reach Central (never on the
	// wire: the device that asked fetched its own order first; the
	// operator's command prints it).
	CentralLinkDeletionOrder []byte
}

// BackupOperationState is the closed public result vocabulary. Unknown wire
// values are rejected during decoding rather than being treated as readiness.
type BackupOperationState string

const (
	BackupOperationVerified  BackupOperationState = "verified"
	BackupOperationUncertain BackupOperationState = "uncertain"
)

func (state BackupOperationState) valid() bool {
	return state == BackupOperationVerified || state == BackupOperationUncertain
}

// EraseOperationState is the closed public erase result vocabulary. A
// successful erase is represented only by the explicit erased state.
type EraseOperationState string

const (
	EraseOperationErased                 EraseOperationState = "erased"
	EraseOperationRecoveryRequired       EraseOperationState = "recovery_required"
	EraseOperationOperatorActionRequired EraseOperationState = "operator_action_required"
)

func (state EraseOperationState) valid() bool {
	return state == EraseOperationErased || state == EraseOperationRecoveryRequired || state == EraseOperationOperatorActionRequired
}

// SecretFree returns the same public projection intentionally; operation
// results have no fields in which a path, key, credential, ID, or raw error
// could be returned.
func (result BackupOperationResult) SecretFree() BackupOperationResult { return result }
func (result BackupOperationResult) String() string {
	return string(result.State) + ":" + result.CompletedAt
}
func (result EraseOperationResult) SecretFree() EraseOperationResult {
	return EraseOperationResult{State: result.State}
}
func (result EraseOperationResult) String() string { return string(result.State) }
func (result BackupOperationResult) validate() error {
	if !result.State.valid() || (result.CompletedAt != "" && !validTimestamp(result.CompletedAt)) {
		return ErrInvalidWire
	}
	return nil
}
func (result EraseOperationResult) validate() error {
	if !result.State.valid() {
		return ErrInvalidWire
	}
	return nil
}

type postgresMailboxAssignmentReader struct{ repository *postgres.Repository }

func (reader postgresMailboxAssignmentReader) LoadPrimaryMailboxAssignments(ctx context.Context, account identity.AccountID) ([]postgres.MailboxAssignment, error) {
	if reader.repository == nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	return reader.repository.LoadPrimaryMailboxAssignments(ctx, account)
}

type postgresDraftStateReader struct{ repository *postgres.Repository }

func (reader postgresDraftStateReader) ReadDraftState(ctx context.Context, account identity.AccountID, id string) (DraftState, error) {
	if reader.repository == nil {
		return DraftState{}, serviceProblem(ProblemUnavailable)
	}
	// Read before every Send: the state only, never the draft's (up to 35 MiB) bytes.
	head, err := reader.repository.ReadDraftHead(ctx, account, mail.DraftID(id), 0)
	if err != nil {
		return DraftState{}, err
	}
	draft := head.Draft
	state := string(draft.SyncState)
	if state == "" {
		state = string(mail.DraftLocal)
	}
	if draft.SyncState == mail.DraftAppended && draft.DeletedAt == nil {
		if _, held, err := reader.repository.ScheduledSendHolder(ctx, account, draft.ID); err != nil {
			return DraftState{}, err
		} else if held {
			state = string(mail.DraftSendScheduled)
		}
	}
	result := DraftState{DraftID: string(draft.ID), Revision: strconv.FormatUint(draft.Revision, 10), State: state}
	if err := result.validate(); err != nil {
		return DraftState{}, serviceProblem(ProblemConflict)
	}
	return result, nil
}

func (service *Service) ReadDraftState(ctx context.Context, principal sessionauth.Principal, id string) (DraftState, error) {
	if err := validatePrincipal(principal); err != nil {
		return DraftState{}, err
	}
	if service == nil || service.drafts == nil || !validIdentifier(id) {
		return DraftState{}, serviceProblem(ProblemUnavailable)
	}
	state, err := service.drafts.ReadDraftState(ctx, principal.AccountID, id)
	if err != nil {
		if errors.Is(err, mail.ErrNotFound) {
			return DraftState{}, errDraftNotFound
		}
		return DraftState{}, serviceProblem(ProblemUnavailable)
	}
	return state, nil
}

type projectionSnapshotRequest = postgres.ClientProjectionSnapshotRequest
type projectionSnapshotPage = postgres.ClientProjectionSnapshotPage
type projectionSnapshotBoundary = postgres.ClientProjectionSnapshotBoundary
type projectionDeltaRequest = postgres.ClientProjectionDeltaRequest
type projectionDeltaPage = postgres.ClientProjectionDeltaPage
type projectionDeltaChange = postgres.ClientProjectionDeltaChange
type projectionScope = postgres.ClientProjectionScope
type projectionMessage = postgres.ClientProjectionMessage

type postgresProjectionStore struct{ repository *postgres.Repository }

func (store postgresProjectionStore) Snapshot(ctx context.Context, account identity.AccountID, request projectionSnapshotRequest) (projectionSnapshotPage, error) {
	return store.repository.ClientProjectionSnapshot(ctx, account, request)
}
func (store postgresProjectionStore) Deltas(ctx context.Context, account identity.AccountID, request projectionDeltaRequest) (projectionDeltaPage, error) {
	return store.repository.ClientProjectionDeltas(ctx, account, request)
}
func (store postgresProjectionStore) ReadMessage(ctx context.Context, account identity.AccountID, id mail.MessageID) (projectionMessage, error) {
	return store.repository.ReadClientProjectionMessage(ctx, account, id)
}
func (store postgresProjectionStore) ReadMessages(ctx context.Context, account identity.AccountID, ids []mail.MessageID) ([]projectionMessage, error) {
	return store.repository.ReadClientProjectionMessages(ctx, account, ids)
}
func (store postgresProjectionStore) PrimaryLogicalMailbox(ctx context.Context, account identity.AccountID) (identity.LogicalMailboxID, bool, error) {
	return store.repository.PrimaryLogicalMailbox(ctx, account)
}

// repositoryAccountSearchFactory is the only production search construction
// path. It keeps search's account-scoped cursor-key loading inside the deep
// module rather than letting a future HTTP assembly provide a parallel key or
// factory graph.
type repositoryAccountSearchFactory struct {
	repository *postgres.Repository
	secrets    secrets.SecretStore
}

func (factory repositoryAccountSearchFactory) ForAccount(ctx context.Context, account identity.AccountID) (accountSearch, error) {
	return search.New(ctx, factory.repository, account, factory.secrets)
}

type Service struct {
	calendar    *CalendarRuntime
	store       projectionStore
	secrets     secrets.SecretStore
	attachments AttachmentCapabilities
	searches    accountSearchFactory
	mutations   mutationApplier
	google      GoogleSetup
	assignments mailboxAssignmentReader
	accounts    mailAccountReader
	coordinates mirrorCoordinateReader
	// calendarMail marks mail delta upserts for calendarFlags; nil refuses the
	// member (invalid_request).
	calendarMail     calendarMailReader
	unreadCounts     mailUnreadCountReader
	drafts           draftStateReader
	currentAuthority currentAuthorityLoader
	policyStore      notification.PolicyStore
	operations       Operations
	status           runtimeStatus
	// searchSettings reads and writes the body index settings, and
	// searchBodyIndexDefault is PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT, in
	// force while an account stores no choice.
	searchSettings         searchSettingsStore
	searchBodyIndexDefault bool
	// deviceActivity reads when each member device last had a signed
	// request accepted, for GET /v1/devices/activity.
	deviceActivity deviceActivityStore
	// mailboxLimit is the tenant's mailbox cap in force (the cell's
	// PLAINPOST_NODE_MAILBOXES_PER_TENANT, lowered by the tenant's own limit),
	// reported in /v1/mail/capabilities; nil or zero is no cap.
	mailboxLimit func(context.Context) int
	// operationLimit is the tenant's budget for user-started provider
	// operations (mutations here, provider searches through the search
	// gate); nil is no limit.
	operationLimit *provider.OperationLimiter
	// providerSearch searches message text at a mail account's provider for
	// search v2; nil leaves every account whose body index is off unanswered
	// (bodySearched false).
	providerSearch search.ProviderSearcher
	// providerSearchGate, optional, is the tenant node's search v2
	// provider-load gate; nil asks the providers ungated.
	providerSearchGate *search.ProviderGate
	// serving is the Node's readiness (runtime running and serving clients),
	// not provider coherence; nil falls back to status.
	serving       RuntimeReadiness
	diagnostics   RuntimeDiagnostics
	wakeRecovery  func()
	beginMutation func(context.Context) (func(), error)
	// recordedWake is the recorded-mutation driver's dispatcher signal (nil:
	// its own interval).
	recordedWake   *duework.Signal
	providerSync   func(context.Context, identity.AccountID) error
	providerImport ProviderImporter
	// hosted is what a hosted Node refuses; the zero value refuses nothing.
	hosted HostedPolicy
	// features is the capability list GET /v1/capabilities reports.
	features    []string
	userRecords userRecordStore
	// conversationObjects stores conversation objects; nil leaves their routes unavailable.
	conversationObjects convobject.Store
	// dataExport reads the account's records, jobs and snoozes for GET /v1/account/data-export.
	dataExport dataExportReader
	// changes wakes held mail delta requests; nil answers them at once.
	changes      *changefeed.Feed
	deltaWaiters deltaWaiterSlots
	deviceWaits  deviceWaitClosers
	trustHead    trustHeadSignal

	scheduledJobs     *scheduledJobApplier
	scheduledJobReads scheduledJobReader
	heldDrafts        heldDraftReader
	// bulkMailJobs reads a bulk_mail job and its actions for POST /v1/bulk-mail-jobs/read.
	bulkMailJobs bulkmail.JobStore
	// draftUploads stores chunked draft uploads; nil leaves the upload routes unavailable.
	draftUploads draftUploadStore
	// now is a test clock for draft uploads; nil is time.Now.
	now func() time.Time
	// mutationRuns are the signed mutations running detached from their requests
	// (mutation_runs.go); mutationAnswerWait is a test seam, zero meaning
	// mutationAnswerWait.
	mutationRuns       mutationRuns
	mutationAnswerWait time.Duration
}

// NewService constructs the production service from the one query repository,
// account-scoped secret store, and shared attachment capability service. It
// never accepts a caller account, raw cursor-authentication key, or a second
// search-construction path.
func NewService(repository *postgres.Repository, store secrets.SecretStore, attachments AttachmentCapabilities) (*Service, error) {
	if repository == nil || store == nil || attachments == nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	return &Service{
		store:        postgresProjectionStore{repository: repository},
		secrets:      store,
		attachments:  attachments,
		searches:     repositoryAccountSearchFactory{repository: repository, secrets: store},
		assignments:  postgresMailboxAssignmentReader{repository: repository},
		accounts:     repository,
		coordinates:  repository,
		calendarMail: repository,
		unreadCounts: repository,
		drafts:       postgresDraftStateReader{repository: repository},
		policyStore:  repository,
		// The self-host default; NewRuntimeService sets the configured one.
		searchSettings:         repository,
		searchBodyIndexDefault: true,
		deviceActivity:         repository,
	}, nil
}

func newService(store projectionStore, secretStore secrets.SecretStore, attachments AttachmentCapabilities) *Service {
	return newServiceWithSearches(store, secretStore, attachments, nil)
}

func newServiceWithSearches(store projectionStore, secretStore secrets.SecretStore, attachments AttachmentCapabilities, searches accountSearchFactory) *Service {
	return &Service{store: store, secrets: secretStore, attachments: attachments, searches: searches}
}

// newContentService is a test-only single-account factory helper. Production
// always uses NewService's repositoryAccountSearchFactory.
func newContentService(store projectionStore, secretStore secrets.SecretStore, attachments AttachmentCapabilities, accountSearch accountSearch) *Service {
	return newServiceWithSearches(store, secretStore, attachments, singleAccountSearch{value: accountSearch})
}

type singleAccountSearch struct{ value accountSearch }

func (factory singleAccountSearch) ForAccount(_ context.Context, account identity.AccountID) (accountSearch, error) {
	if factory.value == nil || account.IsZero() || factory.value.AccountID() != account {
		return nil, search.ErrInvalidRequest
	}
	return factory.value, nil
}

type clientProblemError struct {
	category NodeSyncProblem
	reason   ProblemReason
}

func (err clientProblemError) Error() string { return string(err.category) }

func serviceProblem(category NodeSyncProblem) error { return clientProblemError{category: category} }

// serviceProblemBecause is a problem that names why a provider-caused failure
// happened. An empty reason is a plain problem.
func serviceProblemBecause(category NodeSyncProblem, reason ProblemReason) error {
	return clientProblemError{category: category, reason: reason}
}

// ProblemCategory is the single translation point used by a future HTTP
// adapter. It intentionally exposes only the frozen five public categories.
func ProblemCategory(err error) NodeSyncProblem {
	if err == nil {
		return ""
	}
	var problem clientProblemError
	if errors.As(err, &problem) {
		return problem.category
	}
	return ProblemUnavailable
}

// ProblemReasonOf is the reason a problem carries, if any.
func ProblemReasonOf(err error) ProblemReason {
	var problem clientProblemError
	if errors.As(err, &problem) {
		return problem.reason
	}
	return ""
}

// Snapshot is the legacy single-account snapshot: it projects the primary
// provider account only, so a client that predates mail mode keeps seeing
// exactly the account it had.
func (service *Service) Snapshot(ctx context.Context, principal sessionauth.Principal, request SnapshotRequest) (SnapshotPage, error) {
	if err := validatePrincipal(principal); err != nil {
		return SnapshotPage{}, err
	}
	if service == nil || service.store == nil || request.validate() != nil {
		return SnapshotPage{}, serviceProblem(ProblemInvalidRequest)
	}
	scope, err := service.legacyProjectionScope(ctx, principal.AccountID)
	if err != nil {
		return SnapshotPage{}, err
	}
	return service.snapshot(ctx, principal, request, scope, nil)
}

// legacyProjectionScope resolves the primary logical mailbox for legacy list
// routes. An account without logical mailboxes has nothing to project, which
// the unfiltered read already returns.
func (service *Service) legacyProjectionScope(ctx context.Context, account identity.AccountID) ([]identity.LogicalMailboxID, error) {
	primary, found, err := service.store.PrimaryLogicalMailbox(ctx, account)
	if err != nil {
		return nil, mapProjectionError(err)
	}
	if !found {
		return nil, nil
	}
	return []identity.LogicalMailboxID{primary}, nil
}

// snapshot pages the projection of scope (empty = every provider account).
// A non-nil accountMailbox binds the cursor to that one provider account in
// addition to the Plainpost account, so a legacy or foreign-account cursor is
// always stale on the per-account route and vice versa.
func (service *Service) snapshot(ctx context.Context, principal sessionauth.Principal, request SnapshotRequest, scope []identity.LogicalMailboxID, accountMailbox *identity.LogicalMailboxID) (SnapshotPage, error) {
	// The legacy snapshot is one consistent read, so its cursor is bound to the projection head. The per-account
	// snapshot is a bootstrap: its client takes a delta cursor first and replays the deltas afterwards, and the page
	// order (received time, then ID) does not move under a commit. Binding it to the account-wide head restarted
	// the bootstrap on every commit of any provider account, and a large mailbox never finished (NA-2).
	binding := projectionPageBinding{label: "account", payload: []byte(principal.AccountID.String()), bindsHead: accountMailbox == nil}
	if accountMailbox != nil {
		binding.label, binding.payload = "account-mailbox", append(append([]byte(principal.AccountID.String()), 0), accountMailbox.Bytes()...)
	}
	return service.projectionPage(ctx, principal, request.After, request.Limit, binding, func(after *projectionSnapshotBoundary, expectedHead uint64) (projectionSnapshotPage, error) {
		stored, err := service.store.Snapshot(ctx, principal.AccountID, projectionSnapshotRequest{Limit: int(request.Limit) + 1, LogicalMailboxes: scope, After: after, ExpectedHead: expectedHead})
		if err != nil {
			if accountMailbox != nil && errors.Is(err, mail.ErrNotFound) {
				return projectionSnapshotPage{}, errForeignLogicalMailbox
			}
			return projectionSnapshotPage{}, mapProjectionError(err)
		}
		return stored, nil
	})
}

// projectionPageBinding is what a snapshot-shaped page's cursor is bound to besides its limit: label and payload
// name the route and its scope (the Plainpost account, a provider account, a provider mailbox), so a cursor of one
// route or scope is stale on any other; bindsHead also binds it to the projection head. scopeDigest, when set,
// replaces projectionScopeDigest for the page's own scope.
type projectionPageBinding struct {
	label       string
	payload     []byte
	bindsHead   bool
	scopeDigest func(key [sha256.Size]byte, stored projectionSnapshotPage) [sha256.Size]byte
}

// projectionPage pages a snapshot-shaped read: read returns up to limit+1 messages after the boundary (nil: the
// first page) under the projection head expectedHead (0: any head); its error is already the client's. The page
// keeps within the family's byte cap and carries a cursor while messages remain.
func (service *Service) projectionPage(ctx context.Context, principal sessionauth.Principal, after string, limit uint16, binding projectionPageBinding, read func(after *projectionSnapshotBoundary, expectedHead uint64) (projectionSnapshotPage, error)) (SnapshotPage, error) {
	key, err := service.cursorKey(ctx, principal.AccountID)
	if err != nil {
		return SnapshotPage{}, err
	}
	defer wipeClientKey(key[:])
	accountHash := projectionDigest(key, binding.label, binding.payload)
	var start *projectionSnapshotBoundary
	var expectedHead uint64
	var cursor *snapshotCursor
	if after != "" {
		cursor, err = decodeSnapshotCursor(key, after)
		if err != nil || !hmac.Equal(cursor.accountHash[:], accountHash[:]) || cursor.limit != limit {
			return SnapshotPage{}, serviceProblem(ProblemStaleCursor)
		}
		start = &projectionSnapshotBoundary{ReceivedAt: cursor.receivedAt, MessageID: cursor.messageID}
		if binding.bindsHead {
			expectedHead = cursor.head
		}
	}
	stored, err := read(start, expectedHead)
	if err != nil {
		return SnapshotPage{}, err
	}
	scopeHash := projectionScopeDigest(key, stored.Scope, stored.RestoreGeneration)
	if binding.scopeDigest != nil {
		scopeHash = binding.scopeDigest(key, stored)
	}
	if cursor != nil && (binding.bindsHead && cursor.head != stored.Head || !hmac.Equal(cursor.scopeHash[:], scopeHash[:])) {
		return SnapshotPage{}, serviceProblem(ProblemStaleCursor)
	}
	page := SnapshotPage{Messages: make([]Message, 0, min(int(limit), len(stored.Messages))), Revision: strconv.FormatUint(stored.Head, 10)}
	sizer := newSnapshotSizer(page.Revision)
	for _, item := range stored.Messages {
		if len(page.Messages) == int(limit) {
			break
		}
		message, err := service.mapMessage(ctx, principal.AccountID, item)
		if err != nil {
			return SnapshotPage{}, err
		}
		if sizer.add(message) {
			page.Messages = append(page.Messages, message)
			continue
		}
		if len(page.Messages) != 0 {
			break
		}
		for !snapshotFits(SnapshotPage{Messages: []Message{message}, Revision: page.Revision}) && omitOneBody(&message) {
		}
		if !sizer.add(message) {
			return SnapshotPage{}, serviceProblem(ProblemConflict)
		}
		page.Messages = append(page.Messages, message)
		continue
	}
	if len(page.Messages) == 0 && len(stored.Messages) != 0 {
		return SnapshotPage{}, serviceProblem(ProblemConflict)
	}
	hasMore := len(page.Messages) < len(stored.Messages)
	if hasMore {
		for {
			boundary := stored.Messages[len(page.Messages)-1].Message
			page.NextCursor, err = encodeSnapshotCursor(key, snapshotCursor{accountHash: accountHash, scopeHash: scopeHash, head: stored.Head, limit: limit, receivedAt: boundary.ReceivedAt, messageID: boundary.ID})
			if err != nil {
				return SnapshotPage{}, serviceProblem(ProblemConflict)
			}
			if snapshotFits(page) {
				break
			}
			if len(page.Messages) > 1 {
				// Preserve complete bodies in a multi-message page: the cursor
				// makes the page end one record earlier instead of rewriting it.
				page.Messages = page.Messages[:len(page.Messages)-1]
				continue
			}
			for !snapshotFits(page) && omitOneBody(&page.Messages[0]) {
			}
			if !snapshotFits(page) {
				return SnapshotPage{}, serviceProblem(ProblemConflict)
			}
			break
		}
	}
	return page, nil
}

// Backup starts an on-demand backup. Only an admin device may (team-foundations design
// §2.4, owner decision 2026-11-20): a member's request is refused as unauthorized before
// anything runs.
func (service *Service) Backup(ctx context.Context, principal sessionauth.Principal, request BackupRequest) (BackupOperationResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return BackupOperationResult{}, err
	}
	// The route's policy point refused a member already; this keeps any other caller
	// of the service to the same matrix.
	if !authz.Decide(authz.Device(principal), authz.ActBackup, authz.Resource{}) {
		return BackupOperationResult{}, serviceProblem(ProblemUnauthorized)
	}
	if err := request.validate(); err != nil || service == nil || service.operations == nil {
		return BackupOperationResult{}, serviceProblem(ProblemUnavailable)
	}
	result, err := service.operations.Backup(ctx, principal.AccountID)
	if err != nil {
		return BackupOperationResult{}, serviceProblem(ProblemUnavailable)
	}
	if err := result.validate(); err != nil {
		return BackupOperationResult{}, serviceProblem(ProblemUnavailable)
	}
	return result, nil
}

// Erase erases the tenant. Only an admin device may (team-foundations design
// §2.4): a member's request is refused as unauthorized before anything runs.
func (service *Service) Erase(ctx context.Context, principal sessionauth.Principal, request EraseRequest) (EraseOperationResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return EraseOperationResult{}, err
	}
	if !authz.Decide(authz.Device(principal), authz.ActTenantErase, authz.Resource{}) {
		return EraseOperationResult{}, serviceProblem(ProblemUnauthorized)
	}
	if err := request.validate(); err != nil {
		return EraseOperationResult{}, serviceProblem(ProblemInvalidRequest)
	}
	if service == nil || service.operations == nil {
		return EraseOperationResult{}, serviceProblem(ProblemUnavailable)
	}
	result, err := service.operations.Erase(ctx, principal.AccountID)
	if err != nil {
		return EraseOperationResult{}, serviceProblem(ProblemUnavailable)
	}
	if err := result.validate(); err != nil {
		return EraseOperationResult{}, serviceProblem(ProblemUnavailable)
	}
	return result, nil
}

// Deltas is the legacy single-account delta feed of the primary provider
// account. The cursor scope hash covers that account's provider mailboxes, so
// a changed primary makes a legacy cursor stale instead of mixing accounts.
func (service *Service) Deltas(ctx context.Context, principal sessionauth.Principal, request DeltaRequest) (DeltaPage, error) {
	if err := validatePrincipal(principal); err != nil {
		return DeltaPage{}, err
	}
	// Only POST /v1/mail/deltas holds a request or marks calendar mail; the
	// legacy route does neither.
	if service == nil || service.store == nil || request.validate() != nil || request.WaitMilliseconds != 0 || request.CalendarFlags {
		return DeltaPage{}, serviceProblem(ProblemInvalidRequest)
	}
	scope, err := service.legacyProjectionScope(ctx, principal.AccountID)
	if err != nil {
		return DeltaPage{}, err
	}
	page, _, _, err := service.deltas(ctx, principal, request, scope, false)
	// The legacy page keeps its shape: only the mail delta page says that an upsert changed flags alone, or
	// names the message of a removal.
	for index := range page.Changes {
		page.Changes[index].FlagsOnly = false
		if page.Changes[index].Kind == string(mail.ProjectionMembershipRemoved) {
			page.Changes[index].MessageID = nil
		}
	}
	return page, err
}

// deltas pages the change ledger of scope (empty = every provider account).
// With excludeWaiting, accounts whose first import is incomplete are left out
// of the scope and changes and returned separately instead of making the
// whole page unavailable. With excludeWaiting and a client that reads account
// resets (delta_account_reset.v1), the cursor is bound per account
// (delta_account_cursor.go): the accounts whose own scope changed since it are
// returned as reset, their changes left out, instead of the page being stale.
func (service *Service) deltas(ctx context.Context, principal sessionauth.Principal, request DeltaRequest, scope []identity.LogicalMailboxID, excludeWaiting bool) (page DeltaPage, waiting, reset []identity.LogicalMailboxID, err error) {
	key, err := service.cursorKey(ctx, principal.AccountID)
	if err != nil {
		return DeltaPage{}, nil, nil, err
	}
	defer wipeClientKey(key[:])
	perAccount := excludeWaiting && clientReadsAccountResets(ctx)
	accountHash := projectionDigest(key, "account", []byte(principal.AccountID.String()))
	storeRequest := projectionDeltaRequest{Limit: int(request.Limit) + 1, AfterOrdinal: -1, LogicalMailboxes: scope, ExcludeWaitingAccounts: excludeWaiting}
	var cursor *deltaCursor
	var accounts *accountDeltaCursor
	if request.After == "" {
		storeRequest.Bootstrap = true
	} else {
		if perAccount {
			accounts, _ = decodeAccountDeltaCursor(key, request.After)
		}
		if accounts != nil {
			if !hmac.Equal(accounts.accountHash[:], accountHash[:]) || accounts.limit != request.Limit {
				return DeltaPage{}, nil, nil, serviceProblem(ProblemStaleCursor)
			}
			storeRequest.Base, storeRequest.Target, storeRequest.AfterRevision, storeRequest.AfterOrdinal = accounts.base, accounts.target, accounts.afterRevision, accounts.afterOrdinal
			storeRequest.ResetAccounts = func(scope []projectionScope, restoreGeneration uint64) ([]identity.LogicalMailboxID, error) {
				// A restore makes another timeline of revisions: every account is stale, not one (NA-3).
				if restoreGeneration != accounts.restoreGeneration {
					return nil, postgres.ErrProjectionStale
				}
				return accounts.resetAccounts(key, scope)
			}
		} else {
			// A whole-scope cursor: every client's before #84, a client's that doesn't read resets, and a scope of
			// more accounts than a per-account cursor binds.
			cursor, err = decodeDeltaCursor(key, request.After)
			if err != nil || !hmac.Equal(cursor.accountHash[:], accountHash[:]) || cursor.limit != request.Limit {
				return DeltaPage{}, nil, nil, serviceProblem(ProblemStaleCursor)
			}
			storeRequest.Base, storeRequest.Target, storeRequest.AfterRevision, storeRequest.AfterOrdinal = cursor.base, cursor.target, cursor.afterRevision, cursor.afterOrdinal
		}
	}
	stored, err := service.store.Deltas(ctx, principal.AccountID, storeRequest)
	if err != nil {
		return DeltaPage{}, nil, nil, mapProjectionError(err)
	}
	scopeHash := projectionScopeDigest(key, stored.Scope, stored.RestoreGeneration)
	if cursor != nil && (!hmac.Equal(cursor.scopeHash[:], scopeHash[:]) || (cursor.target != 0 && cursor.target != stored.Head)) {
		return DeltaPage{}, nil, nil, serviceProblem(ProblemStaleCursor)
	}
	if accounts != nil && accounts.target != 0 && accounts.target != stored.Head {
		return DeltaPage{}, nil, nil, serviceProblem(ProblemStaleCursor)
	}
	page = DeltaPage{Changes: make([]Change, 0, min(int(request.Limit), len(stored.Changes))), Revision: strconv.FormatUint(stored.Head, 10)}
	for _, item := range stored.Changes {
		change, err := mapChange(item.Change)
		if err != nil {
			return DeltaPage{}, nil, nil, serviceProblem(ProblemConflict)
		}
		page.Changes = append(page.Changes, change)
		if len(page.Changes) == int(request.Limit) {
			break
		}
	}
	next := deltaCursor{accountHash: accountHash, scopeHash: scopeHash, base: stored.Head, limit: request.Limit, afterRevision: stored.Head, afterOrdinal: -1}
	if len(stored.Changes) > len(page.Changes) {
		if len(page.Changes) == 0 {
			return DeltaPage{}, nil, nil, serviceProblem(ProblemConflict)
		}
		last := stored.Changes[len(page.Changes)-1]
		next = deltaCursor{accountHash: accountHash, scopeHash: scopeHash, base: storeRequest.Base, target: stored.Head, limit: request.Limit, afterRevision: last.Revision, afterOrdinal: last.Ordinal}
	}
	page.NextCursor, err = service.nextDeltaCursor(key, next, perAccount, stored)
	if err != nil {
		return DeltaPage{}, nil, nil, serviceProblem(ProblemConflict)
	}
	return page, stored.WaitingAccounts, stored.ResetAccounts, nil
}

// nextDeltaCursor seals next: per account when the client reads resets and the scope fits one, whole-scope
// otherwise.
func (service *Service) nextDeltaCursor(key [sha256.Size]byte, next deltaCursor, perAccount bool, stored projectionDeltaPage) (string, error) {
	if perAccount {
		if entries, _, ok := accountScopes(key, stored.Scope); ok && len(entries) <= maxCursorAccounts {
			return encodeAccountDeltaCursor(key, accountDeltaCursor{accountHash: next.accountHash, restoreGeneration: stored.RestoreGeneration,
				base: next.base, target: next.target, limit: next.limit, afterRevision: next.afterRevision, afterOrdinal: next.afterOrdinal, accounts: entries})
		}
	}
	return encodeDeltaCursor(key, next)
}

func (service *Service) Message(ctx context.Context, principal sessionauth.Principal, request MessageRequest) (*MessageResult, error) {
	return service.message(ctx, principal, nil, request)
}

// message reads one message of the principal's account. A non-nil scope
// admits only a message whose owner logical mailbox is the scope, and refuses
// any other before its attachment capabilities are issued.
func (service *Service) message(ctx context.Context, principal sessionauth.Principal, scope *identity.LogicalMailboxID, request MessageRequest) (*MessageResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return nil, err
	}
	if service == nil || service.store == nil || request.validate() != nil {
		return nil, serviceProblem(ProblemInvalidRequest)
	}
	stored, err := service.store.ReadMessage(ctx, principal.AccountID, mail.MessageID(request.MessageID))
	if errors.Is(err, mail.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, mapProjectionError(err)
	}
	if scope != nil && stored.AttachmentOwner != *scope {
		return nil, nil
	}
	message, err := service.mapMessage(ctx, principal.AccountID, stored)
	if err != nil {
		return nil, err
	}
	result := &MessageResult{Message: message}
	if encoded, err := EncodeMessageResultV1(*result); err == nil && len(encoded) <= maxCanonicalFamilyBytes {
		return result, nil
	}
	for {
		encoded, err := EncodeMessageResultV1(*result)
		if err == nil && len(encoded) <= maxCanonicalFamilyBytes {
			return result, nil
		}
		if !omitOneBody(&result.Message) {
			return nil, serviceProblem(ProblemConflict)
		}
	}
}

// searchEngine validates request and resolves its account search module and
// scope.
func (service *Service) searchEngine(ctx context.Context, principal sessionauth.Principal, request SearchRequest) (accountSearch, search.Scope, error) {
	if err := validatePrincipal(principal); err != nil {
		return nil, search.Scope{}, err
	}
	if service == nil || service.store == nil || service.searches == nil || request.validate() != nil {
		return nil, search.Scope{}, serviceProblem(ProblemInvalidRequest)
	}
	engine, err := service.searches.ForAccount(ctx, principal.AccountID)
	if err != nil || engine == nil {
		return nil, search.Scope{}, serviceProblem(ProblemUnavailable)
	}
	if engine.AccountID() != principal.AccountID {
		return nil, search.Scope{}, serviceProblem(ProblemUnauthorized)
	}
	scope := search.Scope{Kind: search.ScopeAllCurrent}
	if len(request.LogicalMailboxIDs) != 0 {
		scope.Kind = search.ScopeSelected
		scope.Mailboxes = append([]identity.LogicalMailboxID(nil), request.LogicalMailboxIDs...)
	} else {
		// The legacy empty filter projects the primary provider account.
		legacy, err := service.legacyProjectionScope(ctx, principal.AccountID)
		if err != nil {
			return nil, search.Scope{}, err
		}
		if len(legacy) == 1 {
			scope = search.Scope{Kind: search.ScopePrimary, Mailboxes: legacy}
		}
	}
	return engine, scope, nil
}

// searchPage rereads the search module's committed ordered page and fits it
// to the family budget fits checks (the v1 or v2 encoding).
func (service *Service) searchPage(ctx context.Context, principal sessionauth.Principal, request SearchRequest, stored search.Page, fits func(SearchPage) bool) (SearchPage, error) {
	if stored.MaxScopeRevision == 0 || len(stored.Results) > int(request.Limit) || stored.NextCursor != "" && len(stored.Results) != int(request.Limit) {
		return SearchPage{}, serviceProblem(ProblemConflict)
	}
	page := SearchPage{Messages: make([]Message, 0, len(stored.Results)), NextCursor: stored.NextCursor, Owners: make([]identity.LogicalMailboxID, 0, len(stored.Results)), Revision: strconv.FormatUint(stored.MaxScopeRevision, 10)}
	ids := make([]mail.MessageID, 0, len(stored.Results))
	for _, result := range stored.Results {
		ids = append(ids, result.MessageID)
	}
	items, readErr := service.store.ReadMessages(ctx, principal.AccountID, ids)
	if readErr != nil {
		// Search has committed the exact ordered page. Omitting a disappeared
		// result would make its inherited cursor skip a client-visible item.
		if errors.Is(readErr, mail.ErrNotFound) {
			return SearchPage{}, serviceProblem(ProblemConflict)
		}
		return SearchPage{}, mapProjectionError(readErr)
	}
	if len(items) != len(stored.Results) {
		return SearchPage{}, serviceProblem(ProblemConflict)
	}
	for index, result := range stored.Results {
		item := items[index]
		if item.Message.ID != result.MessageID {
			return SearchPage{}, serviceProblem(ProblemConflict)
		}
		message, mapErr := service.mapMessage(ctx, principal.AccountID, item)
		if mapErr != nil {
			return SearchPage{}, mapErr
		}
		page.Messages = append(page.Messages, message)
		// mapMessage refused a zero owner.
		page.Owners = append(page.Owners, item.AttachmentOwner)
	}
	for !fits(page) && omitOneSearchBody(&page) {
	}
	if !fits(page) {
		return SearchPage{}, serviceProblem(ProblemConflict)
	}
	return page, nil
}

// AttachmentOpenResult is an internal streaming value for Task 4. It offers
// only frozen safe metadata and an io.ReadCloser: there is no range, seek,
// provider-reference, path, object-key, or capability-tuple surface.
type AttachmentOpenResult struct {
	Attachment Attachment
	Reader     io.ReadCloser
}

func (service *Service) OpenAttachment(ctx context.Context, principal sessionauth.Principal, request AttachmentRequest) (*AttachmentOpenResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return nil, err
	}
	if service == nil || service.attachments == nil || request.validate() != nil {
		return nil, serviceProblem(ProblemInvalidRequest)
	}
	opened, err := service.attachments.Open(ctx, principal.AccountID, request.AttachmentID)
	return openedAttachmentResult(request, opened, err)
}

func openedAttachmentResult(request AttachmentRequest, opened attachment.OpenedCapability, err error) (*AttachmentOpenResult, error) {
	if err != nil {
		if errors.Is(err, attachment.ErrNotFound) {
			return nil, nil
		}
		return nil, mapAttachmentError(err)
	}
	if opened.Reader == nil || opened.Attachment.Validate() != nil {
		if opened.Reader != nil {
			_ = opened.Reader.Close()
		}
		return nil, serviceProblem(ProblemConflict)
	}
	metadata, err := mapAttachment(request.AttachmentID, opened.Attachment)
	if err != nil {
		_ = opened.Reader.Close()
		return nil, err
	}
	return &AttachmentOpenResult{Attachment: metadata, Reader: opened.Reader}, nil
}

func (service *Service) cursorKey(ctx context.Context, account identity.AccountID) ([sha256.Size]byte, error) {
	var result [sha256.Size]byte
	if service == nil || service.secrets == nil || account.IsZero() {
		return result, serviceProblem(ProblemUnavailable)
	}
	ref, err := secrets.NewAccountSecretRef(account, secrets.SecretKindSearchCursorAuthenticationKey)
	if err != nil {
		return result, serviceProblem(ProblemUnavailable)
	}
	var key []byte
	if store, ok := service.secrets.(writeOnceSecretStore); ok {
		key, err = store.GetWriteOnce(ctx, ref)
	} else {
		key, err = service.secrets.Get(ctx, ref)
	}
	if err != nil || len(key) != len(result) {
		wipeClientKey(key)
		return result, serviceProblem(ProblemUnavailable)
	}
	defer wipeClientKey(key)
	copy(result[:], key)
	return result, nil
}

// writeOnceSecretStore reads a secret that is written once and never
// replaced, such as the cursor key, without a database read while it can
// (secrets.PostgresSecretStore.GetWriteOnce).
type writeOnceSecretStore interface {
	GetWriteOnce(context.Context, secrets.SecretRef) ([]byte, error)
}

func (service *Service) mapMessage(ctx context.Context, account identity.AccountID, item projectionMessage) (Message, error) {
	if service.attachments == nil || item.AttachmentOwner == (identity.LogicalMailboxID{}) || item.Message.Validate() != nil {
		return Message{}, serviceProblem(ProblemConflict)
	}
	message := item.Message
	// The stored key, else (a row the backfill hasn't reached) the same function of the same stored headers. It is
	// computed before the lists are narrowed to the wire's bounds: a References root the wire drops still keys it.
	conversationKey := item.ConversationKey
	if conversationKey == "" {
		conversationKey = postgres.MessageConversationKey(account, message)
	}
	if !convkey.ValidMessageKey(conversationKey) {
		return Message{}, serviceProblem(ProblemConflict)
	}
	result := Message{
		Attachments: make([]Attachment, 0, len(message.Attachments)), BCC: mapAddresses(message.BCC), CC: mapAddresses(message.CC), ConversationKey: conversationKey, Flags: mapFlags(item.Flags), From: mapAddresses(message.From), HTMLBody: mapBody(message.HTMLBody), ID: string(message.ID), InReplyTo: copyRequiredStrings(message.InReplyTo), Labels: copyRequiredStrings(item.Labels), ReceivedAt: message.ReceivedAt.UTC().Truncate(time.Second).Format(time.RFC3339), References: copyRequiredStrings(message.References), ReplyTo: mapAddresses(message.ReplyTo), Subject: message.Subject, TextBody: mapBody(message.TextBody), ThreadID: string(message.ThreadID), To: mapAddresses(message.To),
	}
	if message.SentAt != nil {
		value := message.SentAt.UTC().Truncate(time.Second).Format(time.RFC3339)
		result.SentAt = &value
	}
	if message.ListUnsubscribe != "" {
		value := message.ListUnsubscribe
		result.ListUnsubscribe = &value
	}
	if message.ListUnsubscribePost != "" {
		value := message.ListUnsubscribePost
		result.ListUnsubscribePost = &value
	}
	sort.Strings(result.Labels)
	result.Labels = uniqueStrings(result.Labels)
	conformMessageLists(&result)
	attachments := message.Attachments
	if len(attachments) > int(MaxPageSize) {
		attachments = attachments[:MaxPageSize]
	}
	for _, attachment := range attachments {
		id, err := service.attachments.Issue(ctx, account, item.AttachmentOwner, message.ID, attachment)
		if err != nil {
			return Message{}, mapAttachmentError(err)
		}
		if !validIdentifier(id) {
			return Message{}, serviceProblem(ProblemConflict)
		}
		wire, mapErr := mapAttachment(id, attachment)
		if mapErr != nil {
			return Message{}, mapErr
		}
		result.Attachments = append(result.Attachments, wire)
	}
	if result.validate() != nil {
		// Storage still holds something the strict wire family cannot carry.
		// One such message must not make every page that contains it (and so
		// the whole account) unreadable: it is served as its bare envelope.
		return minimalWireMessage(result), nil
	}
	return result, nil
}

// conformMessageLists narrows a stored message's lists to what the strict
// wire family carries. Storage keeps up to mail.MaxListEntries entries per
// list while the wire allows MaxPageSize, and a stored entry may be valid in
// storage but not on the wire. Entries that cannot be carried are dropped;
// References keeps its last entries, the ones nearest the parent message.
func conformMessageLists(message *Message) {
	for _, addresses := range []*[]Address{&message.From, &message.ReplyTo, &message.To, &message.CC, &message.BCC} {
		kept := (*addresses)[:0]
		for _, address := range *addresses {
			if len(kept) == int(MaxPageSize) {
				break
			}
			if validOptionalText(address.DisplayName, nodesyncv1.SyncAddressDisplayNameMaxUTF8Bytes) && validIdentifierBound(address.Mailbox, nodesyncv1.SyncAddressMailboxMaxUTF8Bytes) {
				kept = append(kept, address)
			}
		}
		*addresses = kept
	}
	message.InReplyTo = conformMessageReferences(message.InReplyTo, false)
	message.References = conformMessageReferences(message.References, true)
	labels := message.Labels[:0]
	for _, label := range message.Labels {
		if len(labels) == int(MaxPageSize) {
			break
		}
		if validIdentifier(label) {
			labels = append(labels, label)
		}
	}
	message.Labels = labels
}

func conformMessageReferences(values []string, keepLast bool) []string {
	valid := make([]string, 0, min(len(values), int(MaxPageSize)))
	for _, value := range values {
		if validMessageReference(value) {
			valid = append(valid, value)
		}
	}
	if len(valid) > int(MaxPageSize) {
		if keepLast {
			valid = valid[len(valid)-int(MaxPageSize):]
		} else {
			valid = valid[:MaxPageSize]
		}
	}
	return valid
}

// validListUnsubscribeHeader is a List-Unsubscribe header value the message
// family carries: absent, or 1 to mail.MaxListUnsubscribeBytes bytes of UTF-8
// without NUL.
func validListUnsubscribeHeader(value *string) bool {
	return value == nil || (*value != "" && validOptionalText(*value, mail.MaxListUnsubscribeBytes))
}

// minimalWireMessage keeps only what identifies a message in a list: its
// IDs, times, flags, a valid subject and its sender. Bodies read as
// malformed so the client never mistakes the envelope for the whole message.
func minimalWireMessage(full Message) Message {
	minimal := Message{
		Attachments: []Attachment{}, BCC: []Address{}, CC: []Address{}, ConversationKey: full.ConversationKey, Flags: full.Flags, From: []Address{}, HTMLBody: Body{State: BodyMalformed}, ID: full.ID, InReplyTo: []string{}, Labels: []string{}, ReceivedAt: full.ReceivedAt, References: []string{}, ReplyTo: []Address{}, SentAt: full.SentAt, TextBody: Body{State: BodyMalformed}, ThreadID: full.ThreadID, To: []Address{},
	}
	if validOptionalText(full.Subject, maxTextBytes) {
		minimal.Subject = full.Subject
	}
	if len(full.From) != 0 && validateAddresses(full.From[:1]) == nil {
		minimal.From = append(minimal.From, full.From[0])
	}
	if validateSortedFlags(minimal.Flags) != nil {
		minimal.Flags = []string{}
	}
	if validateSortedIdentifiers(full.Labels) == nil {
		minimal.Labels = full.Labels
	}
	return minimal
}

func mapAttachment(id string, attachment mail.Attachment) (Attachment, error) {
	if attachment.Validate() != nil || !validIdentifier(id) {
		return Attachment{}, serviceProblem(ProblemConflict)
	}
	disposition := attachment.Disposition
	if disposition == "" {
		disposition = mail.DispositionNone
	}
	wire := Attachment{Disposition: string(disposition), Filename: attachment.Filename, ID: id, MIME: attachment.MIME, Size: strconv.FormatUint(attachment.Size, 10)}
	if attachment.ContentID != "" {
		value := attachment.ContentID
		wire.ContentID = &value
	}
	if len(attachment.ContentDigest) != 0 {
		if len(attachment.ContentDigest) != sha256.Size {
			return Attachment{}, serviceProblem(ProblemConflict)
		}
		value := base64.RawURLEncoding.EncodeToString(attachment.ContentDigest)
		wire.ContentDigest = &value
	}
	if err := wire.validate(); err != nil {
		return Attachment{}, serviceProblem(ProblemConflict)
	}
	return wire, nil
}

func mapAddresses(values []mail.Address) []Address {
	result := make([]Address, len(values))
	for index, value := range values {
		result[index] = Address{DisplayName: value.DisplayName, Mailbox: value.Mailbox}
	}
	return result
}

func mapFlags(values []mail.MessageFlag) []string {
	result := make([]string, len(values))
	for index, value := range values {
		result[index] = string(value)
	}
	sort.Strings(result)
	return uniqueStrings(result)
}

func copyRequiredStrings(values []string) []string {
	return append(make([]string, 0, len(values)), values...)
}

func mapBody(value mail.BodyValue) Body {
	result := Body{State: BodyState(value.State)}
	if value.State == mail.BodyComplete {
		text := value.Value
		result.Value = &text
	}
	return result
}

func omitOneBody(message *Message) bool {
	if message.HTMLBody.State == BodyComplete {
		message.HTMLBody = Body{State: BodyOmittedOversized}
		return true
	}
	if message.TextBody.State == BodyComplete {
		message.TextBody = Body{State: BodyOmittedOversized}
		return true
	}
	return false
}

// omitOneSearchBody applies the frozen family budget policy globally in
// committed result order: every HTML body is considered before any text body.
func omitOneSearchBody(page *SearchPage) bool {
	for index := range page.Messages {
		if page.Messages[index].HTMLBody.State == BodyComplete {
			page.Messages[index].HTMLBody = Body{State: BodyOmittedOversized}
			return true
		}
	}
	for index := range page.Messages {
		if page.Messages[index].TextBody.State == BodyComplete {
			page.Messages[index].TextBody = Body{State: BodyOmittedOversized}
			return true
		}
	}
	return false
}

func snapshotFits(page SnapshotPage) bool {
	encoded, err := EncodeSnapshotPageV1(page)
	return err == nil && len(encoded) <= maxCanonicalFamilyBytes
}

// snapshotSizer is snapshotFits for a page without a cursor that grows one
// message at a time. The page's encoding is its frame plus each message's own
// encoding and a comma between two, and a page is valid when each of its
// messages is: so each message is validated and encoded once, where asking
// snapshotFits of every longer page encoded the whole page again per message
// (most of a 50-message snapshot's CPU).
type snapshotSizer struct {
	size, count int
	ok          bool
}

func newSnapshotSizer(revision string) snapshotSizer {
	frame, err := EncodeSnapshotPageV1(SnapshotPage{Messages: []Message{}, Revision: revision})
	return snapshotSizer{size: len(frame), ok: err == nil}
}

// add reports whether the page with message appended fits, and counts message if so.
func (sizer *snapshotSizer) add(message Message) bool {
	if !sizer.ok || sizer.count >= int(MaxPageSize) || message.validate() != nil {
		return false
	}
	encoded, err := canonicalJSON(message)
	if err != nil {
		return false
	}
	size := sizer.size + len(encoded)
	if sizer.count > 0 {
		size++ // the comma
	}
	if size > maxCanonicalFamilyBytes {
		return false
	}
	sizer.size, sizer.count = size, sizer.count+1
	return true
}

func mapSearchError(err error) error {
	switch {
	case errors.Is(err, search.ErrInvalidCursor), errors.Is(err, search.ErrStaleCursor):
		return serviceProblem(ProblemStaleCursor)
	case errors.Is(err, search.ErrInvalidRequest):
		return serviceProblem(ProblemInvalidRequest)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return serviceProblem(ProblemUnavailable)
	default:
		return serviceProblem(ProblemUnavailable)
	}
}

func mapAttachmentError(err error) error {
	switch {
	case errors.Is(err, attachment.ErrNotFound), errors.Is(err, attachment.ErrNotHydrated), errors.Is(err, attachment.ErrQuotaExceeded), errors.Is(err, attachment.ErrConflict), errors.Is(err, attachment.ErrCorrupt), errors.Is(err, attachment.ErrInvalid), errors.Is(err, attachment.ErrCleanupRequired):
		return serviceProblem(ProblemConflict)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return serviceProblem(ProblemUnavailable)
	default:
		return serviceProblem(ProblemUnavailable)
	}
}

func mapChange(value mail.ProjectionChange) (Change, error) {
	if value.LogicalMailbox == (identity.LogicalMailboxID{}) {
		return Change{}, errors.New("missing logical mailbox")
	}
	result := Change{Kind: string(value.Kind), LogicalMailboxID: value.LogicalMailbox}
	switch value.Kind {
	case mail.ProjectionUpsert:
		if value.MessageID.Validate() != nil || value.ThreadID.Validate() != nil {
			return Change{}, errors.New("invalid upsert projection change")
		}
		messageID, threadID := string(value.MessageID), string(value.ThreadID)
		result.MessageID, result.ThreadID = &messageID, &threadID
		result.FlagsOnly = value.FlagsOnly
	case mail.ProjectionMembershipRemoved:
		// A removal names the message that left the mailbox; one published before the Node named them has none.
		if value.ThreadID != "" || value.MessageID != "" && value.MessageID.Validate() != nil {
			return Change{}, errors.New("invalid removal projection change")
		}
		if value.MessageID != "" {
			messageID := string(value.MessageID)
			result.MessageID = &messageID
		}
	case mail.ProjectionTombstoned:
		if value.MessageID.Validate() != nil || value.ThreadID != "" {
			return Change{}, errors.New("invalid tombstone projection change")
		}
		messageID := string(value.MessageID)
		result.MessageID = &messageID
	case mail.ProjectionEpochReset, mail.ProjectionBaselineComplete:
		if value.MessageID != "" || value.ThreadID != "" {
			return Change{}, errors.New("invalid metadata-only projection change")
		}
	default:
		return Change{}, errors.New("invalid projection change")
	}
	return result, nil
}

func validatePrincipal(principal sessionauth.Principal) error {
	if principal.AccountID.IsZero() || principal.ClientID.IsZero() || principal.NodeID.IsZero() || principal.ClientID == principal.NodeID || principal.TrustEpoch.Uint64() == 0 {
		return serviceProblem(ProblemUnauthorized)
	}
	return nil
}

func mapProjectionError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, postgres.ErrProjectionStale):
		return serviceProblem(ProblemStaleCursor)
	case errors.Is(err, postgres.ErrProjectionUnavailable):
		return serviceProblem(ProblemUnavailable)
	case errors.Is(err, mail.ErrNotFound):
		return serviceProblem(ProblemConflict)
	case errors.Is(err, mail.ErrConflict), errors.Is(err, mail.ErrRevisionMismatch), errors.Is(err, mail.ErrStaleEpoch):
		return serviceProblem(ProblemConflict)
	default:
		return serviceProblem(ProblemUnavailable)
	}
}

type snapshotCursor struct {
	accountHash, scopeHash [sha256.Size]byte
	head                   uint64
	limit                  uint16
	receivedAt             time.Time
	messageID              mail.MessageID
}

type deltaCursor struct {
	accountHash, scopeHash [sha256.Size]byte
	base, target           uint64
	limit                  uint16
	afterRevision          uint64
	afterOrdinal           int
}

func encodeSnapshotCursor(key [sha256.Size]byte, value snapshotCursor) (string, error) {
	if value.head == 0 || value.limit == 0 || value.messageID.Validate() != nil || value.receivedAt.IsZero() {
		return "", errors.New("invalid snapshot cursor")
	}
	payload := []byte{projectionCursorVersion, projectionCursorSnapshot}
	payload = append(payload, value.accountHash[:]...)
	payload = append(payload, value.scopeHash[:]...)
	payload = appendUint64(payload, value.head)
	payload = appendUint16(payload, value.limit)
	payload = appendInt64(payload, value.receivedAt.UTC().UnixMicro())
	payload = appendLength(payload, []byte(value.messageID))
	return sealProjectionCursor(key, payload)
}

func decodeSnapshotCursor(key [sha256.Size]byte, encoded string) (*snapshotCursor, error) {
	payload, err := openProjectionCursor(key, encoded, projectionCursorSnapshot)
	if err != nil || len(payload) < 2+2*sha256.Size+8+2+8+4 {
		return nil, errors.New("invalid snapshot cursor")
	}
	offset := 2
	value := &snapshotCursor{}
	copy(value.accountHash[:], payload[offset:offset+sha256.Size])
	offset += sha256.Size
	copy(value.scopeHash[:], payload[offset:offset+sha256.Size])
	offset += sha256.Size
	value.head = binary.BigEndian.Uint64(payload[offset:])
	offset += 8
	value.limit = binary.BigEndian.Uint16(payload[offset:])
	offset += 2
	value.receivedAt = time.UnixMicro(int64(binary.BigEndian.Uint64(payload[offset:]))).UTC()
	offset += 8
	id, next, ok := readLength(payload, offset)
	if !ok || next != len(payload) || value.head == 0 || value.limit == 0 {
		return nil, errors.New("invalid snapshot cursor")
	}
	value.messageID = mail.MessageID(string(id))
	if value.messageID.Validate() != nil || value.receivedAt.IsZero() {
		return nil, errors.New("invalid snapshot cursor")
	}
	return value, nil
}

func encodeDeltaCursor(key [sha256.Size]byte, value deltaCursor) (string, error) {
	if !validDeltaCursor(value) {
		return "", errors.New("invalid delta cursor")
	}
	payload := []byte{projectionCursorVersion, projectionCursorDelta}
	payload = append(payload, value.accountHash[:]...)
	payload = append(payload, value.scopeHash[:]...)
	payload = appendUint64(payload, value.base)
	payload = appendUint64(payload, value.target)
	payload = appendUint16(payload, value.limit)
	payload = appendUint64(payload, value.afterRevision)
	payload = appendUint32(payload, uint32(value.afterOrdinal+1))
	return sealProjectionCursor(key, payload)
}

func decodeDeltaCursor(key [sha256.Size]byte, encoded string) (*deltaCursor, error) {
	payload, err := openProjectionCursor(key, encoded, projectionCursorDelta)
	if err != nil || len(payload) != 2+2*sha256.Size+8+8+2+8+4 {
		return nil, errors.New("invalid delta cursor")
	}
	offset := 2
	value := &deltaCursor{}
	copy(value.accountHash[:], payload[offset:offset+sha256.Size])
	offset += sha256.Size
	copy(value.scopeHash[:], payload[offset:offset+sha256.Size])
	offset += sha256.Size
	value.base = binary.BigEndian.Uint64(payload[offset:])
	offset += 8
	value.target = binary.BigEndian.Uint64(payload[offset:])
	offset += 8
	value.limit = binary.BigEndian.Uint16(payload[offset:])
	offset += 2
	value.afterRevision = binary.BigEndian.Uint64(payload[offset:])
	offset += 8
	value.afterOrdinal = int(binary.BigEndian.Uint32(payload[offset:])) - 1
	if !validDeltaCursor(*value) {
		return nil, errors.New("invalid delta cursor")
	}
	return value, nil
}

func validDeltaCursor(value deltaCursor) bool {
	if value.limit == 0 {
		return false
	}
	if value.target == 0 {
		// A tail is an authenticated moving checkpoint. Its base is the last
		// delivered head, so it cannot carry an arbitrary revision or tuple.
		return value.base != 0 && value.afterRevision == value.base && value.afterOrdinal == -1
	}
	return value.base < value.target && value.afterRevision >= value.base && value.afterRevision <= value.target && value.afterOrdinal >= -1
}

func sealProjectionCursor(key [sha256.Size]byte, payload []byte) (string, error) {
	tag := projectionCursorTag(key, payload)
	value := base64.RawURLEncoding.EncodeToString(append(payload, tag[:]...))
	if len(value) == 0 || len(value) > maxCursorBytes {
		return "", errors.New("invalid cursor")
	}
	return value, nil
}

func openProjectionCursor(key [sha256.Size]byte, encoded string, family byte) ([]byte, error) {
	if encoded == "" || len(encoded) > maxCursorBytes {
		return nil, errors.New("invalid cursor")
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || base64.RawURLEncoding.EncodeToString(raw) != encoded || len(raw) < 2+sha256.Size || raw[0] != projectionCursorVersion || raw[1] != family {
		return nil, errors.New("invalid cursor")
	}
	payload, tag := raw[:len(raw)-sha256.Size], raw[len(raw)-sha256.Size:]
	want := projectionCursorTag(key, payload)
	if !hmac.Equal(tag, want[:]) {
		return nil, errors.New("invalid cursor")
	}
	return payload, nil
}

func projectionCursorTag(key [sha256.Size]byte, payload []byte) [sha256.Size]byte {
	return projectionDigest(key, "cursor", payload)
}

// projectionScopeDigest binds a cursor to the scope it was minted under, and to the database's restore generation:
// after a restore the projection's revisions are another timeline's, so every cursor from before it must read stale
// and send its device to mirror again, instead of continuing at a revision number that now means other changes
// (NA-3). Generation 0, a database never restored, adds nothing, so cursors minted before this binding stay good.
func projectionScopeDigest(key [sha256.Size]byte, scope []projectionScope, restoreGeneration uint64) [sha256.Size]byte {
	payload := make([]byte, 0, len(scope)*80+16)
	for _, item := range scope {
		payload = appendLength(payload, item.LogicalMailbox.Bytes())
		payload = appendLength(payload, []byte(item.ProviderMailboxID))
		payload = appendUint64(payload, item.ProviderEpoch)
	}
	if restoreGeneration != 0 {
		payload = appendLength(payload, []byte("restore-generation"))
		payload = appendUint64(payload, restoreGeneration)
	}
	return projectionDigest(key, "scope", payload)
}

func projectionDigest(key [sha256.Size]byte, label string, payload []byte) [sha256.Size]byte {
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte("Plainpost.NodeClientProjection." + label + ".v1\x00"))
	_, _ = mac.Write(payload)
	var result [sha256.Size]byte
	copy(result[:], mac.Sum(nil))
	return result
}

func appendUint16(target []byte, value uint16) []byte {
	var raw [2]byte
	binary.BigEndian.PutUint16(raw[:], value)
	return append(target, raw[:]...)
}
func appendUint32(target []byte, value uint32) []byte {
	var raw [4]byte
	binary.BigEndian.PutUint32(raw[:], value)
	return append(target, raw[:]...)
}
func appendUint64(target []byte, value uint64) []byte {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], value)
	return append(target, raw[:]...)
}
func appendInt64(target []byte, value int64) []byte { return appendUint64(target, uint64(value)) }
func appendLength(target []byte, value []byte) []byte {
	target = appendUint32(target, uint32(len(value)))
	return append(target, value...)
}

func readLength(value []byte, offset int) ([]byte, int, bool) {
	if offset+4 > len(value) {
		return nil, 0, false
	}
	length := int(binary.BigEndian.Uint32(value[offset:]))
	offset += 4
	if length < 0 || offset+length != len(value) {
		return nil, 0, false
	}
	return value[offset : offset+length], offset + length, true
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return values
	}
	result := values[:1]
	for _, value := range values[1:] {
		if value != result[len(result)-1] {
			result = append(result, value)
		}
	}
	return result
}

func wipeClientKey(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
