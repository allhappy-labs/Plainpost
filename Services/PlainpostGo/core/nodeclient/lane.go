package nodeclient

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// This file is the client's seams and nothing else: interfaces, the small value types their signatures
// carry, and the named errors every implementation returns. Implementations live in the subpackages
// (P6-t: transport and session; P6-a: the host's custody and facts behind core/ffi) and in nodetest.
//
// Lane and Session name accounts by the core's local account ID (the apps' account rows) and HostFacts
// takes it too; Custody takes the Node account ID (P6-a's nodeAccountID), which Lane.Session is given.

// Clock is the client's only source of time (README "Time is explicit"): the lane's pauses and grace
// windows, the mirror's back-off, the router's deferrals and the supervisor's windows all run on it.
type Clock interface {
	Now() time.Time
	// NewTimer fires once, d after Now. A d ≤ 0 fires at once.
	NewTimer(d time.Duration) Timer
}

// Timer is a Clock's one-shot timer.
type Timer interface {
	C() <-chan time.Time
	// Stop reports whether it stopped the timer before it fired.
	Stop() bool
}

// Dialer is the dial seam under the HTTPS transport (decision 3). The default is core/provider's
// nosigpipe dialer; P6-x1 may give iOS a Network.Dial host port behind it. nodetest's Node returns one
// that reaches its listener whatever the address.
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// HostFacts is the account facts read (decision 5): the router, the supervisor and the switcher call it right
// before each source op, each Direct send and each draft append. Since CR-5 the core reads them from its own store
// (core/ffi storeFacts); the host answered them before (the NodeHostFacts host request, removed).
type HostFacts interface {
	NodeHostFacts(ctx context.Context, account string) (AccountFacts, error)
}

// AccountFacts are Swift's mailSourceAppFacts (the core's core_jobs and core_account_deletions since CR-5) plus the
// sent mailbox and the drafts path.
type AccountFacts struct {
	DeliveryJobsUnresolved bool
	JobsUnresolved         bool
	DeletionPending        bool
	SentMailbox            string
	DraftsMailboxPath      string
}

// Custody is the host's NodeSession port, one method per P6-a host request (core/ffi/host_node_session.go;
// Swift CoreNodeSessionHost). The host keeps the Secure Enclave key and the ThisDeviceOnly Keychain record
// (the sequence, the pending request, the retained mutation, the client binding and the lease); the core
// asks it to reserve, sign and settle.
//
// Every method takes the Node account ID (P6-a's nodeAccountID: the device's Node-account membership), not
// a local account row; HostFacts takes the local account. A refusal is a *CustodyRefusal (the host changed
// nothing); other errors are host failures.
type Custody interface {
	// Check is NodeSessionCheck: admission (read-write or refused), the trusted-Node binding and the
	// endpoint. A refused admission is answered, not an error.
	Check(ctx context.Context, nodeAccount string) (SessionCheck, error)
	// BindClient is NodeSessionBindClient. reset reports that the record restarted at sequence 1 for a
	// different client ID, dropping the pending request and the retained mutation. Refusals: noSession,
	// clientMismatch.
	BindClient(ctx context.Context, nodeAccount string, clientID identity.DeviceID) (reset bool, err error)
	// Prepare is NodeSessionPrepare: reserve the next sequence, build and sign the Plainpost.NodeRequest.v1
	// transcript, and persist the body where today's store does (a POST /v1/mail/deltas body as the
	// replay body, a POST /v1/mutations body as the retained mutation; other bodies are kept in the host
	// process's memory only). While a reservation is pending, preparing the same method, path and body
	// answers that reservation again (NewlyReserved false, its original IssuedAt and sequence), which is
	// how a reconcile replays the exact request; a different request is refused pendingMismatch.
	// Refusals: noSession, notAdmitted, laneSuspended (someone other than the lane holds the lease),
	// terminal, pendingMismatch, invalidRequest.
	Prepare(ctx context.Context, request PrepareRequest) (Prepared, error)
	// Settle is NodeSessionSettle. reservation is nil only for SettleClearRetained; one that isn't the
	// pending one (sequence or digest) is refused reservationMismatch. Refusals: noSession,
	// reservationMismatch, invalidRequest, terminal.
	Settle(ctx context.Context, nodeAccount string, reservation *Reservation, outcome SettleOutcome) (SettleResult, error)
	// Pending is NodeSessionPending: the pending request and the retained mutation (each nil when absent),
	// with bodies when the record or the host process still has them, for reconcile after a restart.
	Pending(ctx context.Context, nodeAccount string) (CustodyState, error)
	// SignOperation is NodeSessionSignOperation: the canonical signed node-sync.operation.v2 under
	// AuthorityEpoch. Custody adds the account, client, Node and trust epoch. Refusals: noSession,
	// notAdmitted, invalidRequest.
	SignOperation(ctx context.Context, nodeAccount string, operation OperationToSign) ([]byte, error)
	// Lease is NodeSessionLease: the exclusive custody lease on the account's endpoint record. A lease held
	// by another holder is answered (Granted false, HeldBy), not an error. Refusal: noSession.
	Lease(ctx context.Context, nodeAccount string, holder LeaseHolder) (LeaseGrant, error)
	// Release is NodeSessionRelease of a lease Lease granted; false when it isn't held (any more).
	Release(ctx context.Context, nodeAccount string, leaseID string) (released bool, err error)
}

