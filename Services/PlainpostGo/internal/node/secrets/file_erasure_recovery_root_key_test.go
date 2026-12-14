package secrets

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SEC-6 removed accepting a recovery file sealed under the mounted root key
// itself. Such a file is now refused at its first read (ErrCorrupt) and left as
// it was: nothing reseals it under the purpose key any more.
func TestFileErasureRecoveryRefusesRootKeyedFile(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	root := [32]byte{9}
	path := filepath.Join(parent, "active.state")
	value := ErasureRecovery{AccountID: identity.AccountID{1}, TargetHandle: [32]byte{2}, Credential: [32]byte{3}, Generation: 4}
	sealed, err := (&FileErasureRecoveryStore{key: root}).seal(mustEncodeRecovery(t, value))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewFileErasureRecoveryStore(path, root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got, err := store.Load(context.Background()); !errors.Is(err, ErrCorrupt) || got != (ErasureRecovery{}) {
		t.Fatalf("Load() = %#v, %v; want ErrCorrupt", got, err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, sealed) {
		t.Fatalf("the root-keyed file was rewritten (%v)", err)
	}
}
