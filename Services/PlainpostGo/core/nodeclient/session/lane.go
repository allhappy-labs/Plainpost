package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Config builds a Lane.
type Config struct {
	// NodeID is the Node the lane talks to: a session bound to another one is refused.
	NodeID  identity.DeviceID
	Custody nodeclient.Custody
	Wire    Wire
	Clock   nodeclient.Clock
	// Activity, when set, records the lane's activity (reach.ActivityRecorder, Swift's NodeLaneActivity)
	// inside each slot: Acquired once the request took the lane, Released before it lets it go, and
	// Response with the status of an answer the request returns.
	Activity Activity
	// Answered, when set, sees every answer a request's slot returns (not a stream's head) with the request it
	// answers: the host's trust watch (the Swift session's response observer, NodeAccountTrustMonitor.observe).
	Answered func(request nodeclient.Request, response nodeclient.Response)
}

// Activity is the lane's activity sink (reach.ActivityRecorder): BrokerLane.run's acquired/released and
// serializedSend's recordResponse.
type Activity interface {
	Acquired()
	Released()
	Response(status int)
}

// Lane is one Node's signed lane (NodeSessionBroker and its BrokerLane): every request from every
// session on that Node runs in it one at a time, urgent ones first.
//
// Each request is one slot: it is admitted again (custody's check: read-write, the same binding, the
// lane's Node, the session's generation), takes the custody lease as `lane`, passes the unreachable
// pause, reconciles whatever custody holds, is admitted again, goes on the wire and is settled, and
// gives the lease back. While anyone else holds the lease (join, recovery) the lane parks: the request
// waits, without an error, until Resume or the next LeaseRetry. Because the lane holds the lease for
// the whole slot, join and recovery can't take custody while a lane request is reserved or on the
// wire: they are answered Granted false, HeldBy lane, and wait for the slot to settle.
type Lane struct {
	config     Config
	generation atomic.Uint64
	busy       atomic.Bool
	pause      unreachablePause
	jobs       JobWindow

	mu            sync.Mutex
	closed        bool
	occupied      bool
	waiters       []*waiter
	heldForUrgent bool
	holdStop      chan struct{}
	yield         *yielder
	channels      map[string]*Channel // nodeAccount → its channel in this generation
	parked        int
	resume        chan struct{}
	leaseDebt     map[string]string // nodeAccount → a lane lease whose release failed
}

var _ nodeclient.Lane = (*Lane)(nil)

type waiter struct {
	ready   chan struct{}
	urgent  bool
	granted bool
	err     error
}

type yielder struct {
	cancel context.CancelFunc
	fired  *atomic.Bool
	since  time.Time
	stop   chan struct{}
	armed  bool // a waiter asked; the cancel is due at since + LongPollYieldGrace
}

// NewLane is the lane to config.NodeID.
func NewLane(config Config) *Lane {
	return &Lane{config: config, channels: map[string]*Channel{}, resume: make(chan struct{}), leaseDebt: map[string]string{}}
}

func (l *Lane) NodeID() identity.DeviceID { return l.config.NodeID }
func (l *Lane) Generation() uint64        { return l.generation.Load() }

// Busy is the supervisor's activity signal: a slot is running.
func (l *Lane) Busy() bool { return l.busy.Load() }

// Parked reports that a request waits for someone else's custody lease.
func (l *Lane) Parked() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.parked > 0
}

// ScheduledJobs is the lane's scheduled-job retry window.
func (l *Lane) ScheduledJobs() *JobWindow { return &l.jobs }

// Invalidate starts a new generation: sessions handed out earlier fail ErrLaneInvalidated (call
// Session again), the channels' in-memory state (authority epochs) goes, and parked requests wake.
func (l *Lane) Invalidate() {
	l.mu.Lock()
	l.generation.Add(1)
	l.channels = map[string]*Channel{}
	l.wakeParkedLocked()
	l.mu.Unlock()
}

// Resume wakes requests parked on a custody lease (the host released join's or recovery's).
func (l *Lane) Resume() {
	l.mu.Lock()
	l.wakeParkedLocked()
	l.mu.Unlock()
}

func (l *Lane) wakeParkedLocked() {
	close(l.resume)
	l.resume = make(chan struct{})
}

// Close ends the lane: waiting requests fail ErrLaneInvalidated, a running one ends with its context.
func (l *Lane) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	l.generation.Add(1)
	l.channels = map[string]*Channel{}
	for _, w := range l.waiters {
		w.err = nodeclient.ErrLaneInvalidated
		close(w.ready)
	}
	l.waiters = nil
	l.stopHoldLocked()
	if l.yield != nil {
		close(l.yield.stop)
		l.yield = nil
	}
	l.wakeParkedLocked()
	l.mu.Unlock()
	if closer, ok := l.config.Wire.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
	return nil
}

