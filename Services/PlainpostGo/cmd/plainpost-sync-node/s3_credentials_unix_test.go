//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReadMountedS3CredentialUsesSingleNoFollowRegularFile(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "credential")
	if err := os.WriteFile(valid, []byte("synthetic-access-key"), 0o600); err != nil {
		t.Fatal("write valid mounted credential")
	}
	value, err := readMountedS3Credential(valid)
	if err != nil || string(value) != "synthetic-access-key" {
		wipeNodeCredential(value)
		t.Fatal("read valid mounted credential")
	}
	wipeNodeCredential(value)

	for _, tc := range []struct {
		name  string
		setup func(string) error
	}{
		{name: "mode", setup: func(path string) error { return os.WriteFile(path, []byte("synthetic"), 0o644) }},
		{name: "newline", setup: func(path string) error { return os.WriteFile(path, []byte("synthetic\n"), 0o600) }},
		{name: "empty", setup: func(path string) error { return os.WriteFile(path, nil, 0o600) }},
		{name: "symlink", setup: func(path string) error { return os.Symlink(valid, path) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name)
			if err := tc.setup(path); err != nil {
				t.Fatal("prepare mounted credential fixture")
			}
			if _, err := readMountedS3Credential(path); !errors.Is(err, errMountedS3Credential) {
				t.Fatal("unsafe mounted credential was accepted")
			}
		})
	}
}

func TestWipeNodeCredentialOverwritesCallerBuffer(t *testing.T) {
	value := []byte("synthetic-secret")
	wipeNodeCredential(value)
	for _, item := range value {
		if item != 0 {
			t.Fatal("credential buffer was not wiped")
		}
	}
}
