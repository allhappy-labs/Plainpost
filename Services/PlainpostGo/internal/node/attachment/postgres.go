package attachment

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantdb"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// postgresAttachmentLedger is the sole production attachment lifecycle
// implementation. All database state changes are serializable compare-and-swap
// transactions; it intentionally offers no generic CRUD surface.
type postgresAttachmentLedger struct {
	pool tenantdb.DB
	// base is the detached construction context (context.WithoutCancel). The
	// ledger methods without a caller context run on it, so they keep the
	// constructing caller's tenant.
	base       context.Context
	quotaBytes uint64
	entropy    io.Reader
	now        func() time.Time
}

// The reconciliation candidate queries use a separate attempt timestamp from
// lifecycle updated_at. Selecting one exact bounded page locks it briefly and
// advances its attempt marker in the same statement, so another process (or a
// restarted node) does not repeatedly receive the oldest unchanged entries.
// A lifecycle transition deliberately preserves reconcile_attempted_at: only
// a returned/inspected candidate advances it, while newly inserted blobs begin
// with its NULL default and are selected first.
const postgresPublishingCandidatesQuery = `WITH candidates AS (
	SELECT blob.account_id,blob.blob_id
	FROM node_attachment_blobs AS blob
	JOIN node_attachment_bindings AS binding
		ON binding.account_id=blob.account_id AND binding.stage_id=blob.stage_id
	WHERE blob.state='publishing' AND binding.state='hydrating'
		AND ($2::uuid IS NULL OR blob.account_id=$2::uuid)
	ORDER BY reconcile_attempted_at NULLS FIRST,blob.hard_deadline,blob.account_id,blob.blob_id
	LIMIT $1 FOR UPDATE OF blob SKIP LOCKED
), inspected AS (
	UPDATE node_attachment_blobs AS blob
	SET reconcile_attempted_at=clock_timestamp()
	FROM candidates
	WHERE blob.account_id=candidates.account_id AND blob.blob_id=candidates.blob_id
	RETURNING blob.account_id,blob.blob_id,blob.plaintext_digest,blob.plaintext_size,blob.ciphertext_digest,blob.ciphertext_size,
		blob.object_id,blob.nonce_prefix,blob.canonical_wrap_nonce,blob.canonical_wrapped_data_key,
		blob.backend_kind,blob.backend_version,blob.stage_id,blob.publish_token,blob.hard_deadline
)
SELECT binding.account_id,binding.logical_mailbox,binding.message_id,binding.part_id,
	binding.claim_token,binding.publishing_ref_wrap_nonce,binding.publishing_ref_wrapped_data_key,
	blob.blob_id,blob.plaintext_digest,blob.plaintext_size,blob.ciphertext_digest,blob.ciphertext_size,
	blob.object_id,blob.nonce_prefix,blob.canonical_wrap_nonce,blob.canonical_wrapped_data_key,
	blob.backend_kind,blob.backend_version,blob.stage_id,blob.publish_token,blob.hard_deadline
FROM inspected AS blob
JOIN node_attachment_bindings AS binding
	ON binding.account_id=blob.account_id AND binding.stage_id=blob.stage_id
WHERE binding.state='hydrating'
ORDER BY blob.hard_deadline,blob.account_id,blob.blob_id`

const postgresAvailableVerificationCandidatesQuery = `WITH candidates AS (
	SELECT account_id,blob_id
	FROM node_attachment_blobs
	WHERE state='available'
	ORDER BY reconcile_attempted_at NULLS FIRST,updated_at,account_id,blob_id
	LIMIT $1 FOR UPDATE SKIP LOCKED
), inspected AS (
	UPDATE node_attachment_blobs AS blob
	SET reconcile_attempted_at=clock_timestamp()
	FROM candidates
	WHERE blob.account_id=candidates.account_id AND blob.blob_id=candidates.blob_id
	RETURNING blob.account_id,blob.blob_id,blob.plaintext_digest,blob.plaintext_size,blob.ciphertext_digest,blob.ciphertext_size,
		blob.object_id,blob.nonce_prefix,blob.canonical_wrap_nonce,blob.canonical_wrapped_data_key,blob.backend_kind,blob.backend_version,blob.updated_at
)
SELECT account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,
	object_id,nonce_prefix,canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version
FROM inspected
ORDER BY updated_at,account_id,blob_id`

const postgresDeletionCandidatesQuery = `WITH candidates AS (
	SELECT account_id,blob_id
	FROM node_attachment_blobs
	WHERE state='deleting' AND delete_after<=$1
	ORDER BY reconcile_attempted_at NULLS FIRST,delete_after,account_id,blob_id
	LIMIT $2 FOR UPDATE SKIP LOCKED
), inspected AS (
	UPDATE node_attachment_blobs AS blob
	SET reconcile_attempted_at=clock_timestamp()
	FROM candidates
	WHERE blob.account_id=candidates.account_id AND blob.blob_id=candidates.blob_id
	RETURNING blob.account_id,blob.blob_id,blob.plaintext_size,blob.ciphertext_size,blob.backend_kind,blob.backend_version,
		blob.delete_after,blob.hard_deadline
)
SELECT account_id,blob_id,plaintext_size,ciphertext_size,backend_kind,backend_version,delete_after,hard_deadline
FROM inspected
ORDER BY delete_after,account_id,blob_id`

// NewPostgresRepository is the production-only assembly point for the one
// attachment policy module. It accepts the existing node pool and four-method
// SecretStore, never raw SQL access or master-key bytes. Main reaches it only
// through the node-postgres repository under the Runtime advisory lock. The
// ledger keeps context.WithoutCancel(ctx) as the base of its cleanup work, so
// that work keeps ctx's tenant.
func NewPostgresRepository(ctx context.Context, pool tenantdb.DB, store secrets.SecretStore, source PartSource, blobs BlobStore, quotaBytes uint64) (*Repository, error) {
	ledger, err := newPostgresAttachmentLedger(ctx, pool, quotaBytes, nil)
	if err != nil {
		return nil, err
	}
	roots, err := newSecretAttachmentRootProvider(store, nil)
	if err != nil {
		return nil, err
	}
	return newAttachmentRepository(repositoryDependencies{ledger: ledger, source: source, blobs: blobs, roots: roots})
}

func newPostgresAttachmentLedger(ctx context.Context, pool tenantdb.DB, quotaBytes uint64, entropy io.Reader) (*postgresAttachmentLedger, error) {
	if ctx == nil || pool == nil || quotaBytes < 100<<20 || quotaBytes > math.MaxInt64 {
		return nil, ErrInvalid
	}
	if entropy == nil {
		entropy = rand.Reader
	}
	return &postgresAttachmentLedger{pool: pool, base: context.WithoutCancel(ctx), quotaBytes: quotaBytes, entropy: entropy, now: func() time.Time { return time.Now().UTC() }}, nil
}

