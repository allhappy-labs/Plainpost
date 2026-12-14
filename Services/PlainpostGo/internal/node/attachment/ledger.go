package attachment

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	attachmentClaimLease = 15 * time.Minute
	attachmentClaimRenew = 30 * time.Second
	attachmentDeadline   = 10 * time.Minute
	// attachmentPublishingLease bounds recovery ownership once a ciphertext
	// object may exist. hard_deadline remains anchored to claim_started_at so a
	// restarted worker cannot extend cleanup indefinitely.
	attachmentPublishingLease = 15 * time.Minute
	attachmentPublishingHard  = 30 * time.Minute
)

// attachmentLedger is the repository's private transactional lifecycle seam.
// postgresAttachmentLedger is the production implementation. Test fakes use
// the same contract, but never escape this package or become a second caller
// API. Provider and BlobStore I/O always happens outside these transitions.
type attachmentLedger interface {
	// ensureConfiguredQuota installs the configured singleton when an account
	// has no quota row. An existing row with a different limit adopts the
	// configured one when the stored and reserved bytes fit under it; below
	// them it returns ErrQuotaBelowUsage and leaves the row unchanged, since
	// honoring it would mean evicting stored attachments.
	ensureConfiguredQuota(context.Context, identity.AccountID) error
	claim(context.Context, AttachmentRef, time.Time) (hydrationClaim, error)
	status(context.Context, AttachmentRef) (AttachmentInfo, time.Time, error)
	renew(context.Context, AttachmentRef, claimToken, time.Time) (time.Time, error)
	release(AttachmentRef, claimToken) error
	attachStage(AttachmentRef, claimToken, StageID) error
	// publish records every recovery fact that is knowable before backend I/O:
	// the sealed stage, wrappers, token, lease/deadline, backend, and ciphertext
	// envelope.  Its StoredObject carries only the deterministic key and size;
	// S3's exact version is intentionally not guessed before Commit.
	publish(AttachmentRef, claimToken, publication) error
	// recordPublished CASes the exact backend object returned by Commit onto an
	// already-durable publishing intent.  A lost acknowledgement therefore
	// leaves a resumable intent or an exact object version, never an untracked
	// successful publication.
	recordPublished(AttachmentRef, claimToken, publication) error
	// available receives the exact publication which has just passed backend
	// Check and a complete authenticated read-back.  In particular, the
	// reference wrapper is binding-specific and must not be reconstructed from
	// the canonical blob wrapper here.
	available(AttachmentRef, claimToken, publication) error
	// availableBlob returns only a coherent, already-available canonical blob
	// for the current account. It deliberately cannot return a publishing or
	// deleting candidate: those states fence new bindings until reconciliation
	// reaches a stable outcome.
	availableBlob(context.Context, AttachmentRef, claimToken, BlobKey) (storedBlob, error)
	validateCanonicalIdentity(context.Context, AttachmentRef, [32]byte, uint64) error
	// adopt binds a fully authenticated available blob to one still-live
	// hydration claim and releases that claim's full worst-case reservation.
	// It never changes the unique-byte quota charge.
	adopt(AttachmentRef, claimToken, storedBlob, referenceWrapper) error
	open(context.Context, AttachmentRef) (openedAttachment, error)
}

// contextRecordPublishedLedger is an optional context-aware extension for
// durable publication receipts. The frozen ledger seam retains its legacy
// method for in-package recovery callers, while request-scoped hydration and
// production PostgreSQL use this extension so a canceled HTTP request cannot
// wait behind a database lock indefinitely.
type contextRecordPublishedLedger interface {
	recordPublishedContext(context.Context, AttachmentRef, claimToken, publication) error
}

