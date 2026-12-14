//go:build darwin || linux

package attachment

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

// filesystemIdentity is deliberately only inode metadata.  It never carries a
// path, and it is compared after each descriptor-relative open before an
// operation can trust the returned descriptor.
type filesystemIdentity struct {
	dev      uint64
	ino      uint64
	mode     uint32
	nlink    uint64
	uid      uint32
	gid      uint32
	size     int64
	modified time.Time
}

func (i filesystemIdentity) zero() bool { return i.dev == 0 && i.ino == 0 }

func (i filesystemIdentity) sameFile(other filesystemIdentity) bool {
	return i.dev == other.dev && i.ino == other.ino && !i.zero() && !other.zero()
}

func filesystemFstat(fd int) (filesystemIdentity, error) {
	var status unix.Stat_t
	if err := unix.Fstat(fd, &status); err != nil {
		return filesystemIdentity{}, err
	}
	return filesystemIdentity{
		dev: uint64(status.Dev), ino: uint64(status.Ino), mode: uint32(status.Mode), nlink: uint64(status.Nlink),
		uid: status.Uid, gid: status.Gid, size: status.Size,
		modified: time.Unix(status.Mtim.Sec, status.Mtim.Nsec).UTC(),
	}, nil
}

func filesystemFstatat(parentFD int, name string) (filesystemIdentity, error) {
	var status unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &status, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return filesystemIdentity{}, err
	}
	return filesystemIdentity{
		dev: uint64(status.Dev), ino: uint64(status.Ino), mode: uint32(status.Mode), nlink: uint64(status.Nlink),
		uid: status.Uid, gid: status.Gid, size: status.Size,
		modified: time.Unix(status.Mtim.Sec, status.Mtim.Nsec).UTC(),
	}, nil
}

func validateFilesystemDirectory(identity filesystemIdentity, device uint64, uid, gid uint32) error {
	if identity.dev != device || identity.mode&unix.S_IFMT != unix.S_IFDIR || identity.uid != uid || identity.gid != gid || identity.mode&0o777 != 0o700 {
		return ErrCorrupt
	}
	return nil
}

func validateFilesystemFile(identity filesystemIdentity, device uint64, uid, gid uint32, expectedSize int64) error {
	if identity.dev != device || identity.mode&unix.S_IFMT != unix.S_IFREG || identity.uid != uid || identity.gid != gid || identity.mode&0o777 != 0o600 || identity.nlink != 1 || identity.size < 0 || (expectedSize >= 0 && identity.size != expectedSize) {
		return ErrCorrupt
	}
	return nil
}

func filesystemStoreError(err error) error {
	if err == nil {
		return nil
	}
	return &filesystemFailureError{category: filesystemCategoryForStoreError(err), errnoClass: filesystemErrnoClass(err)}
}

func filesystemAlreadyExists(err error) bool { return errors.Is(err, unix.EEXIST) }
