// Package durable provides the small, hardened file primitive used for
// continuation state that must survive deletion of the mail database.
package durable

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const maxBytes = 64 * 1024
const tempPrefix = ".plainpost-state-"

// Store pins a private parent directory and serializes both in-process and
// cross-process updates. Callers perform validation and CAS inside Update.
type Store struct {
	parent privateParent
	mu     sync.Mutex
}

type privateParent struct {
	fd          int
	device, uid uint64
	lockFD      int
	ready       bool
}

func Open(parent string) (*Store, error) {
	if parent == "" || !filepath.IsAbs(parent) || filepath.Clean(parent) != parent {
		return nil, errors.New("durable state parent is invalid")
	}
	fd, err := unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errors.New("durable state parent is unavailable")
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Mode&0o777 != 0o700 || stat.Uid != uint32(unix.Geteuid()) {
		_ = unix.Close(fd)
		return nil, errors.New("durable state parent is not private")
	}
	lockFD, err := unix.Openat(fd, ".lock", unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		_ = unix.Close(fd)
		return nil, errors.New("durable state lock is unavailable")
	}
	var lockStat unix.Stat_t
	if err := unix.Fstat(lockFD, &lockStat); err != nil || lockStat.Mode&unix.S_IFMT != unix.S_IFREG || lockStat.Mode&0o777 != 0o600 || lockStat.Uid != uint32(unix.Geteuid()) || uint64(lockStat.Dev) != uint64(stat.Dev) || lockStat.Nlink != 1 {
		_ = unix.Close(lockFD)
		_ = unix.Close(fd)
		return nil, errors.New("durable state lock is invalid")
	}
	return &Store{parent: privateParent{fd: fd, device: uint64(stat.Dev), uid: uint64(stat.Uid), lockFD: lockFD, ready: true}}, nil
}

func (store *Store) Close() error {
	if store == nil {
		return nil
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if !store.parent.ready {
		return nil
	}
	var result error
	if err := unix.Close(store.parent.lockFD); err != nil {
		result = err
	}
	if err := unix.Close(store.parent.fd); err != nil {
		result = errors.Join(result, err)
	}
	store.parent.ready = false
	return result
}

func (store *Store) withLock(ctx context.Context, fn func() error) error {
	if store == nil || ctx == nil || ctx.Err() != nil {
		return errors.New("durable state unavailable")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if !store.parent.ready {
		return errors.New("durable state unavailable")
	}
	if err := unix.Flock(store.parent.lockFD, unix.LOCK_EX); err != nil {
		return err
	}
	defer unix.Flock(store.parent.lockFD, unix.LOCK_UN)
	return fn()
}

func (store *Store) Read(ctx context.Context, name string) ([]byte, error) {
	if !validName(name) {
		return nil, errors.New("durable state name is invalid")
	}
	var result []byte
	err := store.withLock(ctx, func() error {
		fd, err := unix.Openat(store.parent.fd, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if errors.Is(err, unix.ENOENT) {
			return os.ErrNotExist
		}
		if err != nil {
			return err
		}
		if err := validateFile(store.parent, fd); err != nil {
			_ = unix.Close(fd)
			return err
		}
		file := os.NewFile(uintptr(fd), "plainpost-durable-state")
		data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if len(data) > maxBytes {
			return errors.New("durable state exceeds limit")
		}
		result = data
		return nil
	})
	return result, err
}

// Update executes fn under the cross-process lock and atomically publishes
// the returned bytes. A nil result means delete the named record.
func (store *Store) Update(ctx context.Context, name string, fn func([]byte, bool) ([]byte, error)) error {
	if !validName(name) || fn == nil {
		return errors.New("durable state update is invalid")
	}
	return store.withLock(ctx, func() error {
		current, exists, err := store.readUnlocked(name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if errors.Is(err, os.ErrNotExist) {
			current = nil
			exists = false
		}
		next, err := fn(current, exists)
		if err != nil {
			return err
		}
		if next == nil {
			if !exists {
				return nil
			}
			if err := unix.Unlinkat(store.parent.fd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				return err
			}
			return unix.Fsync(store.parent.fd)
		}
		if len(next) == 0 || len(next) > maxBytes {
			return errors.New("durable state size is invalid")
		}
		return store.writeUnlocked(name, next)
	})
}

func (store *Store) readUnlocked(name string) ([]byte, bool, error) {
	fd, err := unix.Openat(store.parent.fd, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, os.ErrNotExist
	}
	if err != nil {
		return nil, false, err
	}
	if err := validateFile(store.parent, fd); err != nil {
		_ = unix.Close(fd)
		return nil, false, err
	}
	file := os.NewFile(uintptr(fd), "plainpost-durable-state")
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	closeErr := file.Close()
	if err != nil {
		return nil, false, err
	}
	if closeErr != nil {
		return nil, false, closeErr
	}
	if len(data) > maxBytes {
		return nil, false, errors.New("durable state exceeds limit")
	}
	return data, true, nil
}

func (store *Store) writeUnlocked(name string, data []byte) error {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	temp := tempPrefix + hex.EncodeToString(random[:])
	fd, err := unix.Openat(store.parent.fd, temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), "plainpost-durable-state-temp")
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = unix.Unlinkat(store.parent.fd, temp, 0)
		_ = unix.Fsync(store.parent.fd)
		return err
	}
	if err = unix.Renameat(store.parent.fd, temp, store.parent.fd, name); err != nil {
		_ = unix.Unlinkat(store.parent.fd, temp, 0)
		_ = unix.Fsync(store.parent.fd)
		return err
	}
	return unix.Fsync(store.parent.fd)
}

func validateFile(parent privateParent, fd int) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0o777 != 0o600 || stat.Uid != uint32(parent.uid) || uint64(stat.Dev) != parent.device || stat.Nlink != 1 {
		return errors.New("durable state entry is invalid")
	}
	return nil
}
func validName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsRune(name, '/') && !strings.ContainsRune(name, '\\')
}