// restoreCandidate captures the database half of one quarantined candidate in
// a single bounded, read-only repeatable-read snapshot. The process advisory
// lock fences production writers; repeatable read keeps all rows below from
// one database image while exact backend authentication happens afterwards.
func (l *postgresAttachmentLedger) restoreCandidate(ctx context.Context, account identity.AccountID, limit uint64) (result restoreCandidate, resultErr error) {
	if err := ctx.Err(); err != nil {
		return restoreCandidate{}, err
	}
	if account.IsZero() || limit == 0 || limit > attachmentRestoreMaximumRecords {
		return restoreCandidate{}, ErrInvalid
	}
	tx, err := l.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return restoreCandidate{}, sanitizeAttachmentDependency(ErrUnavailable, "restore-begin", err)
	}
	defer func() {
		if resultErr != nil {
			_ = tx.Rollback(ctx)
		}
	}()
	result.configuredLimit = l.quotaBytes
	var quotaLimit, used, reserved int64
	err = tx.QueryRow(ctx, `SELECT limit_bytes,used_bytes,reserved_bytes
		FROM node_attachment_quota WHERE account_id=$1`, account.String()).Scan(&quotaLimit, &used, &reserved)
	if errors.Is(err, pgx.ErrNoRows) {
		return restoreCandidate{}, ErrConflict
	}
	if err != nil {
		return restoreCandidate{}, sanitizePostgresAttachmentError(err)
	}
	if quotaLimit < 0 || used < 0 || reserved < 0 || used > quotaLimit || reserved > quotaLimit-used {
		return restoreCandidate{}, ErrCorrupt
	}
	result.limit, result.used, result.reserved = uint64(quotaLimit), uint64(used), uint64(reserved)

	type blobFact struct {
		state string
		value storedBlob
	}
	blobs := make(map[BlobKey]blobFact)
	availableReferences := make(map[BlobKey]uint64)
	var snapshotBytes uint64
	rows, err := tx.Query(ctx, `SELECT blob_id,state,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,
		format,chunk_size,object_id,nonce_prefix,canonical_wrap_nonce,canonical_wrapped_data_key,
		backend_kind,COALESCE(backend_version,''),delete_after
		FROM node_attachment_blobs WHERE account_id=$1 ORDER BY blob_id LIMIT $2`, account.String(), int64(limit+1))
	if err != nil {
		return restoreCandidate{}, sanitizePostgresAttachmentError(err)
	}
	for rows.Next() {
		if uint64(len(blobs)) >= limit {
			rows.Close()
			return restoreCandidate{}, ErrConflict
		}
		var blobBytes, plaintextDigest, ciphertextDigest, objectID, noncePrefix, canonicalNonce, canonicalWrapped []byte
		var state, backend, version string
		var plaintextSize, ciphertextSize int64
		var format, chunkSize int32
		var deleteAfter *time.Time
		if err := rows.Scan(&blobBytes, &state, &plaintextDigest, &plaintextSize, &ciphertextDigest, &ciphertextSize,
			&format, &chunkSize, &objectID, &noncePrefix, &canonicalNonce, &canonicalWrapped,
			&backend, &version, &deleteAfter); err != nil {
			rows.Close()
			return restoreCandidate{}, sanitizePostgresAttachmentError(err)
		}
		if !consumeRestoreSnapshotBytes(&snapshotBytes, uint64(256+len(state)+len(version)+len(blobBytes)+len(plaintextDigest)+len(ciphertextDigest)+len(objectID)+len(noncePrefix)+len(canonicalNonce)+len(canonicalWrapped))) ||
			len(blobBytes) != 32 || len(plaintextDigest) != 32 || len(ciphertextDigest) != 32 || len(objectID) != 32 || len(noncePrefix) != 4 ||
			len(canonicalNonce) != 12 || len(canonicalWrapped) != wrappedKeySize || plaintextSize < 0 || ciphertextSize < 0 ||
			format != int32(attachmentFormat) || chunkSize != int32(attachmentChunkSize) {
			rows.Close()
			return restoreCandidate{}, ErrCorrupt
		}
		var value storedBlob
		copy(value.blob.bytes[:], blobBytes)
		copy(value.envelope.plaintextDigest[:], plaintextDigest)
		copy(value.envelope.ciphertextDigest[:], ciphertextDigest)
		copy(value.envelope.objectID[:], objectID)
		copy(value.envelope.noncePrefix[:], noncePrefix)
		copy(value.canonical.nonce[:], canonicalNonce)
		copy(value.canonical.ciphertext[:], canonicalWrapped)
		value.envelope.plaintextSize = uint64(plaintextSize)
		value.envelope.ciphertextSize = uint64(ciphertextSize)
		object, objectErr := newStoredObject(value.blob, version, uint64(ciphertextSize))
		if objectErr != nil || !value.envelope.valid() {
			rows.Close()
			return restoreCandidate{}, ErrCorrupt
		}
		value.object = object
		if _, duplicate := blobs[value.blob]; duplicate {
			rows.Close()
			return restoreCandidate{}, ErrCorrupt
		}
		blobs[value.blob] = blobFact{state: state, value: value}
		switch state {
		case "available":
			if !validStoredBackend(backend, object) {
				rows.Close()
				return restoreCandidate{}, ErrCorrupt
			}
			result.blobs = append(result.blobs, verificationJob{account: account, value: value})
			fallthrough
		case "deleting", "corrupt", "cleanup_required":
			if value.envelope.plaintextSize > ^uint64(0)-result.calculatedUsed {
				rows.Close()
				return restoreCandidate{}, ErrCorrupt
			}
			result.calculatedUsed += value.envelope.plaintextSize
			if state != "available" {
				result.unstableStates++
				if state == "corrupt" {
					result.corruptStates++
				}
			}
		case "publishing":
			result.unstableStates++
		default:
			rows.Close()
			return restoreCandidate{}, ErrCorrupt
		}
		if (state == "deleting" || state == "cleanup_required") && deleteAfter != nil && !deleteAfter.After(l.now().UTC()) {
			result.dueDeletes++
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return restoreCandidate{}, sanitizePostgresAttachmentError(err)
	}
	rows.Close()

	rows, err = tx.Query(ctx, `SELECT binding.logical_mailbox,binding.message_id,binding.part_id,binding.descriptor_generation,
		binding.state,binding.blob_id,binding.ref_wrap_nonce,binding.ref_wrapped_data_key,binding.reserved_bytes,
		attachment.descriptor_generation,attachment.hydrated,attachment.content_digest,attachment.actual_size,attachment.blob_id
		FROM node_attachment_bindings AS binding
		LEFT JOIN node_attachments AS attachment ON attachment.account_id=binding.account_id
			AND attachment.message_id=binding.message_id AND attachment.part_id=binding.part_id
		WHERE binding.account_id=$1 ORDER BY binding.logical_mailbox,binding.message_id,binding.part_id LIMIT $2`, account.String(), int64(limit+1))
	if err != nil {
		return restoreCandidate{}, sanitizePostgresAttachmentError(err)
	}
	bindingCount := uint64(0)
	for rows.Next() {
		if bindingCount >= limit {
			rows.Close()
			return restoreCandidate{}, ErrConflict
		}
		bindingCount++
		var mailbox, blobBytes, referenceNonce, referenceWrapped, descriptorDigest, descriptorBlob []byte
		var message, part, state string
		var generation, reservedBytes int64
		var descriptorGeneration, descriptorSize *int64
		var hydrated *bool
		if err := rows.Scan(&mailbox, &message, &part, &generation, &state, &blobBytes, &referenceNonce, &referenceWrapped, &reservedBytes,
			&descriptorGeneration, &hydrated, &descriptorDigest, &descriptorSize, &descriptorBlob); err != nil {
			rows.Close()
			return restoreCandidate{}, sanitizePostgresAttachmentError(err)
		}
		if !consumeRestoreSnapshotBytes(&snapshotBytes, uint64(384+len(mailbox)+len(message)+len(part)+len(state)+len(blobBytes)+len(referenceNonce)+len(referenceWrapped)+len(descriptorDigest)+len(descriptorBlob))) ||
			generation < 1 || reservedBytes < 0 || descriptorGeneration == nil || *descriptorGeneration != generation || hydrated == nil {
			rows.Close()
			return restoreCandidate{}, ErrCorrupt
		}
		mailboxID, mailboxErr := identity.NewLogicalMailboxID(mailbox)
		ref, refErr := NewAttachmentRef(account, mailboxID, mail.MessageID(message), part)
		if mailboxErr != nil || refErr != nil || uint64(reservedBytes) > ^uint64(0)-result.calculatedReserved {
			rows.Close()
			return restoreCandidate{}, ErrCorrupt
		}
		result.calculatedReserved += uint64(reservedBytes)
		switch AttachmentState(state) {
		case AttachmentRemote:
			if reservedBytes != 0 || len(blobBytes)+len(referenceNonce)+len(referenceWrapped) != 0 {
				rows.Close()
				return restoreCandidate{}, ErrCorrupt
			}
		case AttachmentAvailable:
			if reservedBytes != 0 || len(blobBytes) != 32 || len(referenceNonce) != 12 || len(referenceWrapped) != wrappedKeySize ||
				!*hydrated || descriptorSize == nil || len(descriptorDigest) != 32 || len(descriptorBlob) != 32 {
				rows.Close()
				return restoreCandidate{}, ErrCorrupt
			}
			var blob BlobKey
			copy(blob.bytes[:], blobBytes)
			fact, found := blobs[blob]
			if !found || fact.state != "available" || uint64(*descriptorSize) != fact.value.envelope.plaintextSize ||
				!constantTimeEqual(descriptorDigest, fact.value.envelope.plaintextDigest[:]) || !constantTimeEqual(descriptorBlob, blobBytes) {
				rows.Close()
				return restoreCandidate{}, ErrCorrupt
			}
			var reference referenceWrapper
			copy(reference.nonce[:], referenceNonce)
			copy(reference.ciphertext[:], referenceWrapped)
			result.bindings = append(result.bindings, restoreBinding{ref: ref, generation: uint64(generation), blob: blob, reference: reference, envelope: fact.value.envelope})
			availableReferences[blob]++
		case AttachmentHydrating, AttachmentCorrupt:
			result.unstableStates++
			if AttachmentState(state) == AttachmentCorrupt {
				result.corruptStates++
			}
		default:
			rows.Close()
			return restoreCandidate{}, ErrCorrupt
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return restoreCandidate{}, sanitizePostgresAttachmentError(err)
	}
	rows.Close()
	for blob, fact := range blobs {
		if fact.state == "available" && availableReferences[blob] == 0 {
			return restoreCandidate{}, ErrCorrupt
		}
	}
	var publishingCleanup, orphanCleanup int64
	if err := tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM node_attachment_publishing_cleanup WHERE account_id=$1),
		(SELECT count(*) FROM node_attachment_orphan_cleanup)`, account.String()).Scan(&publishingCleanup, &orphanCleanup); err != nil {
		return restoreCandidate{}, sanitizePostgresAttachmentError(err)
	}
	if publishingCleanup < 0 || orphanCleanup < 0 {
		return restoreCandidate{}, ErrCorrupt
	}
	result.unstableStates += uint64(publishingCleanup) + uint64(orphanCleanup)
	if err := tx.Commit(ctx); err != nil {
		return restoreCandidate{}, sanitizePostgresAttachmentError(err)
	}
	return result, nil
}

func consumeRestoreSnapshotBytes(total *uint64, amount uint64) bool {
	if total == nil || amount > attachmentRestoreMaximumSnapshotBytes-*total {
		return false
	}
	*total += amount
	return true
}

// secretAttachmentRootProvider creates a root only through the accepted four
// operation SecretStore. The candidate is wiped after Put and the read-back
// must match; no raw master key or secret revision enters attachment code.
type secretAttachmentRootProvider struct {
	store   secrets.SecretStore
	entropy io.Reader
}

func newSecretAttachmentRootProvider(store secrets.SecretStore, entropy io.Reader) (*secretAttachmentRootProvider, error) {
	if store == nil {
		return nil, ErrUnavailable
	}
	if entropy == nil {
		entropy = rand.Reader
	}
	return &secretAttachmentRootProvider{store: store, entropy: entropy}, nil
}

func (p *secretAttachmentRootProvider) rootFor(ctx context.Context, account identity.AccountID) (attachmentRoots, error) {
	if err := ctx.Err(); err != nil {
		return attachmentRoots{}, err
	}
	locator, err := p.getOrCreate(ctx, account, secrets.SecretKindAttachmentBlobLocatorKey, 0)
	if err != nil {
		return attachmentRoots{}, err
	}
	defer wipeBytes(locator)
	wrap, err := p.getOrCreate(ctx, account, secrets.SecretKindAttachmentBlobWrapRoot, 1)
	if err != nil {
		return attachmentRoots{}, err
	}
	defer wipeBytes(wrap)
	if len(locator) != 32 {
		return attachmentRoots{}, ErrCorrupt
	}
	var roots attachmentRoots
	copy(roots.locator[:], locator)
	if err := parseWrapRoots(wrap, &roots); err != nil {
		roots.wipe()
		return attachmentRoots{}, err
	}
	return roots, nil
}

// getOrCreate reads kind's secret, creating it first when missing: 32 random
// bytes, prefixed by u64be(generation) when generation is not 0 (the wrap
// root's first generation). The read-back of a created value must match it.
func (p *secretAttachmentRootProvider) getOrCreate(ctx context.Context, account identity.AccountID, kind secrets.SecretKind, generation uint64) ([]byte, error) {
	ref, err := secrets.NewAccountSecretRef(account, kind)
	if err != nil {
		return nil, ErrUnavailable
	}
	value, err := p.store.Get(ctx, ref)
	if err == nil {
		return value, nil
	}
	if !errors.Is(err, secrets.ErrNotFound) {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "root-get", err)
	}
	candidate := make([]byte, 0, 40)
	if generation != 0 {
		candidate = appendU64(candidate, generation)
	}
	candidate = append(candidate, make([]byte, 32)...)
	defer wipeBytes(candidate)
	if _, entropyErr := io.ReadFull(p.entropy, candidate[len(candidate)-32:]); entropyErr != nil {
		return nil, ErrUnavailable
	}
	putErr := p.store.Put(ctx, ref, candidate)
	if putErr != nil && !errors.Is(putErr, secrets.ErrConflict) {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "root-put", putErr)
	}
	value, err = p.store.Get(ctx, ref)
	if err != nil {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "root-get", err)
	}
	if !constantTimeEqual(value, candidate) {
		wipeBytes(value)
		return nil, ErrCorrupt
	}
	return value, nil
}

// mintWrapGeneration makes a new wrap-root generation current, keeping the
// old one as previous, and returns the roots. A wrap root that already has a
// previous generation (a rotation not yet finished) is returned as it is.
func (p *secretAttachmentRootProvider) mintWrapGeneration(ctx context.Context, account identity.AccountID) (attachmentRoots, error) {
	return p.updateWrapRoot(ctx, account, func(roots *attachmentRoots) (bool, error) {
		if roots.previous.generation != 0 {
			return false, nil
		}
		if roots.current.generation == math.MaxUint64 {
			return false, ErrConflict
		}
		next := wrapRoot{generation: roots.current.generation + 1}
		if _, err := io.ReadFull(p.entropy, next.key[:]); err != nil {
			return false, ErrUnavailable
		}
		roots.previous, roots.current = roots.current, next
		return true, nil
	})
}

// dropWrapGeneration removes the previous wrap-root generation, which must be
// previous. Without one it returns the roots unchanged.
func (p *secretAttachmentRootProvider) dropWrapGeneration(ctx context.Context, account identity.AccountID, previous uint64) (attachmentRoots, error) {
	return p.updateWrapRoot(ctx, account, func(roots *attachmentRoots) (bool, error) {
		switch roots.previous.generation {
		case 0:
			return false, nil
		case previous:
			wipeBytes(roots.previous.key[:])
			roots.previous = wrapRoot{}
			return true, nil
		}
		return false, ErrConflict
	})
}

// updateWrapRoot applies change to the stored wrap root with a
// compare-and-swap on its revision, and returns the roots as stored.
func (p *secretAttachmentRootProvider) updateWrapRoot(ctx context.Context, account identity.AccountID, change func(*attachmentRoots) (bool, error)) (attachmentRoots, error) {
	revisioned, ok := p.store.(secrets.RevisionedSecretStore)
	if !ok {
		return attachmentRoots{}, ErrUnavailable
	}
	roots, err := p.rootFor(ctx, account)
	if err != nil {
		return attachmentRoots{}, err
	}
	ref, err := secrets.NewAccountSecretRef(account, secrets.SecretKindAttachmentBlobWrapRoot)
	if err != nil {
		roots.wipe()
		return attachmentRoots{}, ErrUnavailable
	}
	value, revision, err := revisioned.GetRevision(ctx, ref)
	if err != nil {
		roots.wipe()
		return attachmentRoots{}, sanitizeAttachmentDependency(ErrUnavailable, "root-get", err)
	}
	stored := roots
	err = parseWrapRoots(value, &stored)
	wipeBytes(value)
	if err != nil {
		roots.wipe()
		return attachmentRoots{}, err
	}
	roots = stored
	changed, err := change(&roots)
	if err != nil || !changed {
		if err != nil {
			roots.wipe()
			return attachmentRoots{}, err
		}
		return roots, nil
	}
	encoded := encodeWrapRoots(roots)
	defer wipeBytes(encoded)
	if err := revisioned.PutIfRevision(ctx, ref, encoded, revision); err != nil {
		roots.wipe()
		if errors.Is(err, secrets.ErrConflict) {
			return attachmentRoots{}, ErrConflict
		}
		return attachmentRoots{}, sanitizeAttachmentDependency(ErrUnavailable, "root-put", err)
	}
	return roots, nil
}

// parseWrapRoots reads u64be(generation) ‖ key[32], optionally followed by
// the previous generation's, into roots.
func parseWrapRoots(value []byte, roots *attachmentRoots) error {
	if len(value) != 40 && len(value) != 80 {
		return ErrCorrupt
	}
	roots.current = wrapRoot{generation: binary.BigEndian.Uint64(value[:8])}
	copy(roots.current.key[:], value[8:40])
	roots.previous = wrapRoot{}
	if len(value) == 80 {
		roots.previous.generation = binary.BigEndian.Uint64(value[40:48])
		copy(roots.previous.key[:], value[48:80])
	}
	if roots.current.generation == 0 || (len(value) == 80 && (roots.previous.generation == 0 || roots.previous.generation >= roots.current.generation)) {
		return ErrCorrupt
	}
	return nil
}

func encodeWrapRoots(roots attachmentRoots) []byte {
	out := make([]byte, 0, 80)
	out = appendU64(out, roots.current.generation)
	out = append(out, roots.current.key[:]...)
	if roots.previous.generation != 0 {
		out = appendU64(out, roots.previous.generation)
		out = append(out, roots.previous.key[:]...)
	}
	return out
}

// validateCanonicalIdentity keeps the account-wide descriptor fact coherent
// across its logical-mailbox authorization bindings. The individual bindings
// still receive independent wrappers; they may not publish different bytes for
// the same canonical message part.
func (l *postgresAttachmentLedger) validateCanonicalIdentity(ctx context.Context, ref AttachmentRef, digest [32]byte, size uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ref.validate() != nil {
		return ErrInvalid
	}
	var existingDigest []byte
	var existingSize int64
	err := l.pool.QueryRow(ctx, `SELECT content_digest,actual_size FROM node_attachments
		WHERE account_id=$1 AND message_id=$2 AND part_id=$3 AND hydrated=true`, ref.account.String(), string(ref.messageID), ref.partPath).Scan(&existingDigest, &existingSize)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return sanitizePostgresAttachmentError(err)
	}
	if existingSize < 0 || uint64(existingSize) != size || len(existingDigest) != len(digest) || !constantTimeEqual(existingDigest, digest[:]) {
		return ErrConflict
	}
	return nil
}

func (l *postgresAttachmentLedger) claim(ctx context.Context, ref AttachmentRef, now time.Time) (hydrationClaim, error) {
	if err := ctx.Err(); err != nil {
		return hydrationClaim{}, err
	}
	if ref.validate() != nil || now.IsZero() {
		return hydrationClaim{}, ErrInvalid
	}
	now = now.UTC()
	var result hydrationClaim
	err := l.transact(ctx, func(tx pgx.Tx) error {
		if err := l.requireMessageAggregate(ctx, tx, ref, 0, false); err != nil {
			return err
		}
		descriptor, err := l.lockDescriptor(ctx, tx, ref)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		captured, err := l.capturePartSource(ctx, tx, ref)
		if err != nil {
			return err
		}
		binding, err := l.lockBinding(ctx, tx, ref)
		if err != nil {
			return err
		}
		if binding.state == AttachmentAvailable {
			if binding.generation != descriptor.generation || !descriptor.hydrated {
				return ErrCorrupt
			}
			result = hydrationClaim{available: true, generation: descriptor.generation, info: newAttachmentInfo(AttachmentAvailable, descriptor.actualSize, true)}
			return nil
		}
		if binding.state == AttachmentCorrupt {
			return ErrCorrupt
		}
		if binding.exists && binding.state == AttachmentHydrating && binding.generation != descriptor.generation {
			// A descriptor replay must not let an old claimant publish bytes under
			// a new generation. The projection owner performs the explicit reset;
			// attachment code only fails the stale claimant closed.
			return ErrConflict
		}
		if binding.state == AttachmentHydrating && !now.After(binding.leaseUntil) {
			return ErrConflict
		}
		if binding.state == AttachmentHydrating {
			if binding.reserved != maxAttachmentBytes || len(binding.token) != len(claimToken{}.bytes) || binding.leaseUntil.IsZero() {
				return ErrCorrupt
			}
		} else if err := l.reserve(ctx, tx, ref.account); err != nil {
			return err
		}
		token, err := l.randomClaimToken()
		if err != nil {
			return err
		}
		lease := now.Add(attachmentClaimLease)
		deadline := now.Add(attachmentDeadline)
		if binding.exists {
			if binding.state == AttachmentHydrating {
				// The expired reservation is retained and transferred in place.
				tag, updateErr := tx.Exec(ctx, `UPDATE node_attachment_bindings
					SET state='hydrating',claim_token=$5,claim_started_at=$6,lease_expires_at=$7,reserved_bytes=$8,stage_id=NULL,
						captured_provider_mailbox_id=$9,captured_provider_epoch=$10,captured_provider_raw_id=$11,captured_projection_revision=$12,updated_at=clock_timestamp()
					WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
						AND state='hydrating' AND claim_token=$13 AND lease_expires_at=$14`,
					ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:], now, lease, int64(maxAttachmentBytes), captured.providerMailbox, int64(captured.epoch), captured.rawID, int64(captured.revision), binding.token, binding.leaseUntil)
				if updateErr != nil {
					return updateErr
				}
				if tag.RowsAffected() != 1 {
					return ErrConflict
				}
			} else {
				tag, updateErr := tx.Exec(ctx, `UPDATE node_attachment_bindings
					SET descriptor_generation=$5,state='hydrating',blob_id=NULL,ref_wrap_nonce=NULL,ref_wrapped_data_key=NULL,
					claim_token=$6,claim_started_at=$7,lease_expires_at=$8,reserved_bytes=$9,stage_id=NULL,
					captured_provider_mailbox_id=$10,captured_provider_epoch=$11,captured_provider_raw_id=$12,captured_projection_revision=$13,updated_at=clock_timestamp()
					WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
						AND state='remote' AND descriptor_generation=$14`,
					ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, int64(descriptor.generation), token.bytes[:], now, lease, int64(maxAttachmentBytes), captured.providerMailbox, int64(captured.epoch), captured.rawID, int64(captured.revision), int64(binding.generation))
				if updateErr != nil {
					return updateErr
				}
				if tag.RowsAffected() != 1 {
					return ErrConflict
				}
			}
		} else if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_bindings(
			account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,claim_token,claim_started_at,lease_expires_at,reserved_bytes,
			captured_provider_mailbox_id,captured_provider_epoch,captured_provider_raw_id,captured_projection_revision
		) VALUES($1,$2,$3,$4,$5,'hydrating',$6,$7,$8,$9,$10,$11,$12,$13)`,
			ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, int64(descriptor.generation), token.bytes[:], now, lease, int64(maxAttachmentBytes), captured.providerMailbox, int64(captured.epoch), captured.rawID, int64(captured.revision)); err != nil {
			return err
		}
		result = hydrationClaim{token: token, generation: descriptor.generation, reserved: maxAttachmentBytes, leaseUntil: lease, deadline: deadline, request: captured.request, descriptor: descriptor.part}
		return nil
	})
	if err != nil {
		return hydrationClaim{}, err
	}
	return result, nil
}

