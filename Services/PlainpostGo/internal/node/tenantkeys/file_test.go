package tenantkeys

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// writeKeyFile writes a 0600 32-byte key file as the config tests do.
func writeKeyFile(t *testing.T, dir, name, value string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFileProviderIsTodaysMasterKey(t *testing.T) {
	dir := t.TempDir()
	current := writeKeyFile(t, dir, "master.key", "0123456789abcdef0123456789abcdef")
	previous := writeKeyFile(t, dir, "previous.key", "abcdef0123456789abcdef0123456789")
	for _, tc := range []struct {
		name   string
		source secrets.FileMasterKeySource
	}{
		{"current only", secrets.FileMasterKeySource{CurrentPath: current, CurrentVersion: 1}},
		{"with previous", secrets.FileMasterKeySource{CurrentPath: current, CurrentVersion: 2, PreviousPath: previous, PreviousVersion: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := tc.source.LoadMasterKeys()
			if err != nil {
				t.Fatal(err)
			}
			p, err := NewFileProvider(tc.source)
			if err != nil {
				t.Fatal(err)
			}
			k, err := p.DataKey(context.Background(), tenant.NewID())
			if err != nil {
				t.Fatal(err)
			}
			got, err := MasterKeySource(k).LoadMasterKeys()
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatal("MasterKeySource(file data key) differs from FileMasterKeySource")
			}
			if k.Version() != uint64(want.CurrentVersion) {
				t.Fatalf("Version = %d, want %d", k.Version(), want.CurrentVersion)
			}
			prev, ok := k.Previous()
			if ok != want.HasPrevious {
				t.Fatalf("Previous present = %v, want %v", ok, want.HasPrevious)
			}
			if ok && (prev.Version() != uint64(want.PreviousVersion) || keyBytes(t, prev) != want.Previous) {
				t.Fatal("previous key differs")
			}
			if keyBytes(t, k) != want.Current {
				t.Fatal("current key differs")
			}
		})
	}
}

func TestFileProviderBadFileIsUnavailable(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewFileProvider(secrets.FileMasterKeySource{CurrentPath: filepath.Join(dir, "missing"), CurrentVersion: 1}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing file: %v", err)
	}
	short := writeKeyFile(t, dir, "short.key", "short")
	if _, err := NewFileProvider(secrets.FileMasterKeySource{CurrentPath: short, CurrentVersion: 1}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("short file: %v", err)
	}
}

func TestFileProviderNeverExpires(t *testing.T) {
	dir := t.TempDir()
	path := writeKeyFile(t, dir, "master.key", "0123456789abcdef0123456789abcdef")
	source := secrets.FileMasterKeySource{CurrentPath: path, CurrentVersion: 1}
	clock := newFakeClock()
	p, err := newFileProvider(source, clock.now)
	if err != nil {
		t.Fatal(err)
	}
	id := tenant.NewID()
	first, err := p.DataKey(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	want := keyBytes(t, first)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	clock.advance(5 * time.Hour)
	k, err := p.DataKey(context.Background(), id)
	if err != nil {
		t.Fatalf("DataKey after +5h with the key file removed: %v", err)
	}
	if keyBytes(t, k) != want {
		t.Fatal("key changed")
	}
	// Forget drops the cached copy, and the next DataKey still needs no file.
	p.Forget(id)
	k, err = p.DataKey(context.Background(), id)
	if err != nil {
		t.Fatalf("DataKey after Forget: %v", err)
	}
	if keyBytes(t, k) != want {
		t.Fatal("key changed after Forget")
	}
	if err := first.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatal("a key handed out before Forget still opens")
	}
}

func TestFileProviderDestroyUnsupported(t *testing.T) {
	dir := t.TempDir()
	path := writeKeyFile(t, dir, "master.key", "0123456789abcdef0123456789abcdef")
	p, err := NewFileProvider(secrets.FileMasterKeySource{CurrentPath: path, CurrentVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	id := tenant.NewID()
	if err := p.Destroy(context.Background(), id); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Destroy = %v, want ErrUnsupported", err)
	}
	if err := p.Create(context.Background(), id); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := p.DataKey(context.Background(), id); err != nil {
		t.Fatalf("DataKey after Destroy: %v", err)
	}
}

func TestMasterKeySourceAfterEvictionIsUnavailable(t *testing.T) {
	c := newCache(func(context.Context, tenant.ID) ([32]byte, uint64, *[32]byte, uint64, error) {
		return [32]byte{1}, 1, nil, 0, nil
	}, 0, 0, time.Now)
	a := tenant.NewID()
	k, err := c.get(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	source := MasterKeySource(k)
	if _, err := source.LoadMasterKeys(); err != nil {
		t.Fatal(err)
	}
	c.evict(a)
	if got, err := source.LoadMasterKeys(); !errors.Is(err, ErrUnavailable) || got != (secrets.KeySet{}) {
		t.Fatalf("LoadMasterKeys after evict = %v", err)
	}
}
