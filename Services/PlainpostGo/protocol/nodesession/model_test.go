package nodesession

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestSessionV1Vector catches a changed field order, field encoding, or domain
// separator in the cross-language session transcript contract.
func TestSessionV1Vector(t *testing.T) {
	fixture := loadVector(t)
	if got := RequestTranscript(fixture.Request); !bytes.Equal(got, fixture.RequestTranscript) {
		t.Fatal("request transcript differs from node-session-v1 fixture")
	}
	if got := sha256.Sum256(fixture.RequestTranscript); !bytes.Equal(got[:], fixture.RequestDigest) {
		t.Fatal("request digest differs from node-session-v1 fixture")
	}
	if got := sha256.Sum256(fixture.RequestBody); got != fixture.Request.BodySHA256 {
		t.Fatal("request body digest differs from node-session-v1 fixture")
	}
}

func TestSessionV1ModelRejectsOutOfContractValues(t *testing.T) {
	fixture := loadVector(t)
	zeroSequence := fixture.Request
	zeroSequence.Sequence = 0
	if _, err := NewSignedRequestV1(zeroSequence); err == nil {
		t.Fatal("sequence zero accepted")
	}
	fractionalTime := fixture.Request
	fractionalTime.IssuedAt = fractionalTime.IssuedAt.Add(time.Nanosecond)
	if _, err := NewSignedRequestV1(fractionalTime); err == nil {
		t.Fatal("fractional RFC3339 timestamp accepted")
	}
	if MaxRequestBodyBytes != 1_048_576 {
		t.Fatalf("MaxRequestBodyBytes = %d, want 1048576", MaxRequestBodyBytes)
	}
}

func TestSessionV1RequestTranscriptExcludesEnvelopeSignature(t *testing.T) {
	fixture := loadVector(t)
	altered := fixture.Request
	altered.Signature = append([]byte(nil), altered.Signature...)
	altered.Signature[0] ^= 0xff
	if !bytes.Equal(RequestTranscript(fixture.Request), RequestTranscript(altered)) {
		t.Fatal("request transcript includes the envelope signature it must sign")
	}
}

func TestSessionV1AcceptanceCorpus(t *testing.T) {
	fixture := loadVector(t)
	corpus := loadAcceptance(t)
	for _, test := range corpus.RequestCases {
		request := fixture.Request
		var parseErr error
		switch test.Field {
		case "accountID":
			request.AccountID, parseErr = identity.ParseAccountID(test.Value)
		case "sequence":
			request.Sequence, parseErr = strconv.ParseUint(test.Value, 10, 64)
		case "method":
			request.Method = test.Value
		case "audience":
			request.Audience = test.Value
		case "path":
			request.Path = test.Value
		case "issuedAt":
			request.IssuedAt, parseErr = ParseTimestampV1(test.Value)
		default:
			t.Fatalf("unknown request field %q", test.Field)
		}
		_, err := NewSignedRequestV1(request)
		if (parseErr == nil && err == nil) != test.Accepted {
			t.Errorf("%s accepted=%t, want %t (parse=%v model=%v)", test.Name, parseErr == nil && err == nil, test.Accepted, parseErr, err)
		}
	}
	for _, test := range corpus.BodyCases {
		err := ValidateRequestBodyV1([]byte(strings.Repeat(test.Unit, test.Repeat)))
		if (err == nil) != test.Accepted {
			t.Errorf("%s accepted=%t, want %t", test.Name, err == nil, test.Accepted)
		}
	}
}

// sessionVector is the signed-request part of the node-session-v1 fixture;
// its endpoint and activation parts were the Central enrollment's.
type sessionVector struct {
	Request           SignedRequestV1
	RequestTranscript []byte
	RequestDigest     []byte
	RequestBody       []byte
}

type acceptanceCorpus struct {
	RequestCases []struct {
		Name, Field, Value string
		Accepted           bool
	}
	BodyCases []struct {
		Name, Unit string
		Repeat     int
		Accepted   bool
	}
}

