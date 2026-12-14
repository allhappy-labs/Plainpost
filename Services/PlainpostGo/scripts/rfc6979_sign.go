//go:build ignore

// rfc6979_sign is a test-vector helper. It accepts only explicitly published
// synthetic fixture scalars and emits a deterministic low-S P-256 signature.
// It is excluded from production builds.
package main

import (
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
)

func main() {
	if len(os.Args) != 3 {
		fatal("usage: rfc6979_sign PRIVATE_SCALAR_HEX MESSAGE_HEX")
	}
	privateBytes, err := hex.DecodeString(os.Args[1])
	if err != nil || len(privateBytes) != 32 {
		fatal("invalid synthetic private scalar")
	}
	message, err := hex.DecodeString(os.Args[2])
	if err != nil {
		fatal("invalid message")
	}
	curve := elliptic.P256()
	order := curve.Params().N
	private := new(big.Int).SetBytes(privateBytes)
	if private.Sign() <= 0 || private.Cmp(order) >= 0 {
		fatal("invalid synthetic private scalar")
	}
	digest := sha256.Sum256(message)
	k := nonceRFC6979(privateBytes, digest[:], order)
	x, _ := curve.ScalarBaseMult(k.Bytes())
	r := new(big.Int).Mod(x, order)
	z := new(big.Int).SetBytes(digest[:])
	s := new(big.Int).Mul(r, private)
	s.Add(s, z)
	s.Mul(s, new(big.Int).ModInverse(k, order))
	s.Mod(s, order)
	if r.Sign() == 0 || s.Sign() == 0 {
		fatal("invalid deterministic signature")
	}
	half := new(big.Int).Rsh(new(big.Int).Set(order), 1)
	if s.Cmp(half) > 0 {
		s.Sub(order, s)
	}
	result := make([]byte, 64)
	r.FillBytes(result[:32])
	s.FillBytes(result[32:])
	fmt.Print(hex.EncodeToString(result))
}

func nonceRFC6979(private, hash []byte, order *big.Int) *big.Int {
	v := make([]byte, 32)
	for index := range v {
		v[index] = 1
	}
	k := make([]byte, 32)
	hashInteger := new(big.Int).SetBytes(hash)
	hashInteger.Mod(hashInteger, order)
	hashOctets := hashInteger.FillBytes(make([]byte, 32))
	k = keyed(k, append(append(append(append([]byte(nil), v...), 0), private...), hashOctets...))
	v = keyed(k, v)
	k = keyed(k, append(append(append(append([]byte(nil), v...), 1), private...), hashOctets...))
	v = keyed(k, v)
	for {
		v = keyed(k, v)
		candidate := new(big.Int).SetBytes(v)
		if candidate.Sign() > 0 && candidate.Cmp(order) < 0 {
			return candidate
		}
		k = keyed(k, append(append([]byte(nil), v...), 0))
		v = keyed(k, v)
	}
}

func keyed(key, value []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(value)
	return mac.Sum(nil)
}

func fatal(message string) {
	_, _ = fmt.Fprintln(os.Stderr, message)
	os.Exit(2)
}
