package clientapi

import (
	"context"
	"net/http"

	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
)

// Admitted is what the version handshake found for a request it served: the client its headers named, the Node's
// protocol level, and the lowest level the Node serves that client.
type Admitted struct {
	Client  handshake.Client
	Level   uint16
	Minimum uint16
}

type admittedKey struct{}

// HandshakeFrom is the request's handshake; false outside HandshakeMiddleware.
func HandshakeFrom(ctx context.Context) (Admitted, bool) {
	admitted, ok := ctx.Value(admittedKey{}).(Admitted)
	return admitted, ok
}

// WithHandshake returns ctx carrying admitted, as HandshakeMiddleware does for every request it serves.
func WithHandshake(ctx context.Context, admitted Admitted) context.Context {
	return context.WithValue(ctx, admittedKey{}, admitted)
}

// HandshakeMiddleware is the Node's side of the version handshake (protocol/handshake; team-foundations design
// §3.2), in front of the client routes. Every answer says the Node's level in Plainpost-Node. A request whose
// Plainpost-Client or Plainpost-Features cannot be read is invalid (400). A client below the lowest level the Node
// serves it, or one that sent no Plainpost-Client at all, is told to update (426, ReasonClientUpdateRequired with
// the minimum) and reaches no route. The headers are not signed: they choose between answers the session is
// entitled to anyway.
//
// hosted is the managed tier, which requires its own level of our Apple apps. level is the Node's protocol level;
// zero is handshake.Level, and a test names another to stand for a later Node.
func HandshakeMiddleware(hosted bool, level uint16) func(http.Handler) http.Handler {
	if level == 0 {
		level = handshake.Level
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set(handshake.NodeHeader, handshake.NodeValue(level))
			_, hasClient := request.Header[handshake.ClientHeader]
			client, admission, minimum := handshake.Admit(level, hosted, request.Header.Get(handshake.ClientHeader), hasClient, request.Header.Get(handshake.FeaturesHeader))
			switch admission {
			case handshake.InvalidRequest:
				writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
				return
			case handshake.ClientUpdateRequired:
				raw, err := EncodeProblemV1(Problem{Category: ProblemInvalidRequest, Reason: ReasonClientUpdateRequired, MinimumProtocol: minimum})
				if err != nil {
					writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
					return
				}
				writer.Header().Set("Content-Type", "application/problem+json")
				writer.WriteHeader(http.StatusUpgradeRequired)
				_, _ = writer.Write(raw)
				return
			}
			next.ServeHTTP(writer, request.WithContext(WithHandshake(request.Context(), Admitted{Client: client, Level: level, Minimum: minimum})))
		})
	}
}
