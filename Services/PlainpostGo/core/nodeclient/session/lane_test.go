package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/transport"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const testAccount = "11111111-1111-4111-8111-111111111111"

// harness is a Lane to a nodetest Node over nodetest custody, on a manual clock.
type harness struct {
	t       *testing.T
	ctx     context.Context
	clock   *nodetest.Clock
	node    *nodetest.Node
	custody *nodetest.Custody
	lane    *Lane
	session *Session
}

type harnessOptions struct {
	verify    bool // the Node checks every signed request as sessionauth's middleware does
	scripted  bool // the Node answers 200 {} once its script is used up
	nextStart uint64
}

func newHarness(t *testing.T, options harnessOptions) *harness {
	t.Helper()
	clock := nodetest.NewClock(time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC))
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.NewKey())
	next := options.nextStart
	if next == 0 {
		next = 1
	}
	custody.Enroll(testAccount, nodetest.LaneEnrollment(next))
	config := nodetest.Config{Clock: clock}
	if options.verify {
		config.Verify = custody.Verification(testAccount)
	}
	node := nodetest.New(t, config)
	if options.scripted {
		node.ScriptDefault(&nodetest.Answer{Status: 200, Body: []byte("{}")})
	}
	wire := transport.New(transport.Config{Dialer: node.Dialer(), RootCAs: node.RootCAs(), Wrap: node.WrapTransport})
	nodeID, _ := identity.ParseDeviceID(nodetest.VectorNode)
	lane := NewLane(Config{NodeID: nodeID, Custody: custody, Wire: wire, Clock: clock})
	t.Cleanup(func() { _ = lane.Close() })
	h := &harness{t: t, ctx: context.Background(), clock: clock, node: node, custody: custody, lane: lane}
	h.session = h.open()
	return h
}

func (h *harness) open() *Session {
	h.t.Helper()
	session, err := h.lane.OpenSession(h.ctx, "acc-0", testAccount)
	if err != nil {
		h.t.Fatal(err)
	}
	return session
}

func (h *harness) observe() nodetest.Observation {
	observation, _ := h.custody.Observe(testAccount)
	return observation
}

// async runs a request and hands its outcome back.
type outcome struct {
	response nodeclient.Response
	err      error
}

func (h *harness) async(session *Session, request nodeclient.Request) chan outcome {
	done := make(chan outcome, 1)
	go func() {
		response, err := session.Send(h.ctx, request)
		done <- outcome{response, err}
	}()
	return done
}

func wait(t *testing.T, done chan outcome) outcome {
	t.Helper()
	select {
	case value := <-done:
		return value
	case <-time.After(15 * time.Second):
		t.Fatal("the request never finished")
	}
	return outcome{}
}

func pending(done chan outcome) bool {
	select {
	case value := <-done:
		done <- value
		return false
	case <-time.After(20 * time.Millisecond):
		return true
	}
}

// waitForWaiters blocks until n requests wait for the lane.
func (h *harness) waitForWaiters(n int) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		h.lane.mu.Lock()
		count := len(h.lane.waiters)
		h.lane.mu.Unlock()
		if count >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	h.t.Fatalf("never %d waiters", n)
}

func (h *harness) waitForTimers(n int) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.clock.WaitForTimers(ctx, n); err != nil {
		h.t.Fatalf("never %d timers", n)
	}
}

func requestsNamed(node *nodetest.Node) []string {
	var out []string
	for _, arrival := range node.Arrivals() {
		out = append(out, arrival.Method+" "+arrival.Path)
	}
	return out
}

