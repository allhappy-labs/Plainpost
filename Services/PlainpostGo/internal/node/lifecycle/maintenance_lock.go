//go:build darwin || linux

package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// ErrMaintenanceLocked means another Node process currently owns the
// maintenance lease. Restore and daemon startup use the same lock path, so a
// local restore cannot race a live writer even when the runbook is bypassed.
var ErrMaintenanceLocked = errors.New("sync node maintenance lock is held")

// MaintenanceLease is an OS-backed exclusion lease. The advisory flock is
// held for the lifetime of the process; the pathname is only a durable marker
// and may be stale after a crash, in which case the kernel releases the lock.
type MaintenanceLease struct {
	mu       sync.Mutex
	file     *os.File
	path     string
	released bool
}

func AcquireMaintenanceLease(ctx context.Context, path string) (*MaintenanceLease, error) {
	if ctx == nil || ctx.Err() != nil || !validMaintenanceLockPath(path) {
		return nil, errors.New("sync node maintenance lock is unavailable")
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, errors.New("sync node maintenance lock is unavailable")
	}
	file := os.NewFile(uintptr(fd), "plainpost-maintenance-lock")
	closeFile := func() { _ = file.Close() }
	var stat unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0o777 != 0o600 || stat.Uid != uint32(unix.Geteuid()) || stat.Nlink != 1 {
		closeFile()
		return nil, errors.New("sync node maintenance lock is invalid")
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		closeFile()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrMaintenanceLocked
		}
		return nil, errors.New("sync node maintenance lock is unavailable")
	}
	// Rewrite a bounded marker while the flock is held. No recovery decision
	// depends on this text; it is useful only to operators inspecting the file.
	if err := file.Truncate(0); err != nil || func() error { _, e := file.Seek(0, 0); return e }() != nil {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		closeFile()
		return nil, errors.New("sync node maintenance lock is unavailable")
	}
	if _, err := fmt.Fprintf(file, "pid=%d\n", os.Getpid()); err != nil || file.Sync() != nil {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		closeFile()
		return nil, errors.New("sync node maintenance lock is unavailable")
	}
	return &MaintenanceLease{file: file, path: path}, nil
}

func (lease *MaintenanceLease) Release() error {
	if lease == nil {
		return nil
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.released {
		return nil
	}
	lease.released = true
	var result error
	// Keep the inode for the lifetime of the installation. Unlinking before
	// unlocking creates an inode split: a contender can create a replacement
	// pathname while the old owner still holds the flock. The kernel releases
	// this stable file descriptor naturally after a crash.
	if err := unix.Flock(int(lease.file.Fd()), unix.LOCK_UN); err != nil && result == nil {
		result = err
	}
	if err := lease.file.Close(); err != nil && result == nil {
		result = err
	}
	lease.file = nil
	return result
}

func validMaintenanceLockPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && filepath.Base(path) != "." && filepath.Base(path) != ".." && filepath.Dir(path) != path
}
