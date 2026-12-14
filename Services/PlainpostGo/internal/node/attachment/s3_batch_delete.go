//go:build darwin || linux

package attachment

import (
	"context"
	"errors"
)

// s3MaxBatchDelete is S3's DeleteObjects limit: at most 1,000 keys per request.
const s3MaxBatchDelete = 1000

// s3BatchDeleter is the optional multi-object delete. The AWS adapter has it; a
// client without it (or a backend that refuses it) deletes one object at a time.
type s3BatchDeleter interface {
	// DeleteObjects deletes each exact version in request.objects. failed lists
	// the objects the backend did not delete, other than ones already gone.
	DeleteObjects(ctx context.Context, request s3DeleteObjectsRequest) (failed []s3DeleteRequest, err error)
}

type s3DeleteObjectsRequest struct {
	bucket  string
	objects []s3DeleteRequest
}

// deleteNamespaceEntries is DeleteNamespace's sweep: every managed entry goes,
// object versions in batches of s3MaxBatchDelete where the backend supports
// multi-object delete (an erase of tens of thousands of objects then takes tens
// of requests instead of two per object, SEC-2), stages and uploads one by one.
// A batch the backend refuses outright switches the rest of the sweep to one
// request per object; a version the batch could not delete is retried that way.
// Afterwards no non-marker version may remain under the prefix (ErrConflict).
func (s *s3BlobStore) deleteNamespaceEntries(ctx context.Context) error {
	batcher, ok := s.client.(s3BatchDeleter)
	if !ok {
		return deleteManagedEntries(ctx, s)
	}
	var objects []StoredObject
	var others []ManagedEntry
	if err := s.VisitManaged(ctx, func(entry ManagedEntry) error {
		if entry.kind == managedObject {
			objects = append(objects, entry.obj)
		} else {
			others = append(others, entry)
		}
		return nil
	}); err != nil {
		return err
	}
	batched := true
	for start := 0; start < len(objects); start += s3MaxBatchDelete {
		chunk := objects[start:min(start+s3MaxBatchDelete, len(objects))]
		var retry []StoredObject
		if batched {
			request := s3DeleteObjectsRequest{bucket: s.bucket, objects: make([]s3DeleteRequest, 0, len(chunk))}
			byKey := make(map[s3DeleteRequest]StoredObject, len(chunk))
			for _, object := range chunk {
				target := s3DeleteRequest{bucket: s.bucket, key: s.objectKey(object.key), version: object.version}
				request.objects = append(request.objects, target)
				byKey[target] = object
			}
			var failed []s3DeleteRequest
			err := s.call(ctx, func(requestCtx context.Context) error {
				var callErr error
				failed, callErr = batcher.DeleteObjects(requestCtx, request)
				return callErr
			})
			switch {
			case err == nil:
				for _, target := range failed {
					if object, found := byKey[target]; found {
						retry = append(retry, object)
					}
				}
			case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
				return err
			default:
				// The backend does not take multi-object deletes (or refused this
				// one): one request per object from here on, as before.
				batched = false
				retry = chunk
			}
		} else {
			retry = chunk
		}
		for _, object := range retry {
			if err := s.deleteVersion(ctx, object); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		}
	}
	for _, entry := range others {
		if err := s.Discard(ctx, entry); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return s.namespaceVersionsGone(ctx)
}

// deleteVersion deletes one exact version, without Delete's per-object retained
// version check (namespaceVersionsGone checks the whole prefix once).
func (s *s3BlobStore) deleteVersion(ctx context.Context, object StoredObject) error {
	err := s.call(ctx, func(requestCtx context.Context) error {
		return s.client.DeleteObject(requestCtx, s3DeleteRequest{bucket: s.bucket, key: s.objectKey(object.key), version: object.version})
	})
	if err == nil || s3FailureIs(err, s3FailureNotFound) {
		return nil
	}
	return s3StoreError(err)
}

// namespaceVersionsGone refuses (ErrConflict) when a non-marker version is left
// under the namespace's prefix: a versioned backend still holds data there.
func (s *s3BlobStore) namespaceVersionsGone(ctx context.Context) error {
	var page s3ListVersionsResult
	err := s.call(ctx, func(requestCtx context.Context) error {
		var listErr error
		page, listErr = s.client.ListObjectVersions(requestCtx, s3ListVersionsRequest{bucket: s.bucket, prefix: s.prefix, limit: s3MaxBatchDelete})
		return listErr
	})
	if err != nil {
		return s3StoreError(err)
	}
	for _, value := range page.values {
		if !value.deleteMarker {
			return ErrConflict
		}
	}
	return nil
}