func (l *postgresAttachmentLedger) status(ctx context.Context, ref AttachmentRef) (AttachmentInfo, time.Time, error) {
	if err := ctx.Err(); err != nil {
		return AttachmentInfo{}, time.Time{}, err
	}
	if ref.validate() != nil {
		return AttachmentInfo{}, time.Time{}, ErrInvalid
	}
	var state string
	var size *int64
	var lease *time.Time
	err := l.pool.QueryRow(ctx, `SELECT binding.state,attachment.actual_size,binding.lease_expires_at
		FROM node_attachment_bindings AS binding
		JOIN node_attachments AS attachment ON attachment.account_id=binding.account_id AND attachment.message_id=binding.message_id AND attachment.part_id=binding.part_id
		WHERE binding.account_id=$1 AND binding.logical_mailbox=$2 AND binding.message_id=$3 AND binding.part_id=$4`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath).Scan(&state, &size, &lease)
	if errors.Is(err, pgx.ErrNoRows) {
		return AttachmentInfo{}, time.Time{}, ErrNotFound
	}
	if err != nil {
		return AttachmentInfo{}, time.Time{}, sanitizeAttachmentDependency(ErrUnavailable, "ledger-status", err)
	}
	switch AttachmentState(state) {
	case AttachmentRemote:
		return newAttachmentInfo(AttachmentRemote, 0, false), time.Time{}, nil
	case AttachmentHydrating:
		if lease == nil {
			return AttachmentInfo{}, time.Time{}, ErrCorrupt
		}
		return newAttachmentInfo(AttachmentHydrating, 0, false), *lease, nil
	case AttachmentAvailable:
		if size == nil || *size < 0 {
			return AttachmentInfo{}, time.Time{}, ErrCorrupt
		}
		return newAttachmentInfo(AttachmentAvailable, uint64(*size), true), time.Time{}, nil
	case AttachmentCorrupt:
		return newAttachmentInfo(AttachmentCorrupt, 0, false), time.Time{}, ErrCorrupt
	default:
		return AttachmentInfo{}, time.Time{}, ErrCorrupt
	}
}

func (l *postgresAttachmentLedger) renew(ctx context.Context, ref AttachmentRef, token claimToken, now time.Time) (time.Time, error) {
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	if ref.validate() != nil || token == (claimToken{}) || now.IsZero() {
		return time.Time{}, ErrInvalid
	}
	now = now.UTC()
	lease := now.Add(attachmentClaimLease)
	tag, err := l.pool.Exec(ctx, `UPDATE node_attachment_bindings SET lease_expires_at=$6,updated_at=clock_timestamp()
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
			AND state='hydrating' AND claim_token=$5 AND lease_expires_at>$7`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:], lease, now)
	if err != nil {
		return time.Time{}, sanitizeAttachmentDependency(ErrUnavailable, "lease-renew", err)
	}
	if tag.RowsAffected() != 1 {
		return time.Time{}, ErrConflict
	}
	return lease, nil
}

func (l *postgresAttachmentLedger) release(ref AttachmentRef, token claimToken) error {
	if ref.validate() != nil || token == (claimToken{}) {
		return ErrInvalid
	}
	return l.transact(l.base, func(tx pgx.Tx) error {
		var reserved int64
		var stage []byte
		err := tx.QueryRow(l.base, `SELECT reserved_bytes,stage_id FROM node_attachment_bindings
			WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4 AND state='hydrating' AND claim_token=$5 FOR UPDATE`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:]).Scan(&reserved, &stage)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil || reserved != int64(maxAttachmentBytes) {
			return ErrCorrupt
		}
		if len(stage) > 0 {
			var publishing bool
			if err := tx.QueryRow(l.base, `SELECT EXISTS(
				SELECT 1 FROM node_attachment_blobs WHERE account_id=$1 AND state='publishing' AND stage_id=$2
			)`, ref.account.String(), stage).Scan(&publishing); err != nil {
				return sanitizePostgresAttachmentError(err)
			}
			if publishing {
				return ErrConflict
			}
		}
		quota, err := tx.Exec(l.base, `UPDATE node_attachment_quota
			SET reserved_bytes=reserved_bytes-$2,updated_at=clock_timestamp()
			WHERE account_id=$1 AND reserved_bytes >= $2`, ref.account.String(), reserved)
		if err != nil {
			return err
		}
		if quota.RowsAffected() != 1 {
			return ErrCorrupt
		}
		tag, err := tx.Exec(l.base, `UPDATE node_attachment_bindings SET state='remote',claim_token=NULL,lease_expires_at=NULL,reserved_bytes=0,stage_id=NULL,
			claim_started_at=NULL,
			captured_provider_mailbox_id=NULL,captured_provider_epoch=NULL,captured_provider_raw_id=NULL,captured_projection_revision=NULL,updated_at=clock_timestamp()
			WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4 AND state='hydrating' AND claim_token=$5`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
		return nil
	})
}

func (l *postgresAttachmentLedger) attachStage(ref AttachmentRef, token claimToken, stage StageID) error {
	if ref.validate() != nil || token == (claimToken{}) || stage == (StageID{}) {
		return ErrInvalid
	}
	return l.transact(l.base, func(tx pgx.Tx) error {
		tag, err := tx.Exec(l.base, `UPDATE node_attachment_bindings SET stage_id=$6,updated_at=clock_timestamp()
			WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
				AND state='hydrating' AND claim_token=$5 AND stage_id IS NULL`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:], stage.bytes[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
		return nil
	})
}

func (l *postgresAttachmentLedger) publish(ref AttachmentRef, token claimToken, value publication) error {
	backend, knownBackend := value.backend.databaseValue()
	if ref.validate() != nil || token == (claimToken{}) || !knownBackend || !validPublishingIntent(value) {
		return ErrInvalid
	}
	var version any = value.object.version
	if value.backend == attachmentBackendS3 {
		// The S3 version is not available until the create-only Commit response.
		version = nil
	}
	publishedAt := l.now().UTC()
	return l.transact(l.base, func(tx pgx.Tx) error {
		var generation int64
		var reserved int64
		var claimStarted, lease *time.Time
		err := tx.QueryRow(l.base, `SELECT descriptor_generation,reserved_bytes,claim_started_at,lease_expires_at
			FROM node_attachment_bindings
			WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
				AND state='hydrating' AND claim_token=$5 AND stage_id=$6 AND lease_expires_at>$7 FOR UPDATE`,
			ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:], value.stage.bytes[:], publishedAt).Scan(&generation, &reserved, &claimStarted, &lease)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if generation < 1 || reserved != int64(maxAttachmentBytes) || claimStarted == nil || lease == nil {
			return ErrCorrupt
		}
		hardDeadline := claimStarted.UTC().Add(attachmentPublishingHard)
		if !publishedAt.Before(hardDeadline) {
			return ErrConflict
		}
		publishingLease := publishedAt.Add(attachmentPublishingLease)
		if publishingLease.After(hardDeadline) {
			publishingLease = hardDeadline
		}
		tag, err := tx.Exec(l.base, `INSERT INTO node_attachment_blobs(
			account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
			canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,backend_receipt_recorded,stage_id,state,publish_token,lease_expires_at,hard_deadline
		) VALUES($1,$2,$3,$4,$5,$6,1,1048576,$7,$8,$9,$10,$11,$12,false,$13,'publishing',$14,$15,$16)`,
			ref.account.String(), value.blob.bytes[:], value.envelope.plaintextDigest[:], int64(value.envelope.plaintextSize), value.envelope.ciphertextDigest[:], int64(value.envelope.ciphertextSize), value.envelope.objectID[:], value.envelope.noncePrefix[:], value.canonical.nonce[:], value.canonical.ciphertext[:], backend, version, value.stage.bytes[:], value.publishToken[:], publishingLease, hardDeadline)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
		binding, err := tx.Exec(l.base, `UPDATE node_attachment_bindings
			SET publishing_ref_wrap_nonce=$6,publishing_ref_wrapped_data_key=$7,updated_at=clock_timestamp()
			WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
				AND state='hydrating' AND claim_token=$5 AND stage_id=$8
				AND publishing_ref_wrap_nonce IS NULL AND publishing_ref_wrapped_data_key IS NULL`,
			ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:], value.reference.nonce[:], value.reference.ciphertext[:], value.stage.bytes[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if binding.RowsAffected() != 1 {
			return ErrConflict
		}
		return nil
	})
}

func (l *postgresAttachmentLedger) recordPublished(ref AttachmentRef, token claimToken, value publication) error {
	return l.recordPublishedContext(l.base, ref, token, value)
}

func (l *postgresAttachmentLedger) recordPublishedContext(ctx context.Context, ref AttachmentRef, token claimToken, value publication) error {
	backend, knownBackend := value.backend.databaseValue()
	if ref.validate() != nil || token == (claimToken{}) || !knownBackend || !validPublishedObject(value) {
		return ErrInvalid
	}
	return l.transact(ctx, func(tx pgx.Tx) error {
		// The pre-commit record has an empty filesystem version or a NULL S3
		// version. Only this token/stage holder may attach the exact receipt.
		tag, err := tx.Exec(ctx, `UPDATE node_attachment_blobs
			SET backend_version=$7,backend_receipt_recorded=true,updated_at=clock_timestamp()
			WHERE account_id=$1 AND blob_id=$2 AND state='publishing' AND stage_id=$3
				AND publish_token=$4 AND backend_kind=$5 AND ciphertext_size=$6
				AND ((backend_kind='filesystem' AND backend_version='')
					OR (backend_kind='s3' AND (backend_version IS NULL OR backend_version=$7)))`,
			ref.account.String(), value.blob.bytes[:], value.stage.bytes[:], value.publishToken[:], backend, int64(value.object.ciphertextSize), value.object.version)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
		return nil
	})
}

func (l *postgresAttachmentLedger) available(ref AttachmentRef, token claimToken, value publication) error {
	backend, knownBackend := value.backend.databaseValue()
	if ref.validate() != nil || token == (claimToken{}) || !knownBackend || !validPublishedObject(value) {
		return ErrInvalid
	}
	return l.transact(l.base, func(tx pgx.Tx) error {
		if err := l.requireMessageAggregate(l.base, tx, ref, value.envelope.plaintextSize, true); err != nil {
			return err
		}
		var generation int64
		var stage, publishingReferenceNonce, publishingReferenceWrapped []byte
		err := tx.QueryRow(l.base, `SELECT binding.descriptor_generation,binding.stage_id,binding.publishing_ref_wrap_nonce,binding.publishing_ref_wrapped_data_key
			FROM node_attachment_bindings AS binding
			WHERE binding.account_id=$1 AND binding.logical_mailbox=$2 AND binding.message_id=$3 AND binding.part_id=$4
			AND binding.state='hydrating' AND binding.claim_token=$5 FOR UPDATE`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:]).Scan(&generation, &stage, &publishingReferenceNonce, &publishingReferenceWrapped)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if intentErr := validateAvailablePublishingIntent(generation, stage, publishingReferenceNonce, publishingReferenceWrapped, value); intentErr != nil {
			return intentErr
		}
		var plaintextSize, ciphertextSize int64
		var plaintextDigest, ciphertextDigest, objectID, noncePrefix, canonicalNonce, canonicalWrapped []byte
		var backendKind, backendVersion string
		// Lock the exact candidate identified by account-keyed BlobID, stage,
		// random publish token, and exact backend version. A matching stage alone
		// is insufficient after a lost response or a stale claimant races.
		err = tx.QueryRow(l.base, `SELECT plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,object_id,nonce_prefix,
			canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version
			FROM node_attachment_blobs
			WHERE account_id=$1 AND blob_id=$2 AND state='publishing' AND backend_receipt_recorded AND stage_id=$3
				AND publish_token=$4 AND ciphertext_size=$5 AND backend_version=$6 FOR UPDATE`,
			ref.account.String(), value.blob.bytes[:], stage, value.publishToken[:], int64(value.object.ciphertextSize), value.object.version).Scan(
			&plaintextDigest, &plaintextSize, &ciphertextDigest, &ciphertextSize, &objectID, &noncePrefix, &canonicalNonce, &canonicalWrapped, &backendKind, &backendVersion)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if plaintextSize < 0 || ciphertextSize < 0 ||
			!constantTimeEqual(plaintextDigest, value.envelope.plaintextDigest[:]) || uint64(plaintextSize) != value.envelope.plaintextSize ||
			!constantTimeEqual(ciphertextDigest, value.envelope.ciphertextDigest[:]) || uint64(ciphertextSize) != value.envelope.ciphertextSize ||
			!constantTimeEqual(objectID, value.envelope.objectID[:]) || !constantTimeEqual(noncePrefix, value.envelope.noncePrefix[:]) || !constantTimeEqual(canonicalNonce, value.canonical.nonce[:]) ||
			!constantTimeEqual(canonicalWrapped, value.canonical.ciphertext[:]) || backendKind != backend || backendVersion != value.object.version {
			return ErrCorrupt
		}
		aggregate, err := tx.Exec(l.base, `UPDATE node_attachments
			SET hydrated=true,content_digest=$5,actual_size=$6,blob_id=$7
			WHERE account_id=$1 AND message_id=$2 AND part_id=$3 AND descriptor_generation=$4
				AND (NOT hydrated OR (content_digest=$5 AND actual_size=$6 AND blob_id=$7))`,
			ref.account.String(), string(ref.messageID), ref.partPath, generation, plaintextDigest, plaintextSize, value.blob.bytes[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if aggregate.RowsAffected() != 1 {
			return ErrConflict
		}
		binding, err := tx.Exec(l.base, `UPDATE node_attachment_bindings SET state='available',blob_id=$6,ref_wrap_nonce=$7,ref_wrapped_data_key=$8,
			publishing_ref_wrap_nonce=NULL,publishing_ref_wrapped_data_key=NULL,claim_token=NULL,claim_started_at=NULL,lease_expires_at=NULL,reserved_bytes=0,stage_id=NULL,captured_provider_mailbox_id=NULL,captured_provider_epoch=NULL,captured_provider_raw_id=NULL,captured_projection_revision=NULL,updated_at=clock_timestamp()
			WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
			AND descriptor_generation=$9 AND state='hydrating' AND claim_token=$5 AND stage_id=$10`,
			ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:], value.blob.bytes[:], value.reference.nonce[:], value.reference.ciphertext[:], generation, stage)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if binding.RowsAffected() != 1 {
			return ErrConflict
		}
		blob, err := tx.Exec(l.base, `UPDATE node_attachment_blobs SET state='available',stage_id=NULL,publish_token=NULL,lease_expires_at=NULL,hard_deadline=NULL,updated_at=clock_timestamp()
			WHERE account_id=$1 AND blob_id=$2 AND state='publishing' AND stage_id=$3 AND publish_token=$4 AND backend_version=$5`,
			ref.account.String(), value.blob.bytes[:], stage, value.publishToken[:], value.object.version)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if blob.RowsAffected() != 1 {
			return ErrConflict
		}
		quota, err := tx.Exec(l.base, `UPDATE node_attachment_quota SET reserved_bytes=reserved_bytes-$2,used_bytes=used_bytes+$3,updated_at=clock_timestamp()
			WHERE account_id=$1 AND reserved_bytes >= $2 AND used_bytes+$3 <= limit_bytes`, ref.account.String(), int64(maxAttachmentBytes), plaintextSize)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if quota.RowsAffected() != 1 {
			return ErrConflict
		}
		return nil
	})
}

// validateAvailablePublishingIntent keeps the durable publish intent intact
// until the available transaction has fenced the exact stage and binding
// wrapper. The stage is intentionally nonzero here: clearing it happens only
// in the final binding/blob updates below, atomically with availability.
func validateAvailablePublishingIntent(generation int64, stage, publishingReferenceNonce, publishingReferenceWrapped []byte, value publication) error {
	if generation < 1 || len(stage) != len(value.stage.bytes) || len(publishingReferenceNonce) != len(value.reference.nonce) || len(publishingReferenceWrapped) != len(value.reference.ciphertext) || value.stage == (StageID{}) || value.object.key != value.blob || value.object.ciphertextSize != value.envelope.ciphertextSize || !value.envelope.valid() {
		return ErrCorrupt
	}
	if !constantTimeEqual(stage, value.stage.bytes[:]) || !constantTimeEqual(publishingReferenceNonce, value.reference.nonce[:]) || !constantTimeEqual(publishingReferenceWrapped, value.reference.ciphertext[:]) {
		return ErrConflict
	}
	return nil
}

func (l *postgresAttachmentLedger) availableBlob(ctx context.Context, ref AttachmentRef, token claimToken, blob BlobKey) (storedBlob, error) {
	if err := ctx.Err(); err != nil {
		return storedBlob{}, err
	}
	if ref.validate() != nil || token == (claimToken{}) || blob == (BlobKey{}) {
		return storedBlob{}, ErrInvalid
	}
	var result storedBlob
	var state string
	err := l.pool.QueryRow(ctx, `SELECT binding.state
		FROM node_attachment_bindings AS binding
		WHERE binding.account_id=$1 AND binding.logical_mailbox=$2 AND binding.message_id=$3 AND binding.part_id=$4
			AND binding.state='hydrating' AND binding.claim_token=$5`,
		ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:]).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return storedBlob{}, ErrConflict
	}
	if err != nil {
		return storedBlob{}, sanitizePostgresAttachmentError(err)
	}
	if state != string(AttachmentHydrating) {
		return storedBlob{}, ErrConflict
	}
	var plaintextSize, ciphertextSize int64
	var backendKind, version string
	var plaintextDigest, ciphertextDigest, objectID, noncePrefix, nonce, wrapped []byte
	err = l.pool.QueryRow(ctx, `SELECT plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,object_id,nonce_prefix,
		canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version
		FROM node_attachment_blobs
		WHERE account_id=$1 AND blob_id=$2 AND state='available'`, ref.account.String(), blob.bytes[:]).Scan(
		&plaintextDigest, &plaintextSize, &ciphertextDigest, &ciphertextSize, &objectID, &noncePrefix, &nonce, &wrapped, &backendKind, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return storedBlob{}, ErrNotFound
	}
	if err != nil {
		return storedBlob{}, sanitizePostgresAttachmentError(err)
	}
	if plaintextSize < 0 || ciphertextSize < 0 || uint64(plaintextSize) > maxAttachmentBytes || uint64(ciphertextSize) > maxCiphertextBytes ||
		len(plaintextDigest) != len(result.envelope.plaintextDigest) || len(ciphertextDigest) != len(result.envelope.ciphertextDigest) ||
		len(objectID) != len(result.envelope.objectID) || len(noncePrefix) != len(result.envelope.noncePrefix) || len(nonce) != len(result.canonical.nonce) || len(wrapped) != len(result.canonical.ciphertext) {
		return storedBlob{}, ErrCorrupt
	}
	copy(result.blob.bytes[:], blob.bytes[:])
	copy(result.envelope.plaintextDigest[:], plaintextDigest)
	copy(result.envelope.ciphertextDigest[:], ciphertextDigest)
	copy(result.envelope.objectID[:], objectID)
	copy(result.envelope.noncePrefix[:], noncePrefix)
	copy(result.canonical.nonce[:], nonce)
	copy(result.canonical.ciphertext[:], wrapped)
	result.envelope.plaintextSize = uint64(plaintextSize)
	result.envelope.ciphertextSize = uint64(ciphertextSize)
	object, objectErr := newStoredObject(blob, version, uint64(ciphertextSize))
	if objectErr != nil || !validStoredBackend(backendKind, object) || !result.envelope.valid() {
		return storedBlob{}, ErrCorrupt
	}
	result.object = object
	return result, nil
}

