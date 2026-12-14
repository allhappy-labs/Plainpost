package notification

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"errors"
	"math/big"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Node signs with its installation identity's key: the key Central and
// every device know as the Node's.
func TestLoadedScalarSignerSignsWithTheLoadedKey(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var scalar [32]byte
	key.D.FillBytes(scalar[:])
	node, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000009")
	signer, err := NewLoadedScalarSigner(node, func(context.Context) ([32]byte, error) { return scalar, nil })
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("refresh transcript"))
	signature, err := signer.SignDigest(context.Background(), digest)
	if err != nil {
		t.Fatal(err)
	}
	r, s := new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])
	if !ecdsa.Verify(&key.PublicKey, digest[:], r, s) || signer.NodeID() != node {
		t.Fatal("signature does not verify with the installation key")
	}
	failing, _ := NewLoadedScalarSigner(node, func(context.Context) ([32]byte, error) { return [32]byte{}, errors.New("no installation") })
	if _, err := failing.SignDigest(context.Background(), digest); !errors.Is(err, ErrRetryable) {
		t.Fatalf("unavailable key = %v, want retryable", err)
	}
}
