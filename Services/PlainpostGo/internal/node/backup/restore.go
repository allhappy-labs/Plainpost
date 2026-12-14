package backup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/keyderivation"
)

// Restore never changes active data in place. A caller supplies an opaque
// Source and the concrete reader owner keeps path/key handling private.
type Source interface{}

var (
	ErrRestoreRejected          = errors.New("sync node restore was rejected")
	ErrRestoreBlockedByDeletion = errors.New("sync node restore is blocked by deletion")
	ErrRestoreRecoveryRequired  = errors.New("sync node restore requires recovery")
)

const maxRestoreAttachmentDepth = 64

// restoreOperation is a fail-closed single-owner lease. Contenders do not
// wait behind a context-free mutex: cancellation and an already-owned
// operation both return to the caller immediately.
type restoreOperation struct {
	once  sync.Once
	token chan struct{}
}

func (operation *restoreOperation) acquire(ctx context.Context) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	operation.once.Do(func() {
		operation.token = make(chan struct{}, 1)
		operation.token <- struct{}{}
	})
	select {
	case <-operation.token:
		return true
	default:
		return false
	}
}
func (operation *restoreOperation) release() { operation.token <- struct{}{} }

// PayloadReader is deliberately smaller than Reader so deterministic and live
// sources share the same authenticated-stream boundary.
type PayloadReader interface {
	io.Reader
	io.Closer
}

type RestoreReader interface {
	Open(context.Context, Source, [32]byte) (PayloadReader, Manifest, [32]byte, error)
}

// FileSource is the production local container source. Its path is never
// copied into journal records or returned in errors.
type FileSource struct{ Path string }

// FileDescriptorSource is an already-open, mode-0600 regular file selected by
// the operator. Restore consumes an independent descriptor copy and never
// re-opens a path; the caller retains ownership of File.
type FileDescriptorSource struct{ File *os.File }

type fileRestoreReader struct{}

// NewFileRestoreReader returns the production reader for an operator-selected
// local encrypted container. The path remains inside FileSource and is never
// persisted in restore records.
func NewFileRestoreReader() RestoreReader { return fileRestoreReader{} }

func (fileRestoreReader) Open(_ context.Context, source Source, key [32]byte) (PayloadReader, Manifest, [32]byte, error) {
	if descriptor, ok := source.(FileDescriptorSource); ok {
		// OpenFile's Reader owns and closes the descriptor it receives. Keep the
		// caller-owned source descriptor independent so a failed or successful
		// Prepare cannot turn the CLI's deferred close into a teardown error.
		readerFile, err := duplicateRestoreSourceFile(descriptor.File)
		if err != nil {
			return nil, Manifest{}, [32]byte{}, ErrRestoreRejected
		}
		reader, manifest, err := OpenFile(readerFile, key)
		if err != nil {
			_ = readerFile.Close()
			return nil, Manifest{}, [32]byte{}, restoreOpenRejection(err)
		}
		return reader, manifest, reader.Digest(), nil
	}
	file, ok := source.(FileSource)
	if !ok || file.Path == "" {
		return nil, Manifest{}, [32]byte{}, ErrRestoreRejected
	}
	reader, manifest, err := Open(file.Path, key)
	if err != nil {
		return nil, Manifest{}, [32]byte{}, restoreOpenRejection(err)
	}
	return reader, manifest, reader.Digest(), nil
}

// restoreOpenRejection is ErrRestoreRejected, also carrying ErrLegacyContainer
// when the source is a v1 container so the operator learns why.
func restoreOpenRejection(err error) error {
	if errors.Is(err, ErrLegacyContainer) {
		return fmt.Errorf("%w: %w", ErrRestoreRejected, ErrLegacyContainer)
	}
	return ErrRestoreRejected
}

type SchemaAuthority struct {
	Version uint32
	Entries []Migration
}
type Migration struct {
	Version  uint32
	Name     string
	Checksum [32]byte
}
type DatabaseStage interface {
	ID() string
	Restore(context.Context, io.Reader) error
	Validate(context.Context, SchemaAuthority) error
	Cleanup(context.Context) error
}
type AttachmentStage interface {
	ID() string
	Write(context.Context, Entry, io.Reader) error
	Seal(context.Context) ([32]byte, error)
	Cleanup(context.Context) error
}
type StagePlan struct{ Database, Attachments string }
type RestoreStages interface {
	Plan(context.Context) (StagePlan, error)
	CreateDatabase(context.Context, string) (DatabaseStage, error)
	CreateAttachments(context.Context, string) (AttachmentStage, error)
	// Verify proves that opaque IDs in a durable journal still identify the
	// exact unpublished stages before recovery can switch a reference.
	Verify(context.Context, RestoreRecord, SchemaAuthority) error
	Cleanup(context.Context, RestoreRecord) error
}

// RestoreRetirement is implemented by the production stage owner. Once both
// new references are durable, it retires the exact old restore resources
// recorded in the journal. The operation must be idempotent: a crash between
// either resource and its journal checkpoint replays this method.
type RestoreRetirement interface {
	Retire(context.Context, ActiveReferences) error
}

// RestoreActivation hands the selected database to the ordinary Node role
// before the old resources are retired. Implementations must make this
// idempotent and revoke restore-maintenance authority from the active pair.
type RestoreActivation interface {
	Activate(context.Context, ActiveReferences) error
}
type RestoreActivationVerifier interface {
	VerifyActive(context.Context, ActiveReferences, SchemaAuthority) error
}
type ActiveReferences struct {
	Database    string
	Attachments string
	// Fixed marks the original installation pair. Retiring a restore never
	// removes this entry; terminal erasure uses PurgeAll explicitly. For a
	// fixed entry Database is the exact database identity and Attachments is
	// its canonical absolute root, never an "active" alias.
	Fixed bool
}
type ReferenceStore interface {
	Current(context.Context) (ActiveReferences, error)
	SwitchDatabase(context.Context, string) error
	SwitchAttachments(context.Context, string) error
}
type RestoreJournal interface {
	Load(context.Context) (*RestoreRecord, error)
	Save(context.Context, RestoreRecord) error
	Clear(context.Context) error
}

// DeletionGate is account-bound by the production adapter. pending=true is
// authoritative: a transport error is distinct and always fails closed.
type DeletionGate interface {
	Check(context.Context) (pending bool, err error)
}

type RestorePhase string

// RestorePrepareStep is a closed, privacy-safe vocabulary for the durable
// Prepare boundary. It deliberately carries no database, URL, or filesystem
// detail; callers can use it to diagnose a rejected packaged restore without
// forwarding the underlying private error.
type RestorePrepareStep string

