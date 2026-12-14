package ffi

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/reach"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/transport"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The core's Node lanes (P6-t; phase 6 plan, decision 3): one session.Lane per Node, made on first use
// from custody's check of the Node account, over the host's NodeSession port (nodeCustody) and the
// core's own HTTPS transport. NodeProxyRequest and NodeAttachmentFetch run on them; NodeClientInvalidate
// starts a new generation and wakes a lane parked on the custody lease. The Node client (P6-h0,
// submit_node_client.go) runs on these lanes: each lane records into its Node's ActivityRecorder
// (session.Config.Activity), which is also that Node's client's busy-lane signal (reach.Config.LaneActivity). The
// lanes close with the core (closeNodeStore, after every submit has answered).
//
// The lane holds the custody lease as `lane` for each request's whole slot and releases it itself, so
// join and recovery wait for a request in flight rather than take custody under it. A host therefore
// never releases `lane` leases while its writer core runs: ResetStore leaves the lanes alone.

// nodeLaneOptions configures the lanes' transport and clock; tests set nodeLaneTestOptions.
type nodeLaneOptions struct {
	Dialer  nodeclient.Dialer
	RootCAs *x509.CertPool
	Wrap    func(http.RoundTripper) http.RoundTripper
	Clock   nodeclient.Clock
}

// nodeLaneTestOptions, when set, replaces the lanes' dialer, roots, wrapper and clock (tests only).
var nodeLaneTestOptions *nodeLaneOptions

// nodeLanes is a core's lanes by Node ID.
type nodeLanes struct {
	mu     sync.Mutex
	closed bool
	lanes  map[identity.DeviceID]*session.Lane
	wire   *transport.Client
	// activity is each Node's lane activity, by lower-case Node ID: that Node's supervisor's signal (#76: one Node
	// client per membership, so one recorder per Node).
	activity map[string]*reach.ActivityRecorder
	clock    nodeclient.Clock
}

// activityFor is nodeID's recorder, made on first use.
func (l *nodeLanes) activityFor(nodeID string) *reach.ActivityRecorder {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.activityLocked(nodeID)
}

func (l *nodeLanes) activityLocked(nodeID string) *reach.ActivityRecorder {
	nodeID = strings.ToLower(nodeID)
	recorder := l.activity[nodeID]
	if recorder == nil {
		recorder = reach.NewActivityRecorder(l.clock)
		l.activity[nodeID] = recorder
	}
	return recorder
}

var coreNodeLanes sync.Map // *core → *nodeLanes

func (c *core) nodeLanes() *nodeLanes {
	if value, ok := coreNodeLanes.Load(c); ok {
		return value.(*nodeLanes)
	}
	value, _ := coreNodeLanes.LoadOrStore(c, &nodeLanes{lanes: map[identity.DeviceID]*session.Lane{},
		activity: map[string]*reach.ActivityRecorder{}, clock: c.nodeLaneOptions().Clock})
	return value.(*nodeLanes)
}

func (c *core) nodeLaneOptions() nodeLaneOptions {
	options := nodeLaneOptions{Clock: systemClock{}}
	if nodeLaneTestOptions != nil {
		options = *nodeLaneTestOptions
	}
	// A DEBUG fixture Node served by the host (DebugRouteNodeToHost, debug_node_http.go).
	if debug := c.debugNodeHostWrap(); debug != nil {
		inner := options.Wrap
		options.Wrap = func(next http.RoundTripper) http.RoundTripper {
			if inner != nil {
				next = inner(next)
			}
			return debug(next)
		}
	}
	return options
}

// nodeSession admits nodeAccountID's session on its Node's lane, making the lane on first use.
func (c *core) nodeSession(ctx context.Context, nodeAccountID string) (*session.Session, error) {
	return c.nodeSessionFor(ctx, nodeAccountID, nodeAccountID)
}

