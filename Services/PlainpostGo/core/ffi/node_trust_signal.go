package ffi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The lane's trust watch (P6-h2 review). With the lane in Go the host's trust monitor no longer sees the Node's
// answers, so the core tells it, per answer, what the Swift session's response observer read
// (NodeAccountTrustMonitor.observe; the Node-account design's §4.3 "apps sync the chain … when the head they see
// differs from theirs" and §6.3 "a 403 device-removed with a verified chain ends the session"): a NodeTrustSignal
// event for an application 401, a 403 device-removed trust problem, a delta page that answered early with
// trustHeadChanged, and every status answer's trust head (the host compares it with its own; the core holds no
// trust chain). The trust routes' own answers are left out: they are the monitor's own sync (and the trust actions),
// whose failures the monitor backs off itself; signalling on them would loop.

const (
	trustProblemKind   = "node.trust-problem.v1"
	deviceRemovedCode  = "device-removed"
	mailDeltasPath     = "/v1/mail/deltas"
	nodeStatusPath     = "/v1/status"
	trustRoutePrefix   = "/v1/trust/"
	trustHeadChangedOn = `"trustHeadChanged"`
)

// nodeTrustAnswered is the lane's Answered hook for nodeID's lane.
func (c *core) nodeTrustAnswered(nodeID identity.DeviceID) func(nodeclient.Request, nodeclient.Response) {
	return func(request nodeclient.Request, response nodeclient.Response) {
		signal, ok := nodeTrustSignal(request, response)
		if !ok {
			return
		}
		signal.NodeID = strings.ToLower(nodeID.String())
		c.emit(api.CoreEvent{NodeTrustSignal: &signal})
	}
}

// nodeTrustSignal is what one answer says about this device's trust, if anything.
func nodeTrustSignal(request nodeclient.Request, response nodeclient.Response) (api.NodeTrustSignal, bool) {
	path := request.Path
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	if strings.HasPrefix(path, trustRoutePrefix) {
		return api.NodeTrustSignal{}, false
	}
	switch {
	case response.Status == http.StatusUnauthorized:
		return api.NodeTrustSignal{Reason: api.NodeTrustSignalReasonUnauthorized}, true
	case response.Status == http.StatusForbidden:
		var problem struct {
			Kind string `json:"kind"`
			Code string `json:"code"`
		}
		if json.Unmarshal(response.Body, &problem) == nil && problem.Kind == trustProblemKind && problem.Code == deviceRemovedCode {
			return api.NodeTrustSignal{Reason: api.NodeTrustSignalReasonDeviceRemoved}, true
		}
	case response.Status == http.StatusOK && request.Method == http.MethodPost && path == mailDeltasPath:
		if !bytes.Contains(response.Body, []byte(trustHeadChangedOn)) {
			return api.NodeTrustSignal{}, false
		}
		var page struct {
			TrustHeadChanged bool `json:"trustHeadChanged"`
		}
		if json.Unmarshal(response.Body, &page) == nil && page.TrustHeadChanged {
			return api.NodeTrustSignal{Reason: api.NodeTrustSignalReasonTrustHeadChanged}, true
		}
	case response.Status == http.StatusOK && request.Method == http.MethodGet && path == nodeStatusPath:
		status, err := wire.DecodeStatusResult(response.Body)
		if err != nil || status.TrustHead == nil {
			return api.NodeTrustSignal{}, false
		}
		head := status.TrustHead
		return api.NodeTrustSignal{Reason: api.NodeTrustSignalReasonStatusHead,
			CommitDigest: &head.CommitDigest, Epoch: &head.Epoch, Revision: &head.Revision}, true
	}
	return api.NodeTrustSignal{}, false
}