const (
	RestorePrepareStepUnknown                     RestorePrepareStep = "unknown"
	RestorePrepareStepContext                     RestorePrepareStep = "context"
	RestorePrepareStepJournalLoad                 RestorePrepareStep = "journal-load"
	RestorePrepareStepKey                         RestorePrepareStep = "key"
	RestorePrepareStepReaderOpen                  RestorePrepareStep = "reader-open"
	RestorePrepareStepManifest                    RestorePrepareStep = "manifest"
	RestorePrepareStepDeletionBefore              RestorePrepareStep = "deletion-before"
	RestorePrepareStepReferences                  RestorePrepareStep = "references"
	RestorePrepareStepManifestDigest              RestorePrepareStep = "manifest-digest"
	RestorePrepareStepPlan                        RestorePrepareStep = "plan"
	RestorePrepareStepJournalStaging              RestorePrepareStep = "journal-staging"
	RestorePrepareStepDatabaseCreate              RestorePrepareStep = "database-create"
	RestorePrepareStepAttachmentsCreate           RestorePrepareStep = "attachments-create"
	RestorePrepareStepPayload                     RestorePrepareStep = "payload"
	RestorePrepareStepPayloadContext              RestorePrepareStep = "payload-context"
	RestorePrepareStepPayloadDatabase             RestorePrepareStep = "payload-database-restore"
	RestorePrepareStepPayloadDatabaseClient       RestorePrepareStep = "payload-database-client"
	RestorePrepareStepPayloadDatabaseConnection   RestorePrepareStep = "payload-database-connection"
	RestorePrepareStepPayloadDatabaseArchiveInput RestorePrepareStep = "payload-database-archive-input"
	RestorePrepareStepPayloadDatabaseSQLExecution RestorePrepareStep = "payload-database-sql-execution"
	RestorePrepareStepPayloadDatabaseProcess      RestorePrepareStep = "payload-database-process"
	RestorePrepareStepPayloadDatabaseContext      RestorePrepareStep = "payload-database-context"
	RestorePrepareStepPayloadAttachment           RestorePrepareStep = "payload-attachment-write"
	RestorePrepareStepPayloadIntegrity            RestorePrepareStep = "payload-integrity"
	RestorePrepareStepDatabaseValidate            RestorePrepareStep = "database-validate"
	RestorePrepareStepAttachmentsSeal             RestorePrepareStep = "attachments-seal"
	RestorePrepareStepPayloadEOF                  RestorePrepareStep = "payload-eof"
	RestorePrepareStepReaderClose                 RestorePrepareStep = "reader-close"
	RestorePrepareStepDeletionAfter               RestorePrepareStep = "deletion-after"
	RestorePrepareStepJournalPrepared             RestorePrepareStep = "journal-prepared"
)

// RestorePrepareFailure wraps the existing sentinel outcome while exposing
// only a fixed Prepare step to the local operations diagnostic boundary.
type RestorePrepareFailure struct {
	Step  RestorePrepareStep
	cause error
}

func (failure *RestorePrepareFailure) Error() string {
	if failure == nil {
		return "restore prepare failed"
	}
	if errors.Is(failure.cause, ErrLegacyContainer) {
		return "restore prepare failed at " + string(failure.Step) + ": " + ErrLegacyContainer.Error()
	}
	return "restore prepare failed at " + string(failure.Step)
}

func (failure *RestorePrepareFailure) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.cause
}

func RestorePrepareStepValid(step RestorePrepareStep) bool {
	switch step {
	case RestorePrepareStepContext, RestorePrepareStepJournalLoad, RestorePrepareStepKey, RestorePrepareStepReaderOpen, RestorePrepareStepManifest, RestorePrepareStepDeletionBefore, RestorePrepareStepReferences, RestorePrepareStepManifestDigest, RestorePrepareStepPlan, RestorePrepareStepJournalStaging, RestorePrepareStepDatabaseCreate, RestorePrepareStepAttachmentsCreate, RestorePrepareStepPayload, RestorePrepareStepPayloadContext, RestorePrepareStepPayloadDatabase, RestorePrepareStepPayloadDatabaseClient, RestorePrepareStepPayloadDatabaseConnection, RestorePrepareStepPayloadDatabaseArchiveInput, RestorePrepareStepPayloadDatabaseSQLExecution, RestorePrepareStepPayloadDatabaseProcess, RestorePrepareStepPayloadDatabaseContext, RestorePrepareStepPayloadAttachment, RestorePrepareStepPayloadIntegrity, RestorePrepareStepDatabaseValidate, RestorePrepareStepAttachmentsSeal, RestorePrepareStepPayloadEOF, RestorePrepareStepReaderClose, RestorePrepareStepDeletionAfter, RestorePrepareStepJournalPrepared:
		return true
	default:
		return false
	}
}

func normalizeRestorePrepareStep(step RestorePrepareStep) RestorePrepareStep {
	if !RestorePrepareStepValid(step) {
		return RestorePrepareStepUnknown
	}
	return step
}

// RestoreCommitStep is a closed, privacy-safe vocabulary for the durable
// boundaries crossed by Commit. It is intentionally independent of concrete
// stage IDs, database errors, and operator-selected paths.
type RestoreCommitStep string

const (
	RestoreCommitStepUnknown            RestoreCommitStep = "unknown"
	RestoreCommitStepJournalIntent      RestoreCommitStep = "journal-intent"
	RestoreCommitStepVerifyCurrent      RestoreCommitStep = "verify-current"
	RestoreCommitStepDatabaseCheck      RestoreCommitStep = "database-check"
	RestoreCommitStepDatabaseSwitch     RestoreCommitStep = "database-switch"
	RestoreCommitStepAttachmentCheck    RestoreCommitStep = "attachment-check"
	RestoreCommitStepAttachmentSwitch   RestoreCommitStep = "attachment-switch"
	RestoreCommitStepActivation         RestoreCommitStep = "activation"
	RestoreCommitStepActiveVerification RestoreCommitStep = "active-verification"
	RestoreCommitStepRetirement         RestoreCommitStep = "retirement"
	RestoreCommitStepCommittedJournal   RestoreCommitStep = "committed-journal"
)

// RestoreCommitFailure retains the existing recovery sentinel through Unwrap
// while exposing only a fixed commit step to command diagnostics.
type RestoreCommitFailure struct {
	Step  RestoreCommitStep
	cause error
}

func (failure *RestoreCommitFailure) Error() string {
	if failure == nil {
		return "restore commit failed"
	}
	return "restore commit failed at " + string(normalizeRestoreCommitStep(failure.Step))
}

func (failure *RestoreCommitFailure) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.cause
}

func RestoreCommitStepValid(step RestoreCommitStep) bool {
	switch step {
	case RestoreCommitStepJournalIntent, RestoreCommitStepVerifyCurrent, RestoreCommitStepDatabaseCheck, RestoreCommitStepDatabaseSwitch, RestoreCommitStepAttachmentCheck, RestoreCommitStepAttachmentSwitch, RestoreCommitStepActivation, RestoreCommitStepActiveVerification, RestoreCommitStepRetirement, RestoreCommitStepCommittedJournal:
		return true
	default:
		return false
	}
}

func normalizeRestoreCommitStep(step RestoreCommitStep) RestoreCommitStep {
	if !RestoreCommitStepValid(step) {
		return RestoreCommitStepUnknown
	}
	return step
}

func wrapRestoreCommitFailure(step RestoreCommitStep, cause error) error {
	if cause == nil {
		return nil
	}
	return &RestoreCommitFailure{Step: normalizeRestoreCommitStep(step), cause: cause}
}

const (
	RestorePhaseStaging             RestorePhase = "staging"
	RestorePhasePrepared            RestorePhase = "prepared"
	RestorePhaseIntent              RestorePhase = "intent"
	RestorePhaseDatabaseSwitching   RestorePhase = "database_switching"
	RestorePhaseDatabaseSwitched    RestorePhase = "database_switched"
	RestorePhaseAttachmentSwitching RestorePhase = "attachment_switching"
	RestorePhaseAttachmentsSwitched RestorePhase = "attachments_switched"
	RestorePhaseActivating          RestorePhase = "activating"
	// ActivationRevoked is durable evidence that the maintenance-stage
	// authority completed the handoff. Recovery of this phase must verify only
	// through the ordinary Node/admin authority and must never stage again.
	RestorePhaseActivationRevoked RestorePhase = "activation_revoked"
	RestorePhaseActivated         RestorePhase = "activated"
	RestorePhaseRetiringOld       RestorePhase = "retiring_old"
	RestorePhaseRetired           RestorePhase = "retired"
	RestorePhaseCommitted         RestorePhase = "committed"
)

