package ffi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// nodeHost is a scripted Node host: it answers each host request kind with the reply set for it
// and keeps the requests it saw.
type nodeHost struct {
	handle  int64
	mu      sync.Mutex
	replies map[string]string
	seen    []map[string]any
}

func (h *nodeHost) answer(request []byte, token uint64) {
	var probe map[string]any
	_ = json.Unmarshal(request, &probe)
	kind, _ := probe["kind"].(string)
	h.mu.Lock()
	h.seen = append(h.seen, probe)
	reply, ok := h.replies[kind]
	h.mu.Unlock()
	if !ok {
		reply = `{"ok":false,"error":{"code":"host_failed","message":"no reply scripted"}}`
	} else {
		reply = `{"ok":true,"result":` + reply + `}`
	}
	HostReply(h.handle, token, []byte(reply))
}

func (h *nodeHost) set(kind, result string) {
	h.mu.Lock()
	h.replies[kind] = result
	h.mu.Unlock()
}

func (h *nodeHost) last() map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seen[len(h.seen)-1]
}

func newNodeHostWorld(t *testing.T, config map[string]any) (*nodeHost, *core, *recorder) {
	t.Helper()
	events := newRecorder()
	handle, _ := openCore(t, config, Host{})
	fake := &nodeHost{handle: handle, replies: map[string]string{}}
	events.onHost = fake.answer
	replace(t, handle, events.host())
	return fake, lookup(handle), events
}

const testSignedRequest = `{"accountID":"a","kind":"node.signed-request.v1"}`

func testDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestNodeSessionHostPortsRoundTrip(t *testing.T) {
	fake, c, _ := newNodeHostWorld(t, nil)
	ctx := context.Background()
	port := hostNodeSession{c}
	digest := testDigest("transcript")

	fake.set("NodeSessionCheck", `{"kind":"NodeSessionCheckResult","admission":"readWrite","binding":"node-account/a/c/n/7",`+
		`"endpoint":"https://node.example.ts.net:8443","clientID":"c","nodeID":"n","trustEpoch":"7"}`)
	check, err := port.Check(ctx, "acct")
	if err != nil || check.Binding != "node-account/a/c/n/7" || check.Endpoint.Host != "node.example.ts.net:8443" ||
		check.ClientID != "c" || check.NodeID != "n" || check.TrustEpoch != 7 {
		t.Fatalf("Check = %+v, %v", check, err)
	}
	if got := fake.last(); got["nodeAccountID"] != "acct" {
		t.Fatalf("Check sent %v", got)
	}

	fake.set("NodeSessionBindClient", `{"kind":"NodeSessionBindClientResult","reset":true}`)
	if reset, err := port.BindClient(ctx, "acct", "c"); err != nil || !reset {
		t.Fatalf("BindClient = %v, %v", reset, err)
	}

	issued := time.Date(2026, 8, 15, 12, 34, 56, 700_000_000, time.UTC)
	fake.set("NodeSessionPrepare", `{"kind":"NodeSessionPrepareResult","prepared":{"signedRequest":`+jsonString(testSignedRequest)+
		`,"signedRequestDigest":"`+testDigest(testSignedRequest)+`","reservation":{"sequence":"42","issuedAt":"2026-08-15T12:34:56Z","requestDigest":"`+digest+`"},"newlyReserved":true}}`)
	prepared, err := port.Prepare(ctx, "acct", api.HostNodeSessionPrepareMethodPOST, "/v1/sync", []byte(`{"op":"sync"}`), issued)
	if err != nil || prepared.Sequence != 42 || prepared.SignedRequest != testSignedRequest || !prepared.NewlyReserved ||
		prepared.IssuedAt != "2026-08-15T12:34:56Z" || len(prepared.RequestDigest) != 32 || len(prepared.SignedRequestDigest) != 32 {
		t.Fatalf("Prepare = %+v, %v", prepared, err)
	}
	if got := fake.last(); got["issuedAt"] != "2026-08-15T12:34:56Z" || got["body"] != base64.StdEncoding.EncodeToString([]byte(`{"op":"sync"}`)) || got["method"] != "POST" {
		t.Fatalf("Prepare sent %v", got)
	}

	fake.set("NodeSessionSettle", `{"kind":"NodeSessionSettleResult","fastForwarded":true,"terminal":false}`)
	last := "50"
	settled, err := port.Settle(ctx, "acct", &api.NodeSessionReservationRef{Sequence: "42", RequestDigest: digest},
		api.NodeSessionOutcome{Kind: api.NodeSessionOutcomeKindFastForward, NodeLastSequence: &last})
	if err != nil || !settled.FastForwarded || settled.Terminal {
		t.Fatalf("Settle = %+v, %v", settled, err)
	}
	if outcome := fake.last()["outcome"].(map[string]any); outcome["kind"] != "fastForward" || outcome["nodeLastSequence"] != "50" {
		t.Fatalf("Settle sent %v", outcome)
	}

	body := base64.StdEncoding.EncodeToString([]byte(`{"kind":"node-sync.mutation-request.v1"}`))
	fake.set("NodeSessionPending", `{"kind":"NodeSessionPendingResult","pending":{"sequence":"43","issuedAt":"2026-08-15T12:34:56Z","requestDigest":"`+digest+`","method":"POST","path":"/v1/mutations","body":"`+body+`"},`+
		`"retainedMutation":{"sequence":"43","issuedAt":"2026-08-15T12:34:56Z","requestDigest":"`+digest+`","method":"POST","path":"/v1/mutations","body":"`+body+`"}}`)
	pending, retained, err := port.Pending(ctx, "acct")
	if err != nil || pending == nil || retained == nil || pending.Sequence != 43 || pending.Path != "/v1/mutations" ||
		string(retained.Body) != `{"kind":"node-sync.mutation-request.v1"}` {
		t.Fatalf("Pending = %+v %+v, %v", pending, retained, err)
	}

	signed := base64.StdEncoding.EncodeToString([]byte(`{"kind":"node-sync.operation.v2"}`))
	fake.set("NodeSessionSignOperation", `{"kind":"NodeSessionSignOperationResult","signedOperation":"`+signed+`"}`)
	operation, err := port.SignOperation(ctx, "acct", digest, 9, "key-1", issued, activity.OperationActor{Origin: activity.OriginAgent, RunID: "run-1", Surface: "agent_chat"}, []byte(`{"kind":"archive"}`))
	if err != nil || string(operation) != `{"kind":"node-sync.operation.v2"}` {
		t.Fatalf("SignOperation = %s, %v", operation, err)
	}
	if got := fake.last(); got["authorityEpoch"] != "9" || got["logicalMailboxID"] != digest ||
		fmt.Sprint(got["actor"]) != "map[origin:agent runID:run-1 surface:agent_chat]" {
		t.Fatalf("SignOperation sent %v", got)
	}

	fake.set("NodeSessionLease", `{"kind":"NodeSessionLeaseResult","granted":true,"leaseID":"L1"}`)
	if id, heldBy, err := port.Lease(ctx, "acct", api.NodeSessionLeaseHolderLane); err != nil || id != "L1" || heldBy != "" {
		t.Fatalf("Lease = %q %q %v", id, heldBy, err)
	}
	fake.set("NodeSessionLease", `{"kind":"NodeSessionLeaseResult","granted":false,"heldBy":"join"}`)
	if id, heldBy, err := port.Lease(ctx, "acct", api.NodeSessionLeaseHolderLane); err != nil || id != "" || heldBy != api.NodeSessionLeaseHolderJoin {
		t.Fatalf("held Lease = %q %q %v", id, heldBy, err)
	}
	fake.set("NodeSessionRelease", `{"kind":"NodeSessionReleaseResult","released":true}`)
	if released, err := port.Release(ctx, "acct", "L1"); err != nil || !released {
		t.Fatalf("Release = %v %v", released, err)
	}

}