// Refusal is P6-a's nodeSessionRefusal: why custody didn't do what it was asked; it changed nothing.
type Refusal string

const (
	RefusalNoSession           Refusal = "noSession"
	RefusalNotAdmitted         Refusal = "notAdmitted"
	RefusalLaneSuspended       Refusal = "laneSuspended"
	RefusalTerminal            Refusal = "terminal"
	RefusalPendingMismatch     Refusal = "pendingMismatch"
	RefusalClientMismatch      Refusal = "clientMismatch"
	RefusalReservationMismatch Refusal = "reservationMismatch"
	RefusalInvalidRequest      Refusal = "invalidRequest"
)

// CustodyRefusal is a custody step the host refused. errors.Is matches ErrLaneSuspended for
// laneSuspended, ErrApplicationResultUncertain for pendingMismatch, ErrInvalidValue for invalidRequest
// (custody can't sign the request: its transcript's rules refuse it) and ErrNotAdmitted for noSession
// and notAdmitted.
type CustodyRefusal struct{ Refusal Refusal }

func (e *CustodyRefusal) Error() string { return "nodeclient: custody refused: " + string(e.Refusal) }

func (e *CustodyRefusal) Is(target error) bool {
	switch e.Refusal {
	case RefusalLaneSuspended:
		return target == ErrLaneSuspended
	case RefusalPendingMismatch:
		return target == ErrApplicationResultUncertain
	case RefusalInvalidRequest:
		return target == ErrInvalidValue
	case RefusalNoSession, RefusalNotAdmitted:
		return target == ErrNotAdmitted
	}
	return false
}

// RefusalOf is err's custody refusal ("" when err isn't one).
func RefusalOf(err error) Refusal {
	var refusal *CustodyRefusal
	if errors.As(err, &refusal) {
		return refusal.Refusal
	}
	return ""
}

// SessionCheck is custody's answer to Check.
type SessionCheck struct {
	// ReadWrite is the admission: false refuses every signed request (Refusal is noSession or notAdmitted).
	ReadWrite bool
	Refusal   Refusal
	// Binding is the trusted-Node binding: a change forces the lane to resolve the session again.
	Binding    string
	ClientID   identity.DeviceID
	NodeID     identity.DeviceID
	TrustEpoch identity.TrustEpoch
	// Endpoint is https://host:port. Audience, host:port as signed, is derived from it by the adapter.
	Endpoint string
	Audience string
}