type RestoreRecord struct {
	Version                        uint8
	ContainerDigest                [32]byte
	ManifestDigest                 [32]byte
	DatabaseStage, AttachmentStage string
	AttachmentTreeDigest           [32]byte
	Old                            ActiveReferences
	Phase                          RestorePhase
}

// RestoreCoordinator owns staging and the small journaled reference cutover.
// It is not assembled into main; later composition supplies real adapters.
type RestoreCoordinator struct {
	Key             KeyCustody
	Activation      ActivationIdentity
	PostgreSQLMajor uint16
	// MaxPayloadBytes limits the authenticated plaintext represented by the
	// manifest before either stage is created.
	MaxPayloadBytes uint64
	Authority       SchemaAuthority
	Reader          RestoreReader
	Stages          RestoreStages
	references      ReferenceStore
	journal         RestoreJournal
	deletion        DeletionGate
	operation       restoreOperation
	// failpoint is package-private test injection. It always runs after the
	// phase has become durable, modelling process death at each boundary.
	failpoint func(RestorePhase) error
}

// NewRestoreCoordinator assembles the journaled restore state machine while
// keeping its concrete reference/journal owners behind the package boundary.
func NewRestoreCoordinator(dependencies RestoreCoordinatorDependencies) (*RestoreCoordinator, error) {
	coordinator := &RestoreCoordinator{Key: dependencies.Key, Activation: dependencies.Activation, PostgreSQLMajor: dependencies.PostgreSQLMajor, MaxPayloadBytes: dependencies.MaxPayloadBytes, Authority: dependencies.Authority, Reader: dependencies.Reader, Stages: dependencies.Stages, references: dependencies.References, journal: dependencies.Journal, deletion: dependencies.Deletion}
	if err := coordinator.available(); err != nil {
		return nil, err
	}
	return coordinator, nil
}

// OfflineRestoreCoordinatorDependencies deliberately has no network-backed
// DeletionGate field. It accepts only a previously persisted, authenticated
// and freshness-bounded attestation produced by online readiness. The narrow
// verifier below cannot perform network I/O.
type OfflineRestoreCoordinatorDependencies struct {
	Key              KeyCustody
	Activation       ActivationIdentity
	PostgreSQLMajor  uint16
	MaxPayloadBytes  uint64
	Authority        SchemaAuthority
	Reader           RestoreReader
	Stages           RestoreStages
	References       ReferenceStore
	Journal          RestoreJournal
	DeletionEvidence OfflineDeletionEvidence
}

// OfflineDeletionEvidence is the only deletion-state authority available to
// an offline restore. Implementations verify the signed account binding,
// freshness window, and clean state from local durable bytes alone.
type OfflineDeletionEvidence interface {
	Verify(context.Context, ActivationIdentity) error
}

// OfflineDeletionAttestation is the compact, authenticated receipt written by
// the online readiness path outside the mail database. It is intentionally
// account/node-bound and expires quickly; stale or dirty state is unusable.
type OfflineDeletionAttestation struct {
	Version   uint8     `json:"version"`
	AccountID string    `json:"accountID"`
	NodeID    string    `json:"nodeID"`
	State     string    `json:"state"`
	IssuedAt  time.Time `json:"issuedAt"`
	ExpiresAt time.Time `json:"expiresAt"`
	Tag       [32]byte  `json:"tag"`
}

type FileOfflineDeletionEvidence struct {
	path string
	key  [32]byte
	mu   sync.Mutex
}

func (e *FileOfflineDeletionEvidence) SaveClean(ctx context.Context, activation ActivationIdentity, ttl time.Duration) error {
	if e != nil {
		e.mu.Lock()
		defer e.mu.Unlock()
	}
	if e == nil || ctx == nil || ctx.Err() != nil || activation.AccountID.IsZero() || activation.NodeID.IsZero() || e.key == [32]byte{} || ttl <= 0 || ttl > 24*time.Hour {
		return ErrRestoreBlockedByDeletion
	}
	issued := time.Now().UTC().Truncate(time.Second)
	attestation := OfflineDeletionAttestation{Version: 1, AccountID: activation.AccountID.String(), NodeID: activation.NodeID.String(), State: "clean", IssuedAt: issued, ExpiresAt: issued.Add(ttl)}
	attestation.Tag = offlineDeletionTag(attestation, e.key)
	value, err := json.Marshal(attestation)
	if err != nil {
		return ErrRestoreBlockedByDeletion
	}
	temporary := e.path + ".tmp"
	if err := os.WriteFile(temporary, value, 0o600); err != nil {
		return ErrRestoreBlockedByDeletion
	}
	if err := os.Rename(temporary, e.path); err != nil {
		_ = os.Remove(temporary)
		return ErrRestoreBlockedByDeletion
	}
	return nil
}

func NewFileOfflineDeletionEvidence(path string, key [32]byte) (*FileOfflineDeletionEvidence, error) {
	defer wipeBytes(key[:])
	if key == [32]byte{} || path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) == "." || filepath.Base(path) == ".." {
		return nil, errors.New("offline deletion evidence configuration is invalid")
	}
	evidenceKey, err := keyderivation.DerivePurposeKey(key, keyderivation.PurposeOfflineEvidence)
	if err != nil {
		return nil, errors.New("offline deletion evidence key derivation failed")
	}
	return &FileOfflineDeletionEvidence{path: path, key: evidenceKey}, nil
}

func offlineDeletionTag(attestation OfflineDeletionAttestation, key [32]byte) [32]byte {
	unsigned, _ := json.Marshal(attestation)
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte("Plainpost.SyncNodeOfflineDeletionAttestation.v1\x00"))
	_, _ = mac.Write(unsigned)
	var tag [32]byte
	copy(tag[:], mac.Sum(nil))
	return tag
}

// Close drops the in-memory verification key. The durable receipt remains
// untouched; callers can explicitly remove it only as part of their normal
// retention policy.
func (e *FileOfflineDeletionEvidence) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := range e.key {
		e.key[i] = 0
	}
	return nil
}

func (e *FileOfflineDeletionEvidence) Verify(ctx context.Context, activation ActivationIdentity) error {
	if e != nil {
		e.mu.Lock()
		defer e.mu.Unlock()
	}
	if e == nil || ctx == nil || ctx.Err() != nil || activation.AccountID.IsZero() || activation.NodeID.IsZero() || e.key == [32]byte{} {
		return ErrRestoreBlockedByDeletion
	}
	value, err := os.ReadFile(e.path)
	if err != nil || len(value) > 16*1024 {
		return ErrRestoreBlockedByDeletion
	}
	var attestation OfflineDeletionAttestation
	if json.Unmarshal(value, &attestation) != nil || !validOfflineDeletionAttestation(attestation) || attestation.AccountID != activation.AccountID.String() || attestation.NodeID != activation.NodeID.String() {
		return ErrRestoreBlockedByDeletion
	}
	now := time.Now().UTC()
	if now.Before(attestation.IssuedAt) || !now.Before(attestation.ExpiresAt) {
		return ErrRestoreBlockedByDeletion
	}
	want := attestation
	want.Tag = [32]byte{}
	canonical, err := json.Marshal(want)
	if err != nil {
		return ErrRestoreBlockedByDeletion
	}
	mac := hmac.New(sha256.New, e.key[:])
	_, _ = mac.Write([]byte("Plainpost.SyncNodeOfflineDeletionAttestation.v1\x00"))
	_, _ = mac.Write(canonical)
	if !hmac.Equal(attestation.Tag[:], mac.Sum(nil)) {
		return ErrRestoreBlockedByDeletion
	}
	return nil
}

