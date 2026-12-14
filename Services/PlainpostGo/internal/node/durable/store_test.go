package durable

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestStoreIsPinnedPrivateAtomicAndCASSerialized(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	one, err := Open(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	if err := one.Update(context.Background(), "state", func(_ []byte, exists bool) ([]byte, error) {
		if exists {
			t.Fatal("unexpected existing state")
		}
		return []byte("one"), nil
	}); err != nil {
		t.Fatal(err)
	}
	two, err := Open(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer two.Close()
	if err := two.Update(context.Background(), "state", func(current []byte, exists bool) ([]byte, error) {
		if !exists || string(current) != "one" {
			t.Fatalf("CAS current=%q exists=%v", current, exists)
		}
		return []byte("two"), nil
	}); err != nil {
		t.Fatal(err)
	}
	data, err := one.Read(context.Background(), "state")
	if err != nil || string(data) != "two" {
		t.Fatalf("restart read=%q/%v", data, err)
	}
	if err := one.Update(context.Background(), "state", func(_ []byte, _ bool) ([]byte, error) { return nil, errors.New("stale writer") }); err == nil {
		t.Fatal("stale callback unexpectedly succeeded")
	}
	if _, err := os.Lstat(filepath.Join(parent, ".lock")); err != nil {
		t.Fatal(err)
	}
}

func TestStoreRejectsSymlinkState(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	store, err := Open(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := os.Symlink("target", filepath.Join(parent, "state")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Read(context.Background(), "state"); err == nil {
		t.Fatal("symlink accepted")
	}
}

func TestStoreCloseSynchronizesWithOperations(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	store, err := Open(parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(context.Background(), "state", func([]byte, bool) ([]byte, error) { return []byte("ok"), nil }); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 16 {
		group.Add(1)
		go func() {
			defer group.Done()
			for range 32 {
				_, _ = store.Read(context.Background(), "state")
			}
		}()
	}
	group.Add(1)
	go func() {
		defer group.Done()
		_ = store.Close()
	}()
	group.Wait()
	if _, err := store.Read(context.Background(), "state"); err == nil {
		t.Fatal("read succeeded after close")
	}
}
