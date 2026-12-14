package nodetest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Keychain is the fake ThisDeviceOnly Keychain: one serialized endpoint record per account. It outlives
// every Custody opened over it, so reopening a Custody is a process restart (README: "the custody record
// survives, memory doesn't").
type Keychain struct {
	mu      sync.Mutex
	records map[string][]byte
	writes  int
}

// NewKeychain is an empty Keychain.
func NewKeychain() *Keychain { return &Keychain{records: map[string][]byte{}} }

// Raw is the stored record's bytes (nil when absent).
func (k *Keychain) Raw(account string) []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]byte(nil), k.records[account]...)
}

// Writes counts record writes.
func (k *Keychain) Writes() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.writes
}

func (k *Keychain) load(account string) (*custodyRecord, bool) {
	k.mu.Lock()
	raw, ok := k.records[account]
	k.mu.Unlock()
	if !ok {
		return nil, false
	}
	var record custodyRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		panic(fmt.Sprintf("nodetest: keychain record %q: %v", account, err))
	}
	return &record, true
}

func (k *Keychain) store(account string, record *custodyRecord) {
	raw, err := json.Marshal(record)
	if err != nil {
		panic(err)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.records[account] = raw
	k.writes++
}

// custodyRecord is SyncNodeEndpointStore's record: the binding, the stream and what it keeps. ClientID is
// the device's client ID (the membership's); StreamOwner is the client whose request stream the record
// counts (they differ after the same keys signed in again under a new device ID, until BindClient).
type custodyRecord struct {
	NodeAccountID string          `json:"nodeAccountID"`
	ClientID      string          `json:"clientID"`
	StreamOwner   string          `json:"streamOwner"`
	NodeID        string          `json:"nodeID"`
	TrustEpoch    uint64          `json:"trustEpoch"`
	Endpoint      string          `json:"endpoint"`
	Audience      string          `json:"audience"`
	Refusal       string          `json:"refusal,omitempty"`
	NextSequence  uint64          `json:"nextSequence"`
	Terminal      bool            `json:"terminal,omitempty"`
	Pending       *pendingRecord  `json:"pending,omitempty"`
	Retained      *retainedRecord `json:"retained,omitempty"`
}

type pendingRecord struct {
	Sequence   uint64    `json:"sequence"`
	IssuedAt   time.Time `json:"issuedAt"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	BodySHA256 [32]byte  `json:"bodySHA256"`
	Digest     [32]byte  `json:"digest"`
	// Body is kept only for a delta read and a mutation (the replay body); others live in memory.
	Body []byte `json:"body,omitempty"`
}

// retainedRecord is the retained /v1/mutations request (SyncNodeRetainedMutation).
type retainedRecord struct {
	Sequence uint64    `json:"sequence"`
	IssuedAt time.Time `json:"issuedAt"`
	Digest   [32]byte  `json:"digest"`
	Body     []byte    `json:"body"`
}

// Enrollment is one account's trusted-Node binding (what join leaves in the record).
type Enrollment struct {
	NodeAccountID string
	ClientID      string
	NodeID        string
	TrustEpoch    uint64
	// Endpoint is https://host:port; the audience is its host:port.
	Endpoint     string
	NextSequence uint64
}

// LaneEnrollment is the lane vectors' session: account 11111111-1111-4111-8111-111111111111, client
// 33333333-3333-4333-8333-333333333333, the session's Node, trust epoch 1, node.example.ts.net:8443.
func LaneEnrollment(nextSequence uint64) Enrollment {
	return Enrollment{NodeAccountID: "11111111-1111-4111-8111-111111111111", ClientID: "33333333-3333-4333-8333-333333333333",
		NodeID: VectorNode, TrustEpoch: 1, Endpoint: "https://" + DefaultHost, NextSequence: nextSequence}
}

// Custody is a fake host custody (P6-a's CoreNodeSessionHost) over a Keychain with a software P-256
// key standing in for the Secure Enclave. Bodies of requests that aren't kept live in this instance's
// memory, so a new Custody over the same Keychain is a restart.
type Custody struct {
	keychain *Keychain
	key      *ecdsa.PrivateKey

	recordMu sync.Mutex // one record change at a time
	mu       sync.Mutex
	bodies   map[string][]byte // account → in-memory pending body
	leases   map[string]fakeLease
	leaseIDs int
	calls    []string
}

var _ nodeclient.Custody = (*Custody)(nil)

type fakeLease struct {
	id     string
	holder nodeclient.LeaseHolder
}

// NewKey is a fresh software P-256 key.
func NewKey() *ecdsa.PrivateKey {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	return key
}

// KeyFromScalar is the P-256 key with private scalar d (big-endian), e.g. the lane vectors' 31 × 0 ‖ 7.
func KeyFromScalar(d []byte) *ecdsa.PrivateKey {
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), leftPad(d, 32))
	if err != nil {
		panic(err)
	}
	return key
}

func leftPad(raw []byte, size int) []byte {
	if len(raw) >= size {
		return raw
	}
	return append(make([]byte, size-len(raw)), raw...)
}

// NewCustody opens custody over keychain with key. Issue times come from the caller (its Clock).
func NewCustody(keychain *Keychain, key *ecdsa.PrivateKey) *Custody {
	return &Custody{keychain: keychain, key: key, bodies: map[string][]byte{}, leases: map[string]fakeLease{}}
}

// Reopen is a restart: a new Custody over the same Keychain and key, with nothing in memory.
func (c *Custody) Reopen() *Custody { return NewCustody(c.keychain, c.key) }

// Keychain is the custody's Keychain.
func (c *Custody) Keychain() *Keychain { return c.keychain }

// PublicKey is the signing key's uncompressed SEC 1 point.
func (c *Custody) PublicKey() []byte {
	raw, err := c.key.PublicKey.Bytes()
	if err != nil {
		panic(err)
	}
	return raw
}

// Verification is what a Node needs to accept this custody's requests for account.
func (c *Custody) Verification(account string) *Verification {
	record, ok := c.keychain.load(account)
	if !ok {
		panic("nodetest: verification for an unenrolled account " + account)
	}
	return &Verification{NodeAccountID: record.NodeAccountID, NodeID: record.NodeID, Audience: record.Audience, PublicKey: c.PublicKey()}
}

// Enroll writes account's record (as join does).
func (c *Custody) Enroll(account string, enrollment Enrollment) {
	next := enrollment.NextSequence
	if next == 0 {
		next = 1
	}
	c.keychain.store(account, &custodyRecord{NodeAccountID: enrollment.NodeAccountID, ClientID: enrollment.ClientID, NodeID: enrollment.NodeID,
		StreamOwner: enrollment.ClientID, TrustEpoch: enrollment.TrustEpoch, Endpoint: enrollment.Endpoint, Audience: strings.TrimPrefix(enrollment.Endpoint, "https://"), NextSequence: next})
}

// SignInAgain makes the device's client ID clientID while the record still counts the old client's
// stream (the same keys signed in again under a new device ID): BindClient(clientID) then resets it.
func (c *Custody) SignInAgain(account, clientID string) {
	_ = c.update(account, func(record *custodyRecord) error { record.ClientID = clientID; return nil })
}

// Refuse makes Check refuse account (notAdmitted) for reason ("" admits it again).
func (c *Custody) Refuse(account, reason string) {
	c.update(account, func(record *custodyRecord) error { record.Refusal = reason; return nil })
}

// Calls is the custody calls so far ("check acc-0", "prepare acc-0 GET /v1/status", "settle acc-0 1 commit", …).
func (c *Custody) Calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

func (c *Custody) log(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, fmt.Sprintf(format, args...))
}

var errNotEnrolled = errors.New("nodetest: account has no endpoint record")

func (c *Custody) update(account string, change func(*custodyRecord) error) error {
	c.recordMu.Lock()
	defer c.recordMu.Unlock()
	record, ok := c.keychain.load(account)
	if !ok {
		return errNotEnrolled
	}
	if err := change(record); err != nil {
		return err
	}
	c.keychain.store(account, record)
	return nil
}

func refused(refusal nodeclient.Refusal) error { return &nodeclient.CustodyRefusal{Refusal: refusal} }

// Observation is the custody record as lane-v1 observes it: what the port doesn't expose (the next
// sequence, the retained mutation's idempotency key) included.
type Observation struct {
	NextSequence uint64
	Terminal     bool
	Pending      *nodeclient.HeldRequest
	// RetainedKey is the retained mutation's idempotency key ("" when none is retained).
	RetainedKey string
	Retained    *nodeclient.HeldRequest
}

// Observe is account's record for a test or a vector observation (not a custody call).
func (c *Custody) Observe(account string) (Observation, bool) {
	record, ok := c.keychain.load(account)
	if !ok {
		return Observation{}, false
	}
	state := c.held(account, record)
	observation := Observation{NextSequence: record.NextSequence, Terminal: record.Terminal, Pending: state.Pending, Retained: state.RetainedMutation}
	if record.Retained != nil {
		if operation, _, err := decodeMutationBody(record.Retained.Body); err == nil {
			observation.RetainedKey = operation.IdempotencyKey
		}
	}
	return observation, true
}

func (c *Custody) Check(_ context.Context, account string) (nodeclient.SessionCheck, error) {
	c.log("check %s", account)
	record, ok := c.keychain.load(account)
	if !ok {
		return nodeclient.SessionCheck{Refusal: nodeclient.RefusalNoSession}, nil
	}
	if record.Refusal != "" {
		return nodeclient.SessionCheck{Refusal: nodeclient.RefusalNotAdmitted}, nil
	}
	clientID, err := identity.ParseDeviceID(record.ClientID)
	if err != nil {
		return nodeclient.SessionCheck{}, err
	}
	nodeID, err := identity.ParseDeviceID(record.NodeID)
	if err != nil {
		return nodeclient.SessionCheck{}, err
	}
	epoch, err := identity.NewTrustEpoch(record.TrustEpoch)
	if err != nil {
		return nodeclient.SessionCheck{}, err
	}
	binding := record.NodeAccountID + "|" + record.NodeID + "|" + strconv.FormatUint(record.TrustEpoch, 10)
	return nodeclient.SessionCheck{ReadWrite: true, Binding: binding, ClientID: clientID, NodeID: nodeID, TrustEpoch: epoch,
		Endpoint: record.Endpoint, Audience: record.Audience}, nil
}

func (c *Custody) BindClient(_ context.Context, account string, clientID identity.DeviceID) (bool, error) {
	id := clientID.String()
	c.log("bindClient %s %s", account, id)
	reset := false
	err := c.update(account, func(record *custodyRecord) error {
		if record.ClientID != id {
			return refused(nodeclient.RefusalClientMismatch)
		}
		if record.Terminal || record.StreamOwner == id {
			return nil
		}
		reset = true
		record.StreamOwner, record.NextSequence, record.Pending, record.Retained = id, 1, nil, nil
		c.mu.Lock()
		delete(c.bodies, account)
		c.mu.Unlock()
		return nil
	})
	if errors.Is(err, errNotEnrolled) {
		err = refused(nodeclient.RefusalNoSession)
	}
	return reset, err
}

// keepsBody is where today's store keeps a body across a restart: a delta read's replay body and a
// mutation.
func keepsBody(method, path string) bool {
	return method == "POST" && (path == "/v1/mail/deltas" || path == "/v1/mutations")
}

func isMutation(method, path string) bool { return method == "POST" && path == "/v1/mutations" }

func (c *Custody) Prepare(_ context.Context, request nodeclient.PrepareRequest) (nodeclient.Prepared, error) {
	account := request.NodeAccount
	c.log("prepare %s %s %s", account, request.Method, request.Path)
	var prepared nodeclient.Prepared
	err := c.update(account, func(record *custodyRecord) error {
		if record.Refusal != "" {
			return refused(nodeclient.RefusalNotAdmitted)
		}
		c.mu.Lock()
		lease, leased := c.leases[account]
		c.mu.Unlock()
		if leased && lease.holder != nodeclient.LeaseLane {
			return refused(nodeclient.RefusalLaneSuspended)
		}
		if record.Terminal {
			return refused(nodeclient.RefusalTerminal)
		}
		switch request.Method {
		case "GET", "POST", "PUT", "DELETE":
		default:
			return refused(nodeclient.RefusalInvalidRequest)
		}
		if request.IssuedAt.Nanosecond() != 0 || request.Path == "" || len(request.Path) > 4096 || len(request.Body) > 1<<20 {
			return refused(nodeclient.RefusalInvalidRequest)
		}
		if request.Path == "/v1/mutations" {
			if _, _, err := decodeMutationBody(request.Body); request.Method != "POST" || err != nil {
				return refused(nodeclient.RefusalInvalidRequest)
			}
		}
		newly := record.Pending == nil
		if !newly {
			// The same request again is the pending reservation (a replay); a different one must wait.
			existing := c.held(account, record).Pending.Body
			pending := record.Pending
			if existing == nil || pending.Method != request.Method || pending.Path != request.Path || !bytes.Equal(existing, request.Body) {
				return refused(nodeclient.RefusalPendingMismatch)
			}
		} else {
			body := sha256.Sum256(request.Body)
			pending := &pendingRecord{Sequence: record.NextSequence, IssuedAt: request.IssuedAt.UTC(), Method: request.Method, Path: request.Path,
				BodySHA256: body}
			if keepsBody(request.Method, request.Path) {
				pending.Body = append([]byte{}, request.Body...)
			}
			record.Pending = pending
		}
		pending := record.Pending
		signed := SignedRequest{AccountID: record.NodeAccountID, ClientID: record.ClientID, NodeID: record.NodeID, TrustEpoch: record.TrustEpoch,
			Audience: record.Audience, Sequence: pending.Sequence, Method: pending.Method, Path: pending.Path,
			BodySHA256: pending.BodySHA256, IssuedAt: pending.IssuedAt}
		// The transcript's own rules (protocol/nodesession, as Swift's SignedRequestV1): custody refuses a
		// request it can't sign, and nothing is reserved.
		if !validTranscript(signed) {
			if newly {
				record.Pending = nil
			}
			return refused(nodeclient.RefusalInvalidRequest)
		}
		signature, err := c.sign(RequestTranscript(signed))
		if err != nil {
			return err
		}
		signed.Signature = signature
		header := EncodeSignedRequestHeader(signed)
		if newly {
			pending.Digest = RequestDigest(signed)
			if isMutation(request.Method, request.Path) {
				record.Retained = &retainedRecord{Sequence: pending.Sequence, IssuedAt: pending.IssuedAt, Digest: pending.Digest,
					Body: append([]byte{}, request.Body...)}
			}
			c.mu.Lock()
			c.bodies[account] = append([]byte{}, request.Body...)
			c.mu.Unlock()
		}
		prepared = nodeclient.Prepared{Reservation: nodeclient.Reservation{Sequence: pending.Sequence, IssuedAt: pending.IssuedAt, Digest: pending.Digest},
			Header: header, SignedRequestDigest: sha256.Sum256([]byte(header)), NewlyReserved: newly}
		return nil
	})
	if errors.Is(err, errNotEnrolled) {
		err = refused(nodeclient.RefusalNoSession)
	}
	return prepared, err
}

func (c *Custody) Settle(_ context.Context, account string, reservation *nodeclient.Reservation, outcome nodeclient.SettleOutcome) (nodeclient.SettleResult, error) {
	if reservation != nil {
		c.log("settle %s %d %s", account, reservation.Sequence, outcome.Kind)
	} else {
		c.log("settle %s - %s", account, outcome.Kind)
	}
	var result nodeclient.SettleResult
	err := c.update(account, func(record *custodyRecord) error {
		if record.Terminal {
			return refused(nodeclient.RefusalTerminal)
		}
		if outcome.Kind == nodeclient.SettleClearRetained {
			record.Retained = nil
			return nil
		}
		if reservation == nil || reservation.Sequence == 0 {
			return refused(nodeclient.RefusalInvalidRequest)
		}
		pending := record.Pending
		if pending == nil || pending.Sequence != reservation.Sequence || pending.Digest != reservation.Digest {
			return refused(nodeclient.RefusalReservationMismatch)
		}
		forget := func() {
			record.Pending = nil
			c.mu.Lock()
			delete(c.bodies, account)
			c.mu.Unlock()
		}
		// commit is SyncNodeEndpointStore.commitPending: only a /v1/mutations request touches the retained
		// mutation; an accepted sequence binds an unbound stream.
		commit := func(retain bool) {
			if pending.Sequence == math.MaxUint64 {
				record.Terminal, record.Retained = true, nil
			} else {
				record.NextSequence = max(record.NextSequence, pending.Sequence+1)
				if isMutation(pending.Method, pending.Path) && !retain {
					record.Retained = nil
				}
			}
			if record.StreamOwner == "" {
				record.StreamOwner = record.ClientID
			}
			forget()
		}
		// rollback is rollbackPending: a /v1/mutations reservation takes its retained mutation with it.
		rollback := func() {
			if isMutation(pending.Method, pending.Path) {
				record.Retained = nil
			}
			forget()
		}
		switch outcome.Kind {
		case nodeclient.SettleCommit:
			commit(outcome.RetainMutation)
			result.Terminal = record.Terminal
		case nodeclient.SettleRollback:
			rollback()
		case nodeclient.SettleFastForward:
			if outcome.NodeLastSequence == 0 {
				return refused(nodeclient.RefusalInvalidRequest)
			}
			rollback()
			if outcome.NodeLastSequence >= pending.Sequence && outcome.NodeLastSequence < math.MaxUint64 &&
				outcome.NodeLastSequence >= record.NextSequence {
				record.NextSequence = outcome.NodeLastSequence + 1
				result.FastForwarded = true
			}
		case nodeclient.SettleUncertain:
			// Kept as is for reconcile: the next Prepare of the same request gets it back.
		case nodeclient.SettleAbandonLostBody:
			if c.held(account, record).Pending.Body != nil || pending.Method == "GET" {
				return refused(nodeclient.RefusalInvalidRequest)
			}
			commit(false)
		case nodeclient.SettleTerminal:
			if pending.Sequence != math.MaxUint64 {
				return refused(nodeclient.RefusalInvalidRequest)
			}
			commit(false)
			result.Terminal = true
		default:
			return refused(nodeclient.RefusalInvalidRequest)
		}
		return nil
	})
	if errors.Is(err, errNotEnrolled) {
		err = refused(nodeclient.RefusalNoSession)
	}
	if err != nil {
		return nodeclient.SettleResult{}, err
	}
	return result, nil
}

// held is the record's pending request and retained mutation as NodeSessionPending answers them: a
// pending body from the record, else this process's memory, else the retained mutation's when it is the
// pending request's own, else empty for a GET.
func (c *Custody) held(account string, record *custodyRecord) nodeclient.CustodyState {
	var state nodeclient.CustodyState
	if pending := record.Pending; pending != nil {
		body := pending.Body
		if body == nil {
			c.mu.Lock()
			if memory, ok := c.bodies[account]; ok {
				body = append([]byte{}, memory...)
			}
			c.mu.Unlock()
		}
		if body == nil && record.Retained != nil && record.Retained.Sequence == pending.Sequence {
			body = append([]byte{}, record.Retained.Body...)
		}
		if body == nil && pending.Method == "GET" {
			// A GET has no body to lose (P6-a finding 5: the store answers it empty after a restart).
			body = []byte{}
		}
		state.Pending = &nodeclient.HeldRequest{Sequence: pending.Sequence, IssuedAt: pending.IssuedAt, Digest: pending.Digest,
			Method: pending.Method, Path: pending.Path, Body: body}
	}
	if retained := record.Retained; retained != nil {
		state.RetainedMutation = &nodeclient.HeldRequest{Sequence: retained.Sequence, IssuedAt: retained.IssuedAt, Digest: retained.Digest,
			Method: "POST", Path: "/v1/mutations", Body: append([]byte{}, retained.Body...)}
	}
	return state
}

func (c *Custody) Pending(_ context.Context, account string) (nodeclient.CustodyState, error) {
	c.log("pending %s", account)
	record, ok := c.keychain.load(account)
	if !ok {
		return nodeclient.CustodyState{}, refused(nodeclient.RefusalNoSession)
	}
	if record.Terminal {
		return nodeclient.CustodyState{}, nil
	}
	return c.held(account, record), nil
}

func (c *Custody) SignOperation(_ context.Context, account string, operation nodeclient.OperationToSign) ([]byte, error) {
	c.log("signOperation %s %s %d", account, operation.IdempotencyKey, operation.AuthorityEpoch)
	record, ok := c.keychain.load(account)
	if !ok {
		return nil, refused(nodeclient.RefusalNoSession)
	}
	if record.Refusal != "" {
		return nil, refused(nodeclient.RefusalNotAdmitted)
	}
	if operation.AuthorityEpoch == 0 || operation.IssuedAt.Nanosecond() != 0 || len(operation.Variant) == 0 || operation.IdempotencyKey == "" {
		return nil, refused(nodeclient.RefusalInvalidRequest)
	}
	actor := operation.SignedActor()
	if actor.Validate() != nil {
		return nil, refused(nodeclient.RefusalInvalidRequest)
	}
	envelope := unsignedOperationWire{AccountID: record.NodeAccountID, Actor: operationActorWire{Origin: string(actor.Origin), RunID: actor.RunID, Surface: actor.Surface}, AuthorityEpoch: strconv.FormatUint(operation.AuthorityEpoch, 10),
		ClientID: record.ClientID, IdempotencyKey: operation.IdempotencyKey, IssuedAt: operation.IssuedAt.UTC().Format(time.RFC3339),
		Kind: "node-sync.operation.v2", LogicalMailboxID: identity.EncodeLogicalMailboxID(operation.LogicalMailboxID), NodeID: record.NodeID,
		Operation: json.RawMessage(operation.Variant), TrustEpoch: strconv.FormatUint(record.TrustEpoch, 10)}
	signature, err := c.sign(OperationTranscript(canonicalJSON(envelope)))
	if err != nil {
		return nil, err
	}
	return canonicalJSON(operationEnvelopeWire{AccountID: envelope.AccountID, Actor: envelope.Actor, AuthorityEpoch: envelope.AuthorityEpoch, ClientID: envelope.ClientID,
		IdempotencyKey: envelope.IdempotencyKey, IssuedAt: envelope.IssuedAt, Kind: envelope.Kind, LogicalMailboxID: envelope.LogicalMailboxID,
		NodeID: envelope.NodeID, Operation: envelope.Operation, Signature: b64(signature), TrustEpoch: envelope.TrustEpoch}), nil
}

// Lease is SyncNodeEndpointStore.acquireLease: any lease already held, even by the same holder, answers
// who holds it. Leases live in this instance's memory (process-wide in the host), so Reopen drops them.
func (c *Custody) Lease(_ context.Context, account string, holder nodeclient.LeaseHolder) (nodeclient.LeaseGrant, error) {
	c.log("lease %s %s", account, holder)
	if _, ok := c.keychain.load(account); !ok {
		return nodeclient.LeaseGrant{}, refused(nodeclient.RefusalNoSession)
	}
	switch holder {
	case nodeclient.LeaseLane, nodeclient.LeaseJoin, nodeclient.LeaseRecovery:
	default:
		return nodeclient.LeaseGrant{}, refused(nodeclient.RefusalInvalidRequest)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if current, held := c.leases[account]; held {
		return nodeclient.LeaseGrant{HeldBy: current.holder}, nil
	}
	c.leaseIDs++
	lease := fakeLease{id: "lease-" + strconv.Itoa(c.leaseIDs), holder: holder}
	c.leases[account] = lease
	return nodeclient.LeaseGrant{Granted: true, ID: lease.id}, nil
}

// Release is releaseLease: false when that lease isn't held (any more).
func (c *Custody) Release(_ context.Context, account string, leaseID string) (bool, error) {
	c.log("release %s %s", account, leaseID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if current, held := c.leases[account]; !held || current.id != leaseID {
		return false, nil
	}
	delete(c.leases, account)
	return true, nil
}

// sign is a raw low-S P-256 signature over SHA-256(transcript), r ‖ s (the Secure Enclave's, as the
// Node verifies it: protocol/account.VerifyP256Signature).
func (c *Custody) sign(transcript []byte) ([]byte, error) {
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(rand.Reader, c.key, digest[:])
	if err != nil {
		return nil, err
	}
	order := elliptic.P256().Params().N
	if s.Cmp(new(big.Int).Rsh(order, 1)) > 0 {
		s = new(big.Int).Sub(order, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature, nil
}

// validTranscript is protocol/nodesession's check of a signed request (a placeholder signature).
func validTranscript(signed SignedRequest) bool {
	account, err := identity.ParseAccountID(signed.AccountID)
	if err != nil {
		return false
	}
	client, err := identity.ParseDeviceID(signed.ClientID)
	if err != nil {
		return false
	}
	node, err := identity.ParseDeviceID(signed.NodeID)
	if err != nil {
		return false
	}
	epoch, err := identity.NewTrustEpoch(signed.TrustEpoch)
	if err != nil {
		return false
	}
	_, err = nodesession.NewSignedRequestV1(nodesession.SignedRequestV1{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: epoch,
		Audience: signed.Audience, Sequence: signed.Sequence, Method: signed.Method, Path: signed.Path, BodySHA256: signed.BodySHA256,
		IssuedAt: signed.IssuedAt, Signature: make([]byte, 64)})
	return err == nil
}