func (l *postgresAttachmentLedger) adopt(ref AttachmentRef, token claimToken, value storedBlob, reference referenceWrapper) error {
	if ref.validate() != nil || token == (claimToken{}) || value.blob == (BlobKey{}) || !value.envelope.valid() ||
		value.object.key != value.blob || value.object.ciphertextSize != value.envelope.ciphertextSize || !validBackendVersion(value.object.version) {
		return ErrInvalid
	}
	return l.transact(l.base, func(tx pgx.Tx) error {
		if err := l.requireMessageAggregate(l.base, tx, ref, value.envelope.plaintextSize, true); err != nil {
			return err
		}
		var generation, reserved int64
		err := tx.QueryRow(l.base, `SELECT descriptor_generation,reserved_bytes
			FROM node_attachment_bindings WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
				AND state='hydrating' AND claim_token=$5 FOR UPDATE`,
			ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:]).Scan(&generation, &reserved)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if generation < 1 || reserved != int64(maxAttachmentBytes) {
			return ErrCorrupt
		}
		var plaintextSize, ciphertextSize int64
		var plaintextDigest, ciphertextDigest, objectID, noncePrefix, nonce, wrapped []byte
		var backendKind, version string
		err = tx.QueryRow(l.base, `SELECT plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,object_id,nonce_prefix,
			canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version
			FROM node_attachment_blobs WHERE account_id=$1 AND blob_id=$2 AND state='available' FOR UPDATE`,
			ref.account.String(), value.blob.bytes[:]).Scan(&plaintextDigest, &plaintextSize, &ciphertextDigest, &ciphertextSize, &objectID, &noncePrefix, &nonce, &wrapped, &backendKind, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if plaintextSize < 0 || ciphertextSize < 0 || uint64(plaintextSize) != value.envelope.plaintextSize || uint64(ciphertextSize) != value.envelope.ciphertextSize ||
			!constantTimeEqual(plaintextDigest, value.envelope.plaintextDigest[:]) || !constantTimeEqual(ciphertextDigest, value.envelope.ciphertextDigest[:]) ||
			!constantTimeEqual(objectID, value.envelope.objectID[:]) || !constantTimeEqual(noncePrefix, value.envelope.noncePrefix[:]) || !constantTimeEqual(nonce, value.canonical.nonce[:]) ||
			!constantTimeEqual(wrapped, value.canonical.ciphertext[:]) || !validStoredBackend(backendKind, value.object) || version != value.object.version {
			return ErrCorrupt
		}
		aggregate, err := tx.Exec(l.base, `UPDATE node_attachments
			SET hydrated=true,content_digest=$5,actual_size=$6,blob_id=$7
			WHERE account_id=$1 AND message_id=$2 AND part_id=$3 AND descriptor_generation=$4
				AND (NOT hydrated OR (content_digest=$5 AND actual_size=$6 AND blob_id=$7))`,
			ref.account.String(), string(ref.messageID), ref.partPath, generation, plaintextDigest, plaintextSize, value.blob.bytes[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if aggregate.RowsAffected() != 1 {
			return ErrConflict
		}
		binding, err := tx.Exec(l.base, `UPDATE node_attachment_bindings
			SET state='available',blob_id=$6,ref_wrap_nonce=$7,ref_wrapped_data_key=$8,
				claim_token=NULL,claim_started_at=NULL,lease_expires_at=NULL,reserved_bytes=0,stage_id=NULL,
				captured_provider_mailbox_id=NULL,captured_provider_epoch=NULL,captured_provider_raw_id=NULL,captured_projection_revision=NULL,updated_at=clock_timestamp()
			WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
				AND descriptor_generation=$9 AND state='hydrating' AND claim_token=$5`,
			ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath, token.bytes[:], value.blob.bytes[:], reference.nonce[:], reference.ciphertext[:], generation)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if binding.RowsAffected() != 1 {
			return ErrConflict
		}
		quota, err := tx.Exec(l.base, `UPDATE node_attachment_quota
			SET reserved_bytes=reserved_bytes-$2,updated_at=clock_timestamp()
			WHERE account_id=$1 AND reserved_bytes >= $2`, ref.account.String(), reserved)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if quota.RowsAffected() != 1 {
			return ErrCorrupt
		}
		return nil
	})
}

func (l *postgresAttachmentLedger) releaseExpiredClaims(ctx context.Context, now time.Time) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if now.IsZero() {
		return 0, ErrInvalid
	}
	var released uint64
	err := l.transact(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT account_id,logical_mailbox,message_id,part_id,claim_token,reserved_bytes
			FROM node_attachment_bindings AS binding
			WHERE state='hydrating' AND lease_expires_at<=$1
				AND NOT EXISTS (
					SELECT 1 FROM node_attachment_blobs AS blob
					WHERE blob.account_id=binding.account_id AND blob.state='publishing' AND blob.stage_id=binding.stage_id
				)
			ORDER BY lease_expires_at,account_id,logical_mailbox,message_id,part_id
			LIMIT $2 FOR UPDATE SKIP LOCKED`, now.UTC(), attachmentReconcileBatch)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		type expiredClaim struct {
			account, message, part string
			mailbox, token         []byte
			reserved               int64
		}
		expired := make([]expiredClaim, 0, attachmentReconcileBatch)
		for rows.Next() {
			var item expiredClaim
			if err := rows.Scan(&item.account, &item.mailbox, &item.message, &item.part, &item.token, &item.reserved); err != nil {
				return sanitizePostgresAttachmentError(err)
			}
			if item.reserved != int64(maxAttachmentBytes) || len(item.token) != len(claimToken{}.bytes) {
				return ErrCorrupt
			}
			expired = append(expired, item)
		}
		if err := rows.Err(); err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		rows.Close()
		for _, item := range expired {
			quota, err := tx.Exec(ctx, `UPDATE node_attachment_quota SET reserved_bytes=reserved_bytes-$2,updated_at=clock_timestamp()
				WHERE account_id=$1 AND reserved_bytes >= $2`, item.account, item.reserved)
			if err != nil {
				return sanitizePostgresAttachmentError(err)
			}
			if quota.RowsAffected() != 1 {
				return ErrCorrupt
			}
			binding, err := tx.Exec(ctx, `UPDATE node_attachment_bindings
				SET state='remote',claim_token=NULL,claim_started_at=NULL,lease_expires_at=NULL,reserved_bytes=0,stage_id=NULL,
					captured_provider_mailbox_id=NULL,captured_provider_epoch=NULL,captured_provider_raw_id=NULL,captured_projection_revision=NULL,updated_at=clock_timestamp()
				WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
					AND state='hydrating' AND claim_token=$5 AND reserved_bytes=$6`, item.account, item.mailbox, item.message, item.part, item.token, item.reserved)
			if err != nil {
				return sanitizePostgresAttachmentError(err)
			}
			if binding.RowsAffected() != 1 {
				return ErrConflict
			}
			released++
		}
		return nil
	})
	return released, err
}

func (l *postgresAttachmentLedger) publishingForReconciliation(ctx context.Context, now time.Time, limit uint64) ([]publishingJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if now.IsZero() || limit == 0 || limit > attachmentReconcileBatch {
		return nil, ErrInvalid
	}
	return l.publishingJobs(ctx, nil, limit)
}

func (l *postgresAttachmentLedger) publishingForAccountPurge(ctx context.Context, account identity.AccountID, limit uint64) ([]publishingJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if account.IsZero() || limit == 0 || limit > attachmentReconcileBatch {
		return nil, ErrInvalid
	}
	value := account.String()
	return l.publishingJobs(ctx, &value, limit)
}

func (l *postgresAttachmentLedger) publishingJobs(ctx context.Context, account *string, limit uint64) ([]publishingJob, error) {
	rows, err := l.pool.Query(ctx, postgresPublishingCandidatesQuery, int64(limit), account)
	if err != nil {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "publishing-list", err)
	}
	defer rows.Close()
	jobs := make([]publishingJob, 0, limit)
	for rows.Next() {
		var accountRaw, message, part, backend string
		var mailbox, claim, referenceNonce, referenceWrapped, blobBytes, plaintextDigest, ciphertextDigest, objectID, noncePrefix, canonicalNonce, canonicalWrapped, stageBytes, publishToken []byte
		var plaintextSize, ciphertextSize int64
		var version *string
		var hardDeadline time.Time
		if err := rows.Scan(&accountRaw, &mailbox, &message, &part, &claim, &referenceNonce, &referenceWrapped,
			&blobBytes, &plaintextDigest, &plaintextSize, &ciphertextDigest, &ciphertextSize, &objectID, &noncePrefix, &canonicalNonce, &canonicalWrapped,
			&backend, &version, &stageBytes, &publishToken, &hardDeadline); err != nil {
			return nil, sanitizePostgresAttachmentError(err)
		}
		account, accountErr := identity.ParseAccountID(accountRaw)
		mailboxID, mailboxErr := identity.NewLogicalMailboxID(mailbox)
		ref, refErr := NewAttachmentRef(account, mailboxID, mail.MessageID(message), part)
		if accountErr != nil || mailboxErr != nil || refErr != nil || plaintextSize < 0 || ciphertextSize < 0 || hardDeadline.IsZero() ||
			len(claim) != 16 || len(referenceNonce) != 12 || len(referenceWrapped) != wrappedKeySize || len(blobBytes) != 32 || len(plaintextDigest) != 32 || len(ciphertextDigest) != 32 ||
			len(objectID) != 32 || len(noncePrefix) != 4 || len(canonicalNonce) != 12 || len(canonicalWrapped) != wrappedKeySize || len(stageBytes) != 16 || len(publishToken) != 16 {
			return nil, ErrCorrupt
		}
		kind, knownBackend := attachmentBackendFromDatabase(backend)
		if !knownBackend {
			return nil, ErrCorrupt
		}
		objectVersion := ""
		if version != nil {
			objectVersion = *version
		}
		var value publication
		value.backend = kind
		copy(value.blob.bytes[:], blobBytes)
		copy(value.envelope.plaintextDigest[:], plaintextDigest)
		copy(value.envelope.ciphertextDigest[:], ciphertextDigest)
		copy(value.envelope.objectID[:], objectID)
		copy(value.envelope.noncePrefix[:], noncePrefix)
		copy(value.canonical.nonce[:], canonicalNonce)
		copy(value.canonical.ciphertext[:], canonicalWrapped)
		copy(value.reference.nonce[:], referenceNonce)
		copy(value.reference.ciphertext[:], referenceWrapped)
		copy(value.stage.bytes[:], stageBytes)
		copy(value.publishToken[:], publishToken)
		copy(value.object.key.bytes[:], blobBytes)
		value.envelope.plaintextSize = uint64(plaintextSize)
		value.envelope.ciphertextSize = uint64(ciphertextSize)
		value.object.version = objectVersion
		value.object.ciphertextSize = uint64(ciphertextSize)
		var token claimToken
		copy(token.bytes[:], claim)
		if !validPublishingIntent(value) {
			return nil, ErrCorrupt
		}
		jobs = append(jobs, publishingJob{ref: ref, token: token, value: value, hardDeadline: hardDeadline.UTC()})
	}
	if err := rows.Err(); err != nil {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "publishing-list", err)
	}
	return jobs, nil
}

// abandonPublishing is reachable only after the repository has checked the
// exact backend object and then failed to resume the sealed stage with
// ErrNotFound. It removes the pre-commit evidence and releases the one
// reservation atomically; it must never be used after an uncertain object
// result or a stage integrity failure.
func (l *postgresAttachmentLedger) abandonPublishing(ctx context.Context, job publishingJob) error {
	backend, knownBackend := job.value.backend.databaseValue()
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.ref.validate() != nil || job.token == (claimToken{}) || !knownBackend || !validPublishingIntent(job.value) {
		return ErrInvalid
	}
	return l.transact(ctx, func(tx pgx.Tx) error {
		var reserved int64
		var referenceNonce, referenceWrapped []byte
		err := tx.QueryRow(ctx, `SELECT binding.reserved_bytes,binding.publishing_ref_wrap_nonce,binding.publishing_ref_wrapped_data_key
			FROM node_attachment_bindings AS binding
			JOIN node_attachment_blobs AS blob ON blob.account_id=binding.account_id AND blob.stage_id=binding.stage_id
			WHERE binding.account_id=$1 AND binding.logical_mailbox=$2 AND binding.message_id=$3 AND binding.part_id=$4
				AND binding.state='hydrating' AND binding.claim_token=$5 AND binding.stage_id=$6
				AND blob.blob_id=$7 AND blob.state='publishing' AND blob.publish_token=$8
				AND blob.backend_kind=$9 AND blob.ciphertext_size=$10
			FOR UPDATE OF binding,blob`,
			job.ref.account.String(), job.ref.logicalMailbox.Bytes(), string(job.ref.messageID), job.ref.partPath, job.token.bytes[:], job.value.stage.bytes[:],
			job.value.blob.bytes[:], job.value.publishToken[:], backend, int64(job.value.envelope.ciphertextSize)).Scan(&reserved, &referenceNonce, &referenceWrapped)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if reserved != int64(maxAttachmentBytes) || len(referenceNonce) != len(job.value.reference.nonce) || len(referenceWrapped) != len(job.value.reference.ciphertext) ||
			!constantTimeEqual(referenceNonce, job.value.reference.nonce[:]) || !constantTimeEqual(referenceWrapped, job.value.reference.ciphertext[:]) {
			return ErrCorrupt
		}
		binding, err := tx.Exec(ctx, `UPDATE node_attachment_bindings
			SET state='remote',blob_id=NULL,ref_wrap_nonce=NULL,ref_wrapped_data_key=NULL,
				publishing_ref_wrap_nonce=NULL,publishing_ref_wrapped_data_key=NULL,
				claim_token=NULL,claim_started_at=NULL,lease_expires_at=NULL,reserved_bytes=0,stage_id=NULL,
				captured_provider_mailbox_id=NULL,captured_provider_epoch=NULL,captured_provider_raw_id=NULL,captured_projection_revision=NULL,updated_at=clock_timestamp()
			WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
				AND state='hydrating' AND claim_token=$5 AND stage_id=$6`,
			job.ref.account.String(), job.ref.logicalMailbox.Bytes(), string(job.ref.messageID), job.ref.partPath, job.token.bytes[:], job.value.stage.bytes[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if binding.RowsAffected() != 1 {
			return ErrConflict
		}
		removed, err := tx.Exec(ctx, `DELETE FROM node_attachment_blobs
			WHERE account_id=$1 AND blob_id=$2 AND state='publishing' AND stage_id=$3 AND publish_token=$4`,
			job.ref.account.String(), job.value.blob.bytes[:], job.value.stage.bytes[:], job.value.publishToken[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if removed.RowsAffected() != 1 {
			return ErrConflict
		}
		quota, err := tx.Exec(ctx, `UPDATE node_attachment_quota SET reserved_bytes=reserved_bytes-$2,updated_at=clock_timestamp()
			WHERE account_id=$1 AND reserved_bytes >= $2`, job.ref.account.String(), reserved)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if quota.RowsAffected() != 1 {
			return ErrCorrupt
		}
		return nil
	})
}

// preparePurgePublished turns an already authenticated exact publishing
// receipt into the ordinary deleting lifecycle. It performs the reservation
// to used-byte transfer in the same transaction as fencing the binding, so a
// crash cannot claim purge completion before an exact object delete/check.
func (l *postgresAttachmentLedger) preparePurgePublished(ctx context.Context, job publishingJob, now time.Time) (deletionJob, error) {
	backend, knownBackend := job.value.backend.databaseValue()
	if err := ctx.Err(); err != nil {
		return deletionJob{}, err
	}
	if job.ref.validate() != nil || job.token == (claimToken{}) || now.IsZero() || !knownBackend || !validPublishedObject(job.value) {
		return deletionJob{}, ErrInvalid
	}
	deadline := now.UTC().Add(24 * time.Hour)
	result := deletionJob{account: job.ref.account, blob: job.value.blob, object: job.value.object, plaintextSize: job.value.envelope.plaintextSize, deleteAfter: now.UTC(), hardDeadline: deadline}
	err := l.transact(ctx, func(tx pgx.Tx) error {
		var reserved, plaintextSize, ciphertextSize int64
		err := tx.QueryRow(ctx, `SELECT binding.reserved_bytes,blob.plaintext_size,blob.ciphertext_size
			FROM node_attachment_bindings AS binding
			JOIN node_attachment_blobs AS blob ON blob.account_id=binding.account_id AND blob.stage_id=binding.stage_id
			WHERE binding.account_id=$1 AND binding.logical_mailbox=$2 AND binding.message_id=$3 AND binding.part_id=$4
				AND binding.state='hydrating' AND binding.claim_token=$5 AND binding.stage_id=$6
				AND blob.blob_id=$7 AND blob.state='publishing' AND blob.publish_token=$8 AND blob.backend_kind=$9
			FOR UPDATE OF binding,blob`,
			job.ref.account.String(), job.ref.logicalMailbox.Bytes(), string(job.ref.messageID), job.ref.partPath,
			job.token.bytes[:], job.value.stage.bytes[:], job.value.blob.bytes[:], job.value.publishToken[:], backend).Scan(&reserved, &plaintextSize, &ciphertextSize)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if reserved != int64(maxAttachmentBytes) || plaintextSize < 0 || ciphertextSize < 0 || uint64(plaintextSize) != result.plaintextSize || uint64(ciphertextSize) != result.object.ciphertextSize {
			return ErrCorrupt
		}
		blob, err := tx.Exec(ctx, `UPDATE node_attachment_blobs
			SET state='deleting',backend_version=$3,stage_id=NULL,publish_token=NULL,lease_expires_at=NULL,
				delete_after=$4,hard_deadline=$5,updated_at=clock_timestamp()
			WHERE account_id=$1 AND blob_id=$2 AND state='publishing'`,
			job.ref.account.String(), job.value.blob.bytes[:], job.value.object.version, result.deleteAfter, result.hardDeadline)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if blob.RowsAffected() != 1 {
			return ErrConflict
		}
		binding, err := tx.Exec(ctx, `UPDATE node_attachment_bindings
			SET state='corrupt',blob_id=NULL,ref_wrap_nonce=NULL,ref_wrapped_data_key=NULL,
				publishing_ref_wrap_nonce=NULL,publishing_ref_wrapped_data_key=NULL,
				claim_token=NULL,claim_started_at=NULL,lease_expires_at=NULL,reserved_bytes=0,stage_id=NULL,
				captured_provider_mailbox_id=NULL,captured_provider_epoch=NULL,captured_provider_raw_id=NULL,captured_projection_revision=NULL,updated_at=clock_timestamp()
			WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
				AND state='hydrating' AND claim_token=$5 AND stage_id=$6`,
			job.ref.account.String(), job.ref.logicalMailbox.Bytes(), string(job.ref.messageID), job.ref.partPath, job.token.bytes[:], job.value.stage.bytes[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if binding.RowsAffected() != 1 {
			return ErrConflict
		}
		quota, err := tx.Exec(ctx, `UPDATE node_attachment_quota
			SET reserved_bytes=reserved_bytes-$2,used_bytes=used_bytes+$3,updated_at=clock_timestamp()
			WHERE account_id=$1 AND reserved_bytes >= $2 AND used_bytes <= limit_bytes-$3`,
			job.ref.account.String(), reserved, plaintextSize)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if quota.RowsAffected() != 1 {
			return ErrCorrupt
		}
		return nil
	})
	if err != nil {
		return deletionJob{}, err
	}
	return result, nil
}

// recordPublishingCleanup retains the pre-commit evidence when lookup found
// no single authentic exact receipt. The binding/blob locks prevent a stale
// recovery worker from attaching cleanup evidence to a newer publication.
func (l *postgresAttachmentLedger) recordPublishingCleanup(ctx context.Context, job publishingJob) (bool, error) {
	backend, knownBackend := job.value.backend.databaseValue()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if job.ref.validate() != nil || job.token == (claimToken{}) || !knownBackend || !validPublishingIntent(job.value) {
		return false, ErrInvalid
	}
	var recorded bool
	err := l.transact(ctx, func(tx pgx.Tx) error {
		var existing int
		err := tx.QueryRow(ctx, `SELECT 1
			FROM node_attachment_bindings AS binding
			JOIN node_attachment_blobs AS blob ON blob.account_id=binding.account_id AND blob.stage_id=binding.stage_id
			WHERE binding.account_id=$1 AND binding.logical_mailbox=$2 AND binding.message_id=$3 AND binding.part_id=$4
				AND binding.state='hydrating' AND binding.claim_token=$5 AND binding.stage_id=$6
				AND blob.blob_id=$7 AND blob.state='publishing' AND blob.publish_token=$8
				AND blob.backend_kind=$9 AND blob.ciphertext_size=$10
			FOR UPDATE OF binding,blob`,
			job.ref.account.String(), job.ref.logicalMailbox.Bytes(), string(job.ref.messageID), job.ref.partPath,
			job.token.bytes[:], job.value.stage.bytes[:], job.value.blob.bytes[:], job.value.publishToken[:], backend,
			int64(job.value.envelope.ciphertextSize)).Scan(&existing)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		tag, err := tx.Exec(ctx, `INSERT INTO node_attachment_publishing_cleanup(
			account_id,blob_id,stage_id,publish_token
		) VALUES($1,$2,$3,$4) ON CONFLICT(tenant_id,account_id,blob_id) DO NOTHING`,
			job.ref.account.String(), job.value.blob.bytes[:], job.value.stage.bytes[:], job.value.publishToken[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if tag.RowsAffected() == 1 {
			recorded = true
			return nil
		}
		tag, err = tx.Exec(ctx, `UPDATE node_attachment_publishing_cleanup
			SET last_observed_at=clock_timestamp()
			WHERE account_id=$1 AND blob_id=$2 AND stage_id=$3 AND publish_token=$4`,
			job.ref.account.String(), job.value.blob.bytes[:], job.value.stage.bytes[:], job.value.publishToken[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if tag.RowsAffected() != 1 {
			return ErrCorrupt
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return recorded, nil
}

func (l *postgresAttachmentLedger) availableForVerification(ctx context.Context, limit uint64) ([]verificationJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit == 0 || limit > attachmentReconcileBatch {
		return nil, ErrInvalid
	}
	rows, err := l.pool.Query(ctx, postgresAvailableVerificationCandidatesQuery, int64(limit))
	if err != nil {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "available-list", err)
	}
	defer rows.Close()
	jobs := make([]verificationJob, 0, limit)
	for rows.Next() {
		var accountRaw, backend, version string
		var blobBytes, plaintextDigest, ciphertextDigest, objectID, noncePrefix, canonicalNonce, canonicalWrapped []byte
		var plaintextSize, ciphertextSize int64
		if err := rows.Scan(&accountRaw, &blobBytes, &plaintextDigest, &plaintextSize, &ciphertextDigest, &ciphertextSize,
			&objectID, &noncePrefix, &canonicalNonce, &canonicalWrapped, &backend, &version); err != nil {
			return nil, sanitizePostgresAttachmentError(err)
		}
		account, parseErr := identity.ParseAccountID(accountRaw)
		if parseErr != nil || len(blobBytes) != 32 || len(plaintextDigest) != 32 || len(ciphertextDigest) != 32 || len(objectID) != 32 || len(noncePrefix) != 4 || len(canonicalNonce) != 12 || len(canonicalWrapped) != wrappedKeySize || plaintextSize < 0 || ciphertextSize < 0 {
			return nil, ErrCorrupt
		}
		var value storedBlob
		copy(value.blob.bytes[:], blobBytes)
		copy(value.envelope.plaintextDigest[:], plaintextDigest)
		copy(value.envelope.ciphertextDigest[:], ciphertextDigest)
		copy(value.envelope.objectID[:], objectID)
		copy(value.envelope.noncePrefix[:], noncePrefix)
		copy(value.canonical.nonce[:], canonicalNonce)
		copy(value.canonical.ciphertext[:], canonicalWrapped)
		value.envelope.plaintextSize = uint64(plaintextSize)
		value.envelope.ciphertextSize = uint64(ciphertextSize)
		object, objectErr := newStoredObject(value.blob, version, uint64(ciphertextSize))
		if objectErr != nil || !validStoredBackend(backend, object) || !value.envelope.valid() {
			return nil, ErrCorrupt
		}
		value.object = object
		jobs = append(jobs, verificationJob{account: account, value: value})
	}
	if err := rows.Err(); err != nil {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "available-list", err)
	}
	return jobs, nil
}

func (l *postgresAttachmentLedger) markCorrupt(ctx context.Context, job verificationJob) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.account.IsZero() || job.value.blob == (BlobKey{}) || job.value.object.key != job.value.blob || !job.value.envelope.valid() || job.value.object.ciphertextSize != job.value.envelope.ciphertextSize {
		return ErrInvalid
	}
	return l.transact(ctx, func(tx pgx.Tx) error {
		var plaintextSize, ciphertextSize int64
		var plaintextDigest, ciphertextDigest, objectID, noncePrefix, canonicalNonce, canonicalWrapped []byte
		err := tx.QueryRow(ctx, `SELECT plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,object_id,nonce_prefix,
			canonical_wrap_nonce,canonical_wrapped_data_key FROM node_attachment_blobs
			WHERE account_id=$1 AND blob_id=$2 AND state='available' FOR UPDATE`, job.account.String(), job.value.blob.bytes[:]).Scan(
			&plaintextDigest, &plaintextSize, &ciphertextDigest, &ciphertextSize, &objectID, &noncePrefix, &canonicalNonce, &canonicalWrapped)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if plaintextSize < 0 || ciphertextSize < 0 || uint64(plaintextSize) != job.value.envelope.plaintextSize || uint64(ciphertextSize) != job.value.envelope.ciphertextSize ||
			!constantTimeEqual(plaintextDigest, job.value.envelope.plaintextDigest[:]) || !constantTimeEqual(ciphertextDigest, job.value.envelope.ciphertextDigest[:]) ||
			!constantTimeEqual(objectID, job.value.envelope.objectID[:]) || !constantTimeEqual(noncePrefix, job.value.envelope.noncePrefix[:]) ||
			!constantTimeEqual(canonicalNonce, job.value.canonical.nonce[:]) || !constantTimeEqual(canonicalWrapped, job.value.canonical.ciphertext[:]) {
			return ErrCorrupt
		}
		// Move the canonical blob first. The deferred integrity triggers then
		// observe the final corrupt graph after its bindings/aggregate clear;
		// doing this in the reverse order would correctly schedule a deletion,
		// but would lose the stronger durable-corruption diagnosis. Keep its
		// backend version and quota charge: physical purge must later issue
		// Delete+Check against this exact receipt before either disappears.
		blob, err := tx.Exec(ctx, `UPDATE node_attachment_blobs
			SET state='corrupt',stage_id=NULL,publish_token=NULL,lease_expires_at=NULL,delete_after=NULL,hard_deadline=NULL,updated_at=clock_timestamp()
			WHERE account_id=$1 AND blob_id=$2 AND state='available'`, job.account.String(), job.value.blob.bytes[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if blob.RowsAffected() != 1 {
			return ErrConflict
		}
		bindings, err := tx.Exec(ctx, `UPDATE node_attachment_bindings
			SET state='corrupt',blob_id=NULL,ref_wrap_nonce=NULL,ref_wrapped_data_key=NULL,
				claim_token=NULL,claim_started_at=NULL,lease_expires_at=NULL,reserved_bytes=0,stage_id=NULL,
				captured_provider_mailbox_id=NULL,captured_provider_epoch=NULL,captured_provider_raw_id=NULL,captured_projection_revision=NULL,updated_at=clock_timestamp()
			WHERE account_id=$1 AND blob_id=$2 AND state='available'`, job.account.String(), job.value.blob.bytes[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if bindings.RowsAffected() == 0 {
			return ErrConflict
		}
		aggregates, err := tx.Exec(ctx, `UPDATE node_attachments
			SET hydrated=false,content_digest=NULL,actual_size=NULL,blob_id=NULL
			WHERE account_id=$1 AND blob_id=$2`, job.account.String(), job.value.blob.bytes[:])
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if aggregates.RowsAffected() == 0 {
			return ErrCorrupt
		}
		return nil
	})
}

func (l *postgresAttachmentLedger) hasCorruption(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var found bool
	err := l.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM node_attachment_blobs WHERE state='corrupt'
		UNION ALL
		SELECT 1 FROM node_attachment_bindings WHERE state='corrupt'
	)`).Scan(&found)
	if err != nil {
		return false, sanitizeAttachmentDependency(ErrUnavailable, "corruption-list", err)
	}
	return found, nil
}

func (l *postgresAttachmentLedger) dueDeletes(ctx context.Context, now time.Time, limit uint64) ([]deletionJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if now.IsZero() || limit == 0 || limit > attachmentReconcileBatch {
		return nil, ErrInvalid
	}
	rows, err := l.pool.Query(ctx, postgresDeletionCandidatesQuery, now.UTC(), int64(limit))
	if err != nil {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "delete-list", err)
	}
	defer rows.Close()
	jobs := make([]deletionJob, 0, limit)
	for rows.Next() {
		var accountRaw, backend, version string
		var blobBytes []byte
		var plaintextSize, ciphertextSize int64
		var deleteAfter, hardDeadline time.Time
		if err := rows.Scan(&accountRaw, &blobBytes, &plaintextSize, &ciphertextSize, &backend, &version, &deleteAfter, &hardDeadline); err != nil {
			return nil, sanitizePostgresAttachmentError(err)
		}
		account, parseErr := identity.ParseAccountID(accountRaw)
		if parseErr != nil || len(blobBytes) != 32 || plaintextSize < 0 || ciphertextSize < 0 || deleteAfter.IsZero() || hardDeadline.IsZero() || deleteAfter.After(hardDeadline) {
			return nil, ErrCorrupt
		}
		var blob BlobKey
		copy(blob.bytes[:], blobBytes)
		object, objectErr := newStoredObject(blob, version, uint64(ciphertextSize))
		if objectErr != nil || !validStoredBackend(backend, object) || uint64(plaintextSize) > maxAttachmentBytes {
			return nil, ErrCorrupt
		}
		jobs = append(jobs, deletionJob{account: account, blob: blob, object: object, plaintextSize: uint64(plaintextSize), deleteAfter: deleteAfter.UTC(), hardDeadline: hardDeadline.UTC()})
	}
	if err := rows.Err(); err != nil {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "delete-list", err)
	}
	return jobs, nil
}

