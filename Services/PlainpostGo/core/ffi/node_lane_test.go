package ffi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// custodyHost answers the core's NodeSession host requests from a nodetest.Custody: the host side of the
// port (Swift's CoreNodeSessionHost), so the lane runs end to end through the bridge.
type custodyHost struct {
	handle  int64
	custody *nodetest.Custody
	// secrets is the vault the host answers SecretGet from ("account/kind" → value; P6-h0's mayFallBack).
	mu      sync.Mutex
	secrets map[string]string
}

func (h *custodyHost) setSecret(account string, kind api.SecretKind, value string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.secrets == nil {
		h.secrets = map[string]string{}
	}
	h.secrets[account+"/"+string(kind)] = value
}

func refusalOf(err error) *api.NodeSessionRefusal {
	if refusal := nodeclient.RefusalOf(err); refusal != "" {
		value := api.NodeSessionRefusal(refusal)
		return &value
	}
	return nil
}

func heldWire(held *nodeclient.HeldRequest) *api.NodeSessionHeldRequest {
	if held == nil {
		return nil
	}
	out := &api.NodeSessionHeldRequest{Sequence: strconv.FormatUint(held.Sequence, 10), IssuedAt: nodeSessionTimestamp(held.IssuedAt),
		RequestDigest: base64.RawURLEncoding.EncodeToString(held.Digest[:])}
	if held.Method != "" {
		method, path := api.NodeSessionHeldRequestMethod(held.Method), held.Path
		out.Method, out.Path = &method, &path
	}
	if held.Body != nil {
		body := base64.StdEncoding.EncodeToString(held.Body)
		out.Body = &body
	}
	return out
}

