package nodetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The router's Node port over the fake Node (core/nodeclient/router's NodeClient: the encoder's session plus the
// session's retained answer), shared by the router's own readers and the reachability supervisor's harness, which
// drives the real router. P6-t's lane keeps the retained mutation for real; until then Transport models it.

// RouterSender is the session sender a RouterClient wraps (wire.Session's methods): an unsigned HTTP sender in
// the router's readers, the Lane's session in the supervisor's harness.
type RouterSender interface {
	Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error)
	SetAuthorityEpoch(logical identity.LogicalMailboxID, epoch uint64)
	SignMutation(ctx context.Context, logical identity.LogicalMailboxID, idempotencyKey string, variant []byte, actor activity.OperationActor) ([]byte, error)
}

// Transport is the transport's memory behind every RouterClient made from it (one sender, as the Swift readers'
// transport): the Node's answer, as of dispatch, to the last mutation whose answer was lost after dispatch.
type Transport struct {
	node *Node

	mu            sync.Mutex
	retained      *nodeclient.Response
	failReconcile int
	loseAnswers   int
}

// NewTransport is a transport to node with nothing retained.
func NewTransport(node *Node) *Transport { return &Transport{node: node} }

// Client wraps sender with this transport's memory.
func (t *Transport) Client(sender RouterSender) *RouterClient {
	return &RouterClient{RouterSender: sender, transport: t}
}

// Retain sets the retained answer (nil: none), as a lost answer would.
func (t *Transport) Retain(response *nodeclient.Response) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.retained = response
}

// Forget drops the retained answer: a new process has no transport memory.
func (t *Transport) Forget() { t.Retain(nil) }

// FailReconcile makes the next times ReconcilePending, with an answer retained, fail as an unreachable Node would.
func (t *Transport) FailReconcile(times int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failReconcile += times
}

// LoseNextAnswers: the next times mutation posts reach the Node and are decided there, and their answer is lost
// on the way back (ErrTransportFailureAfterDispatch); the transport retains it. The lane under the sender settles
// the request as answered, so the next request goes on.
func (t *Transport) LoseNextAnswers(times int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loseAnswers += times
}

// retainAnswer keeps the Node's answer to the mutation body, if the Node decided it.
func (t *Transport) retainAnswer(body []byte) {
	operation, _, err := DecodeMutationBody(body)
	if err != nil {
		return
	}
	accepted, ok := t.node.Accepted(operation.IdempotencyKey)
	if !ok {
		return
	}
	encoded, _ := json.Marshal(map[string]string{"idempotencyKey": operation.IdempotencyKey, "kind": "node-sync.mutation-result.v1", "state": accepted.State})
	t.Retain(&nodeclient.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: encoded})
}

// RouterClient is one account's router Node port: its sender's requests, with the transport's retained answer.
type RouterClient struct {
	RouterSender
	transport *Transport
}

// Send is the sender's Send; a mutation whose answer was lost after dispatch leaves its answer retained.
func (c *RouterClient) Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	response, err := c.RouterSender.Send(ctx, request)
	if request.Path != "/v1/mutations" {
		return response, err
	}
	if err == nil {
		t := c.transport
		t.mu.Lock()
		lose := t.loseAnswers > 0
		if lose {
			t.loseAnswers--
		}
		t.mu.Unlock()
		if lose {
			err = fmt.Errorf("%w: nodetest: the answer was lost", nodeclient.ErrTransportFailureAfterDispatch)
		}
	}
	if err != nil && errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		c.transport.retainAnswer(request.Body)
		return nodeclient.Response{}, err
	}
	return response, err
}

// ReconcilePending returns, once, the retained answer (nil, nil: none).
func (c *RouterClient) ReconcilePending(context.Context) (*nodeclient.Response, error) {
	t := c.transport
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.retained == nil {
		return nil, nil
	}
	if t.failReconcile > 0 {
		t.failReconcile--
		return nil, nodeclient.ErrTransportFailure
	}
	retained := t.retained
	t.retained = nil
	return retained, nil
}