func validOfflineDeletionAttestation(attestation OfflineDeletionAttestation) bool {
	return attestation.Version == 1 && attestation.State == "clean" && attestation.AccountID != "" && attestation.NodeID != "" && !attestation.IssuedAt.IsZero() && !attestation.ExpiresAt.IsZero() && attestation.IssuedAt.Before(attestation.ExpiresAt) && attestation.ExpiresAt.Sub(attestation.IssuedAt) <= 24*time.Hour && attestation.Tag != [32]byte{}
}

// NewOfflineRestoreCoordinator assembles restore with the local-only deletion
// gate. The ordinary constructor remains the network-accountable daemon path.
func NewOfflineRestoreCoordinator(dependencies OfflineRestoreCoordinatorDependencies) (*RestoreCoordinator, error) {
	return NewRestoreCoordinator(RestoreCoordinatorDependencies{
		Key: dependencies.Key, Activation: dependencies.Activation, PostgreSQLMajor: dependencies.PostgreSQLMajor,
		MaxPayloadBytes: dependencies.MaxPayloadBytes, Authority: dependencies.Authority, Reader: dependencies.Reader,
		Stages: dependencies.Stages, References: dependencies.References, Journal: dependencies.Journal,
		Deletion: localRestoreDeletionGate{evidence: dependencies.DeletionEvidence, activation: dependencies.Activation},
	})
}

type localRestoreDeletionGate struct {
	evidence   OfflineDeletionEvidence
	activation ActivationIdentity
}

