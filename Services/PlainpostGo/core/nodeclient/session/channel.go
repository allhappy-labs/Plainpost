package session

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/transport"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Wire puts a signed request on the wire: *transport.Client.
type Wire interface {
	Send(ctx context.Context, request transport.Request) (transport.Response, error)
	Stream(ctx context.Context, request transport.Request) (transport.StreamResponse, error)
}

const (
	signedRequestHeader = "Plainpost-Signed-Request"
	lastSequenceHeader  = "Plainpost-Node-Last-Sequence"
	mutationsPath       = "/v1/mutations"
	assignmentsPath     = "/v1/mailboxes/assignments"
)

// Channel is one Node account's signed request stream over custody: the port of Swift's
// NodeSessionTransport (its HTTP half; custody is the host's). It reserves through custody, puts the
// request on the wire, and settles by the Node's answer:
//
//   - an application answer (any status) commits; a /v1/mutations answer must be a mutation result for
//     the request's own key, else the outcome is uncertain (transportFailureAfterDispatch), and a pending
//     or recorded state keeps the mutation retained;
//   - node-sequence-consumed commits (retaining a mutation); a read is asked once more on the next
//     sequence, anything else is applicationResultUncertain;
//   - node-sequence-rejected rolls back and fast-forwards past the Node's last sequence; a fresh request
//     goes once more, a replay is invalidValue (its earlier delivery may have applied);
//     node-request-too-large rolls back (invalidValue);
//   - node-auth-rejected rolls back (authenticationRejected);
//   - node-sequence-unavailable and about:blank keep the reservation (transportFailure);
//   - nothing sent rolls a fresh reservation back (nodeUnreachable); a lost answer keeps it
//     (transportFailureAfterDispatch).
//
// Before a request reserves, a retained mutation or a pending non-GET whose body was lost is reconciled
// first, and a pending /v1/mailboxes/assignments blocks any other request (reconciled, then
// applicationResultUncertain). The client is bound lazily: the first request after the device's client
// ID changed binds it (custody resets the stream then).
//
// A Channel runs one request at a time; the Lane serializes its callers. It has no admission, pause,
// priority or lease of its own: those are the Lane's.
type Channel struct {
	custody     nodeclient.Custody
	wire        Wire
	clock       nodeclient.Clock
	nodeAccount string

	mu     sync.Mutex
	check  nodeclient.SessionCheck
	bound  identity.DeviceID
	epochs map[identity.LogicalMailboxID]uint64
}

// NewChannel is nodeAccount's stream as check admitted it.
func NewChannel(custody nodeclient.Custody, wire Wire, clock nodeclient.Clock, nodeAccount string, check nodeclient.SessionCheck) *Channel {
	return &Channel{custody: custody, wire: wire, clock: clock, nodeAccount: nodeAccount, check: check,
		epochs: map[identity.LogicalMailboxID]uint64{}}
}

// NodeAccount is the custody key.
func (c *Channel) NodeAccount() string { return c.nodeAccount }

// setCheck installs a newer admission of the same binding (its endpoint and client ID).
func (c *Channel) setCheck(check nodeclient.SessionCheck) {
	c.mu.Lock()
	c.check = check
	c.mu.Unlock()
}

func (c *Channel) current() nodeclient.SessionCheck {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.check
}

// SetAuthorityEpoch raises logical's authority epoch: a lower or equal one is ignored, and 0 is
// ErrUntrustedResponse (setAuthorityEpoch :361–370).
func (c *Channel) SetAuthorityEpoch(logical identity.LogicalMailboxID, epoch uint64) error {
	if epoch == 0 {
		return fmt.Errorf("%w: authority epoch 0", nodeclient.ErrUntrustedResponse)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch > c.epochs[logical] {
		c.epochs[logical] = epoch
	}
	return nil
}

// AuthorityEpoch is logical's installed epoch.
func (c *Channel) AuthorityEpoch(logical identity.LogicalMailboxID) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	epoch, ok := c.epochs[logical]
	return epoch, ok
}

