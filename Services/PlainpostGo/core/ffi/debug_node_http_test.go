package ffi

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// DebugRouteNodeToHost (P6-h1): a debugHooks core sends its lanes' requests for the routed host to the host as
// DebugNodeHTTP, through the real custody (signed, sequenced, settled), and answers the host's response.
func TestDebugRouteNodeToHostServesTheLaneFromTheHost(t *testing.T) {
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.NewKey())
	custody.Enroll(laneAccount, nodetest.LaneEnrollment(1))
	events := newRecorder()
	handle, _ := openCore(t, map[string]any{"debugHooks": true}, Host{})
	host := &custodyHost{handle: handle, custody: custody}
	var mu sync.Mutex
	var asked []api.HostDebugNodeHTTP
	events.onHost = func(raw []byte, token uint64) {
		var request api.HostRequest
		if json.Unmarshal(raw, &request) == nil && request.HostDebugNodeHTTP != nil {
			mu.Lock()
			asked = append(asked, *request.HostDebugNodeHTTP)
			mu.Unlock()
			reply, _ := json.Marshal(api.HostResponse{Ok: true, Result: &api.HostResult{HostDebugNodeHTTPResult: &api.HostDebugNodeHTTPResult{
				Status: 200, Headers: []api.NodeHeader{{Name: "X-Fixture", Value: "swift"}},
				Body: base64.StdEncoding.EncodeToString([]byte(`{"from":"host"}`))}}})
			HostReply(handle, token, reply)
			return
		}
		host.answer(raw, token)
	}
	replace(t, handle, events.host())
	w := &laneWorld{t: t, handle: handle, events: events, custody: custody, host: host}

	if response := w.submit(map[string]any{"kind": "DebugRouteNodeToHost", "host": strings.ToUpper(nodetest.DefaultHost)}); !response.Ok {
		t.Fatalf("route = %+v", response.Error)
	}
	response := w.submit(proxyRequest("service", "POST", "/v1/mail/accounts?x=1", []byte(`{"a":1}`), true))
	if !response.Ok || response.Result.NodeProxyRequestResult == nil {
		t.Fatalf("response = %+v", response.Error)
	}
	result := response.Result.NodeProxyRequestResult
	body, _ := base64.StdEncoding.DecodeString(result.Body)
	if result.Status != 200 || string(body) != `{"from":"host"}` || result.SignedRequestDigest == nil {
		t.Fatalf("result = %+v (%s)", result, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 1 || asked[0].Method != "POST" || asked[0].Path != "/v1/mail/accounts?x=1" {
		t.Fatalf("asked = %+v", asked)
	}
	sent, _ := base64.StdEncoding.DecodeString(asked[0].Body)
	signed := false
	for _, header := range asked[0].Headers {
		signed = signed || strings.EqualFold(header.Name, "Plainpost-Signed-Request")
	}
	if string(sent) != `{"a":1}` || !signed {
		t.Fatalf("the host got body %q, headers %+v", sent, asked[0].Headers)
	}
	if observed, _ := custody.Observe(laneAccount); observed.NextSequence != 2 || observed.Pending != nil {
		t.Fatalf("custody = %+v, want the request committed", observed)
	}
}

func TestDebugRouteNodeToHostNeedsDebugHooks(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, nil, Host{})
	replace(t, handle, events.host())
	w := &laneWorld{t: t, handle: handle, events: events}
	response := w.submit(map[string]any{"kind": "DebugRouteNodeToHost", "host": "node.example.ts.net"})
	if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeDebugDisabled {
		t.Fatalf("response = %+v", response)
	}
}
