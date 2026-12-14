package session_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/transport"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Go reader of Protocol/node-client-v1/fixtures/lane-v1.json. Its Swift capture twin is
// Tests/PlainpostNodeMailModeTests/NodeClientVectorCaptureTests+Lane.swift. Scenario cases drive a
// Channel (NodeSessionTransport), broker and lease cases a Lane (NodeSessionBroker), all over nodetest's
// custody and HTTPS Node through the real transport.

// laneAccount is the lane vectors' session (custody's key): UUIDv4 IDs, as the transcript requires.
const laneAccount = "11111111-1111-4111-8111-111111111111"

func TestVectorLane(t *testing.T) {
	contracttest.Run(t, "node-client-v1", "lane-v1.json", func(t *testing.T, c contracttest.Case) {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(c.Input, &head); err != nil {
			t.Fatal(err)
		}
		var got any
		switch head.Kind {
		case "constants":
			got = laneConstants(t, c)
		case "laneTiming":
			got = laneTiming(t, c)
		case "appRoute":
			var input struct {
				Kind, Method, Path string
			}
			c.DecodeInput(t, &input)
			got = map[string]any{"allowed": session.AppAllows(input.Method, input.Path)}
		case "responseCap":
			var input struct {
				Kind, Method, Path string
			}
			c.DecodeInput(t, &input)
			got = map[string]any{"bytes": transport.ResponseCap(input.Method, input.Path)}
		case "scenario":
			got = laneScenario(t, c)
		case "broker":
			got = laneBroker(t, c)
		case "lease":
			got = laneLease(t, c)
		case "scheduledJobWindow":
			got = laneJobWindow(t, c)
		default:
			t.Fatalf("unknown kind %q", head.Kind)
		}
		assertExpect(t, c, got)
	})
}

func laneConstants(t *testing.T, c contracttest.Case) any {
	var input struct{ Kind string }
	c.DecodeInput(t, &input)
	return map[string]any{
		"maximumAttachmentResponseBytes": transport.MaxAttachmentBytes,
		"maximumRequestBodyBytes":        transport.MaxRequestBodyBytes,
		"maximumResponseBytes":           transport.MaxResponseBytes,
		"unreachablePauseInitialMs":      session.UnreachablePauseInitial.Milliseconds(),
		"unreachablePauseMaximumMs":      session.UnreachablePauseMaximum.Milliseconds(),
	}
}

func laneTiming(t *testing.T, c contracttest.Case) any {
	var input struct{ Kind string }
	c.DecodeInput(t, &input)
	return map[string]any{
		"longPollYieldGraceMs":      session.LongPollYieldGrace.Milliseconds(),
		"urgentFollowUpHoldMs":      session.UrgentFollowUpHold.Milliseconds(),
		"reconcilePollIntervalMs":   session.ReconcilePollInterval.Milliseconds(),
		"reconcilePollAttempts":     session.ReconcilePollAttempts,
		"scheduledJobWindowMs":      session.ScheduledJobWindow.Milliseconds(),
		"scheduledJobWindowEntries": session.ScheduledJobWindowEntries,
	}
}

// assertExpect compares got with the case's expect as JSON values.
func assertExpect(t *testing.T, c contracttest.Case, got any) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var have, want any
	if err := json.Unmarshal(raw, &have); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(c.Expect, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(have, want) {
		pretty := func(v any) string { out, _ := json.MarshalIndent(v, "", "  "); return string(out) }
		t.Fatalf("%s\n got: %s\nwant: %s", c.Doc, pretty(have), pretty(want))
	}
}

// laneWorld is one case's Node, custody and wire.
type laneWorld struct {
	t       *testing.T
	ctx     context.Context
	node    *nodetest.Node
	custody *nodetest.Custody
	clock   *nodetest.Clock
	wire    *transport.Client
	channel *session.Channel
	seen    int
	origin  time.Time
}