func TestNodeSessionHostRefusals(t *testing.T) {
	fake, c, _ := newNodeHostWorld(t, nil)
	ctx := context.Background()
	port := hostNodeSession{c}
	fake.set("NodeSessionPrepare", `{"kind":"NodeSessionPrepareResult","refusal":"laneSuspended"}`)
	_, err := port.Prepare(ctx, "acct", api.HostNodeSessionPrepareMethodGET, "/v1/status", nil, time.Now())
	var refused nodeSessionRefused
	if !errors.As(err, &refused) || refused.refusal != api.NodeSessionRefusalLaneSuspended {
		t.Fatalf("Prepare = %v, want laneSuspended", err)
	}
	fake.set("NodeSessionCheck", `{"kind":"NodeSessionCheckResult","admission":"refused","refusal":"notAdmitted"}`)
	if _, err := port.Check(ctx, "acct"); !errors.As(err, &refused) || refused.refusal != api.NodeSessionRefusalNotAdmitted {
		t.Fatalf("Check = %v, want notAdmitted", err)
	}
	fake.set("NodeSessionSettle", `{"kind":"NodeSessionSettleResult","fastForwarded":false,"terminal":false,"refusal":"reservationMismatch"}`)
	if _, err := port.Settle(ctx, "acct", nil, api.NodeSessionOutcome{Kind: api.NodeSessionOutcomeKindClearRetained}); !errors.As(err, &refused) {
		t.Fatalf("Settle = %v, want a refusal", err)
	}
	fake.set("NodeSessionLease", `{"kind":"NodeSessionLeaseResult","granted":false,"refusal":"noSession"}`)
	if _, _, err := port.Lease(ctx, "acct", api.NodeSessionLeaseHolderJoin); !errors.As(err, &refused) || refused.refusal != api.NodeSessionRefusalNoSession {
		t.Fatalf("Lease = %v, want noSession", err)
	}
}