// SignMutation signs an operation for actor through custody under logical's current authority epoch, issued now
// (ErrUntrustedResponse when none is installed).
func (c *Channel) SignMutation(ctx context.Context, logical identity.LogicalMailboxID, idempotencyKey string, variant []byte, actor activity.OperationActor) ([]byte, error) {
	epoch, ok := c.AuthorityEpoch(logical)
	if !ok {
		return nil, fmt.Errorf("%w: no authority epoch for the mailbox", nodeclient.ErrUntrustedResponse)
	}
	return c.custody.SignOperation(ctx, c.nodeAccount, nodeclient.OperationToSign{Actor: actor, LogicalMailboxID: logical,
		IdempotencyKey: idempotencyKey, IssuedAt: c.now(), Variant: variant, AuthorityEpoch: epoch})
}

func (c *Channel) now() time.Time { return c.clock.Now().UTC().Truncate(time.Second) }

// answer is a buffered Node answer and the request it answered.
type answer struct {
	nodeclient.Response
	method, path string
}

// streamed is a 2xx stream's head (its sequence committed) and its unread body.
type streamed struct {
	head nodeclient.StreamResponse
	body io.ReadCloser
}

// The two internal recovery signals (NodeSessionTransport's ReadSequenceConsumed and
// SequenceBehindNode); neither escapes the channel.
var (
	errReadConsumed   = errors.New("session: a read's sequence was consumed")
	errSequenceBehind = errors.New("session: the Node is ahead of a fresh request")
)

// Send is one request (NodeSessionTransport.send): the reconcile rules, then the reservation and its
// settle, a consumed read and a fresh request behind the Node each retried once.
func (c *Channel) Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	result, err := c.do(ctx, request, false)
	if err != nil {
		return nodeclient.Response{}, err
	}
	return result.(answer).Response, nil
}

// OpenStream is Send for a streamed answer (an attachment): a 2xx head commits the sequence before
// its body is read, and the caller reads and closes body. Any other answer is buffered (1 MiB) and
// settled as Send does; it comes back with a nil body.
func (c *Channel) OpenStream(ctx context.Context, request nodeclient.Request) (nodeclient.StreamResponse, io.ReadCloser, error) {
	result, err := c.do(ctx, request, true)
	if err != nil {
		return nodeclient.StreamResponse{}, nil, err
	}
	switch value := result.(type) {
	case streamed:
		return value.head, value.body, nil
	case answer:
		return nodeclient.StreamResponse{Status: value.Status, Header: value.Header, Bytes: int64(len(value.Body))},
			io.NopCloser(bytes.NewReader(value.Body)), nil
	}
	return nodeclient.StreamResponse{}, nil, fmt.Errorf("%w: unexpected stream result", nodeclient.ErrTransportFailure)
}

func (c *Channel) do(ctx context.Context, request nodeclient.Request, stream bool) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(request.Body) > transport.MaxRequestBodyBytes {
		return nil, fmt.Errorf("%w: body over %d bytes", nodeclient.ErrInvalidValue, transport.MaxRequestBodyBytes)
	}
	if err := c.bind(ctx); err != nil {
		return nil, err
	}
	if err := c.admitBeforeDispatch(ctx, request); err != nil {
		return nil, err
	}
	readRetried, behindRetried := false, false
	for {
		result, err := c.reserveAndDispatch(ctx, request, stream)
		switch {
		case errors.Is(err, errReadConsumed):
			if readRetried {
				return nil, nodeclient.ErrApplicationResultUncertain
			}
			readRetried = true
		case errors.Is(err, errSequenceBehind):
			if behindRetried {
				return nil, fmt.Errorf("%w: the Node refused the sequence again", nodeclient.ErrInvalidValue)
			}
			behindRetried = true
		default:
			return result, err
		}
	}
}

// bind binds the device's client ID when it changed since this channel last bound it (lazily, at the
// next request, as SyncNodeEndpointStore.bindClient): a new ID restarts the stream at 1.
func (c *Channel) bind(ctx context.Context) error {
	check := c.current()
	c.mu.Lock()
	bound := c.bound
	c.mu.Unlock()
	if bound == check.ClientID {
		return nil
	}
	if _, err := c.custody.BindClient(ctx, c.nodeAccount, check.ClientID); err != nil {
		return err
	}
	c.mu.Lock()
	c.bound = check.ClientID
	c.mu.Unlock()
	return nil
}

