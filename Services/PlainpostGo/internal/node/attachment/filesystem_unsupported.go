//go:build !darwin && !linux

package attachment

// NewFilesystemBlobStore has no portability fallback: the filesystem adapter
// requires descriptor-relative no-follow and no-cross-device primitives.
func NewFilesystemBlobStore(string, Namespace) (BlobStore, error) { return nil, ErrUnavailable }

func NewFilesystemBlobStoreRelative(string, string, Namespace) (BlobStore, error) {
	return nil, ErrUnavailable
}

func NewFilesystemBlobStoreBeneathDataRoot(string, string, Namespace) (BlobStore, error) {
	return nil, ErrUnavailable
}
