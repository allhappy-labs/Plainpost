package centrallink

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

// Route paths.
const (
	ChallengePath     = "/v1/central/link-challenge"
	LinkPath          = "/v1/central/link"
	DeletionOrderPath = "/v1/central/link/deletion-order"
	PushTokenPath     = "/v1/devices/self/push-token"
	// ProblemUnknownHead is the push-token route's 409 when the token's head
	// is not one the Node holds.
	ProblemUnknownHead = "unknown-head"
	maxRequestBytes    = 16 * 1024
)

// IsRoute reports whether path is one of the routes NewHTTPHandler serves.
func IsRoute(path string) bool {
	return path == ChallengePath || path == LinkPath || path == DeletionOrderPath || path == PushTokenPath
}

// NewHTTPHandler serves the Central link routes. It must run behind the
// session middleware, which installs the principal (removed and unknown
// devices never reach it).
func NewHTTPHandler(manager *Manager) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		principal, ok := sessionauth.PrincipalFromContext(request.Context())
		if !ok || manager == nil {
			writeProblem(writer, http.StatusServiceUnavailable, linkwire.ProblemUnavailable)
			return
		}
		if request.URL.RawQuery != "" {
			writeProblem(writer, http.StatusBadRequest, linkwire.ProblemInvalid)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, maxRequestBytes))
		if err != nil {
			writeProblem(writer, http.StatusRequestEntityTooLarge, linkwire.ProblemInvalid)
			return
		}
		ctx := request.Context()
		switch {
		case request.URL.Path == ChallengePath && request.Method == http.MethodPost:
			if len(body) != 0 {
				writeProblem(writer, http.StatusBadRequest, linkwire.ProblemInvalid)
				return
			}
			result, err := manager.Challenge(ctx, principal)
			if err != nil {
				writeError(writer, err)
				return
			}
			writeDocument(writer, result.Encode)
		case request.URL.Path == LinkPath && request.Method == http.MethodPut:
			install, err := linkwire.DecodeLinkInstall(body)
			if err != nil {
				writeProblem(writer, http.StatusBadRequest, linkwire.ProblemInvalid)
				return
			}
			state, err := manager.Install(ctx, principal, install)
			if err != nil {
				writeError(writer, err)
				return
			}
			writeDocument(writer, func() ([]byte, error) { return linkwire.EncodeLinkState(state) })
		case request.URL.Path == LinkPath && request.Method == http.MethodDelete:
			if len(body) != 0 {
				writeProblem(writer, http.StatusBadRequest, linkwire.ProblemInvalid)
				return
			}
			if _, _, err := manager.appMember(ctx, principal); err != nil {
				writeError(writer, err)
				return
			}
			state, err := manager.TurnOff(ctx)
			if err != nil {
				writeError(writer, err)
				return
			}
			writeDocument(writer, func() ([]byte, error) { return linkwire.EncodeLinkState(state) })
		case request.URL.Path == DeletionOrderPath && request.Method == http.MethodPost:
			if len(body) != 0 {
				writeProblem(writer, http.StatusBadRequest, linkwire.ProblemInvalid)
				return
			}
			result, err := manager.DeletionOrder(ctx, principal)
			if err != nil {
				writeError(writer, err)
				return
			}
			writeDocument(writer, result.Encode)
		case request.URL.Path == PushTokenPath && request.Method == http.MethodPut:
			token, err := linkwire.DecodePushToken(body)
			if err != nil {
				writeProblem(writer, http.StatusBadRequest, linkwire.ProblemInvalid)
				return
			}
			state, err := manager.PutPushToken(ctx, principal, token)
			if err != nil {
				writeError(writer, err)
				return
			}
			writeDocument(writer, func() ([]byte, error) { return linkwire.EncodePushTokenResult(state) })
		case request.URL.Path == PushTokenPath && request.Method == http.MethodDelete:
			if len(body) != 0 {
				writeProblem(writer, http.StatusBadRequest, linkwire.ProblemInvalid)
				return
			}
			if err := manager.DeletePushToken(ctx, principal); err != nil {
				writeError(writer, err)
				return
			}
			writer.WriteHeader(http.StatusNoContent)
		case IsRoute(request.URL.Path):
			writer.Header().Set("Allow", allowed(request.URL.Path))
			writeProblem(writer, http.StatusMethodNotAllowed, linkwire.ProblemInvalid)
		default:
			writeProblem(writer, http.StatusNotFound, linkwire.ProblemNotFound)
		}
	})
}

func allowed(path string) string {
	switch path {
	case LinkPath, PushTokenPath:
		return "PUT, DELETE"
	default:
		return "POST"
	}
}

func writeDocument(writer http.ResponseWriter, encode func() ([]byte, error)) {
	document, err := encode()
	if err != nil {
		writeProblem(writer, http.StatusServiceUnavailable, linkwire.ProblemUnavailable)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	_, _ = writer.Write(document)
}

func writeError(writer http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotMember):
		writeProblem(writer, http.StatusForbidden, linkwire.ProblemUnauthorized)
	case errors.Is(err, ErrCentralMismatch):
		writeProblem(writer, http.StatusConflict, linkwire.ProblemCentralMismatch)
	case errors.Is(err, ErrChallenge):
		writeProblem(writer, http.StatusGone, linkwire.ProblemExpired)
	case errors.Is(err, ErrLinkInvalid):
		writeProblem(writer, http.StatusUnprocessableEntity, linkwire.ProblemInvalid)
	case errors.Is(err, ErrPlatform):
		writeProblem(writer, http.StatusUnprocessableEntity, linkwire.ProblemPlatform)
	case errors.Is(err, ErrUnknownHead):
		writeProblem(writer, http.StatusConflict, ProblemUnknownHead)
	case errors.Is(err, ErrNoLink):
		writeProblem(writer, http.StatusNotFound, linkwire.ProblemNoLink)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeProblem(writer, http.StatusServiceUnavailable, linkwire.ProblemUnavailable)
	default:
		writeProblem(writer, http.StatusServiceUnavailable, linkwire.ProblemUnavailable)
	}
}

func writeProblem(writer http.ResponseWriter, status int, code string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_, _ = writer.Write(linkwire.EncodeProblem(linkwire.NodeProblemKind, code))
}
