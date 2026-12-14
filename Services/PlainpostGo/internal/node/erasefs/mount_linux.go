//go:build linux

package erasefs

import (
	"golang.org/x/sys/unix"
	"path"
)

// privateMountRoot proves the declared directory is itself a Linux mount
// boundary. STATX_MNT_ID detects bind mounts even when device IDs match.
func privateMountRoot(root string) bool {
	fd, _, err := openExactDirectory(root)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	pfd, _, err := openExactDirectory(path.Dir(root))
	if err != nil {
		return false
	}
	defer unix.Close(pfd)
	var current, parent unix.Statx_t
	if unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &current) != nil || unix.Statx(pfd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &parent) != nil {
		return false
	}
	return current.Mnt_id != 0 && current.Mnt_id != parent.Mnt_id
}
