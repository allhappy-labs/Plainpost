package sessionauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

func TestSignedRequestMiddlewareVerifiesAndConsumesBeforeApplicationBody(t *testing.T) {
	principal := testPrincipal(t)
	verifier := verifierFunc(func(request *http.Request, body []byte) (Principal, uint64, [32]byte, error) {
		if string(body) != "bound" || request.Method != http.MethodPost || request.URL.RequestURI() != "/v1/messages?after=1" {
			return Principal{}, 0, [32]byte{}, ErrRejected
		}
		return principal, 1, sha256.Sum256([]byte("canonical request transcript")), nil
	})
	sequences := &recordingSequenceRepository{}
	called := false
	handler := Middleware(verifier, sequences)(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		called = true
		if got, ok := PrincipalFromContext(request.Context()); !ok || got != principal {
			t.Fatal("verified principal missing from request context")
		}
		body, err := io.ReadAll(request.Body)
		if err != nil || string(body) != "bound" {
			t.Fatalf("application body = %q, %v", body, err)
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages?after=1", bytes.NewBufferString("bound"))
	request.Header.Set(SignedRequestHeader, "envelope")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if !called || response.Code != http.StatusNoContent || sequences.sequence != 1 {
		t.Fatalf("called=%t status=%d sequence=%d", called, response.Code, sequences.sequence)
	}
}

func TestSignedRequestMiddlewareReturnsConflictOnlyForExactConsumedRequest(t *testing.T) {
	fixture := loadMiddlewareDispositionFixture(t)
	principal := testPrincipal(t)
	digest := sha256.Sum256([]byte("canonical request transcript"))
	verifier := verifierFunc(func(*http.Request, []byte) (Principal, uint64, [32]byte, error) {
		return principal, 1, digest, nil
	})
	sequences := &recordingSequenceRepository{err: ErrSequenceAlreadyConsumed}
	dispatched := false
	handler := Middleware(verifier, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dispatched = true }))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages", nil))
	if dispatched || response.Code != fixture.ExactConsumed.Status || response.Body.String() != middlewareProblemJSON(fixture.ExactConsumed) {
		t.Fatalf("dispatched=%t status=%d body=%q", dispatched, response.Code, response.Body.String())
	}
}

func TestSignedRequestMiddlewareClosedPreConsumptionProblemsDoNotDispatchOrConsume(t *testing.T) {
	fixture := loadMiddlewareDispositionFixture(t)
	for _, test := range []struct {
		name          string
		verifier      RequestVerifier
		sequenceError error
		problem       middlewareProblemFixture
		wantSequence  uint64
	}{
		{"auth-rejected", verifierFunc(func(*http.Request, []byte) (Principal, uint64, [32]byte, error) {
			return Principal{}, 0, [32]byte{}, ErrRejected
		}), nil, fixture.closed("auth-rejected"), 0},
		{"sequence-rejected", verifierFunc(func(_ *http.Request, _ []byte) (Principal, uint64, [32]byte, error) {
			return testPrincipal(t), 1, [32]byte{}, nil
		}), ErrSequenceRejected, fixture.closed("sequence-rejected"), 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			sequences := &recordingSequenceRepository{err: test.sequenceError}
			handler := Middleware(test.verifier, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "https://node.example/v1/probe", nil))
			if called || response.Code != test.problem.Status || response.Body.String() != middlewareProblemJSON(test.problem) || sequences.sequence != test.wantSequence {
				t.Fatalf("called=%t status=%d body=%q sequence=%d", called, response.Code, response.Body.String(), sequences.sequence)
			}
		})
	}
}