func (gate localRestoreDeletionGate) Check(ctx context.Context) (bool, error) {
	if ctx == nil {
		return false, ErrRestoreRejected
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if gate.evidence == nil {
		return true, ErrRestoreBlockedByDeletion
	}
	// The evidence verifier is intentionally the only callable operation here;
	// this type exposes no HTTP client, credential, or network capability.
	if err := gate.evidence.Verify(ctx, gate.activation); err != nil {
		return true, ErrRestoreBlockedByDeletion
	}
	return false, nil
}

type RestoreCoordinatorDependencies struct {
	Key             KeyCustody
	Activation      ActivationIdentity
	PostgreSQLMajor uint16
	MaxPayloadBytes uint64
	Authority       SchemaAuthority
	Reader          RestoreReader
	Stages          RestoreStages
	References      ReferenceStore
	Journal         RestoreJournal
	Deletion        DeletionGate
}

const restoreCleanupTimeout = 5 * time.Second

func (coordinator *RestoreCoordinator) Prepare(ctx context.Context, source Source) (*PreparedRestore, error) {
	if coordinator == nil {
		return nil, ErrRestoreRejected
	}
	fail := func(step RestorePrepareStep, cause error) (*PreparedRestore, error) {
		step = normalizeRestorePrepareStep(step)
		if cause == nil {
			cause = ErrRestoreRejected
		}
		return nil, &RestorePrepareFailure{Step: step, cause: cause}
	}
	if !coordinator.operation.acquire(ctx) {
		return fail(RestorePrepareStepContext, ErrRestoreRejected)
	}
	defer coordinator.operation.release()
	if err := coordinator.available(); err != nil || ctx == nil || ctx.Err() != nil {
		return fail(RestorePrepareStepContext, ErrRestoreRejected)
	}
	if existing, err := coordinator.journal.Load(ctx); err != nil || existing != nil {
		return fail(RestorePrepareStepJournalLoad, ErrRestoreRecoveryRequired)
	}
	key, err := coordinator.Key.Key(ctx)
	if err != nil {
		return fail(RestorePrepareStepKey, ErrRestoreRejected)
	}
	defer wipeBytes(key[:])
	reader, manifest, container, err := coordinator.Reader.Open(ctx, source, key)
	if err != nil {
		return fail(RestorePrepareStepReaderOpen, restoreOpenRejection(err))
	}
	closeReader := func() error { return reader.Close() }
	if err := coordinator.validateManifest(manifest); err != nil {
		_ = closeReader()
		return fail(RestorePrepareStepManifest, ErrRestoreRejected)
	}
	if container == [32]byte{} {
		_ = closeReader()
		return fail(RestorePrepareStepManifest, ErrRestoreRejected)
	}
	if pending, err := coordinator.deletion.Check(ctx); err != nil || pending {
		_ = closeReader()
		return fail(RestorePrepareStepDeletionBefore, deletionError(pending, err))
	}

	old, err := coordinator.references.Current(ctx)
	if err != nil || old.Database == "" || old.Attachments == "" {
		_ = closeReader()
		return fail(RestorePrepareStepReferences, ErrRestoreRejected)
	}
	manifestDigest, err := CanonicalManifestDigest(manifest)
	if err != nil {
		_ = closeReader()
		return fail(RestorePrepareStepManifestDigest, ErrRestoreRejected)
	}
	plan, err := coordinator.Stages.Plan(ctx)
	if err != nil || ctx.Err() != nil || !validStagePlan(plan, old) {
		_ = closeReader()
		return fail(RestorePrepareStepPlan, ErrRestoreRejected)
	}
	record := RestoreRecord{Version: 1, ContainerDigest: container, ManifestDigest: manifestDigest, DatabaseStage: plan.Database, AttachmentStage: plan.Attachments, Old: old, Phase: RestorePhaseStaging}
	if err := coordinator.journal.Save(ctx, record); err != nil {
		_ = closeReader()
		return fail(RestorePrepareStepJournalStaging, ErrRestoreRejected)
	}
	if err := coordinator.atFailpoint(RestorePhaseStaging); err != nil {
		_ = closeReader()
		return fail(RestorePrepareStepJournalStaging, ErrRestoreRecoveryRequired)
	}
	database, err := coordinator.Stages.CreateDatabase(ctx, record.DatabaseStage)
	if err != nil || ctx.Err() != nil || database == nil || database.ID() != record.DatabaseStage {
		_ = closeReader()
		if coordinator.cleanupAndClear(record) != nil {
			return fail(RestorePrepareStepDatabaseCreate, ErrRestoreRecoveryRequired)
		}
		return fail(RestorePrepareStepDatabaseCreate, ErrRestoreRejected)
	}
	attachments, err := coordinator.Stages.CreateAttachments(ctx, record.AttachmentStage)
	if err != nil || ctx.Err() != nil || attachments == nil || attachments.ID() != record.AttachmentStage {
		_ = closeReader()
		if coordinator.cleanupAndClear(record) != nil {
			return fail(RestorePrepareStepAttachmentsCreate, ErrRestoreRecoveryRequired)
		}
		return fail(RestorePrepareStepAttachmentsCreate, ErrRestoreRejected)
	}
	cleanup := func() error { return coordinator.cleanupAndClear(record) }
	payloadStep, payloadErr := stagePayload(ctx, reader, manifest, database, attachments)
	if payloadErr != nil {
		_ = closeReader()
		if cleanup() != nil {
			return fail(payloadStep, ErrRestoreRecoveryRequired)
		}
		return fail(payloadStep, ErrRestoreRejected)
	}
	if err := database.Validate(ctx, coordinator.Authority); err != nil || ctx.Err() != nil {
		_ = closeReader()
		if cleanup() != nil {
			return fail(RestorePrepareStepDatabaseValidate, ErrRestoreRecoveryRequired)
		}
		return fail(RestorePrepareStepDatabaseValidate, ErrRestoreRejected)
	}
	treeDigest, err := attachments.Seal(ctx)
	if err != nil || ctx.Err() != nil || treeDigest == [32]byte{} {
		_ = closeReader()
		if cleanup() != nil {
			return fail(RestorePrepareStepAttachmentsSeal, ErrRestoreRecoveryRequired)
		}
		return fail(RestorePrepareStepAttachmentsSeal, ErrRestoreRejected)
	}
	record.AttachmentTreeDigest = treeDigest
	if err := consumeEOF(reader); err != nil {
		_ = closeReader()
		if cleanup() != nil {
			return fail(RestorePrepareStepPayloadEOF, ErrRestoreRecoveryRequired)
		}
		return fail(RestorePrepareStepPayloadEOF, ErrRestoreRejected)
	}
	if err := closeReader(); err != nil {
		if cleanup() != nil {
			return fail(RestorePrepareStepReaderClose, ErrRestoreRecoveryRequired)
		}
		return fail(RestorePrepareStepReaderClose, ErrRestoreRejected)
	}
	if pending, err := coordinator.deletion.Check(ctx); err != nil || pending {
		if cleanup() != nil {
			return fail(RestorePrepareStepDeletionAfter, ErrRestoreRecoveryRequired)
		}
		return fail(RestorePrepareStepDeletionAfter, deletionError(pending, err))
	}
	record.Phase = RestorePhasePrepared
	if err := coordinator.journal.Save(ctx, record); err != nil {
		return fail(RestorePrepareStepJournalPrepared, ErrRestoreRecoveryRequired)
	}
	if err := coordinator.atFailpoint(RestorePhasePrepared); err != nil {
		return fail(RestorePrepareStepJournalPrepared, ErrRestoreRecoveryRequired)
	}
	if ctx.Err() != nil {
		if cleanup() != nil {
			return fail(RestorePrepareStepContext, ErrRestoreRecoveryRequired)
		}
		return fail(RestorePrepareStepContext, ErrRestoreRejected)
	}
	return &PreparedRestore{coordinator: coordinator, record: record}, nil
}

type PreparedRestore struct {
	coordinator *RestoreCoordinator
	record      RestoreRecord
	operation   restoreOperation
	committed   bool
	aborted     bool
}

// ContainerDigest returns the digest authenticated by the coordinator while
// opening this exact source descriptor. Callers must compare it with any
// operator-confirmed digest before committing a restore.
func (prepared *PreparedRestore) ContainerDigest() [32]byte {
	if prepared == nil {
		return [32]byte{}
	}
	return prepared.record.ContainerDigest
}

func (prepared *PreparedRestore) Commit(ctx context.Context) error {
	if prepared == nil || prepared.coordinator == nil {
		return wrapRestoreCommitFailure(RestoreCommitStepUnknown, ErrRestoreRecoveryRequired)
	}
	if !prepared.operation.acquire(ctx) {
		return wrapRestoreCommitFailure(RestoreCommitStepUnknown, ErrRestoreRecoveryRequired)
	}
	defer prepared.operation.release()
	if prepared.committed || prepared.aborted {
		return wrapRestoreCommitFailure(RestoreCommitStepUnknown, ErrRestoreRecoveryRequired)
	}
	if !prepared.coordinator.operation.acquire(ctx) {
		return wrapRestoreCommitFailure(RestoreCommitStepUnknown, ErrRestoreRecoveryRequired)
	}
	defer prepared.coordinator.operation.release()
	if current, err := prepared.coordinator.journal.Load(ctx); err != nil || current == nil || *current != prepared.record || current.Phase != RestorePhasePrepared {
		return wrapRestoreCommitFailure(RestoreCommitStepJournalIntent, ErrRestoreRecoveryRequired)
	}
	record := prepared.record
	record.Phase = RestorePhaseIntent
	if err := prepared.coordinator.journal.Save(ctx, record); err != nil {
		return wrapRestoreCommitFailure(RestoreCommitStepJournalIntent, ErrRestoreRecoveryRequired)
	}
	if err := prepared.coordinator.atFailpoint(RestorePhaseIntent); err != nil {
		return wrapRestoreCommitFailure(RestoreCommitStepJournalIntent, ErrRestoreRecoveryRequired)
	}
	if err := prepared.coordinator.resume(ctx, record); err != nil {
		var failure *RestoreCommitFailure
		if errors.As(err, &failure) && RestoreCommitStepValid(failure.Step) {
			return wrapRestoreCommitFailure(failure.Step, ErrRestoreRecoveryRequired)
		}
		return wrapRestoreCommitFailure(RestoreCommitStepUnknown, ErrRestoreRecoveryRequired)
	}
	prepared.committed = true
	return nil
}

// Abort discards only the exact durable prepared candidate owned by this
// handle. It is idempotent after a successful abort and never touches intent.
func (prepared *PreparedRestore) Abort(ctx context.Context) error {
	if prepared == nil || prepared.coordinator == nil {
		return ErrRestoreRecoveryRequired
	}
	if !prepared.operation.acquire(ctx) {
		return ErrRestoreRecoveryRequired
	}
	defer prepared.operation.release()
	if prepared.aborted {
		return nil
	}
	if prepared.committed {
		return ErrRestoreRecoveryRequired
	}
	if !prepared.coordinator.operation.acquire(ctx) {
		return ErrRestoreRecoveryRequired
	}
	defer prepared.coordinator.operation.release()
	current, err := prepared.coordinator.journal.Load(ctx)
	if err != nil || current == nil || *current != prepared.record || current.Phase != RestorePhasePrepared {
		return ErrRestoreRecoveryRequired
	}
	if err := prepared.coordinator.cleanupAndClear(*current); err != nil {
		return ErrRestoreRecoveryRequired
	}
	prepared.aborted = true
	return nil
}

// RecoverBeforeReady is the startup seam. A clean return means that no
// incomplete reference transaction remains; any uncertainty blocks readiness.
func (coordinator *RestoreCoordinator) RecoverBeforeReady(ctx context.Context) error {
	if err := coordinator.availableForRecovery(); err != nil || ctx == nil || ctx.Err() != nil {
		return ErrRestoreRecoveryRequired
	}
	if !coordinator.operation.acquire(ctx) {
		return ErrRestoreRecoveryRequired
	}
	defer coordinator.operation.release()
	record, err := coordinator.journal.Load(ctx)
	if err != nil {
		return ErrRestoreRecoveryRequired
	}
	if record == nil {
		return nil
	}
	if !validRestoreRecord(*record) {
		return ErrRestoreRecoveryRequired
	}
	if record.Phase == RestorePhaseStaging || record.Phase == RestorePhasePrepared {
		if err := coordinator.cleanupAndClear(*record); err != nil {
			return ErrRestoreRecoveryRequired
		}
		return nil
	}
	// Recovery of intent or a partial cutover may switch an active reference.
	// It must consult the account-authenticated Central gate now, not rely on
	// the check performed by the crashed Prepare/Commit process.
	if record.Phase.needsDeletionCheck() {
		if err := coordinator.checkDeletion(ctx); err != nil {
			return ErrRestoreRecoveryRequired
		}
	}
	if err := coordinator.verifyCurrent(ctx, *record); err != nil {
		return ErrRestoreRecoveryRequired
	}
	if record.Phase.terminal() {
		refs, err := coordinator.references.Current(ctx)
		if err != nil || refs.Database != record.DatabaseStage || refs.Attachments != record.AttachmentStage {
			return ErrRestoreRecoveryRequired
		}
		if err := coordinator.journal.Clear(ctx); err != nil {
			return ErrRestoreRecoveryRequired
		}
		return nil
	}
	if err := coordinator.resume(ctx, *record); err != nil {
		return ErrRestoreRecoveryRequired
	}
	return nil
}

func (coordinator *RestoreCoordinator) resume(ctx context.Context, record RestoreRecord) error {
	fail := func(step RestoreCommitStep, err error) error {
		return wrapRestoreCommitFailure(step, err)
	}
	if err := coordinator.verifyCurrent(ctx, record); err != nil {
		return fail(RestoreCommitStepVerifyCurrent, err)
	}
	if record.Phase == RestorePhaseIntent {
		refs, err := coordinator.references.Current(ctx)
		if err != nil || refs.Attachments != record.Old.Attachments || (refs.Database != record.Old.Database && refs.Database != record.DatabaseStage) {
			return fail(RestoreCommitStepDatabaseCheck, errors.New("restore references drifted"))
		}
		if refs.Database == record.DatabaseStage {
			if err := coordinator.checkDeletion(ctx); err != nil {
				return fail(RestoreCommitStepDatabaseCheck, err)
			}
			record.Phase = RestorePhaseDatabaseSwitched
			if err := coordinator.journal.Save(ctx, record); err != nil {
				return fail(RestoreCommitStepDatabaseSwitch, err)
			}
			if err := coordinator.atFailpoint(RestorePhaseDatabaseSwitched); err != nil {
				return fail(RestoreCommitStepDatabaseSwitch, err)
			}
		} else {
			if err := coordinator.checkDeletion(ctx); err != nil {
				return fail(RestoreCommitStepDatabaseCheck, err)
			}
			if err := coordinator.references.SwitchDatabase(ctx, record.DatabaseStage); err != nil {
				return fail(RestoreCommitStepDatabaseSwitch, err)
			}
			if err := coordinator.atFailpoint(RestorePhaseDatabaseSwitching); err != nil {
				return fail(RestoreCommitStepDatabaseSwitch, err)
			}
			record.Phase = RestorePhaseDatabaseSwitched
			if err := coordinator.journal.Save(ctx, record); err != nil {
				return fail(RestoreCommitStepDatabaseSwitch, err)
			}
			if err := coordinator.atFailpoint(RestorePhaseDatabaseSwitched); err != nil {
				return fail(RestoreCommitStepDatabaseSwitch, err)
			}
		}
	}
	if record.Phase == RestorePhaseDatabaseSwitched {
		refs, err := coordinator.references.Current(ctx)
		if err != nil || refs.Database != record.DatabaseStage || (refs.Attachments != record.Old.Attachments && refs.Attachments != record.AttachmentStage) {
			return fail(RestoreCommitStepAttachmentCheck, errors.New("restore references drifted"))
		}
		if refs.Attachments == record.AttachmentStage {
			if err := coordinator.checkDeletion(ctx); err != nil {
				return fail(RestoreCommitStepAttachmentCheck, err)
			}
			record.Phase = RestorePhaseAttachmentsSwitched
			if err := coordinator.journal.Save(ctx, record); err != nil {
				return fail(RestoreCommitStepAttachmentSwitch, err)
			}
			if err := coordinator.atFailpoint(RestorePhaseAttachmentsSwitched); err != nil {
				return fail(RestoreCommitStepAttachmentSwitch, err)
			}
		} else {
			if err := coordinator.checkDeletion(ctx); err != nil {
				return fail(RestoreCommitStepAttachmentCheck, err)
			}
			if err := coordinator.references.SwitchAttachments(ctx, record.AttachmentStage); err != nil {
				return fail(RestoreCommitStepAttachmentSwitch, err)
			}
			if err := coordinator.atFailpoint(RestorePhaseAttachmentSwitching); err != nil {
				return fail(RestoreCommitStepAttachmentSwitch, err)
			}
			record.Phase = RestorePhaseAttachmentsSwitched
			if err := coordinator.journal.Save(ctx, record); err != nil {
				return fail(RestoreCommitStepAttachmentSwitch, err)
			}
			if err := coordinator.atFailpoint(RestorePhaseAttachmentsSwitched); err != nil {
				return fail(RestoreCommitStepAttachmentSwitch, err)
			}
		}
	}
	if record.Phase == RestorePhaseAttachmentsSwitched {
		record.Phase = RestorePhaseActivating
		if err := coordinator.journal.Save(ctx, record); err != nil {
			return fail(RestoreCommitStepActivation, err)
		}
		if err := coordinator.atFailpoint(RestorePhaseActivating); err != nil {
			return fail(RestoreCommitStepActivation, err)
		}
	}
	if record.Phase == RestorePhaseActivating {
		// A crash can happen after the database owner/revoke transaction has
		// committed but before the phase write. The active Node authority is the
		// only safe discriminator; never use the maintenance-stage verifier to
		// decide whether activation already happened.
		activated := false
		if verifier, ok := coordinator.Stages.(RestoreActivationVerifier); ok {
			if err := verifier.VerifyActive(ctx, ActiveReferences{Database: record.DatabaseStage, Attachments: record.AttachmentStage}, coordinator.Authority); err == nil {
				activated = true
			}
		}
		if !activated {
			activation, ok := coordinator.Stages.(RestoreActivation)
			if !ok {
				// Deterministic/test stage owners have no separate activation
				// authority; their stage validation is the complete handoff.
				activated = true
			} else if err := activation.Activate(ctx, ActiveReferences{Database: record.DatabaseStage, Attachments: record.AttachmentStage}); err != nil {
				return fail(RestoreCommitStepActivation, err)
			}
		}
		record.Phase = RestorePhaseActivationRevoked
		if err := coordinator.journal.Save(ctx, record); err != nil {
			return fail(RestoreCommitStepActivation, err)
		}
		if err := coordinator.atFailpoint(RestorePhaseActivationRevoked); err != nil {
			return fail(RestoreCommitStepActivation, err)
		}
	}
	if record.Phase == RestorePhaseActivationRevoked {
		if verifier, ok := coordinator.Stages.(RestoreActivationVerifier); ok {
			if err := verifier.VerifyActive(ctx, ActiveReferences{Database: record.DatabaseStage, Attachments: record.AttachmentStage}, coordinator.Authority); err != nil {
				return fail(RestoreCommitStepActiveVerification, err)
			}
		}
		record.Phase = RestorePhaseActivated
		if err := coordinator.journal.Save(ctx, record); err != nil {
			return fail(RestoreCommitStepActiveVerification, err)
		}
		if err := coordinator.atFailpoint(RestorePhaseActivated); err != nil {
			return fail(RestoreCommitStepActiveVerification, err)
		}
	}
	if record.Phase == RestorePhaseActivated {
		record.Phase = RestorePhaseRetiringOld
		if err := coordinator.journal.Save(ctx, record); err != nil {
			return fail(RestoreCommitStepRetirement, err)
		}
		if err := coordinator.atFailpoint(RestorePhaseRetiringOld); err != nil {
			return fail(RestoreCommitStepRetirement, err)
		}
	}
	if record.Phase == RestorePhaseRetiringOld {
		if err := coordinator.retireOld(ctx, record); err != nil {
			return fail(RestoreCommitStepRetirement, err)
		}
		record.Phase = RestorePhaseRetired
		if err := coordinator.journal.Save(ctx, record); err != nil {
			return fail(RestoreCommitStepRetirement, err)
		}
		if err := coordinator.atFailpoint(RestorePhaseRetired); err != nil {
			return fail(RestoreCommitStepRetirement, err)
		}
	}
	if record.Phase == RestorePhaseRetired {
		refs, err := coordinator.references.Current(ctx)
		if err != nil || refs.Database != record.DatabaseStage || refs.Attachments != record.AttachmentStage {
			return fail(RestoreCommitStepActiveVerification, errors.New("restore references drifted"))
		}
		record.Phase = RestorePhaseCommitted
		if err := coordinator.journal.Save(ctx, record); err != nil {
			return fail(RestoreCommitStepCommittedJournal, err)
		}
		if err := coordinator.atFailpoint(RestorePhaseCommitted); err != nil {
			return fail(RestoreCommitStepCommittedJournal, err)
		}
		refs, err = coordinator.references.Current(ctx)
		if err != nil || refs.Database != record.DatabaseStage || refs.Attachments != record.AttachmentStage {
			return fail(RestoreCommitStepActiveVerification, errors.New("restore references did not switch"))
		}
		return fail(RestoreCommitStepCommittedJournal, coordinator.journal.Clear(ctx))
	}
	return fail(RestoreCommitStepUnknown, errors.New("invalid restore phase"))
}

func (coordinator *RestoreCoordinator) verifyCurrent(ctx context.Context, record RestoreRecord) error {
	if record.Phase.usesActiveAuthority() && (record.Phase == RestorePhaseActivating || record.Phase == RestorePhaseActivationRevoked) {
		// Activation is the handoff boundary. The stage role may already have
		// been revoked, so recovery deliberately defers validation to the
		// active-authority probe in resume.
		if _, ok := coordinator.Stages.(RestoreActivationVerifier); ok {
			return nil
		}
	}
	if record.Phase.usesActiveAuthority() || record.Phase == RestorePhaseRetired || record.Phase.terminal() {
		if verifier, ok := coordinator.Stages.(RestoreActivationVerifier); ok {
			return verifier.VerifyActive(ctx, ActiveReferences{Database: record.DatabaseStage, Attachments: record.AttachmentStage}, coordinator.Authority)
		}
		// Existing deterministic owners do not have a second authority; retain
		// their stage verifier while production supplies the node-role verifier.
		if record.Phase != RestorePhaseCommitted && record.Phase != RestorePhaseRetired {
			return nil
		}
	}
	return coordinator.Stages.Verify(ctx, record, coordinator.Authority)
}

func (coordinator *RestoreCoordinator) retireOld(ctx context.Context, record RestoreRecord) error {
	if coordinator == nil || coordinator.Stages == nil {
		return errors.New("restore retirement is unavailable")
	}
	retirement, ok := coordinator.Stages.(RestoreRetirement)
	if !ok {
		// Fresh installations use the fixed active names. There is no retired
		// generated resource to remove in that case; any generated old name
		// requires the concrete owner and therefore fails closed.
		if strings.HasPrefix(record.Old.Database, "restore_") || strings.HasPrefix(record.Old.Attachments, "restore-") {
			return errors.New("restore retirement authority is unavailable")
		}
		return nil
	}
	return retirement.Retire(ctx, record.Old)
}

func (coordinator *RestoreCoordinator) cleanupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), restoreCleanupTimeout)
}
func (coordinator *RestoreCoordinator) cleanupAndClear(record RestoreRecord) error {
	cleanupContext, cancel := coordinator.cleanupContext()
	defer cancel()
	stageError := coordinator.Stages.Cleanup(cleanupContext, record)
	if stageError != nil {
		return stageError
	}
	if registry, ok := coordinator.Stages.(interface {
		ResourceRegistry() ManagedResourceRegistry
	}); ok {
		if resourceRegistry := registry.ResourceRegistry(); resourceRegistry != nil {
			if err := resourceRegistry.Remove(cleanupContext, ActiveReferences{Database: record.DatabaseStage, Attachments: record.AttachmentStage}); err != nil {
				return err
			}
		}
	}
	if err := coordinator.journal.Clear(cleanupContext); err != nil {
		return err
	}
	return nil
}

