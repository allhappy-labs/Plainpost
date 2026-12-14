//go:build darwin || linux

package attachment

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"
)

// batchingS3Client adds multi-object delete to the recording client and counts
// both kinds of delete request.
type batchingS3Client struct {
	*recordingS3Client
	batchCalls, singleCalls int
	refuseBatch             bool
	failOne                 bool
}

func (c *batchingS3Client) DeleteObjects(_ context.Context, request s3DeleteObjectsRequest) ([]s3DeleteRequest, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.batchCalls++
	if c.refuseBatch {
		return nil, s3Failure{kind: s3FailureUnknown}
	}
	if len(request.objects) > s3MaxBatchDelete {
		return nil, s3Failure{kind: s3FailureCorrupt}
	}
	var failed []s3DeleteRequest
	for index, target := range request.objects {
		if c.failOne && index == 0 {
			failed = append(failed, target)
			continue
		}
		if object, found := c.objects[target.key]; found && object.version == target.version {
			delete(c.objects, target.key)
		}
	}
	c.failOne = false
	return failed, nil
}

func (c *batchingS3Client) DeleteObject(ctx context.Context, request s3DeleteRequest) error {
	c.mu.Lock()
	c.singleCalls++
	c.mu.Unlock()
	return c.recordingS3Client.DeleteObject(ctx, request)
}

// seedNamespaceObjects puts count object versions under store's prefix directly.
func seedNamespaceObjects(store *s3BlobStore, client *recordingS3Client, count int) {
	client.mu.Lock()
	defer client.mu.Unlock()
	for index := range count {
		var key BlobKey
		binary.BigEndian.PutUint64(key.bytes[:8], uint64(index)+1)
		client.objects[store.objectKey(key)] = recordedS3Object{version: fmt.Sprintf("v%08d", index), body: []byte("ciphertext"), created: time.Now().UTC()}
	}
}

// SEC-2: a tenant namespace is deleted in batches of up to 1,000 versions per
// request where the backend supports multi-object delete, instead of a delete and a
// version listing per object; a version a batch could not delete is retried alone.
func TestS3DeleteNamespaceBatchesObjectDeletes(t *testing.T) {
	client := &batchingS3Client{recordingS3Client: newRecordingS3Client(), failOne: true}
	ns := TenantNamespace(namespaceTestTenant(t, namespaceTestTenantA))
	store, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: ns.prefix(), stageRoot: testFilesystemRoot(t), client: client})
	if err != nil {
		t.Fatal(err)
	}
	seedNamespaceObjects(store, client.recordingS3Client, 2500)
	if err := store.DeleteNamespace(context.Background(), ns); err != nil {
		t.Fatalf("DeleteNamespace = %v", err)
	}
	if len(client.objects) != 0 {
		t.Fatalf("%d objects left", len(client.objects))
	}
	if client.batchCalls != 3 || client.singleCalls != 1 {
		t.Fatalf("batch requests %d, single deletes %d; want 3 batches and one retry of the failed version", client.batchCalls, client.singleCalls)
	}
}

// A backend that refuses multi-object delete gets one request per object, as before.
func TestS3DeleteNamespaceFallsBackToSingleDeletesWhenBatchesAreRefused(t *testing.T) {
	client := &batchingS3Client{recordingS3Client: newRecordingS3Client(), refuseBatch: true}
	ns := TenantNamespace(namespaceTestTenant(t, namespaceTestTenantA))
	store, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: ns.prefix(), stageRoot: testFilesystemRoot(t), client: client})
	if err != nil {
		t.Fatal(err)
	}
	seedNamespaceObjects(store, client.recordingS3Client, 1200)
	if err := store.DeleteNamespace(context.Background(), ns); err != nil {
		t.Fatalf("DeleteNamespace = %v", err)
	}
	if len(client.objects) != 0 || client.batchCalls != 1 || client.singleCalls != 1200 {
		t.Fatalf("left %d, batch requests %d, single deletes %d", len(client.objects), client.batchCalls, client.singleCalls)
	}
}
