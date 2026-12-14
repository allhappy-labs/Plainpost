package trust

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TrustCheckpoint is a position in a chain: the coordinates and commit digest
// of one state. It is what the Node's head, its signed documents and a Central
// link name. It carries no policy; a device resumes verification from the
// device-local TrustCheckpointV2 (v2_verify.go), which does.
type TrustCheckpoint struct {
	Epoch        identity.TrustEpoch
	Revision     uint64
	CommitDigest [32]byte
}

// AtOrBefore orders positions of one chain. Equal coordinates with different
// digests are unordered, so they never compare as before.
func (left TrustCheckpoint) AtOrBefore(right TrustCheckpoint) bool {
	if left.Epoch.Uint64() != right.Epoch.Uint64() {
		return left.Epoch.Uint64() < right.Epoch.Uint64()
	}
	if left.Revision != right.Revision {
		return left.Revision < right.Revision
	}
	return left.CommitDigest == right.CommitDigest
}

// CheckpointOfV2 is the position of a v2 state.
func CheckpointOfV2(state account.TrustStateV2) TrustCheckpoint {
	return TrustCheckpoint{Epoch: state.Epoch, Revision: state.Revision, CommitDigest: account.TrustCommitV2Digest(state)}
}

func formatUInt64(value uint64) string { return new(big.Int).SetUint64(value).String() }

type checkpointWire struct {
	CommitDigest string `json:"commitDigest"`
	Epoch        string `json:"epoch"`
	Revision     string `json:"revision"`
}

// EncodeTrustCheckpointWire is the {"commitDigest","epoch","revision"} object
// the Node's documents and a Central link carry.
func EncodeTrustCheckpointWire(value TrustCheckpoint) ([]byte, error) {
	if value.Epoch == 0 || value.Revision == 0 {
		return nil, ErrRejected
	}
	return json.Marshal(checkpointWire{CommitDigest: b64(value.CommitDigest[:]), Epoch: formatUInt64(value.Epoch.Uint64()), Revision: formatUInt64(value.Revision)})
}

// DecodeTrustCheckpointWire reads a canonical checkpoint object.
func DecodeTrustCheckpointWire(document []byte) (TrustCheckpoint, error) {
	var wire checkpointWire
	if len(document) == 0 || len(document) > 256 {
		return TrustCheckpoint{}, ErrRejected
	}
	if _, ok := scanObjectV2(document); !ok {
		return TrustCheckpoint{}, ErrRejected
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&wire) != nil || decoder.More() {
		return TrustCheckpoint{}, ErrRejected
	}
	epoch, okEpoch := parseEpoch(wire.Epoch)
	revision, okRevision := parseRevision(wire.Revision)
	digest, okDigest := parseDigest(wire.CommitDigest)
	if !okEpoch || !okRevision || !okDigest {
		return TrustCheckpoint{}, ErrRejected
	}
	value := TrustCheckpoint{Epoch: epoch, Revision: revision, CommitDigest: digest}
	canonical, err := EncodeTrustCheckpointWire(value)
	if err != nil || !bytes.Equal(canonical, document) {
		return TrustCheckpoint{}, ErrRejected
	}
	return value, nil
}

// parts frames each value with a 4-byte big-endian length (the LP of
// trust-transcript.md).
func parts(values ...[]byte) []byte {
	var result []byte
	for _, value := range values {
		length := uint32(len(value))
		result = append(result, byte(length>>24), byte(length>>16), byte(length>>8), byte(length))
		result = append(result, value...)
	}
	return result
}

func u16(value uint16) []byte { return []byte{byte(value >> 8), byte(value)} }

func b64(value []byte) string { return base64.RawURLEncoding.EncodeToString(value) }

func canonicalSecond(value time.Time) string { return value.UTC().Format(time.RFC3339) }

func equalBundle(left, right account.DeviceBundle) bool {
	return bytes.Equal(left.SigningKey, right.SigningKey) && bytes.Equal(left.AgreementKey, right.AgreementKey)
}

func sharesAKey(left, right account.DeviceBundle) bool {
	return bytes.Equal(left.SigningKey, right.SigningKey) || bytes.Equal(left.AgreementKey, right.AgreementKey) || bytes.Equal(left.SigningKey, right.AgreementKey) || bytes.Equal(left.AgreementKey, right.SigningKey)
}
