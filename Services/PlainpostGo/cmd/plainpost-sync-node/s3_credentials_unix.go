//go:build darwin || linux

package main

import (
	"errors"
	"io"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

const maxMountedS3CredentialBytes = 1024

// readMountedS3Credential performs a single-open, no-symlink, stable-identity
// read of a deployment-mounted credential. It returns only a bounded byte
// buffer; callers wipe it immediately after installing the SDK provider.
func readMountedS3Credential(path string) ([]byte, error) {
	if path == "" {
		return nil, errMountedS3Credential
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errMountedS3Credential
	}
	file := os.NewFile(uintptr(fd), "mounted-s3-credential")
	if file == nil {
		_ = unix.Close(fd)
		return nil, errMountedS3Credential
	}
	defer file.Close()
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || !validMountedS3CredentialStat(before) {
		return nil, errMountedS3Credential
	}
	value := make([]byte, int(before.Size))
	if _, err := io.ReadFull(file, value); err != nil {
		wipeNodeCredential(value)
		return nil, errMountedS3Credential
	}
	var extra [1]byte
	if n, err := file.Read(extra[:]); n != 0 || (err != nil && !errors.Is(err, io.EOF)) {
		wipeNodeCredential(value)
		return nil, errMountedS3Credential
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameMountedS3CredentialStat(before, after) || !validMountedS3Credential(value) {
		wipeNodeCredential(value)
		return nil, errMountedS3Credential
	}
	return value, nil
}

func validMountedS3CredentialStat(stat unix.Stat_t) bool {
	return stat.Size > 0 && stat.Size <= maxMountedS3CredentialBytes &&
		stat.Mode&unix.S_IFMT == unix.S_IFREG && stat.Mode&0o777 == 0o600 &&
		stat.Uid == uint32(os.Geteuid()) && stat.Nlink == 1
}

func sameMountedS3CredentialStat(first, second unix.Stat_t) bool {
	return first.Dev == second.Dev && first.Ino == second.Ino && first.Size == second.Size &&
		first.Mode == second.Mode && first.Uid == second.Uid && first.Gid == second.Gid && first.Nlink == second.Nlink
}

func validMountedS3Credential(value []byte) bool {
	if len(value) == 0 || len(value) > maxMountedS3CredentialBytes {
		return false
	}
	for _, character := range value {
		if character < 0x21 || character > 0x7e {
			return false
		}
	}
	return true
}

func wipeNodeCredential(value []byte) {
	for index := range value {
		value[index] = 0
	}
	runtime.KeepAlive(value)
}
