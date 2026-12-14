package account

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"math/big"
	"testing"
)

// p256Vector is a valid low-S raw (r ‖ s) signature over transcript.
type p256Vector struct {
	publicKey, transcript, signature []byte
}

func newP256Vector(tb testing.TB, transcript []byte) (p256Vector, *ecdsa.PrivateKey) {
	tb.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	publicKey, err := key.PublicKey.Bytes()
	if err != nil {
		tb.Fatal(err)
	}
	return p256Vector{publicKey: publicKey, transcript: transcript, signature: signRawLowS(tb, key, transcript)}, key
}

func signRawLowS(tb testing.TB, key *ecdsa.PrivateKey, transcript []byte) []byte {
	tb.Helper()
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		tb.Fatal(err)
	}
	if s.Cmp(p256HalfOrderForTest()) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature
}

func p256HalfOrderForTest() *big.Int {
	return new(big.Int).Rsh(elliptic.P256().Params().N, 1)
}

// BenchmarkVerifyP256Signature is one request signature check: a signed
// request transcript is a few hundred bytes.
func BenchmarkVerifyP256Signature(b *testing.B) {
	vector, _ := newP256Vector(b, make([]byte, 320))
	b.ReportAllocs()
	for b.Loop() {
		if !VerifyP256Signature(vector.publicKey, vector.transcript, vector.signature) {
			b.Fatal("valid signature rejected")
		}
	}
}