// The long-poll yield (lane-v1 laneTiming longPollYieldGraceMs): a held delta read keeps the lane for
// exactly LongPollYieldGrace after it took it while another request waits, then is cancelled and the
// waiting request goes; the cancelled read's reservation is settled by that request's reconcile.
func TestLongPollYieldsAfterTheGrace(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	gate := h.node.Hold("/v1/mail/deltas")
	poll := h.async(h.session, nodeclient.Request{Method: "POST", Path: "/v1/mail/deltas", Body: nodetest.DeltaRequestBody("c1", 1, 25000), LongPoll: 25 * time.Second})
	<-gate.Arrived()
	status := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/status"})
	h.waitForWaiters(1)
	h.waitForTimers(1) // the yield timer
	// Pinned as behaviour, not by the constant: 1 s (lane-v1 laneTiming longPollYieldGraceMs).
	h.clock.Advance(999 * time.Millisecond)
	if !pending(poll) || !pending(status) {
		t.Fatal("the long-poll gave the lane up before the grace")
	}
	h.clock.Advance(time.Millisecond)
	got := wait(t, poll)
	if !errors.Is(got.err, nodeclient.ErrYielded) || !errors.Is(got.err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("long-poll: %v", got.err)
	}
	if got := wait(t, status); got.err != nil || got.response.Status != 200 {
		t.Fatalf("status: %+v", got)
	}
	// The yielded read was replayed (settled) before the waiting request reserved its own sequence.
	if requests := requestsNamed(h.node); strings.Join(requests, ",") != "POST /v1/mail/deltas,POST /v1/mail/deltas,GET /v1/status" {
		t.Fatalf("requests %v", requests)
	}
	if observation := h.observe(); observation.NextSequence != 3 || observation.Pending != nil {
		t.Fatalf("custody %+v", observation)
	}
}

// A request that comes after the grace already ran out cancels the long-poll at once.
func TestLongPollPastTheGraceYieldsAtOnce(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	gate := h.node.Hold("/v1/mail/deltas")
	poll := h.async(h.session, nodeclient.Request{Method: "POST", Path: "/v1/mail/deltas", Body: nodetest.DeltaRequestBody("c1", 1, 25000)})
	<-gate.Arrived()
	h.clock.Advance(2 * LongPollYieldGrace)
	status := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/status"})
	if got := wait(t, poll); !errors.Is(got.err, nodeclient.ErrYielded) {
		t.Fatalf("long-poll: %v", got.err)
	}
	if got := wait(t, status); got.err != nil {
		t.Fatal(got.err)
	}
}

// A long-poll alone keeps the lane for its whole wait: nothing asks it to yield.
func TestLongPollWithNobodyWaitingIsNotCancelled(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	gate := h.node.Hold("/v1/mail/deltas")
	poll := h.async(h.session, nodeclient.Request{Method: "POST", Path: "/v1/mail/deltas", Body: nodetest.DeltaRequestBody("c1", 1, 25000)})
	<-gate.Arrived()
	h.clock.Advance(10 * LongPollYieldGrace)
	if !pending(poll) {
		t.Fatal("the long-poll ended without a waiter")
	}
	gate.Release()
	if got := wait(t, poll); got.err != nil || got.response.Status != 200 {
		t.Fatalf("%+v", got)
	}
}

// The urgent follow-up hold (lane-v1 laneTiming urgentFollowUpHoldMs): after an urgent request with only
// normal ones waiting, the lane waits UrgentFollowUpHold for the urgent pass's next request; one that
// comes in time goes first, and without one the normal waiter goes exactly at the end of the hold.
func TestUrgentFollowUpHold(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	gate := h.node.Hold("/v1/status")
	first := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/status"})
	<-gate.Arrived()
	normal := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/capabilities"})
	h.waitForWaiters(1)
	urgent := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/mail/accounts", Priority: nodeclient.PriorityUrgent})
	h.waitForWaiters(2)
	gate.Release()
	if got := wait(t, first); got.err != nil {
		t.Fatal(got.err)
	}
	if got := wait(t, urgent); got.err != nil {
		t.Fatal(got.err)
	}
	// Held for the urgent pass: the normal waiter doesn't go yet.
	h.waitForTimers(1)
	if !pending(normal) {
		t.Fatal("the normal waiter went during the urgent hold")
	}
	// The pass's next request takes the held lane ahead of it.
	followUp := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/mail/capabilities", Priority: nodeclient.PriorityUrgent})
	if got := wait(t, followUp); got.err != nil {
		t.Fatal(got.err)
	}
	h.waitForTimers(1)
	// Pinned as behaviour, not by the constant: 50 ms (lane-v1 laneTiming urgentFollowUpHoldMs).
	h.clock.Advance(49 * time.Millisecond)
	if !pending(normal) {
		t.Fatal("the normal waiter went before the hold ended")
	}
	h.clock.Advance(time.Millisecond)
	if got := wait(t, normal); got.err != nil {
		t.Fatal(got.err)
	}
	want := "GET /v1/status,GET /v1/mail/accounts,GET /v1/mail/capabilities,GET /v1/capabilities"
	if requests := strings.Join(requestsNamed(h.node), ","); requests != want {
		t.Fatalf("order %s", requests)
	}
}

