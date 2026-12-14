package ffi

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// DebugRouteNodeToHost (debugHooks only; P6-h1): the iPhone app's DEBUG fixture Sync Node (DebugTwoAccountNodeSender)
// runs in Swift, so a core told to route its host sends this core's Node requests for https://<host> to the host as
// DebugNodeHTTP host requests instead of dialling. Custody, signing, the lane and settling are the real ones; only the
// wire is the host's. The route is per core and must be set before the lanes' transport is made (the first Node
// request); a later one changes nothing for the lanes already made.

var debugNodeRoutes sync.Map // *core → string (the fixture Node's host, lower case)

// debugNodeHostWrap is the lanes' transport wrapper for a core with a debug route, nil without one.
func (c *core) debugNodeHostWrap() func(http.RoundTripper) http.RoundTripper {
	value, ok := debugNodeRoutes.Load(c)
	if !ok {
		return nil
	}
	host := value.(string)
	return func(next http.RoundTripper) http.RoundTripper {
		return debugNodeRoundTripper{c: c, host: host, next: next}
	}
}

type debugNodeRoundTripper struct {
	c    *core
	host string
	next http.RoundTripper
}

func (t debugNodeRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if !strings.EqualFold(request.URL.Hostname(), t.host) {
		return t.next.RoundTrip(request)
	}
	var body []byte
	if request.Body != nil {
		read, err := io.ReadAll(request.Body)
		_ = request.Body.Close()
		if err != nil {
			return nil, err
		}
		body = read
	}
	headers := []api.NodeHeader{}
	for name, values := range request.Header {
		for _, value := range values {
			if len(headers) < 64 {
				headers = append(headers, api.NodeHeader{Name: name, Value: value})
			}
		}
	}
	ctx := request.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	response, err := t.c.askHostContext(ctx, api.HostRequest{HostDebugNodeHTTP: &api.HostDebugNodeHTTP{
		Method: request.Method, Path: request.URL.RequestURI(), Headers: headers,
		Body: base64.StdEncoding.EncodeToString(body),
	}})
	if err != nil {
		return nil, err
	}
	answer := response.Result.HostDebugNodeHTTPResult
	decoded, err := base64.StdEncoding.DecodeString(answer.Body)
	if err != nil {
		return nil, errors.New("DebugNodeHTTP: the host's body isn't base64")
	}
	header := http.Header{}
	for _, h := range answer.Headers {
		header.Add(h.Name, h.Value)
	}
	return &http.Response{
		Status: http.StatusText(int(answer.Status)), StatusCode: int(answer.Status),
		Proto: "HTTP/2.0", ProtoMajor: 2, Header: header,
		Body: io.NopCloser(bytes.NewReader(decoded)), ContentLength: int64(len(decoded)), Request: request,
	}, nil
}

func init() {
	registerSubmit(submitSpec{Kind: api.DebugRouteNodeToHostKind, Has: func(r api.Request) bool { return r.DebugRouteNodeToHost != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			host := strings.ToLower(strings.TrimSpace(request.DebugRouteNodeToHost.Host))
			if name, _, err := net.SplitHostPort(host); err == nil {
				host = name // a host with its port names the same Node
			}
			if host == "" {
				return errorResponse(api.CoreErrorCodeInvalidRequest, "DebugRouteNodeToHost needs a host")
			}
			debugNodeRoutes.Store(c, host)
			return okResponse(api.Result{Accepted: &api.Accepted{}})
		},
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostDebugNodeHTTPKind,
		Has:       func(r api.HostRequest) bool { return r.HostDebugNodeHTTP != nil },
		HasResult: func(r api.HostResult) bool { return r.HostDebugNodeHTTPResult != nil },
	})
}