func (h *custodyHost) answer(raw []byte, token uint64) {
	ctx := context.Background()
	var request api.HostRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		HostReply(h.handle, token, []byte(`{"ok":false,"error":{"code":"host_failed","message":"bad request"}}`))
		return
	}
	var result api.HostResult
	var failure error
	switch {
	case request.HostNodeSessionCheck != nil:
		check, err := h.custody.Check(ctx, request.HostNodeSessionCheck.NodeAccountID)
		failure = err
		r := &api.HostNodeSessionCheckResult{Admission: api.HostNodeSessionCheckResultAdmissionRefused}
		if err == nil && check.ReadWrite {
			client, node, epoch := check.ClientID.String(), check.NodeID.String(), strconv.FormatUint(check.TrustEpoch.Uint64(), 10)
			r = &api.HostNodeSessionCheckResult{Admission: api.HostNodeSessionCheckResultAdmissionReadWrite, Binding: &check.Binding,
				Endpoint: &check.Endpoint, ClientID: &client, NodeID: &node, TrustEpoch: &epoch}
		} else if err == nil {
			value := api.NodeSessionRefusal(check.Refusal)
			r.Refusal = &value
		}
		result.HostNodeSessionCheckResult = r
	case request.HostNodeSessionBindClient != nil:
		r := request.HostNodeSessionBindClient
		id, _ := identity.ParseDeviceID(r.ClientID)
		reset, err := h.custody.BindClient(ctx, r.NodeAccountID, id)
		result.HostNodeSessionBindClientResult = &api.HostNodeSessionBindClientResult{Reset: reset, Refusal: refusalOf(err)}
		if refusalOf(err) == nil {
			failure = err
		}
	case request.HostNodeSessionPrepare != nil:
		r := request.HostNodeSessionPrepare
		body, _ := base64.StdEncoding.DecodeString(r.Body)
		issued, _ := time.Parse(nodeTimestampLayout, r.IssuedAt)
		prepared, err := h.custody.Prepare(ctx, nodeclient.PrepareRequest{NodeAccount: r.NodeAccountID, Method: string(r.Method), Path: r.Path,
			Body: body, IssuedAt: issued})
		out := &api.HostNodeSessionPrepareResult{Refusal: refusalOf(err)}
		if err == nil {
			out.Prepared = &api.NodeSessionPrepared{SignedRequest: prepared.Header,
				SignedRequestDigest: base64.RawURLEncoding.EncodeToString(prepared.SignedRequestDigest[:]), NewlyReserved: prepared.NewlyReserved,
				Reservation: api.NodeSessionReservation{Sequence: strconv.FormatUint(prepared.Reservation.Sequence, 10),
					IssuedAt: nodeSessionTimestamp(prepared.Reservation.IssuedAt), RequestDigest: base64.RawURLEncoding.EncodeToString(prepared.Reservation.Digest[:])}}
		} else if out.Refusal == nil {
			failure = err
		}
		result.HostNodeSessionPrepareResult = out
	case request.HostNodeSessionSettle != nil:
		r := request.HostNodeSessionSettle
		var reservation *nodeclient.Reservation
		if r.Reservation != nil {
			sequence, _ := strconv.ParseUint(r.Reservation.Sequence, 10, 64)
			digest, _ := base64.RawURLEncoding.DecodeString(r.Reservation.RequestDigest)
			reservation = &nodeclient.Reservation{Sequence: sequence}
			copy(reservation.Digest[:], digest)
		}
		outcome := nodeclient.SettleOutcome{Kind: nodeclient.SettleKind(r.Outcome.Kind)}
		if r.Outcome.RetainMutation != nil {
			outcome.RetainMutation = *r.Outcome.RetainMutation
		}
		if r.Outcome.NodeLastSequence != nil {
			outcome.NodeLastSequence, _ = strconv.ParseUint(*r.Outcome.NodeLastSequence, 10, 64)
		}
		settled, err := h.custody.Settle(ctx, r.NodeAccountID, reservation, outcome)
		result.HostNodeSessionSettleResult = &api.HostNodeSessionSettleResult{FastForwarded: settled.FastForwarded, Terminal: settled.Terminal,
			Refusal: refusalOf(err)}
		if refusalOf(err) == nil {
			failure = err
		}
	case request.HostNodeSessionPending != nil:
		state, err := h.custody.Pending(ctx, request.HostNodeSessionPending.NodeAccountID)
		result.HostNodeSessionPendingResult = &api.HostNodeSessionPendingResult{Pending: heldWire(state.Pending),
			RetainedMutation: heldWire(state.RetainedMutation), Refusal: refusalOf(err)}
		if refusalOf(err) == nil {
			failure = err
		}
	case request.HostNodeSessionLease != nil:
		r := request.HostNodeSessionLease
		grant, err := h.custody.Lease(ctx, r.NodeAccountID, nodeclient.LeaseHolder(r.Holder))
		out := &api.HostNodeSessionLeaseResult{Granted: grant.Granted, Refusal: refusalOf(err)}
		if err == nil && grant.Granted {
			out.LeaseID = &grant.ID
		} else if err == nil {
			holder := api.NodeSessionLeaseHolder(grant.HeldBy)
			out.HeldBy = &holder
		}
		result.HostNodeSessionLeaseResult = out
	case request.HostNodeSessionRelease != nil:
		r := request.HostNodeSessionRelease
		released, err := h.custody.Release(ctx, r.NodeAccountID, r.LeaseID)
		failure = err
		result.HostNodeSessionReleaseResult = &api.HostNodeSessionReleaseResult{Released: released}
	case request.HostSecretGet != nil:
		ref := request.HostSecretGet.Ref
		h.mu.Lock()
		value, found := h.secrets[ref.AccountID+"/"+string(ref.Kind)]
		h.mu.Unlock()
		r := &api.HostSecretGetResult{Found: found}
		if found {
			revision := int64(1)
			r.Value, r.Revision = &value, &revision
		}
		result.HostSecretGetResult = r
	case request.HostSecretProbe != nil: // a release's sign-in check (#76's guard tests)
		ref := request.HostSecretProbe.Ref
		h.mu.Lock()
		_, found := h.secrets[ref.AccountID+"/"+string(ref.Kind)]
		h.mu.Unlock()
		state := api.HostSecretProbeResultStateAbsent
		if found {
			state = api.HostSecretProbeResultStatePresent
		}
		result.HostSecretProbeResult = &api.HostSecretProbeResult{State: state}
	case request.HostSecretDelete != nil: // RemoveAccount{deleteSecrets} deletes from derived refs (ENG-2)
		ref := request.HostSecretDelete.Ref
		h.mu.Lock()
		delete(h.secrets, ref.AccountID+"/"+string(ref.Kind))
		h.mu.Unlock()
		result.HostSecretDeleteResult = &api.HostSecretDeleteResult{}
	default:
		failure = errors.New("not a NodeSession request")
	}
	if failure != nil {
		message, _ := json.Marshal(failure.Error())
		HostReply(h.handle, token, []byte(`{"ok":false,"error":{"code":"host_failed","message":`+string(message)+`}}`))
		return
	}
	reply, _ := json.Marshal(api.HostResponse{Ok: true, Result: &result})
	HostReply(h.handle, token, reply)
}

