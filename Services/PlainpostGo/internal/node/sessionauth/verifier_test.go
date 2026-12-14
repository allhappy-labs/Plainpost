package sessionauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

type authorityFunc func(context.Context, Candidate) (Principal, error)

func (fn authorityFunc) Authorize(ctx context.Context, candidate Candidate) (Principal, error) {
	return fn(ctx, candidate)
}

func TestSignedRequestVerifierAdversarialBindings(t *testing.T) {
	fixture := newVerifierFixture(t)
	valid := fixture.request(t, 1, "body")
	if _, _, _, err := fixture.verifier.Verify(valid, []byte("body")); err != nil {
		t.Fatalf("valid request = %v", err)
	}

	for name, mutate := range map[string]func(*http.Request, []byte){
		"body substitution":          func(_ *http.Request, body []byte) { body[0] ^= 1 },
		"method reflection":          func(request *http.Request, _ []byte) { request.Method = http.MethodGet },
		"path reflection":            func(request *http.Request, _ []byte) { request.URL.Path = "/v1/other" },
		"canonical query reflection": func(request *http.Request, _ []byte) { request.URL.RawQuery = "after=2" },
		"wrong account": func(request *http.Request, _ []byte) {
			fixture.resign(t, request, func(value *nodesession.SignedRequestV1) { value.AccountID = testAccountID(t) })
		},
		"wrong node": func(request *http.Request, _ []byte) {
			fixture.resign(t, request, func(value *nodesession.SignedRequestV1) { value.NodeID = fixture.otherNode })
		},
		"wrong client revoked replaced": func(request *http.Request, _ []byte) {
			fixture.resign(t, request, func(value *nodesession.SignedRequestV1) { value.ClientID = fixture.otherClient })
		},
		"wrong epoch": func(request *http.Request, _ []byte) {
			fixture.resign(t, request, func(value *nodesession.SignedRequestV1) { value.TrustEpoch, _ = identity.NewTrustEpoch(8) })
		},
		"wrong audience": func(request *http.Request, _ []byte) {
			fixture.resign(t, request, func(value *nodesession.SignedRequestV1) { value.Audience = "wrong.example" })
		},
		"high S": func(request *http.Request, _ []byte) {
			value, _ := DecodeSignedRequestHeader(request.Header.Get(SignedRequestHeader))
			s := new(big.Int).SetBytes(value.Signature[32:])
			s.Sub(elliptic.P256().Params().N, s)
			s.FillBytes(value.Signature[32:])
			header, _ := EncodeSignedRequestHeader(value)
			request.Header.Set(SignedRequestHeader, header)
		},
	} {
		t.Run(name, func(t *testing.T) {
			request := fixture.request(t, 2, "body")
			body := []byte("body")
			mutate(request, body)
			if _, _, _, err := fixture.verifier.Verify(request, body); err == nil {
				t.Fatal("invalid signed request accepted")
			}
		})
	}
	if _, _, _, err := fixture.verifier.Verify(fixture.request(t, 3, "body"), make([]byte, nodesession.MaxRequestBodyBytes+1)); err == nil {
		t.Fatal("oversized body accepted")
	}
}

func TestVerifierDoesNotAcceptActivationClientWhenCurrentAuthorityRejects(t *testing.T) {
	fixture := newVerifierFixture(t)
	fixture.config.Authority = authorityFunc(func(context.Context, Candidate) (Principal, error) {
		return Principal{}, ErrRejected
	})
	verifier, err := NewLocalVerifier(fixture.config)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := verifier.Verify(fixture.request(t, 1, "body"), []byte("body")); err == nil {
		t.Fatal("activation-time client key bypassed current authority")
	}
}

func TestVerifierPreservesCurrentAuthorityOperationalFailureAsSequenceUnavailable(t *testing.T) {
	fixture := newVerifierFixture(t)
	fixture.config.Authority = authorityFunc(func(context.Context, Candidate) (Principal, error) {
		return Principal{}, errors.New("central authority transport unavailable")
	})
	verifier, err := NewLocalVerifier(fixture.config)
	if err != nil {
		t.Fatal(err)
	}
	principal, sequence, digest, err := verifier.Verify(fixture.request(t, 1, "body"), []byte("body"))
	if !errors.Is(err, ErrSequenceUnavailable) || principal != (Principal{}) || sequence != 0 || digest != ([32]byte{}) {
		t.Fatalf("operational authority failure = principal=%#v sequence=%d digest=%x err=%v", principal, sequence, digest, err)
	}
}

func TestVerifierDefersPostActivationClientSignatureToCurrentAuthority(t *testing.T) {
	fixture := newVerifierFixture(t)
	postActivationKey := newKey(t)
	called := false
	fixture.config.Authority = authorityFunc(func(_ context.Context, candidate Candidate) (Principal, error) {
		called = true
		if candidate.Signed.ClientID != fixture.otherClient || !account.VerifyP256Signature(public(postActivationKey), candidate.Transcript, candidate.Signed.Signature) {
			return Principal{}, ErrRejected
		}
		return Principal{AccountID: candidate.Signed.AccountID, NodeID: candidate.Signed.NodeID, ClientID: candidate.Signed.ClientID, TrustEpoch: candidate.Signed.TrustEpoch}, nil
	})
	verifier, err := NewLocalVerifier(fixture.config)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("post-activation-client")
	digest := sha256.Sum256(body)
	epoch, _ := identity.NewTrustEpoch(7)
	signed := nodesession.SignedRequestV1{AccountID: fixture.account, ClientID: fixture.otherClient, NodeID: fixture.node, TrustEpoch: epoch, Audience: "node.example:443", Sequence: 1, Method: http.MethodPost, Path: "/v1/messages?after=1", BodySHA256: digest, IssuedAt: fixture.now}
	signed.Signature = signLowS(t, postActivationKey, nodesession.RequestTranscript(signed))
	header, err := EncodeSignedRequestHeader(signed)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages?after=1", bytes.NewReader(body))
	request.Header.Set(SignedRequestHeader, header)
	principal, _, _, err := verifier.Verify(request, body)
	if err != nil || !called || principal.ClientID != fixture.otherClient {
		t.Fatalf("post-activation client verification = %#v, called=%v, err=%v", principal, called, err)
	}
}