// nodeSessionFor is nodeSession for one local account's traffic (the router's and the switcher's sessions name
// the account they serve; custody knows them all by the device's nodeAccountID).
func (c *core) nodeSessionFor(ctx context.Context, account, nodeAccountID string) (*session.Session, error) {
	custody := nodeCustody{c}
	check, err := custody.Check(ctx, nodeAccountID)
	if err != nil {
		return nil, err
	}
	if !check.ReadWrite {
		return nil, fmt.Errorf("%w: %s", nodeclient.ErrNotAdmitted, check.Refusal)
	}
	registry := c.nodeLanes()
	options := c.nodeLaneOptions()
	registry.mu.Lock()
	if registry.closed {
		registry.mu.Unlock()
		return nil, coreErr{api.CoreErrorCodeClosed, "the core is closing"}
	}
	if registry.wire == nil {
		// Every request names this app in the version handshake: the host's own release with the core's level.
		appVersion := ""
		if c.config.AppVersion != nil {
			appVersion = *c.config.AppVersion
		}
		client := nodeclient.HandshakeClient(appVersion)
		registry.wire = transport.New(transport.Config{Dialer: options.Dialer, RootCAs: options.RootCAs, Wrap: options.Wrap, Client: &client})
	}
	lane := registry.lanes[check.NodeID]
	if lane == nil {
		lane = session.NewLane(session.Config{NodeID: check.NodeID, Custody: custody, Wire: registry.wire, Clock: options.Clock,
			Activity: registry.activityLocked(check.NodeID.String()), Answered: c.nodeTrustAnswered(check.NodeID)})
		registry.lanes[check.NodeID] = lane
	}
	registry.mu.Unlock()
	return lane.OpenSession(ctx, account, nodeAccountID)
}

// invalidateNodeLanes starts a new generation on every lane and wakes parked ones.
func (c *core) invalidateNodeLanes() { c.invalidateNodeLanesOf("") }

// invalidateNodeLanesOf is invalidateNodeLanes for nodeID's lane only ("": every lane): one Node's supervisor's
// unauthorized episode leaves the other Nodes' sessions alone.
func (c *core) invalidateNodeLanesOf(nodeID string) {
	registry := c.nodeLanes()
	registry.mu.Lock()
	lanes := make([]*session.Lane, 0, len(registry.lanes))
	for id, lane := range registry.lanes {
		if nodeID == "" || strings.EqualFold(id.String(), nodeID) {
			lanes = append(lanes, lane)
		}
	}
	registry.mu.Unlock()
	for _, lane := range lanes {
		lane.Invalidate()
		lane.Resume()
	}
}

// closeNodeLanes closes every lane (Close, after every submit answered).
func (c *core) closeNodeLanes() {
	coreUserRecordEngines.Delete(c) // the user-record engine has nothing running of its own (P6-u1)
	value, ok := coreNodeLanes.LoadAndDelete(c)
	if !ok {
		return
	}
	registry := value.(*nodeLanes)
	registry.mu.Lock()
	registry.closed = true
	lanes := registry.lanes
	registry.lanes = map[identity.DeviceID]*session.Lane{}
	wire := registry.wire
	registry.mu.Unlock()
	for _, lane := range lanes {
		_ = lane.Close()
	}
	if wire != nil {
		wire.CloseIdleConnections()
	}
}

// nodeFailureOf names a lane error for the host (nodeFailure), or false when it isn't a lane error.
func nodeFailureOf(err error) (api.NodeFailure, bool) {
	switch {
	case errors.Is(err, nodeclient.ErrPathNotAllowed):
		return api.NodeFailurePathNotAllowed, true
	case errors.Is(err, nodeclient.ErrAuthenticationRejected):
		return api.NodeFailureAuthenticationRejected, true
	case errors.Is(err, nodeclient.ErrApplicationResultUncertain):
		return api.NodeFailureApplicationResultUncertain, true
	case errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch):
		return api.NodeFailureTransportFailureAfterDispatch, true
	case errors.Is(err, nodeclient.ErrNodeUnreachable):
		return api.NodeFailureNodeUnreachable, true
	case errors.Is(err, nodeclient.ErrTransportFailure):
		return api.NodeFailureTransportFailure, true
	case errors.Is(err, nodeclient.ErrNotAdmitted):
		return api.NodeFailureNotAdmitted, true
	case errors.Is(err, nodeclient.ErrSessionUnavailable), errors.Is(err, nodeclient.ErrLaneInvalidated), errors.Is(err, nodeclient.ErrLaneSuspended):
		return api.NodeFailureUnavailable, true
	case errors.Is(err, nodeclient.ErrInvalidValue), errors.Is(err, nodeclient.ErrInvalidResponse):
		return api.NodeFailureInvalidValue, true
	case errors.Is(err, nodeclient.ErrUntrustedResponse):
		return api.NodeFailureUntrustedResponse, true
	}
	switch nodeclient.RefusalOf(err) {
	case nodeclient.RefusalNoSession, nodeclient.RefusalNotAdmitted, nodeclient.RefusalTerminal:
		return api.NodeFailureNotAdmitted, true
	case "":
	default:
		return api.NodeFailureInvalidValue, true
	}
	return "", false
}

