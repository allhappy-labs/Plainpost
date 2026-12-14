package sessionauth

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

// watchedBody records whether anything read it.
type watchedBody struct {
	reader io.Reader
	read   bool
}

func (body *watchedBody) Read(buffer []byte) (int, error) {
	body.read = true
	return body.reader.Read(buffer)
}

func (*watchedBody) Close() error { return nil }

// API-4: the middleware buffered up to 1 MiB of every request before it
// looked at the signed-request header. A request whose header is missing,
// malformed, for another Node or signed by no member is now answered 401
// with its body never read.
func TestMiddlewareRefusesAnUnsignedRequestWithoutReadingItsBody(t *testing.T) {
	fixture := newVerifierFixture(t)
	other := newKey(t)
	cases := map[string]func(*http.Request){
		"no header":      func(request *http.Request) { request.Header.Del(SignedRequestHeader) },
		"garbage header": func(request *http.Request) { request.Header.Set(SignedRequestHeader, "{") },
		"another node": func(request *http.Request) {
			fixture.resign(t, request, func(value *nodesession.SignedRequestV1) { value.NodeID = fixture.otherNode })
		},
		"wrong signer": func(request *http.Request) {
			value, err := DecodeSignedRequestHeader(request.Header.Get(SignedRequestHeader))
			if err != nil {
				t.Fatal(err)
			}
			value.Signature = signLowS(t, other, nodesession.RequestTranscript(value))
			header, err := EncodeSignedRequestHeader(value)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set(SignedRequestHeader, header)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			sequences := &recordingSequenceRepository{}
			dispatched := false
			handler := Middleware(fixture.verifier, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dispatched = true }))
			request := fixture.request(t, 1, "bound")
			body := &watchedBody{reader: bytes.NewReader(bytes.Repeat([]byte("x"), nodesession.MaxRequestBodyBytes))}
			request.Body = body
			mutate(request)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusUnauthorized || body.read || dispatched || sequences.sequence != 0 {
				t.Fatalf("status=%d bodyRead=%t dispatched=%t sequence=%d", response.Code, body.read, dispatched, sequences.sequence)
			}
		})
	}
}

// A signed request whose body isn't the one its header names is refused
// after the body is read, before anything is consumed or dispatched; the
// signed body is served, and an over-long body is 413.
func TestMiddlewareComparesTheBodyWithTheSignedDigestBeforeConsuming(t *testing.T) {
	fixture := newVerifierFixture(t)
	serve := func(request *http.Request) (*httptest.ResponseRecorder, *recordingSequenceRepository, string) {
		sequences := &recordingSequenceRepository{}
		var got string
		handler := Middleware(fixture.verifier, sequences)(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			raw, _ := io.ReadAll(request.Body)
			got = string(raw)
			writer.WriteHeader(http.StatusNoContent)
		}))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response, sequences, got
	}
	request := fixture.request(t, 1, "bound")
	request.Body = io.NopCloser(strings.NewReader("other"))
	if response, sequences, _ := serve(request); response.Code != http.StatusUnauthorized || sequences.sequence != 0 {
		t.Fatalf("tampered body: status=%d sequence=%d", response.Code, sequences.sequence)
	}
	if response, sequences, got := serve(fixture.middlewareRequest(t, 1, "bound")); response.Code != http.StatusNoContent || sequences.sequence != 1 || got != "bound" {
		t.Fatalf("signed body: status=%d sequence=%d body=%q", response.Code, sequences.sequence, got)
	}
	large := strings.Repeat("x", nodesession.MaxRequestBodyBytes+1)
	request = fixture.request(t, 1, large)
	request.Body = io.NopCloser(strings.NewReader(large))
	if response, sequences, _ := serve(request); response.Code != http.StatusRequestEntityTooLarge || sequences.sequence != 0 {
		t.Fatalf("over-long signed body: status=%d sequence=%d", response.Code, sequences.sequence)
	}
}

// The authority sees the header's candidate, not the body.
func TestVerifierAuthorizesFromTheHeaderAlone(t *testing.T) {
	fixture := newVerifierFixture(t)
	candidate, _, err := fixture.verifier.preflightHeader(fixture.request(t, 1, "bound"))
	if err != nil || candidate.Body != nil {
		t.Fatalf("preflightHeader = %v body=%v", err, candidate.Body)
	}
	if _, _, _, err := fixture.verifier.verifyCandidate(t.Context(), candidate); err != nil {
		t.Fatalf("verifyCandidate = %v", err)
	}
	if !bodyMatches(candidate.Signed, []byte("bound")) || bodyMatches(candidate.Signed, []byte("other")) {
		t.Fatal("bodyMatches")
	}
	if _, _, err := fixture.verifier.Preflight(fixture.request(t, 1, "bound"), []byte("other")); !errors.Is(err, ErrRejected) {
		t.Fatalf("Preflight with another body = %v", err)
	}
}
