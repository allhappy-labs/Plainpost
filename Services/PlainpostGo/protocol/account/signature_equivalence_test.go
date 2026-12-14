package account

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"math/big"
	"testing"
)

// referenceVerifyP256Signature is the big.Int implementation
// VerifyP256Signature replaced; the tests below hold the two to the same
// verdict on every vector.
func referenceVerifyP256Signature(publicKey, transcriptBytes, signature []byte) bool {
	if len(signature) != 64 {
		return false
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), publicKey)
	if x == nil || y == nil || len(publicKey) != 65 || publicKey[0] != 4 {
		return false
	}
	r := new(big.Int).SetBytes(signature[:32])
	s := new(big.Int).SetBytes(signature[32:])
	if r.Sign() <= 0 || s.Sign() <= 0 || r.Cmp(p256Order) >= 0 || s.Cmp(p256Order) >= 0 || s.Cmp(p256HalfOrder) > 0 {
		return false
	}
	digest := sha256.Sum256(transcriptBytes)
	return ecdsa.Verify(&ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, digest[:], r, s)
}

func referenceValidP256PublicKey(value []byte) bool {
	x, y := elliptic.Unmarshal(elliptic.P256(), value)
	return len(value) == 65 && value[0] == 4 && x != nil && y != nil
}

func scalarBytes(value *big.Int) []byte { return value.FillBytes(make([]byte, 32)) }

func rawSignature(r, s []byte) []byte { return append(append([]byte(nil), r...), s...) }

func TestVerifyP256SignatureMatchesReference(t *testing.T) {
	n := elliptic.P256().Params().N
	p := elliptic.P256().Params().P
	half := new(big.Int).Rsh(n, 1)
	one := big.NewInt(1)

	type vector struct {
		name                       string
		publicKey, transcript, sig []byte
		want                       bool
	}
	var vectors []vector
	for index := range 64 {
		transcript := make([]byte, index*7)
		_, _ = rand.Read(transcript)
		valid, key := newP256Vector(t, transcript)
		r := new(big.Int).SetBytes(valid.signature[:32])
		s := new(big.Int).SetBytes(valid.signature[32:])
		highS := new(big.Int).Sub(n, s)
		other, _ := newP256Vector(t, transcript)
		compressed := elliptic.MarshalCompressed(elliptic.P256(), key.X, key.Y)
		offCurve := bytes.Clone(valid.publicKey)
		offCurve[64] ^= 1
		flipped := bytes.Clone(valid.signature)
		flipped[index%64] ^= 0x10
		tampered := append(bytes.Clone(transcript), 1)
		vectors = append(vectors,
			vector{"valid", valid.publicKey, transcript, valid.signature, true},
			vector{"high s", valid.publicKey, transcript, rawSignature(scalarBytes(r), scalarBytes(highS)), false},
			vector{"wrong key", other.publicKey, transcript, valid.signature, false},
			vector{"tampered transcript", valid.publicKey, tampered, valid.signature, false},
			vector{"flipped signature bit", valid.publicKey, transcript, flipped, false},
			vector{"compressed key", compressed, transcript, valid.signature, false},
			vector{"off-curve key", offCurve, transcript, valid.signature, false},
			vector{"short signature", valid.publicKey, transcript, valid.signature[:63], false},
			vector{"long signature", valid.publicKey, transcript, append(bytes.Clone(valid.signature), 0), false},
			vector{"r plus n", valid.publicKey, transcript, rawSignature(new(big.Int).Add(r, n).FillBytes(make([]byte, 33))[1:], scalarBytes(s)), false},
		)
	}
	_, key := newP256Vector(t, nil)
	publicKey, _ := key.PublicKey.Bytes()
	x := new(big.Int).SetBytes(publicKey[1:33])
	y := new(big.Int).SetBytes(publicKey[33:])
	xPlusP := new(big.Int).Add(x, p)
	zero := make([]byte, 32)
	ones := bytes.Repeat([]byte{0xff}, 32)
	edge := func(r, s *big.Int) []byte { return rawSignature(scalarBytes(r), scalarBytes(s)) }
	vectors = append(vectors,
		vector{"r zero", publicKey, nil, rawSignature(zero, scalarBytes(one)), false},
		vector{"s zero", publicKey, nil, rawSignature(scalarBytes(one), zero), false},
		vector{"r n", publicKey, nil, edge(n, one), false},
		vector{"r n-1", publicKey, nil, edge(new(big.Int).Sub(n, one), one), false},
		vector{"s n", publicKey, nil, edge(one, n), false},
		vector{"s half", publicKey, nil, edge(one, half), false},
		vector{"s half+1", publicKey, nil, edge(one, new(big.Int).Add(half, one)), false},
		vector{"all ones", publicKey, nil, rawSignature(ones, ones), false},
		vector{"empty key", nil, nil, edge(one, one), false},
		vector{"infinity", []byte{0}, nil, edge(one, one), false},
		vector{"prefix 3", append([]byte{3}, publicKey[1:]...), nil, edge(one, one), false},
		vector{"zero point", make([]byte, 65), nil, edge(one, one), false},
	)
	if xPlusP.BitLen() <= 256 {
		vectors = append(vectors, vector{"x plus p", append(append([]byte{4}, scalarBytes(xPlusP)...), scalarBytes(y)...), nil, edge(one, one), false})
	}

	for _, v := range vectors {
		reference := referenceVerifyP256Signature(v.publicKey, v.transcript, v.sig)
		if got := VerifyP256Signature(v.publicKey, v.transcript, v.sig); got != reference || got != v.want {
			t.Fatalf("%s: VerifyP256Signature = %v, reference = %v, want %v", v.name, got, reference, v.want)
		}
		if got, reference := validP256PublicKey(v.publicKey), referenceValidP256PublicKey(v.publicKey); got != reference {
			t.Fatalf("%s: validP256PublicKey = %v, reference = %v", v.name, got, reference)
		}
	}
}

// TestVerifyP256SignatureShortScalars covers r and s with leading zero bytes
// and with the top bit set, the DER encodings that need trimming or a sign
// byte.
func TestVerifyP256SignatureShortScalars(t *testing.T) {
	seen := map[string]bool{}
	for attempt := 0; attempt < 4096 && len(seen) < 4; attempt++ {
		transcript := []byte{byte(attempt), byte(attempt >> 8)}
		vector, _ := newP256Vector(t, transcript)
		var kind string
		switch {
		case vector.signature[0] == 0:
			kind = "r leading zero"
		case vector.signature[32] == 0:
			kind = "s leading zero"
		case vector.signature[0]&0x80 != 0:
			kind = "r high bit"
		default:
			kind = "plain"
		}
		seen[kind] = true
		if !VerifyP256Signature(vector.publicKey, vector.transcript, vector.signature) || !referenceVerifyP256Signature(vector.publicKey, vector.transcript, vector.signature) {
			t.Fatalf("%s: valid signature rejected", kind)
		}
	}
	for _, kind := range []string{"r leading zero", "s leading zero", "r high bit", "plain"} {
		if !seen[kind] {
			t.Fatalf("no %s vector in 4096 attempts", kind)
		}
	}
}
