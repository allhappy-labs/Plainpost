package router

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
)

// SubmitScheduledJobOperation (NodeSessionBroker.submitAppScheduledJobOperation; plan M4, P6-r2): the app asks the
// core to sign one scheduler operation through custody and submit it through the lane. The Node replays a result
// only for byte-identical bytes under a key, and the signature carries its issue time, so a retry of an operation
// whose answer was lost re-sends the bytes signed the first time, for 120 s, under the same key, mailbox and
// variant (the lane's JobWindow, 32 entries). Any answer ends the window; only a failure to get one keeps the bytes.
//
// A Node `409 conflict` (a reused key with other bytes, or a stale writer authority) is an answer, not an outage:
// it is relayed as a `conflicted` result so the app reports a refusal instead of an unreachable Node. A 409 that
// names its reason (a hosted Node's sending cap) is relayed as that problem, and so is a paused or suspended hosted
// Node's 503: nothing was queued.

// JobWindow is the lane's scheduled-job retry window (session.JobWindow).
type JobWindow interface {
	Lookup(key, mailbox string, variant []byte, now time.Time) ([]byte, bool)
	Retain(key, mailbox string, variant, operation []byte, now time.Time)
	Clear(key string)
}

// ScheduledJobSession is the lane session a scheduled-job operation goes through.
type ScheduledJobSession interface {
	wire.Session
}

// The hosted Node's pause reasons a 503 relays.
const (
	reasonHostedPaused    = "hosted_paused"
	reasonHostedSuspended = "hosted_suspended"
)

// ScheduledJobRelay is the Node's answer as the app reads it (the broker's relayed response).
type ScheduledJobRelay struct {
	Status int
	Body   []byte
	// Signed is "new" when the operation was signed now, "reused" when the window's bytes went again.
	Signed string
}

// SubmitScheduledJobOperation signs (or reuses) and submits body, the app's
// plainpost.app.scheduled-job-operation.v1 request, through session. A body that isn't a scheduler operation is
// wire.ErrInvalidScheduledJobOperation (the broker's pathNotAllowed: nothing is signed or sent). A failure to get
// an answer is returned as the session's error, the signed bytes kept for a retry.
func SubmitScheduledJobOperation(ctx context.Context, session ScheduledJobSession, window JobWindow, clock nodeclient.Clock, wording Wording,
	body []byte) (ScheduledJobRelay, error) {
	request, err := wire.DecodeAppScheduledJobOperation(body)
	if err != nil {
		return ScheduledJobRelay{}, err
	}
	answer, err := submitJobOperation(ctx, session, window, clock, wording, request)
	if err != nil {
		return ScheduledJobRelay{}, err
	}
	switch answer.kind {
	case jobAnswerResult:
		return ScheduledJobRelay{Status: http.StatusOK, Body: mutationResultBody(answer.key, answer.state), Signed: answer.signed}, nil
	case jobAnswerConflict:
		return ScheduledJobRelay{Status: http.StatusOK, Body: mutationResultBody(request.IdempotencyKey, "conflicted"), Signed: answer.signed}, nil
	case jobAnswerRefused:
		return ScheduledJobRelay{Status: http.StatusConflict, Body: problemBody(wire.ProblemConflict, answer.reason), Signed: answer.signed}, nil
	}
	return ScheduledJobRelay{Status: http.StatusServiceUnavailable, Body: problemBody(wire.ProblemUnavailable, answer.reason), Signed: answer.signed}, nil
}

// jobAnswerKind is how the Node answered a scheduler operation.
type jobAnswerKind int

const (
	// jobAnswerResult: a mutation result (state is its state: applied, rejected, conflicted, …).
	jobAnswerResult jobAnswerKind = iota + 1
	// jobAnswerConflict: a bare 409 (a reused key with other bytes, or a stale writer authority).
	jobAnswerConflict
	// jobAnswerRefused: a 409 naming its reason (a hosted Node's sending cap).
	jobAnswerRefused
	// jobAnswerPaused: a paused or suspended hosted Node's 503 (reason names which).
	jobAnswerPaused
)

