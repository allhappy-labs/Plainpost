// Package accounttrust keeps the account's device-signed trust chain on the
// Node, which is the account: it orders trust changes (genesis, joins,
// removals, operator admissions) and authorizes signed client requests
// against its own head, with no network call on the request path.
package accounttrust

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

var (
	// ErrRejected is a definite verdict; it carries sessionauth's rejection
	// classification so the middleware answers 401.
	ErrRejected = fmt.Errorf("%w: account trust rejected", sessionauth.ErrRejected)
	// ErrUnavailable is operational and retryable; it carries sessionauth's
	// unavailable classification so the middleware answers 503 and the
	// client keeps its sequence reservation.
	ErrUnavailable = fmt.Errorf("%w: account trust is unavailable", sessionauth.ErrSequenceUnavailable)
	// ErrNotSeeded means the Node has no trust head yet.
	ErrNotSeeded = fmt.Errorf("%w: account trust head is not seeded", ErrUnavailable)
	// ErrConflict means the head changed since it was loaded; nothing was
	// written.
	ErrConflict = errors.New("account trust head changed")
)

// Head is the Node's trusted position in the account's trust chain. The
// chain it holds in node_trust_commits runs contiguously from Base to
// Checkpoint. CommitWire is the head state's canonical account.trust-state.v2
// wire (a v2 commit is the signed state alone).
type Head struct {
	// Revision is the store's CAS revision, bumped by every write.
	Revision   uint64
	Checkpoint trust.TrustCheckpoint
	CommitWire []byte
	// Base is the first commit the Node holds; FromGenesis is true once that
	// is the account's genesis commit.
	Base        trust.TrustCheckpoint
	FromGenesis bool
}

// Commit is one stored commit of the chain.
type Commit struct {
	Checkpoint trust.TrustCheckpoint
	Previous   *[32]byte
	CommitWire []byte
	// EntryWire is the account.trust-history-entry.v2 with its evidence, or
	// nil when the Node holds only the commit.
	EntryWire []byte
}

func cloneHead(value Head) Head {
	value.CommitWire = append([]byte(nil), value.CommitWire...)
	return value
}

// checkpointAtOrBefore orders checkpoints of one chain. Equal coordinates
// with different digests are unordered, so they never compare as before.
func checkpointAtOrBefore(left, right trust.TrustCheckpoint) bool { return left.AtOrBefore(right) }

// MaxHeadPlaintextBytes bounds the sealed head document: a 512-member state
// (account.MaxTrustStateV2WireBytes) in base64url with the head's other
// members. The sealed row holds up to 1 MiB (migration 0107).
const MaxHeadPlaintextBytes = 1 << 20

// ParseHeadState is the v2 state of a head's commit wire.
func ParseHeadState(commitWire []byte) (account.TrustStateV2, error) {
	state, err := trust.DecodeTrustStateV2(commitWire)
	if err != nil {
		return account.TrustStateV2{}, ErrRejected
	}
	return state, nil
}

// validHeadShape checks the parts of a head that need no history: its commit
// wire is canonical and is the commit at Checkpoint, and Base is not after
// Checkpoint.
func validHeadShape(head Head) bool {
	if head.Revision == 0 || head.Checkpoint.Epoch == 0 || head.Checkpoint.Revision == 0 || head.Base.Epoch == 0 || head.Base.Revision == 0 || !checkpointAtOrBefore(head.Base, head.Checkpoint) {
		return false
	}
	state, err := ParseHeadState(head.CommitWire)
	return err == nil && trust.CheckpointOfV2(state) == head.Checkpoint
}

// validSuccessorHead is the store-level monotonic rule: a write never moves
// the head back or sideways, never moves Base later, never forgets that the
// chain starts at genesis.
func validSuccessorHead(previous, next Head) bool {
	return validHeadShape(next) && next.Revision == previous.Revision+1 && checkpointAtOrBefore(previous.Checkpoint, next.Checkpoint) && checkpointAtOrBefore(next.Base, previous.Base) && (!previous.FromGenesis || next.FromGenesis && next.Base == previous.Base)
}