func TestSignedRequestMiddlewareRequestTooLargeDoesNotDispatchOrVerify(t *testing.T) {
	fixture := loadMiddlewareDispositionFixture(t)
	called := false
	handler := Middleware(verifierFunc(func(*http.Request, []byte) (Principal, uint64, [32]byte, error) {
		t.Fatal("oversized request reached verifier")
		return Principal{}, 0, [32]byte{}, ErrRejected
	}), &recordingSequenceRepository{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages", bytes.NewReader(make([]byte, nodesession.MaxRequestBodyBytes+1))))
	problem := fixture.closed("request-too-large")
	if called || response.Code != problem.Status || response.Body.String() != middlewareProblemJSON(problem) {
		t.Fatalf("called=%t status=%d body=%q", called, response.Code, response.Body.String())
	}
}

func TestSignedRequestMiddlewareLeavesPostDispatchResponsesUntouchedAfterConsumption(t *testing.T) {
	fixture := loadMiddlewareDispositionFixture(t)
	for _, test := range fixture.PostDispatchExamples {
		t.Run(test.Name, func(t *testing.T) {
			sequences := &recordingSequenceRepository{}
			dispatched := false
			handler := Middleware(verifierFunc(func(*http.Request, []byte) (Principal, uint64, [32]byte, error) {
				return testPrincipal(t), 1, [32]byte{}, nil
			}), sequences)(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				dispatched = true
				writer.WriteHeader(test.Status)
			}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages", nil))
			if !dispatched || sequences.sequence != 1 || response.Code != test.Status {
				t.Fatalf("dispatched=%t sequence=%d status=%d", dispatched, sequences.sequence, response.Code)
			}
		})
	}
}

func TestSignedRequestMiddlewareMarksSequenceStoreFailureAsPreConsumptionUncertain(t *testing.T) {
	fixture := loadMiddlewareDispositionFixture(t)
	dispatched := false
	handler := Middleware(verifierFunc(func(*http.Request, []byte) (Principal, uint64, [32]byte, error) {
		return testPrincipal(t), 1, [32]byte{}, nil
	}), &recordingSequenceRepository{err: errors.New("database unavailable")})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dispatched = true }))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages", nil))
	if dispatched || response.Code != fixture.PreConsumptionUncertain.Status || response.Body.String() != middlewareProblemJSON(fixture.PreConsumptionUncertain) {
		t.Fatalf("dispatched=%t status=%d body=%q", dispatched, response.Code, response.Body.String())
	}
}

// A delayed retry must be signature-authenticated before its stale timestamp
// can reconcile the exact durable consumption. This keeps a lost response
// recoverable after the request window without reopening stale dispatch.
func TestSignedRequestMiddlewareReconcilesOnlyExactAuthenticatedStaleRequest(t *testing.T) {
	fixture := newVerifierFixture(t)
	sequences := NewSequenceWindow()
	request := fixture.middlewareRequest(t, 1, "bound")
	initialDispatches := 0
	Middleware(fixture.verifier, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		initialDispatches++
	})).ServeHTTP(httptest.NewRecorder(), request)
	if initialDispatches != 1 {
		t.Fatalf("initial dispatches = %d, want 1", initialDispatches)
	}

	stale := verifierAt(t, fixture, fixture.now.Add(6*time.Minute))
	response := httptest.NewRecorder()
	dispatched := false
	Middleware(stale, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		dispatched = true
	})).ServeHTTP(response, fixture.middlewareRequest(t, 1, "bound"))
	problem := loadMiddlewareDispositionFixture(t).ExactConsumed
	if dispatched || response.Code != problem.Status || response.Body.String() != middlewareProblemJSON(problem) {
		t.Fatalf("stale exact dispatched=%t status=%d body=%q", dispatched, response.Code, response.Body.String())
	}

	for name, mutate := range map[string]func(*http.Request, []byte){
		"body": func(_ *http.Request, body []byte) { body[0] ^= 1 },
		"path": func(request *http.Request, _ []byte) { request.URL.Path = "/v1/other" },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := fixture.middlewareRequest(t, 1, "bound")
			body := []byte("bound")
			mutate(candidate, body)
			candidate.Body = io.NopCloser(bytes.NewReader(body))
			response := httptest.NewRecorder()
			Middleware(stale, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("mutated stale request dispatched")
			})).ServeHTTP(response, candidate)
			if response.Code != http.StatusUnauthorized || response.Body.String() != middlewareProblemJSON(loadMiddlewareDispositionFixture(t).closed("auth-rejected")) {
				t.Fatalf("mutated stale status=%d body=%q", response.Code, response.Body.String())
			}
		})
	}
}

