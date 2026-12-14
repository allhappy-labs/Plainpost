package nodetest

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
)

func TestLaneCommitsSettlesAndFastForwards(t *testing.T) {
	h := newHarness(t, 1)
	if got := h.send(http.MethodGet, "/v1/status", nil); got.Status != 200 {
		t.Fatalf("status %d", got.Status)
	}
	// The Node is ahead: the lane fast-forwards past its last sequence and goes once more.
	h.node.Script(Answer{Status: 409, SessionProblem: "node-sequence-rejected", LastSequence: 20})
	if got := h.send(http.MethodGet, "/v1/status", nil); got.Status != 200 {
		t.Fatalf("after fast-forward %d", got.Status)
	}
	arrivals := h.node.Arrivals()
	if len(arrivals) != 3 || arrivals[1].Sequence != "2" || arrivals[2].Sequence != "21" {
		t.Fatalf("arrivals %+v", arrivals)
	}
	if state := h.custodyState(); state.NextSequence != 22 {
		t.Fatalf("custody %+v", state)
	}
	// Captured digest.
	response, err := h.session.Send(context.Background(), nodeclient.Request{Method: http.MethodGet, Path: "/v1/status", CaptureDigest: true})
	if err != nil || response.SignedRequestDigest == ([32]byte{}) {
		t.Fatalf("capture %v", err)
	}
	// lane-v1 digestIsTheSignedHeader: SHA-256 of the signed header as sent, not the transcript digest.
	if got := sha256.Sum256([]byte(h.node.Arrivals()[3].Header)); got != response.SignedRequestDigest {
		t.Fatal("the captured digest isn't the signed header's")
	}
}

func TestLaneUnreachableRollsBackAndAuthRejectionFails(t *testing.T) {
	h := newHarness(t, 4)
	h.node.SetHealthy(false)
	_, err := h.session.Send(context.Background(), nodeclient.Request{Method: http.MethodGet, Path: "/v1/status"})
	if !errors.Is(err, nodeclient.ErrNodeUnreachable) {
		t.Fatalf("unhealthy: %v", err)
	}
	if requests := h.node.Requests(); len(requests) != 1 || requests[0] != "GET /v1/status (unreachable)" {
		t.Fatalf("requests %v", requests)
	}
	if state := h.custodyState(); state.NextSequence != 4 || state.Pending != nil {
		t.Fatalf("custody after unreachable %+v", state)
	}
	h.node.SetHealthy(true)
	h.node.FailBeforeDispatch("/v1/search", 1)
	if _, err := h.session.Send(context.Background(), nodeclient.Request{Method: http.MethodPost, Path: "/v1/search", Body: []byte("{}")}); !errors.Is(err, nodeclient.ErrNodeUnreachable) {
		t.Fatalf("before dispatch: %v", err)
	}
	h.node.Script(Answer{Status: 401, SessionProblem: "node-auth-rejected"})
	if _, err := h.session.Send(context.Background(), nodeclient.Request{Method: http.MethodGet, Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrAuthenticationRejected) {
		t.Fatalf("auth: %v", err)
	}
	if got := h.send(http.MethodGet, "/v1/status", nil); got.Status != 200 {
		t.Fatalf("after the rollbacks %d", got.Status)
	}
	if arrivals := h.node.Arrivals(); arrivals[len(arrivals)-1].Sequence != "4" {
		t.Fatalf("the sequence wasn't given back: %+v", arrivals[len(arrivals)-1])
	}
}

func TestLaneHoldsGenerationAndBusy(t *testing.T) {
	h := newHarness(t, 1)
	gate := h.node.Hold("/v1/status")
	done := make(chan error, 1)
	go func() {
		_, err := h.session.Send(context.Background(), nodeclient.Request{Method: http.MethodGet, Path: "/v1/status"})
		done <- err
	}()
	select {
	case <-gate.Arrived():
	case <-time.After(10 * time.Second):
		t.Fatal("the held request never arrived")
	}
	if !h.lane.Busy() {
		t.Fatal("the lane isn't busy while a request is on the wire")
	}
	gate.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if h.lane.Busy() {
		t.Fatal("busy after the answer")
	}
	h.lane.Invalidate()
	if _, err := h.session.Send(context.Background(), nodeclient.Request{Method: http.MethodGet, Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrLaneInvalidated) {
		t.Fatalf("old generation: %v", err)
	}
	fresh, err := h.lane.Session(context.Background(), laneAccount, laneAccount)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Send(context.Background(), nodeclient.Request{Method: http.MethodGet, Path: "/v1/status"}); err != nil || h.lane.Generation() != 1 {
		t.Fatalf("new generation: %v", err)
	}
}

func TestHeldRequestEndsWithItsContext(t *testing.T) {
	h := newHarness(t, 1)
	h.node.Hold("/v1/status")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h.session.Send(ctx, nodeclient.Request{Method: http.MethodGet, Path: "/v1/status"})
		done <- err
	}()
	for h.node.Count("/v1/status") == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("cancelled held request: %v", err)
	}
	if state := h.custodyState(); state.Pending == nil {
		t.Fatal("a request lost after dispatch must stay pending")
	}
}

func TestClockFiresTimersInOrderOnAdvance(t *testing.T) {
	clock := NewClock(Epoch)
	late, early, stopped := clock.NewTimer(2*time.Second), clock.NewTimer(time.Second), clock.NewTimer(time.Second)
	if !stopped.Stop() || stopped.Stop() {
		t.Fatal("stop")
	}
	clock.Advance(1500 * time.Millisecond)
	select {
	case at := <-early.C():
		if !at.Equal(Epoch.Add(time.Second)) {
			t.Fatalf("fired at %v", at)
		}
	default:
		t.Fatal("the due timer didn't fire")
	}
	select {
	case <-late.C():
		t.Fatal("a timer fired early")
	default:
	}
	clock.Advance(time.Second)
	if at := <-late.C(); !at.Equal(Epoch.Add(2*time.Second)) || !clock.Now().Equal(Epoch.Add(2500*time.Millisecond)) || clock.Pending() != 0 {
		t.Fatalf("late at %v, now %v", at, clock.Now())
	}
	if late.Stop() {
		t.Fatal("stopped a fired timer")
	}
	select {
	case <-clock.NewTimer(0).C():
	default:
		t.Fatal("a zero timer must fire at once")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := clock.WaitForTimers(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait %v", err)
	}
}

func TestHostFacts(t *testing.T) {
	facts := NewHostFacts()
	facts.Set("acc-0", nodeclient.AccountFacts{SentMailbox: "Sent"})
	facts.Update("acc-0", func(f *nodeclient.AccountFacts) { f.DeletionPending = true })
	got, err := facts.NodeHostFacts(context.Background(), "acc-0")
	if err != nil || !got.DeletionPending || got.SentMailbox != "Sent" {
		t.Fatalf("facts %+v %v", got, err)
	}
	boom := errors.New("app DB closed")
	facts.Fail("acc-1", boom)
	if _, err := facts.NodeHostFacts(context.Background(), "acc-1"); !errors.Is(err, boom) {
		t.Fatalf("failing %v", err)
	}
	if reads := facts.Reads(); len(reads) != 2 || reads[1] != "acc-1" {
		t.Fatalf("reads %v", reads)
	}
}