// Session admits account's session on custody's nodeAccount: read-write, bound to this lane's Node.
func (l *Lane) Session(ctx context.Context, account, nodeAccount string) (nodeclient.Session, error) {
	return l.OpenSession(ctx, account, nodeAccount)
}

// OpenSession is Session with its concrete type (Proxy, Reconcile).
func (l *Lane) OpenSession(ctx context.Context, account, nodeAccount string) (*Session, error) {
	generation := l.generation.Load()
	check, err := l.check(ctx, nodeAccount)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.generation.Load() != generation {
		return nil, nodeclient.ErrLaneInvalidated
	}
	channel := l.channels[nodeAccount]
	if channel == nil || channel.current().Binding != check.Binding {
		channel = NewChannel(l.config.Custody, l.config.Wire, l.config.Clock, nodeAccount, check)
		l.channels[nodeAccount] = channel
	}
	return &Session{lane: l, account: account, nodeAccount: nodeAccount, binding: check.Binding, generation: generation, channel: channel}, nil
}

// check is custody's admission of nodeAccount for this lane.
func (l *Lane) check(ctx context.Context, nodeAccount string) (nodeclient.SessionCheck, error) {
	check, err := l.config.Custody.Check(ctx, nodeAccount)
	if err != nil {
		return nodeclient.SessionCheck{}, err
	}
	if !check.ReadWrite {
		return nodeclient.SessionCheck{}, fmt.Errorf("%w: %s", nodeclient.ErrNotAdmitted, check.Refusal)
	}
	if check.NodeID != l.config.NodeID {
		return nodeclient.SessionCheck{}, fmt.Errorf("%w: bound to another Node", nodeclient.ErrSessionUnavailable)
	}
	return check, nil
}

// acquire takes the lane: at once when it's free, or when an urgent request finds it held for the
// previous urgent one's follow-up; else in line, urgent requests ahead of normal ones. Waiting asks a
// running long-poll to yield.
func (l *Lane) acquire(ctx context.Context, urgent bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nodeclient.ErrLaneInvalidated
	}
	if !l.occupied {
		l.occupied = true
		l.mu.Unlock()
		return nil
	}
	if l.heldForUrgent && urgent {
		l.heldForUrgent = false
		l.stopHoldLocked()
		l.mu.Unlock()
		return nil
	}
	l.triggerYieldLocked()
	w := &waiter{ready: make(chan struct{}), urgent: urgent}
	at := len(l.waiters)
	if urgent {
		for index, other := range l.waiters {
			if !other.urgent {
				at = index
				break
			}
		}
	}
	l.waiters = append(l.waiters, nil)
	copy(l.waiters[at+1:], l.waiters[at:])
	l.waiters[at] = w
	l.mu.Unlock()
	select {
	case <-w.ready:
		return w.err
	case <-ctx.Done():
		l.mu.Lock()
		if w.granted {
			// Handed the lane just as the caller gave up: pass it on.
			l.handOverLocked()
			l.mu.Unlock()
			return ctx.Err()
		}
		for index, other := range l.waiters {
			if other == w {
				l.waiters = append(l.waiters[:index], l.waiters[index+1:]...)
				break
			}
		}
		l.mu.Unlock()
		return ctx.Err()
	}
}

// release gives the lane up. After an urgent request with only normal ones waiting it holds the lane
// for UrgentFollowUpHold, for the urgent pass's next request.
func (l *Lane) release(afterUrgent bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.yield != nil {
		close(l.yield.stop)
		l.yield = nil
	}
	if l.closed {
		l.occupied = false
		return
	}
	if afterUrgent && len(l.waiters) > 0 && !l.urgentWaitingLocked() {
		l.heldForUrgent = true
		stop := make(chan struct{})
		l.holdStop = stop
		timer := l.config.Clock.NewTimer(UrgentFollowUpHold)
		safego.Go("node session: urgent hold", nil, func() {
			defer timer.Stop()
			select {
			case <-timer.C():
				l.mu.Lock()
				defer l.mu.Unlock() // a contained panic must not leave the lane locked
				if l.heldForUrgent && l.holdStop == stop {
					l.heldForUrgent = false
					l.holdStop = nil
					l.handOverLocked()
				}
			case <-stop:
			}
		})
		return
	}
	l.handOverLocked()
}

func (l *Lane) urgentWaitingLocked() bool {
	for _, w := range l.waiters {
		if w.urgent {
			return true
		}
	}
	return false
}

