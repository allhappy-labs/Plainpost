// Package account holds the account protocol's types a Node account is made
// of: the trust v2 record and state (trust_v2.go) and their canonical
// transcripts, the shared signature primitives, and Central's root-signed key
// manifests.
package account

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/accountv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	maxManifestKeys    = accountv1.CentralBootstrapKeyManifestV1KeysMaxItems
	maxManifestOverlap = accountv1.CentralBootstrapKeyManifestResponseV1OverlapMaxItems
)

var (
	p256Order, _     = new(big.Int).SetString("FFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632551", 16)
	p256HalfOrder, _ = new(big.Int).SetString("7FFFFFFF800000007FFFFFFFFFFFFFFFDE737D56D38BCF4279DCE5617E3192A8", 16)

	p256OrderBytes     = [32]byte(p256Order.FillBytes(make([]byte, 32)))
	p256HalfOrderBytes = [32]byte(p256HalfOrder.FillBytes(make([]byte, 32)))
)

// ID preserves the central account package's API while consuming the shared
// frozen account identity.
type ID = identity.AccountID

// ParseID preserves the central account package's API while consuming the
// shared frozen account identity parser.
func ParseID(value string) (ID, error) { return identity.ParseAccountID(value) }

func parsePositiveUInt64(value string) (uint64, error) {
	if value == "" || len(value) > accountv1.PositiveUInt64MaxLength || value[0] == '0' || strings.IndexFunc(value, func(character rune) bool { return character < '0' || character > '9' }) >= 0 {
		return 0, errors.New("wire UInt64 is invalid")
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil || parsed == 0 {
		return 0, errors.New("wire UInt64 is invalid")
	}
	return parsed, nil
}

func validKeyID(value string) bool {
	if len(value) < accountv1.KeyIDMinLength || len(value) > accountv1.KeyIDMaxLength {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z') && !(character >= 'A' && character <= 'Z') && !(character >= '0' && character <= '9') && character != '.' && character != '_' && character != '-' {
			return false
		}
	}
	return true
}

// Platform is the Apple app platform a Central session's audience names
// (central/identity, central/link). Trust v2 records carry an open platform
// string instead (DeviceTrustRecordV2.Platform).
type Platform string

const (
	PlatformMacOS Platform = "macos"
	PlatformIOS   Platform = "ios"
)

// DeviceBundle contains exactly the public signing and agreement keys of a
// device. Private keys are never accepted at this boundary.
type DeviceBundle struct {
	SigningKey   []byte
	AgreementKey []byte
}

type PriorRecordDigest struct {
	DeviceID     identity.DeviceID
	RecordDigest [32]byte
}

// VerifyP256Signature reports whether signature, raw r ‖ s (32 bytes each),
// is a low-S ECDSA P-256 signature over SHA-256(transcriptBytes) by
// publicKey, an uncompressed SEC 1 point. It refuses r or s outside
// [1, n-1], s above n/2 and a key that is not on the curve.
func VerifyP256Signature(publicKey, transcriptBytes, signature []byte) bool {
	if len(signature) != 64 || len(publicKey) != 65 || publicKey[0] != 4 {
		return false
	}
	r, s := signature[:32], signature[32:]
	// s ≤ n/2 implies s < n.
	if allZero(r) || allZero(s) || bytes.Compare(r, p256OrderBytes[:]) >= 0 || bytes.Compare(s, p256HalfOrderBytes[:]) > 0 {
		return false
	}
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), publicKey)
	if err != nil {
		return false
	}
	digest := sha256.Sum256(transcriptBytes)
	var der [p256MaxDERSignature]byte
	return ecdsa.VerifyASN1(key, digest[:], appendDERSignature(der[:0], r, s))
}

// p256MaxDERSignature is the longest DER ECDSA-Sig-Value of two 32-byte
// integers: SEQUENCE header, and per integer a header, a sign byte and 32
// bytes.
const p256MaxDERSignature = 2 + 2*(2+1+32)

// appendDERSignature appends the DER ECDSA-Sig-Value { r, s } for the
// unsigned big-endian r and s, which are not zero.
func appendDERSignature(dst, r, s []byte) []byte {
	r, s = bytes.TrimLeft(r, "\x00"), bytes.TrimLeft(s, "\x00")
	length := derIntegerLength(r) + derIntegerLength(s)
	dst = append(dst, 0x30, byte(length))
	return appendDERInteger(appendDERInteger(dst, r), s)
}

func derIntegerLength(value []byte) int {
	if value[0]&0x80 != 0 {
		return 2 + 1 + len(value)
	}
	return 2 + len(value)
}

func appendDERInteger(dst, value []byte) []byte {
	if value[0]&0x80 != 0 {
		dst = append(dst, 0x02, byte(len(value)+1), 0)
	} else {
		dst = append(dst, 0x02, byte(len(value)))
	}
	return append(dst, value...)
}

func allZero(value []byte) bool {
	var any byte
	for _, b := range value {
		any |= b
	}
	return any == 0
}

func validP256PublicKey(value []byte) bool {
	if len(value) != 65 || value[0] != 4 {
		return false
	}
	_, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), value)
	return err == nil
}

func transcript(parts ...[]byte) []byte {
	var result []byte
	for _, part := range parts {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(part)))
		result = append(result, length[:]...)
		result = append(result, part...)
	}
	return result
}

func appendTranscriptPart(prefix, part []byte) []byte {
	result := append([]byte(nil), prefix...)
	return append(result, transcript(part)...)
}

func u16(value uint16) []byte {
	var result [2]byte
	binary.BigEndian.PutUint16(result[:], value)
	return result[:]
}

func u64[T ~uint64](value T) []byte {
	var result [8]byte
	binary.BigEndian.PutUint64(result[:], uint64(value))
	return result[:]
}

func canonicalTime(value time.Time) []byte { return []byte(value.UTC().Format(time.RFC3339Nano)) }

func sortedUniqueDeviceIDs(values []identity.DeviceID) bool {
	for index := 1; index < len(values); index++ {
		if bytes.Compare(values[index-1][:], values[index][:]) >= 0 {
			return false
		}
	}
	return true
}

func sortedManifestKeys(keys []ManifestKey) bool {
	return sort.SliceIsSorted(keys, func(left, right int) bool { return keys[left].ID < keys[right].ID })
}

// MaxTrustMembers bounds one trust state: five Macs, five iPhones or iPads,
// the Sync Node and a recovery key.
