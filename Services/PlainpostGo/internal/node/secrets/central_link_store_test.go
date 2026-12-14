package secrets

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestLiveCentralLinkIsEncryptedCASScopedAndRotationSafe(t *testing.T) {
	ctx := context.Background()
	store, pool, account := liveStore(t, keys(1, 0))
	node, _ := identity.ParseDeviceID("00000000-0000-4000-8000-000000000098")
	if _, found, err := store.LoadCentralLink(ctx, account, node); err != nil || found {
		t.Fatalf("empty link = %v %v", found, err)
	}
	first := []byte("central-link-credential-marker-v1")
	if _, err := store.CompareAndSwapCentralLink(ctx, account, node, 0, first); err != nil {
		t.Fatal(err)
	}
	var payload []byte
	if err := pool.QueryRow(ctx, "SELECT payload_ciphertext FROM node_central_link WHERE singleton").Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(payload, first) {
		t.Fatal("link stored in the clear")
	}
	if _, err := store.CompareAndSwapCentralLink(ctx, account, node, 0, first); !errors.Is(err, ErrConflict) {
		t.Fatalf("second create = %v", err)
	}
	second := []byte("central-link-credential-marker-v2")
	if _, err := store.CompareAndSwapCentralLink(ctx, account, node, 1, second); err != nil {
		t.Fatal(err)
	}
	store.Close()
	store, err := NewPostgresSecretStore(ctx, pool, staticSource{keys(2, 1)}, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Rotate(ctx, 2); err != nil {
		t.Fatal(err)
	}
	var version uint64
	if err := pool.QueryRow(ctx, "SELECT key_version FROM node_central_link WHERE singleton").Scan(&version); err != nil || version != 2 {
		t.Fatalf("rotated link key version = %d %v", version, err)
	}
	store.Close()
	store, err = NewPostgresSecretStore(ctx, pool, staticSource{keys(2, 0)}, StoreOptions{})
	if err != nil {
		t.Fatalf("retired-key restart = %v", err)
	}
	defer store.Close()
	loaded, found, err := store.LoadCentralLink(ctx, account, node)
	if err != nil || !found || loaded.Revision != 2 || !bytes.Equal(loaded.Plaintext, second) {
		t.Fatalf("load after rotation = %v %v %v", loaded, found, err)
	}
	otherNode, _ := identity.ParseDeviceID("00000000-0000-4000-8000-000000000097")
	if _, found, err := store.LoadCentralLink(ctx, account, otherNode); err != nil || found {
		t.Fatalf("another Node sees the link: %v %v", found, err)
	}
}
