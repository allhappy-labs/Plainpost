package sessionauth

import (
	"bytes"
	"context"
	"crypto/sha256"

	"net/http"
	"net/http/httptest"
	"testing"
)

// keptVerifierFunc is a verifier with a kept-head answer.
type keptVerifierFunc struct {
	verifierFunc
	kept     func() (Principal, uint64, [32]byte, TrustStamp, bool)
	verified int
}

func (verifier *keptVerifierFunc) Verify(request *http.Request, body []byte) (Principal, uint64, [32]byte, error) {
	verifier.verified++
	return verifier.verifierFunc(request, body)
}

func (verifier *keptVerifierFunc) VerifyKept(*http.Request, []byte) (Principal, uint64, [32]byte, TrustStamp, bool) {
	return verifier.kept()
}

// stampedRepository records the stamped and plain consumes.
type stampedRepository struct {
	recordingSequenceRepository
	stamped    []TrustStamp
	stampedErr error
	plain      int
}

func (repository *stampedRepository) Consume(ctx context.Context, principal Principal, sequence uint64, digest [32]byte) error {
	repository.plain++
	return repository.recordingSequenceRepository.Consume(ctx, principal, sequence, digest)
}

func (repository *stampedRepository) ConsumeUnderTrust(_ context.Context, _ Principal, sequence uint64, _ [32]byte, stamp TrustStamp) error {
	repository.stamped = append(repository.stamped, stamp)
	if repository.stampedErr == nil {
		repository.sequence = sequence
	}
	return repository.stampedErr
}

func keptRequest() *http.Request {
	request := httptest.NewRequest(http.MethodPost, "https://node.example/v1/mail/deltas", bytes.NewBufferString("{}"))
	request.Header.Set(SignedRequestHeader, "envelope")
	return request
}

func TestMiddlewareConsumesAKeptHeadAcceptanceUnderItsStamp(t *testing.T) {
	principal := testPrincipal(t)
	stamp := TrustStamp{Revision: 4, Nonce: []byte("nonce")}
	verifier := &keptVerifierFunc{
		verifierFunc: func(*http.Request, []byte) (Principal, uint64, [32]byte, error) {
			t.Fatal("Verify ran for a request the kept head accepted")
			return Principal{}, 0, [32]byte{}, ErrRejected
		},
		kept: func() (Principal, uint64, [32]byte, TrustStamp, bool) {
			return principal, 7, sha256.Sum256([]byte("t")), stamp, true
		},
	}
	sequences := &stampedRepository{}
	dispatched := 0
	handler := MiddlewareWithRemoval(verifier, sequences, nil)(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if got, ok := PrincipalFromContext(request.Context()); !ok || got != principal {
			t.Fatal("principal missing")
		}
		dispatched++
		writer.WriteHeader(http.StatusNoContent)
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, keptRequest())
	if response.Code != http.StatusNoContent || dispatched != 1 || len(sequences.stamped) != 1 || sequences.plain != 0 || sequences.sequence != 7 || sequences.stamped[0].Revision != 4 {
		t.Fatalf("status %d dispatched %d stamped %d plain %d", response.Code, dispatched, len(sequences.stamped), sequences.plain)
	}

	// A rejected sequence under the kept head is answered as Consume's.
	sequences.stampedErr = SequenceRejection{Last: 9}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, keptRequest())
	if response.Code != http.StatusConflict || response.Header().Get(LastSequenceHeader) != "9" || dispatched != 1 || verifier.verified != 0 {
		t.Fatalf("rejected under the kept head: status %d header %q dispatched %d verified %d", response.Code, response.Header().Get(LastSequenceHeader), dispatched, verifier.verified)
	}
}

func TestMiddlewareDecidesAgainstTheStoredHeadWhenTheKeptOneChanged(t *testing.T) {
	principal := testPrincipal(t)
	digest := sha256.Sum256([]byte("t"))
	removedCalls := 0
	verifier := &keptVerifierFunc{
		verifierFunc: func(*http.Request, []byte) (Principal, uint64, [32]byte, error) {
			return principal, 7, digest, ErrDeviceRemoved
		},
		kept: func() (Principal, uint64, [32]byte, TrustStamp, bool) {
			return principal, 7, digest, TrustStamp{Revision: 4, Nonce: []byte("old")}, true
		},
	}
	sequences := &stampedRepository{stampedErr: ErrTrustHeadChanged}
	handler := MiddlewareWithRemoval(verifier, sequences, func(writer http.ResponseWriter, _ *http.Request, _ Principal, _ [32]byte) {
		removedCalls++
		writer.WriteHeader(http.StatusForbidden)
	})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("a request from a device removed since the kept head was dispatched")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, keptRequest())
	if response.Code != http.StatusForbidden || removedCalls != 1 || verifier.verified != 1 || sequences.plain != 0 || sequences.sequence != 0 {
		t.Fatalf("status %d removed %d verified %d plain %d sequence %d", response.Code, removedCalls, verifier.verified, sequences.plain, sequences.sequence)
	}

	// The stored head still accepts it: consumed once, by Consume.
	verifier.verifierFunc = func(*http.Request, []byte) (Principal, uint64, [32]byte, error) { return principal, 7, digest, nil }
	handler = MiddlewareWithRemoval(verifier, sequences, nil)(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	}))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, keptRequest())
	if response.Code != http.StatusNoContent || sequences.plain != 1 || sequences.sequence != 7 {
		t.Fatalf("status %d plain %d sequence %d", response.Code, sequences.plain, sequences.sequence)
	}

	// No kept acceptance: the stored head decides, with Consume.
	verifier.kept = func() (Principal, uint64, [32]byte, TrustStamp, bool) {
		return Principal{}, 0, [32]byte{}, TrustStamp{}, false
	}
	before := len(sequences.stamped)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, keptRequest())
	if response.Code != http.StatusNoContent || len(sequences.stamped) != before || sequences.plain != 2 {
		t.Fatalf("status %d stamped %d plain %d", response.Code, len(sequences.stamped)-before, sequences.plain)
	}
}