// Urgent requests go ahead of normal ones, in their own arrival order.
func TestUrgentRequestsGoFirstInArrivalOrder(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	gate := h.node.Hold("/v1/status")
	first := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/status"})
	<-gate.Arrived()
	var dones []chan outcome
	for index, request := range []nodeclient.Request{
		{Method: "GET", Path: "/v1/capabilities"},
		{Method: "GET", Path: "/v1/mail/accounts", Priority: nodeclient.PriorityUrgent},
		{Method: "GET", Path: "/v1/mail/capabilities"},
		{Method: "GET", Path: "/v1/mailboxes/assignments", Priority: nodeclient.PriorityUrgent},
	} {
		dones = append(dones, h.async(h.session, request))
		h.waitForWaiters(index + 1)
	}
	gate.Release()
	wait(t, first)
	// Both urgent ones go; after the last the lane holds for a follow-up, which lapses.
	for _, done := range []chan outcome{dones[1], dones[3]} {
		if got := wait(t, done); got.err != nil {
			t.Fatal(got.err)
		}
		done <- outcome{}
	}
	h.waitForTimers(1)
	h.clock.Advance(UrgentFollowUpHold)
	for _, done := range dones {
		if got := wait(t, done); got.err != nil {
			t.Fatal(got.err)
		}
	}
	want := "GET /v1/status,GET /v1/mail/accounts,GET /v1/mailboxes/assignments,GET /v1/capabilities,GET /v1/mail/capabilities"
	if requests := strings.Join(requestsNamed(h.node), ","); requests != want {
		t.Fatalf("order %s", requests)
	}
}

func TestInvalidateFailsHandedOutSessions(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	h.lane.Invalidate()
	if _, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrLaneInvalidated) {
		t.Fatalf("stale session: %v", err)
	}
	if got, err := h.open().Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); err != nil || got.Status != 200 {
		t.Fatalf("new session: %v", err)
	}
}

// A changed custody binding (another trust epoch) invalidates the lane: the session fails closed.
func TestChangedBindingInvalidatesTheLane(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	before := h.lane.Generation()
	enrollment := nodetest.LaneEnrollment(1)
	enrollment.TrustEpoch = 2
	h.custody.Enroll(testAccount, enrollment)
	if _, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrSessionUnavailable) {
		t.Fatalf("send: %v", err)
	}
	if h.lane.Generation() == before {
		t.Fatal("the lane wasn't invalidated")
	}
	if len(h.node.Arrivals()) != 0 {
		t.Fatal("a request went on a stale binding")
	}
}

// A rejected signature invalidates the lane (the Node moved to another epoch or forgot the device).
func TestAuthenticationRejectionInvalidates(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	h.node.Script(nodetest.Answer{Status: 401, SessionProblem: "node-auth-rejected"})
	if _, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrAuthenticationRejected) {
		t.Fatalf("send: %v", err)
	}
	if _, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrLaneInvalidated) {
		t.Fatalf("after: %v", err)
	}
}