func (l *postgresAttachmentLedger) finishDelete(ctx context.Context, job deletionJob) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.account.IsZero() || job.blob == (BlobKey{}) || job.object.key != job.blob || job.plaintextSize > maxAttachmentBytes {
		return ErrInvalid
	}
	return l.transact(ctx, func(tx pgx.Tx) error {
		var plaintextSize int64
		err := tx.QueryRow(ctx, `SELECT plaintext_size FROM node_attachment_blobs
			WHERE account_id=$1 AND blob_id=$2 AND state='deleting' AND ciphertext_size=$3 AND backend_version=$4 FOR UPDATE`,
			job.account.String(), job.blob.bytes[:], int64(job.object.ciphertextSize), job.object.version).Scan(&plaintextSize)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if plaintextSize < 0 || uint64(plaintextSize) != job.plaintextSize {
			return ErrCorrupt
		}
		var references int64
		if err := tx.QueryRow(ctx, `SELECT (
			SELECT count(*) FROM node_attachment_bindings WHERE account_id=$1 AND blob_id=$2
		) + (
			SELECT count(*) FROM node_attachments WHERE account_id=$1 AND blob_id=$2
		)`, job.account.String(), job.blob.bytes[:]).Scan(&references); err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if references != 0 {
			return ErrConflict
		}
		quota, err := tx.Exec(ctx, `UPDATE node_attachment_quota SET used_bytes=used_bytes-$2,updated_at=clock_timestamp()
			WHERE account_id=$1 AND used_bytes >= $2`, job.account.String(), plaintextSize)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if quota.RowsAffected() != 1 {
			return ErrCorrupt
		}
		removed, err := tx.Exec(ctx, `DELETE FROM node_attachment_blobs
			WHERE account_id=$1 AND blob_id=$2 AND state='deleting' AND ciphertext_size=$3 AND backend_version=$4`,
			job.account.String(), job.blob.bytes[:], int64(job.object.ciphertextSize), job.object.version)
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if removed.RowsAffected() != 1 {
			return ErrConflict
		}
		return nil
	})
}