func (coordinator *RestoreCoordinator) atFailpoint(phase RestorePhase) error {
	if coordinator.failpoint != nil {
		return coordinator.failpoint(phase)
	}
	return nil
}
func (coordinator *RestoreCoordinator) available() error {
	if coordinator == nil || coordinator.Key == nil || coordinator.Reader == nil || coordinator.Stages == nil || coordinator.references == nil || coordinator.journal == nil || coordinator.deletion == nil || coordinator.PostgreSQLMajor != SupportedPostgreSQLMajor || coordinator.MaxPayloadBytes == 0 || coordinator.Activation.AccountID.IsZero() || coordinator.Activation.NodeID.IsZero() || coordinator.Activation.TrustEpoch == 0 || coordinator.Activation.TrustCommitDigest == [32]byte{} || !validAuthority(coordinator.Authority) {
		return errors.New("restore dependencies unavailable")
	}
	return nil
}

// NewRecoveryCoordinator builds the minimal authority needed to recover a
// durable reference transaction before opening the active database, secrets,
// attachments, or provider runtime. Prepare/Commit remains unavailable until
// ConfigureActivation is called after the final references are re-read.
func NewRecoveryCoordinator(dependencies RestoreCoordinatorDependencies) (*RestoreCoordinator, error) {
	coordinator := &RestoreCoordinator{PostgreSQLMajor: dependencies.PostgreSQLMajor, MaxPayloadBytes: dependencies.MaxPayloadBytes, Authority: dependencies.Authority, Stages: dependencies.Stages, references: dependencies.References, journal: dependencies.Journal}
	if err := coordinator.availableForRecovery(); err != nil {
		return nil, err
	}
	return coordinator, nil
}