// A host answer the lane couldn't rely on is host_failed, never a half-read answer.
func TestNodeSessionHostRejectsUnreliableAnswers(t *testing.T) {
	fake, c, _ := newNodeHostWorld(t, nil)
	ctx := context.Background()
	port := hostNodeSession{c}
	digest := testDigest("transcript")
	issued := time.Date(2026, 8, 15, 12, 34, 56, 0, time.UTC)
	prepared := func(signedDigest, sequence, issuedAt string) string {
		return `{"kind":"NodeSessionPrepareResult","prepared":{"signedRequest":` + jsonString(testSignedRequest) + `,"signedRequestDigest":"` + signedDigest +
			`","reservation":{"sequence":"` + sequence + `","issuedAt":"` + issuedAt + `","requestDigest":"` + digest + `"},"newlyReserved":true}}`
	}
	cases := []struct {
		name, kind, reply string
		run               func() error
	}{
		{"check admits without an endpoint", "NodeSessionCheck", `{"kind":"NodeSessionCheckResult","admission":"readWrite","binding":"b","clientID":"c","nodeID":"n","trustEpoch":"7"}`,
			func() error { _, err := port.Check(ctx, "acct"); return err }},
		{"check endpoint is http", "NodeSessionCheck", `{"kind":"NodeSessionCheckResult","admission":"readWrite","binding":"b","endpoint":"http://node:8443","clientID":"c","nodeID":"n","trustEpoch":"7"}`,
			func() error { _, err := port.Check(ctx, "acct"); return err }},
		{"check endpoint has no port", "NodeSessionCheck", `{"kind":"NodeSessionCheckResult","admission":"readWrite","binding":"b","endpoint":"https://node","clientID":"c","nodeID":"n","trustEpoch":"7"}`,
			func() error { _, err := port.Check(ctx, "acct"); return err }},
		{"check refuses with a binding", "NodeSessionCheck", `{"kind":"NodeSessionCheckResult","admission":"refused","refusal":"noSession","binding":"b"}`,
			func() error { _, err := port.Check(ctx, "acct"); return err }},
		{"check refuses with laneSuspended", "NodeSessionCheck", `{"kind":"NodeSessionCheckResult","admission":"refused","refusal":"laneSuspended"}`,
			func() error { _, err := port.Check(ctx, "acct"); return err }},
		{"prepare signed digest is another header's", "NodeSessionPrepare", prepared(testDigest("other"), "42", "2026-08-15T12:34:56Z"),
			func() error {
				_, err := port.Prepare(ctx, "acct", api.HostNodeSessionPrepareMethodGET, "/v1/status", nil, issued)
				return err
			}},
		{"prepare sequence zero", "NodeSessionPrepare", prepared(testDigest(testSignedRequest), "0", "2026-08-15T12:34:56Z"),
			func() error {
				_, err := port.Prepare(ctx, "acct", api.HostNodeSessionPrepareMethodGET, "/v1/status", nil, issued)
				return err
			}},
		{"prepare newly reserved at another time", "NodeSessionPrepare", prepared(testDigest(testSignedRequest), "42", "2026-08-15T12:34:57Z"),
			func() error {
				_, err := port.Prepare(ctx, "acct", api.HostNodeSessionPrepareMethodGET, "/v1/status", nil, issued)
				return err
			}},
		{"prepare neither prepared nor refused", "NodeSessionPrepare", `{"kind":"NodeSessionPrepareResult"}`,
			func() error {
				_, err := port.Prepare(ctx, "acct", api.HostNodeSessionPrepareMethodGET, "/v1/status", nil, issued)
				return err
			}},
		{"settle fast-forwards a commit", "NodeSessionSettle", `{"kind":"NodeSessionSettleResult","fastForwarded":true,"terminal":false}`,
			func() error {
				_, err := port.Settle(ctx, "acct", &api.NodeSessionReservationRef{Sequence: "1", RequestDigest: digest}, api.NodeSessionOutcome{Kind: api.NodeSessionOutcomeKindCommit})
				return err
			}},
		{"check admits with an empty clientID", "NodeSessionCheck", `{"kind":"NodeSessionCheckResult","admission":"readWrite","binding":"b","endpoint":"https://node:8443","clientID":"","nodeID":"n","trustEpoch":"7"}`,
			func() error { _, err := port.Check(ctx, "acct"); return err }},
		{"check admits with an empty binding", "NodeSessionCheck", `{"kind":"NodeSessionCheckResult","admission":"readWrite","binding":"","endpoint":"https://node:8443","clientID":"c","nodeID":"n","trustEpoch":"7"}`,
			func() error { _, err := port.Check(ctx, "acct"); return err }},
		{"settle terminal without terminal", "NodeSessionSettle", `{"kind":"NodeSessionSettleResult","fastForwarded":false,"terminal":false}`,
			func() error {
				_, err := port.Settle(ctx, "acct", &api.NodeSessionReservationRef{Sequence: "18446744073709551615", RequestDigest: digest}, api.NodeSessionOutcome{Kind: api.NodeSessionOutcomeKindTerminal})
				return err
			}},
		{"settle rollback answers terminal", "NodeSessionSettle", `{"kind":"NodeSessionSettleResult","fastForwarded":false,"terminal":true}`,
			func() error {
				_, err := port.Settle(ctx, "acct", &api.NodeSessionReservationRef{Sequence: "1", RequestDigest: digest}, api.NodeSessionOutcome{Kind: api.NodeSessionOutcomeKindRollback})
				return err
			}},
		{"pending retains a GET", "NodeSessionPending", `{"kind":"NodeSessionPendingResult","retainedMutation":{"sequence":"3","issuedAt":"2026-08-15T12:34:56Z","requestDigest":"` + digest + `","method":"GET","path":"/v1/status"}}`,
			func() error { _, _, err := port.Pending(ctx, "acct"); return err }},
		{"pending body isn't base64", "NodeSessionPending", `{"kind":"NodeSessionPendingResult","pending":{"sequence":"3","issuedAt":"2026-08-15T12:34:56Z","requestDigest":"` + digest + `","method":"POST","path":"/v1/mail/deltas","body":"%%%"}}`,
			func() error { _, _, err := port.Pending(ctx, "acct"); return err }},
		{"sign answers both", "NodeSessionSignOperation", `{"kind":"NodeSessionSignOperationResult","signedOperation":"e30=","refusal":"invalidRequest"}`,
			func() error {
				_, err := port.SignOperation(ctx, "acct", digest, 1, "k", issued, activity.Human(), []byte(`{}`))
				return err
			}},
		{"lease granted without an ID", "NodeSessionLease", `{"kind":"NodeSessionLeaseResult","granted":true}`,
			func() error { _, _, err := port.Lease(ctx, "acct", api.NodeSessionLeaseHolderLane); return err }},
		{"lease refused without its holder", "NodeSessionLease", `{"kind":"NodeSessionLeaseResult","granted":false}`,
			func() error { _, _, err := port.Lease(ctx, "acct", api.NodeSessionLeaseHolderLane); return err }},
		{"another kind's result", "NodeSessionRelease", `{"kind":"NodeSessionLeaseResult","granted":true,"leaseID":"L"}`,
			func() error { _, err := port.Release(ctx, "acct", "L"); return err }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake.set(tc.kind, tc.reply)
			err := tc.run()
			var known coreErr
			if !errors.As(err, &known) || known.code != api.CoreErrorCodeHostFailed {
				t.Fatalf("err = %v, want host_failed", err)
			}
		})
	}
}