func newLaneWorld(t *testing.T, nextSequence uint64) *laneWorld {
	t.Helper()
	clock := nodetest.NewClock(nodetest.Epoch)
	node := nodetest.New(t, nodetest.Config{Clock: clock})
	// The wire answers 200 with body {} once a case's script is used up.
	node.ScriptDefault(&nodetest.Answer{Status: 200, Body: []byte("{}")})
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{7}))
	custody.Enroll(laneAccount, nodetest.LaneEnrollment(nextSequence))
	wire := transport.New(transport.Config{Dialer: node.Dialer(), RootCAs: node.RootCAs(), Wrap: node.WrapTransport})
	t.Cleanup(wire.CloseIdleConnections)
	w := &laneWorld{t: t, ctx: context.Background(), node: node, custody: custody, clock: clock, wire: wire, origin: clock.Now()}
	w.openChannel()
	return w
}

// openChannel is a new NodeSessionTransport over custody's current record (nothing in memory).
func (w *laneWorld) openChannel() {
	check, err := w.custody.Check(w.ctx, laneAccount)
	if err != nil || !check.ReadWrite {
		w.t.Fatalf("check: %+v %v", check, err)
	}
	w.channel = session.NewChannel(w.custody, w.wire, w.clock, laneAccount, check)
}

func (w *laneWorld) lane() *session.Lane {
	nodeID, _ := identity.ParseDeviceID(nodetest.VectorNode)
	lane := session.NewLane(session.Config{NodeID: nodeID, Custody: w.custody, Wire: w.wire, Clock: w.clock})
	w.t.Cleanup(func() { _ = lane.Close() })
	return lane
}

func (w *laneWorld) custodyObservation() any {
	observation, ok := w.custody.Observe(laneAccount)
	if !ok {
		w.t.Fatal("no custody record")
	}
	out := map[string]any{"nextSequence": observation.NextSequence, "pending": nil, "retainedMutation": nil}
	if pending := observation.Pending; pending != nil {
		out["pending"] = map[string]any{"sequence": pending.Sequence, "method": pending.Method, "path": pending.Path, "replayBody": pending.Body != nil}
	}
	if observation.Retained != nil {
		var key any
		if observation.RetainedKey != "" {
			key = observation.RetainedKey
		}
		out["retainedMutation"] = map[string]any{"idempotencyKey": key}
	}
	return out
}

// newArrivals is what reached (or was refused before) the Node since the last step.
func (w *laneWorld) newArrivals(withBody bool) []any {
	arrivals := w.node.Arrivals()
	out := []any{}
	for _, arrival := range arrivals[w.seen:] {
		request := arrival.Method + " " + arrival.Path
		if !arrival.Reached {
			request += " (unreachable)"
		}
		entry := map[string]any{"request": request, "sequence": arrival.Sequence}
		if withBody {
			entry["bodySHA256"] = arrival.BodySHA256
		}
		out = append(out, entry)
	}
	w.seen = len(arrivals)
	return out
}

// drive runs fn while advancing the clock past every timer it waits on (the reconcile poll).
func (w *laneWorld) drive(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	for {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			select {
			case <-done:
				cancel()
			case <-ctx.Done():
			}
		}()
		err := w.clock.WaitForTimers(ctx, 1)
		cancel()
		if err != nil {
			<-done
			return
		}
		w.clock.Advance(session.ReconcilePollInterval)
	}
}

// laneErrorName is the vectors' error name (NodeSessionError, broker.<NodeSessionBrokerError>,
// runtime.<AccountRuntimeError>).
func laneErrorName(err error) string {
	ordered := []struct {
		target error
		name   string
	}{
		{nodeclient.ErrPathNotAllowed, "broker.pathNotAllowed"},
		{nodeclient.ErrNotAdmitted, "broker.notAdmitted"},
		{nodeclient.ErrSessionUnavailable, "broker.unavailable"},
		{nodeclient.ErrLaneInvalidated, "broker.unavailable"},
		{nodeclient.ErrUntrustedResponse, "runtime.untrustedResponse"},
		{nodeclient.ErrTransportFailureAfterDispatch, "transportFailureAfterDispatch"},
		{nodeclient.ErrNodeUnreachable, "nodeUnreachable"},
		{nodeclient.ErrTransportFailure, "transportFailure"},
		{nodeclient.ErrApplicationResultUncertain, "applicationResultUncertain"},
		{nodeclient.ErrAuthenticationRejected, "authenticationRejected"},
		{nodeclient.ErrInvalidValue, "invalidValue"},
	}
	for _, candidate := range ordered {
		if errors.Is(err, candidate.target) {
			return candidate.name
		}
	}
	return "unexpected: " + err.Error()
}

