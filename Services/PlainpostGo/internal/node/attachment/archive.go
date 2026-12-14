package attachment

import (
	"context"
	"errors"
	"io"
)

// MaxArchiveObjectBytes bounds one object of a tenant archive: the largest
// ciphertext a blob row (node_attachment_blobs.ciphertext_size) may record.
const MaxArchiveObjectBytes = maxCiphertextBytes

// ArchiveObject is one committed object of a tenant's namespace as a tenant
// archive carries it (package tenantexport). It is named by the blob row that
// records it, never by a backend listing, so an export carries exactly the
// objects the tenant's rows reference.
type ArchiveObject struct{ object StoredObject }

// NewArchiveObject is the object a blob row records: its blob ID (32 bytes),
// backend version and ciphertext size.
func NewArchiveObject(blobID []byte, version string, ciphertextSize uint64) (ArchiveObject, error) {
	if len(blobID) != len(BlobKey{}.bytes) {
		return ArchiveObject{}, ErrInvalid
	}
	var key BlobKey
	copy(key.bytes[:], blobID)
	object, err := newStoredObject(key, version, ciphertextSize)
	if err != nil {
		return ArchiveObject{}, err
	}
	return ArchiveObject{object: object}, nil
}

// Name is the object's name in an archive, relative to its namespace:
// "<shard>/<hex>.blob". ParseArchiveObjectName accepts exactly these names.
func (o ArchiveObject) Name() string {
	shard, name, _ := attachmentObjectStorageComponents(o.object.key)
	return shard + "/" + name
}

// Size is the object's ciphertext size.
func (o ArchiveObject) Size() uint64 { return o.object.ciphertextSize }

func (ArchiveObject) String() string   { return "attachment archive object" }
func (ArchiveObject) GoString() string { return "attachment.ArchiveObject{}" }

// OpenArchiveObject opens o in store, which is the tenant's own namespace
// (attachment.TenantNamespace): a store reads only below its namespace.
func OpenArchiveObject(ctx context.Context, store BlobStore, o ArchiveObject) (io.ReadCloser, error) {
	if store == nil {
		return nil, ErrInvalid
	}
	return store.Open(ctx, o.object)
}

// parseArchiveObjectName accepts only the canonical "<shard>/<hex>.blob"
// name ArchiveObject.Name renders: no other path, no "..", no absolute or
// prefixed name, no upper-case hex, and never the zero blob ID.
func parseArchiveObjectName(name string) (BlobKey, bool) {
	key, ok := parseAttachmentObjectStorageKey(attachmentObjectStoragePrefix + name)
	if !ok || key == (BlobKey{}) || (ArchiveObject{object: StoredObject{key: key}}).Name() != name {
		return BlobKey{}, false
	}
	return key, true
}

// ValidArchiveObjectName reports whether name is a canonical archive object
// name.
func ValidArchiveObjectName(name string) bool {
	_, ok := parseArchiveObjectName(name)
	return ok
}

// RestoredObject is an archive object written into a store by
// RestoreArchiveObject.
type RestoredObject struct {
	object StoredObject
	digest [32]byte
}

// BlobID is the object's blob ID (node_attachment_blobs.blob_id).
func (o RestoredObject) BlobID() []byte { return append([]byte(nil), o.object.key.bytes[:]...) }

// CiphertextDigest and CiphertextSize are the SHA-256 and size of the bytes
// written, which the blob row must record.
func (o RestoredObject) CiphertextDigest() [32]byte { return o.digest }
func (o RestoredObject) CiphertextSize() uint64     { return o.object.ciphertextSize }

// Backend is the persisted backend kind and version of the written object
// (node_attachment_blobs.backend_kind and backend_version): the store that
// wrote it may differ from the one the archive came from.
func (o RestoredObject) Backend() (kind, version string, err error) {
	kind, ok := managedObjectBackend(o.object)
	if !ok {
		return "", "", ErrInvalid
	}
	return kind, o.object.version, nil
}

func (RestoredObject) String() string   { return "attachment restored object" }
func (RestoredObject) GoString() string { return "attachment.RestoredObject{}" }

// RestoreArchiveObject writes exactly size bytes of body into store as the
// object named name (a canonical archive object name). The bytes go through
// a stage, never memory. An existing object of the same name is a conflict
// (ErrConflict): a restore never overwrites.
func RestoreArchiveObject(ctx context.Context, store BlobStore, name string, size uint64, body io.Reader) (RestoredObject, error) {
	key, ok := parseArchiveObjectName(name)
	if store == nil || body == nil || !ok {
		return RestoredObject{}, ErrInvalid
	}
	limit, err := NewStageLimit(size)
	if err != nil {
		return RestoredObject{}, err
	}
	stage, err := store.Begin(ctx, limit)
	if err != nil {
		return RestoredObject{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = stage.Abort(context.WithoutCancel(ctx))
		}
	}()
	written, err := io.Copy(stage, io.LimitReader(body, int64(size)+1))
	if err != nil {
		return RestoredObject{}, err
	}
	if uint64(written) != size {
		return RestoredObject{}, ErrInvalid
	}
	info, err := stage.Seal(ctx)
	if err != nil {
		return RestoredObject{}, err
	}
	if info.ciphertextSize != size {
		return RestoredObject{}, ErrInvalid
	}
	object, err := stage.Commit(ctx, key)
	if err != nil {
		return RestoredObject{}, err
	}
	committed = true
	return RestoredObject{object: object, digest: info.ciphertextDigest}, nil
}

// DeleteRestoredObject deletes an object RestoreArchiveObject wrote, when
// the restore it belonged to failed. An object already gone is deleted.
func DeleteRestoredObject(ctx context.Context, store BlobStore, o RestoredObject) error {
	if store == nil {
		return ErrInvalid
	}
	if err := store.Delete(ctx, o.object); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

// NamespaceEmpty reports whether store's namespace holds nothing: no
// object, stage or upload. A restore writes only into an empty namespace.
func NamespaceEmpty(ctx context.Context, store BlobStore) (bool, error) {
	if store == nil {
		return false, ErrInvalid
	}
	errFound := errors.New("found")
	err := store.VisitManaged(ctx, func(ManagedEntry) error { return errFound })
	switch {
	case errors.Is(err, errFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}