const laneAccount = "11111111-1111-4111-8111-111111111111"

type laneWorld struct {
	t       *testing.T
	handle  int64
	events  *recorder
	node    *nodetest.Node
	custody *nodetest.Custody
	host    *custodyHost
	callID  uint64
}

// newLaneWorld is a writer core whose host answers custody from a nodetest.Custody, with its lanes
// pointed at a nodetest.Node (both on one fake clock).
func newLaneWorld(t *testing.T) *laneWorld {
	t.Helper()
	clock := nodetest.NewClock(nodetest.Epoch)
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.NewKey())
	custody.Enroll(laneAccount, nodetest.LaneEnrollment(1))
	node := nodetest.New(t, nodetest.Config{Clock: clock, Verify: custody.Verification(laneAccount)})
	nodeLaneTestOptions = &nodeLaneOptions{Dialer: node.Dialer(), RootCAs: node.RootCAs(), Wrap: node.WrapTransport, Clock: clock}
	t.Cleanup(func() { nodeLaneTestOptions = nil })
	events := newRecorder()
	handle, _ := openCore(t, nil, Host{})
	host := &custodyHost{handle: handle, custody: custody}
	events.onHost = host.answer
	replace(t, handle, events.host())
	return &laneWorld{t: t, handle: handle, events: events, node: node, custody: custody, host: host}
}

func (w *laneWorld) submit(request any) api.ResponseEnvelope {
	w.t.Helper()
	raw, err := json.Marshal(map[string]any{"request": request})
	if err != nil {
		w.t.Fatal(err)
	}
	w.callID++
	Submit(w.handle, w.callID, raw)
	return w.events.callResult(w.t, w.callID)
}

func proxyRequest(caller, method, path string, body []byte, capture bool) map[string]any {
	return map[string]any{"kind": "NodeProxyRequest", "nodeAccountID": laneAccount, "caller": caller, "method": method, "path": path,
		"body": base64.StdEncoding.EncodeToString(body), "captureDigest": capture}
}

func TestNodeProxyRequestRoundTrip(t *testing.T) {
	w := newLaneWorld(t)
	w.node.Script(nodetest.Answer{Status: 200, Body: []byte(`{"hello":"node"}`), Header: map[string]string{"X-Node": "yes"}})
	response := w.submit(proxyRequest("app", "GET", "/v1/status", nil, true))
	if !response.Ok || response.Result.NodeProxyRequestResult == nil {
		t.Fatalf("response = %+v", response.Error)
	}
	result := response.Result.NodeProxyRequestResult
	body, _ := base64.StdEncoding.DecodeString(result.Body)
	if result.Status != 200 || string(body) != `{"hello":"node"}` {
		t.Fatalf("result = %+v (%s)", result, body)
	}
	found := false
	for index, header := range result.Headers {
		if index > 0 && result.Headers[index-1].Name > header.Name {
			t.Fatalf("headers aren't sorted: %+v", result.Headers)
		}
		found = found || (strings.EqualFold(header.Name, "X-Node") && header.Value == "yes")
	}
	if !found {
		t.Fatalf("headers = %+v", result.Headers)
	}
	arrivals := w.node.Arrivals()
	if len(arrivals) != 1 || arrivals[0].Request() != "GET /v1/status" || arrivals[0].Sequence != "1" {
		t.Fatalf("arrivals = %+v", arrivals)
	}
	sum := sha256.Sum256([]byte(arrivals[0].Header))
	if result.SignedRequestDigest == nil || *result.SignedRequestDigest != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Fatalf("signedRequestDigest = %v, want the SHA-256 of the signed header the Node got", result.SignedRequestDigest)
	}
	if observed, _ := w.custody.Observe(laneAccount); observed.NextSequence != 2 || observed.Pending != nil {
		t.Fatalf("custody = %+v", observed)
	}
	// Without captureDigest no digest comes back.
	response = w.submit(proxyRequest("service", "GET", "/v1/status", nil, false))
	if !response.Ok || response.Result.NodeProxyRequestResult.SignedRequestDigest != nil {
		t.Fatalf("response = %+v", response)
	}
}