func (l *postgresAttachmentLedger) requireCleanup(ctx context.Context, job deletionJob) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.account.IsZero() || job.blob == (BlobKey{}) || job.object.key != job.blob {
		return ErrInvalid
	}
	tag, err := l.pool.Exec(ctx, `UPDATE node_attachment_blobs SET state='cleanup_required',updated_at=clock_timestamp()
		WHERE account_id=$1 AND blob_id=$2 AND state='deleting' AND ciphertext_size=$3 AND backend_version=$4`,
		job.account.String(), job.blob.bytes[:], int64(job.object.ciphertextSize), job.object.version)
	if err != nil {
		return sanitizeAttachmentDependency(ErrUnavailable, "cleanup-required", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

func (l *postgresAttachmentLedger) stageOwned(ctx context.Context, stage StageID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if stage == (StageID{}) {
		return false, ErrInvalid
	}
	var owned bool
	err := l.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM node_attachment_bindings WHERE state='hydrating' AND stage_id=$1
	)`, stage.bytes[:]).Scan(&owned)
	if err != nil {
		return false, sanitizeAttachmentDependency(ErrUnavailable, "stage-owner", err)
	}
	return owned, nil
}

// managedObjectOwned classifies only an exact managed object receipt. The
// opaque BlobKey/version is enough to find durable lifecycle ownership; this
// keeps account identity and storage location out of BlobStore enumeration.
func (l *postgresAttachmentLedger) managedObjectOwned(ctx context.Context, object StoredObject) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	backend, valid := managedObjectBackend(object)
	if !valid {
		return false, ErrInvalid
	}
	var owned bool
	err := l.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM node_attachment_blobs
		WHERE blob_id=$1 AND backend_kind=$2 AND backend_version=$3 AND ciphertext_size=$4
			AND state IN ('publishing','available','deleting','cleanup_required')
	)`, object.key.bytes[:], backend, object.version, int64(object.ciphertextSize)).Scan(&owned)
	if err != nil {
		return false, sanitizeAttachmentDependency(ErrUnavailable, "managed-object-owner", err)
	}
	return owned, nil
}

