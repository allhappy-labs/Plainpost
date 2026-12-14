package sessionauth

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var (
	ErrSequenceRejected        = errors.New("node request sequence rejected")
	ErrSequenceAlreadyConsumed = errors.New("node request sequence already consumed")
	// ErrRequestStale is returned only after the complete signed request has
	// been authenticated. Middleware may reconcile it non-mutatively, but it
	// must never dispatch a stale request.
	ErrRequestStale = errors.New("node request timestamp expired")
	// ErrSequenceUnavailable means the durable sequence owner could not
	// determine whether it consumed the request. Callers must retain the
	// request reservation rather than treat it as a deterministic rejection.
	ErrSequenceUnavailable = errors.New("node request sequence unavailable")
)

// LastSequenceHeader carries the last sequence a Node accepted for the
// authenticated principal on a node-sequence-rejected answer. The problem body
// stays the fixed two-field document; the header only lets a client that fell
// behind its own stream continue after it.
const LastSequenceHeader = "Plainpost-Node-Last-Sequence"

// SequenceRejection is a deterministic sequence rejection that knows the
// stream's last accepted sequence. It matches ErrSequenceRejected.
type SequenceRejection struct{ Last uint64 }

func (rejection SequenceRejection) Error() string {
	return ErrSequenceRejected.Error() + " (last " + strconv.FormatUint(rejection.Last, 10) + ")"
}

func (SequenceRejection) Is(target error) bool { return target == ErrSequenceRejected }

// Principal is the identity which a fully verified request may expose to a
// Node API handler. It deliberately has no credential or key material.
//
// AccountID, ClientID, NodeID and TrustEpoch name the request's sequence
// stream (Stream). PersonID and Role are the client's trust v2 record when the
// request was authorized: the person it belongs to and that person's role
// (account.RoleAdmin or account.RoleMember). A role change re-signs the
// person's records, so the next request carries the new role.
type Principal struct {
	AccountID        identity.AccountID
	ClientID, NodeID identity.DeviceID
	TrustEpoch       identity.TrustEpoch
	PersonID         [16]byte
	Role             string
}

// Stream is the principal's sequence stream: everything but the trust record
// facts, which may change while the stream continues.
func (principal Principal) Stream() Principal {
	return Principal{AccountID: principal.AccountID, ClientID: principal.ClientID, NodeID: principal.NodeID, TrustEpoch: principal.TrustEpoch}
}

// IsAdmin reports whether the request's client is an admin device.
func (principal Principal) IsAdmin() bool { return principal.Role == RoleAdmin }

// RoleAdmin is the trust v2 admin role (account.RoleAdmin).
const RoleAdmin = "admin"

// SequenceRepository provides one strictly increasing, durable sequence
// stream per account/client/node/trust epoch. Implementations accept a value
// only if it is above the stream's last accepted value (any value starts a
// stream with no record), so each value is accepted at most once. A gap is
// accepted on purpose: the client only ever signs increasing values, and a
// Node that lost recent writes (restore, reset, crash) must not wedge a client
// that already used them. A rejection reports the last value as a
// SequenceRejection.
type SequenceRepository interface {
	Consume(context.Context, Principal, uint64, [32]byte) error
	// Reconcile reports only an already-consumed exact request. It never
	// advances a sequence, so middleware can safely use it for authenticated
	// stale retries without reopening request dispatch.
	Reconcile(context.Context, Principal, uint64, [32]byte) error
}

// ErrTrustHeadChanged is StampedSequences' answer when the stored trust head
// is no longer the one the request was authorized under. Nothing was
// consumed: the request is authorized again against the current head.
var ErrTrustHeadChanged = errors.New("node trust head changed since authorization")

// TrustStamp identifies one stored trust head envelope: every head write
// bumps its revision and seals under a fresh random nonce, so one stamp is
// one head.
type TrustStamp struct {
	Revision uint64
	Nonce    []byte
}

// KeptAuthority is a CurrentAuthority that can also authorize against the
// trust head it read last, without reading the store, and reports that
// head's stamp. ok is false whenever that head does not accept the request
// or there is none: only an acceptance is answered from it.
type KeptAuthority interface {
	AuthorizeKept(context.Context, Candidate) (principal Principal, stamp TrustStamp, ok bool)
}

// StampedSequences consumes a sequence as Consume does, but only while the
// stored trust head still carries stamp, checked in the same statement;
// otherwise it consumes nothing and answers ErrTrustHeadChanged.
type StampedSequences interface {
	ConsumeUnderTrust(context.Context, Principal, uint64, [32]byte, TrustStamp) error
}

// SequenceWindow is an in-memory owner for deterministic middleware tests.
// Production always uses the PostgreSQL repository so restarts cannot reopen a
// replay window.
type SequenceWindow struct {
	mu   sync.Mutex
	next map[Principal]sequenceCursor // keyed by Principal.Stream
}

type sequenceCursor struct {
	lastSequence uint64
	lastDigest   [32]byte
	hasLast      bool
}

func NewSequenceWindow() *SequenceWindow {
	return &SequenceWindow{next: make(map[Principal]sequenceCursor)}
}

func (window *SequenceWindow) Consume(_ context.Context, principal Principal, sequence uint64, digest [32]byte) error {
	if window == nil || sequence == 0 || principal.AccountID.IsZero() || principal.ClientID.IsZero() || principal.NodeID.IsZero() || principal.ClientID == principal.NodeID || principal.TrustEpoch.Uint64() == 0 {
		return ErrSequenceRejected
	}
	window.mu.Lock()
	defer window.mu.Unlock()
	cursor := window.next[principal.Stream()]
	if cursor.hasLast && sequence == cursor.lastSequence && digest == cursor.lastDigest {
		return ErrSequenceAlreadyConsumed
	}
	if cursor.hasLast && sequence <= cursor.lastSequence {
		return SequenceRejection{Last: cursor.lastSequence}
	}
	window.next[principal.Stream()] = sequenceCursor{lastSequence: sequence, lastDigest: digest, hasLast: true}
	return nil
}

func (window *SequenceWindow) Reconcile(_ context.Context, principal Principal, sequence uint64, digest [32]byte) error {
	if window == nil || sequence == 0 || principal.AccountID.IsZero() || principal.ClientID.IsZero() || principal.NodeID.IsZero() || principal.ClientID == principal.NodeID || principal.TrustEpoch.Uint64() == 0 {
		return ErrSequenceRejected
	}
	window.mu.Lock()
	defer window.mu.Unlock()
	cursor := window.next[principal.Stream()]
	if cursor.hasLast && sequence == cursor.lastSequence && digest == cursor.lastDigest {
		return ErrSequenceAlreadyConsumed
	}
	return ErrSequenceRejected
}