// nodeLaneErrorResponse answers a lane error: node_failure with its nodeFailure, a host or core error
// with its own code, a cancel as the context's.
func nodeLaneErrorResponse(err error) api.ResponseEnvelope {
	var known coreErr
	if errors.As(err, &known) {
		return errorResponse(known.code, known.message)
	}
	if failure, ok := nodeFailureOf(err); ok {
		response := errorResponse(api.CoreErrorCodeNodeFailure, err.Error())
		response.Error.NodeFailure = &failure
		return response
	}
	return errorResponseFrom(err)
}

// nodeCustody is nodeclient.Custody over the host's NodeSession port (hostNodeSession).
type nodeCustody struct{ c *core }

var _ nodeclient.Custody = nodeCustody{}

// custodyError turns a host refusal into the client's *nodeclient.CustodyRefusal; other errors pass.
func custodyError(err error) error {
	var refused nodeSessionRefused
	if errors.As(err, &refused) {
		return &nodeclient.CustodyRefusal{Refusal: nodeclient.Refusal(refused.refusal)}
	}
	return err
}

func (n nodeCustody) Check(ctx context.Context, nodeAccount string) (nodeclient.SessionCheck, error) {
	check, err := hostNodeSession{n.c}.Check(ctx, nodeAccount)
	if err != nil {
		var refused nodeSessionRefused
		if errors.As(err, &refused) {
			return nodeclient.SessionCheck{Refusal: nodeclient.Refusal(refused.refusal)}, nil
		}
		return nodeclient.SessionCheck{}, err
	}
	clientID, err := identity.ParseDeviceID(check.ClientID)
	if err != nil {
		return nodeclient.SessionCheck{}, badHostAnswer("NodeSessionCheckResult", "clientID isn't a device ID")
	}
	nodeID, err := identity.ParseDeviceID(check.NodeID)
	if err != nil {
		return nodeclient.SessionCheck{}, badHostAnswer("NodeSessionCheckResult", "nodeID isn't a device ID")
	}
	epoch, err := identity.NewTrustEpoch(check.TrustEpoch)
	if err != nil {
		return nodeclient.SessionCheck{}, badHostAnswer("NodeSessionCheckResult", "trustEpoch is out of range")
	}
	audience := check.Endpoint.Host
	return nodeclient.SessionCheck{ReadWrite: true, Binding: check.Binding, ClientID: clientID, NodeID: nodeID, TrustEpoch: epoch,
		Endpoint: "https://" + audience, Audience: audience}, nil
}

func (n nodeCustody) BindClient(ctx context.Context, nodeAccount string, clientID identity.DeviceID) (bool, error) {
	reset, err := hostNodeSession{n.c}.BindClient(ctx, nodeAccount, clientID.String())
	return reset, custodyError(err)
}

func (n nodeCustody) Prepare(ctx context.Context, request nodeclient.PrepareRequest) (nodeclient.Prepared, error) {
	prepared, err := hostNodeSession{n.c}.Prepare(ctx, request.NodeAccount, api.HostNodeSessionPrepareMethod(request.Method), request.Path,
		request.Body, request.IssuedAt)
	if err != nil {
		return nodeclient.Prepared{}, custodyError(err)
	}
	issuedAt, _ := time.Parse(nodeTimestampLayout, prepared.IssuedAt)
	out := nodeclient.Prepared{Reservation: nodeclient.Reservation{Sequence: prepared.Sequence, IssuedAt: issuedAt},
		Header: prepared.SignedRequest, NewlyReserved: prepared.NewlyReserved}
	copy(out.Reservation.Digest[:], prepared.RequestDigest)
	copy(out.SignedRequestDigest[:], prepared.SignedRequestDigest)
	return out, nil
}