// managedMultipartOwned never learns an account from an upload. A listed MPU
// is live only when its current-process stage ID is still the hydrating owner.
// BlobKey alone is deliberately insufficient: after a restart an old MPU can
// share the new publishing key, and retaining it forever would violate the
// 15-minute unowned-upload policy.
func (l *postgresAttachmentLedger) managedMultipartOwned(ctx context.Context, stage StageID, blob BlobKey) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if stage == (StageID{}) || blob == (BlobKey{}) {
		return false, ErrInvalid
	}
	var owned bool
	err := l.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM node_attachment_bindings AS binding
		WHERE binding.state='hydrating' AND binding.stage_id=$1
	)`, stage.bytes[:]).Scan(&owned)
	if err != nil {
		return false, sanitizeAttachmentDependency(ErrUnavailable, "managed-multipart-owner", err)
	}
	return owned, nil
}

// managedScanCursor is the durable, opaque continuation position for one
// configured BlobStore. The cursor has no account identity and is interpreted
// only by the adapter that issued it.
func (l *postgresAttachmentLedger) managedScanCursor(ctx context.Context, scope [32]byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var cursor []byte
	err := l.pool.QueryRow(ctx, `SELECT cursor FROM node_attachment_reconcile_cursors WHERE scanner_scope=$1`, scope[:]).Scan(&cursor)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, sanitizeAttachmentDependency(ErrUnavailable, "managed-cursor-read", err)
	}
	if !validManagedScanCursor(cursor) || len(cursor) == 0 {
		return nil, ErrCorrupt
	}
	return append([]byte(nil), cursor...), nil
}

// advanceManagedScanCursor CASes the opaque cursor after an adapter page has
// been handed to policy. Empty next is a durable wrap: deleting the cursor
// starts the following maintenance pass at the namespace beginning.
func (l *postgresAttachmentLedger) advanceManagedScanCursor(ctx context.Context, scope [32]byte, previous, next []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validManagedScanCursor(previous) || !validManagedScanCursor(next) {
		return ErrInvalid
	}
	return l.transact(ctx, func(tx pgx.Tx) error {
		var current []byte
		err := tx.QueryRow(ctx, `SELECT cursor FROM node_attachment_reconcile_cursors WHERE scanner_scope=$1 FOR UPDATE`, scope[:]).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			current = nil
		} else if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if !constantTimeEqual(current, previous) {
			return ErrConflict
		}
		if len(next) == 0 {
			if len(current) == 0 {
				return nil
			}
			tag, deleteErr := tx.Exec(ctx, `DELETE FROM node_attachment_reconcile_cursors WHERE scanner_scope=$1 AND cursor=$2`, scope[:], current)
			if deleteErr != nil {
				return sanitizePostgresAttachmentError(deleteErr)
			}
			if tag.RowsAffected() != 1 {
				return ErrConflict
			}
			return nil
		}
		if len(current) == 0 {
			tag, insertErr := tx.Exec(ctx, `INSERT INTO node_attachment_reconcile_cursors(scanner_scope,cursor) VALUES($1,$2) ON CONFLICT DO NOTHING`, scope[:], next)
			if insertErr != nil {
				return sanitizePostgresAttachmentError(insertErr)
			}
			if tag.RowsAffected() != 1 {
				return ErrConflict
			}
			return nil
		}
		tag, updateErr := tx.Exec(ctx, `UPDATE node_attachment_reconcile_cursors SET cursor=$3,updated_at=clock_timestamp()
			WHERE scanner_scope=$1 AND cursor=$2`, scope[:], current, next)
		if updateErr != nil {
			return sanitizePostgresAttachmentError(updateErr)
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
		return nil
	})
}

func (l *postgresAttachmentLedger) managedCleanupRequired(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var count int64
	if err := l.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM node_attachment_blobs WHERE state='cleanup_required') +
		(SELECT count(*) FROM node_attachment_orphan_cleanup) +
		(SELECT count(*) FROM node_attachment_publishing_cleanup AS cleanup
			JOIN node_attachment_blobs AS blob
				ON blob.account_id=cleanup.account_id AND blob.blob_id=cleanup.blob_id
				AND blob.state='publishing' AND blob.stage_id=cleanup.stage_id AND blob.publish_token=cleanup.publish_token)`).Scan(&count); err != nil {
		return 0, sanitizeAttachmentDependency(ErrUnavailable, "managed-cleanup-list", err)
	}
	if count < 0 {
		return 0, ErrCorrupt
	}
	return uint64(count), nil
}