func (c *Channel) admitBeforeDispatch(ctx context.Context, request nodeclient.Request) error {
	state, err := c.custody.Pending(ctx, c.nodeAccount)
	if err != nil {
		return err
	}
	pending := state.Pending
	if pending != nil {
		isRetry := pending.Method == request.Method && pending.Path == request.Path && pending.Body != nil && bytes.Equal(pending.Body, request.Body)
		if pending.Path == assignmentsPath && !isRetry {
			// The replay settles the earlier exact request; the caller retries its own after that boundary.
			if _, err := c.reconcile(ctx); err != nil {
				return err
			}
			return fmt.Errorf("%w: an ambiguous assignments request was settled first", nodeclient.ErrApplicationResultUncertain)
		}
	}
	lostBody := pending != nil && pending.Body == nil && pending.Method != http.MethodGet
	if state.RetainedMutation != nil || lostBody {
		if _, err := c.reconcile(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (c *Channel) reserveAndDispatch(ctx context.Context, request nodeclient.Request, stream bool) (any, error) {
	prepared, err := c.custody.Prepare(ctx, nodeclient.PrepareRequest{NodeAccount: c.nodeAccount, Method: request.Method,
		Path: request.Path, Body: request.Body, IssuedAt: c.now()})
	if err != nil {
		return nil, err
	}
	return c.dispatch(ctx, prepared, request.Method, request.Path, request.Body, prepared.NewlyReserved, stream, request.CaptureDigest)
}

// settle settles prepared's reservation. It runs even when ctx was cancelled: the outcome is known.
func (c *Channel) settle(ctx context.Context, prepared nodeclient.Prepared, outcome nodeclient.SettleOutcome) (nodeclient.SettleResult, error) {
	reservation := prepared.Reservation
	return c.custody.Settle(context.WithoutCancel(ctx), c.nodeAccount, &reservation, outcome)
}

// releaseUnsent gives a fresh reservation back when nothing was sent; a replayed one stays (an earlier
// attempt may have been delivered).
func (c *Channel) releaseUnsent(ctx context.Context, prepared nodeclient.Prepared, fresh bool) error {
	if !fresh {
		return nil
	}
	_, err := c.settle(ctx, prepared, nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback})
	return err
}

func (c *Channel) wireRequest(prepared nodeclient.Prepared, method, path string, body []byte, maxBytes int64) transport.Request {
	header := http.Header{}
	header.Set(signedRequestHeader, prepared.Header)
	// That this client understands a "recorded" mutation answer is in the wire's Plainpost-Features
	// (handshake.MutationRecorded), on every request.
	return transport.Request{Endpoint: c.current().Endpoint, Method: method, Path: path, Body: body, Header: header, MaxBytes: maxBytes}
}

func (c *Channel) dispatch(ctx context.Context, prepared nodeclient.Prepared, method, path string, body []byte, fresh, stream, capture bool) (any, error) {
	var (
		response transport.Response
		opened   transport.StreamResponse
		err      error
	)
	if stream {
		opened, err = c.wire.Stream(ctx, c.wireRequest(prepared, method, path, body, 0))
	} else {
		response, err = c.wire.Send(ctx, c.wireRequest(prepared, method, path, body, 0))
	}
	if err != nil {
		switch {
		case errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch):
			// It may have been applied: the reservation is kept for reconcile.
			return nil, err
		case errors.Is(err, nodeclient.ErrNodeUnreachable):
			if settleErr := c.releaseUnsent(ctx, prepared, fresh); settleErr != nil {
				return nil, settleErr
			}
			return nil, err
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, nodeclient.ErrInvalidValue):
			// Refused or cancelled before anything was written.
			if settleErr := c.releaseUnsent(ctx, prepared, fresh); settleErr != nil {
				return nil, settleErr
			}
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", nodeclient.ErrTransportFailure, err)
	}
	if stream {
		if opened.Status >= 200 && opened.Status <= 299 {
			// The sequence is used the moment the head arrives, before the body is read (:556–564).
			if _, err := c.settle(ctx, prepared, nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit}); err != nil {
				_ = opened.Body.Close()
				return nil, err
			}
			return streamed{head: nodeclient.StreamResponse{Status: opened.Status, Header: opened.Header}, body: opened.Body}, nil
		}
		raw, readErr := io.ReadAll(io.LimitReader(opened.Body, transport.MaxResponseBytes+1))
		_ = opened.Body.Close()
		if readErr != nil || len(raw) > transport.MaxResponseBytes {
			return nil, fmt.Errorf("%w: the answer's body was lost", nodeclient.ErrTransportFailureAfterDispatch)
		}
		response = transport.Response{Status: opened.Status, Header: opened.Header, Body: raw, ProtoMajor: opened.ProtoMajor}
	}
	result := answer{Response: nodeclient.Response{Status: response.Status, Header: response.Header, Body: response.Body}, method: method, path: path}
	if capture {
		result.SignedRequestDigest = prepared.SignedRequestDigest
	}
	switch dispositionOf(response) {
	case dispositionDispatched:
		retain := false
		if path == mutationsPath {
			state, ok := mutationResultState(body, response.Body)
			if !ok {
				// Past dispatch but undecodable: the operation may have committed; keep it for reconcile.
				return nil, fmt.Errorf("%w: the mutation answer isn't this request's result", nodeclient.ErrTransportFailureAfterDispatch)
			}
			retain = state == "pending" || state == "recorded"
		}
		if _, err := c.settle(ctx, prepared, nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit, RetainMutation: retain}); err != nil {
			return nil, err
		}
		return result, nil
	case dispositionConsumed:
		if _, err := c.settle(ctx, prepared, nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit, RetainMutation: true}); err != nil {
			return nil, err
		}
		if isRead(method, path) {
			return nil, errReadConsumed
		}
		return nil, fmt.Errorf("%w: the Node consumed the sequence", nodeclient.ErrApplicationResultUncertain)
	case dispositionRejected:
		return nil, c.settleRejection(ctx, prepared, response, fresh)
	case dispositionAuthRejected:
		if _, err := c.settle(ctx, prepared, nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback}); err != nil {
			return nil, err
		}
		return nil, nodeclient.AuthRejection(response.Header, c.clock.Now())
	default: // uncertain: the request never reached the application; the reservation is kept
		return nil, fmt.Errorf("%w: the Node wasn't admitting requests", nodeclient.ErrTransportFailure)
	}
}

