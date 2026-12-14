package secrets

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestFileMasterKeySourceLoadsExactCurrentKeyOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "current")
	value := testKey(17)
	if err := os.WriteFile(path, value[:], 0o600); err != nil {
		t.Fatal(err)
	}
	source := FileMasterKeySource{CurrentPath: path, CurrentVersion: 1}
	var got KeySet
	wipes := observeWipes(t, func() {
		var err error
		got, err = source.LoadMasterKeys()
		if err != nil {
			t.Fatal(err)
		}
	})
	if got.Current != value || got.CurrentVersion != 1 {
		t.Fatal("wrong loaded key")
	}
	assertExactWipes(t, wipes, []wipeBuffer{wipeFileReadBuffer, wipeFileReadKey, wipeFileSourceCurrent})
	if len(wipes[wipeFileReadBuffer]) != 33 {
		t.Fatalf("key-file read buffer length = %d, want 33-byte bounded read", len(wipes[wipeFileReadBuffer]))
	}
	replacement := testKey(18)
	if err := os.WriteFile(path, replacement[:], 0o600); err != nil {
		t.Fatal(err)
	}
	if got.Current != value {
		t.Fatal("loaded key was hot reloaded")
	}
}

func TestFileMasterKeySourceRejectsUnsafeFiles(t *testing.T) {
	value := testKey(19)
	cases := map[string]func(t *testing.T, path string){
		"missing": func(*testing.T, string) {},
		"directory": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"symlink": func(t *testing.T, path string) {
			target := filepath.Join(filepath.Dir(path), "target")
			if err := os.WriteFile(target, value[:], 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		},
		"hardlink": func(t *testing.T, path string) {
			if err := os.WriteFile(path, value[:], 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(path, filepath.Join(filepath.Dir(path), "other")); err != nil {
				t.Fatal(err)
			}
		},
		"mode-0400": func(t *testing.T, path string) {
			writeKeyFile(t, path, value[:])
			if err := os.Chmod(path, 0o400); err != nil {
				t.Fatal(err)
			}
		},
		"mode-0640": func(t *testing.T, path string) {
			writeKeyFile(t, path, value[:])
			if err := os.Chmod(path, 0o640); err != nil {
				t.Fatal(err)
			}
		},
		"mode-0644": func(t *testing.T, path string) {
			writeKeyFile(t, path, value[:])
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"different-owner": func(t *testing.T, path string) {
			writeKeyFile(t, path, value[:])
			owner := os.Geteuid() + 1
			if owner == 0 {
				owner = 1
			}
			if err := os.Chown(path, owner, -1); err != nil {
				t.Skipf("platform/process cannot create differently-owned mounted key: %v", err)
			}
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Uid == uint32(os.Geteuid()) {
				t.Skip("platform did not retain a different key-file owner")
			}
		},
		"short":         func(t *testing.T, path string) { writeKeyFile(t, path, value[:31]) },
		"long":          func(t *testing.T, path string) { writeKeyFile(t, path, append(append([]byte(nil), value[:]...), 1)) },
		"newline":       func(t *testing.T, path string) { writeKeyFile(t, path, append(append([]byte(nil), value[:]...), '\n')) },
		"constant-zero": func(t *testing.T, path string) { writeKeyFile(t, path, make([]byte, 32)) },
		"constant-one":  func(t *testing.T, path string) { writeKeyFile(t, path, bytes.Repeat([]byte{1}, 32)) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "key")
			setup(t, path)
			_, err := (FileMasterKeySource{CurrentPath: path, CurrentVersion: 1}).LoadMasterKeys()
			if !errors.Is(err, ErrKeyUnavailable) {
				t.Fatalf("LoadMasterKeys() = %v, want ErrKeyUnavailable", err)
			}
			if strings.Contains(err.Error(), path) {
				t.Fatalf("unsafe-file error leaked path: %v", err)
			}
		})
	}
}

func TestFileMasterKeySourceValidatesStagedPair(t *testing.T) {
	dir := t.TempDir()
	current, previous := filepath.Join(dir, "current"), filepath.Join(dir, "previous")
	a, b := testKey(20), testKey(21)
	for path, value := range map[string][32]byte{current: a, previous: b} {
		if err := os.WriteFile(path, value[:], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		source FileMasterKeySource
		wantOK bool
	}{
		{name: "adjacent pair", source: FileMasterKeySource{CurrentPath: current, CurrentVersion: 2, PreviousPath: previous, PreviousVersion: 1}, wantOK: true},
		{name: "previous path missing", source: FileMasterKeySource{CurrentPath: current, CurrentVersion: 2, PreviousVersion: 1}},
		{name: "previous version missing", source: FileMasterKeySource{CurrentPath: current, CurrentVersion: 2, PreviousPath: previous}},
		{name: "same versions", source: FileMasterKeySource{CurrentPath: current, CurrentVersion: 2, PreviousPath: previous, PreviousVersion: 2}},
		{name: "non adjacent", source: FileMasterKeySource{CurrentPath: current, CurrentVersion: 3, PreviousPath: previous, PreviousVersion: 1}},
		{name: "zero current", source: FileMasterKeySource{CurrentPath: current, PreviousPath: previous, PreviousVersion: 1}},
		{name: "overflow previous", source: FileMasterKeySource{CurrentPath: current, CurrentVersion: 1, PreviousPath: previous, PreviousVersion: ^KeyVersion(0)}},
		{name: "same inode", source: FileMasterKeySource{CurrentPath: current, CurrentVersion: 2, PreviousPath: current, PreviousVersion: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.source.LoadMasterKeys()
			if tc.wantOK {
				if err != nil || !got.HasPrevious {
					t.Fatalf("LoadMasterKeys() = %+v, %v", got, err)
				}
				return
			}
			if !errors.Is(err, ErrKeyUnavailable) {
				t.Fatalf("LoadMasterKeys() = %v, want ErrKeyUnavailable", err)
			}
		})
	}
	validWipes := observeWipes(t, func() {
		if _, err := (FileMasterKeySource{CurrentPath: current, CurrentVersion: 2, PreviousPath: previous, PreviousVersion: 1}).LoadMasterKeys(); err != nil {
			t.Fatal(err)
		}
	})
	assertExactWipes(t, validWipes, []wipeBuffer{wipeFileReadBuffer, wipeFileReadKey, wipeFileSourceCurrent, wipeFileSourcePrevious})
	if err := os.WriteFile(previous, a[:], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (FileMasterKeySource{CurrentPath: current, CurrentVersion: 2, PreviousPath: previous, PreviousVersion: 1}).LoadMasterKeys(); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("equal key bytes = %v", err)
	}
}

func writeKeyFile(t *testing.T, path string, value []byte) {
	t.Helper()
	if err := os.WriteFile(path, value, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
}