// ConfigureActivation supplies the account-bound authority after startup has
// recovered references and opened the selected database. It is intentionally
// one-way: an assembled coordinator cannot switch identity during its life.
func (coordinator *RestoreCoordinator) ConfigureActivation(activation ActivationIdentity, deletion DeletionGate, key KeyCustody, reader RestoreReader) error {
	if coordinator == nil {
		return errors.New("restore activation is already configured")
	}
	if activation.AccountID.IsZero() || activation.NodeID.IsZero() || activation.TrustEpoch == 0 || activation.TrustCommitDigest == [32]byte{} || activation.NodeSchemaVersion == 0 || deletion == nil || key == nil || reader == nil {
		return errors.New("restore activation is invalid")
	}
	if !coordinator.Activation.AccountID.IsZero() || !coordinator.Activation.NodeID.IsZero() {
		if coordinator.Activation == activation {
			return nil
		}
		return errors.New("restore activation is already configured")
	}
	coordinator.Activation, coordinator.deletion, coordinator.Key, coordinator.Reader = activation, deletion, key, reader
	return coordinator.available()
}

func (coordinator *RestoreCoordinator) availableForRecovery() error {
	if coordinator == nil || coordinator.Stages == nil || coordinator.references == nil || coordinator.journal == nil || coordinator.PostgreSQLMajor != SupportedPostgreSQLMajor || !validAuthority(coordinator.Authority) {
		return errors.New("restore recovery dependencies unavailable")
	}
	return nil
}
func validAuthority(authority SchemaAuthority) bool {
	if authority.Version == 0 || len(authority.Entries) != int(authority.Version) {
		return false
	}
	for i, entry := range authority.Entries {
		if entry.Version != uint32(i+1) || entry.Name == "" || entry.Checksum == [32]byte{} {
			return false
		}
	}
	return true
}
func validStagePlan(plan StagePlan, old ActiveReferences) bool {
	return validReference(plan.Database) && validReference(plan.Attachments) && plan.Database != plan.Attachments && plan.Database != old.Database && plan.Attachments != old.Attachments
}
func deletionError(pending bool, err error) error {
	if pending {
		return ErrRestoreBlockedByDeletion
	}
	if err != nil {
		return ErrRestoreRejected
	}
	return nil
}