func TestSignedRequestMiddlewareRejectsStaleUnconsumedRequestWithoutDispatch(t *testing.T) {
	fixture := newVerifierFixture(t)
	stale := verifierAt(t, fixture, fixture.now.Add(6*time.Minute))
	sequences := NewSequenceWindow()
	request := fixture.middlewareRequest(t, 1, "bound")
	response := httptest.NewRecorder()
	dispatched := false
	Middleware(stale, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		dispatched = true
	})).ServeHTTP(response, request)
	if dispatched || response.Code != http.StatusUnauthorized || response.Body.String() != middlewareProblemJSON(loadMiddlewareDispositionFixture(t).closed("auth-rejected")) {
		t.Fatalf("stale unconsumed dispatched=%t status=%d body=%q", dispatched, response.Code, response.Body.String())
	}

	freshDispatches := 0
	Middleware(fixture.verifier, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		freshDispatches++
	})).ServeHTTP(httptest.NewRecorder(), fixture.middlewareRequest(t, 1, "bound"))
	if freshDispatches != 1 {
		t.Fatalf("stale reconciliation consumed unconsumed sequence; fresh dispatches=%d", freshDispatches)
	}
}

func TestSignedRequestMiddlewareRetainsLostResponseReservationWhileAuthorityIsUnavailable(t *testing.T) {
	fixture := newVerifierFixture(t)
	authorityUnavailable := false
	fixture.config.Authority = authorityFunc(func(_ context.Context, candidate Candidate) (Principal, error) {
		if authorityUnavailable {
			return Principal{}, errors.New("central authority transport unavailable")
		}
		return Principal{AccountID: candidate.Signed.AccountID, NodeID: candidate.Signed.NodeID, ClientID: candidate.Signed.ClientID, TrustEpoch: candidate.Signed.TrustEpoch}, nil
	})
	fresh, err := NewLocalVerifier(fixture.config)
	if err != nil {
		t.Fatal(err)
	}
	sequences := NewSequenceWindow()
	request := fixture.middlewareRequest(t, 1, "bound")
	signedHeader := request.Header.Get(SignedRequestHeader)
	dispatches := 0
	Middleware(fresh, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		dispatches++ // The response is deliberately lost after durable consumption.
	})).ServeHTTP(httptest.NewRecorder(), request)
	if dispatches != 1 {
		t.Fatalf("initial lost-response dispatches = %d", dispatches)
	}

	stale := verifierAt(t, fixture, fixture.now.Add(6*time.Minute))
	authorityUnavailable = true
	response := httptest.NewRecorder()
	Middleware(stale, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("authority-unavailable retry dispatched")
	})).ServeHTTP(response, signedRetryRequest(t, fixture, signedHeader, "bound"))
	uncertain := loadMiddlewareDispositionFixture(t).PreConsumptionUncertain
	if response.Code != uncertain.Status || response.Body.String() != middlewareProblemJSON(uncertain) {
		t.Fatalf("authority-unavailable stale retry status=%d body=%q", response.Code, response.Body.String())
	}

	authorityUnavailable = false
	response = httptest.NewRecorder()
	Middleware(stale, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("recovered exact stale retry dispatched")
	})).ServeHTTP(response, signedRetryRequest(t, fixture, signedHeader, "bound"))
	consumed := loadMiddlewareDispositionFixture(t).ExactConsumed
	if response.Code != consumed.Status || response.Body.String() != middlewareProblemJSON(consumed) {
		t.Fatalf("recovered exact stale retry status=%d body=%q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	Middleware(stale, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("stale unconsumed retry dispatched")
	})).ServeHTTP(response, fixture.middlewareRequest(t, 2, "bound"))
	rejected := loadMiddlewareDispositionFixture(t).closed("auth-rejected")
	if response.Code != rejected.Status || response.Body.String() != middlewareProblemJSON(rejected) {
		t.Fatalf("stale unconsumed retry status=%d body=%q", response.Code, response.Body.String())
	}

	Middleware(fresh, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		dispatches++
	})).ServeHTTP(httptest.NewRecorder(), fixture.middlewareRequest(t, 2, "bound"))
	if dispatches != 2 {
		t.Fatalf("stale unconsumed retry consumed the reservation; dispatches=%d", dispatches)
	}
}

type middlewareProblemFixture struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Status int    `json:"status"`
}
type middlewareDispositionFixture struct {
	Kind                    string                     `json:"kind"`
	SchemaVersion           int                        `json:"schemaVersion"`
	ClosedPreConsumption    []middlewareProblemFixture `json:"closedPreConsumption"`
	ExactConsumed           middlewareProblemFixture   `json:"exactConsumed"`
	PreConsumptionUncertain middlewareProblemFixture   `json:"preConsumptionUncertain"`
	PostDispatchExamples    []middlewareProblemFixture `json:"postDispatchExamples"`
	PreAdmission            []middlewareProblemFixture `json:"preAdmission"`

	SequenceRejectedLastSequenceHeader string `json:"sequenceRejectedLastSequenceHeader"`
}

