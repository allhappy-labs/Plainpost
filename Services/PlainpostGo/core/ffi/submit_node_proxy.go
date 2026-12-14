package ffi

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	gopath "path"
	"sort"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/transport"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
)

// NodeProxyRequest and NodeClientInvalidate (P6-t; phase 6 plan, decision 3): signed traffic the core
// doesn't own goes through its Node lane (node_lane.go), replacing NodeSessionBroker.proxy and
// sendCapturingSignedRequest. Writer only, submit only (a request waits on the host and the network).

// nodeLaneGate refuses a Node lane request a call or a reader core sent.
func (c *core) nodeLaneGate(submitted bool) *api.ResponseEnvelope {
	if !submitted {
		response := errorResponse(api.CoreErrorCodeUnsupportedRequest, "a Node lane request is submit only: pp_core_call never waits on the host or the network")
		return &response
	}
	if c.config.Role != api.CoreRoleWriter {
		response := errorResponse(api.CoreErrorCodeForbidden, "the Node lane runs in the writer core")
		return &response
	}
	return nil
}

func (c *core) nodeProxyRequest(ctx context.Context, request api.NodeProxyRequest) api.ResponseEnvelope {
	if !strings.HasPrefix(request.Path, "/") {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "path must start with /")
	}
	body, err := base64.StdEncoding.Strict().DecodeString(request.Body)
	if err != nil || len(body) > transport.MaxRequestBodyBytes {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "body must be standard base64 of at most 1 MiB")
	}
	// node-calendar-v1 is the core calendar engine's alone (phase 7, P7-d): neither host relays it.
	if isCalendarPath(request.Path) {
		return nodeLaneErrorResponse(nodeclient.ErrPathNotAllowed)
	}
	caller := nodeclient.CallerService
	if request.Caller == api.NodeProxyRequestCallerApp {
		caller = nodeclient.CallerApp
		// Refused before anything is asked of the host (NodeSessionBroker.proxy).
		if !session.AppAllows(string(request.Method), request.Path) {
			return nodeLaneErrorResponse(nodeclient.ErrPathNotAllowed)
		}
	}
	capture := request.CaptureDigest != nil && *request.CaptureDigest
	sess, err := c.nodeSession(ctx, request.NodeAccountID)
	if err != nil {
		return nodeLaneErrorResponse(err)
	}
	response, err := sess.Proxy(ctx, nodeclient.Request{Method: string(request.Method), Path: request.Path, Body: body, Caller: caller,
		CaptureDigest: capture})
	if err != nil {
		return nodeLaneErrorResponse(err)
	}
	result := api.NodeProxyRequestResult{Status: int64(response.Status), Headers: relayHeaders(response.Header),
		Body: base64.StdEncoding.EncodeToString(response.Body)}
	if capture {
		digest := encodeNodeDigest(response.SignedRequestDigest)
		result.SignedRequestDigest = &digest
	}
	return okResponse(api.Result{NodeProxyRequestResult: &result})
}

// nodeOverviewPaths are NodeOverview's reads, in its result's order.
var nodeOverviewPaths = [...]string{"/v1/status", "/v1/capabilities", "/v1/mail/accounts"}

// nodeOverview reads one membership's Node for the Sync Node page (#76): its status, capabilities and mail-account
// catalog on the lane of the client whose config names nodeID, as the app (the allow-list holds the three GETs). Each
// read answers or fails on its own; only cancellation fails the whole request.
func (c *core) nodeOverview(ctx context.Context, request api.NodeOverview) api.ResponseEnvelope {
	nodeID := strings.ToLower(request.NodeID)
	nodeAccount := c.nodeAccountFor(nodeID)
	if nodeAccount == "" {
		return errorResponse(api.CoreErrorCodeNodeUnavailable, "NodeOverview: no live membership's client serves this Node")
	}
	reads := [len(nodeOverviewPaths)]api.NodeOverviewRead{}
	failed := func(err error) api.NodeOverviewRead {
		failure, ok := nodeFailureOf(err)
		if !ok {
			failure = api.NodeFailureUnavailable
		}
		return api.NodeOverviewRead{Failure: &failure}
	}
	sess, err := c.nodeSession(ctx, nodeAccount)
	for i, path := range nodeOverviewPaths {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nodeLaneErrorResponse(ctxErr)
		}
		if err != nil {
			reads[i] = failed(err)
			continue
		}
		response, proxyErr := sess.Proxy(ctx, nodeclient.Request{Method: http.MethodGet, Path: path, Caller: nodeclient.CallerApp})
		if proxyErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nodeLaneErrorResponse(ctxErr)
			}
			reads[i] = failed(proxyErr)
			continue
		}
		status, body := int64(response.Status), base64.StdEncoding.EncodeToString(response.Body)
		reads[i] = api.NodeOverviewRead{Status: &status, Body: &body}
	}
	return okResponse(api.Result{NodeOverviewResult: &api.NodeOverviewResult{NodeID: nodeID, NodeAccountID: nodeAccount,
		Status: reads[0], Capabilities: reads[1], MailAccounts: reads[2]}})
}

// relayHeaders is wire.RelayHeaders (NodeSessionBroker.relay) as the result's sorted name/value list.
func relayHeaders(header http.Header) []api.NodeHeader {
	relayed := wire.RelayHeaders(header)
	names := make([]string, 0, len(relayed))
	for name := range relayed {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]api.NodeHeader, 0, len(names))
	for _, name := range names {
		out = append(out, api.NodeHeader{Name: name, Value: relayed[name]})
	}
	return out
}

func init() {
	registerSubmit(submitSpec{Kind: api.NodeProxyRequestKind, Has: func(r api.Request) bool { return r.NodeProxyRequest != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeLaneGate(submitted); refused != nil {
				return *refused
			}
			return c.nodeProxyRequest(ctx, *request.NodeProxyRequest)
		},
	})
	registerSubmit(submitSpec{Kind: api.NodeOverviewKind, Has: func(r api.Request) bool { return r.NodeOverview != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeLaneGate(submitted); refused != nil {
				return *refused
			}
			return c.nodeOverview(ctx, *request.NodeOverview)
		},
	})
	registerBounds("nodeOverview", func(r api.Request, b *bounds) {
		if o := r.NodeOverview; o != nil {
			b.text("nodeID", o.NodeID, api.NodeOverviewNodeIDMinLength, api.NodeOverviewNodeIDMaxLength)
		}
	})
	registerSubmit(submitSpec{Kind: api.NodeClientInvalidateKind, Has: func(r api.Request) bool { return r.NodeClientInvalidate != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeLaneGate(submitted); refused != nil {
				return *refused
			}
			c.invalidateNodeLanes()
			return okResponse(api.Result{NodeClientInvalidateResult: &api.NodeClientInvalidateResult{}})
		},
	})
}

// isCalendarPath reports whether path (its query aside) is in node-calendar-v1's /v1/calendar family. A path that
// doesn't unescape counts as one: it is refused, never judged by its raw bytes (R7).
func isCalendarPath(path string) bool {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	unescaped, err := url.PathUnescape(path)
	if err != nil {
		return true
	}
	path = unescaped
	path = gopath.Clean(path)
	return path == "/v1/calendar" || strings.HasPrefix(path, "/v1/calendar/")
}
