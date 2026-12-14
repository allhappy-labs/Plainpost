//go:build windows

package calendarsqlite

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// lockWriter takes the store's single-writer lock (R4 go-core 9) on Windows: an exclusive LockFileEx on the first
// byte of path's lock file, held until release, the counterpart of the unix flock. A second writer on the same data
// directory, in this process (another handle) or another, gets ErrWriterLocked. Windows drops the lock when the
// process dies, so a crash never leaves it held.
func lockWriter(path string) (release func(), err error) {
	file, err := os.OpenFile(path+writerLockSuffix, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("calendar store: writer lock: %w", err)
	}
	handle := windows.Handle(file.Fd())
	overlapped := new(windows.Overlapped)
	err = windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, overlapped)
	if err != nil {
		_ = file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, ErrWriterLocked
		}
		return nil, fmt.Errorf("calendar store: writer lock: %w", err)
	}
	return func() {
		_ = windows.UnlockFileEx(handle, 0, 1, 0, overlapped)
		_ = file.Close()
	}, nil
}
