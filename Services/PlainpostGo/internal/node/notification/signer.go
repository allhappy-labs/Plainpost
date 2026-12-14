package notification

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"fmt"
	"math/big"
	"runtime"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SecretStoreSigner keeps the Node signing scalar in the encrypted secret
// store. A scalar is loaded only for one signature and is wiped before return;
// no private key is copied into RuntimeDependencies or the notification
// outbox.
type SecretStoreSigner struct {
	account identity.AccountID
	node    identity.DeviceID
	store   secrets.SecretStore
}

func NewSecretStoreSigner(account identity.AccountID, node identity.DeviceID, store secrets.SecretStore) (*SecretStoreSigner, error) {
	if account.IsZero() || node.IsZero() || store == nil {
		return nil, fmt.Errorf("%w: notification signer", ErrConflict)
	}
	return &SecretStoreSigner{account: account, node: node, store: store}, nil
}

func (signer *SecretStoreSigner) NodeID() identity.DeviceID {
	if signer == nil {
		return identity.DeviceID{}
	}
	return signer.node
}

func (signer *SecretStoreSigner) SignDigest(ctx context.Context, digest [sha256.Size]byte) ([64]byte, error) {
	var result [64]byte
	if signer == nil || signer.store == nil || signer.account.IsZero() || signer.node.IsZero() {
		return result, fmt.Errorf("%w: notification signer", ErrConflict)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	ref, err := secrets.NewAccountSecretRef(signer.account, secrets.SecretKindNodeSigningPrivateKey)
	if err != nil {
		return result, fmt.Errorf("%w: notification signer secret", ErrConflict)
	}
	scalar, err := signer.store.Get(ctx, ref)
	if err != nil {
		return result, fmt.Errorf("%w: notification signer secret", ErrRetryable)
	}
	defer wipeSigningScalar(scalar)
	if len(scalar) != 32 {
		return result, fmt.Errorf("%w: notification signer secret", ErrConflict)
	}
	return signWithScalar(scalar, digest)
}

// LoadedScalarSigner signs with the Node installation identity's signing key,
// the key Central and every device hold for the Node. The scalar is loaded
// for one signature and wiped before return.
type LoadedScalarSigner struct {
	node identity.DeviceID
	load func(context.Context) ([32]byte, error)
}

func NewLoadedScalarSigner(node identity.DeviceID, load func(context.Context) ([32]byte, error)) (*LoadedScalarSigner, error) {
	if node.IsZero() || load == nil {
		return nil, fmt.Errorf("%w: notification signer", ErrConflict)
	}
	return &LoadedScalarSigner{node: node, load: load}, nil
}

func (signer *LoadedScalarSigner) NodeID() identity.DeviceID {
	if signer == nil {
		return identity.DeviceID{}
	}
	return signer.node
}

func (signer *LoadedScalarSigner) SignDigest(ctx context.Context, digest [sha256.Size]byte) ([64]byte, error) {
	var result [64]byte
	if signer == nil || signer.load == nil {
		return result, fmt.Errorf("%w: notification signer", ErrConflict)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	scalar, err := signer.load(ctx)
	if err != nil {
		return result, fmt.Errorf("%w: notification signer key", ErrRetryable)
	}
	defer wipeSigningScalar(scalar[:])
	return signWithScalar(scalar[:], digest)
}

func signWithScalar(scalar []byte, digest [sha256.Size]byte) ([64]byte, error) {
	var result [64]byte
	d := new(big.Int).SetBytes(scalar)
	if d.Sign() <= 0 || d.Cmp(elliptic.P256().Params().N) >= 0 {
		return result, fmt.Errorf("%w: notification signer secret", ErrConflict)
	}
	key := &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256()}, D: d}
	key.PublicKey.X, key.PublicKey.Y = elliptic.P256().ScalarBaseMult(scalar)
	r, s, err := ecdsa.Sign(cryptorand.Reader, key, digest[:])
	if err != nil {
		return result, fmt.Errorf("%w: notification signer", ErrRetryable)
	}
	halfOrder := new(big.Int).Rsh(new(big.Int).Set(elliptic.P256().Params().N), 1)
	if s.Cmp(halfOrder) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	r.FillBytes(result[:32])
	s.FillBytes(result[32:])
	return result, nil
}

var (
	_ NodeSigner = (*SecretStoreSigner)(nil)
	_ NodeSigner = (*LoadedScalarSigner)(nil)
)

func wipeSigningScalar(value []byte) {
	for index := range value {
		value[index] = 0
	}
	runtime.KeepAlive(value)
}