func (l *Lane) stopHoldLocked() {
	if l.holdStop != nil {
		close(l.holdStop)
		l.holdStop = nil
	}
}

func (l *Lane) handOverLocked() {
	if len(l.waiters) == 0 {
		l.occupied = false
		return
	}
	w := l.waiters[0]
	l.waiters = l.waiters[1:]
	w.granted = true
	close(w.ready)
}

// setYielder makes the running slot a long-poll: a request that waits for the lane cancels it, but
// not before LongPollYieldGrace after the slot began.
func (l *Lane) setYielder(cancel context.CancelFunc, fired *atomic.Bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.yield = &yielder{cancel: cancel, fired: fired, since: l.config.Clock.Now(), stop: make(chan struct{})}
	if len(l.waiters) > 0 {
		l.triggerYieldLocked()
	}
}

func (l *Lane) triggerYieldLocked() {
	y := l.yield
	if y == nil || y.armed {
		return
	}
	y.armed = true
	fire := func() {
		y.fired.Store(true)
		y.cancel()
	}
	remaining := LongPollYieldGrace - l.config.Clock.Now().Sub(y.since)
	if remaining <= 0 {
		fire()
		return
	}
	timer := l.config.Clock.NewTimer(remaining)
	safego.Go("node session: long-poll yield", nil, func() {
		defer timer.Stop()
		select {
		case <-timer.C():
			fire()
		case <-y.stop:
		}
	})
}

// slot runs one request's lane work under the lane, admitted and leased.
// A nil work is a reconcile alone (serializedReconcile): its answer is the result.
func (s *Session) slot(ctx context.Context, request nodeclient.Request, work func(opCtx context.Context, channel *Channel) (any, error)) (any, error) {
	l := s.lane
	if work != nil && request.Caller == nodeclient.CallerApp && !AppAllows(request.Method, request.Path) {
		return nil, nodeclient.ErrPathNotAllowed
	}
	if err := s.live(); err != nil {
		return nil, err
	}
	urgent := request.Priority == nodeclient.PriorityUrgent
	opCtx := ctx
	var fired *atomic.Bool
	if request.LongPoll > 0 || isLongPoll(request.Method, request.Path, request.Body) {
		var cancel context.CancelFunc
		opCtx, cancel = context.WithCancel(ctx)
		defer cancel()
		fired = new(atomic.Bool)
		if err := l.acquire(ctx, urgent); err != nil {
			return nil, err
		}
		l.setYielder(cancel, fired)
	} else if err := l.acquire(ctx, urgent); err != nil {
		return nil, err
	}
	defer l.release(urgent)
	if activity := l.config.Activity; activity != nil {
		activity.Acquired()
		defer activity.Released() // runs before release: Swift records it before the lane is let go
	}
	l.busy.Store(true)
	defer l.busy.Store(false)

	channel, err := s.admit(ctx)
	if err != nil {
		return nil, err
	}
	leaseID, err := s.lease(ctx)
	if err != nil {
		return nil, err
	}
	defer l.releaseLease(ctx, s.nodeAccount, leaseID)
	if work == nil {
		var reconciled *answer
		if err := l.guard(s, true, func() error { var err error; reconciled, err = channel.reconcile(ctx); return err }); err != nil {
			return nil, err
		}
		if _, err := s.admit(ctx); err != nil {
			return nil, fmt.Errorf("%w: the session ended under the request", nodeclient.ErrApplicationResultUncertain)
		}
		if reconciled == nil {
			return (*nodeclient.Response)(nil), nil
		}
		return &reconciled.Response, nil
	}
	// Whatever custody holds is settled first (it can't end the pause: it may not ask the Node).
	if err := l.guard(s, false, func() error { _, err := channel.reconcile(ctx); return err }); err != nil {
		return nil, err
	}
	// The reconcile may have raced an invalidation or a changed binding: never send on a stale session.
	if channel, err = s.admit(ctx); err != nil {
		return nil, err
	}
	var result any
	err = l.guard(s, true, func() error {
		var workErr error
		result, workErr = work(opCtx, channel)
		return workErr
	})
	if err != nil {
		if fired != nil && fired.Load() && ctx.Err() == nil {
			return nil, fmt.Errorf("%w: %w", nodeclient.ErrYielded, err)
		}
		return nil, err
	}
	// The request ran: a session that ended meanwhile doesn't mean it never happened.
	if _, err := s.admit(ctx); err != nil {
		return nil, fmt.Errorf("%w: the session ended under the request", nodeclient.ErrApplicationResultUncertain)
	}
	if activity := l.config.Activity; activity != nil {
		switch value := result.(type) {
		case nodeclient.Response:
			activity.Response(value.Status)
		case streamOpened:
			activity.Response(value.head.Status)
		}
	}
	if answered := l.config.Answered; answered != nil {
		if value, ok := result.(nodeclient.Response); ok {
			answered(request, value)
		}
	}
	return result, nil
}