func TestAppTrafficOutsideTheAllowListNeverReachesCustody(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	calls := len(h.custody.Calls())
	_, err := h.session.Proxy(h.ctx, nodeclient.Request{Method: "POST", Path: "/v1/mutations", Body: nodetest.VectorMutationBody("k"), Caller: nodeclient.CallerApp})
	if !errors.Is(err, nodeclient.ErrPathNotAllowed) {
		t.Fatalf("proxy: %v", err)
	}
	if len(h.custody.Calls()) != calls || len(h.node.Arrivals()) != 0 {
		t.Fatal("a refused app request touched custody or the wire")
	}
}

func TestBusyWhileASlotRuns(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	gate := h.node.Hold("/v1/status")
	done := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/status"})
	<-gate.Arrived()
	if !h.lane.Busy() {
		t.Fatal("not busy with a request on the wire")
	}
	gate.Release()
	wait(t, done)
	if h.lane.Busy() {
		t.Fatal("busy after the request")
	}
}

// Close fails requests waiting for the lane.
func TestCloseFailsWaiters(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	gate := h.node.Hold("/v1/status")
	first := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/status"})
	<-gate.Arrived()
	waiter := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/capabilities"})
	h.waitForWaiters(1)
	_ = h.lane.Close()
	if got := wait(t, waiter); !errors.Is(got.err, nodeclient.ErrLaneInvalidated) {
		t.Fatalf("waiter: %v", got.err)
	}
	gate.Release()
	wait(t, first)
}