// PrepareRequest is one request to sign. Method is GET, POST, PUT or DELETE; IssuedAt is a whole second
// (the transcript's); Body is at most 1 MiB.
type PrepareRequest struct {
	NodeAccount string
	Method      string
	Path        string
	Body        []byte
	IssuedAt    time.Time
}

// Prepared is a signed, reserved request: send Header (P6-a's signedRequest) as Plainpost-Signed-Request.
type Prepared struct {
	Reservation Reservation
	Header      string
	// SignedRequestDigest is SHA-256(Header): what NodeProxyRequest's captureDigest returns for
	// Node-signed trust pages (NodeSessionTransport's sendCapturingSignedRequest). It is not the
	// reservation's request digest.
	SignedRequestDigest [32]byte
	// NewlyReserved is false when Prepare answered the pending reservation again (a replay).
	NewlyReserved bool
}

// Reservation names one reserved sequence. Digest is the request transcript's SHA-256 (the Node's request
// digest, which fences a rollback); IssuedAt is the reservation's, which a replay keeps.
type Reservation struct {
	Sequence uint64
	IssuedAt time.Time
	Digest   [32]byte
}

// SettleKind is how a reservation ended (P6-a's nodeSessionOutcome kinds).
type SettleKind string

const (
	// SettleCommit: the Node answered; the sequence is used. For a /v1/mutations request RetainMutation
	// keeps its body as the retained mutation (until ClearRetained) and false drops it; any other
	// request leaves the retained mutation as it is.
	SettleCommit SettleKind = "commit"
	// SettleRollback: nothing reached the Node; the sequence is given back (digest-fenced). A
	// /v1/mutations reservation's retained mutation goes with it.
	SettleRollback SettleKind = "rollback"
	// SettleFastForward: the Node is ahead (node-sequence-rejected): the reservation is rolled back and the
	// next sequence moves past NodeLastSequence, never backward (SettleResult.FastForwarded says whether
	// it moved). The lane then retries once.
	SettleFastForward SettleKind = "fastForward"
	// SettleUncertain: the request may have been applied; the reservation is kept for reconcile.
	SettleUncertain SettleKind = "uncertain"
	// SettleClearRetained drops the retained mutation (its outcome is known); it takes no reservation.
	SettleClearRetained SettleKind = "clearRetained"
	// SettleAbandonLostBody commits a pending non-GET request whose body was lost, accepting the gap.
	SettleAbandonLostBody SettleKind = "abandonLostBody"
	// SettleTerminal commits the record's last sequence (math.MaxUint64); custody refuses it for any
	// other. The record then takes no request again (refusal terminal).
	SettleTerminal SettleKind = "terminal"
)

// SettleOutcome is a SettleKind with its argument.
type SettleOutcome struct {
	Kind             SettleKind
	RetainMutation   bool
	NodeLastSequence uint64
}

// SettleResult is custody's answer to Settle.
type SettleResult struct {
	// FastForwarded: a fastForward moved the next sequence.
	FastForwarded bool
	// Terminal: the record has used its last sequence.
	Terminal bool
}

// CustodyState is NodeSessionPending's answer. The next sequence isn't part of it (the port doesn't
// expose it); nodetest's Custody.Observe has it for vector observations.
type CustodyState struct {
	Pending          *HeldRequest
	RetainedMutation *HeldRequest
}

// HeldRequest is a pending request or the retained mutation. Method and Path are empty only for a
// legacy record; Body is nil when it didn't survive (a hashed-only body after a restart). A retained
// mutation is always a POST /v1/mutations with its body. To replay a pending request, Prepare the same
// method, path and body again.
type HeldRequest struct {
	Sequence uint64
	IssuedAt time.Time
	Digest   [32]byte
	Method   string
	Path     string
	Body     []byte
}

