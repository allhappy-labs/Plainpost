package sessionauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

type RequestVerifier interface {
	Verify(*http.Request, []byte) (Principal, uint64, [32]byte, error)
}

type principalContextKey struct{}

// Middleware authenticates the complete reflected request and consumes its
// sequence before the application can observe its body or principal.
func Middleware(verifier RequestVerifier, sequences SequenceRepository) func(http.Handler) http.Handler {
	return MiddlewareWithRemoval(verifier, sequences, nil)
}

// RemovalResponder answers an authentic request from a removed device. The
// principal names the device; digest is the request transcript's digest.
type RemovalResponder func(writer http.ResponseWriter, request *http.Request, principal Principal, digest [32]byte)

// MiddlewareWithRemoval is Middleware that hands an authentic request from a
// removed device to removed instead of answering 401. A nil removed answers
// 401, as Middleware does.
func MiddlewareWithRemoval(verifier RequestVerifier, sequences SequenceRepository, removed RemovalResponder) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if verifier == nil || sequences == nil || request == nil {
				writeProblem(writer, http.StatusUnauthorized, "node-auth-rejected")
				return
			}
			if header, ok := verifier.(*Verifier); ok && header != nil {
				serveHeaderFirst(writer, request, header, sequences, removed, next)
				return
			}
			body, err := readBoundedBody(request.Body)
			if err != nil {
				writeProblem(writer, http.StatusRequestEntityTooLarge, "node-request-too-large")
				return
			}
			dispatch := func(principal Principal, consumed error) {
				if consumed != nil {
					writeConsumeProblem(writer, consumed)
					return
				}
				request.Body = io.NopCloser(bytes.NewReader(body))
				next.ServeHTTP(writer, request.WithContext(context.WithValue(request.Context(), principalContextKey{}, principal)))
			}
			// The trust head the authority read last accepts the request: one
			// statement checks that it is still the stored head and consumes
			// the sequence. A changed head consumed nothing; the request is
			// then decided against the stored head as below.
			if kept, ok := verifier.(keptVerifier); ok {
				if stamped, ok := sequences.(StampedSequences); ok {
					if principal, sequence, digest, stamp, ok := kept.VerifyKept(request, body); ok {
						consumed := stamped.ConsumeUnderTrust(request.Context(), principal, sequence, digest, stamp)
						if !errors.Is(consumed, ErrTrustHeadChanged) {
							dispatch(principal, consumed)
							return
						}
					}
				}
			}
			principal, sequence, digest, err := verifier.Verify(request, body)
			decide(writer, request, sequences, removed, dispatch, principal, sequence, digest, err)
		})
	}
}

