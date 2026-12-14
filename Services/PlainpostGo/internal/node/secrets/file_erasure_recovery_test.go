package secrets

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestFileErasureRecoveryIsEncryptedRestartSafeAndExact(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	var key [32]byte
	key[0] = 9
	store, err := NewFileErasureRecoveryStore(filepath.Join(parent, "active.state"), key)
	if err != nil {
		t.Fatal(err)
	}
	value := ErasureRecovery{AccountID: identity.AccountID{1}, TargetHandle: [32]byte{2}, Credential: [32]byte{3}, Generation: 4}
	if err := store.Save(context.Background(), value); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(parent, "active.state"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) == string(mustEncodeRecovery(t, value)) {
		t.Fatal("recovery plaintext persisted")
	}
	restarted, err := NewFileErasureRecoveryStore(filepath.Join(parent, "active.state"), key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := restarted.Load(context.Background())
	if err != nil || got != value {
		t.Fatalf("restart recovery=%#v/%v", got, err)
	}
	wrong := value
	wrong.Generation++
	if err := restarted.Save(context.Background(), wrong); err == nil {
		t.Fatal("replacement recovery accepted")
	}
	if err := restarted.Clear(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Load(context.Background()); err == nil {
		t.Fatal("cleared recovery loaded")
	}
}

func mustEncodeRecovery(t *testing.T, value ErasureRecovery) []byte {
	t.Helper()
	result, err := EncodeErasureRecovery(value)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
