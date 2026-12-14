//go:build darwin || linux

package backup

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func duplicateRestoreSourceFile(file *os.File) (*os.File, error) {
	if file == nil {
		return nil, errors.New("restore source is unavailable")
	}
	fd, err := unix.FcntlInt(file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	duplicate := os.NewFile(uintptr(fd), file.Name())
	if duplicate == nil {
		_ = unix.Close(fd)
		return nil, errors.New("restore source duplicate is unavailable")
	}
	return duplicate, nil
}