func loadMiddlewareDispositionFixture(t *testing.T) middlewareDispositionFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-session-v1", "fixtures", "middleware-disposition-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture middlewareDispositionFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.Kind != "node-session-v1.middleware-disposition" || fixture.SchemaVersion != 1 || len(fixture.ClosedPreConsumption) != 3 || fixture.SequenceRejectedLastSequenceHeader != LastSequenceHeader {
		t.Fatal("invalid middleware disposition fixture")
	}
	return fixture
}

func (fixture middlewareDispositionFixture) closed(name string) middlewareProblemFixture {
	for _, problem := range fixture.ClosedPreConsumption {
		if problem.Name == name {
			return problem
		}
	}
	panic("missing closed middleware problem " + name)
}

func middlewareProblemJSON(problem middlewareProblemFixture) string {
	return `{"type":"` + problem.Type + `","status":` + strconv.Itoa(problem.Status) + "}\n"
}

func TestCurrentAuthorityRevocationLeavesSequenceAndApplicationUntouched(t *testing.T) {
	fixture := newVerifierFixture(t)
	fixture.config.Authority = authorityFunc(func(context.Context, Candidate) (Principal, error) {
		return Principal{}, ErrRejected // Central rejected a formerly valid client.
	})
	verifier, err := NewLocalVerifier(fixture.config)
	if err != nil {
		t.Fatal(err)
	}
	sequences := &recordingSequenceRepository{}
	dispatched := false
	handler := Middleware(verifier, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dispatched = true }))
	handler.ServeHTTP(httptest.NewRecorder(), fixture.middlewareRequest(t, 1, "bound"))
	if dispatched || sequences.sequence != 0 {
		t.Fatalf("revoked request dispatched=%t consumed-sequence=%d", dispatched, sequences.sequence)
	}
}

func TestCurrentAuthorityRecoveryDispatchesAndConsumesSequenceExactlyOnce(t *testing.T) {
	fixture := newVerifierFixture(t)
	attempts := 0
	fixture.config.Authority = authorityFunc(func(_ context.Context, candidate Candidate) (Principal, error) {
		attempts++
		if attempts == 1 {
			return Principal{}, ErrRejected
		}
		return Principal{AccountID: candidate.Signed.AccountID, NodeID: candidate.Signed.NodeID, ClientID: candidate.Signed.ClientID, TrustEpoch: candidate.Signed.TrustEpoch}, nil
	})
	verifier, err := NewLocalVerifier(fixture.config)
	if err != nil {
		t.Fatal(err)
	}
	sequences := &recordingSequenceRepository{}
	dispatches := 0
	handler := Middleware(verifier, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dispatches++ }))
	request := fixture.middlewareRequest(t, 1, "bound")
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if dispatches != 0 || sequences.sequence != 0 {
		t.Fatalf("rejected authority dispatched=%d sequence=%d", dispatches, sequences.sequence)
	}
	handler.ServeHTTP(httptest.NewRecorder(), fixture.middlewareRequest(t, 1, "bound"))
	if dispatches != 1 || sequences.sequence != 1 || attempts != 2 {
		t.Fatalf("recovered authority dispatches/sequence/attempts = %d/%d/%d", dispatches, sequences.sequence, attempts)
	}
}

func (fixture verifierFixture) middlewareRequest(t *testing.T, sequence uint64, body string) *http.Request {
	t.Helper()
	request := fixture.request(t, sequence, body)
	request.Body = io.NopCloser(bytes.NewReader([]byte(body)))
	return request
}

func signedRetryRequest(t *testing.T, fixture verifierFixture, signedHeader, body string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages?after=1", bytes.NewReader([]byte(body)))
	request.Header.Set(SignedRequestHeader, signedHeader)
	return request
}

type verifierFunc func(*http.Request, []byte) (Principal, uint64, [32]byte, error)

func (fn verifierFunc) Verify(request *http.Request, body []byte) (Principal, uint64, [32]byte, error) {
	return fn(request, body)
}

type recordingSequenceRepository struct {
	sequence  uint64
	err       error
	reconcile error
}

func verifierAt(t *testing.T, fixture verifierFixture, now time.Time) *Verifier {
	t.Helper()
	config := fixture.config
	config.Clock = func() time.Time { return now }
	verifier, err := NewLocalVerifier(config)
	if err != nil {
		t.Fatal(err)
	}
	return verifier
}

