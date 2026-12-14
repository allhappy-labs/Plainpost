package ffi

import (
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// P6-h2 review: the lane's answers that say this device's trust may have moved reach the host as NodeTrustSignal
// (the Swift session's response observer, NodeAccountTrustMonitor.observe), and nothing else does.
func TestNodeTrustSignalReadsWhatTheSwiftObserverRead(t *testing.T) {
	digest := strings.Repeat("A", 43)
	status := `{"kind":"node-sync.status-result.v1","revision":"3","state":"ready","trustHead":{"commitDigest":"` + digest + `","epoch":"1","revision":"2"}}`
	cases := []struct {
		name           string
		method, path   string
		status         int
		body           string
		reason         api.NodeTrustSignalReason
		none           bool
		wantHeadDigest string
	}{
		{name: "an application 401", method: "GET", path: "/v1/mail/capabilities", status: 401, body: `{}`, reason: api.NodeTrustSignalReasonUnauthorized},
		{name: "a 403 device-removed", method: "POST", path: "/v1/mail/deltas", status: 403,
			body: `{"code":"device-removed","kind":"node.trust-problem.v1","page":{}}`, reason: api.NodeTrustSignalReasonDeviceRemoved},
		{name: "another 403", method: "GET", path: "/v1/status", status: 403, body: `{"code":"refused","kind":"node.trust-problem.v1"}`, none: true},
		{name: "a delta page that answered early", method: "POST", path: "/v1/mail/deltas", status: 200,
			body: `{"changes":[],"kind":"node-sync.mail-delta-page.v1","trustHeadChanged":true}`, reason: api.NodeTrustSignalReasonTrustHeadChanged},
		{name: "an ordinary delta page", method: "POST", path: "/v1/mail/deltas", status: 200, body: `{"changes":[]}`, none: true},
		{name: "a status head", method: "GET", path: "/v1/status", status: 200, body: status, reason: api.NodeTrustSignalReasonStatusHead,
			wantHeadDigest: digest},
		{name: "a status without a head", method: "GET", path: "/v1/status", status: 200,
			body: `{"kind":"node-sync.status-result.v1","revision":"0","state":"ready"}`, none: true},
		{name: "the monitor's own chain read", method: "GET", path: "/v1/trust/chain?after=genesis", status: 403,
			body: `{"code":"device-removed","kind":"node.trust-problem.v1"}`, none: true},
		{name: "a trust action's 401", method: "POST", path: "/v1/trust/commits", status: 401, body: `{}`, none: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			signal, ok := nodeTrustSignal(nodeclient.Request{Method: c.method, Path: c.path},
				nodeclient.Response{Status: c.status, Body: []byte(c.body)})
			if c.none {
				if ok {
					t.Fatalf("signalled %+v", signal)
				}
				return
			}
			if !ok || signal.Reason != c.reason {
				t.Fatalf("got %+v %v, want %s", signal, ok, c.reason)
			}
			if c.wantHeadDigest != "" && (signal.CommitDigest == nil || *signal.CommitDigest != c.wantHeadDigest ||
				*signal.Epoch != "1" || *signal.Revision != "2") {
				t.Fatalf("head %+v", signal)
			}
		})
	}
}

// End to end: a removed device's answer through the core's lane (any caller) is an event for the host.
func TestARemovedDevicesAnswerThroughTheLaneIsATrustSignal(t *testing.T) {
	w := newLaneWorld(t)
	w.node.Script(nodetest.Answer{Status: 403, Body: []byte(`{"code":"device-removed","kind":"node.trust-problem.v1"}`)})
	response := w.submit(proxyRequest("service", "GET", "/v1/status", nil, false))
	if !response.Ok || response.Result.NodeProxyRequestResult.Status != 403 {
		t.Fatalf("response = %+v", response)
	}
	event := w.events.waitFor(t, "a NodeTrustSignal", func(e api.EventEnvelope) bool { return e.Event.NodeTrustSignal != nil })
	if signal := event.Event.NodeTrustSignal; signal.Reason != api.NodeTrustSignalReasonDeviceRemoved || signal.NodeID == "" {
		t.Fatalf("signal = %+v", signal)
	}
}