func TestDebugNodeHost(t *testing.T) {
	fake, _, events := newNodeHostWorld(t, map[string]any{"debugHooks": true})
	fake.set("NodeSessionLease", `{"kind":"NodeSessionLeaseResult","granted":true,"leaseID":"L1"}`)
	submit := func(callID uint64, request string) api.ResponseEnvelope {
		submitJSON(fake.handle, callID, `{"request":{"kind":"DebugNodeHost","request":`+request+`}}`)
		return events.callResult(t, callID)
	}
	response := submit(1, `{"kind":"NodeSessionLease","nodeAccountID":"acct","holder":"join"}`)
	if !response.Ok || response.Result.DebugNodeHostResult == nil {
		t.Fatalf("DebugNodeHost = %+v", response.Error)
	}
	if lease := response.Result.DebugNodeHostResult.Result.HostNodeSessionLeaseResult; lease == nil || !lease.Granted || *lease.LeaseID != "L1" {
		t.Fatalf("lease = %+v", lease)
	}
	for id, request := range map[uint64]string{
		2: `{"kind":"SecretGet","ref":{"accountID":"a","kind":"imapPassword"}}`,
		3: `{"kind":"NodeSessionPrepare","nodeAccountID":"acct","method":"GET","path":"/v1/status","body":"","issuedAt":"2026-08-15T12:34:56.5Z"}`,
		4: `{"kind":"NodeSessionCheck","nodeAccountID":"` + strings.Repeat("a", 257) + `"}`,
	} {
		if response := submit(id, request); response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
			t.Errorf("request %d = %+v, want invalid_request", id, response)
		}
	}
	// An unreliable answer is host_failed through the debug submit too.
	fake.set("NodeSessionLease", `{"kind":"NodeSessionLeaseResult","granted":true}`)
	if response := submit(5, `{"kind":"NodeSessionLease","nodeAccountID":"acct","holder":"lane"}`); response.Ok || response.Error.Code != api.CoreErrorCodeHostFailed {
		t.Fatalf("unreliable answer = %+v, want host_failed", response)
	}
}

func jsonString(text string) string {
	raw, _ := json.Marshal(text)
	return string(raw)
}