type jobAnswer struct {
	kind   jobAnswerKind
	key    string
	state  string
	reason string
	// signed is "new" when the operation was signed now, "reused" when the window's bytes went again.
	signed string
}

// submitJobOperation signs (or reuses, within the lane's window) and submits request through session: any answer
// clears the window; no usable answer is returned as the session's error, the bytes kept for a retry.
func submitJobOperation(ctx context.Context, session ScheduledJobSession, window JobWindow, clock nodeclient.Clock, wording Wording,
	request wire.AppScheduledJobOperation) (jobAnswer, error) {
	signed := "reused"
	operation, ok := window.Lookup(request.IdempotencyKey, request.Mailbox, request.Variant, clock.Now())
	if !ok || !retainedFor(operation, request) {
		encoder := wire.NewEncoder(session)
		encoder.SetWording(wire.Wording{Hosted: wording.Hosted})
		var err error
		operation, err = encoder.ScheduledJobOperation(ctx, request)
		if err != nil {
			return jobAnswer{}, err
		}
		window.Retain(request.IdempotencyKey, request.Mailbox, request.Variant, operation, clock.Now())
		signed = "new"
	}
	response, err := session.Send(ctx, nodeclient.Request{Method: http.MethodPost, Path: "/v1/mutations", Body: wire.MutationRequestBody(operation)})
	if err != nil {
		return jobAnswer{}, err
	}
	answer := wire.ClassifyMutationResponse(response)
	if answer.Kind == wire.AnswerResult {
		window.Clear(request.IdempotencyKey)
		return jobAnswer{kind: jobAnswerResult, key: answer.Result.IdempotencyKey, state: answer.Result.State, signed: signed}, nil
	}
	failure := wire.NewResponseError(response)
	switch {
	case failure.Kind == wire.KindConflict:
		window.Clear(request.IdempotencyKey)
		return jobAnswer{kind: jobAnswerConflict, key: request.IdempotencyKey, state: "conflicted", signed: signed}, nil
	case failure.Kind == wire.KindProblem && failure.Category == wire.ProblemConflict && failure.HasReason:
		window.Clear(request.IdempotencyKey)
		return jobAnswer{kind: jobAnswerRefused, key: request.IdempotencyKey, reason: failure.Reason, signed: signed}, nil
	case failure.Kind == wire.KindProblem && failure.Category == wire.ProblemUnavailable && failure.HasReason &&
		(failure.Reason == reasonHostedPaused || failure.Reason == reasonHostedSuspended):
		window.Clear(request.IdempotencyKey)
		return jobAnswer{kind: jobAnswerPaused, key: request.IdempotencyKey, reason: failure.Reason, signed: signed}, nil
	}
	// No usable answer: the bytes stay for a retry inside the window.
	return jobAnswer{}, failure
}

// retainedFor checks the window's bytes name the request's key, mailbox and variant (the broker re-decodes them).
func retainedFor(operation []byte, request wire.AppScheduledJobOperation) bool {
	decoded, err := wire.DecodeOperation(operation)
	if err != nil || decoded.IdempotencyKey != request.IdempotencyKey || decoded.Logical != request.Logical {
		return false
	}
	var have, want any
	if json.Unmarshal(decoded.Variant, &have) != nil || json.Unmarshal(request.Variant, &want) != nil {
		return false
	}
	a, _ := json.Marshal(have)
	b, _ := json.Marshal(want)
	return string(a) == string(b)
}

func mutationResultBody(key, state string) []byte {
	body, _ := json.Marshal(struct {
		IdempotencyKey string `json:"idempotencyKey"`
		Kind           string `json:"kind"`
		State          string `json:"state"`
	}{key, "node-sync.mutation-result.v1", state})
	return body
}

func problemBody(category, reason string) []byte {
	body, _ := json.Marshal(struct {
		Category string `json:"category"`
		Kind     string `json:"kind"`
		Reason   string `json:"reason"`
	}{category, "node-sync.problem.v1", reason})
	return body
}
