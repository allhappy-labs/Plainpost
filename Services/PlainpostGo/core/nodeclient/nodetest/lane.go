package nodetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Lane is a fake nodeclient.Lane: one request at a time over Custody and the Node's HTTP/2 client, with
// the settle rules reduced to what a client package under test needs (commit on any application answer,
// rollback when nothing was sent, uncertain when the answer was lost, fast-forward and one retry when
// the Node is ahead). It has no priority, yield, pause or app allow-list: those are P6-t's lane, which
// lane-v1 pins. A different pending reservation refuses new requests (custody's pendingMismatch, which
// matches ErrApplicationResultUncertain), unless SetReconcile turned on the lane's reconcile-first rule.
type Lane struct {
	node    *Node
	custody nodeclient.Custody
	clock   nodeclient.Clock
	nodeID  identity.DeviceID
	client  *http.Client

	mu         sync.Mutex // one request at a time
	reconciled func(request nodeclient.Request, response nodeclient.Response)
	generation atomic.Uint64
	busy       atomic.Bool
	closed     atomic.Bool
}

var _ nodeclient.Lane = (*Lane)(nil)

// NewLane is a lane to node over custody, timed by clock.
func NewLane(node *Node, custody nodeclient.Custody, clock nodeclient.Clock, nodeID identity.DeviceID) *Lane {
	return &Lane{node: node, custody: custody, clock: clock, nodeID: nodeID, client: node.Client()}
}

// SetReconcile turns on session.Channel's reconcile-first rule: before a new request, a different pending
// reservation whose body survived is replayed exactly (the Node answers a replay of a decided mutation
// with its decision), and its answer is handed to reconciled (the session's retained answer). nil turns
// it off.
func (l *Lane) SetReconcile(reconciled func(request nodeclient.Request, response nodeclient.Response)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reconciled = reconciled
}

func (l *Lane) NodeID() identity.DeviceID { return l.nodeID }
func (l *Lane) Generation() uint64        { return l.generation.Load() }
func (l *Lane) Invalidate()               { l.generation.Add(1) }
func (l *Lane) Busy() bool                { return l.busy.Load() }

func (l *Lane) Close() error {
	l.closed.Store(true)
	l.client.CloseIdleConnections()
	return nil
}

// Session admits account through custody and binds a session to this generation.
func (l *Lane) Session(ctx context.Context, account, nodeAccount string) (nodeclient.Session, error) {
	if l.closed.Load() {
		return nil, nodeclient.ErrLaneInvalidated
	}
	check, err := l.custody.Check(ctx, nodeAccount)
	if err != nil {
		return nil, err
	}
	if !check.ReadWrite {
		return nil, fmt.Errorf("nodetest: %s not admitted: %s", account, check.Refusal)
	}
	if check.NodeID != l.nodeID {
		return nil, fmt.Errorf("nodetest: %s is bound to another Node", account)
	}
	return &laneSession{lane: l, account: account, nodeAccount: nodeAccount, endpoint: check.Endpoint, generation: l.Generation(),
		epochs: map[identity.LogicalMailboxID]uint64{}}, nil
}

type laneSession struct {
	lane        *Lane
	account     string
	nodeAccount string
	endpoint    string
	generation  uint64

	mu     sync.Mutex
	epochs map[identity.LogicalMailboxID]uint64
}

func (s *laneSession) Account() string     { return s.account }
func (s *laneSession) NodeAccount() string { return s.nodeAccount }

func (s *laneSession) SetAuthorityEpoch(logical identity.LogicalMailboxID, epoch uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch > s.epochs[logical] {
		s.epochs[logical] = epoch
	}
}

func (s *laneSession) AuthorityEpoch(logical identity.LogicalMailboxID) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	epoch, ok := s.epochs[logical]
	return epoch, ok
}

