package router_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestVectorScheduledJobWindowThroughTheRouter reads lane-v1's scheduledJobWindow cases (the broker's
// scheduled-job retry window, plan M4) through SubmitScheduledJobOperation: the app's request decoded, signed
// through the session (custody) or reused from the lane's JobWindow, submitted, and the window cleared by any
// answer. The lane's own reader (core/nodeclient/session) drives the window alone; this one drives it the way the
// core's SubmitScheduledJobOperation request does. Each step's mutation answer is scripted: lost (an error after
// dispatch), applied, conflicted (a bare 409), refused (a 409 naming its reason) or paused (a hosted Node's 503).
func TestVectorScheduledJobWindowThroughTheRouter(t *testing.T) {
	vectors, err := contracttest.Load("node-client-v1", "lane-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, c := range vectors.Cases {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(c.Input, &head); err != nil {
			t.Fatal(err)
		}
		if head.Kind != "scheduledJobWindow" {
			continue
		}
		if c.Pending.Go != "" {
			t.Fatalf("[%s] is pending for Go: %s", c.ID, c.Pending.Go)
		}
		ran++
		t.Run(c.ID, func(t *testing.T) { runJobWindowCase(t, c) })
	}
	if ran != 5 {
		t.Fatalf("ran %d scheduled-job window cases, want 5", ran)
	}
}

type jobStep struct {
	Op             string `json:"op"`
	Key            string `json:"key"`
	LogicalMailbox string `json:"logicalMailbox"`
	Variant        string `json:"variant"`
	AtSeconds      int64  `json:"atSeconds"`
	Answer         string `json:"answer"`
}

func runJobWindowCase(t *testing.T, c contracttest.Case) {
	var input struct {
		Kind  string          `json:"kind"`
		Setup json.RawMessage `json:"setup"`
		Steps []jobStep       `json:"steps"`
	}
	c.DecodeInput(t, &input)
	w := newWorld(t, worldSetup{Accounts: []string{"node", "node"}})
	inner, ok := w.sessions.Client(w.ctx, w.accounts[0], nodeID)
	if !ok {
		t.Fatal("no session")
	}
	jobs := &jobSession{NodeClient: inner}
	var window session.JobWindow
	start := w.clock.Now()
	trace := []any{}
	for _, step := range input.Steps {
		if step.Op != "submit" {
			t.Fatalf("unknown op %q", step.Op)
		}
		w.clock.Advance(start.Add(time.Duration(step.AtSeconds) * time.Second).Sub(w.clock.Now()))
		jobs.answer = step.Answer
		before := w.signs.Load()
		relay, err := router.SubmitScheduledJobOperation(w.ctx, jobs, &window, w.clock, router.Wording{}, appJobRequest(t, step))
		switch step.Answer {
		case "lost":
			if !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
				t.Fatalf("a lost answer: %v", err)
			}
		case "applied", "conflicted":
			if err != nil || relay.Status != http.StatusOK {
				t.Fatalf("%s: %+v %v", step.Answer, relay, err)
			}
			if result := wire.ClassifyMutationResponse(nodeclient.Response{Status: relay.Status, Body: relay.Body}); result.Kind != wire.AnswerResult || result.Result.State != step.Answer || result.Result.IdempotencyKey != step.Key {
				t.Fatalf("relayed %s", relay.Body)
			}
		case "refused":
			if err != nil || relay.Status != http.StatusConflict {
				t.Fatalf("refused: %+v %v", relay, err)
			}
		case "paused":
			if err != nil || relay.Status != http.StatusServiceUnavailable {
				t.Fatalf("paused: %+v %v", relay, err)
			}
		default:
			t.Fatalf("unknown answer %q", step.Answer)
		}
		signed := "reused"
		if w.signs.Load() != before {
			signed = "new"
		}
		if err == nil && relay.Signed != signed {
			t.Fatalf("relay says %s, custody signed %s", relay.Signed, signed)
		}
		trace = append(trace, map[string]any{"signed": signed})
	}
	compareJSON(t, map[string]any{"trace": trace}, c.Expect)
}

