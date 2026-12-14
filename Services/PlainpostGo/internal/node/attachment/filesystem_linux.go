//go:build linux

package attachment

import (
	"errors"

	"golang.org/x/sys/unix"
)

func filesystemOpenSlashRoot() (int, error) {
	return unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
}

// Linux requires the stronger openat2 resolution policy.  ENOSYS/EINVAL is
// deliberately propagated: silently falling back would weaken NO_XDEV and
// RESOLVE_BENEATH on a production kernel that cannot enforce this contract.
func filesystemOpenAt(parentFD int, name string, flags int, mode uint32) (int, error) {
	return unix.Openat2(parentFD, name, &unix.OpenHow{
		Flags: uint64(flags), Mode: uint64(mode),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
}

// filesystemOpenConfiguredRootAt permits only the final root component to be
// a separately mounted operator-provided private filesystem. The caller still
// compares the no-follow fstatat identity with this descriptor and pins its
// device; every later descriptor-relative operation requires that device.
// openat2's RESOLVE_BENEATH itself rejects a mount transition on supported
// kernels, so this final one-component open uses O_NOFOLLOW from an already
// pinned parent. Every intermediate component remains openat2+NO_XDEV.
func filesystemOpenConfiguredRootAt(parentFD int, name string, flags int, mode uint32) (int, error) {
	return unix.Openat(parentFD, name, flags, mode)
}

func filesystemRenameNoReplace(fromFD int, from string, toFD int, to string) error {
	err := unix.Renameat2(fromFD, from, toFD, to, unix.RENAME_NOREPLACE)
	if err == nil || filesystemAlreadyExists(err) {
		return err
	}
	// A small number of old or overlay filesystems reject renameat2. linkat is
	// an atomic create-only fallback on the already pinned same-device tree.
	if !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EOPNOTSUPP) {
		return err
	}
	if err := unix.Linkat(fromFD, from, toFD, to, 0); err != nil {
		return err
	}
	return unix.Unlinkat(fromFD, from, 0)
}