// OperationToSign is the unsigned part of a mutation operation the session doesn't own: Variant is the
// canonical operation variant JSON (wire's encoder), IssuedAt a whole second, AuthorityEpoch positive.
type OperationToSign struct {
	// Actor is who the operation acts for (node-sync.operation.v2). The zero value is
	// origin human: until core-api requests carry an actor (TF-14), every lane mutation
	// is the person's own (SignedActor).
	Actor            activity.OperationActor
	LogicalMailboxID identity.LogicalMailboxID
	IdempotencyKey   string
	IssuedAt         time.Time
	Variant          []byte
	AuthorityEpoch   uint64
}

// SignedActor is the actor custody signs: Actor, or origin human when it is unset.
func (operation OperationToSign) SignedActor() activity.OperationActor {
	if operation.Actor == (activity.OperationActor{}) {
		return activity.Human()
	}
	return operation.Actor
}

// LeaseGrant is custody's answer to Lease: Granted with the lease's ID, or who holds it.
type LeaseGrant struct {
	Granted bool
	ID      string
	HeldBy  LeaseHolder
}

// LeaseHolder names who holds the custody lease.
type LeaseHolder string

const (
	LeaseLane     LeaseHolder = "lane"
	LeaseJoin     LeaseHolder = "join"
	LeaseRecovery LeaseHolder = "recovery"
)

// Priority orders the lane: an urgent request (a notification tap's pass) goes before normal ones and
// ends a long-poll's yield grace.
type Priority uint8

const (
	PriorityNormal Priority = iota
	PriorityUrgent
)

// Caller is set by the channel a request arrived on, never by the request (decision 3): app traffic is
// checked against the app route allow-list.
type Caller uint8

const (
	CallerService Caller = iota
	CallerApp
)

// Request is one signed request on a session.
type Request struct {
	Method string
	// Path is the request URI as signed (path and query).
	Path     string
	Body     []byte
	Priority Priority
	Caller   Caller
	// CaptureDigest asks for the signed request's digest (Node-signed trust pages).
	CaptureDigest bool
	// LongPoll is a held read's wait (a delta or join-offer poll): its timeout is the wait plus 10 s,
	// and the lane may take it back for other work after the yield grace.
	LongPoll time.Duration
}

// Response is the Node's answer, buffered under the route's cap.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	// SignedRequestDigest is set when the request asked for it.
	SignedRequestDigest [32]byte
}

// StreamResponse is a streamed answer's head; Bytes is what was written to the destination.
type StreamResponse struct {
	Status int
	Header http.Header
	Bytes  int64
}

// Session is one account's signed session on its Node's lane.
type Session interface {
	Account() string
	// NodeAccount is the Node account ID custody knows the session by.
	NodeAccount() string
	Send(ctx context.Context, request Request) (Response, error)
	// Stream writes a 200 answer's body to dst, committing the sequence before the body is read.
	Stream(ctx context.Context, request Request, dst io.Writer) (StreamResponse, error)
	// SetAuthorityEpoch raises a mailbox's authority epoch; a lower or equal epoch is ignored.
	SetAuthorityEpoch(logical identity.LogicalMailboxID, epoch uint64)
	AuthorityEpoch(logical identity.LogicalMailboxID) (uint64, bool)
	// SignMutation signs an operation for actor under the mailbox's current authority epoch (the zero actor is
	// the person's own change).
	SignMutation(ctx context.Context, logical identity.LogicalMailboxID, idempotencyKey string, variant []byte, actor activity.OperationActor) ([]byte, error)
}

// Lane is one Node's signed lane: requests from every account on that Node go through it in order.
type Lane interface {
	NodeID() identity.DeviceID
	// Session admits account's session (custody's nodeAccount) on this lane.
	Session(ctx context.Context, account, nodeAccount string) (Session, error)
	// Generation rises on each Invalidate; requests admitted under an older one fail ErrLaneInvalidated.
	Generation() uint64
	Invalidate()
	// Busy is the supervisor's activity signal: a request is on the wire.
	Busy() bool
	Close() error
}

