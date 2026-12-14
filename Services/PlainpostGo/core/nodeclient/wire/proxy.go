package wire

import (
	"net/http"
	"sort"
	"strings"
)

// The app-to-service Node proxy's bounds (PlainpostNodeSessionLimits,
// Sources/PlainpostServiceIPC/PlainpostNodeSessionMessages.swift:6–14), kept for NodeProxyRequest.
const (
	MaxProxyMethodBytes        = 16      // maximumMethodBytes (:7)
	MaxProxyPathBytes          = 2048    // maximumPathBytes (:8)
	MaxProxyRequestBodyBytes   = 1 << 20 // maximumRequestBodyBytes (:9), the session transport's own cap
	MaxProxyResponseBodyBytes  = 8 << 20 // maximumResponseBodyBytes (:11), the calendar window class
	MaxRelayedHeaders          = 64      // maximumResponseHeaderCount (:12)
	MaxRelayedHeaderFieldBytes = 8192    // maximumResponseHeaderFieldBytes (:13), a name or a value
)

// ValidProxyMethod is PlainpostNodeSessionRequest.validMethod (:49–52): 1…16 ASCII capitals.
func ValidProxyMethod(method string) bool {
	if method == "" || len(method) > MaxProxyMethodBytes {
		return false
	}
	for index := 0; index < len(method); index++ {
		if method[index] < 'A' || method[index] > 'Z' {
			return false
		}
	}
	return true
}

// ValidProxyPath is PlainpostNodeSessionRequest.validPath (:54–60): 1…2048 bytes, starting with "/",
// printable ASCII without space.
func ValidProxyPath(path string) bool {
	if path == "" || len(path) > MaxProxyPathBytes || path[0] != '/' {
		return false
	}
	for index := 0; index < len(path); index++ {
		if path[index] <= 32 || path[index] >= 127 {
			return false
		}
	}
	return true
}

// RelayHeaders is NodeSessionBroker.relay's header rule (NodeSessionBroker.swift:485–493): names in
// sorted order, the first MaxRelayedHeaders kept, an empty name or a name or value over
// MaxRelayedHeaderFieldBytes skipped (and not counted).
//
// Names are lower-cased, as the Node's HTTP/2 answer carries them and URLSession presents them (the
// Swift session transport matches names without case for that reason); a name repeated on the wire
// is joined with ", ", as HTTPURLResponse.allHeaderFields joins repeated fields.
func RelayHeaders(header http.Header) map[string]string {
	joined := map[string]string{}
	for name, values := range header {
		key := strings.ToLower(name)
		if existing, ok := joined[key]; ok {
			joined[key] = existing + ", " + strings.Join(values, ", ")
			continue
		}
		joined[key] = strings.Join(values, ", ")
	}
	keys := make([]string, 0, len(joined))
	for key := range joined {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := map[string]string{}
	for _, key := range keys {
		if len(out) >= MaxRelayedHeaders {
			break
		}
		value := joined[key]
		if key == "" || len(key) > MaxRelayedHeaderFieldBytes || len(value) > MaxRelayedHeaderFieldBytes {
			continue
		}
		out[key] = value
	}
	return out
}