type headWire struct {
	AccountID       string         `json:"accountID"`
	Base            checkpointWire `json:"base"`
	Checkpoint      checkpointWire `json:"checkpoint"`
	FromGenesis     bool           `json:"fromGenesis"`
	Kind            string         `json:"kind"`
	NodeID          string         `json:"nodeID"`
	TrustCommitWire string         `json:"trustCommitWire"`
}

type checkpointWire struct {
	CommitDigest string `json:"commitDigest"`
	Epoch        string `json:"epoch"`
	Revision     string `json:"revision"`
}

// headKind is the encrypted head's document. v3 holds a trust v2 state.
const headKind = "node.trust-head.v3"

func encodeHead(accountID identity.AccountID, node identity.DeviceID, head Head) ([]byte, error) {
	if !validHeadShape(head) {
		return nil, ErrRejected
	}
	return json.Marshal(headWire{AccountID: accountID.String(), Base: encodeCheckpoint(head.Base), Checkpoint: encodeCheckpoint(head.Checkpoint), FromGenesis: head.FromGenesis, Kind: headKind, NodeID: node.String(), TrustCommitWire: base64.RawURLEncoding.EncodeToString(head.CommitWire)})
}

func decodeHead(accountID identity.AccountID, node identity.DeviceID, revision uint64, plain []byte) (Head, error) {
	if revision == 0 || len(plain) == 0 || len(plain) > MaxHeadPlaintextBytes {
		return Head{}, ErrRejected
	}
	var wire headWire
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil || decoder.Decode(&struct{}{}) == nil || wire.Kind != headKind || wire.AccountID != accountID.String() || wire.NodeID != node.String() {
		return Head{}, ErrRejected
	}
	canonical, err := json.Marshal(wire)
	if err != nil || !bytes.Equal(canonical, plain) {
		return Head{}, ErrRejected
	}
	head := Head{Revision: revision, FromGenesis: wire.FromGenesis}
	if head.Checkpoint, err = decodeCheckpoint(wire.Checkpoint); err != nil {
		return Head{}, ErrRejected
	}
	if head.Base, err = decodeCheckpoint(wire.Base); err != nil {
		return Head{}, ErrRejected
	}
	if head.CommitWire, err = base64.RawURLEncoding.Strict().DecodeString(wire.TrustCommitWire); err != nil || base64.RawURLEncoding.EncodeToString(head.CommitWire) != wire.TrustCommitWire {
		return Head{}, ErrRejected
	}
	if !validHeadShape(head) {
		return Head{}, ErrRejected
	}
	return head, nil
}

func encodeCheckpoint(value trust.TrustCheckpoint) checkpointWire {
	return checkpointWire{CommitDigest: base64.RawURLEncoding.EncodeToString(value.CommitDigest[:]), Epoch: strconv.FormatUint(value.Epoch.Uint64(), 10), Revision: strconv.FormatUint(value.Revision, 10)}
}

func decodeCheckpoint(wire checkpointWire) (trust.TrustCheckpoint, error) {
	epochValue, err := strconv.ParseUint(wire.Epoch, 10, 64)
	if err != nil || strconv.FormatUint(epochValue, 10) != wire.Epoch {
		return trust.TrustCheckpoint{}, ErrRejected
	}
	epoch, err := identity.NewTrustEpoch(epochValue)
	if err != nil {
		return trust.TrustCheckpoint{}, ErrRejected
	}
	revision, err := strconv.ParseUint(wire.Revision, 10, 64)
	if err != nil || revision == 0 || strconv.FormatUint(revision, 10) != wire.Revision {
		return trust.TrustCheckpoint{}, ErrRejected
	}
	digest, err := decodeExact(wire.CommitDigest, 32)
	if err != nil {
		return trust.TrustCheckpoint{}, ErrRejected
	}
	checkpoint := trust.TrustCheckpoint{Epoch: epoch, Revision: revision}
	copy(checkpoint.CommitDigest[:], digest)
	return checkpoint, nil
}

func decodeExact(value string, length int) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(decoded) != length || base64.RawURLEncoding.EncodeToString(decoded) != value {
		return nil, ErrRejected
	}
	return decoded, nil
}
