package attachment

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestAttachmentObjectKeyIsFrozenAcrossBackends keeps the opaque BlobKey-to-
// storage mapping independent of adapter implementation. A filesystem maps
// these components descriptor-relatively; S3 uses the exact same logical key.
func TestAttachmentObjectKeyIsFrozenAcrossBackends(t *testing.T) {
	key := testBlobKey(0x40)
	const want = "plainpost/attachments/v1/40/404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f.blob"
	if got := attachmentObjectStorageKey(key); got != want {
		t.Fatal("attachment object key did not match the frozen opaque layout")
	}
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: newRecordingS3Client(),
	})
	if err != nil || store.objectKey(key) != want {
		t.Fatal("S3 adapter did not use the frozen attachment object key")
	}
	if parsed, ok := parseAttachmentObjectStorageKey(want); !ok || parsed != key {
		t.Fatal("attachment object key parser did not round-trip the frozen layout")
	}
	for _, invalid := range []string{
		"plainpost/v1/blobs/40/404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f",
		"plainpost/attachments/v1/40/404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f.ppab",
		"plainpost/attachments/v1/41/404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f.blob",
		"plainpost/attachments/v1/40/404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5F.blob",
	} {
		if _, ok := parseAttachmentObjectStorageKey(invalid); ok {
			t.Fatal("attachment object key parser accepted a non-frozen layout")
		}
	}
}

func TestFilesystemObjectStorageUsesFrozenKeyComponents(t *testing.T) {
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("construct filesystem store")
	}
	defer store.Close()
	limit, err := NewStageLimit(1)
	if err != nil {
		t.Fatal("construct exact test stage limit")
	}
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("begin test stage")
	}
	if _, err := stage.Write([]byte{1}); err != nil {
		t.Fatal("write test ciphertext stage")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("seal test ciphertext stage")
	}
	key := testBlobKey(0x40)
	if _, err := stage.Commit(context.Background(), key); err != nil {
		t.Fatal("commit filesystem test stage")
	}
	path := filepath.Join(root, "plainpost", "attachments", "v1", "40", "404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f.blob")
	if _, err := os.Stat(path); err != nil {
		t.Fatal("filesystem adapter did not map the frozen key descriptor-relatively")
	}
}
