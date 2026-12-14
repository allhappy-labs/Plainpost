// Package enrollment owns the Sync Node's installation-scoped enrollment
// identity and pending/active activation boundary.
package enrollment

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"math/big"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

// Identity is installation-scoped. It deliberately has no AccountID: one is
// admitted only by the atomic activation commit.
type Identity struct {
	NodeID            identity.DeviceID
	SigningScalar     [32]byte
	AgreementScalar   [32]byte
	NoiseStaticScalar [32]byte
	SetupSeed         [32]byte
}

type PublicIdentity struct {
	NodeID            identity.DeviceID
	SigningPublic     []byte
	AgreementPublic   []byte
	NoiseStaticPublic []byte
}

func GenerateIdentity(entropy io.Reader) (Identity, error) {
	if entropy == nil {
		entropy = rand.Reader
	}
	node, err := uuid.NewRandomFromReader(entropy)
	if err != nil {
		return Identity{}, errors.New("generate node identity")
	}
	signing, err := ecdsa.GenerateKey(elliptic.P256(), entropy)
	if err != nil {
		return Identity{}, errors.New("generate node signing key")
	}
	agreement, err := ecdsa.GenerateKey(elliptic.P256(), entropy)
	if err != nil {
		return Identity{}, errors.New("generate node agreement key")
	}
	noise, err := ecdh.X25519().GenerateKey(entropy)
	if err != nil {
		return Identity{}, errors.New("generate node noise key")
	}
	result := Identity{NodeID: identity.DeviceID(node)}
	copy(result.SigningScalar[:], signing.D.FillBytes(make([]byte, 32)))
	copy(result.AgreementScalar[:], agreement.D.FillBytes(make([]byte, 32)))
	copy(result.NoiseStaticScalar[:], noise.Bytes())
	if _, err := io.ReadFull(entropy, result.SetupSeed[:]); err != nil {
		return Identity{}, errors.New("generate node setup seed")
	}
	if !validIdentity(result) {
		return Identity{}, errors.New("generate node identity")
	}
	return result, nil
}

func (value Identity) Public() PublicIdentity {
	return PublicIdentity{
		NodeID:            value.NodeID,
		SigningPublic:     p256Public(value.SigningScalar),
		AgreementPublic:   p256Public(value.AgreementScalar),
		NoiseStaticPublic: x25519Public(value.NoiseStaticScalar),
	}
}

func validIdentity(value Identity) bool {
	if value.NodeID.IsZero() || value.SetupSeed == [32]byte{} || value.SigningScalar == value.AgreementScalar {
		return false
	}
	curve := elliptic.P256()
	for _, scalar := range [][32]byte{value.SigningScalar, value.AgreementScalar} {
		d := new(big.Int).SetBytes(scalar[:])
		if d.Sign() <= 0 || d.Cmp(curve.Params().N) >= 0 {
			return false
		}
	}
	_, err := ecdh.X25519().NewPrivateKey(value.NoiseStaticScalar[:])
	return err == nil
}

func p256Public(scalar [32]byte) []byte {
	x, y := elliptic.P256().ScalarBaseMult(scalar[:])
	return elliptic.Marshal(elliptic.P256(), x, y)
}

func x25519Public(scalar [32]byte) []byte {
	key, err := ecdh.X25519().NewPrivateKey(scalar[:])
	if err != nil {
		return nil
	}
	return key.PublicKey().Bytes()
}