func errorResult(err error) map[string]any { return map[string]any{"error": laneErrorName(err)} }

// laneStep is every op's arguments; each op is checked against its own key list.
type laneStep struct {
	Op             string            `json:"op"`
	Answers        []json.RawMessage `json:"answers"`
	Method         string            `json:"method"`
	Path           string            `json:"path"`
	Body           *string           `json:"body"`
	MutationKey    string            `json:"mutationKey"`
	DeltaAfter     *string           `json:"deltaAfter"`
	DeltaLimit     *uint16           `json:"deltaLimit"`
	DeltaWaitMs    *uint32           `json:"deltaWaitMs"`
	ClientID       string            `json:"clientID"`
	LogicalMailbox string            `json:"logicalMailbox"`
	Epoch          string            `json:"epoch"`
	Key            string            `json:"key"`
	Caller         string            `json:"caller"`
	Ms             int64             `json:"ms"`
	Holder         string            `json:"holder"`
	Variant        string            `json:"variant"`
	AtSeconds      int64             `json:"atSeconds"`
	Answer         string            `json:"answer"`
}

var bodyKeys = []string{"body", "mutationKey", "deltaAfter", "deltaLimit", "deltaWaitMs"}

func with(keys ...[]string) []string {
	var out []string
	for _, group := range keys {
		out = append(out, group...)
	}
	return out
}

var (
	scenarioOps = map[string][]string{
		"script": {"answers"}, "send": with([]string{"method", "path"}, bodyKeys), "stream": with([]string{"method", "path"}, bodyKeys),
		"capture": with([]string{"method", "path"}, bodyKeys), "reconcile": {}, "restart": {}, "bindClient": {"clientID"},
		"setAuthorityEpoch": {"logicalMailbox", "epoch"}, "signMutation": {"logicalMailbox", "key"},
	}
	brokerOps = map[string][]string{"script": {"answers"}, "proxy": with([]string{"caller", "method", "path"}, bodyKeys), "advance": {"ms"}}
	leaseOps  = map[string][]string{"lease": {"holder"}, "release": {"holder"}, "send": {"method", "path"}, "sendHeld": {"method", "path"}, "answerHeld": {}}
	jobOps    = map[string][]string{"submit": {"key", "logicalMailbox", "variant", "atSeconds", "answer"}}
)

// decodeSteps reads a case's setup and steps, refusing an unknown op, argument or setup key.
func decodeSteps(t *testing.T, c contracttest.Case, ops map[string][]string, setupKeys ...string) (map[string]json.RawMessage, []laneStep) {
	t.Helper()
	var input struct {
		Kind  string                     `json:"kind"`
		Setup map[string]json.RawMessage `json:"setup"`
		Steps []map[string]json.RawMessage
	}
	c.DecodeInput(t, &input)
	allowed := map[string]bool{}
	for _, key := range setupKeys {
		allowed[key] = true
	}
	for key := range input.Setup {
		if !allowed[key] {
			t.Fatalf("unknown setup key %q", key)
		}
	}
	steps := make([]laneStep, 0, len(input.Steps))
	for _, raw := range input.Steps {
		var op string
		if err := json.Unmarshal(raw["op"], &op); err != nil {
			t.Fatalf("step without op: %v", raw)
		}
		keys, known := ops[op]
		if !known {
			t.Fatalf("unknown op %q", op)
		}
		permitted := map[string]bool{"op": true}
		for _, key := range keys {
			permitted[key] = true
		}
		for key := range raw {
			if !permitted[key] {
				t.Fatalf("op %s: unknown argument %q", op, key)
			}
		}
		encoded, _ := json.Marshal(raw)
		var step laneStep
		if err := json.Unmarshal(encoded, &step); err != nil {
			t.Fatalf("op %s: %v", op, err)
		}
		steps = append(steps, step)
	}
	return input.Setup, steps
}