// streamOpened is a Stream slot's result: the answer's head and its unread body.
type streamOpened struct {
	head nodeclient.StreamResponse
	body io.ReadCloser
}

// guard is dropOnRejection: the unreachable pause before, and after: an answer (when the step asks
// the Node) ends the pause, nothing sent extends it, and a rejected signature invalidates the lane.
func (l *Lane) guard(s *Session, answers bool, step func() error) error {
	if !l.pause.admit(l.config.Clock.Now()) {
		return fmt.Errorf("%w: paused after the Node was unreachable", nodeclient.ErrNodeUnreachable)
	}
	err := step()
	switch {
	case err == nil:
		if answers {
			l.pause.reached()
		}
	case errors.Is(err, nodeclient.ErrAuthenticationRejected):
		if l.generation.Load() == s.generation {
			l.Invalidate()
		}
	case errors.Is(err, nodeclient.ErrNodeUnreachable):
		l.pause.failed(l.config.Clock.Now())
	}
	return err
}

// lease takes the custody lease as the lane, parking while someone else holds it.
func (s *Session) lease(ctx context.Context) (string, error) {
	l := s.lane
	for {
		l.payLeaseDebt(ctx, s.nodeAccount)
		// Asked on a context that doesn't end: a caller giving up while custody grants would lose the grant, and
		// custody's leases have no expiry (they end with the writer core), so the lane would park for good. A grant
		// that arrives after ctx ended goes back at once.
		grant, err := l.config.Custody.Lease(context.WithoutCancel(ctx), s.nodeAccount, nodeclient.LeaseLane)
		if err != nil {
			return "", err
		}
		if grant.Granted {
			if ctxErr := ctx.Err(); ctxErr != nil {
				l.releaseLease(ctx, s.nodeAccount, grant.ID)
				return "", ctxErr
			}
			return grant.ID, nil
		}
		if err := l.park(ctx); err != nil {
			return "", err
		}
		if err := s.live(); err != nil {
			return "", err
		}
	}
}

func (l *Lane) park(ctx context.Context) error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nodeclient.ErrLaneInvalidated
	}
	l.parked++
	resume := l.resume
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.parked--
		l.mu.Unlock()
	}()
	timer := l.config.Clock.NewTimer(LeaseRetry)
	defer timer.Stop()
	select {
	case <-resume:
	case <-timer.C():
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func (l *Lane) releaseLease(ctx context.Context, nodeAccount, leaseID string) {
	if _, err := l.config.Custody.Release(context.WithoutCancel(ctx), nodeAccount, leaseID); err != nil {
		l.mu.Lock()
		l.leaseDebt[nodeAccount] = leaseID
		l.mu.Unlock()
	}
}

// payLeaseDebt releases a lane lease an earlier slot couldn't give back.
func (l *Lane) payLeaseDebt(ctx context.Context, nodeAccount string) {
	l.mu.Lock()
	leaseID, owed := l.leaseDebt[nodeAccount]
	l.mu.Unlock()
	if !owed {
		return
	}
	if _, err := l.config.Custody.Release(context.WithoutCancel(ctx), nodeAccount, leaseID); err == nil {
		l.mu.Lock()
		if l.leaseDebt[nodeAccount] == leaseID {
			delete(l.leaseDebt, nodeAccount)
		}
		l.mu.Unlock()
	}
}

// Session is one account's session on its Node's lane (nodeclient.Session), bound to the generation
// and the custody binding it was admitted under.
type Session struct {
	lane        *Lane
	account     string
	nodeAccount string
	binding     string
	generation  uint64
	channel     *Channel
}

var _ nodeclient.Session = (*Session)(nil)

func (s *Session) Account() string     { return s.account }
func (s *Session) NodeAccount() string { return s.nodeAccount }

// NodeID is the Node of the session's lane.
func (s *Session) NodeID() identity.DeviceID { return s.lane.NodeID() }

func (s *Session) live() error {
	l := s.lane
	l.mu.Lock()
	closed := l.closed
	l.mu.Unlock()
	if closed || l.generation.Load() != s.generation {
		return nodeclient.ErrLaneInvalidated
	}
	return nil
}

// admit is NodeSessionBroker.admitCurrent: custody still admits the session read-write, under the same
// binding (a changed one invalidates the lane), in this generation.
func (s *Session) admit(ctx context.Context) (*Channel, error) {
	if err := s.live(); err != nil {
		return nil, err
	}
	check, err := s.lane.check(ctx, s.nodeAccount)
	if err != nil {
		return nil, err
	}
	if check.Binding != s.binding {
		if s.lane.generation.Load() == s.generation {
			s.lane.Invalidate()
		}
		return nil, fmt.Errorf("%w: the session's binding changed", nodeclient.ErrSessionUnavailable)
	}
	if err := s.live(); err != nil {
		return nil, err
	}
	s.channel.setCheck(check)
	return s.channel, nil
}

// Send is a service component's request (BrokeredSessionSender.send).
func (s *Session) Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	result, err := s.slot(ctx, request, func(opCtx context.Context, channel *Channel) (any, error) {
		return channel.Send(opCtx, request)
	})
	if err != nil {
		return nodeclient.Response{}, err
	}
	return result.(nodeclient.Response), nil
}

