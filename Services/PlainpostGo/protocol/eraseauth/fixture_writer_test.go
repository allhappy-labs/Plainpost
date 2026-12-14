package eraseauth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

// TestWriteEraseAuthorizationFixture rewrites
// fixtures/erase-authorization-v1.json when
// PLAINPOST_WRITE_ERASE_AUTHORIZATION_FIXTURE=1: the fixed key, nonce and
// times, each case's exact bytes (signatures are fresh each run, so the file
// is written once and then read by TestEraseAuthorizationVectors).
func TestWriteEraseAuthorizationFixture(t *testing.T) {
	if os.Getenv("PLAINPOST_WRITE_ERASE_AUTHORIZATION_FIXTURE") != "1" {
		t.Skip("set PLAINPOST_WRITE_ERASE_AUTHORIZATION_FIXTURE=1 to rewrite the fixture")
	}
	path := filepath.Join("..", "..", "..", "..", "Protocol", "node-sync-v1", "fixtures", "erase-authorization-v1.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var old vectorsFile
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	scalar, _ := base64.RawURLEncoding.DecodeString(old.SigningScalar)
	node := scalarNode(t, old.NodeID, scalar)
	other := newTestNode(t, old.NodeID)
	issuedAt := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	nonce := make([]byte, 32)
	for index := range nonce {
		nonce[index] = byte(index + 1)
	}
	base := Authorization{NodeID: node.id, RequesterDeviceID: testRequester, SigningKey: node.public(), IssuedAt: issuedAt, ExpiresAt: issuedAt.Add(Lifetime), Nonce: [32]byte(nonce)}
	payload, err := base.encode()
	if err != nil {
		t.Fatal(err)
	}
	document := func(kind string, payload []byte, signer testNode) string {
		signed, err := linkwire.SignNodeDocument(kind, payload, signer.sign)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := signed.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return string(wire)
	}
	resign := func(original string, payload []byte) string {
		decoded, err := linkwire.DecodeNodeDocument([]byte(original), Kind)
		if err != nil {
			t.Fatal(err)
		}
		decoded.Payload = payload
		wire, err := decoded.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return string(wire)
	}
	valid := document(Kind, payload, node)
	mutate := func(from, to string) []byte {
		if !bytes.Contains(payload, []byte(from)) {
			t.Fatalf("payload has no %q", from)
		}
		return bytes.Replace(payload, []byte(from), []byte(to), 1)
	}
	type vector map[string]any
	at := func(value time.Time) string { return value.Format(time.RFC3339) }
	ok := func(note string, now time.Time) vector {
		return vector{"expect": "valid", "note": note, "now": at(now), "document": valid, "payload": string(payload), "issuedAt": at(issuedAt), "expiresAt": at(issuedAt.Add(Lifetime)), "nonce": base64.RawURLEncoding.EncodeToString(nonce), "requesterDeviceID": testRequester.String()}
	}
	bad := func(note, document string, now time.Time) vector {
		return vector{"expect": "invalid", "note": note, "now": at(now), "document": document}
	}
	minute := issuedAt.Add(time.Minute)
	otherNode := vector{"expect": "invalid", "note": "another Node ID expected", "now": at(minute), "document": valid, "nodeID": "6f1c5d2e-8a3b-4c7d-9e0f-1a2b3c4d5e70"}
	otherDigest := vector{"expect": "invalid", "note": "another signing-key digest pinned", "now": at(minute), "document": valid, "signingKeyDigest": base64.RawURLEncoding.EncodeToString(func() []byte { d := other.digest(); return d[:] }())}
	elevenMinutes := mutate(`"expiresAt":"2026-10-28T12:10:00Z"`, `"expiresAt":"2026-10-28T12:11:00Z"`)
	withoutRequester := mutate(`"requesterDeviceID":"`+testRequester.String()+`",`, "")
	nodeRequester := mutate(testRequester.String(), node.id.String())
	unknown := mutate(`"signingKey"`, `"role":"admin","signingKey"`)
	vectors := []vector{
		ok("issued 2026-10-28T12:00:00Z, verified a minute later; names its admin requester", minute),
		ok("verified 30 s before issuedAt (the allowed clock skew)", issuedAt.Add(-ClockSkew)),
		ok("verified one second before expiresAt", issuedAt.Add(Lifetime-time.Second)),
		bad("verified at expiresAt", valid, issuedAt.Add(Lifetime)),
		bad("verified 31 s before issuedAt", valid, issuedAt.Add(-ClockSkew-time.Second)),
		otherNode, otherDigest,
		bad("nonce changed, old signature kept", resign(valid, mutate(base64.RawURLEncoding.EncodeToString(nonce), base64.RawURLEncoding.EncodeToString(append([]byte{0}, nonce[1:]...)))), minute),
		bad("expiresAt one second later, old signature kept", resign(valid, mutate(`"expiresAt":"2026-10-28T12:10:00Z"`, `"expiresAt":"2026-10-28T12:10:01Z"`)), minute),
		bad("requesterDeviceID changed, old signature kept", resign(valid, mutate(testRequester.String(), "3a1b2c3d-4e5f-4061-8293-a4b5c6d7e8fa")), minute),
		bad("lifetime 11 minutes, correctly signed", document(Kind, elevenMinutes, node), minute),
		bad("signed by another key, payload naming the pinned key", document(Kind, payload, other), minute),
		bad("document not canonical (trailing newline)", valid+"\n", minute),
		bad("another document kind, correctly signed", document("node.central-link-delete.v1", payload, node), minute),
		bad("unknown payload member, correctly signed", document(Kind, unknown, node), minute),
		bad("no requesterDeviceID, correctly signed", document(Kind, withoutRequester, node), minute),
		bad("requesterDeviceID is the Node, correctly signed", document(Kind, nodeRequester, node), minute),
	}
	file := map[string]any{
		"kind": "node-sync-v1.erase-authorization-vectors", "schemaVersion": 1, "nodeID": old.NodeID, "signingKey": old.SigningKey, "signingScalar": old.SigningScalar,
		"vectors": vectors,
		"routeCases": []map[string]any{
			{"name": "admin-request-names-requester", "role": "admin", "status": 200, "note": "an admin device gets an authorization naming it as requesterDeviceID"},
			{"name": "member-request-refused", "role": "member", "status": 403, "category": "unauthorized", "note": "a member device is refused: erase authorization is admin only"},
		},
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buffer.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}