func (s laneStep) body() []byte {
	switch {
	case s.MutationKey != "":
		return nodetest.VectorMutationBody(s.MutationKey)
	case s.DeltaAfter != nil:
		limit := uint16(1)
		if s.DeltaLimit != nil {
			limit = *s.DeltaLimit
		}
		var wait uint32
		if s.DeltaWaitMs != nil {
			wait = *s.DeltaWaitMs
		}
		return nodetest.DeltaRequestBody(*s.DeltaAfter, limit, wait)
	case s.Body != nil:
		return []byte(*s.Body)
	}
	return []byte{}
}

func (s laneStep) logical(t *testing.T) identity.LogicalMailboxID {
	switch s.LogicalMailbox {
	case "A":
		return nodetest.AccountA
	case "B":
		return nodetest.AccountB
	case "foreign":
		return nodetest.ForeignAccount
	}
	t.Fatalf("unknown logical mailbox %q", s.LogicalMailbox)
	return identity.LogicalMailboxID{}
}

func (w *laneWorld) script(t *testing.T, answers []json.RawMessage) {
	for _, raw := range answers {
		answer, err := nodetest.ParseAnswer(raw)
		if err != nil {
			t.Fatal(err)
		}
		w.node.Script(answer)
	}
}

// laneScenario drives the Channel (NodeSessionTransport) and its custody, one step at a time.
func laneScenario(t *testing.T, c contracttest.Case) any {
	setup, steps := decodeSteps(t, c, scenarioOps, "nextSequence")
	next := uint64(1)
	if raw, ok := setup["nextSequence"]; ok {
		if err := json.Unmarshal(raw, &next); err != nil {
			t.Fatal(err)
		}
	}
	w := newLaneWorld(t, next)
	trace := []any{}
	for _, step := range steps {
		entry := map[string]any{}
		request := nodeclient.Request{Method: step.Method, Path: step.Path, Body: step.body()}
		switch step.Op {
		case "script":
			w.script(t, step.Answers)
		case "send":
			w.drive(func() {
				response, err := w.channel.Send(w.ctx, request)
				if err != nil {
					entry["result"] = errorResult(err)
					return
				}
				entry["result"] = map[string]any{"status": response.Status}
			})
		case "stream":
			head, body, err := w.channel.OpenStream(w.ctx, request)
			if err != nil {
				entry["result"] = errorResult(err)
				break
			}
			// Custody is read before the body: the sequence is committed when the head arrives.
			entry["custodyBeforeBody"] = w.custodyObservation()
			read, err := io.Copy(io.Discard, body)
			_ = body.Close()
			if err != nil {
				entry["result"] = errorResult(err)
				break
			}
			entry["result"] = map[string]any{"status": head.Status, "bytes": read}
		case "capture":
			request.CaptureDigest = true
			response, err := w.channel.Send(w.ctx, request)
			if err != nil {
				entry["result"] = errorResult(err)
				break
			}
			arrivals := w.node.Arrivals()
			last := sha256.Sum256([]byte(arrivals[len(arrivals)-1].Header))
			entry["result"] = map[string]any{"status": response.Status, "digestIsTheSignedHeader": last == response.SignedRequestDigest}
		case "reconcile":
			w.drive(func() {
				response, err := w.channel.Reconcile(w.ctx)
				switch {
				case err != nil:
					entry["result"] = errorResult(err)
				case response == nil:
					entry["result"] = map[string]any{"status": nil}
				default:
					entry["result"] = map[string]any{"status": response.Status}
				}
			})
		case "restart":
			w.custody = w.custody.Reopen()
			w.openChannel()
		case "bindClient":
			w.custody.SignInAgain(laneAccount, step.ClientID)
			w.openChannel()
		case "setAuthorityEpoch":
			logical := step.logical(t)
			epoch, err := strconv.ParseUint(step.Epoch, 10, 64)
			if err == nil && strconv.FormatUint(epoch, 10) != step.Epoch {
				err = fmt.Errorf("%w: not canonical", nodeclient.ErrUntrustedResponse)
			} else if err != nil {
				err = fmt.Errorf("%w: %v", nodeclient.ErrUntrustedResponse, err)
			}
			if err == nil {
				err = w.channel.SetAuthorityEpoch(logical, epoch)
			}
			if err != nil {
				entry["result"] = errorResult(err)
				break
			}
			installed, ok := w.channel.AuthorityEpoch(logical)
			if !ok {
				entry["result"] = map[string]any{"authorityEpoch": nil}
				break
			}
			entry["result"] = map[string]any{"authorityEpoch": strconv.FormatUint(installed, 10)}
		case "signMutation":
			signed, err := w.channel.SignMutation(w.ctx, step.logical(t), step.Key, []byte(`{"kind":"archive","messageIDs":["msg_a"]}`), activity.OperationActor{})
			if err != nil {
				entry["result"] = errorResult(err)
				break
			}
			var operation struct {
				AuthorityEpoch string `json:"authorityEpoch"`
				TrustEpoch     string `json:"trustEpoch"`
			}
			if err := json.Unmarshal(signed, &operation); err != nil {
				t.Fatal(err)
			}
			entry["result"] = map[string]any{"authorityEpoch": operation.AuthorityEpoch, "trustEpoch": operation.TrustEpoch}
		}
		entry["wire"] = w.newArrivals(true)
		entry["custody"] = w.custodyObservation()
		trace = append(trace, entry)
	}
	return map[string]any{"trace": trace}
}