// settleRejection rolls a refused, unconsumed request back; with the Node's last sequence it also
// fast-forwards past it (one custody write). A fresh request that moved goes once more.
func (c *Channel) settleRejection(ctx context.Context, prepared nodeclient.Prepared, response transport.Response, fresh bool) error {
	last, ok := nodeLastSequence(response.Header)
	if !ok {
		if _, err := c.settle(ctx, prepared, nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback}); err != nil {
			return err
		}
		return fmt.Errorf("%w: the Node refused the request", nodeclient.ErrInvalidValue)
	}
	result, err := c.settle(ctx, prepared, nodeclient.SettleOutcome{Kind: nodeclient.SettleFastForward, NodeLastSequence: last})
	if err != nil {
		return err
	}
	if result.FastForwarded && fresh {
		return errSequenceBehind
	}
	return fmt.Errorf("%w: the Node refused the sequence", nodeclient.ErrInvalidValue)
}

// Reconcile replays the exact request custody holds (a pending request, then the retained mutation),
// polling a pending mutation every ReconcilePollInterval up to ReconcilePollAttempts times. It answers
// nil when nothing was held or what was held is settled with nothing to return.
func (c *Channel) Reconcile(ctx context.Context) (*nodeclient.Response, error) {
	result, err := c.reconcile(ctx)
	if err != nil || result == nil {
		return nil, err
	}
	return &result.Response, nil
}

func (c *Channel) reconcile(ctx context.Context) (*answer, error) {
	// A pending request signed as an earlier client ID can't be replayed under this one: binding drops it.
	if err := c.bind(ctx); err != nil {
		return nil, err
	}
	for attempts := 0; ; attempts++ {
		result, err := c.reconcileOne(ctx)
		if err != nil || result == nil {
			return nil, err
		}
		if !isPendingMutation(*result) {
			return result, nil
		}
		if attempts >= ReconcilePollAttempts {
			return nil, fmt.Errorf("%w: the mutation is still pending", nodeclient.ErrApplicationResultUncertain)
		}
		if err := sleep(ctx, c.clock, ReconcilePollInterval); err != nil {
			return nil, err
		}
	}
}