// A 50 MiB attachment streams through the lane to a file, its sequence committed when the head arrived.
func TestFiftyMiBStreamThroughTheLane(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	payload := bytes.Repeat([]byte{0x5a}, transport.MaxAttachmentBytes)
	h.node.Script(nodetest.Answer{Status: 200, Body: payload})
	file, err := os.Create(filepath.Join(t.TempDir(), "attachment"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	head, err := h.session.Stream(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/mail/attachments/A/att1"}, file)
	if err != nil || head.Status != 200 || head.Bytes != int64(len(payload)) {
		t.Fatalf("stream %+v %v", head, err)
	}
	if info, _ := file.Stat(); info.Size() != int64(len(payload)) {
		t.Fatalf("file %d bytes", info.Size())
	}
	if observation := h.observe(); observation.NextSequence != 2 || observation.Pending != nil {
		t.Fatalf("custody %+v", observation)
	}
}

// The lane gives its custody lease back after every slot, also when the request failed.
func TestLaneLeaseIsReleasedAfterEachSlot(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	h.node.Script(nodetest.Answer{Fail: nodetest.FailAfterDispatch})
	if _, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("send: %v", err)
	}
	grant, err := h.custody.Lease(h.ctx, testAccount, nodeclient.LeaseRecovery)
	if err != nil || !grant.Granted {
		t.Fatalf("recovery's lease after a failed slot: %+v %v", grant, err)
	}
}

// A parked lane also asks again on its own, LeaseRetry later, without Resume.
func TestParkedLaneRetriesTheLease(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	grant, _ := h.custody.Lease(h.ctx, testAccount, nodeclient.LeaseJoin)
	done := h.async(h.session, nodeclient.Request{Method: "GET", Path: "/v1/status"})
	h.waitForTimers(1)
	if !h.lane.Parked() {
		t.Fatal("not parked")
	}
	_, _ = h.custody.Release(h.ctx, testAccount, grant.ID)
	h.clock.Advance(LeaseRetry)
	if got := wait(t, done); got.err != nil || got.response.Status != 200 {
		t.Fatalf("%+v", got)
	}
}

// node-session-v1 through the lane, against a Node that verifies every signed request as sessionauth's
// middleware does: the acceptance corpus's lane-controlled fields (method, path, body) and the middleware
// dispositions. Custody-owned fields (account, sequence, audience, issuedAt) and the activation and
// endpoint cases are protocol/nodesession's own reader's.
func TestVectorNodeSessionThroughTheLane(t *testing.T) {
	root := protocolDir(t)
	t.Run("acceptance", func(t *testing.T) {
		var corpus struct {
			RequestCases []struct {
				Name, Field, Value string
				Accepted           bool
			}
			BodyCases []struct {
				Name, Unit string
				Repeat     int
				Accepted   bool
			}
		}
		readJSON(t, filepath.Join(root, "node-session-v1", "fixtures", "acceptance-v1.json"), &corpus)
		ran := 0
		for _, c := range corpus.RequestCases {
			if c.Field != "method" && c.Field != "path" {
				continue
			}
			ran++
			t.Run(c.Name, func(t *testing.T) {
				h := newHarness(t, harnessOptions{verify: true, scripted: true})
				request := nodeclient.Request{Method: "GET", Path: "/v1/status"}
				if c.Field == "method" {
					request.Method = c.Value
				} else {
					request.Path = c.Value
				}
				h.assertAccepted(request, c.Accepted)
			})
		}
		for _, c := range corpus.BodyCases {
			ran++
			t.Run(c.Name, func(t *testing.T) {
				h := newHarness(t, harnessOptions{verify: true, scripted: true})
				h.assertAccepted(nodeclient.Request{Method: "POST", Path: "/v1/search", Body: []byte(strings.Repeat(c.Unit, c.Repeat))}, c.Accepted)
			})
		}
		if ran == 0 {
			t.Fatal("no lane-controlled acceptance case")
		}
	})
	t.Run("middleware-disposition", func(t *testing.T) {
		var corpus struct {
			ClosedPreConsumption []struct {
				Name, Type string
				Status     int
			}
			SequenceRejectedLastSequenceHeader     string
			ExactConsumed, PreConsumptionUncertain struct {
				Type   string
				Status int
			}
			PostDispatchExamples []struct {
				Name   string
				Status int
			}
			PreAdmission []struct {
				Name, Type string
				Status     int
			}
		}
		readJSON(t, filepath.Join(root, "node-session-v1", "fixtures", "middleware-disposition-v1.json"), &corpus)
		if corpus.SequenceRejectedLastSequenceHeader != lastSequenceHeader {
			t.Fatalf("last-sequence header %q", corpus.SequenceRejectedLastSequenceHeader)
		}
		category := func(kind string) string { return strings.TrimPrefix(kind, "urn:plainpost:") }
		for _, c := range corpus.ClosedPreConsumption {
			t.Run(c.Name, func(t *testing.T) {
				h := newHarness(t, harnessOptions{verify: true, scripted: true, nextStart: 9})
				answer := nodetest.Answer{Status: c.Status, SessionProblem: category(c.Type)}
				want := map[string]error{"node-auth-rejected": nodeclient.ErrAuthenticationRejected, "node-request-too-large": nodeclient.ErrInvalidValue}[category(c.Type)]
				if category(c.Type) == "node-sequence-rejected" {
					// Behind the Node: rolled back, moved past its last sequence and sent once more.
					answer.LastSequence = 20
				}
				h.node.Script(answer)
				response, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"})
				observation := h.observe()
				switch {
				case want != nil:
					if !errors.Is(err, want) || observation.NextSequence != 9 || observation.Pending != nil {
						t.Fatalf("%v, custody %+v", err, observation)
					}
				default:
					if err != nil || response.Status != 200 || observation.NextSequence != 22 {
						t.Fatalf("%v %d, custody %+v", err, response.Status, observation)
					}
				}
			})
		}
		t.Run("exact-consumed", func(t *testing.T) {
			h := newHarness(t, harnessOptions{verify: true, scripted: true})
			h.node.Script(nodetest.Answer{Status: corpus.ExactConsumed.Status, SessionProblem: category(corpus.ExactConsumed.Type)})
			// A consumed read is committed and asked once more on the next sequence.
			response, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"})
			if err != nil || response.Status != 200 || h.observe().NextSequence != 3 {
				t.Fatalf("%v, custody %+v", err, h.observe())
			}
		})
		uncertain := []struct {
			name   string
			answer nodetest.Answer
		}{{"pre-consumption-uncertain", nodetest.Answer{Status: corpus.PreConsumptionUncertain.Status, SessionProblem: category(corpus.PreConsumptionUncertain.Type)}}}
		for _, c := range corpus.PreAdmission {
			if c.Type != "about:blank" {
				t.Fatalf("pre-admission %s: type %s", c.Name, c.Type)
			}
			uncertain = append(uncertain, struct {
				name   string
				answer nodetest.Answer
			}{c.Name, nodetest.Answer{Status: c.Status, SessionProblem: "about-blank"}})
		}
		for _, c := range uncertain {
			t.Run(c.name, func(t *testing.T) {
				h := newHarness(t, harnessOptions{verify: true, scripted: true})
				h.node.Script(c.answer)
				// Never reached the application: the reservation is kept and the same request goes again.
				if _, err := h.session.channel.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrTransportFailure) {
					t.Fatalf("send: %v", err)
				}
				if observation := h.observe(); observation.NextSequence != 1 || observation.Pending == nil {
					t.Fatalf("custody %+v", observation)
				}
				if response, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); err != nil || response.Status != 200 {
					t.Fatalf("again: %v", err)
				}
				if arrivals := h.node.Arrivals(); len(arrivals) < 2 || arrivals[0].Sequence != "1" || arrivals[1].Sequence != "1" {
					t.Fatalf("arrivals %+v", arrivals)
				}
			})
		}
		for _, c := range corpus.PostDispatchExamples {
			t.Run(c.Name, func(t *testing.T) {
				h := newHarness(t, harnessOptions{verify: true, scripted: true})
				h.node.Script(nodetest.Answer{Status: c.Status, Body: []byte(`{"category":"x","kind":"node-sync.problem.v1"}`)})
				// An application answer of any status consumed the sequence.
				response, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"})
				if err != nil || response.Status != c.Status || h.observe().NextSequence != 2 {
					t.Fatalf("%v %d, custody %+v", err, response.Status, h.observe())
				}
			})
		}
	})
}

