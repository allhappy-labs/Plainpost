//go:build !darwin && !linux

package attachment

// NewS3BlobStore stages ciphertext through the same descriptor-safe local
// filesystem contract, so S3 is deliberately unavailable where that contract
// cannot be enforced.
func NewS3BlobStore(S3BlobStoreConfig) (BlobStore, error) { return nil, ErrUnavailable }
