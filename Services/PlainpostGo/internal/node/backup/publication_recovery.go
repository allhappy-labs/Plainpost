package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// publicationDirectorySync is a seam for the parent-directory durability
// boundary. Recovery must not treat authenticated bytes as durable until this
// sync succeeds.
var publicationDirectorySync = func(directory *os.File) error { return directory.Sync() }

// RecoverPublishedBackup retries the post-publication durability boundary and
// authenticates the visible container against its previously persisted
// receipt. It never creates a replacement backup and never treats file
// authentication alone as proof of durable publication.
func RecoverPublishedBackup(ctx context.Context, destination Destination, key [32]byte, receipt Receipt) error {
	if ctx == nil || destination == nil || ctx.Err() != nil || receipt.ContainerDigest == [32]byte{} || receipt.ManifestDigest == [32]byte{} {
		return ErrPublicationUncertain
	}
	path := destination.Path()
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ErrPublicationUncertain
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("%w: open backup publication directory: %v", ErrPublicationUncertain, err)
	}
	defer directory.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: inspect published backup", ErrPublicationUncertain)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
		return fmt.Errorf("%w: published backup identity is invalid", ErrPublicationUncertain)
	}
	if err := publicationDirectorySync(directory); err != nil {
		return fmt.Errorf("%w: sync published backup directory: %v", ErrPublicationUncertain, err)
	}
	reader, manifest, err := Open(path, key)
	if err != nil {
		return fmt.Errorf("%w: authenticate published backup: %v", ErrPublicationUncertain, err)
	}
	reader.Close()
	if reader.Digest() != receipt.ContainerDigest {
		return fmt.Errorf("%w: published backup digest mismatch", ErrPublicationUncertain)
	}
	manifestDigest, err := CanonicalManifestDigest(manifest)
	if err != nil || manifestDigest != receipt.ManifestDigest {
		return fmt.Errorf("%w: published backup manifest mismatch", ErrPublicationUncertain)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := publicationDirectorySync(directory); err != nil {
		return fmt.Errorf("%w: sync authenticated backup directory: %v", ErrPublicationUncertain, err)
	}
	return nil
}

// VerifyPublishedBackup is an alias used by operational status owners. Keep
// the explicit name so callers cannot accidentally use Open as a durability
// check.
func VerifyPublishedBackup(ctx context.Context, destination Destination, key [32]byte, receipt Receipt) error {
	return RecoverPublishedBackup(ctx, destination, key, receipt)
}