// assertAccepted sends request through the lane: an accepted one reaches the verifying Node and is
// answered; a refused one is refused before anything is reserved or sent.
func (h *harness) assertAccepted(request nodeclient.Request, accepted bool) {
	h.t.Helper()
	response, err := h.session.Send(h.ctx, request)
	arrivals := h.node.Arrivals()
	if accepted {
		if err != nil || response.Status != 200 || len(arrivals) != 1 || arrivals[0].Path != request.Path {
			h.t.Fatalf("accepted: %v %d %+v", err, response.Status, arrivals)
		}
		return
	}
	if !errors.Is(err, nodeclient.ErrInvalidValue) || len(arrivals) != 0 {
		h.t.Fatalf("refused: %v %+v", err, arrivals)
	}
	if observation := h.observe(); observation.NextSequence != 1 || observation.Pending != nil {
		h.t.Fatalf("refused but reserved: %+v", observation)
	}
}

func protocolDir(t *testing.T) string {
	t.Helper()
	dir, _ := os.Getwd()
	for {
		// Look for a vector family, not the bare name: on a case-insensitive file system (macOS) the Go module's
		// own protocol/ package would answer for "Protocol".
		candidate := filepath.Join(dir, "Protocol")
		if info, err := os.Stat(filepath.Join(candidate, "node-session-v1")); err == nil && info.IsDir() {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no Protocol directory above the test")
		}
		dir = parent
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkLaneSignedStatus is N3 (information on Linux; the gate counts on the Mac): one signed GET
// /v1/status through the lane per op, sequentially, over loopback HTTPS with HTTP/2 to nodetest, with
// nodetest's in-process custody (check, lease, pending, prepare with a P-256 signature, settle, release).
// It reports the p50 and p95 per request.
func BenchmarkLaneSignedStatus(b *testing.B) {
	clock := nodetest.NewClock(time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC))
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.NewKey())
	custody.Enroll(testAccount, nodetest.LaneEnrollment(1))
	node := nodetest.New(b, nodetest.Config{Clock: clock})
	node.ScriptDefault(&nodetest.Answer{Status: 200, Body: []byte("{}")})
	wire := transport.New(transport.Config{Dialer: node.Dialer(), RootCAs: node.RootCAs()})
	nodeID, _ := identity.ParseDeviceID(nodetest.VectorNode)
	lane := NewLane(Config{NodeID: nodeID, Custody: custody, Wire: wire, Clock: clock})
	defer lane.Close()
	session, err := lane.OpenSession(context.Background(), "acc-0", testAccount)
	if err != nil {
		b.Fatal(err)
	}
	request := nodeclient.Request{Method: "GET", Path: "/v1/status"}
	if _, err := session.Send(context.Background(), request); err != nil {
		b.Fatal(err)
	}
	durations := make([]time.Duration, 0, b.N)
	b.ResetTimer()
	for range b.N {
		started := time.Now()
		if _, err := session.Send(context.Background(), request); err != nil {
			b.Fatal(err)
		}
		durations = append(durations, time.Since(started))
	}
	b.StopTimer()
	slices.Sort(durations)
	b.ReportMetric(float64(durations[len(durations)/2].Microseconds()), "p50-µs")
	b.ReportMetric(float64(durations[len(durations)*95/100].Microseconds()), "p95-µs")
}

