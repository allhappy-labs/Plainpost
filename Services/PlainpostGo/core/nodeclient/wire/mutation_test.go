package wire

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func signedOperation(t *testing.T, variant string) []byte {
	t.Helper()
	raw, err := canonicalJSON(operationEnvelopeWire{AccountID: nodetest.VectorOperationAccount, Actor: operationActorWire{Origin: "human"}, AuthorityEpoch: "4",
		ClientID: nodetest.VectorOperationClient, IdempotencyKey: "00000000-0000-4000-8000-0000000000e1",
		IssuedAt: "2027-01-15T08:00:00Z", Kind: OperationKind, LogicalMailboxID: identity.EncodeLogicalMailboxID(nodetest.AccountA),
		NodeID: nodetest.VectorNode, Operation: json.RawMessage(variant), Signature: b64(bytes.Repeat([]byte{0x42}, 64)),
		TrustEpoch: "1"})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestDecodeOperationRoundTrip(t *testing.T) {
	signed := signedOperation(t, `{"kind":"archive","messageIDs":["msg_a"]}`)
	operation, err := DecodeOperation(signed)
	if err != nil {
		t.Fatal(err)
	}
	if operation.Logical != nodetest.AccountA || operation.AuthorityEpoch != 4 || operation.VariantKind != "archive" ||
		operation.Kind != OperationKind || len(operation.Signature) != 64 || string(operation.Variant) != `{"kind":"archive","messageIDs":["msg_a"]}` {
		t.Fatalf("decoded %+v", operation)
	}
	// The body is exactly what the Node (and nodetest) reads.
	decoded, canonical, err := nodetest.DecodeMutationBody(MutationRequestBody(signed))
	if err != nil || !bytes.Equal(canonical, signed) || decoded.IdempotencyKey != operation.IdempotencyKey {
		t.Fatalf("mutation body: %v", err)
	}
	if !bytes.Equal(MutationRequestBody(signed), nodetest.EncodeMutationBody(signed)) {
		t.Fatal("MutationRequestBody differs from nodetest's")
	}
	unsigned, err := UnsignedOperation(signed)
	if err != nil || bytes.Contains(unsigned, []byte("signature")) {
		t.Fatalf("unsigned %s: %v", unsigned, err)
	}
	for _, bad := range [][]byte{[]byte(`{}`), bytes.Replace(signed, []byte(`"4"`), []byte(`"04"`), 1),
		bytes.Replace(signed, []byte(OperationKind), []byte("node-sync.other.v1"), 1)} {
		if _, err := DecodeOperation(bad); err == nil {
			t.Errorf("decoded %s", bad)
		}
	}
}

func TestRevisionAndPinAfterSave(t *testing.T) {
	rfc := []byte("To: a@example.test\r\n\r\nhi")
	save := signedOperation(t, `{"draftID":"drf_1","expectedRevision":"6","kind":"save_draft","rfc5322":"`+b64(rfc)+`","rfc5322Bytes":24}`)
	if revision, ok := RevisionAfterSave(save); !ok || revision != "8" {
		t.Fatalf("revision %q %v", revision, ok)
	}
	digest := sha256.Sum256(rfc)
	if pin, ok := PinAfterSave(save); !ok || pin != (DraftPin{Revision: "8", Digest: b64(digest[:])}) {
		t.Fatalf("pin %+v %v", pin, ok)
	}
	reference := signedOperation(t, `{"draftID":"drf_1","expectedRevision":"2","kind":"save_draft","rfc5322Bytes":200000,"rfc5322Digest":"`+b64(digest[:])+`"}`)
	if pin, ok := PinAfterSave(reference); !ok || pin != (DraftPin{Revision: "4", Digest: b64(digest[:])}) {
		t.Fatalf("reference pin %+v %v", pin, ok)
	}
	archive := signedOperation(t, `{"kind":"archive","messageIDs":["msg_a"]}`)
	if _, ok := RevisionAfterSave(archive); ok {
		t.Fatal("an archive has no revision after save")
	}
	overflow := signedOperation(t, `{"draftID":"drf_1","expectedRevision":"18446744073709551614","kind":"save_draft","rfc5322":"eA","rfc5322Bytes":1}`)
	if _, ok := RevisionAfterSave(overflow); ok {
		t.Fatal("overflowing revision")
	}

	encoder := NewEncoder(nil)
	encoder.RecordApplied(save)
	if revision, ok := encoder.Revision("drf_1", nodetest.AccountA); !ok || revision != "8" {
		t.Fatalf("ledger %q %v", revision, ok)
	}
	encoder.Hydrate("drf_1", nodetest.AccountA, "7") // older: ignored
	encoder.RecordApplied(archive)
	if revision, _ := encoder.Revision("drf_1", nodetest.AccountA); revision != "8" {
		t.Fatalf("ledger %q", revision)
	}
	if _, ok := encoder.Revision("drf_1", nodetest.AccountB); ok {
		t.Fatal("the ledger is per mailbox")
	}
	encoder.ResetDraftRevisions()
	if _, ok := encoder.Revision("drf_1", nodetest.AccountA); ok {
		t.Fatal("reset kept a revision")
	}
}

func problem(category, reason string, status int) nodeclient.Response {
	body := `{"category":"` + category + `","kind":"node-sync.problem.v1"`
	if reason != "-" {
		body += `,"reason":"` + reason + `"`
	}
	return nodeclient.Response{Status: status, Body: []byte(body + "}")}
}

func TestClassifyMutationResponse(t *testing.T) {
	result := nodeclient.Response{Status: 200, Body: []byte(`{"idempotencyKey":"k","kind":"node-sync.mutation-result.v1","state":"accepted","new":1}`)}
	for name, tc := range map[string]struct {
		response nodeclient.Response
		want     MutationAnswer
	}{
		"result":                {result, MutationAnswer{Kind: AnswerResult, Result: MutationResult{IdempotencyKey: "k", State: "accepted"}}},
		"malformed 200":         {nodeclient.Response{Status: 200, Body: []byte("not json")}, MutationAnswer{Kind: AnswerOther}},
		"not found":             {nodeclient.Response{Status: 404}, MutationAnswer{Kind: AnswerNotFound}},
		"conflict":              {problem("conflict", "-", 409), MutationAnswer{Kind: AnswerConflict}},
		"conflict with reason":  {problem("conflict", "draft_upload_quota", 409), MutationAnswer{Kind: AnswerOther, Reason: "draft_upload_quota"}},
		"invalid request":       {problem("invalid_request", "-", 400), MutationAnswer{Kind: AnswerInvalidRequest}},
		"sending limit":         {problem("unavailable", ReasonSendingLimitReached, 503), MutationAnswer{Kind: AnswerSendingLimit, Reason: ReasonSendingLimitReached}},
		"sending limit 409":     {problem("conflict", ReasonSendingLimitReached, 409), MutationAnswer{Kind: AnswerSendingLimit, Reason: ReasonSendingLimitReached}},
		"unknown category 409":  {problem("brand_new", "-", 409), MutationAnswer{Kind: AnswerConflict}},
		"unknown category 400":  {problem("brand_new", "-", 400), MutationAnswer{Kind: AnswerOther}},
		"unavailable":           {problem("unavailable", "-", 503), MutationAnswer{Kind: AnswerOther}},
		"bare 500":              {nodeclient.Response{Status: 500}, MutationAnswer{Kind: AnswerOther}},
		"bare 409 (no problem)": {nodeclient.Response{Status: 409, Body: []byte("{}")}, MutationAnswer{Kind: AnswerOther}},
	} {
		if got := ClassifyMutationResponse(tc.response); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
	if failure := NewResponseError(problem("brand_new", "provider_dns", 403)); failure.Kind != KindProblem || failure.Category != ProblemUnauthorized || failure.Reason != "provider_dns" {
		t.Errorf("unknown category 403: %+v", failure)
	}
	// mailmode.ReadProblemV1 is the one problem reader: a reason this client doesn't know reads as unknown (Swift's
	// NodeSyncProblemReason(wireReason:)).
	if failure := NewResponseError(problem("unavailable", "brand_new_reason", 503)); failure.Kind != KindProblem || failure.Category != ProblemUnavailable || failure.Reason != "unknown" || !failure.HasReason {
		t.Errorf("unknown reason: %+v", failure)
	}
	if failure := NewResponseError(nodeclient.Response{Status: 400, Body: []byte(`{"category":"conflict","kind":"node-sync.problem.v1","reason":null}`)}); failure.Kind != KindInvalidResponse {
		t.Errorf("null reason: %+v", failure)
	}
}

func TestDraftSourceRefusesBccHeaderAndDuplicates(t *testing.T) {
	ok := []byte("From: a@example.test\r\nTo: \"Doe, Jane\" <b@example.test>, c@example.test\r\n\r\nbody")
	if !draftSource(ok, []string{"d@example.test"}) {
		t.Fatal("refused a well-formed source")
	}
	for name, tc := range map[string]struct {
		source []byte
		bcc    []string
	}{
		"bcc header":       {[]byte("To: b@example.test\r\nBcc: d@example.test\r\n\r\nx"), nil},
		"bcc repeats to":   {ok, []string{"b@Example.Test"}},
		"no recipients":    {[]byte("From: a@example.test\r\n\r\nx"), nil},
		"no header end":    {[]byte("To: b@example.test"), nil},
		"bad address":      {[]byte("To: not-an-address\r\n\r\nx"), nil},
		"repeated header":  {[]byte("To: b@example.test\r\nto: c@example.test\r\n\r\nx"), nil},
		"bcc not envelope": {ok, []string{"x y@example.test"}},
	} {
		if draftSource(tc.source, tc.bcc) {
			t.Errorf("%s: accepted", name)
		}
	}
}