// laneBroker drives a Lane's proxy (NodeSessionBroker.proxy) and the unreachable pause on the clock.
func laneBroker(t *testing.T, c contracttest.Case) any {
	_, steps := decodeSteps(t, c, brokerOps)
	w := newLaneWorld(t, 1)
	lane := w.lane()
	sess, err := lane.OpenSession(w.ctx, "acc-0", laneAccount)
	if err != nil {
		t.Fatal(err)
	}
	trace := []any{}
	for _, step := range steps {
		entry := map[string]any{}
		switch step.Op {
		case "script":
			w.script(t, step.Answers)
		case "proxy":
			caller := nodeclient.CallerService
			switch step.Caller {
			case "app":
				caller = nodeclient.CallerApp
			case "service":
			default:
				t.Fatalf("unknown caller %q", step.Caller)
			}
			response, err := sess.Proxy(w.ctx, nodeclient.Request{Method: step.Method, Path: step.Path, Body: step.body(), Caller: caller})
			if err != nil {
				entry["result"] = errorResult(err)
			} else {
				entry["result"] = map[string]any{"status": response.Status}
			}
		case "advance":
			w.clock.Advance(time.Duration(step.Ms) * time.Millisecond)
		}
		entry["atMs"] = w.clock.Now().Sub(w.origin).Milliseconds()
		entry["wire"] = w.newArrivals(true)
		entry["custody"] = w.custodyObservation()
		trace = append(trace, entry)
	}
	return map[string]any{"trace": trace}
}