// attachmentMaintenanceLedger is intentionally narrower than the hydration
// ledger: it exposes only durable candidates already fenced from attachment
// readers. Repository code performs all BlobStore I/O after these transactions
// finish, then records one CAS result. It is not a caller-facing cleanup API.
type attachmentMaintenanceLedger interface {
	releaseExpiredClaims(context.Context, time.Time) (uint64, error)
	publishingForReconciliation(context.Context, time.Time, uint64) ([]publishingJob, error)
	abandonPublishing(context.Context, publishingJob) error
	availableForVerification(context.Context, uint64) ([]verificationJob, error)
	markCorrupt(context.Context, verificationJob) error
	hasCorruption(context.Context) (bool, error)
	dueDeletes(context.Context, time.Time, uint64) ([]deletionJob, error)
	finishDelete(context.Context, deletionJob) error
	requireCleanup(context.Context, deletionJob) error
	stageOwned(context.Context, StageID) (bool, error)
	managedObjectOwned(context.Context, StoredObject) (bool, error)
	managedMultipartOwned(context.Context, StageID, BlobKey) (bool, error)
	managedScanCursor(context.Context, [32]byte) ([]byte, error)
	advanceManagedScanCursor(context.Context, [32]byte, []byte, []byte) error
	managedCleanupRequired(context.Context) (uint64, error)
	recordManagedCleanup(context.Context, ManagedEntry) (bool, error)
	prepareAccountPurge(context.Context, identity.AccountID, time.Time, uint64) (accountPurgePlan, error)
	publishingForAccountPurge(context.Context, identity.AccountID, uint64) ([]publishingJob, error)
	preparePurgePublished(context.Context, publishingJob, time.Time) (deletionJob, error)
	// recordPublishingCleanup retains a publishing intent and its reservation
	// when the backend cannot identify one authentic exact commit receipt.
	// It is deliberately separate from requireCleanup: no exact StoredObject is
	// known yet, so a deleting transition would be a false absence claim.
	recordPublishingCleanup(context.Context, publishingJob) (bool, error)
}

// attachmentRestoreLedger exposes only immutable candidate facts needed to
// validate a restored attachment namespace before reconciliation may mutate it.
// Task 9 owns the authenticated outer backup manifest and quarantine database;
// this private seam validates Task 6 state inside that candidate.
type attachmentRestoreLedger interface {
	restoreCandidate(context.Context, identity.AccountID, uint64) (restoreCandidate, error)
}

type claimToken struct{ bytes [16]byte }

// accountPurgePlan is a private transactionally fenced work page. Stages are
// captured from the same locked hydration rows that release their reservation,
// so an account purge never discards a stage that raced into publishing.
type accountPurgePlan struct {
	jobs      []deletionJob
	stages    []StageID
	remaining uint64
}

type hydrationClaim struct {
	token      claimToken
	generation uint64
	reserved   uint64
	leaseUntil time.Time
	deadline   time.Time
	request    provider.PartRequest
	descriptor provider.PartDescriptor
	available  bool
	info       AttachmentInfo
}

type publication struct {
	stage        StageID
	publishToken [16]byte
	blob         BlobKey
	backend      attachmentBackendKind
	object       StoredObject
	envelope     blobEnvelope
	canonical    canonicalWrapper
	reference    referenceWrapper
}

// attachmentBackendKind is private publication metadata. It deliberately
// does not widen BlobStore: only the repository and its production ledger use
// it to distinguish an intentionally empty filesystem version from an S3
// version that is not knowable until create-only Commit succeeds.
type attachmentBackendKind uint8

const (
	attachmentBackendFilesystem attachmentBackendKind = iota + 1
	attachmentBackendS3
)

func (kind attachmentBackendKind) databaseValue() (string, bool) {
	switch kind {
	case attachmentBackendFilesystem:
		return "filesystem", true
	case attachmentBackendS3:
		return "s3", true
	default:
		return "", false
	}
}

func attachmentBackendFromDatabase(value string) (attachmentBackendKind, bool) {
	switch value {
	case "filesystem":
		return attachmentBackendFilesystem, true
	case "s3":
		return attachmentBackendS3, true
	default:
		return 0, false
	}
}

func publishingBackend(kind attachmentBackendKind, object StoredObject, exact bool) bool {
	if object.key == (BlobKey{}) || !validBackendVersion(object.version) {
		return false
	}
	switch kind {
	case attachmentBackendFilesystem:
		return object.version == ""
	case attachmentBackendS3:
		return !exact || object.version != ""
	default:
		return false
	}
}

