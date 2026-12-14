package accounttrust

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

// BenchmarkAuthorize is the per-request trust check of an authenticated
// request against an in-memory store: head load, cached member check and one
// P-256 signature verification. A Postgres-backed store adds its Load cost
// (see BenchmarkPostgresStoreLoad).
func BenchmarkAuthorize(b *testing.B) {
	w, store := benchWorld(b, nil)
	authorizer := w.authorizer(store)
	ctx := context.Background()
	candidate := w.candidate(w.b, 1)
	if _, err := authorizer.Authorize(ctx, candidate); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := authorizer.Authorize(ctx, candidate); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkVerifyRequest is sessionauth's whole check of one signed request
// against an in-memory store: header decoding, preflight, Authorize and the
// freshness window. Only the sequence consumption is left out.
func BenchmarkVerifyRequest(b *testing.B) {
	w, store := benchWorld(b, nil)
	verifier, err := sessionauth.NewLocalVerifier(sessionauth.LocalVerifierConfig{AccountID: w.accountID, NodeID: w.node.NodeID, Audience: w.audience, Clock: w.clock.Now, Authority: w.authorizer(store)})
	if err != nil {
		b.Fatal(err)
	}
	body := []byte(`{"probe":true}`)
	const path = "/v1/probe"
	signed := nodesession.SignedRequestV1{AccountID: w.accountID, ClientID: w.b.ID, NodeID: w.node.NodeID, TrustEpoch: 1, Audience: w.audience, Sequence: 1, Method: http.MethodPost, Path: path, BodySHA256: sha256.Sum256(body), IssuedAt: w.clock.Now().Truncate(time.Second)}
	signed.Signature = trusttest.Sign(w.b.Signing, nodesession.RequestTranscript(signed))
	header, err := sessionauth.EncodeSignedRequestHeader(signed)
	if err != nil {
		b.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "https://node.example"+path, nil)
	request.Header.Set(sessionauth.SignedRequestHeader, header)
	if _, _, _, err := verifier.Verify(request, body); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, _, _, err := verifier.Verify(request, body); err != nil {
			b.Fatal(err)
		}
	}
}