// appJobRequest is the app's plainpost.app.scheduled-job-operation.v1 body for a step.
func appJobRequest(t *testing.T, step jobStep) []byte {
	t.Helper()
	var logical identity.LogicalMailboxID
	switch step.LogicalMailbox {
	case "A":
		logical = nodetest.AccountLogical(0)
	case "B":
		logical = nodetest.AccountLogical(1)
	default:
		t.Fatalf("unknown mailbox %q", step.LogicalMailbox)
	}
	body := map[string]any{"idempotencyKey": step.Key, "jobID": "job-" + step.Key, "kind": wire.AppScheduledJobOperationKind,
		"logicalMailboxID": identity.EncodeLogicalMailboxID(logical)}
	switch step.Variant {
	case "schedule":
		body["operation"], body["jobKind"], body["dueAt"], body["payload"] = wire.ScheduleJob, "send_later", "2027-01-01T09:00:00Z", "eyJ4IjoxfQ"
	case "cancel":
		body["operation"] = wire.CancelScheduledJob
	default:
		t.Fatalf("unknown variant %q", step.Variant)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// jobSession is the world's session with POST /v1/mutations scripted per step.
type jobSession struct {
	router.NodeClient
	answer string
}

func (s *jobSession) Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	if request.Path != "/v1/mutations" {
		return s.NodeClient.Send(ctx, request)
	}
	operation, _, err := nodetest.DecodeMutationBody(request.Body)
	if err != nil {
		return nodeclient.Response{}, err
	}
	header := http.Header{"Content-Type": {"application/json"}}
	problem := http.Header{"Content-Type": {"application/problem+json"}}
	switch s.answer {
	case "lost":
		return nodeclient.Response{}, fmt.Errorf("%w: the answer was lost", nodeclient.ErrTransportFailureAfterDispatch)
	case "applied":
		return nodeclient.Response{Status: 200, Header: header, Body: []byte(`{"idempotencyKey":"` + operation.IdempotencyKey +
			`","kind":"node-sync.mutation-result.v1","state":"applied"}`)}, nil
	case "conflicted":
		return nodeclient.Response{Status: 409, Header: problem, Body: []byte(`{"category":"conflict","kind":"node-sync.problem.v1"}`)}, nil
	case "refused":
		return nodeclient.Response{Status: 409, Header: problem, Body: []byte(`{"category":"conflict","kind":"node-sync.problem.v1","reason":"sending_limit_reached"}`)}, nil
	case "paused":
		return nodeclient.Response{Status: 503, Header: problem, Body: []byte(`{"category":"unavailable","kind":"node-sync.problem.v1","reason":"hosted_paused"}`)}, nil
	}
	return nodeclient.Response{}, fmt.Errorf("unknown answer %q", s.answer)
}

func TestAScheduledJobBodyThatIsNotASchedulerOperationIsRefusedUnsigned(t *testing.T) {
	w := scenario(t, "node")
	inner, _ := w.sessions.Client(w.ctx, w.accounts[0], nodeID)
	var window session.JobWindow
	for _, body := range []string{
		`{}`,
		`{"idempotencyKey":"k","jobID":"j","kind":"plainpost.app.scheduled-job-operation.v1","logicalMailboxID":"x","operation":"archive"}`,
		`{"idempotencyKey":"k","jobID":"j","kind":"plainpost.app.scheduled-job-operation.v1","logicalMailboxID":"` +
			identity.EncodeLogicalMailboxID(nodetest.AccountLogical(0)) + `","operation":"schedule_job"}`,
	} {
		if _, err := router.SubmitScheduledJobOperation(w.ctx, inner, &window, w.clock, router.Wording{}, []byte(body)); !errors.Is(err, wire.ErrInvalidScheduledJobOperation) {
			t.Fatalf("%s: %v", body, err)
		}
	}
	if w.signs.Load() != 0 || w.node.MutationPostCount() != 0 {
		t.Fatal("a refused body was signed or sent")
	}
}