func TestNodeProxyRequestAppCallerRefusedServiceRoute(t *testing.T) {
	w := newLaneWorld(t)
	before := len(w.custody.Calls())
	response := w.submit(proxyRequest("app", "POST", "/v1/mutations", nodetest.VectorMutationBody("k"), false))
	if response.Ok || response.Error.Code != api.CoreErrorCodeNodeFailure || response.Error.NodeFailure == nil ||
		*response.Error.NodeFailure != api.NodeFailurePathNotAllowed {
		t.Fatalf("response = %+v", response.Error)
	}
	if calls := w.custody.Calls(); len(calls) != before || len(w.node.Arrivals()) != 0 {
		t.Fatalf("custody calls %v, arrivals %v: the refusal asked something", calls[before:], w.node.Arrivals())
	}
}

// node-calendar-v1 is the core calendar engine's alone (P7-d): neither caller relays it, however the path is spelled.
func TestNodeProxyRequestRefusesTheCalendar(t *testing.T) {
	w := newLaneWorld(t)
	before := len(w.custody.Calls())
	for _, request := range []struct{ caller, method, path string }{
		{"service", "GET", "/v1/calendar/capabilities"},
		{"app", "GET", "/v1/calendar/capabilities"},
		{"service", "POST", "/v1/calendar/window?x=1"},
		{"service", "POST", "/v1/%63alendar/commands"},
		{"service", "POST", "/v1/status/../calendar/commands"},
		{"service", "GET", "/v1/calendar"},
		{"service", "POST", "/v1/%63alendar/%zz"}, // R7: a path that doesn't unescape is refused, never read raw
		{"service", "GET", "/v1/status/%zz"},
	} {
		response := w.submit(proxyRequest(request.caller, request.method, request.path, nil, false))
		if response.Ok || response.Error.NodeFailure == nil || *response.Error.NodeFailure != api.NodeFailurePathNotAllowed {
			t.Fatalf("%s %s %s = %+v %+v", request.caller, request.method, request.path, response, response.Error)
		}
	}
	if calls := w.custody.Calls(); len(calls) != before || len(w.node.Arrivals()) != 0 {
		t.Fatalf("custody calls %v, arrivals %v: the refusal asked something", calls[before:], w.node.Arrivals())
	}
}

func TestNodeProxyRequestNodeFailures(t *testing.T) {
	w := newLaneWorld(t)
	w.node.Script(nodetest.Answer{Fail: nodetest.FailUnreachable})
	response := w.submit(proxyRequest("service", "GET", "/v1/status", nil, false))
	if response.Ok || response.Error.NodeFailure == nil || *response.Error.NodeFailure != api.NodeFailureNodeUnreachable {
		t.Fatalf("unreachable = %+v", response.Error)
	}
	w.custody.Refuse(laneAccount, "left")
	response = w.submit(proxyRequest("service", "GET", "/v1/status", nil, false))
	if response.Ok || response.Error.NodeFailure == nil || *response.Error.NodeFailure != api.NodeFailureNotAdmitted {
		t.Fatalf("not admitted = %+v", response.Error)
	}
}