func (coordinator *RestoreCoordinator) checkDeletion(ctx context.Context) error {
	if coordinator == nil || coordinator.deletion == nil {
		// A prior Prepare check is not sufficient: a crash may leave intent
		// durable while Central has since issued deletion. Recovery must be
		// account-authenticated and fresh immediately before every switch.
		return ErrRestoreRejected
	}
	pending, err := coordinator.deletion.Check(ctx)
	if err != nil || pending {
		return deletionError(pending, err)
	}
	return nil
}

func (coordinator *RestoreCoordinator) validateManifest(manifest Manifest) error {
	if manifest.AccountID != coordinator.Activation.AccountID || manifest.NodeID != coordinator.Activation.NodeID || manifest.TrustEpoch != coordinator.Activation.TrustEpoch || manifest.TrustCommitDigest != coordinator.Activation.TrustCommitDigest || manifest.PostgreSQLMajor != coordinator.PostgreSQLMajor || manifest.NodeSchemaVersion != coordinator.Activation.NodeSchemaVersion || coordinator.Authority.Version != manifest.NodeSchemaVersion || len(coordinator.Authority.Entries) == 0 {
		return errors.New("identity mismatch")
	}
	return validateRestoreEntries(manifest.Entries, coordinator.MaxPayloadBytes)
}

// validateRestoreEntries is the restore's check of a manifest's entries: count,
// names, strict order, total size against maxPayloadBytes and exactly one
// database payload. CheckRestorable runs the same check at capture.
func validateRestoreEntries(manifestEntries []Entry, maxPayloadBytes uint64) error {
	if len(manifestEntries) == 0 || len(manifestEntries) > maxManifestEntries {
		return errors.New("invalid entries")
	}
	entries := append([]Entry(nil), manifestEntries...)
	if !sort.SliceIsSorted(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name }) {
		return errors.New("manifest entries unordered")
	}
	database := 0
	var total uint64
	for index, entry := range entries {
		if !validRestoreEntry(entry) || (index > 0 && entries[index-1].Name == entry.Name) {
			return errors.New("invalid restore entry")
		}
		if ^uint64(0)-total < entry.Size || entry.Size > maxPayloadBytes-total {
			return errors.New("restore quota overflow")
		}
		total += entry.Size
		if entry.Name == "postgres.dump" {
			database++
		}
	}
	if database != 1 {
		return errors.New("missing database payload")
	}
	return nil
}
func validRestoreEntry(entry Entry) bool {
	if entry.Name == "postgres.dump" {
		return entry.Size > 0 && entry.Mode == 0o600 && entry.SHA256 != [32]byte{}
	}
	if len(entry.Name) <= len("attachments/") || entry.Name[:len("attachments/")] != "attachments/" || entry.Mode != 0o600 || entry.SHA256 == [32]byte{} {
		return false
	}
	components := splitAttachmentName(entry.Name[len("attachments/"):])
	if len(components) > maxRestoreAttachmentDepth {
		return false
	}
	if validFilesystemBackendPath(components) {
		return true
	}
	for _, component := range components {
		if !validAttachmentComponent(component) {
			return false
		}
	}
	return true
}
func splitAttachmentName(value string) []string {
	var out []string
	start := 0
	for index := 0; index <= len(value); index++ {
		if index == len(value) || value[index] == '/' {
			out = append(out, value[start:index])
			start = index + 1
		}
	}
	return out
}
func validAttachmentComponent(value string) bool {
	if value == "" || len(value) > 240 {
		return false
	}
	for _, c := range value {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
func stagePayload(ctx context.Context, reader PayloadReader, manifest Manifest, database DatabaseStage, attachments AttachmentStage) (RestorePrepareStep, error) {
	entries := append([]Entry(nil), manifest.Entries...)
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Name == "postgres.dump" {
			return true
		}
		if entries[j].Name == "postgres.dump" {
			return false
		}
		return entries[i].Name < entries[j].Name
	})
	for _, entry := range entries {
		if ctx == nil || ctx.Err() != nil {
			return RestorePrepareStepPayloadContext, errors.New("restore payload canceled")
		}
		limited := &io.LimitedReader{R: reader, N: int64(entry.Size)}
		digest := sha256.New()
		stream := io.TeeReader(limited, digest)
		var err error
		if entry.Name == "postgres.dump" {
			err = database.Restore(ctx, stream)
		} else {
			err = attachments.Write(ctx, entry, stream)
		}
		var got [32]byte
		copy(got[:], digest.Sum(nil))
		if ctx == nil || ctx.Err() != nil {
			return RestorePrepareStepPayloadContext, errors.New("restore payload canceled")
		}
		if err != nil {
			if entry.Name == "postgres.dump" {
				var postgresFailure *PostgresRestoreFailure
				if errors.As(err, &postgresFailure) {
					switch postgresFailure.Step {
					case PostgresRestoreStepClient:
						return RestorePrepareStepPayloadDatabaseClient, errors.New("restore database client failed")
					case PostgresRestoreStepConnection:
						return RestorePrepareStepPayloadDatabaseConnection, errors.New("restore database connection failed")
					case PostgresRestoreStepArchiveInput:
						return RestorePrepareStepPayloadDatabaseArchiveInput, errors.New("restore database archive input failed")
					case PostgresRestoreStepSQLExecution:
						return RestorePrepareStepPayloadDatabaseSQLExecution, errors.New("restore database SQL execution failed")
					case PostgresRestoreStepProcess:
						return RestorePrepareStepPayloadDatabaseProcess, errors.New("restore database process failed")
					case PostgresRestoreStepContext:
						return RestorePrepareStepPayloadDatabaseContext, errors.New("restore database context failed")
					}
				}
				return RestorePrepareStepPayloadDatabase, errors.New("restore database payload failed")
			}
			return RestorePrepareStepPayloadAttachment, errors.New("restore attachment payload failed")
		}
		if limited.N != 0 || got != entry.SHA256 {
			return RestorePrepareStepPayloadIntegrity, errors.New("restore payload integrity failed")
		}
	}
	return RestorePrepareStepPayload, nil
}
func consumeEOF(reader io.Reader) error {
	var one [1]byte
	n, err := reader.Read(one[:])
	if n != 0 || err != io.EOF {
		return errors.New("restore payload trailing bytes")
	}
	return nil
}
func validRestoreRecord(record RestoreRecord) bool {
	if record.Version != 1 || record.ContainerDigest == [32]byte{} || record.ManifestDigest == [32]byte{} || record.DatabaseStage == "" || record.AttachmentStage == "" || record.Old.Database == "" || record.Old.Attachments == "" {
		return false
	}
	if record.Phase == RestorePhaseStaging {
		return true
	}
	return record.AttachmentTreeDigest != [32]byte{} && record.Phase.hasStagedPayload()
}

// VerifyDigest is shared by concrete stages for bounded one-pass entry checks.
func VerifyDigest(entry Entry, source io.Reader) error {
	hash := sha256.New()
	written, err := io.Copy(hash, source)
	if err != nil || uint64(written) != entry.Size {
		return fmt.Errorf("restore entry read failed")
	}
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	if digest != entry.SHA256 {
		return errors.New("restore entry digest mismatch")
	}
	return nil
}