func (c *Channel) reconcileOne(ctx context.Context) (*answer, error) {
	state, err := c.custody.Pending(ctx, c.nodeAccount)
	if err != nil {
		return nil, err
	}
	if state.Pending != nil {
		result, err := c.replayPending(ctx, *state.Pending)
		if err != nil || result != nil {
			return result, err
		}
		// Settled with nothing to return: what is retained now may have changed with it.
		if state, err = c.custody.Pending(ctx, c.nodeAccount); err != nil {
			return nil, err
		}
		if state.Pending != nil {
			return nil, fmt.Errorf("%w: a request is still pending", nodeclient.ErrApplicationResultUncertain)
		}
	}
	if state.RetainedMutation == nil {
		return nil, nil
	}
	return c.replayRetained(ctx, *state.RetainedMutation)
}

func (c *Channel) replayPending(ctx context.Context, pending nodeclient.HeldRequest) (*answer, error) {
	switch pending.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
	default:
		return nil, fmt.Errorf("%w: a legacy pending request", nodeclient.ErrApplicationResultUncertain)
	}
	if pending.Path == "" {
		return nil, fmt.Errorf("%w: a legacy pending request", nodeclient.ErrApplicationResultUncertain)
	}
	body := pending.Body
	if body == nil {
		if pending.Method != http.MethodGet {
			// The body lived only in the process that sent it: never re-sent, so nothing applies twice.
			// The stream goes on past it and the Node accepts the gap.
			reservation := nodeclient.Reservation{Sequence: pending.Sequence, IssuedAt: pending.IssuedAt, Digest: pending.Digest}
			if _, err := c.custody.Settle(context.WithoutCancel(ctx), c.nodeAccount, &reservation,
				nodeclient.SettleOutcome{Kind: nodeclient.SettleAbandonLostBody}); err != nil {
				return nil, err
			}
			return nil, nil
		}
		body = []byte{}
	}
	prepared, err := c.custody.Prepare(ctx, nodeclient.PrepareRequest{NodeAccount: c.nodeAccount, Method: pending.Method, Path: pending.Path,
		Body: body, IssuedAt: c.now()})
	if err != nil {
		return nil, err
	}
	if prepared.NewlyReserved || prepared.Reservation.Sequence != pending.Sequence || prepared.Reservation.Digest != pending.Digest {
		return nil, fmt.Errorf("%w: the pending request can't be replayed", nodeclient.ErrApplicationResultUncertain)
	}
	result, err := c.dispatch(ctx, prepared, pending.Method, pending.Path, body, false, false, false)
	if errors.Is(err, errReadConsumed) {
		// A replayed read whose sequence was consumed is settled: it changed nothing.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	value := result.(answer)
	return &value, nil
}

func (c *Channel) replayRetained(ctx context.Context, retained nodeclient.HeldRequest) (*answer, error) {
	if retained.Method != http.MethodPost || retained.Path != mutationsPath || retained.Body == nil {
		return nil, fmt.Errorf("%w: the retained mutation can't be replayed", nodeclient.ErrApplicationResultUncertain)
	}
	// The same canonical bytes on the next sequence: the Node answers the operation's result by key.
	prepared, err := c.custody.Prepare(ctx, nodeclient.PrepareRequest{NodeAccount: c.nodeAccount, Method: http.MethodPost, Path: mutationsPath,
		Body: retained.Body, IssuedAt: c.now()})
	if err != nil {
		return nil, err
	}
	result, err := c.dispatch(ctx, prepared, http.MethodPost, mutationsPath, retained.Body, false, false, false)
	if err != nil {
		return nil, err
	}
	value := result.(answer)
	return &value, nil
}