func TestNodeAttachmentFetchStreamsToTheFile(t *testing.T) {
	w := newLaneWorld(t)
	dir := t.TempDir()
	content := bytes.Repeat([]byte("attachment-bytes "), 3<<20/17)
	w.node.Script(nodetest.Answer{Status: 200, Body: content})
	destination := filepath.Join(dir, "att1.bin")
	response := w.submit(map[string]any{"kind": "NodeAttachmentFetch", "nodeAccountID": laneAccount, "path": "/v1/mail/attachments/A/att1",
		"destination": destination})
	if !response.Ok || response.Result.NodeAttachmentFetchResult == nil {
		t.Fatalf("response = %+v", response.Error)
	}
	if got := response.Result.NodeAttachmentFetchResult; got.Status != 200 || got.Bytes != int64(len(content)) {
		t.Fatalf("result = %+v, want %d bytes", got, len(content))
	}
	written, err := os.ReadFile(destination)
	if err != nil || !bytes.Equal(written, content) {
		t.Fatalf("file: %v, %d bytes", err, len(written))
	}
	if info, err := os.Stat(destination); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}
	// A non-2xx answer writes nothing (and leaves no temporary file).
	missing := filepath.Join(dir, "att2.bin")
	w.node.Script(nodetest.Answer{Status: 404, Body: []byte(`{"kind":"node-sync.problem.v1","category":"not_found"}`)})
	response = w.submit(map[string]any{"kind": "NodeAttachmentFetch", "nodeAccountID": laneAccount, "path": "/v1/mail/attachments/A/att2",
		"destination": missing})
	if !response.Ok || response.Result.NodeAttachmentFetchResult.Status != 404 || response.Result.NodeAttachmentFetchResult.Bytes != 0 {
		t.Fatalf("404 response = %+v", response)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "att1.bin" {
		t.Fatalf("directory = %v", entries)
	}
}

func TestNodeClientInvalidateReadmits(t *testing.T) {
	w := newLaneWorld(t)
	if response := w.submit(proxyRequest("service", "GET", "/v1/status", nil, false)); !response.Ok {
		t.Fatalf("first = %+v", response.Error)
	}
	registry := w.lane()
	generation := registry.Generation()
	response := w.submit(map[string]any{"kind": "NodeClientInvalidate", "nodeAccountID": laneAccount})
	if !response.Ok || response.Result.NodeClientInvalidateResult == nil {
		t.Fatalf("invalidate = %+v", response.Error)
	}
	if registry.Generation() == generation {
		t.Fatal("the lane kept its generation")
	}
	checks := 0
	for _, call := range w.custody.Calls() {
		if strings.HasPrefix(call, "check ") {
			checks++
		}
	}
	if response := w.submit(proxyRequest("service", "GET", "/v1/status", nil, false)); !response.Ok {
		t.Fatalf("after invalidate = %+v", response.Error)
	}
	after := 0
	for _, call := range w.custody.Calls() {
		if strings.HasPrefix(call, "check ") {
			after++
		}
	}
	if after <= checks {
		t.Fatal("the next request wasn't admitted again")
	}
}

func (w *laneWorld) lane() interface{ Generation() uint64 } {
	w.t.Helper()
	value, ok := coreNodeLanes.Load(lookup(w.handle))
	if !ok {
		w.t.Fatal("no lanes")
	}
	registry := value.(*nodeLanes)
	registry.mu.Lock()
	defer registry.mu.Unlock()
	for _, lane := range registry.lanes {
		return lane
	}
	w.t.Fatal("no lane")
	return nil
}

func TestNodeLanesCloseWithTheCore(t *testing.T) {
	before := runtime.NumGoroutine()
	w := newLaneWorld(t)
	if response := w.submit(proxyRequest("service", "GET", "/v1/status", nil, false)); !response.Ok {
		t.Fatalf("response = %+v", response.Error)
	}
	c := lookup(w.handle)
	Close(w.handle)
	if _, ok := coreNodeLanes.Load(c); ok {
		t.Fatal("the core's lanes outlived Close")
	}
	w.node.Close()
	for range 300 {
		if runtime.NumGoroutine() <= before {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	buffer := make([]byte, 1<<20)
	t.Fatalf("goroutines: %d before, %d after\n%s", before, runtime.NumGoroutine(), buffer[:runtime.Stack(buffer, true)])
}