func (repository *recordingSequenceRepository) Consume(_ context.Context, _ Principal, sequence uint64, _ [32]byte) error {
	repository.sequence = sequence
	return repository.err
}

func (repository *recordingSequenceRepository) Reconcile(_ context.Context, _ Principal, sequence uint64, _ [32]byte) error {
	repository.sequence = sequence
	if repository.reconcile != nil {
		return repository.reconcile
	}
	return ErrSequenceRejected
}

// The Node's 409 tells an authenticated client how far its stream has gone,
// so a client that fell behind can continue after it. The body stays the
// exact two-field problem every shipped client already classifies.
func TestSignedRequestMiddlewareSequenceRejectionNamesTheLastSequence(t *testing.T) {
	fixture := loadMiddlewareDispositionFixture(t)
	for _, test := range []struct {
		name       string
		err        error
		wantHeader string
	}{
		{"known stream", SequenceRejection{Last: 152}, "152"},
		{"no stream position", ErrSequenceRejected, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			verifier := verifierFunc(func(*http.Request, []byte) (Principal, uint64, [32]byte, error) {
				return testPrincipal(t), 99, [32]byte{}, nil
			})
			dispatched := false
			handler := Middleware(verifier, &recordingSequenceRepository{err: test.err})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dispatched = true }))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages", nil))
			problem := fixture.closed("sequence-rejected")
			if dispatched || response.Code != problem.Status || response.Body.String() != middlewareProblemJSON(problem) {
				t.Fatalf("dispatched=%t status=%d body=%q", dispatched, response.Code, response.Body.String())
			}
			if got := response.Header().Get(fixture.SequenceRejectedLastSequenceHeader); got != test.wantHeader {
				t.Fatalf("%s = %q, want %q", fixture.SequenceRejectedLastSequenceHeader, got, test.wantHeader)
			}
		})
	}
}

// A signed, fresh request ahead of the Node's record is accepted and becomes
// the new position; a stale one is still refused and never consumed, and an
// exact replay of the accepted request is still only "consumed".
func TestSignedRequestMiddlewareAcceptsAFreshGapButNotAStaleOne(t *testing.T) {
	fixture := newVerifierFixture(t)
	sequences := NewSequenceWindow()
	dispatches := 0
	serve := func(verifier RequestVerifier, request *http.Request) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		Middleware(verifier, sequences)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dispatches++ })).ServeHTTP(response, request)
		return response
	}
	if response := serve(fixture.verifier, fixture.middlewareRequest(t, 99, "bound")); response.Code != http.StatusOK || dispatches != 1 {
		t.Fatalf("first request status=%d dispatches=%d", response.Code, dispatches)
	}
	stale := verifierAt(t, fixture, fixture.now.Add(6*time.Minute))
	if response := serve(stale, fixture.middlewareRequest(t, 153, "bound")); response.Code != http.StatusUnauthorized || dispatches != 1 {
		t.Fatalf("stale gap status=%d dispatches=%d", response.Code, dispatches)
	}
	if response := serve(fixture.verifier, fixture.middlewareRequest(t, 153, "bound")); response.Code != http.StatusOK || dispatches != 2 {
		t.Fatalf("fresh gap status=%d dispatches=%d", response.Code, dispatches)
	}
	disposition := loadMiddlewareDispositionFixture(t)
	if response := serve(fixture.verifier, fixture.middlewareRequest(t, 153, "bound")); response.Code != http.StatusConflict || response.Body.String() != middlewareProblemJSON(disposition.ExactConsumed) || dispatches != 2 {
		t.Fatalf("exact replay status=%d body=%q dispatches=%d", response.Code, response.Body.String(), dispatches)
	}
	for _, sequence := range []uint64{99, 152} {
		response := serve(fixture.verifier, fixture.middlewareRequest(t, sequence, "bound"))
		if response.Code != http.StatusConflict || response.Body.String() != middlewareProblemJSON(disposition.closed("sequence-rejected")) || response.Header().Get(disposition.SequenceRejectedLastSequenceHeader) != "153" || dispatches != 2 {
			t.Fatalf("sequence %d status=%d body=%q header=%q dispatches=%d", sequence, response.Code, response.Body.String(), response.Header().Get(disposition.SequenceRejectedLastSequenceHeader), dispatches)
		}
	}
}
