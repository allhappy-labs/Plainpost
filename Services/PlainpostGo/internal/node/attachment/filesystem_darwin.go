//go:build darwin

package attachment

import (
	"errors"

	"golang.org/x/sys/unix"
)

func filesystemOpenSlashRoot() (int, error) {
	return unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
}

// Darwin has no openat2.  Each component is opened only from an already
// pinned parent with O_NOFOLLOW, then fstatat/fstat identity and device checks
// in the shared adapter make an inode replacement fail closed.
func filesystemOpenAt(parentFD int, name string, flags int, mode uint32) (int, error) {
	return unix.Openat(parentFD, name, flags, mode)
}

func filesystemOpenConfiguredRootAt(parentFD int, name string, flags int, mode uint32) (int, error) {
	return filesystemOpenAt(parentFD, name, flags, mode)
}

func filesystemRenameNoReplace(fromFD int, from string, toFD int, to string) error {
	err := unix.RenameatxNp(fromFD, from, toFD, to, unix.RENAME_EXCL)
	if err == nil || filesystemAlreadyExists(err) {
		return err
	}
	// Older/filesystem-specific Darwin implementations can reject the extension.
	// linkat is still create-only; only after the new name exists do we unlink
	// the stage name, so no existing destination is ever overwritten.
	if !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) {
		return err
	}
	if err := unix.Linkat(fromFD, from, toFD, to, 0); err != nil {
		return err
	}
	return unix.Unlinkat(fromFD, from, 0)
}
