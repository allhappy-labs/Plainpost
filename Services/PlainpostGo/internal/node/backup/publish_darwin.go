//go:build darwin

package backup

import "golang.org/x/sys/unix"

func publishNoReplace(from, to string) error {
	return unix.RenameatxNp(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_EXCL)
}