// laneLease drives the custody lease beside a Lane: join and recovery take it from custody directly,
// as their own transports do, and the lane parks while they hold it.
func laneLease(t *testing.T, c contracttest.Case) any {
	_, steps := decodeSteps(t, c, leaseOps)
	w := newLaneWorld(t, 1)
	lane := w.lane()
	sess, err := lane.OpenSession(w.ctx, "acc-0", laneAccount)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		result map[string]any
	}
	leases := map[string]string{}
	var parked []chan outcome
	var held chan outcome
	var gate *nodetest.Gate
	send := func(method, path string) chan outcome {
		done := make(chan outcome, 1)
		go func() {
			response, err := sess.Send(w.ctx, nodeclient.Request{Method: method, Path: path})
			if err != nil {
				done <- outcome{errorResult(err)}
				return
			}
			done <- outcome{map[string]any{"status": response.Status}}
		}()
		return done
	}
	trace := []any{}
	for _, step := range steps {
		entry := map[string]any{}
		switch step.Op {
		case "lease":
			grant, err := w.custody.Lease(w.ctx, laneAccount, nodeclient.LeaseHolder(step.Holder))
			switch {
			case err != nil:
				t.Fatal(err)
			case grant.Granted:
				leases[step.Holder] = grant.ID
				entry["result"] = map[string]any{"leased": true}
			default:
				entry["result"] = map[string]any{"error": "leaseHeld"}
			}
		case "release":
			released, err := w.custody.Release(w.ctx, laneAccount, leases[step.Holder])
			if err != nil {
				t.Fatal(err)
			}
			delete(leases, step.Holder)
			lane.Resume()
			resumed := []any{}
			for _, done := range parked {
				resumed = append(resumed, waitOutcome(t, done).result)
			}
			parked = nil
			entry["result"] = map[string]any{"released": released, "resumed": resumed}
		case "send":
			done := send(step.Method, step.Path)
			if result, ok := settleOrPark(t, lane, done); ok {
				entry["result"] = result.result
			} else {
				parked = append(parked, done)
				entry["result"] = map[string]any{"parked": true}
			}
		case "sendHeld":
			gate = w.node.Hold(step.Path)
			held = send(step.Method, step.Path)
			select {
			case <-gate.Arrived():
			case <-time.After(10 * time.Second):
				t.Fatal("the held request never reached the Node")
			}
			entry["result"] = map[string]any{"inFlight": true}
		case "answerHeld":
			if gate == nil {
				t.Fatal("answerHeld without sendHeld")
			}
			gate.Release()
			entry["result"] = waitOutcome(t, held).result
			gate, held = nil, nil
		}
		entry["wire"] = w.newArrivals(false)
		entry["parked"] = lane.Parked()
		trace = append(trace, entry)
	}
	return map[string]any{"trace": trace}
}

func waitOutcome[T any](t *testing.T, done chan T) T {
	t.Helper()
	select {
	case value := <-done:
		return value
	case <-time.After(10 * time.Second):
		t.Fatal("the request never finished")
	}
	var zero T
	return zero
}

// settleOrPark waits until the request finished (ok) or the lane parked it.
func settleOrPark[T any](t *testing.T, lane *session.Lane, done chan T) (T, bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case value := <-done:
			return value, true
		default:
		}
		if lane.Parked() {
			var zero T
			return zero, false
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the request neither finished nor parked")
	var zero T
	return zero, false
}

// laneJobWindow drives the lane's scheduled-job window as SubmitScheduledJobOperation will (P6-r2):
// reuse the retained bytes or sign anew and retain them; any answer but a lost one clears the key.
func laneJobWindow(t *testing.T, c contracttest.Case) any {
	_, steps := decodeSteps(t, c, jobOps)
	var window session.JobWindow
	origin := nodetest.Epoch
	signatures := 0
	trace := []any{}
	for _, step := range steps {
		now := origin.Add(time.Duration(step.AtSeconds) * time.Second)
		variant := []byte(`{"kind":"` + step.Variant + `"}`)
		switch step.Variant {
		case "schedule", "cancel":
		default:
			t.Fatalf("unknown variant %q", step.Variant)
		}
		_ = step.logical(t)
		signed := "reused"
		if _, ok := window.Lookup(step.Key, step.LogicalMailbox, variant, now); !ok {
			signatures++
			signed = "new"
			window.Retain(step.Key, step.LogicalMailbox, variant, []byte("operation-"+strconv.Itoa(signatures)), now)
		}
		switch step.Answer {
		case "lost":
		case "applied", "conflicted", "refused", "paused":
			window.Clear(step.Key)
		default:
			t.Fatalf("unknown answer %q", step.Answer)
		}
		trace = append(trace, map[string]any{"signed": signed})
	}
	return map[string]any{"trace": trace}
}