// serveHeaderFirst is the middleware for the Node's own Verifier. The
// signed-request header, its signature over the transcript (which covers
// the header's BodySHA256, not the body) and the client's membership are
// checked before the body is read: a request without a valid signature is
// answered 401 and its body never buffered. Only then is the body read,
// under the 1 MiB bound, and compared with BodySHA256 before anything is
// consumed, reconciled or dispatched.
func serveHeaderFirst(writer http.ResponseWriter, request *http.Request, verifier *Verifier, sequences SequenceRepository, removed RemovalResponder, next http.Handler) {
	candidate, _, err := verifier.preflightHeader(request)
	if err != nil {
		writeProblem(writer, http.StatusUnauthorized, "node-auth-rejected")
		return
	}
	ctx := request.Context()
	stamped, isStamped := sequences.(StampedSequences)
	var keptPrincipal Principal
	var keptSequence uint64
	var keptDigest [32]byte
	var keptStamp TrustStamp
	kept := false
	if isStamped {
		keptPrincipal, keptSequence, keptDigest, keptStamp, kept = verifier.verifyKeptCandidate(ctx, candidate)
	}
	var principal Principal
	var sequence uint64
	var digest [32]byte
	if !kept {
		principal, sequence, digest, err = verifier.verifyCandidate(ctx, candidate)
		if err != nil && !errors.Is(err, ErrDeviceRemoved) && !errors.Is(err, ErrRequestStale) && !errors.Is(err, ErrSequenceUnavailable) {
			// A definite rejection: the body is never read.
			writeProblem(writer, http.StatusUnauthorized, "node-auth-rejected")
			return
		}
	}
	body, readErr := readBoundedBody(request.Body)
	if readErr != nil {
		writeProblem(writer, http.StatusRequestEntityTooLarge, "node-request-too-large")
		return
	}
	if !bodyMatches(candidate.Signed, body) {
		writeProblem(writer, http.StatusUnauthorized, "node-auth-rejected")
		return
	}
	dispatch := func(principal Principal, consumed error) {
		if consumed != nil {
			writeConsumeProblem(writer, consumed)
			return
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(writer, request.WithContext(context.WithValue(ctx, principalContextKey{}, principal)))
	}
	if kept {
		// As in the body-first path: the kept head accepts the request in
		// one statement, or, if the head changed, the stored head decides.
		consumed := stamped.ConsumeUnderTrust(ctx, keptPrincipal, keptSequence, keptDigest, keptStamp)
		if !errors.Is(consumed, ErrTrustHeadChanged) {
			dispatch(keptPrincipal, consumed)
			return
		}
		principal, sequence, digest, err = verifier.verifyCandidate(ctx, candidate)
	}
	decide(writer, request, sequences, removed, dispatch, principal, sequence, digest, err)
}

// decide answers a request whose signature the verifier has judged: err is
// Verify's verdict for principal, sequence and transcript digest.
func decide(writer http.ResponseWriter, request *http.Request, sequences SequenceRepository, removed RemovalResponder, dispatch func(Principal, error), principal Principal, sequence uint64, digest [32]byte, err error) {
	if errors.Is(err, ErrDeviceRemoved) && removed != nil {
		// The request is authentic but its device is out. It never reaches
		// the application and consumes no sequence.
		removed(writer, request, principal, digest)
		return
	}
	if errors.Is(err, ErrSequenceUnavailable) {
		// Current authority was not able to determine authentication. This
		// is pre-consumption uncertainty, so preserve the client's pending
		// reservation and do not attempt stale reconciliation.
		writeProblem(writer, http.StatusServiceUnavailable, "node-sequence-unavailable")
		return
	}
	if errors.Is(err, ErrRequestStale) {
		// Exact reconciliation happens only after the complete request,
		// including its signature transcript, has authenticated. It is a
		// read-only verdict: stale unconsumed requests remain rejected and
		// can never reach the application.
		if err := sequences.Reconcile(request.Context(), principal, sequence, digest); err != nil {
			if errors.Is(err, ErrSequenceAlreadyConsumed) {
				writeProblem(writer, http.StatusConflict, "node-sequence-consumed")
				return
			}
			if errors.Is(err, ErrSequenceRejected) {
				writeProblem(writer, http.StatusUnauthorized, "node-auth-rejected")
				return
			}
			writeProblem(writer, http.StatusServiceUnavailable, "node-sequence-unavailable")
			return
		}
		writeProblem(writer, http.StatusUnauthorized, "node-auth-rejected")
		return
	}
	if err != nil {
		writeProblem(writer, http.StatusUnauthorized, "node-auth-rejected")
		return
	}
	dispatch(principal, sequences.Consume(request.Context(), principal, sequence, digest))
}

// keptVerifier is a RequestVerifier that can verify against the
// authority's kept trust head (Verifier.VerifyKept).
type keptVerifier interface {
	VerifyKept(*http.Request, []byte) (Principal, uint64, [32]byte, TrustStamp, bool)
}

// writeConsumeProblem answers a request whose sequence was not consumed.
func writeConsumeProblem(writer http.ResponseWriter, err error) {
	if errors.Is(err, ErrSequenceAlreadyConsumed) {
		writeProblem(writer, http.StatusConflict, "node-sequence-consumed")
		return
	}
	if errors.Is(err, ErrSequenceRejected) {
		// Only an authenticated, fresh request reaches Consume, so the
		// position is disclosed only to the stream's own client.
		var rejection SequenceRejection
		if errors.As(err, &rejection) && rejection.Last > 0 {
			writer.Header().Set(LastSequenceHeader, strconv.FormatUint(rejection.Last, 10))
		}
		writeProblem(writer, http.StatusConflict, "node-sequence-rejected")
		return
	}
	// A storage error can occur after an ambiguous database outcome; it is
	// neither authentication rejection nor evidence that the request was
	// dispatched. Clients retain their reservation.
	writeProblem(writer, http.StatusServiceUnavailable, "node-sequence-unavailable")
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	value, ok := ctx.Value(principalContextKey{}).(Principal)
	return value, ok
}

func readBoundedBody(body io.ReadCloser) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	defer body.Close()
	reader := io.LimitReader(body, nodesession.MaxRequestBodyBytes+1)
	value, err := io.ReadAll(reader)
	if err != nil || len(value) > nodesession.MaxRequestBodyBytes {
		return nil, ErrRejected
	}
	return value, nil
}

func writeProblem(writer http.ResponseWriter, status int, category string) {
	// Deliberately record only the fixed problem category. Request bytes,
	// identities, signatures, and credentials are untrusted private material.
	slog.Debug("sync node request rejected", "category", category)
	writer.Header().Set("Content-Type", "application/problem+json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
	}{Type: "urn:plainpost:" + category, Status: status})
}

// WithPrincipalForTesting installs principal as the middleware does; only
// handler tests in other packages use it.
func WithPrincipalForTesting(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}
