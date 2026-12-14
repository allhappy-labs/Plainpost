package accounttrust

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"math/big"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// NodeKeys are the Node's own private keys: the signing key of its trust
// record, which signs operator changes and Node documents, and the agreement
// key of that record.
type NodeKeys struct {
	NodeID          identity.DeviceID
	SigningScalar   [32]byte
	AgreementScalar [32]byte
	Entropy         io.Reader
}

func (keys NodeKeys) entropy() io.Reader {
	if keys.Entropy == nil {
		return rand.Reader
	}
	return keys.Entropy
}

// SigningPublic is the public key of the Node's signing key.
func (keys NodeKeys) SigningPublic() []byte {
	x, y := elliptic.P256().ScalarBaseMult(keys.SigningScalar[:])
	return elliptic.Marshal(elliptic.P256(), x, y)
}

// AgreementPublic is the public key of the Node's agreement key.
func (keys NodeKeys) AgreementPublic() []byte {
	x, y := elliptic.P256().ScalarBaseMult(keys.AgreementScalar[:])
	return elliptic.Marshal(elliptic.P256(), x, y)
}

// Sign makes a low-S P-256 signature over sha256(transcript), the form every
// account-v1 verifier accepts.
func (keys NodeKeys) Sign(transcript []byte) ([]byte, error) {
	return signLowS(keys.SigningScalar, transcript, keys.entropy())
}

func signLowS(scalar [32]byte, transcript []byte, entropy io.Reader) ([]byte, error) {
	curve := elliptic.P256()
	d := new(big.Int).SetBytes(scalar[:])
	if d.Sign() <= 0 || d.Cmp(curve.Params().N) >= 0 {
		return nil, ErrRejected
	}
	x, y := curve.ScalarBaseMult(scalar[:])
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(entropy, &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: curve, X: x, Y: y}, D: d}, digest[:])
	if err != nil {
		return nil, err
	}
	if half := new(big.Int).Rsh(new(big.Int).Set(curve.Params().N), 1); s.Cmp(half) > 0 {
		s.Sub(curve.Params().N, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature, nil
}