// sleep waits d on clock, or until ctx ends.
func sleep(ctx context.Context, clock nodeclient.Clock, d time.Duration) error {
	timer := clock.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isRead is NodeSessionError.isRead: the Node serves these without side effects, so a consumed
// sequence on one is not an ambiguous result.
func isRead(method, path string) bool {
	if method == http.MethodGet {
		return true
	}
	if method != http.MethodPost {
		return false
	}
	switch path {
	case "/v1/mail/deltas", "/v1/mail/snapshot", "/v1/mail/mailbox-page", "/v1/mail/mirror/coordinates", "/v1/draft-uploads/read", "/v1/draft-uploads/chunk", "/v1/held-drafts/chunk":
		return true
	}
	return false
}

type disposition int

const (
	dispositionDispatched disposition = iota
	dispositionConsumed
	dispositionRejected
	dispositionAuthRejected
	dispositionUncertain
)

// dispositionOf is ServerDisposition: only the middleware's fixed two-member problem documents (and
// the HTTP front's about:blank) are pre-dispatch outcomes; every other answer came from the
// application after the sequence was consumed.
func dispositionOf(response transport.Response) disposition {
	var problem map[string]json.RawMessage
	if json.Unmarshal(response.Body, &problem) != nil || len(problem) != 2 {
		return dispositionDispatched
	}
	var kind string
	var status int
	if json.Unmarshal(problem["type"], &kind) != nil || json.Unmarshal(problem["status"], &status) != nil || status != response.Status {
		return dispositionDispatched
	}
	switch {
	case kind == "urn:plainpost:node-sequence-consumed" && status == 409:
		return dispositionConsumed
	case kind == "urn:plainpost:node-auth-rejected" && status == 401:
		return dispositionAuthRejected
	case kind == "urn:plainpost:node-request-too-large" && status == 413, kind == "urn:plainpost:node-sequence-rejected" && status == 409:
		return dispositionRejected
	case kind == "urn:plainpost:node-sequence-unavailable" && status == 503, kind == "about:blank":
		return dispositionUncertain
	}
	return dispositionDispatched
}

// nodeLastSequence is the Node's last accepted sequence for this client (a canonical positive decimal).
func nodeLastSequence(header http.Header) (uint64, bool) {
	text := header.Get(lastSequenceHeader)
	value, err := strconv.ParseUint(text, 10, 64)
	if err != nil || value == 0 || strconv.FormatUint(value, 10) != text {
		return 0, false
	}
	return value, true
}

// mutationResultState is a /v1/mutations answer's state when it is the result for the request body's
// own idempotency key.
func mutationResultState(requestBody, answerBody []byte) (string, bool) {
	key, ok := mutationKey(requestBody)
	if !ok {
		return "", false
	}
	var result struct {
		IdempotencyKey string `json:"idempotencyKey"`
		State          string `json:"state"`
		Kind           string `json:"kind"`
	}
	if json.Unmarshal(answerBody, &result) != nil || result.IdempotencyKey != key || result.State == "" {
		return "", false
	}
	if result.Kind != "node-sync.mutation-result.v1" {
		return "", false
	}
	return result.State, true
}

// mutationKey is the idempotency key of a /v1/mutations body's canonical operation.
func mutationKey(body []byte) (string, bool) {
	var request struct {
		CanonicalOperation string `json:"canonicalOperation"`
	}
	if json.Unmarshal(body, &request) != nil || request.CanonicalOperation == "" {
		return "", false
	}
	raw, err := decodeBase64(request.CanonicalOperation)
	if err != nil {
		return "", false
	}
	var operation struct {
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if json.Unmarshal(raw, &operation) != nil || operation.IdempotencyKey == "" {
		return "", false
	}
	return operation.IdempotencyKey, true
}

func isPendingMutation(result answer) bool {
	if result.path != mutationsPath || result.Status < 200 || result.Status > 299 {
		return false
	}
	var value struct {
		State string `json:"state"`
	}
	if json.Unmarshal(result.Body, &value) != nil {
		return false
	}
	return value.State == "pending" || value.State == "recorded"
}

// route is a request URI's path without its query.
func route(path string) string {
	if index := strings.IndexByte(path, '?'); index >= 0 {
		return path[:index]
	}
	return path
}

func decodeBase64(text string) ([]byte, error) {
	return base64.RawURLEncoding.Strict().DecodeString(text)
}