// recordManagedCleanup persists operator-action evidence for an exact managed
// object whose backend supplied no trustworthy creation time. It deliberately
// has no account identifier because no durable owner exists to attribute.
func (l *postgresAttachmentLedger) recordManagedCleanup(ctx context.Context, entry ManagedEntry) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if entry.kind != managedObject {
		return false, ErrInvalid
	}
	backend, valid := managedObjectBackend(entry.obj)
	if !valid {
		return false, ErrInvalid
	}
	tag, err := l.pool.Exec(ctx, `INSERT INTO node_attachment_orphan_cleanup(
		backend_kind,blob_id,backend_version,ciphertext_size
	) VALUES($1,$2,$3,$4) ON CONFLICT(tenant_id,backend_kind,blob_id,backend_version) DO NOTHING`,
		backend, entry.obj.key.bytes[:], entry.obj.version, int64(entry.obj.ciphertextSize))
	if err != nil {
		return false, sanitizeAttachmentDependency(ErrUnavailable, "managed-cleanup-record", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (l *postgresAttachmentLedger) prepareAccountPurge(ctx context.Context, account identity.AccountID, now time.Time, limit uint64) (accountPurgePlan, error) {
	if err := ctx.Err(); err != nil {
		return accountPurgePlan{}, err
	}
	if account.IsZero() || now.IsZero() || limit == 0 || limit > attachmentReconcileBatch {
		return accountPurgePlan{}, ErrInvalid
	}
	plan := accountPurgePlan{jobs: make([]deletionJob, 0, limit)}
	err := l.transact(ctx, func(tx pgx.Tx) error {
		// Stop uncommitted hydrations first. A publishing row is preserved for
		// reconciliation rather than erased behind an uncertain backend result.
		var released int64
		rows, err := tx.Query(ctx, `WITH eligible AS (
			SELECT ctid,reserved_bytes,stage_id FROM node_attachment_bindings AS binding
			WHERE binding.account_id=$1 AND binding.state='hydrating'
				AND NOT EXISTS (
					SELECT 1 FROM node_attachment_blobs AS blob
					WHERE blob.account_id=binding.account_id AND blob.state='publishing' AND blob.stage_id=binding.stage_id
				)
			ORDER BY binding.updated_at,binding.logical_mailbox,binding.message_id,binding.part_id
			LIMIT $2 FOR UPDATE SKIP LOCKED
		), released AS (
			UPDATE node_attachment_bindings AS binding
			SET state='remote',claim_token=NULL,claim_started_at=NULL,lease_expires_at=NULL,reserved_bytes=0,stage_id=NULL,
				captured_provider_mailbox_id=NULL,captured_provider_epoch=NULL,captured_provider_raw_id=NULL,captured_projection_revision=NULL,updated_at=clock_timestamp()
			FROM eligible
			WHERE binding.ctid=eligible.ctid
			RETURNING eligible.reserved_bytes,eligible.stage_id
		) SELECT reserved_bytes,stage_id FROM released`, account.String(), int64(limit))
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		for rows.Next() {
			var reserved int64
			var stageBytes []byte
			if err := rows.Scan(&reserved, &stageBytes); err != nil {
				rows.Close()
				return sanitizePostgresAttachmentError(err)
			}
			if reserved < 0 {
				rows.Close()
				return ErrCorrupt
			}
			released += reserved
			if stageBytes == nil {
				continue
			}
			if len(stageBytes) != 16 {
				rows.Close()
				return ErrCorrupt
			}
			var stage StageID
			copy(stage.bytes[:], stageBytes)
			plan.stages = append(plan.stages, stage)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return sanitizePostgresAttachmentError(err)
		}
		rows.Close()
		if released < 0 || released%int64(maxAttachmentBytes) != 0 {
			return ErrCorrupt
		}
		if released > 0 {
			quota, err := tx.Exec(ctx, `UPDATE node_attachment_quota SET reserved_bytes=reserved_bytes-$2,updated_at=clock_timestamp()
				WHERE account_id=$1 AND reserved_bytes >= $2`, account.String(), released)
			if err != nil {
				return sanitizePostgresAttachmentError(err)
			}
			if quota.RowsAffected() != 1 {
				return ErrCorrupt
			}
		}
		rows, err = tx.Query(ctx, `SELECT blob_id,plaintext_size,ciphertext_size,backend_kind,backend_version,state,hard_deadline
			FROM node_attachment_blobs WHERE account_id=$1 AND state IN ('available','deleting','cleanup_required','corrupt')
			ORDER BY updated_at,blob_id LIMIT $2 FOR UPDATE SKIP LOCKED`, account.String(), int64(limit))
		if err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		type candidate struct {
			blobBytes                     []byte
			plaintextSize, ciphertextSize int64
			backend, version              string
			state                         string
			hardDeadline                  *time.Time
		}
		candidates := make([]candidate, 0, limit)
		for rows.Next() {
			var value candidate
			if err := rows.Scan(&value.blobBytes, &value.plaintextSize, &value.ciphertextSize, &value.backend, &value.version, &value.state, &value.hardDeadline); err != nil {
				rows.Close()
				return sanitizePostgresAttachmentError(err)
			}
			candidates = append(candidates, value)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return sanitizePostgresAttachmentError(err)
		}
		rows.Close()
		for _, value := range candidates {
			if len(value.blobBytes) != 32 || value.plaintextSize < 0 || value.ciphertextSize < 0 || uint64(value.plaintextSize) > maxAttachmentBytes {
				return ErrCorrupt
			}
			var blob BlobKey
			copy(blob.bytes[:], value.blobBytes)
			object, objectErr := newStoredObject(blob, value.version, uint64(value.ciphertextSize))
			if objectErr != nil || !validStoredBackend(value.backend, object) {
				return ErrCorrupt
			}
			hardDeadline := now.UTC().Add(24 * time.Hour)
			if value.hardDeadline != nil && value.hardDeadline.Before(hardDeadline) {
				hardDeadline = value.hardDeadline.UTC()
			}
			deleteAfter := now.UTC()
			if hardDeadline.Before(deleteAfter) {
				deleteAfter = hardDeadline
			}
			tag, err := tx.Exec(ctx, `UPDATE node_attachment_blobs
				SET state='deleting',stage_id=NULL,publish_token=NULL,lease_expires_at=NULL,delete_after=$3,hard_deadline=$4,updated_at=clock_timestamp()
				WHERE account_id=$1 AND blob_id=$2 AND state IN ('available','deleting','cleanup_required','corrupt')`,
				account.String(), blob.bytes[:], deleteAfter, hardDeadline)
			if err != nil {
				return sanitizePostgresAttachmentError(err)
			}
			if tag.RowsAffected() != 1 {
				return ErrConflict
			}
			bindings, err := tx.Exec(ctx, `DELETE FROM node_attachment_bindings
				WHERE account_id=$1 AND blob_id=$2 AND state IN ('available','corrupt')`, account.String(), blob.bytes[:])
			if err != nil {
				return sanitizePostgresAttachmentError(err)
			}
			if bindings.RowsAffected() > 0 {
				if _, err := tx.Exec(ctx, `UPDATE node_attachments SET hydrated=false,content_digest=NULL,actual_size=NULL,blob_id=NULL WHERE account_id=$1 AND blob_id=$2`, account.String(), blob.bytes[:]); err != nil {
					return sanitizePostgresAttachmentError(err)
				}
			}
			plan.jobs = append(plan.jobs, deletionJob{account: account, blob: blob, object: object, plaintextSize: uint64(value.plaintextSize), deleteAfter: deleteAfter, hardDeadline: hardDeadline})
		}
		var count int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM node_attachment_blobs
			WHERE account_id=$1 AND state IN ('publishing','available','deleting','cleanup_required','corrupt')`, account.String()).Scan(&count); err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		if count < 0 {
			return ErrCorrupt
		}
		plan.remaining = uint64(count)
		return nil
	})
	if err != nil {
		return accountPurgePlan{}, err
	}
	return plan, nil
}

func (l *postgresAttachmentLedger) open(ctx context.Context, ref AttachmentRef) (openedAttachment, error) {
	if err := ctx.Err(); err != nil {
		return openedAttachment{}, err
	}
	if ref.validate() != nil {
		return openedAttachment{}, ErrInvalid
	}
	var state string
	err := l.pool.QueryRow(ctx, `SELECT binding.state FROM node_attachment_bindings AS binding
		JOIN node_attachments AS attachment ON attachment.account_id=binding.account_id AND attachment.message_id=binding.message_id
			AND attachment.part_id=binding.part_id AND attachment.descriptor_generation=binding.descriptor_generation
		WHERE binding.account_id=$1 AND binding.logical_mailbox=$2 AND binding.message_id=$3 AND binding.part_id=$4
			AND EXISTS (
				SELECT 1 FROM node_memberships AS membership
				JOIN node_provider_mailboxes AS provider ON provider.account_id=membership.account_id AND provider.logical_mailbox=membership.logical_mailbox
					AND provider.provider_mailbox_id=membership.provider_mailbox_id AND provider.epoch=membership.epoch AND provider.active
				WHERE membership.account_id=binding.account_id AND membership.logical_mailbox=binding.logical_mailbox AND membership.message_id=binding.message_id
			)`,
		ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return openedAttachment{}, ErrNotFound
	}
	if err != nil {
		return openedAttachment{}, sanitizePostgresAttachmentError(err)
	}
	switch AttachmentState(state) {
	case AttachmentRemote, AttachmentHydrating:
		return openedAttachment{}, ErrNotHydrated
	case AttachmentCorrupt:
		return openedAttachment{}, ErrCorrupt
	case AttachmentAvailable:
	default:
		return openedAttachment{}, ErrCorrupt
	}
	var value openedAttachment
	var generation int64
	var plaintextSize, ciphertextSize int64
	var version, backend string
	var referenceNonce, referenceWrapped, blobID, objectID, noncePrefix, plaintextDigest, ciphertextDigest []byte
	err = l.pool.QueryRow(ctx, `SELECT binding.descriptor_generation,binding.ref_wrap_nonce,binding.ref_wrapped_data_key,
		blob.blob_id,blob.object_id,blob.nonce_prefix,blob.plaintext_digest,blob.plaintext_size,blob.ciphertext_digest,blob.ciphertext_size,blob.backend_kind,blob.backend_version
		FROM node_attachment_bindings AS binding
		JOIN node_attachment_blobs AS blob ON blob.account_id=binding.account_id AND blob.blob_id=binding.blob_id AND blob.state='available'
		JOIN node_attachments AS attachment ON attachment.account_id=binding.account_id AND attachment.message_id=binding.message_id
			AND attachment.part_id=binding.part_id AND attachment.descriptor_generation=binding.descriptor_generation
		WHERE binding.account_id=$1 AND binding.logical_mailbox=$2 AND binding.message_id=$3 AND binding.part_id=$4 AND binding.state='available'
			AND EXISTS (
				SELECT 1 FROM node_memberships AS membership
				JOIN node_provider_mailboxes AS provider ON provider.account_id=membership.account_id AND provider.logical_mailbox=membership.logical_mailbox
					AND provider.provider_mailbox_id=membership.provider_mailbox_id AND provider.epoch=membership.epoch AND provider.active
				WHERE membership.account_id=binding.account_id AND membership.logical_mailbox=binding.logical_mailbox AND membership.message_id=binding.message_id
			)`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath).Scan(
		&generation, &referenceNonce, &referenceWrapped, &blobID, &objectID, &noncePrefix, &plaintextDigest, &plaintextSize, &ciphertextDigest, &ciphertextSize, &backend, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return openedAttachment{}, ErrConflict
	}
	if err != nil {
		return openedAttachment{}, sanitizePostgresAttachmentError(err)
	}
	if generation < 1 || plaintextSize < 0 || ciphertextSize < 0 ||
		len(referenceNonce) != len(value.reference.nonce) || len(referenceWrapped) != len(value.reference.ciphertext) ||
		len(blobID) != len(value.object.key.bytes) || len(objectID) != len(value.envelope.objectID) || len(noncePrefix) != len(value.envelope.noncePrefix) ||
		len(plaintextDigest) != len(value.envelope.plaintextDigest) || len(ciphertextDigest) != len(value.envelope.ciphertextDigest) ||
		uint64(plaintextSize) > maxAttachmentBytes || uint64(ciphertextSize) > maxCiphertextBytes {
		return openedAttachment{}, ErrCorrupt
	}
	copy(value.reference.nonce[:], referenceNonce)
	copy(value.reference.ciphertext[:], referenceWrapped)
	copy(value.object.key.bytes[:], blobID)
	copy(value.envelope.objectID[:], objectID)
	copy(value.envelope.noncePrefix[:], noncePrefix)
	copy(value.envelope.plaintextDigest[:], plaintextDigest)
	copy(value.envelope.ciphertextDigest[:], ciphertextDigest)
	value.generation = uint64(generation)
	value.envelope.plaintextSize = uint64(plaintextSize)
	value.envelope.ciphertextSize = uint64(ciphertextSize)
	object, objectErr := newStoredObject(value.object.key, version, uint64(ciphertextSize))
	if objectErr != nil || !validStoredBackend(backend, object) || !value.envelope.valid() {
		return openedAttachment{}, ErrCorrupt
	}
	value.object = object
	return value, nil
}

type postgresQuotaSnapshot struct {
	limit    int64
	used     int64
	reserved int64
}

// ensureConfiguredQuota makes the first quota row durable under the ledger's
// account transaction. The configured limit is the operator's current policy:
// an existing row with a different limit adopts it when the stored and
// reserved bytes still fit, and otherwise fails closed with
// ErrQuotaBelowUsage rather than evicting data.
func (l *postgresAttachmentLedger) ensureConfiguredQuota(ctx context.Context, account identity.AccountID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if account.IsZero() {
		return ErrInvalid
	}
	return l.transact(ctx, func(tx pgx.Tx) error {
		_, err := l.lockConfiguredQuota(ctx, tx, account)
		return err
	})
}

// lockConfiguredQuota both serializes first-row creation and locks the
// account's limit for the remainder of the caller's transition. A changed
// configured limit is written to the locked row in the same transaction, and
// the returned snapshot carries it, so the caller's conditional UPDATEs (which
// match limit_bytes) see the row as it now is.
func (l *postgresAttachmentLedger) lockConfiguredQuota(ctx context.Context, tx pgx.Tx, account identity.AccountID) (postgresQuotaSnapshot, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_quota(account_id,limit_bytes,used_bytes,reserved_bytes)
		VALUES($1,$2,0,0) ON CONFLICT(tenant_id,account_id) DO NOTHING`, account.String(), int64(l.quotaBytes)); err != nil {
		return postgresQuotaSnapshot{}, sanitizePostgresAttachmentError(err)
	}
	var snapshot postgresQuotaSnapshot
	if err := tx.QueryRow(ctx, `SELECT limit_bytes,used_bytes,reserved_bytes
		FROM node_attachment_quota WHERE account_id=$1 FOR UPDATE`, account.String()).Scan(&snapshot.limit, &snapshot.used, &snapshot.reserved); err != nil {
		return postgresQuotaSnapshot{}, sanitizePostgresAttachmentError(err)
	}
	if snapshot.limit < 0 || snapshot.used < 0 || snapshot.reserved < 0 || snapshot.used > snapshot.limit || snapshot.reserved > snapshot.limit-snapshot.used {
		return postgresQuotaSnapshot{}, ErrCorrupt
	}
	if uint64(snapshot.limit) != l.quotaBytes {
		configured := int64(l.quotaBytes)
		if snapshot.used > configured || snapshot.reserved > configured-snapshot.used {
			return postgresQuotaSnapshot{}, &QuotaBelowUsageError{ConfiguredBytes: l.quotaBytes, StoredBytes: uint64(snapshot.used + snapshot.reserved)}
		}
		tag, err := tx.Exec(ctx, `UPDATE node_attachment_quota SET limit_bytes=$2,updated_at=clock_timestamp()
			WHERE account_id=$1 AND limit_bytes=$3`, account.String(), configured, snapshot.limit)
		if err != nil {
			return postgresQuotaSnapshot{}, sanitizePostgresAttachmentError(err)
		}
		if tag.RowsAffected() != 1 {
			return postgresQuotaSnapshot{}, ErrConflict
		}
		slog.Info("sync node attachment quota changed", "old_bytes", snapshot.limit, "new_bytes", configured)
		snapshot.limit = configured
	}
	return snapshot, nil
}

func (l *postgresAttachmentLedger) reserve(ctx context.Context, tx pgx.Tx, account identity.AccountID) error {
	snapshot, err := l.lockConfiguredQuota(ctx, tx, account)
	if err != nil {
		return err
	}
	reservation := int64(maxAttachmentBytes)
	if reservation > snapshot.limit-snapshot.used-snapshot.reserved {
		return ErrQuotaExceeded
	}
	tag, err := tx.Exec(ctx, `UPDATE node_attachment_quota SET reserved_bytes=reserved_bytes+$2,updated_at=clock_timestamp()
		WHERE account_id=$1 AND limit_bytes=$3 AND used_bytes=$4 AND reserved_bytes=$5`,
		account.String(), reservation, snapshot.limit, snapshot.used, snapshot.reserved)
	if err != nil {
		return sanitizePostgresAttachmentError(err)
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

// requireMessageAggregate locks canonical descriptor rows in stable part-path
// order before any binding, blob, or quota mutation. The descriptor table has
// one row per MIME part; binding existence selects current authorization scope
// without multiplying a part that appears in several logical mailboxes. At
// claim time, unresolved siblings are intentionally omitted from the exact
// message aggregate: their claims still reserve the full account-level bound,
// while the message ceiling is checked with authenticated actual bytes at
// finalization.
func (l *postgresAttachmentLedger) requireMessageAggregate(ctx context.Context, tx pgx.Tx, ref AttachmentRef, candidateSize uint64, finalizing bool) error {
	if finalizing && candidateSize > maxAttachmentBytes {
		return ErrInvalid
	}
	rows, err := tx.Query(ctx, `SELECT attachment.part_id,attachment.hydrated,attachment.actual_size
		FROM node_attachments AS attachment
		WHERE attachment.account_id=$1 AND attachment.message_id=$2
			AND (attachment.part_id=$3 OR EXISTS (
				SELECT 1 FROM node_attachment_bindings AS binding
				WHERE binding.account_id=attachment.account_id AND binding.message_id=attachment.message_id
					AND binding.part_id=attachment.part_id
			))
		ORDER BY attachment.part_id FOR UPDATE OF attachment`, ref.account.String(), string(ref.messageID), ref.partPath)
	if err != nil {
		return sanitizePostgresAttachmentError(err)
	}
	defer rows.Close()
	var total uint64
	var candidateFound bool
	for rows.Next() {
		var part string
		var hydrated bool
		var actual *int64
		if err := rows.Scan(&part, &hydrated, &actual); err != nil {
			return sanitizePostgresAttachmentError(err)
		}
		var size uint64
		if part == ref.partPath {
			candidateFound = true
			if finalizing {
				size = candidateSize
			} else if hydrated {
				if actual == nil || *actual < 0 || uint64(*actual) > maxAttachmentBytes {
					return ErrCorrupt
				}
				size = uint64(*actual)
			} else if actual != nil {
				return ErrCorrupt
			}
		} else if hydrated {
			if actual == nil || *actual < 0 || uint64(*actual) > maxAttachmentBytes {
				return ErrCorrupt
			}
			size = uint64(*actual)
		} else if actual != nil {
			return ErrCorrupt
		}
		if size > maxMessageAttachmentBytes-total {
			return ErrQuotaExceeded
		}
		total += size
	}
	if err := rows.Err(); err != nil {
		return sanitizePostgresAttachmentError(err)
	}
	if !candidateFound {
		return ErrNotFound
	}
	return nil
}

type postgresDescriptor struct {
	generation uint64
	state      AttachmentState
	actualSize uint64
	hydrated   bool
	part       provider.PartDescriptor
}

func (l *postgresAttachmentLedger) lockDescriptor(ctx context.Context, tx pgx.Tx, ref AttachmentRef) (postgresDescriptor, error) {
	var result postgresDescriptor
	var generation int64
	var actual *int64
	var declared int64
	var hydrated bool
	var state string
	err := tx.QueryRow(ctx, `SELECT attachment.descriptor_generation,attachment.actual_size,attachment.hydrated,
		COALESCE(binding.state,'remote'),attachment.filename,attachment.mime,attachment.disposition,attachment.content_id,attachment.size
		FROM node_attachments AS attachment LEFT JOIN node_attachment_bindings AS binding
		ON binding.account_id=attachment.account_id AND binding.logical_mailbox=$2 AND binding.message_id=attachment.message_id AND binding.part_id=attachment.part_id
		WHERE attachment.account_id=$1 AND attachment.message_id=$3 AND attachment.part_id=$4 FOR UPDATE OF attachment`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath).Scan(
		&generation, &actual, &hydrated, &state, &result.part.Filename, &result.part.MIMEType, &result.part.Disposition, &result.part.ContentID, &declared)
	if errors.Is(err, pgx.ErrNoRows) {
		return postgresDescriptor{}, ErrNotFound
	}
	if err != nil || generation < 1 || uint64(generation) > math.MaxInt64 {
		return postgresDescriptor{}, ErrCorrupt
	}
	if hydrated && actual == nil {
		return postgresDescriptor{}, ErrCorrupt
	}
	if declared < 0 {
		return postgresDescriptor{}, ErrCorrupt
	}
	result.generation = uint64(generation)
	result.state = AttachmentState(state)
	result.hydrated = hydrated
	result.part.DeclaredSize = uint64(declared)
	if actual != nil {
		if *actual < 0 {
			return postgresDescriptor{}, ErrCorrupt
		}
		result.actualSize = uint64(*actual)
	}
	result.part.Path = ref.partPath
	return result, nil
}

type postgresBinding struct {
	exists     bool
	generation uint64
	state      AttachmentState
	token      []byte
	leaseUntil time.Time
	reserved   uint64
}

func (l *postgresAttachmentLedger) lockBinding(ctx context.Context, tx pgx.Tx, ref AttachmentRef) (postgresBinding, error) {
	var result postgresBinding
	var state string
	var lease *time.Time
	var generation, reserved int64
	err := tx.QueryRow(ctx, `SELECT descriptor_generation,state,claim_token,lease_expires_at,reserved_bytes FROM node_attachment_bindings
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4 FOR UPDATE`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath).Scan(&generation, &state, &result.token, &lease, &reserved)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return postgresBinding{}, sanitizePostgresAttachmentError(err)
	}
	if generation < 1 || reserved < 0 {
		return postgresBinding{}, ErrCorrupt
	}
	result.exists = true
	result.generation = uint64(generation)
	result.state = AttachmentState(state)
	result.reserved = uint64(reserved)
	if lease != nil {
		result.leaseUntil = *lease
	}
	return result, nil
}

type capturedPartSource struct {
	request         provider.PartRequest
	providerMailbox string
	epoch           uint64
	rawID           string
	revision        uint64
}

func (l *postgresAttachmentLedger) capturePartSource(ctx context.Context, tx pgx.Tx, ref AttachmentRef) (capturedPartSource, error) {
	var result capturedPartSource
	var epoch int64
	var revision int64
	err := tx.QueryRow(ctx, `SELECT membership.provider_mailbox_id,membership.epoch,membership.raw_id,provider.projection_revision
		FROM node_memberships AS membership JOIN node_provider_mailboxes AS provider
		ON provider.account_id=membership.account_id AND provider.logical_mailbox=membership.logical_mailbox
			AND provider.provider_mailbox_id=membership.provider_mailbox_id AND provider.epoch=membership.epoch AND provider.active
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.message_id=$3
		ORDER BY membership.provider_mailbox_id,membership.epoch DESC,membership.raw_id LIMIT 1 FOR SHARE`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID)).Scan(&result.providerMailbox, &epoch, &result.rawID, &revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return capturedPartSource{}, ErrNotFound
	}
	if err != nil || epoch < 1 || revision < 0 || uint64(epoch) > math.MaxInt64 || uint64(revision) > math.MaxInt64 {
		return capturedPartSource{}, ErrCorrupt
	}
	result.epoch = uint64(epoch)
	result.revision = uint64(revision)
	result.request = provider.PartRequest{Ref: provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: ref.logicalMailbox, Provider: mail.ProviderMailbox{ID: result.providerMailbox, Epoch: result.epoch}}, RawID: result.rawID}, Path: ref.partPath}
	return result, nil
}

func (l *postgresAttachmentLedger) randomClaimToken() (claimToken, error) {
	var token claimToken
	if _, err := io.ReadFull(l.entropy, token.bytes[:]); err != nil {
		return claimToken{}, ErrUnavailable
	}
	return token, nil
}

func (l *postgresAttachmentLedger) transact(ctx context.Context, fn func(pgx.Tx) error) error {
	for attempt := 0; attempt < 8; attempt++ {
		tx, err := l.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
		if err != nil {
			return sanitizeAttachmentDependency(ErrUnavailable, "ledger-begin", err)
		}
		err = fn(tx)
		if err == nil {
			err = tx.Commit(ctx)
		} else {
			_ = tx.Rollback(ctx)
		}
		if !attachmentRetryable(err) || attempt == 7 {
			return sanitizePostgresAttachmentError(err)
		}
		if err := waitAttachmentRetry(ctx, attempt); err != nil {
			return err
		}
	}
	return ErrUnavailable
}

func waitAttachmentRetry(ctx context.Context, attempt int) error {
	delay := time.Duration(attempt+1) * 5 * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func attachmentRetryable(err error) bool {
	var database *pgconn.PgError
	if errors.As(err, &database) {
		return database.Code == "40001" || database.Code == "40P01"
	}
	var detail *operationError
	return errors.As(err, &detail) && detail != nil && attachmentRetryable(detail.cause)
}

func sanitizePostgresAttachmentError(err error) error {
	if err == nil || errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotHydrated) || errors.Is(err, ErrQuotaExceeded) || errors.Is(err, ErrQuotaBelowUsage) || errors.Is(err, ErrConflict) || errors.Is(err, ErrCorrupt) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var database *pgconn.PgError
	if !errors.As(err, &database) {
		return sanitized(ErrUnavailable, "ledger", err)
	}
	switch database.Code {
	case "23503":
		return ErrNotFound
	case "23505", "23514", "22001", "22003", "22021", "22P02", "54000":
		return ErrConflict
	default:
		return sanitized(ErrUnavailable, "ledger", err)
	}
}

var _ attachmentLedger = (*postgresAttachmentLedger)(nil)
var _ attachmentMaintenanceLedger = (*postgresAttachmentLedger)(nil)
var _ contextRecordPublishedLedger = (*postgresAttachmentLedger)(nil)