func (n nodeCustody) Settle(ctx context.Context, nodeAccount string, reservation *nodeclient.Reservation, outcome nodeclient.SettleOutcome) (nodeclient.SettleResult, error) {
	var ref *api.NodeSessionReservationRef
	if reservation != nil {
		ref = &api.NodeSessionReservationRef{Sequence: strconv.FormatUint(reservation.Sequence, 10), RequestDigest: encodeNodeDigest(reservation.Digest)}
	}
	wire := api.NodeSessionOutcome{Kind: api.NodeSessionOutcomeKind(outcome.Kind)}
	switch outcome.Kind {
	case nodeclient.SettleCommit:
		retain := outcome.RetainMutation
		wire.RetainMutation = &retain
	case nodeclient.SettleFastForward:
		last := strconv.FormatUint(outcome.NodeLastSequence, 10)
		wire.NodeLastSequence = &last
	}
	result, err := hostNodeSession{n.c}.Settle(ctx, nodeAccount, ref, wire)
	if err != nil {
		return nodeclient.SettleResult{}, custodyError(err)
	}
	return nodeclient.SettleResult{FastForwarded: result.FastForwarded, Terminal: result.Terminal}, nil
}

func (n nodeCustody) Pending(ctx context.Context, nodeAccount string) (nodeclient.CustodyState, error) {
	pending, retained, err := hostNodeSession{n.c}.Pending(ctx, nodeAccount)
	if err != nil {
		return nodeclient.CustodyState{}, custodyError(err)
	}
	return nodeclient.CustodyState{Pending: heldForClient(pending), RetainedMutation: heldForClient(retained)}, nil
}

func heldForClient(held *nodeSessionHeld) *nodeclient.HeldRequest {
	if held == nil {
		return nil
	}
	issuedAt, _ := time.Parse(nodeTimestampLayout, held.IssuedAt)
	out := &nodeclient.HeldRequest{Sequence: held.Sequence, IssuedAt: issuedAt, Method: held.Method, Path: held.Path, Body: held.Body}
	copy(out.Digest[:], held.RequestDigest)
	return out
}

func (n nodeCustody) SignOperation(ctx context.Context, nodeAccount string, operation nodeclient.OperationToSign) ([]byte, error) {
	signed, err := hostNodeSession{n.c}.SignOperation(ctx, nodeAccount, identity.EncodeLogicalMailboxID(operation.LogicalMailboxID),
		operation.AuthorityEpoch, operation.IdempotencyKey, operation.IssuedAt, operation.SignedActor(), operation.Variant)
	return signed, custodyError(err)
}

func (n nodeCustody) Lease(ctx context.Context, nodeAccount string, holder nodeclient.LeaseHolder) (nodeclient.LeaseGrant, error) {
	leaseID, heldBy, err := hostNodeSession{n.c}.Lease(ctx, nodeAccount, api.NodeSessionLeaseHolder(holder))
	if err != nil {
		return nodeclient.LeaseGrant{}, custodyError(err)
	}
	if leaseID != "" {
		return nodeclient.LeaseGrant{Granted: true, ID: leaseID}, nil
	}
	return nodeclient.LeaseGrant{HeldBy: nodeclient.LeaseHolder(heldBy)}, nil
}

func (n nodeCustody) Release(ctx context.Context, nodeAccount string, leaseID string) (bool, error) {
	released, err := hostNodeSession{n.c}.Release(ctx, nodeAccount, leaseID)
	return released, custodyError(err)
}

const nodeTimestampLayout = "2006-01-02T15:04:05Z"

func encodeNodeDigest(digest [32]byte) string { return base64.RawURLEncoding.EncodeToString(digest[:]) }

// systemClock is nodeclient.Clock on the wall clock.
type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) NewTimer(d time.Duration) nodeclient.Timer { return systemTimer{time.NewTimer(d)} }

type systemTimer struct{ timer *time.Timer }

func (t systemTimer) C() <-chan time.Time { return t.timer.C }
func (t systemTimer) Stop() bool          { return t.timer.Stop() }
