package clientapi

import (
	"net/http"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
)

// testClientHeader is the Plainpost-Client the route tests send: an Apple app at the Node's level.
var testClientHeader = "macos/1.0 protocol=" + strconv.Itoa(handshake.Level)

// newTestHTTPHandler is NewHTTPHandler behind the version handshake (HandshakeMiddleware), as the Node serves it:
// a request that names no client gets testClientHeader and handshake.MutationRecorded, as the apps send them.
func newTestHTTPHandler(dependencies HTTPDependencies) http.Handler {
	handler := HandshakeMiddleware(dependencies.Hosted.Multi, 0)(NewHTTPHandler(dependencies))
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get(handshake.ClientHeader) == "" {
			request.Header.Set(handshake.ClientHeader, testClientHeader)
			if request.Header.Get(handshake.FeaturesHeader) == "" {
				request.Header.Set(handshake.FeaturesHeader, handshake.MutationRecorded)
			}
		}
		handler.ServeHTTP(writer, request)
	})
}
