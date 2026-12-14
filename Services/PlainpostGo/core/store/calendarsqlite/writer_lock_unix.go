//go:build unix

package calendarsqlite

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lockWriter takes the store's single-writer lock (R4 go-core 9): an exclusive flock on path's lock file, held
// until release. A second writer on the same data directory, in this process or another, gets ErrWriterLocked
// instead of recovering the first one's running jobs or moving its live file aside. The OS drops the lock when the
// process dies, so a crash never leaves it held.
func lockWriter(path string) (release func(), err error) {
	file, err := os.OpenFile(path+writerLockSuffix, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("calendar store: writer lock: %w", err)
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrWriterLocked
		}
		return nil, fmt.Errorf("calendar store: writer lock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
	}, nil
}