// validStoredBackend accepts only an exact persisted object receipt. Unlike a
// publishing intent, an available or deleting S3 object must carry the exact
// version returned by Commit; a filesystem object intentionally has none.
func validStoredBackend(value string, object StoredObject) bool {
	kind, known := attachmentBackendFromDatabase(value)
	return known && publishingBackend(kind, object, true)
}

// managedObjectBackend derives the private persisted backend discriminator
// from an exact managed object receipt. Managed S3 versions are nonempty;
// filesystem objects intentionally carry the empty version. No account or
// backend path crosses the BlobStore seam.
func managedObjectBackend(object StoredObject) (string, bool) {
	if object.key == (BlobKey{}) || object.ciphertextSize > maxCiphertextBytes {
		return "", false
	}
	if object.version == "" {
		return "filesystem", true
	}
	if validBackendVersion(object.version) {
		return "s3", true
	}
	return "", false
}

func validPublishingIntent(value publication) bool {
	_, knownBackend := value.backend.databaseValue()
	return knownBackend && value.publishToken != ([16]byte{}) && value.stage != (StageID{}) && value.blob != (BlobKey{}) &&
		value.envelope.valid() && value.object.key == value.blob && value.object.ciphertextSize == value.envelope.ciphertextSize &&
		publishingBackend(value.backend, value.object, false)
}

func validPublishedObject(value publication) bool {
	return validPublishingIntent(value) && publishingBackend(value.backend, value.object, true)
}

func samePublicationIntent(left, right publication) bool {
	return left.stage == right.stage && left.publishToken == right.publishToken && left.blob == right.blob && left.backend == right.backend &&
		left.envelope == right.envelope && left.canonical == right.canonical && left.reference == right.reference &&
		left.object.key == right.object.key && left.object.ciphertextSize == right.object.ciphertextSize
}

func samePublication(left, right publication) bool {
	return samePublicationIntent(left, right) && sameStoredObject(left.object, right.object)
}

type openedAttachment struct {
	generation uint64
	object     StoredObject
	envelope   blobEnvelope
	reference  referenceWrapper
}

type restoreCandidate struct {
	blobs              []verificationJob
	bindings           []restoreBinding
	used               uint64
	reserved           uint64
	limit              uint64
	configuredLimit    uint64
	calculatedUsed     uint64
	calculatedReserved uint64
	dueDeletes         uint64
	unstableStates     uint64
	corruptStates      uint64
}

type restoreBinding struct {
	ref        AttachmentRef
	generation uint64
	blob       BlobKey
	reference  referenceWrapper
	envelope   blobEnvelope
}

// storedBlob is a private durable canonical record. It crosses only the
// repository/ledger boundary so the repository can authenticate an existing
// exact object before a duplicate binding is adopted.
type storedBlob struct {
	blob      BlobKey
	object    StoredObject
	envelope  blobEnvelope
	canonical canonicalWrapper
}

// publishingJob is a durable recovery capability. Its reference, claim
// token, wrappers, stage, and deadline come solely from the ledger; it never
// asks the provider to reproduce bytes after a publish boundary.
type publishingJob struct {
	ref          AttachmentRef
	token        claimToken
	value        publication
	hardDeadline time.Time
}

// deletionJob is a redacted exact-object cleanup capability. The repository
// can pass its StoredObject only to BlobStore.Delete and Check; neither a
// caller nor a provider session can manufacture a deletion target.
type deletionJob struct {
	account       identity.AccountID
	blob          BlobKey
	object        StoredObject
	plaintextSize uint64
	deleteAfter   time.Time
	hardDeadline  time.Time
}

// verificationJob permits only a bounded exact-object integrity pass for an
// already-available canonical blob. Its wrapper remains private and is used
// solely to recover a data key long enough to authenticate the stream.
type verificationJob struct {
	account identity.AccountID
	value   storedBlob
}
