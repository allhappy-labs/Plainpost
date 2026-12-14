package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"strings"
	"testing"
)

// An archive object name is exactly "<shard>/<hex>.blob": nothing that
// could name a path outside the namespace, and no second spelling of a key.
func TestArchiveObjectNamesAreCanonical(t *testing.T) {
	id := bytes.Repeat([]byte{0xab}, 32)
	object, err := NewArchiveObject(id, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	name := object.Name()
	if want := "ab/" + strings.Repeat("ab", 32) + ".blob"; name != want {
		t.Fatalf("Name() = %q, want %q", name, want)
	}
	if !ValidArchiveObjectName(name) {
		t.Fatalf("ValidArchiveObjectName(%q) = false", name)
	}
	for _, bad := range []string{
		"", "/" + name, "../" + name, "ab/../" + name, "./" + name, "plainpost/attachments/v1/" + name,
		strings.ToUpper(name[:2]) + name[2:], "ab/" + strings.Repeat("AB", 32) + ".blob",
		"cd/" + strings.Repeat("ab", 32) + ".blob", "ab/" + strings.Repeat("ab", 31) + ".blob",
		name + "/x", "ab\\" + strings.Repeat("ab", 32) + ".blob", name + "\x00", "00/" + strings.Repeat("00", 32) + ".blob",
	} {
		if ValidArchiveObjectName(bad) {
			t.Errorf("ValidArchiveObjectName(%q) = true, want false", bad)
		}
		if _, err := RestoreArchiveObject(context.Background(), newMemoryBlobStore(), bad, 1, strings.NewReader("x")); !errors.Is(err, ErrInvalid) {
			t.Errorf("RestoreArchiveObject(%q) = %v, want ErrInvalid", bad, err)
		}
	}
	if _, err := NewArchiveObject(id[:31], "", 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("NewArchiveObject(31 bytes) = %v", err)
	}
}

// RestoreArchiveObject writes exactly the declared bytes, refuses a short or
// long body and an existing object, and the restored object opens again.
func TestRestoreArchiveObjectRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := newMemoryBlobStore()
	if empty, err := NamespaceEmpty(ctx, store); err != nil || !empty {
		t.Fatalf("NamespaceEmpty(new) = %t, %v", empty, err)
	}
	id := bytes.Repeat([]byte{0x01}, 32)
	source, _ := NewArchiveObject(id, "", 5)
	if _, err := RestoreArchiveObject(ctx, store, source.Name(), 5, strings.NewReader("1234")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("short body = %v", err)
	}
	if _, err := RestoreArchiveObject(ctx, store, source.Name(), 5, strings.NewReader("123456")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("long body = %v", err)
	}
	if _, err := RestoreArchiveObject(ctx, store, source.Name(), MaxArchiveObjectBytes+1, strings.NewReader("")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized object = %v", err)
	}
	restored, err := RestoreArchiveObject(ctx, store, source.Name(), 5, strings.NewReader("12345"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored.BlobID(), id) || restored.CiphertextSize() != 5 || restored.CiphertextDigest() != sha256.Sum256([]byte("12345")) {
		t.Fatalf("restored = %x %d %x", restored.BlobID(), restored.CiphertextSize(), restored.CiphertextDigest())
	}
	if kind, version, err := restored.Backend(); err != nil || kind != "filesystem" || version != "" {
		t.Fatalf("Backend() = %q %q %v", kind, version, err)
	}
	if _, err := RestoreArchiveObject(ctx, store, source.Name(), 5, strings.NewReader("12345")); !errors.Is(err, ErrConflict) {
		t.Fatalf("second restore = %v, want ErrConflict", err)
	}
	reader, err := OpenArchiveObject(ctx, store, source)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(got) != "12345" {
		t.Fatalf("read back %q", got)
	}
	if empty, err := NamespaceEmpty(ctx, store); err != nil || empty {
		t.Fatalf("NamespaceEmpty(with object) = %t, %v", empty, err)
	}
	if err := DeleteRestoredObject(ctx, store, restored); err != nil {
		t.Fatal(err)
	}
	if err := DeleteRestoredObject(ctx, store, restored); err != nil {
		t.Fatalf("second delete = %v", err)
	}
	if empty, err := NamespaceEmpty(ctx, store); err != nil || !empty {
		t.Fatalf("NamespaceEmpty(after delete) = %t, %v", empty, err)
	}
}