// Proxy is host proxy traffic (NodeSessionBroker.proxy, NodeProxyRequest): Send, and an answer lost
// after dispatch is replayed at once and returned when the replay is this caller's own route; anything
// else it settles is never returned. A request that captures its digest is never replayed here (Swift's
// sendCapturingSignedRequest doesn't): the replay is signed again, so the digest the caller asked for
// isn't the one the Node answered; the lost answer is the caller's error and the next slot settles it.
func (s *Session) Proxy(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	result, err := s.slot(ctx, request, func(opCtx context.Context, channel *Channel) (any, error) {
		response, err := channel.Send(opCtx, request)
		if err == nil || request.CaptureDigest || !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) || errors.Is(err, nodeclient.ErrYielded) {
			return response, err
		}
		replayed, replayErr := channel.reconcile(opCtx)
		switch {
		case errors.Is(replayErr, nodeclient.ErrAuthenticationRejected):
			return nil, replayErr
		case replayErr == nil && replayed != nil && route(replayed.path) == route(request.Path):
			response := replayed.Response
			response.SignedRequestDigest = [32]byte{}
			return response, nil
		}
		return nil, err
	})
	if err != nil {
		return nodeclient.Response{}, err
	}
	return result.(nodeclient.Response), nil
}

// Stream writes a 2xx answer's body to dst after the slot (the sequence is committed when the head
// arrives); any other answer is buffered and its body written too.
func (s *Session) Stream(ctx context.Context, request nodeclient.Request, dst io.Writer) (nodeclient.StreamResponse, error) {
	result, err := s.slot(ctx, request, func(opCtx context.Context, channel *Channel) (any, error) {
		head, body, err := channel.OpenStream(opCtx, request)
		if err != nil {
			return nil, err
		}
		return streamOpened{head: head, body: body}, nil
	})
	if err != nil {
		return nodeclient.StreamResponse{}, err
	}
	value := result.(streamOpened)
	defer value.body.Close()
	written, err := io.Copy(dst, value.body)
	value.head.Bytes = written
	if err != nil {
		if !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
			err = fmt.Errorf("%w: %w", nodeclient.ErrTransportFailureAfterDispatch, err)
		}
		return value.head, err
	}
	return value.head, nil
}

// Reconcile settles whatever custody holds for the session (NodePendingRequestReconciling) and
// answers the replayed request's answer, nil when nothing was held or nothing is left to return.
func (s *Session) Reconcile(ctx context.Context) (*nodeclient.Response, error) {
	result, err := s.slot(ctx, nodeclient.Request{}, nil)
	if err != nil {
		return nil, err
	}
	return result.(*nodeclient.Response), nil
}

func (s *Session) SetAuthorityEpoch(logical identity.LogicalMailboxID, epoch uint64) {
	_ = s.channel.SetAuthorityEpoch(logical, epoch)
}

func (s *Session) AuthorityEpoch(logical identity.LogicalMailboxID) (uint64, bool) {
	return s.channel.AuthorityEpoch(logical)
}

// SignMutation signs under the mailbox's current epoch, after custody's check says the session is
// still current (BrokeredSessionSender.signMutation): no lane slot, no sequence.
func (s *Session) SignMutation(ctx context.Context, logical identity.LogicalMailboxID, idempotencyKey string, variant []byte, actor activity.OperationActor) ([]byte, error) {
	if _, err := s.admit(ctx); err != nil {
		return nil, err
	}
	return s.channel.SignMutation(ctx, logical, idempotencyKey, variant, actor)
}

// ScheduledJobs is the session's lane's scheduled-job retry window (P6-r2's SubmitScheduledJobOperation).
func (s *Session) ScheduledJobs() *JobWindow { return s.lane.ScheduledJobs() }