func (s *laneSession) SignMutation(ctx context.Context, logical identity.LogicalMailboxID, key string, variant []byte, actor activity.OperationActor) ([]byte, error) {
	epoch, ok := s.AuthorityEpoch(logical)
	if !ok {
		return nil, fmt.Errorf("nodetest: no authority epoch for the mailbox")
	}
	return s.lane.custody.SignOperation(ctx, s.nodeAccount, nodeclient.OperationToSign{Actor: actor, LogicalMailboxID: logical, IdempotencyKey: key,
		IssuedAt: s.lane.clock.Now().UTC().Truncate(time.Second), Variant: variant, AuthorityEpoch: epoch})
}

func (s *laneSession) Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	var buffer bytes.Buffer
	head, digest, err := s.do(ctx, request, &buffer)
	if err != nil {
		return nodeclient.Response{}, err
	}
	response := nodeclient.Response{Status: head.Status, Header: head.Header, Body: buffer.Bytes()}
	if request.CaptureDigest {
		response.SignedRequestDigest = digest
	}
	return response, nil
}

func (s *laneSession) Stream(ctx context.Context, request nodeclient.Request, dst io.Writer) (nodeclient.StreamResponse, error) {
	head, _, err := s.do(ctx, request, dst)
	return head, err
}

// do sends one request, settling with custody; a node-sequence-rejected answer fast-forwards and goes
// once more.
func (s *laneSession) do(ctx context.Context, request nodeclient.Request, dst io.Writer) (nodeclient.StreamResponse, [32]byte, error) {
	l := s.lane
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reconciled != nil {
		if err := s.reconcileLocked(ctx, request); err != nil {
			return nodeclient.StreamResponse{}, [32]byte{}, err
		}
	}
	return s.exchangeLocked(ctx, request, dst)
}

// reconcileLocked replays a different pending reservation exactly before request (SetReconcile).
func (s *laneSession) reconcileLocked(ctx context.Context, request nodeclient.Request) error {
	l := s.lane
	state, err := l.custody.Pending(ctx, s.nodeAccount)
	if err != nil || state.Pending == nil {
		return nil
	}
	pending := state.Pending
	if pending.Method == "" || (pending.Body == nil && pending.Method != http.MethodGet) {
		return nil // nothing to replay: Prepare refuses as before
	}
	if pending.Method == request.Method && pending.Path == request.Path && bytes.Equal(pending.Body, request.Body) {
		return nil // the request is the pending one: its own exchange replays it
	}
	replay := nodeclient.Request{Method: pending.Method, Path: pending.Path, Body: pending.Body}
	var buffer bytes.Buffer
	head, _, err := s.exchangeLocked(ctx, replay, &buffer)
	if err != nil {
		return err
	}
	l.reconciled(replay, nodeclient.Response{Status: head.Status, Header: head.Header, Body: buffer.Bytes()})
	return nil
}

