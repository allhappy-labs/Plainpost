package nodetest

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const laneAccount = "acc-0"

// noLeaks fails the test if goroutines it started outlive it. Register it first: cleanups run last-in
// first-out, so it checks after the Node and transports closed.
func noLeaks(t *testing.T) {
	t.Helper()
	before := runtime.NumGoroutine()
	t.Cleanup(func() {
		var now int
		for range 300 {
			now = runtime.NumGoroutine()
			if now <= before {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		buffer := make([]byte, 1<<20)
		t.Errorf("goroutines: %d before, %d after\n%s", before, now, buffer[:runtime.Stack(buffer, true)])
	})
}

type harness struct {
	t       *testing.T
	clock   *Clock
	node    *Node
	custody *Custody
	lane    *Lane
	session nodeclient.Session
}

// newHarness is a Node that verifies the lane enrollment's signed requests, its custody and a lane.
func newHarness(t *testing.T, nextSequence uint64) *harness {
	t.Helper()
	noLeaks(t)
	clock := NewClock(time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC))
	custody := NewCustody(NewKeychain(), KeyFromScalar([]byte{7}))
	custody.Enroll(laneAccount, LaneEnrollment(nextSequence))
	node := New(t, Config{Clock: clock, Verify: custody.Verification(laneAccount)})
	nodeID, _ := identity.ParseDeviceID(VectorNode)
	lane := NewLane(node, custody, clock, nodeID)
	t.Cleanup(func() { _ = lane.Close() })
	session, err := lane.Session(context.Background(), laneAccount, laneAccount)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, clock: clock, node: node, custody: custody, lane: lane, session: session}
}

func (h *harness) send(method, path string, body []byte) nodeclient.Response {
	h.t.Helper()
	response, err := h.session.Send(context.Background(), nodeclient.Request{Method: method, Path: path, Body: body})
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	return response
}

func (h *harness) custodyState() Observation {
	h.t.Helper()
	state, ok := h.custody.Observe(laneAccount)
	if !ok {
		h.t.Fatal("no custody record")
	}
	return state
}

// rawSend prepares a request at the custody's next sequence and sends it over the Node's transport,
// settling nothing: the transcript tests drive the wire, not a lane.
func rawSend(t *testing.T, node *Node, custody *Custody, account, method, path string, body []byte, issuedAt time.Time) (*http.Response, []byte, error) {
	t.Helper()
	prepared, err := custody.Prepare(context.Background(), nodeclient.PrepareRequest{NodeAccount: account, Method: method, Path: path, Body: body, IssuedAt: issuedAt})
	if err != nil {
		t.Fatalf("prepare %s %s: %v", method, path, err)
	}
	request, err := http.NewRequest(method, node.URL()+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(SignedRequestHeader, prepared.Header)
	client := &http.Client{Transport: node.Transport()}
	response, err := client.Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	return response, raw, err
}

func contains(haystack []string, needle string) bool {
	for _, item := range haystack {
		if item == needle || strings.HasPrefix(item, needle) {
			return true
		}
	}
	return false
}