// recordedActivity is a Config.Activity that notes each call and whether the lane was busy then.
type recordedActivity struct {
	lane   **Lane
	events chan string
}

func (a recordedActivity) Acquired() {
	a.events <- "acquired busy=" + strconv.FormatBool((*a.lane).Busy()) + " occupied=" + strconv.FormatBool(a.occupied())
}
func (a recordedActivity) Released() {
	a.events <- "released occupied=" + strconv.FormatBool(a.occupied())
}
func (a recordedActivity) Response(status int) {
	a.events <- "response " + strconv.Itoa(status) + " occupied=" + strconv.FormatBool(a.occupied())
}
func (a recordedActivity) occupied() bool {
	l := *a.lane
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.occupied
}

func drain(events chan string) []string {
	var out []string
	for {
		select {
		case event := <-events:
			out = append(out, event)
		default:
			return out
		}
	}
}

// The lane records its activity inside the slot (P6-fb follow-up: BrokerLane.run and serializedSend):
// Acquired and Released while it holds the lane, Response only for an answer it returns.
func TestActivityIsRecordedInsideTheLane(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	events := make(chan string, 16)
	h.lane.config.Activity = recordedActivity{lane: &h.lane, events: events}
	if _, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"acquired busy=false occupied=true", "response 200 occupied=true", "released occupied=true"}
	if got := drain(events); !slices.Equal(got, want) {
		t.Fatalf("send: %q, want %q", got, want)
	}
	h.node.Script(nodetest.Answer{Fail: nodetest.FailAfterDispatch})
	if _, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("send: %v", err)
	}
	want = []string{"acquired busy=false occupied=true", "released occupied=true"}
	if got := drain(events); !slices.Equal(got, want) {
		t.Fatalf("lost answer: %q, want %q", got, want)
	}
	file, err := os.Create(filepath.Join(t.TempDir(), "attachment"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	h.node.Script(nodetest.Answer{Status: 200, Body: []byte("bytes")})
	if _, err := h.session.Stream(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/mail/attachments/A/att1"}, file); err != nil {
		t.Fatal(err)
	}
	want = []string{"acquired busy=false occupied=true", "response 200 occupied=true", "released occupied=true"}
	if got := drain(events); !slices.Equal(got, want) {
		t.Fatalf("stream: %q, want %q", got, want)
	}
}

// A proxy request that captures its digest is never replayed in its own slot (Swift's
// sendCapturingSignedRequest): a replay is signed again, so it could only come back without the digest
// the Node answered. The lost answer is the caller's error; custody keeps the request for reconcile.
func TestCapturingProxyIsNotReplayed(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	h.node.Script(nodetest.Answer{Fail: nodetest.FailAfterDispatch})
	response, err := h.session.Proxy(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status", Caller: nodeclient.CallerService, CaptureDigest: true})
	if !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("proxy: %+v %v", response, err)
	}
	if arrivals := len(h.node.Arrivals()); arrivals != 1 {
		t.Fatalf("%d arrivals, want 1 (no replay)", arrivals)
	}
	if observation := h.observe(); observation.Pending == nil {
		t.Fatalf("custody %+v: the lost request should stay pending", observation)
	}
	// Without the capture the same loss is replayed at once and answered.
	h2 := newHarness(t, harnessOptions{scripted: true})
	h2.node.Script(nodetest.Answer{Fail: nodetest.FailAfterDispatch})
	if response, err := h2.session.Proxy(h2.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status", Caller: nodeclient.CallerService}); err != nil || response.Status != 200 {
		t.Fatalf("uncaptured proxy: %+v %v", response, err)
	}
}

// lateLeaseCustody grants the lane's lease, but its answer arrives after the caller gave up (the core's host request
// returns at once when its context ends; the host still grants): the grant is lost unless the lane asked on a context
// that doesn't end.
type lateLeaseCustody struct {
	*nodetest.Custody
	cancel context.CancelFunc
}

func (c *lateLeaseCustody) Lease(ctx context.Context, account string, holder nodeclient.LeaseHolder) (nodeclient.LeaseGrant, error) {
	grant, err := c.Custody.Lease(ctx, account, holder)
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	if ctx.Err() != nil {
		return nodeclient.LeaseGrant{}, ctx.Err()
	}
	return grant, err
}

// A request cancelled while custody grants its lease (the Node client stopping mid-request) gives the lease back: a
// lease left held would park every later request on the lane until the core stops (custody's leases have no expiry).
func TestACancelledLeaseAskGivesTheGrantBack(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	ctx, cancel := context.WithCancel(context.Background())
	custody := &lateLeaseCustody{Custody: h.custody, cancel: cancel}
	nodeID, _ := identity.ParseDeviceID(nodetest.VectorNode)
	wire := transport.New(transport.Config{Dialer: h.node.Dialer(), RootCAs: h.node.RootCAs(), Wrap: h.node.WrapTransport})
	lane := NewLane(Config{NodeID: nodeID, Custody: custody, Wire: wire, Clock: h.clock})
	t.Cleanup(func() { _ = lane.Close() })
	session, err := lane.OpenSession(context.Background(), "acc-0", testAccount)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Send(ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("send = %v, want the cancellation", err)
	}
	grant, err := h.custody.Lease(context.Background(), testAccount, nodeclient.LeaseJoin)
	if err != nil || !grant.Granted {
		t.Fatalf("the lane's lease is still held after its request was cancelled: %+v %v", grant, err)
	}
}

// Config.Answered sees every answer a slot returns with its request (P6-h2 review: the host's trust watch, the
// Swift session's response observer), the Node's refusals included, and nothing for a lost answer.
func TestAnsweredSeesEachReturnedAnswerWithItsRequest(t *testing.T) {
	h := newHarness(t, harnessOptions{scripted: true})
	type seen struct {
		method, path string
		status       int
		body         string
	}
	var mu sync.Mutex
	var answers []seen
	h.lane.config.Answered = func(request nodeclient.Request, response nodeclient.Response) {
		mu.Lock()
		defer mu.Unlock()
		answers = append(answers, seen{request.Method, request.Path, response.Status, string(response.Body)})
	}
	h.node.Script(nodetest.Answer{Status: 403, Body: []byte(`{"kind":"node.trust-problem.v1","code":"device-removed"}`)})
	if response, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); err != nil || response.Status != 403 {
		t.Fatalf("send: %+v %v", response, err)
	}
	h.node.Script(nodetest.Answer{Fail: nodetest.FailAfterDispatch})
	_, _ = h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"})
	if response, err := h.session.Proxy(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status", Caller: nodeclient.CallerService}); err != nil || response.Status != 200 {
		t.Fatalf("proxy: %+v %v", response, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(answers) != 2 || answers[0].status != 403 || answers[0].path != "/v1/status" || answers[0].method != "GET" ||
		!strings.Contains(answers[0].body, "device-removed") || answers[1].status != 200 {
		t.Fatalf("answers %+v, want the 403 and the proxy's 200 (none for the lost answer)", answers)
	}
}