// The client's named errors (lane-v1's error names). Implementations wrap them; callers use errors.Is.
var (
	// ErrNodeUnreachable: nothing reached the Node (a dial, TLS or pre-dispatch failure).
	ErrNodeUnreachable = errors.New("nodeclient: node unreachable")
	// ErrTransportFailure: the request failed before an answer the client can trust; the reservation is
	// kept and the same request goes again.
	ErrTransportFailure = errors.New("nodeclient: transport failure")
	// ErrTransportFailureAfterDispatch: the request was sent and its answer lost; it may have been applied.
	ErrTransportFailureAfterDispatch = errors.New("nodeclient: transport failure after dispatch")
	// ErrApplicationResultUncertain: an earlier request's outcome is unknown and blocks this one.
	ErrApplicationResultUncertain = errors.New("nodeclient: application result uncertain")
	// ErrAuthenticationRejected: the Node refused the signed request (node-auth-rejected).
	ErrAuthenticationRejected = errors.New("nodeclient: authentication rejected")
	// ErrClockSkew: the Node refused the signed request (node-auth-rejected) and its answer's Date is more than
	// ClockSkewThreshold off the device clock: the request's issuedAt fell outside the Node's window, which a
	// reconnect can't fix (ENG-4). It always comes wrapped with ErrAuthenticationRejected, so every caller that
	// handles a refused signature still does; the reachability supervisor tells the two apart.
	ErrClockSkew = errors.New("nodeclient: the device clock is off the Node's")
	// ErrPathNotAllowed: an app request outside the app route allow-list.
	ErrPathNotAllowed = errors.New("nodeclient: path not allowed")
	// ErrLaneSuspended: custody's lease is held by someone else (refusal laneSuspended); the lane parks.
	ErrLaneSuspended = errors.New("nodeclient: lane suspended")
	// ErrLaneInvalidated: the lane's generation moved on.
	ErrLaneInvalidated = errors.New("nodeclient: lane invalidated")
	// ErrInvalidValue: the request was refused for good (Swift's NodeSessionError.invalidValue): the
	// Node's definitive rejection (node-request-too-large, a node-sequence-rejected the lane can't or
	// may not retry), or a request the transport refuses to send (not https, a cap over the route's).
	ErrInvalidValue = errors.New("nodeclient: invalid value")
	// ErrInvalidResponse: the Node's answer failed the transport's checks (a redirect, another host or
	// port, a body over the route's cap). It is always wrapped with ErrTransportFailureAfterDispatch.
	ErrInvalidResponse = errors.New("nodeclient: invalid response")
	// ErrUntrustedResponse: the session has no usable authority epoch for the mailbox (Swift's
	// AccountRuntimeError.untrustedResponse): none was installed, or the one offered isn't positive.
	ErrUntrustedResponse = errors.New("nodeclient: untrusted response")
	// ErrNotAdmitted: custody refuses the session (noSession or notAdmitted; broker.notAdmitted).
	ErrNotAdmitted = errors.New("nodeclient: not admitted")
	// ErrYielded: a long-poll gave the lane up to a waiting request after the yield grace (it is wrapped
	// with ErrTransportFailureAfterDispatch: the held read was sent, and the next request settles it).
	ErrYielded = errors.New("nodeclient: long-poll yielded the lane")
	// ErrSessionUnavailable: the session can't be used now (broker.unavailable): its binding changed
	// under the caller, or it is bound to another Node than the lane's.
	ErrSessionUnavailable = errors.New("nodeclient: session unavailable")
	// ErrRequestYielded is the mirror's name (P6-m) for ErrYielded, the error P6-t's lane returns when a long-poll
	// gives the lane up after its yield grace; check it before ErrTransportFailureAfterDispatch, which wraps it.
	ErrRequestYielded = ErrYielded
)
