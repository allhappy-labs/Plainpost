// Package attachment owns lazy, authenticated Sync Node attachment bytes.
//
// Its caller interface is deliberately small. Provider selection, durable
// claims, quota, content addressing, encryption, publication, recovery, and
// backend operations stay behind this module's seam.
package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"sort"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// managedScanCursorMaximumBytes bounds opaque backend continuation state before
// it reaches the durable ledger.  It is deliberately much smaller than any
// object payload and is not a caller-visible BlobStore value.
const managedScanCursorMaximumBytes = 4096

// managedScanPager is an optional private continuation capability for the
// repository reconciler. BlobStore stays frozen: callers can neither choose a
// scan position nor learn a backend listing marker. A non-empty returned
// cursor resumes strictly after the last entry handed to policy; an empty
// cursor means the complete backend namespace was reached and the next pass
// starts again at its beginning.
type managedScanPager interface {
	managedScanScope() [32]byte
	visitManagedPage(context.Context, []byte, uint64, func(ManagedEntry) error) ([]byte, error)
}

func validManagedScanCursor(cursor []byte) bool {
	return len(cursor) <= managedScanCursorMaximumBytes
}

// managedScannerScope keeps a configured backend identity out of object keys,
// logs, and public APIs while preventing one durable cursor from being reused
// across distinct filesystem roots or S3 configurations.
func managedScannerScope(kind string, values ...[]byte) [32]byte {
	hash := sha256.New()
	_, _ = hash.Write([]byte("plainpost attachment managed scanner v1\x00"))
	_, _ = hash.Write([]byte(kind))
	for _, value := range values {
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write(value)
	}
	var result [32]byte
	copy(result[:], hash.Sum(nil))
	return result
}

// managedEntryCursor is the common opaque ordering token for adapters whose
// managed namespace can be represented by the frozen ManagedEntry values. S3
// uses its native list markers for multipart continuation, but filesystem and
// memory stores use this stable token. Receipts and creation times are omitted:
// receipts change on each visit and creation time is policy evidence rather
// than entry identity.
func managedEntryCursor(entry ManagedEntry) ([]byte, error) {
	if entry.kind != managedStage && entry.kind != managedObject && entry.kind != managedMultipart {
		return nil, ErrInvalid
	}
	cursor := make([]byte, 0, 1+32+16+len(entry.obj.version)+1)
	cursor = append(cursor, byte(entry.kind))
	switch entry.kind {
	case managedStage:
		if entry.id == (StageID{}) {
			return nil, ErrInvalid
		}
		cursor = append(cursor, make([]byte, 32)...)
		cursor = append(cursor, entry.id.bytes[:]...)
	case managedObject:
		if entry.obj.key == (BlobKey{}) || !validBackendVersion(entry.obj.version) || entry.obj.ciphertextSize > maxCiphertextBytes {
			return nil, ErrInvalid
		}
		cursor = append(cursor, entry.obj.key.bytes[:]...)
		cursor = append(cursor, make([]byte, 16)...)
	case managedMultipart:
		if entry.id == (StageID{}) || entry.blob == (BlobKey{}) {
			return nil, ErrInvalid
		}
		cursor = append(cursor, entry.blob.bytes[:]...)
		cursor = append(cursor, entry.id.bytes[:]...)
	}
	cursor = append(cursor, entry.obj.version...)
	cursor = append(cursor, 0)
	if !validManagedScanCursor(cursor) {
		return nil, ErrInvalid
	}
	return cursor, nil
}

func validManagedEntryCursor(cursor []byte) bool {
	if !validManagedScanCursor(cursor) || len(cursor) < 1+32+16+1 || cursor[len(cursor)-1] != 0 {
		return false
	}
	switch managedKind(cursor[0]) {
	case managedStage, managedObject, managedMultipart:
	default:
		return false
	}
	return validBackendVersion(string(cursor[1+32+16 : len(cursor)-1]))
}

func sortManagedEntries(entries []ManagedEntry) error {
	for _, entry := range entries {
		_, err := managedEntryCursor(entry)
		if err != nil {
			return err
		}
	}
	sort.SliceStable(entries, func(left, right int) bool {
		leftCursor, _ := managedEntryCursor(entries[left])
		rightCursor, _ := managedEntryCursor(entries[right])
		return bytes.Compare(leftCursor, rightCursor) < 0
	})
	return nil
}

type AttachmentRepository interface {
	Hydrate(context.Context, AttachmentRef) (AttachmentInfo, error)
	Open(context.Context, AttachmentRef) (AttachmentReader, error)
}

type AttachmentReader interface {
	io.ReadCloser
	Size() uint64
	SHA256() ([32]byte, bool)
}

// PartSource is the Task 5-owned provider-session adapter. The attachment
// repository never owns, creates, or bypasses a provider session.
type PartSource interface {
	FetchPart(context.Context, identity.LogicalMailboxID, provider.PartRequest) (provider.FetchedPart, error)
}

// BlobStore is the ciphertext-only backend seam. Its values are opaque so a
// caller cannot select a path, S3 key, version token, or staging name.
type BlobStore interface {
	Begin(context.Context, StageLimit) (BlobStage, error)
	Resume(context.Context, StageID) (BlobStage, error)
	Open(context.Context, StoredObject) (io.ReadCloser, error)
	Check(context.Context, StoredObject) (ObjectInfo, error)
	Delete(context.Context, StoredObject) error
	VisitManaged(context.Context, func(ManagedEntry) error) error
	Discard(context.Context, ManagedEntry) error
	// DeleteNamespace deletes ns, which must be the store's own tenant
	// namespace, whole: every object (each version, on S3), every stage and
	// upload, and the namespace's own directories. It refuses
	// InstallationNamespace, the zero Namespace and any other namespace
	// (ErrInvalid). It is idempotent, and the store is closed afterwards.
	// Only a tenant's erase calls it.
	DeleteNamespace(ctx context.Context, ns Namespace) error
}

// deleteManagedEntries deletes everything store's managed listing yields:
// objects through Delete, stages and uploads through Discard. Entries that
// are already gone count as deleted.
func deleteManagedEntries(ctx context.Context, store BlobStore) error {
	var entries []ManagedEntry
	if err := store.VisitManaged(ctx, func(entry ManagedEntry) error {
		entries = append(entries, entry)
		return nil
	}); err != nil {
		return err
	}
	for _, entry := range entries {
		var err error
		if entry.kind == managedObject {
			err = store.Delete(ctx, entry.obj)
		} else {
			err = store.Discard(ctx, entry)
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}

type BlobStage interface {
	ID() StageID
	Write([]byte) (int, error)
	Seal(context.Context) (StageInfo, error)
	Commit(context.Context, BlobKey) (StoredObject, error)
	Abort(context.Context) error
}