func TestNewLocalVerifierRequiresCurrentAuthority(t *testing.T) {
	fixture := newVerifierFixture(t)
	fixture.config.Authority = nil
	if _, err := NewLocalVerifier(fixture.config); err == nil {
		t.Fatal("verifier constructed without mandatory current authority")
	}
}

type verifierFixture struct {
	verifier                               *Verifier
	now                                    time.Time
	client                                 *ecdsa.PrivateKey
	config                                 LocalVerifierConfig
	account                                identity.AccountID
	clientID, node, otherNode, otherClient identity.DeviceID
}

func (fixture verifierFixture) clone() verifierFixture {
	copy := fixture
	verifier := *fixture.verifier
	verifier.clock = func() time.Time { return copy.now }
	copy.verifier = &verifier
	copy.config = fixture.config
	return copy
}

func (fixture verifierFixture) request(t *testing.T, sequence uint64, body string) *http.Request {
	t.Helper()
	digest := sha256.Sum256([]byte(body))
	epoch, _ := identity.NewTrustEpoch(7)
	value := nodesession.SignedRequestV1{AccountID: fixture.account, ClientID: fixture.clientID, NodeID: fixture.node, TrustEpoch: epoch, Audience: "node.example:443", Sequence: sequence, Method: http.MethodPost, Path: "/v1/messages?after=1", BodySHA256: digest, IssuedAt: fixture.now}
	value.Signature = signLowS(t, fixture.client, nodesession.RequestTranscript(value))
	header, err := EncodeSignedRequestHeader(value)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages?after=1", nil)
	request.Header.Set(SignedRequestHeader, header)
	return request
}

func (fixture verifierFixture) resign(t *testing.T, request *http.Request, mutate func(*nodesession.SignedRequestV1)) {
	t.Helper()
	value, err := DecodeSignedRequestHeader(request.Header.Get(SignedRequestHeader))
	if err != nil {
		t.Fatal(err)
	}
	mutate(&value)
	value.Signature = signLowS(t, fixture.client, nodesession.RequestTranscript(value))
	header, err := EncodeSignedRequestHeader(value)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(SignedRequestHeader, header)
}

func newVerifierFixture(t *testing.T) verifierFixture {
	t.Helper()
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	client := newKey(t)
	accountID := parseAccountID(t, "10000000-0000-4000-8000-000000000001")
	clientID := deviceID(t, "10000000-0000-4000-8000-000000000002")
	nodeID := deviceID(t, "10000000-0000-4000-8000-000000000003")
	otherNode := deviceID(t, "10000000-0000-4000-8000-000000000004")
	otherClient := deviceID(t, "10000000-0000-4000-8000-000000000005")
	fixture := verifierFixture{now: now, client: client, account: identity.AccountID(accountID), clientID: clientID, node: nodeID, otherNode: otherNode, otherClient: otherClient}
	fixture.config = LocalVerifierConfig{AccountID: identity.AccountID(accountID), NodeID: nodeID, Audience: "node.example:443", Clock: func() time.Time { return fixture.now }, Authority: authorityFunc(func(_ context.Context, candidate Candidate) (Principal, error) {
		// The fake models the trust head: only the current record of a member
		// at the head's epoch may authenticate the request, including low-S.
		if candidate.Signed.ClientID != fixture.clientID || candidate.Signed.TrustEpoch.Uint64() != 7 || !account.VerifyP256Signature(public(client), candidate.Transcript, candidate.Signed.Signature) {
			return Principal{}, ErrRejected
		}
		return Principal{AccountID: candidate.Signed.AccountID, NodeID: candidate.Signed.NodeID, ClientID: candidate.Signed.ClientID, TrustEpoch: candidate.Signed.TrustEpoch}, nil
	})}
	verifier, err := NewLocalVerifier(fixture.config)
	if err != nil {
		t.Fatal(err)
	}
	fixture.verifier = verifier
	return fixture
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
func public(key *ecdsa.PrivateKey) []byte { return elliptic.Marshal(elliptic.P256(), key.X, key.Y) }
func signLowS(t *testing.T, key *ecdsa.PrivateKey, transcript []byte) []byte {
	t.Helper()
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if s.Cmp(new(big.Int).Rsh(elliptic.P256().Params().N, 1)) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	value := make([]byte, 64)
	r.FillBytes(value[:32])
	s.FillBytes(value[32:])
	return value
}
func parseAccountID(t *testing.T, value string) account.ID {
	t.Helper()
	result, err := account.ParseID(value)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func deviceID(t *testing.T, value string) identity.DeviceID {
	t.Helper()
	result, err := identity.ParseDeviceID(value)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