func loadAcceptance(t *testing.T) acceptanceCorpus {
	t.Helper()
	path := filepath.Join("..", "..", "..", "..", "Protocol", "node-session-v1", "fixtures", "acceptance-v1.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var result acceptanceCorpus
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func loadVector(t *testing.T) sessionVector {
	t.Helper()
	path := filepath.Join("..", "..", "..", "..", "Protocol", "node-session-v1", "fixtures", "session-v1.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	requireFields(t, root, "kind", "schemaVersion", "endpoint", "activation", "request", "requestBodyUTF8", "requestBodyLimit", "endpointTranscript", "activationTranscript", "requestTranscript", "requestDigest")
	if stringValue(t, root, "kind") != "node-session-v1.fixture" || numberValue(t, root, "schemaVersion") != 1 || numberValue(t, root, "requestBodyLimit") != MaxRequestBodyBytes {
		t.Fatal("fixture header is not canonical")
	}
	body := []byte(stringValue(t, root, "requestBodyUTF8"))
	if len(body) > MaxRequestBodyBytes {
		t.Fatal("fixture request body exceeds limit")
	}
	request := requestFromJSON(t, objectValue(t, root, "request"))
	return sessionVector{Request: request, RequestTranscript: base64URL(t, stringValue(t, root, "requestTranscript")), RequestDigest: base64URL(t, stringValue(t, root, "requestDigest")), RequestBody: body}
}

func requestFromJSON(t *testing.T, raw map[string]json.RawMessage) SignedRequestV1 {
	t.Helper()
	requireFields(t, raw, "kind", "accountID", "clientID", "nodeID", "trustEpoch", "audience", "sequence", "method", "path", "bodySHA256", "issuedAt", "signature")
	if stringValue(t, raw, "kind") != "node.signed-request.v1" {
		t.Fatal("request kind")
	}
	account, err := identity.ParseAccountID(stringValue(t, raw, "accountID"))
	if err != nil {
		t.Fatal(err)
	}
	client, err := identity.ParseDeviceID(stringValue(t, raw, "clientID"))
	if err != nil {
		t.Fatal(err)
	}
	node, err := identity.ParseDeviceID(stringValue(t, raw, "nodeID"))
	if err != nil {
		t.Fatal(err)
	}
	epochRaw, err := strconv.ParseUint(stringValue(t, raw, "trustEpoch"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := identity.NewTrustEpoch(epochRaw)
	if err != nil {
		t.Fatal(err)
	}
	sequence, err := strconv.ParseUint(stringValue(t, raw, "sequence"), 10, 64)
	if err != nil || sequence == 0 {
		t.Fatal("sequence is not 1...UInt64.max")
	}
	issuedAt, err := ParseTimestampV1(stringValue(t, raw, "issuedAt"))
	if err != nil {
		t.Fatal("issuedAt is not RFC3339 whole-second")
	}
	bodyDigest := base64URL(t, stringValue(t, raw, "bodySHA256"))
	if len(bodyDigest) != sha256.Size {
		t.Fatal("bodySHA256 length")
	}
	var digest [sha256.Size]byte
	copy(digest[:], bodyDigest)
	result, err := NewSignedRequestV1(SignedRequestV1{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: epoch, Audience: stringValue(t, raw, "audience"), Sequence: sequence, Method: stringValue(t, raw, "method"), Path: stringValue(t, raw, "path"), BodySHA256: digest, IssuedAt: issuedAt, Signature: base64URL(t, stringValue(t, raw, "signature"))})
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func requireFields(t *testing.T, value map[string]json.RawMessage, wanted ...string) {
	t.Helper()
	if len(value) != len(wanted) {
		t.Fatalf("field count = %d, want %d", len(value), len(wanted))
	}
	for _, key := range wanted {
		if _, ok := value[key]; !ok {
			t.Fatalf("missing %q", key)
		}
	}
}
func objectValue(t *testing.T, value map[string]json.RawMessage, key string) map[string]json.RawMessage {
	t.Helper()
	var result map[string]json.RawMessage
	if err := json.Unmarshal(value[key], &result); err != nil {
		t.Fatal(err)
	}
	return result
}
func stringValue(t *testing.T, value map[string]json.RawMessage, key string) string {
	t.Helper()
	var result string
	if err := json.Unmarshal(value[key], &result); err != nil {
		t.Fatal(err)
	}
	return result
}
func numberValue(t *testing.T, value map[string]json.RawMessage, key string) uint64 {
	t.Helper()
	var result uint64
	if err := json.Unmarshal(value[key], &result); err != nil {
		t.Fatal(err)
	}
	return result
}
func base64URL(t *testing.T, value string) []byte {
	t.Helper()
	result, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || base64.RawURLEncoding.EncodeToString(result) != value {
		t.Fatal("value is not unpadded base64url")
	}
	return result
}
