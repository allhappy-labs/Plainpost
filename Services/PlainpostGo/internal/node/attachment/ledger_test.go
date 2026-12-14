package attachment

import (
	"context"
	"crypto/rand"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// memoryAttachmentLedger is deliberately test-only. It is a deterministic
// implementation of the production ledger contract, not a fallback backend or
// a repository construction option exposed to callers.
type memoryAttachmentLedger struct {
	mu                sync.Mutex
	limit             uint64
	quotaRow          bool
	storedQuotaLimit  uint64
	used              uint64
	reserved          uint64
	bindings          map[AttachmentRef]*ledgerBinding
	deletions         map[BlobKey]*memoryDeletion
	managedCursors    map[[32]byte][]byte
	managedCleanup    map[StoredObject]struct{}
	publishingCleanup map[AttachmentRef]publication
}

type ledgerBinding struct {
	generation   uint64
	state        AttachmentState
	claim        claimToken
	leaseUntil   time.Time
	hardDeadline time.Time
	reserved     uint64
	stage        StageID
	publish      *publication
	object       *StoredObject
	request      provider.PartRequest
	descriptor   provider.PartDescriptor
}

type memoryDeletion struct {
	job   deletionJob
	state string
}

func newMemoryAttachmentLedger(limit uint64) *memoryAttachmentLedger {
	return &memoryAttachmentLedger{limit: limit, bindings: make(map[AttachmentRef]*ledgerBinding), deletions: make(map[BlobKey]*memoryDeletion), managedCursors: make(map[[32]byte][]byte), managedCleanup: make(map[StoredObject]struct{}), publishingCleanup: make(map[AttachmentRef]publication)}
}

func (l *memoryAttachmentLedger) addRemote(ref AttachmentRef, generation uint64) {
	if ref.validate() != nil || generation == 0 {
		panic("attachment test ledger invalid remote descriptor")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.bindings[ref] = &ledgerBinding{generation: generation, state: AttachmentRemote}
}

func (l *memoryAttachmentLedger) setSource(ref AttachmentRef, request provider.PartRequest, descriptor provider.PartDescriptor) {
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found {
		panic("attachment test ledger missing descriptor")
	}
	binding.request = request
	binding.descriptor = descriptor
}

func (l *memoryAttachmentLedger) ensureConfiguredQuota(ctx context.Context, account identity.AccountID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if account.IsZero() {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ensureConfiguredQuotaLocked()
}

func (l *memoryAttachmentLedger) ensureConfiguredQuotaLocked() error {
	if !l.quotaRow {
		l.quotaRow = true
		l.storedQuotaLimit = l.limit
		return nil
	}
	if l.storedQuotaLimit != l.limit {
		if l.used > l.limit || l.reserved > l.limit-l.used {
			return &QuotaBelowUsageError{ConfiguredBytes: l.limit, StoredBytes: l.used + l.reserved}
		}
		l.storedQuotaLimit = l.limit
	}
	if l.used > l.limit || l.reserved > l.limit-l.used {
		return ErrConflict
	}
	return nil
}

func (l *memoryAttachmentLedger) claim(ctx context.Context, ref AttachmentRef, now time.Time) (hydrationClaim, error) {
	if err := ctx.Err(); err != nil {
		return hydrationClaim{}, err
	}
	if ref.validate() != nil || now.IsZero() {
		return hydrationClaim{}, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.ensureConfiguredQuotaLocked(); err != nil {
		return hydrationClaim{}, err
	}
	binding, found := l.bindings[ref]
	if !found {
		return hydrationClaim{}, ErrNotFound
	}
	if binding.state == AttachmentAvailable {
		var size uint64
		if binding.publish != nil {
			size = binding.publish.envelope.plaintextSize
		}
		return hydrationClaim{available: true, generation: binding.generation, info: newAttachmentInfo(AttachmentAvailable, size, true)}, nil
	}
	if binding.state == AttachmentCorrupt {
		return hydrationClaim{}, ErrCorrupt
	}
	if binding.state == AttachmentHydrating && !now.After(binding.leaseUntil) {
		return hydrationClaim{}, ErrConflict
	}
	if err := l.requireMessageAggregateLocked(ref, 0, false); err != nil {
		return hydrationClaim{}, err
	}
	if l.used > l.limit || l.reserved > l.limit-l.used || maxAttachmentBytes > l.limit-l.used-l.reserved {
		return hydrationClaim{}, ErrQuotaExceeded
	}
	token, err := newTestClaimToken()
	if err != nil {
		return hydrationClaim{}, err
	}
	if binding.state != AttachmentHydrating {
		l.reserved += maxAttachmentBytes
	}
	binding.state = AttachmentHydrating
	binding.claim = token
	binding.leaseUntil = now.Add(attachmentClaimLease)
	binding.hardDeadline = now.Add(attachmentPublishingHard)
	binding.reserved = maxAttachmentBytes
	binding.stage = StageID{}
	binding.publish = nil
	return hydrationClaim{
		token: token, generation: binding.generation, reserved: maxAttachmentBytes,
		leaseUntil: binding.leaseUntil, deadline: now.Add(attachmentDeadline), request: binding.request, descriptor: binding.descriptor,
	}, nil
}

func (l *memoryAttachmentLedger) status(ctx context.Context, ref AttachmentRef) (AttachmentInfo, time.Time, error) {
	if err := ctx.Err(); err != nil {
		return AttachmentInfo{}, time.Time{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found {
		return AttachmentInfo{}, time.Time{}, ErrNotFound
	}
	switch binding.state {
	case AttachmentRemote:
		return newAttachmentInfo(AttachmentRemote, 0, false), time.Time{}, nil
	case AttachmentHydrating:
		return newAttachmentInfo(AttachmentHydrating, 0, false), binding.leaseUntil, nil
	case AttachmentAvailable:
		if binding.publish == nil {
			return AttachmentInfo{}, time.Time{}, ErrCorrupt
		}
		return newAttachmentInfo(AttachmentAvailable, binding.publish.envelope.plaintextSize, true), time.Time{}, nil
	case AttachmentCorrupt:
		return newAttachmentInfo(AttachmentCorrupt, 0, false), time.Time{}, ErrCorrupt
	default:
		return AttachmentInfo{}, time.Time{}, ErrCorrupt
	}
}

func (l *memoryAttachmentLedger) renew(ctx context.Context, ref AttachmentRef, token claimToken, now time.Time) (time.Time, error) {
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	if now.IsZero() {
		return time.Time{}, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found {
		return time.Time{}, ErrNotFound
	}
	if binding.state != AttachmentHydrating || binding.claim != token || !now.Before(binding.leaseUntil) {
		return time.Time{}, ErrConflict
	}
	binding.leaseUntil = now.Add(attachmentClaimLease)
	return binding.leaseUntil, nil
}

func (l *memoryAttachmentLedger) release(ref AttachmentRef, token claimToken) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found {
		return ErrNotFound
	}
	if binding.state != AttachmentHydrating || binding.claim != token || binding.publish != nil {
		return ErrConflict
	}
	if binding.reserved > l.reserved {
		return ErrCorrupt
	}
	l.reserved -= binding.reserved
	binding.state = AttachmentRemote
	binding.claim = claimToken{}
	binding.leaseUntil = time.Time{}
	binding.reserved = 0
	binding.stage = StageID{}
	return nil
}

func (l *memoryAttachmentLedger) attachStage(ref AttachmentRef, token claimToken, stage StageID) error {
	if stage == (StageID{}) {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found {
		return ErrNotFound
	}
	if binding.state != AttachmentHydrating || binding.claim != token || binding.stage != (StageID{}) {
		return ErrConflict
	}
	binding.stage = stage
	return nil
}

func (l *memoryAttachmentLedger) publish(ref AttachmentRef, token claimToken, value publication) error {
	if !validPublishingIntent(value) {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found {
		return ErrNotFound
	}
	if binding.state != AttachmentHydrating || binding.claim != token || binding.stage != value.stage || binding.publish != nil {
		return ErrConflict
	}
	binding.publish = &value
	return nil
}

func (l *memoryAttachmentLedger) recordPublished(ref AttachmentRef, token claimToken, value publication) error {
	if !validPublishedObject(value) {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found {
		return ErrNotFound
	}
	if binding.state != AttachmentHydrating || binding.claim != token || binding.publish == nil ||
		!samePublicationIntent(*binding.publish, value) {
		return ErrConflict
	}
	binding.publish.object = value.object
	return nil
}

func (l *memoryAttachmentLedger) available(ref AttachmentRef, token claimToken, value publication) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found {
		return ErrNotFound
	}
	if binding.state != AttachmentHydrating || binding.claim != token || binding.publish == nil || !samePublication(*binding.publish, value) {
		return ErrConflict
	}
	if err := l.requireMessageAggregateLocked(ref, value.envelope.plaintextSize, true); err != nil {
		return err
	}
	if binding.reserved > l.reserved || binding.publish.envelope.plaintextSize > l.limit-l.used {
		return ErrCorrupt
	}
	l.reserved -= binding.reserved
	l.used += binding.publish.envelope.plaintextSize
	binding.reserved = 0
	binding.claim = claimToken{}
	binding.leaseUntil = time.Time{}
	binding.state = AttachmentAvailable
	binding.object = &value.object
	return nil
}

func (l *memoryAttachmentLedger) availableBlob(ctx context.Context, ref AttachmentRef, token claimToken, blob BlobKey) (storedBlob, error) {
	if err := ctx.Err(); err != nil {
		return storedBlob{}, err
	}
	if ref.validate() != nil || token == (claimToken{}) || blob == (BlobKey{}) {
		return storedBlob{}, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	claim, found := l.bindings[ref]
	if !found {
		return storedBlob{}, ErrNotFound
	}
	if claim.state != AttachmentHydrating || claim.claim != token {
		return storedBlob{}, ErrConflict
	}
	for _, binding := range l.bindings {
		if binding.state != AttachmentAvailable || binding.publish == nil || binding.object == nil || binding.publish.blob != blob {
			continue
		}
		value := *binding.publish
		return storedBlob{blob: blob, object: *binding.object, envelope: value.envelope, canonical: value.canonical}, nil
	}
	return storedBlob{}, ErrNotFound
}

func (l *memoryAttachmentLedger) validateCanonicalIdentity(ctx context.Context, ref AttachmentRef, digest [32]byte, size uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ref.validate() != nil {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for otherRef, binding := range l.bindings {
		if otherRef.account != ref.account || otherRef.messageID != ref.messageID || otherRef.partPath != ref.partPath || otherRef.logicalMailbox == ref.logicalMailbox || binding.state != AttachmentAvailable || binding.publish == nil {
			continue
		}
		if binding.publish.envelope.plaintextSize != size || !constantTimeEqual(binding.publish.envelope.plaintextDigest[:], digest[:]) {
			return ErrConflict
		}
	}
	return nil
}

func (l *memoryAttachmentLedger) adopt(ref AttachmentRef, token claimToken, blob storedBlob, reference referenceWrapper) error {
	if ref.validate() != nil || token == (claimToken{}) || blob.blob == (BlobKey{}) || !blob.envelope.valid() || blob.object.key != blob.blob || blob.object.ciphertextSize != blob.envelope.ciphertextSize {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found {
		return ErrNotFound
	}
	if binding.state != AttachmentHydrating || binding.claim != token || binding.reserved != maxAttachmentBytes {
		return ErrConflict
	}
	var canonicalFound bool
	for _, candidate := range l.bindings {
		if candidate.state == AttachmentAvailable && candidate.publish != nil && candidate.object != nil && candidate.publish.blob == blob.blob && sameStoredObject(*candidate.object, blob.object) && candidate.publish.envelope == blob.envelope && candidate.publish.canonical == blob.canonical {
			canonicalFound = true
			break
		}
	}
	if !canonicalFound {
		return ErrConflict
	}
	if err := l.requireMessageAggregateLocked(ref, blob.envelope.plaintextSize, true); err != nil {
		return err
	}
	if binding.reserved > l.reserved {
		return ErrCorrupt
	}
	value := publication{blob: blob.blob, object: blob.object, envelope: blob.envelope, canonical: blob.canonical, reference: reference}
	l.reserved -= binding.reserved
	binding.reserved = 0
	binding.claim = claimToken{}
	binding.leaseUntil = time.Time{}
	binding.stage = StageID{}
	binding.publish = &value
	binding.object = &value.object
	binding.state = AttachmentAvailable
	return nil
}

// requireMessageAggregateLocked mirrors the production transaction's
// canonical MIME-part accounting. A logical-mailbox binding is authorization,
// not another copy of the part, so all bindings for one part path contribute
// exactly once. An available binding supplies the authenticated actual size;
// unresolved siblings are not yet part of the exact aggregate and retain only
// their independent account-level claim reservation until finalization.
func (l *memoryAttachmentLedger) requireMessageAggregateLocked(ref AttachmentRef, candidateSize uint64, finalizing bool) error {
	type aggregatePart struct {
		available bool
		size      uint64
	}
	parts := make(map[string]aggregatePart)
	for candidateRef, binding := range l.bindings {
		if candidateRef.account != ref.account || candidateRef.messageID != ref.messageID {
			continue
		}
		part := parts[candidateRef.partPath]
		if binding.state == AttachmentAvailable {
			if binding.publish == nil {
				return ErrCorrupt
			}
			size := binding.publish.envelope.plaintextSize
			if part.available && part.size != size {
				return ErrCorrupt
			}
			part = aggregatePart{available: true, size: size}
		}
		parts[candidateRef.partPath] = part
	}
	if finalizing {
		parts[ref.partPath] = aggregatePart{available: true, size: candidateSize}
	}
	var total uint64
	for _, part := range parts {
		if part.size > maxMessageAttachmentBytes-total {
			return ErrQuotaExceeded
		}
		total += part.size
	}
	return nil
}

func (l *memoryAttachmentLedger) open(ctx context.Context, ref AttachmentRef) (openedAttachment, error) {
	if err := ctx.Err(); err != nil {
		return openedAttachment{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found {
		return openedAttachment{}, ErrNotFound
	}
	if binding.state == AttachmentRemote {
		return openedAttachment{}, ErrNotHydrated
	}
	if binding.state != AttachmentAvailable || binding.publish == nil || binding.object == nil {
		return openedAttachment{}, ErrCorrupt
	}
	return openedAttachment{generation: binding.generation, object: *binding.object, envelope: binding.publish.envelope, reference: binding.publish.reference}, nil
}

// scheduleProviderConfirmedDeletion is test fixture setup for the same
// transactional transition that the production projection/database trigger
// performs. It is intentionally unavailable outside attachment package tests.
func (l *memoryAttachmentLedger) scheduleProviderConfirmedDeletion(ref AttachmentRef, confirmedAt time.Time) (deletionJob, error) {
	if ref.validate() != nil || confirmedAt.IsZero() {
		return deletionJob{}, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[ref]
	if !found || binding.state != AttachmentAvailable || binding.publish == nil || binding.object == nil {
		return deletionJob{}, ErrNotFound
	}
	value := *binding.publish
	delete(l.bindings, ref)
	for _, remaining := range l.bindings {
		if remaining.state == AttachmentAvailable && remaining.publish != nil && remaining.publish.blob == value.blob {
			return deletionJob{}, nil
		}
	}
	job := deletionJob{
		account: ref.account, blob: value.blob, object: *binding.object, plaintextSize: value.envelope.plaintextSize,
		deleteAfter: confirmedAt.UTC(), hardDeadline: confirmedAt.UTC().Add(24 * time.Hour),
	}
	l.deletions[value.blob] = &memoryDeletion{job: job, state: "deleting"}
	return job, nil
}

func (l *memoryAttachmentLedger) releaseExpiredClaims(ctx context.Context, now time.Time) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if now.IsZero() {
		return 0, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var released uint64
	for _, binding := range l.bindings {
		if binding.state != AttachmentHydrating || binding.publish != nil || !now.After(binding.leaseUntil) {
			continue
		}
		if binding.reserved != maxAttachmentBytes || binding.reserved > l.reserved {
			return released, ErrCorrupt
		}
		l.reserved -= binding.reserved
		binding.state = AttachmentRemote
		binding.claim = claimToken{}
		binding.leaseUntil = time.Time{}
		binding.reserved = 0
		binding.stage = StageID{}
		released++
	}
	return released, nil
}

func (l *memoryAttachmentLedger) publishingForReconciliation(ctx context.Context, now time.Time, limit uint64) ([]publishingJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if now.IsZero() || limit == 0 {
		return nil, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	jobs := make([]publishingJob, 0, limit)
	for ref, binding := range l.bindings {
		if uint64(len(jobs)) == limit || binding.state != AttachmentHydrating || binding.publish == nil || binding.claim == (claimToken{}) || binding.hardDeadline.IsZero() {
			continue
		}
		value := *binding.publish
		if !validPublishingIntent(value) {
			return nil, ErrCorrupt
		}
		jobs = append(jobs, publishingJob{ref: ref, token: binding.claim, value: value, hardDeadline: binding.hardDeadline})
	}
	return jobs, nil
}

func (l *memoryAttachmentLedger) abandonPublishing(ctx context.Context, job publishingJob) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.ref.validate() != nil || job.token == (claimToken{}) || !validPublishingIntent(job.value) {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[job.ref]
	if !found {
		return ErrNotFound
	}
	if binding.state != AttachmentHydrating || binding.claim != job.token || binding.publish == nil || !samePublicationIntent(*binding.publish, job.value) || binding.reserved != maxAttachmentBytes || binding.reserved > l.reserved {
		return ErrConflict
	}
	l.reserved -= binding.reserved
	binding.state = AttachmentRemote
	binding.claim = claimToken{}
	binding.leaseUntil = time.Time{}
	binding.hardDeadline = time.Time{}
	binding.reserved = 0
	binding.stage = StageID{}
	binding.publish = nil
	binding.object = nil
	return nil
}

func (l *memoryAttachmentLedger) availableForVerification(ctx context.Context, limit uint64) ([]verificationJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit == 0 {
		return nil, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	jobs := make([]verificationJob, 0, limit)
	seen := make(map[BlobKey]struct{})
	for ref, binding := range l.bindings {
		if uint64(len(jobs)) == limit || binding.state != AttachmentAvailable || binding.publish == nil || binding.object == nil {
			continue
		}
		if _, found := seen[binding.publish.blob]; found {
			continue
		}
		seen[binding.publish.blob] = struct{}{}
		value := *binding.publish
		jobs = append(jobs, verificationJob{account: ref.account, value: storedBlob{blob: value.blob, object: *binding.object, envelope: value.envelope, canonical: value.canonical}})
	}
	return jobs, nil
}

func (l *memoryAttachmentLedger) markCorrupt(ctx context.Context, job verificationJob) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.account.IsZero() || job.value.blob == (BlobKey{}) || job.value.object.key != job.value.blob {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var matched bool
	for ref, binding := range l.bindings {
		if ref.account != job.account || binding.state != AttachmentAvailable || binding.publish == nil || binding.object == nil || binding.publish.blob != job.value.blob || !sameStoredObject(*binding.object, job.value.object) {
			continue
		}
		// Keep the exact publication receipt and unique-byte charge. A corrupt
		// row is durable diagnosis evidence until account purge has issued its
		// exact Delete+Check sequence; clearing either here would make that
		// physical purge unverifiable.
		binding.state = AttachmentCorrupt
		matched = true
	}
	if !matched {
		return ErrConflict
	}
	return nil
}

func (l *memoryAttachmentLedger) hasCorruption(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, binding := range l.bindings {
		if binding.state == AttachmentCorrupt {
			return true, nil
		}
	}
	return false, nil
}

func (l *memoryAttachmentLedger) dueDeletes(ctx context.Context, now time.Time, limit uint64) ([]deletionJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if now.IsZero() || limit == 0 {
		return nil, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	jobs := make([]deletionJob, 0, limit)
	for _, deletion := range l.deletions {
		if uint64(len(jobs)) == limit {
			break
		}
		if deletion.state == "deleting" && !deletion.job.deleteAfter.After(now) {
			jobs = append(jobs, deletion.job)
		}
	}
	return jobs, nil
}

func (l *memoryAttachmentLedger) finishDelete(ctx context.Context, job deletionJob) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.account.IsZero() || job.blob == (BlobKey{}) || job.object.key != job.blob || job.plaintextSize > maxAttachmentBytes {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	deletion, found := l.deletions[job.blob]
	if !found || deletion.state != "deleting" || deletion.job != job {
		return ErrConflict
	}
	if job.plaintextSize > l.used {
		return ErrCorrupt
	}
	l.used -= job.plaintextSize
	delete(l.deletions, job.blob)
	return nil
}

func (l *memoryAttachmentLedger) requireCleanup(ctx context.Context, job deletionJob) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.account.IsZero() || job.blob == (BlobKey{}) || job.object.key != job.blob {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	deletion, found := l.deletions[job.blob]
	if !found || deletion.state != "deleting" || deletion.job != job {
		return ErrConflict
	}
	deletion.state = "cleanup_required"
	return nil
}

func (l *memoryAttachmentLedger) stageOwned(ctx context.Context, id StageID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if id == (StageID{}) {
		return false, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, binding := range l.bindings {
		if binding.state == AttachmentHydrating && binding.stage == id {
			return true, nil
		}
	}
	return false, nil
}

func (l *memoryAttachmentLedger) managedObjectOwned(ctx context.Context, object StoredObject) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if _, valid := managedObjectBackend(object); !valid {
		return false, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, binding := range l.bindings {
		if binding.publish == nil || !validPublishedObject(*binding.publish) || !sameStoredObject(binding.publish.object, object) {
			continue
		}
		if binding.state == AttachmentHydrating || binding.state == AttachmentAvailable {
			return true, nil
		}
	}
	for _, deletion := range l.deletions {
		if deletion.state != "deleting" && deletion.state != "cleanup_required" {
			continue
		}
		if sameStoredObject(deletion.job.object, object) {
			return true, nil
		}
	}
	return false, nil
}

func (l *memoryAttachmentLedger) managedMultipartOwned(ctx context.Context, stage StageID, blob BlobKey) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if stage == (StageID{}) || blob == (BlobKey{}) {
		return false, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, binding := range l.bindings {
		if binding.state != AttachmentHydrating {
			continue
		}
		if binding.stage == stage {
			return true, nil
		}
	}
	return false, nil
}

func (l *memoryAttachmentLedger) managedScanCursor(ctx context.Context, scope [32]byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]byte(nil), l.managedCursors[scope]...), nil
}

func (l *memoryAttachmentLedger) advanceManagedScanCursor(ctx context.Context, scope [32]byte, previous, next []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validManagedScanCursor(previous) || !validManagedScanCursor(next) {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !constantTimeEqual(l.managedCursors[scope], previous) {
		return ErrConflict
	}
	if len(next) == 0 {
		delete(l.managedCursors, scope)
		return nil
	}
	l.managedCursors[scope] = append([]byte(nil), next...)
	return nil
}

func (l *memoryAttachmentLedger) managedCleanupRequired(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	count := uint64(len(l.managedCleanup))
	for _, deletion := range l.deletions {
		if deletion.state == "cleanup_required" {
			count++
		}
	}
	for ref, value := range l.publishingCleanup {
		binding, found := l.bindings[ref]
		if found && binding.state == AttachmentHydrating && binding.publish != nil && samePublicationIntent(*binding.publish, value) {
			count++
		}
	}
	return count, nil
}

func (l *memoryAttachmentLedger) recordManagedCleanup(ctx context.Context, entry ManagedEntry) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if entry.kind != managedObject {
		return false, ErrInvalid
	}
	if _, valid := managedObjectBackend(entry.obj); !valid {
		return false, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, found := l.managedCleanup[entry.obj]; found {
		return false, nil
	}
	l.managedCleanup[entry.obj] = struct{}{}
	return true, nil
}

func (l *memoryAttachmentLedger) prepareAccountPurge(ctx context.Context, account identity.AccountID, now time.Time, limit uint64) (accountPurgePlan, error) {
	if err := ctx.Err(); err != nil {
		return accountPurgePlan{}, err
	}
	if account.IsZero() || now.IsZero() || limit == 0 {
		return accountPurgePlan{}, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	plan := accountPurgePlan{}
	for ref, binding := range l.bindings {
		if ref.account != account || binding.state != AttachmentHydrating || binding.publish != nil {
			continue
		}
		if binding.reserved > l.reserved {
			return accountPurgePlan{}, ErrCorrupt
		}
		if binding.stage != (StageID{}) {
			plan.stages = append(plan.stages, binding.stage)
		}
		l.reserved -= binding.reserved
		delete(l.bindings, ref)
	}
	selected := make(map[BlobKey]deletionJob)
	for blob, deletion := range l.deletions {
		if uint64(len(selected)) == limit {
			break
		}
		if deletion.job.account != account {
			continue
		}
		deletion.state = "deleting"
		deletion.job.deleteAfter = now.UTC()
		deletion.job.hardDeadline = now.UTC().Add(24 * time.Hour)
		selected[blob] = deletion.job
	}
	for ref, binding := range l.bindings {
		if uint64(len(selected)) == limit || ref.account != account || (binding.state != AttachmentAvailable && binding.state != AttachmentCorrupt) || binding.publish == nil || binding.object == nil {
			continue
		}
		blob := binding.publish.blob
		if _, exists := selected[blob]; exists {
			continue
		}
		job := deletionJob{account: account, blob: blob, object: *binding.object, plaintextSize: binding.publish.envelope.plaintextSize, deleteAfter: now.UTC(), hardDeadline: now.UTC().Add(24 * time.Hour)}
		selected[blob] = job
	}
	for blob, job := range selected {
		for ref, binding := range l.bindings {
			if ref.account == account && (binding.state == AttachmentAvailable || binding.state == AttachmentCorrupt) && binding.publish != nil && binding.publish.blob == blob {
				delete(l.bindings, ref)
			}
		}
		l.deletions[blob] = &memoryDeletion{job: job, state: "deleting"}
	}
	jobs := make([]deletionJob, 0, len(selected))
	for _, job := range selected {
		jobs = append(jobs, job)
	}
	var remaining uint64
	for ref, binding := range l.bindings {
		if ref.account == account && (binding.state == AttachmentAvailable || binding.state == AttachmentCorrupt || binding.state == AttachmentHydrating) {
			remaining++
		}
	}
	for _, deletion := range l.deletions {
		if deletion.job.account == account {
			remaining++
		}
	}
	plan.jobs = jobs
	plan.remaining = remaining
	return plan, nil
}

func (l *memoryAttachmentLedger) publishingForAccountPurge(ctx context.Context, account identity.AccountID, limit uint64) ([]publishingJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if account.IsZero() || limit == 0 {
		return nil, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	jobs := make([]publishingJob, 0, limit)
	for ref, binding := range l.bindings {
		if uint64(len(jobs)) == limit || ref.account != account || binding.state != AttachmentHydrating || binding.publish == nil || binding.claim == (claimToken{}) || binding.hardDeadline.IsZero() {
			continue
		}
		if !validPublishingIntent(*binding.publish) {
			return nil, ErrCorrupt
		}
		jobs = append(jobs, publishingJob{ref: ref, token: binding.claim, value: *binding.publish, hardDeadline: binding.hardDeadline})
	}
	return jobs, nil
}

func (l *memoryAttachmentLedger) preparePurgePublished(ctx context.Context, job publishingJob, now time.Time) (deletionJob, error) {
	if err := ctx.Err(); err != nil {
		return deletionJob{}, err
	}
	if job.ref.validate() != nil || job.token == (claimToken{}) || now.IsZero() || !validPublishedObject(job.value) {
		return deletionJob{}, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[job.ref]
	if !found || binding.state != AttachmentHydrating || binding.claim != job.token || binding.publish == nil || !samePublicationIntent(*binding.publish, job.value) || binding.reserved != maxAttachmentBytes || binding.reserved > l.reserved {
		return deletionJob{}, ErrConflict
	}
	if binding.publish.envelope.plaintextSize > l.limit-l.used {
		return deletionJob{}, ErrCorrupt
	}
	l.reserved -= binding.reserved
	l.used += binding.publish.envelope.plaintextSize
	value := *binding.publish
	value.object = job.value.object
	jobResult := deletionJob{
		account: job.ref.account, blob: value.blob, object: value.object, plaintextSize: value.envelope.plaintextSize,
		deleteAfter: now.UTC(), hardDeadline: now.UTC().Add(24 * time.Hour),
	}
	binding.state = AttachmentCorrupt
	binding.claim = claimToken{}
	binding.leaseUntil = time.Time{}
	binding.hardDeadline = time.Time{}
	binding.reserved = 0
	binding.stage = StageID{}
	binding.publish = nil
	binding.object = nil
	l.deletions[jobResult.blob] = &memoryDeletion{job: jobResult, state: "deleting"}
	return jobResult, nil
}

func (l *memoryAttachmentLedger) recordPublishingCleanup(ctx context.Context, job publishingJob) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if job.ref.validate() != nil || job.token == (claimToken{}) || !validPublishingIntent(job.value) {
		return false, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	binding, found := l.bindings[job.ref]
	if !found || binding.state != AttachmentHydrating || binding.claim != job.token || binding.publish == nil || !samePublicationIntent(*binding.publish, job.value) {
		return false, ErrConflict
	}
	if existing, found := l.publishingCleanup[job.ref]; found && samePublicationIntent(existing, job.value) {
		return false, nil
	}
	l.publishingCleanup[job.ref] = job.value
	return true, nil
}

func (l *memoryAttachmentLedger) reservedBytes() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reserved
}

func (l *memoryAttachmentLedger) usedBytes() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.used
}

func (l *memoryAttachmentLedger) restoreCandidate(ctx context.Context, account identity.AccountID, limit uint64) (restoreCandidate, error) {
	if err := ctx.Err(); err != nil {
		return restoreCandidate{}, err
	}
	if account.IsZero() || limit == 0 {
		return restoreCandidate{}, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	result := restoreCandidate{used: l.used, reserved: l.reserved, limit: l.storedQuotaLimit, configuredLimit: l.limit}
	seen := make(map[BlobKey]struct{})
	for ref, binding := range l.bindings {
		if ref.account != account {
			continue
		}
		if binding.reserved > ^uint64(0)-result.calculatedReserved {
			return restoreCandidate{}, ErrCorrupt
		}
		result.calculatedReserved += binding.reserved
		if binding.state != AttachmentAvailable {
			if binding.state == AttachmentHydrating || binding.state == AttachmentCorrupt {
				result.unstableStates++
				if binding.state == AttachmentCorrupt {
					result.corruptStates++
				}
			}
			continue
		}
		if binding.publish == nil || binding.object == nil || uint64(len(result.bindings)) >= limit {
			return restoreCandidate{}, ErrCorrupt
		}
		value := *binding.publish
		result.bindings = append(result.bindings, restoreBinding{ref: ref, generation: binding.generation, blob: value.blob, reference: value.reference, envelope: value.envelope})
		if _, found := seen[value.blob]; found {
			continue
		}
		if uint64(len(result.blobs)) >= limit {
			return restoreCandidate{}, ErrCorrupt
		}
		seen[value.blob] = struct{}{}
		if value.envelope.plaintextSize > ^uint64(0)-result.calculatedUsed {
			return restoreCandidate{}, ErrCorrupt
		}
		result.calculatedUsed += value.envelope.plaintextSize
		result.blobs = append(result.blobs, verificationJob{account: account, value: storedBlob{blob: value.blob, object: *binding.object, envelope: value.envelope, canonical: value.canonical}})
	}
	for blob, deletion := range l.deletions {
		if deletion.job.account == account {
			result.unstableStates++
			if _, alreadyCharged := seen[blob]; !alreadyCharged {
				if deletion.job.plaintextSize > ^uint64(0)-result.calculatedUsed {
					return restoreCandidate{}, ErrCorrupt
				}
				result.calculatedUsed += deletion.job.plaintextSize
			}
			if !deletion.job.deleteAfter.After(time.Now().UTC()) {
				result.dueDeletes++
			}
		}
	}
	result.unstableStates += uint64(len(l.managedCleanup) + len(l.publishingCleanup))
	return result, nil
}

func (l *memoryAttachmentLedger) hasDeletion(blob BlobKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, found := l.deletions[blob]
	return found
}

func (l *memoryAttachmentLedger) deletionState(blob BlobKey) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	deletion := l.deletions[blob]
	if deletion == nil {
		return ""
	}
	return deletion.state
}

func newTestClaimToken() (claimToken, error) {
	var token claimToken
	if _, err := rand.Read(token.bytes[:]); err != nil {
		return claimToken{}, ErrUnavailable
	}
	return token, nil
}

var _ attachmentLedger = (*memoryAttachmentLedger)(nil)
var _ attachmentMaintenanceLedger = (*memoryAttachmentLedger)(nil)