func (s *laneSession) exchangeLocked(ctx context.Context, request nodeclient.Request, dst io.Writer) (nodeclient.StreamResponse, [32]byte, error) {
	l := s.lane
	for attempt := 0; ; attempt++ {
		if l.closed.Load() || l.Generation() != s.generation {
			return nodeclient.StreamResponse{}, [32]byte{}, nodeclient.ErrLaneInvalidated
		}
		prepared, err := l.custody.Prepare(ctx, nodeclient.PrepareRequest{NodeAccount: s.nodeAccount, Method: request.Method, Path: request.Path,
			Body: request.Body, IssuedAt: l.clock.Now().UTC().Truncate(time.Second)})
		if err != nil {
			return nodeclient.StreamResponse{}, [32]byte{}, err
		}
		settle := func(outcome nodeclient.SettleOutcome) error {
			reservation := prepared.Reservation
			_, err := l.custody.Settle(context.WithoutCancel(ctx), s.nodeAccount, &reservation, outcome)
			return err
		}
		httpRequest, err := http.NewRequestWithContext(ctx, request.Method, s.endpoint+request.Path, bytes.NewReader(request.Body))
		if err != nil {
			_ = settle(nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback})
			return nodeclient.StreamResponse{}, [32]byte{}, err
		}
		httpRequest.Header.Set(SignedRequestHeader, prepared.Header)
		if len(request.Body) > 0 {
			httpRequest.Header.Set("Content-Type", "application/json")
		}
		l.busy.Store(true)
		response, err := l.client.Do(httpRequest)
		if err != nil {
			l.busy.Store(false)
			var opErr *net.OpError
			if errors.Is(err, ErrUnreachable) || (errors.As(err, &opErr) && opErr.Op == "dial") {
				_ = settle(nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback})
				return nodeclient.StreamResponse{}, [32]byte{}, fmt.Errorf("%w: %v", nodeclient.ErrNodeUnreachable, err)
			}
			_ = settle(nodeclient.SettleOutcome{Kind: nodeclient.SettleUncertain})
			return nodeclient.StreamResponse{}, [32]byte{}, fmt.Errorf("%w: %v", nodeclient.ErrTransportFailureAfterDispatch, err)
		}
		problem := sessionProblemOf(response)
		switch {
		case problem == "node-sequence-rejected" && attempt == 0:
			last := parseUint(response.Header.Get(LastSequenceHeader))
			drain(response)
			l.busy.Store(false)
			if err := settle(nodeclient.SettleOutcome{Kind: nodeclient.SettleFastForward, NodeLastSequence: last}); err != nil {
				return nodeclient.StreamResponse{}, [32]byte{}, err
			}
			continue
		case problem == "node-auth-rejected" || problem == "node-request-too-large":
			drain(response)
			l.busy.Store(false)
			_ = settle(nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback})
			if problem == "node-auth-rejected" {
				// As session.Channel: a Date far off the lane's clock says the device clock is wrong (ENG-4).
				return nodeclient.StreamResponse{}, [32]byte{}, nodeclient.AuthRejection(response.Header, l.clock.Now())
			}
			return nodeclient.StreamResponse{}, [32]byte{}, fmt.Errorf("nodetest: request too large")
		case problem == "node-sequence-unavailable" || problem == "about-blank":
			drain(response)
			l.busy.Store(false)
			_ = settle(nodeclient.SettleOutcome{Kind: nodeclient.SettleUncertain})
			return nodeclient.StreamResponse{}, [32]byte{}, nodeclient.ErrTransportFailure
		}
		// An application answer: the sequence is used, before any body is read.
		if err := settle(nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit}); err != nil {
			drain(response)
			l.busy.Store(false)
			return nodeclient.StreamResponse{}, [32]byte{}, err
		}
		head := nodeclient.StreamResponse{Status: response.StatusCode, Header: response.Header}
		written, copyErr := io.Copy(dst, response.Body)
		_ = response.Body.Close()
		l.busy.Store(false)
		head.Bytes = written
		if copyErr != nil {
			return head, prepared.SignedRequestDigest, fmt.Errorf("%w: %v", nodeclient.ErrTransportFailureAfterDispatch, copyErr)
		}
		return head, prepared.SignedRequestDigest, nil
	}
}

// sessionProblemOf names a middleware problem answer ("" for anything else).
func sessionProblemOf(response *http.Response) string {
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/problem+json") {
		return ""
	}
	switch response.StatusCode {
	case http.StatusConflict, http.StatusUnauthorized, http.StatusRequestEntityTooLarge, http.StatusServiceUnavailable:
	default:
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	response.Body = io.NopCloser(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	text := string(raw)
	if strings.Contains(text, `"type":"about:blank"`) {
		return "about-blank"
	}
	if start := strings.Index(text, `"type":"urn:plainpost:`); start >= 0 {
		rest := text[start+len(`"type":"urn:plainpost:`):]
		if end := strings.IndexByte(rest, '"'); end >= 0 {
			return rest[:end]
		}
	}
	return ""
}

func drain(response *http.Response) {
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
}

func parseUint(text string) uint64 {
	var value uint64
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0
		}
		value = value*10 + uint64(r-'0')
	}
	return value
}
