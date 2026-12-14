//go:build unix

package attachmenttest

import "golang.org/x/sys/unix"

func device(path string) (uint64, bool) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return 0, false
	}
	return uint64(st.Dev), true //nolint:unconvert // Dev is int32 on Darwin.
}
