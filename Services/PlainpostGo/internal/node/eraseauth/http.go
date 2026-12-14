// Package eraseauth serves erase_authorization.v1: POST
// /v1/account/erase-authorization answers an admin device of the account
// (trust v2) with a fresh erase authorization the Node signs, naming that
// device (protocol/eraseauth). The device hands it on with an erase request,
// so a verifier that pins this Node's key knows an admin device asked. A
// member device is refused: erasing the tenant is an admin's act
// (team-foundations design §2.4).
package eraseauth

import (
	"bytes"
	"crypto/rand"
	"io"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/authz"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	protocol "github.com/allhappy-labs/plainpost/services/protocol/eraseauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// Path is the route.
	Path = "/v1/account/erase-authorization"
	// Capability is listed in /v1/capabilities by a Node that serves Path.
	Capability = "erase_authorization.v1"
)

// wantRequestBody is the only body the route accepts.
var wantRequestBody = []byte(`{"kind":"` + protocol.RequestKind + `"}`)

// IsRoute reports whether path is the route NewHTTPHandler serves.
func IsRoute(path string) bool { return path == Path }

// NewHTTPHandler serves Path, signing with keys at now(). It must run behind
// the session middleware, which installs the principal of an authenticated
// device with its role (removed and unknown devices never reach it); only an
// admin's is answered. It logs nothing.
func NewHTTPHandler(keys accounttrust.NodeKeys, now func() time.Time) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Cache-Control", "no-store")
		principal, ok := sessionauth.PrincipalFromContext(request.Context())
		if !ok || principal.NodeID != keys.NodeID {
			writeProblem(writer, http.StatusForbidden, clientapi.ProblemUnauthorized)
			return
		}
		switch {
		case request.URL.Path == Path && request.Method == http.MethodPost:
			// The policy point (clientapi.AuthorizeHTTP) refused a member already; the
			// handler keeps to the same matrix wherever it is mounted.
			if !authz.Decide(authz.Device(principal), authz.ActTenantErase, authz.Resource{}) {
				writeProblem(writer, http.StatusForbidden, clientapi.ProblemUnauthorized)
				return
			}
			serveAuthorization(writer, request, keys, principal.ClientID, now)
		case request.URL.Path == Path:
			writer.Header().Set("Allow", http.MethodPost)
			writeProblem(writer, http.StatusMethodNotAllowed, clientapi.ProblemInvalidRequest)
		default:
			writeProblem(writer, http.StatusNotFound, clientapi.ProblemInvalidRequest)
		}
	})
}

func serveAuthorization(writer http.ResponseWriter, request *http.Request, keys accounttrust.NodeKeys, requester identity.DeviceID, now func() time.Time) {
	if request.URL.RawQuery != "" || request.URL.ForceQuery {
		writeProblem(writer, http.StatusBadRequest, clientapi.ProblemInvalidRequest)
		return
	}
	if values := request.Header.Values("Content-Type"); len(values) != 1 || values[0] != "application/json" {
		writeProblem(writer, http.StatusUnsupportedMediaType, clientapi.ProblemInvalidRequest)
		return
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, int64(len(wantRequestBody))+1))
	if err != nil || !bytes.Equal(body, wantRequestBody) {
		writeProblem(writer, http.StatusBadRequest, clientapi.ProblemInvalidRequest)
		return
	}
	if now == nil {
		writeProblem(writer, http.StatusServiceUnavailable, clientapi.ProblemUnavailable)
		return
	}
	document, err := protocol.Issue(keys.NodeID, requester, keys.SigningPublic(), now(), rand.Reader, keys.Sign)
	if err != nil {
		writeProblem(writer, http.StatusServiceUnavailable, clientapi.ProblemUnavailable)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(document)
}

func writeProblem(writer http.ResponseWriter, status int, category clientapi.NodeSyncProblem) {
	raw, err := clientapi.EncodeProblemV1(clientapi.Problem{Category: category})
	if err != nil {
		return
	}
	writer.Header().Set("Content-Type", "application/problem+json")
	writer.WriteHeader(status)
	_, _ = writer.Write(raw)
}
