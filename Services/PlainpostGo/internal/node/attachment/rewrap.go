package attachment

import (
	"context"
	"encoding/binary"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Wrap-root rotation (crypto-ops hygiene design §2.3). The locator key names
// blobs and is never rotated; the wrap root seals only their data keys. A
// rotation mints wrap generation n+1, rewraps every stored wrapper from n to
// n+1 (the blobs are not re-encrypted, and their IDs do not change), then
// drops n. Each wrapper names its generation, so the rewrap resumes from
// whatever a crash left: calling RotateWrapRoot again continues it.

// rewrapBatchSize is the most wrappers one rewrap transaction replaces
// (tests lower it).
var rewrapBatchSize = 200

// attachmentRootRotator is the root provider's rotation half.
type attachmentRootRotator interface {
	mintWrapGeneration(context.Context, identity.AccountID) (attachmentRoots, error)
	dropWrapGeneration(context.Context, identity.AccountID, uint64) (attachmentRoots, error)
}

// attachmentRewrapLedger lists and replaces stored wrappers by generation.
type attachmentRewrapLedger interface {
	// staleWrappers returns up to limit wrappers of account not under
	// generation, after the cursors: canonical wrappers of blobs past
	// publishing, then reference wrappers of available bindings. A
	// publishing blob's or hydrating binding's wrapper belongs to an
	// in-flight publication, which compares it, so it is not rewrapped; it
	// ends with its claim.
	staleWrappers(ctx context.Context, account identity.AccountID, generation uint64, after rewrapCursor, limit int) ([]rewrapBlob, []rewrapReference, error)
	// replaceWrappers writes each replacement over the wrapper it was made
	// from, in one transaction; a row whose wrapper changed meanwhile is
	// left as it is. It returns how many it replaced.
	replaceWrappers(ctx context.Context, account identity.AccountID, blobs []rewrapBlob, references []rewrapReference) (int, error)
	// wrappersNotUnder counts every stored wrapper of account not under
	// generation, in-flight ones included.
	wrappersNotUnder(ctx context.Context, account identity.AccountID, generation uint64) (int64, error)
}

type rewrapCursor struct {
	blob      []byte           // last blob_id visited; nil: from the start
	reference *referenceCursor // last binding visited; nil: from the start
	blobsDone bool
}

// referenceCursor is a binding's key after account_id.
type referenceCursor struct {
	mailbox       []byte
	message, part string
}

type rewrapBlob struct {
	blob             BlobKey
	envelope         blobEnvelope
	old, replacement canonicalWrapper
}

type rewrapReference struct {
	ref              AttachmentRef
	generation       uint64
	blob             BlobKey
	envelope         blobEnvelope
	old, replacement referenceWrapper
}

// RotationResult says how far RotateWrapRoot got.
type RotationResult struct {
	// Generation is the current wrap generation after the call.
	Generation uint64
	// Rewrapped counts the wrappers this call rewrapped.
	Rewrapped int
	// Done is true when the previous generation was dropped. When false,
	// wrappers under it remain (an in-flight publication, or one that did
	// not open); a later call continues.
	Done bool
}

// RotateWrapRoot rotates the attachment wrap root of account, whose
// maintenance this repository runs, or continues an unfinished rotation.
func (r *Repository) RotateWrapRoot(ctx context.Context, account identity.AccountID) (RotationResult, error) {
	if r == nil || ctx == nil || account.IsZero() {
		return RotationResult{}, ErrInvalid
	}
	rotator, ok := r.roots.(attachmentRootRotator)
	ledger, ledgerOK := r.ledger.(attachmentRewrapLedger)
	if !ok || !ledgerOK {
		return RotationResult{}, ErrUnavailable
	}
	owned, err := r.ownedSubkeys(account)
	if err != nil {
		return RotationResult{}, err
	}
	wipeAttachmentSubkeys(&owned)
	keys, err := r.installRoots(account, func() (attachmentRoots, error) { return rotator.mintWrapGeneration(ctx, account) })
	if err != nil {
		return RotationResult{}, err
	}
	result := RotationResult{Generation: keys.current.generation}
	previous := keys.previous.generation
	wipeAttachmentSubkeys(&keys)
	if previous == 0 {
		result.Done = true
		return result, nil
	}
	skipped := false
	var cursor rewrapCursor
	for {
		n, more, skip, err := r.rewrapBatch(ctx, ledger, account, &cursor)
		result.Rewrapped += n
		skipped = skipped || skip
		if err != nil {
			return result, err
		}
		if !more {
			break
		}
	}
	if skipped {
		return result, nil
	}
	// Drop n only once no wrapper names it. Holding wrapMu, no new wrapper
	// is being made under n while the count and the drop run.
	r.wrapMu.Lock()
	defer r.wrapMu.Unlock()
	remaining, err := ledger.wrappersNotUnder(ctx, account, result.Generation)
	if err != nil || remaining != 0 {
		return result, err
	}
	keys, err = r.installRootsLocked(account, func() (attachmentRoots, error) {
		return rotator.dropWrapGeneration(ctx, account, previous)
	})
	if err != nil {
		return result, err
	}
	wipeAttachmentSubkeys(&keys)
	result.Done = true
	return result, nil
}

// rewrapBatch rewraps one batch after cursor and advances it. more is false
// once both tables are walked; skipped is true when a wrapper did not open
// (it stays under its generation, so the drop waits).
func (r *Repository) rewrapBatch(ctx context.Context, ledger attachmentRewrapLedger, account identity.AccountID, cursor *rewrapCursor) (rewrapped int, more, skipped bool, err error) {
	keys, err := r.ownedSubkeys(account)
	if err != nil {
		return 0, false, false, err
	}
	defer wipeAttachmentSubkeys(&keys)
	blobs, references, err := ledger.staleWrappers(ctx, account, keys.current.generation, *cursor, rewrapBatchSize)
	if err != nil {
		return 0, false, false, err
	}
	if !cursor.blobsDone && len(blobs) < rewrapBatchSize {
		cursor.blobsDone = true
	}
	more = len(blobs)+len(references) == rewrapBatchSize
	// rewrap opens one wrapper and seals its data key under the current
	// generation; ok is false for a wrapper that does not open.
	rewrap := func(unwrap func() ([32]byte, error), envelope blobEnvelope, wrap func(*blobCandidate, [12]byte) error) (bool, error) {
		dataKey, err := unwrap()
		if errors.Is(err, ErrCorrupt) || errors.Is(err, ErrUnavailable) {
			skipped = true
			return false, nil
		}
		if err != nil {
			return false, err
		}
		candidate := blobCandidate{dataKey: dataKey, objectID: envelope.objectID, noncePrefix: envelope.noncePrefix}
		wipeBytes(dataKey[:])
		defer candidate.wipe()
		nonce, err := randomNonce(r.entropy)
		if err != nil {
			return false, err
		}
		return true, wrap(&candidate, nonce)
	}
	var blobOut []rewrapBlob
	for _, item := range blobs {
		cursor.blob = item.blob.bytes[:]
		ok, err := rewrap(func() ([32]byte, error) {
			return unwrapCanonicalDataKey(keys, account, item.blob, item.envelope, item.old)
		}, item.envelope, func(candidate *blobCandidate, nonce [12]byte) (err error) {
			item.replacement, err = wrapCanonicalDataKey(keys.current, account, item.blob, item.envelope, candidate, nonce)
			return err
		})
		if err != nil {
			return 0, false, skipped, err
		}
		if ok {
			blobOut = append(blobOut, item)
		}
	}
	var referenceOut []rewrapReference
	for _, item := range references {
		cursor.reference = &referenceCursor{mailbox: item.ref.logicalMailbox.Bytes(), message: string(item.ref.messageID), part: item.ref.partPath}
		ok, err := rewrap(func() ([32]byte, error) {
			return unwrapReferenceDataKey(keys, item.ref, item.generation, item.blob, item.envelope, item.old)
		}, item.envelope, func(candidate *blobCandidate, nonce [12]byte) (err error) {
			item.replacement, err = wrapReferenceDataKey(keys.current, item.ref, item.generation, item.blob, item.envelope, candidate, nonce)
			return err
		})
		if err != nil {
			return 0, false, skipped, err
		}
		if ok {
			referenceOut = append(referenceOut, item)
		}
	}
	if len(blobOut)+len(referenceOut) == 0 {
		return 0, more, skipped, nil
	}
	// Under wrapMu, so the drop's count never runs between this batch's read
	// and its write.
	r.wrapMu.Lock()
	n, err := ledger.replaceWrappers(ctx, account, blobOut, referenceOut)
	r.wrapMu.Unlock()
	return n, more, skipped, err
}

// installRoots stores a rotation step (store returns the roots as stored),
// derives their keys and installs them, with wrapMu held.
func (r *Repository) installRoots(account identity.AccountID, store func() (attachmentRoots, error)) (attachmentSubkeys, error) {
	r.wrapMu.Lock()
	defer r.wrapMu.Unlock()
	return r.installRootsLocked(account, store)
}

func (r *Repository) installRootsLocked(account identity.AccountID, store func() (attachmentRoots, error)) (attachmentSubkeys, error) {
	roots, err := store()
	if err != nil {
		return attachmentSubkeys{}, err
	}
	keys, err := deriveAttachmentSubkeys(roots)
	roots.wipe()
	if err != nil {
		return attachmentSubkeys{}, err
	}
	// The repository keeps its own copy; the caller wipes the one returned.
	if err := r.replaceKeyMaterial(account, keys); err != nil {
		wipeAttachmentSubkeys(&keys)
		return attachmentSubkeys{}, err
	}
	return keys, nil
}

func wrapGenerationPrefix(generation uint64) []byte {
	return binary.BigEndian.AppendUint64(nil, generation)
}

func (l *postgresAttachmentLedger) staleWrappers(ctx context.Context, account identity.AccountID, generation uint64, after rewrapCursor, limit int) ([]rewrapBlob, []rewrapReference, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if account.IsZero() || generation == 0 || limit <= 0 {
		return nil, nil, ErrInvalid
	}
	prefix := wrapGenerationPrefix(generation)
	var blobs []rewrapBlob
	if !after.blobsDone {
		rows, err := l.pool.Query(ctx, `SELECT blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,object_id,nonce_prefix,
			canonical_wrap_nonce,canonical_wrapped_data_key FROM node_attachment_blobs
			WHERE account_id=$1 AND state<>'publishing' AND substring(canonical_wrapped_data_key from 1 for 8)<>$2
				AND ($3::bytea IS NULL OR blob_id>$3) ORDER BY blob_id LIMIT $4`, account.String(), prefix, after.blob, limit)
		if err != nil {
			return nil, nil, sanitizePostgresAttachmentError(err)
		}
		for rows.Next() {
			var item rewrapBlob
			var blobID, plaintextDigest, ciphertextDigest, objectID, noncePrefix, nonce, wrapped []byte
			var plaintextSize, ciphertextSize int64
			if err := rows.Scan(&blobID, &plaintextDigest, &plaintextSize, &ciphertextDigest, &ciphertextSize, &objectID, &noncePrefix, &nonce, &wrapped); err != nil {
				rows.Close()
				return nil, nil, sanitizePostgresAttachmentError(err)
			}
			if !fillEnvelope(&item.envelope, plaintextDigest, plaintextSize, ciphertextDigest, ciphertextSize, objectID, noncePrefix) ||
				len(blobID) != 32 || len(nonce) != 12 || len(wrapped) != wrappedKeySize {
				rows.Close()
				return nil, nil, ErrCorrupt
			}
			copy(item.blob.bytes[:], blobID)
			copy(item.old.nonce[:], nonce)
			copy(item.old.ciphertext[:], wrapped)
			blobs = append(blobs, item)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, sanitizePostgresAttachmentError(err)
		}
		if len(blobs) == limit {
			return blobs, nil, nil
		}
	}
	var afterMailbox []byte
	var afterMessage, afterPart string
	if after.reference != nil {
		afterMailbox, afterMessage, afterPart = after.reference.mailbox, after.reference.message, after.reference.part
	}
	rows, err := l.pool.Query(ctx, `SELECT binding.logical_mailbox,binding.message_id,binding.part_id,binding.descriptor_generation,
			binding.ref_wrap_nonce,binding.ref_wrapped_data_key,
			blob.blob_id,blob.plaintext_digest,blob.plaintext_size,blob.ciphertext_digest,blob.ciphertext_size,blob.object_id,blob.nonce_prefix
		FROM node_attachment_bindings AS binding
		JOIN node_attachment_blobs AS blob ON blob.account_id=binding.account_id AND blob.blob_id=binding.blob_id
		WHERE binding.account_id=$1 AND binding.state='available' AND substring(binding.ref_wrapped_data_key from 1 for 8)<>$2
			AND ($3::bytea IS NULL OR (binding.logical_mailbox,binding.message_id COLLATE "C",binding.part_id COLLATE "C")>($3,$4::text COLLATE "C",$5::text COLLATE "C"))
		ORDER BY binding.logical_mailbox,binding.message_id COLLATE "C",binding.part_id COLLATE "C" LIMIT $6`,
		account.String(), prefix, afterMailbox, afterMessage, afterPart, limit-len(blobs))
	if err != nil {
		return nil, nil, sanitizePostgresAttachmentError(err)
	}
	defer rows.Close()
	var references []rewrapReference
	for rows.Next() {
		var item rewrapReference
		var mailbox, nonce, wrapped, blobID, plaintextDigest, ciphertextDigest, objectID, noncePrefix []byte
		var message, part string
		var generationValue, plaintextSize, ciphertextSize int64
		if err := rows.Scan(&mailbox, &message, &part, &generationValue, &nonce, &wrapped,
			&blobID, &plaintextDigest, &plaintextSize, &ciphertextDigest, &ciphertextSize, &objectID, &noncePrefix); err != nil {
			return nil, nil, sanitizePostgresAttachmentError(err)
		}
		logical, mailboxErr := identity.NewLogicalMailboxID(mailbox)
		ref, refErr := NewAttachmentRef(account, logical, mail.MessageID(message), part)
		if mailboxErr != nil || refErr != nil || generationValue < 1 || len(nonce) != 12 || len(wrapped) != wrappedKeySize || len(blobID) != 32 ||
			!fillEnvelope(&item.envelope, plaintextDigest, plaintextSize, ciphertextDigest, ciphertextSize, objectID, noncePrefix) {
			return nil, nil, ErrCorrupt
		}
		item.ref, item.generation = ref, uint64(generationValue)
		copy(item.blob.bytes[:], blobID)
		copy(item.old.nonce[:], nonce)
		copy(item.old.ciphertext[:], wrapped)
		references = append(references, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, sanitizePostgresAttachmentError(err)
	}
	return blobs, references, nil
}

func fillEnvelope(envelope *blobEnvelope, plaintextDigest []byte, plaintextSize int64, ciphertextDigest []byte, ciphertextSize int64, objectID, noncePrefix []byte) bool {
	if len(plaintextDigest) != 32 || len(ciphertextDigest) != 32 || len(objectID) != 32 || len(noncePrefix) != 4 ||
		plaintextSize < 0 || ciphertextSize < 0 || uint64(plaintextSize) > maxAttachmentBytes || uint64(ciphertextSize) > maxCiphertextBytes {
		return false
	}
	copy(envelope.plaintextDigest[:], plaintextDigest)
	copy(envelope.ciphertextDigest[:], ciphertextDigest)
	copy(envelope.objectID[:], objectID)
	copy(envelope.noncePrefix[:], noncePrefix)
	envelope.plaintextSize, envelope.ciphertextSize = uint64(plaintextSize), uint64(ciphertextSize)
	return envelope.valid()
}

func (l *postgresAttachmentLedger) replaceWrappers(ctx context.Context, account identity.AccountID, blobs []rewrapBlob, references []rewrapReference) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var replaced int
	err := l.transact(ctx, func(tx pgx.Tx) error {
		replaced = 0
		for _, item := range blobs {
			tag, err := tx.Exec(ctx, `UPDATE node_attachment_blobs SET canonical_wrap_nonce=$3,canonical_wrapped_data_key=$4,updated_at=clock_timestamp()
				WHERE account_id=$1 AND blob_id=$2 AND state<>'publishing' AND canonical_wrap_nonce=$5 AND canonical_wrapped_data_key=$6`,
				account.String(), item.blob.bytes[:], item.replacement.nonce[:], item.replacement.ciphertext[:], item.old.nonce[:], item.old.ciphertext[:])
			if err != nil {
				return err
			}
			replaced += int(tag.RowsAffected())
		}
		for _, item := range references {
			tag, err := tx.Exec(ctx, `UPDATE node_attachment_bindings SET ref_wrap_nonce=$6,ref_wrapped_data_key=$7,updated_at=clock_timestamp()
				WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4 AND descriptor_generation=$5 AND state='available'
					AND ref_wrap_nonce=$8 AND ref_wrapped_data_key=$9`,
				account.String(), item.ref.logicalMailbox.Bytes(), string(item.ref.messageID), item.ref.partPath, int64(item.generation),
				item.replacement.nonce[:], item.replacement.ciphertext[:], item.old.nonce[:], item.old.ciphertext[:])
			if err != nil {
				return err
			}
			replaced += int(tag.RowsAffected())
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return replaced, nil
}

func (l *postgresAttachmentLedger) wrappersNotUnder(ctx context.Context, account identity.AccountID, generation uint64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	prefix := wrapGenerationPrefix(generation)
	var count int64
	err := l.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM node_attachment_blobs WHERE account_id=$1 AND substring(canonical_wrapped_data_key from 1 for 8)<>$2)
		+ (SELECT count(*) FROM node_attachment_bindings WHERE account_id=$1 AND (
			(ref_wrapped_data_key IS NOT NULL AND substring(ref_wrapped_data_key from 1 for 8)<>$2)
			OR (publishing_ref_wrapped_data_key IS NOT NULL AND substring(publishing_ref_wrapped_data_key from 1 for 8)<>$2)))`,
		account.String(), prefix).Scan(&count)
	if err != nil {
		return 0, sanitizePostgresAttachmentError(err)
	}
	return count, nil
}

var (
	_ attachmentRewrapLedger = (*postgresAttachmentLedger)(nil)
	_ attachmentRootRotator  = (*secretAttachmentRootProvider)(nil)
)
