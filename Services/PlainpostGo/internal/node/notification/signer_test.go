package notification

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestSecretStoreSignerLoadsAndWipesSigningScalar(t *testing.T) {
	account := identity.AccountID{1}
	node := identity.DeviceID{2}
	store := &signerStore{value: scalarBytes(7)}
	signer, err := NewSecretStoreSigner(account, node, store)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("notification"))
	signature, err := signer.SignDigest(context.Background(), digest)
	if err != nil {
		t.Fatal(err)
	}
	key := &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256()}, D: new(big.Int).SetBytes(scalarBytes(7))}
	key.PublicKey.X, key.PublicKey.Y = elliptic.P256().ScalarBaseMult(scalarBytes(7))
	if !ecdsa.Verify(&key.PublicKey, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
		t.Fatal("secret-store signature did not verify")
	}
	if string(store.value) != string(make([]byte, 32)) {
		t.Fatal("signing scalar was not wiped")
	}
}

type signerStore struct{ value []byte }

func (store *signerStore) Get(context.Context, secrets.SecretRef) ([]byte, error) {
	return store.value, nil
}
func (*signerStore) Put(context.Context, secrets.SecretRef, []byte) error { return nil }
func (*signerStore) Delete(context.Context, secrets.SecretRef) error      { return nil }
func (*signerStore) Rotate(context.Context, secrets.KeyVersion) error     { return nil }

func scalarBytes(value byte) []byte {
	result := make([]byte, 32)
	result[31] = value
	return result
}
