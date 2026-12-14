package eraseauth

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// testRequester is the admin device the tests' authorizations name.
var testRequester = identity.DeviceID{0x3a, 0x1b, 0x2c, 0x3d, 0x4e, 0x5f, 0x40, 0x61, 0x82, 0x93, 0xa4, 0xb5, 0xc6, 0xd7, 0xe8, 0xf9}

// testNode is a Node's signing key and ID, signing as accounttrust.NodeKeys
// does (low-S P-256 over the transcript's SHA-256).
type testNode struct {
	id  identity.DeviceID
	key *ecdsa.PrivateKey
}

func newTestNode(t *testing.T, id string) testNode {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nodeID, err := identity.ParseDeviceID(id)
	if err != nil {
		t.Fatal(err)
	}
	return testNode{id: nodeID, key: key}
}

func scalarNode(t *testing.T, id string, scalar []byte) testNode {
	t.Helper()
	node := newTestNode(t, id)
	d := new(big.Int).SetBytes(scalar)
	x, y := elliptic.P256().ScalarBaseMult(scalar)
	node.key = &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, D: d}
	return node
}

func (node testNode) public() []byte {
	public, err := node.key.PublicKey.ECDH()
	if err != nil {
		panic(err)
	}
	return public.Bytes()
}

func (node testNode) digest() [32]byte { return linkwire.NodeSigningKeyDigest(node.public()) }

func (node testNode) sign(transcript []byte) ([]byte, error) {
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(rand.Reader, node.key, digest[:])
	if err != nil {
		return nil, err
	}
	if half := new(big.Int).Rsh(elliptic.P256().Params().N, 1); s.Cmp(half) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature, nil
}

func (node testNode) issue(t *testing.T, now time.Time) []byte {
	t.Helper()
	document, err := Issue(node.id, testRequester, node.public(), now, rand.Reader, node.sign)
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// payloadWire mirrors the payload's canonical members, in key order.
type payloadWire struct {
	ExpiresAt         string `json:"expiresAt"`
	IssuedAt          string `json:"issuedAt"`
	NodeID            string `json:"nodeID"`
	Nonce             string `json:"nonce"`
	RequesterDeviceID string `json:"requesterDeviceID"`
	SigningKey        string `json:"signingKey"`
}

func decodeDocument(t *testing.T, raw []byte) (linkwire.NodeDocument, payloadWire) {
	t.Helper()
	document, err := linkwire.DecodeNodeDocument(raw, Kind)
	if err != nil {
		t.Fatal(err)
	}
	var payload payloadWire
	if err := json.Unmarshal(document.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	return document, payload
}

// withPayload is document carrying payload, keeping its signature (or
// signing it afresh with node, when sign is set).
func withPayload(t *testing.T, document linkwire.NodeDocument, payload payloadWire, node *testNode) []byte {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	document.Payload = raw
	if node != nil {
		document, err = linkwire.SignNodeDocument(Kind, raw, node.sign)
		if err != nil {
			t.Fatal(err)
		}
	}
	wire, err := document.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

const testNodeID = "6f1c5d2e-8a3b-4c7d-9e0f-1a2b3c4d5e6f"

var testNow = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)

func refused(t *testing.T, what string, document []byte, nodeID identity.DeviceID, digest [32]byte, now time.Time) {
	t.Helper()
	if got, err := Verify(document, nodeID, digest, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("%s: Verify = %+v, %v; want ErrInvalid", what, got, err)
	}
}

func TestIssuedAuthorizationVerifies(t *testing.T) {
	node := newTestNode(t, testNodeID)
	issuedAt := testNow.Add(400 * time.Millisecond)
	document := node.issue(t, issuedAt)
	got, err := Verify(document, node.id, node.digest(), testNow.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if got.NodeID != node.id || !bytes.Equal(got.SigningKey, node.public()) || !got.IssuedAt.Equal(testNow) || got.IssuedAt.Location() != time.UTC || !got.ExpiresAt.Equal(testNow.Add(Lifetime)) || got.Nonce == [32]byte{} {
		t.Fatalf("Verify = %+v", got)
	}
	if Lifetime != 10*time.Minute || Kind != "node-account.erase-authorization.v1" || RequestKind != "node-account.erase-authorization-request.v1" {
		t.Fatalf("constants = %s %s %s", Kind, RequestKind, Lifetime)
	}
	// Each issue draws a fresh nonce.
	again, err := Verify(node.issue(t, issuedAt), node.id, node.digest(), testNow.Add(time.Minute))
	if err != nil || again.Nonce == got.Nonce {
		t.Fatalf("second authorization = %+v, %v; want a fresh nonce", again, err)
	}
	// The payload is canonical: sorted keys, base64url bytes, whole UTC seconds.
	_, payload := decodeDocument(t, document)
	if payload.IssuedAt != "2026-10-28T12:00:00Z" || payload.ExpiresAt != "2026-10-28T12:10:00Z" || payload.NodeID != testNodeID || payload.SigningKey != base64.RawURLEncoding.EncodeToString(node.public()) {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestIssueRefusesWhatItCannotSign(t *testing.T) {
	node := newTestNode(t, testNodeID)
	other := newTestNode(t, testNodeID)
	cases := map[string]func() ([]byte, error){
		"zero node": func() ([]byte, error) {
			return Issue(identity.DeviceID{}, testRequester, node.public(), testNow, rand.Reader, node.sign)
		},
		"short key": func() ([]byte, error) {
			return Issue(node.id, testRequester, node.public()[:64], testNow, rand.Reader, node.sign)
		},
		"zero time": func() ([]byte, error) {
			return Issue(node.id, testRequester, node.public(), time.Time{}, rand.Reader, node.sign)
		},
		"no entropy": func() ([]byte, error) { return Issue(node.id, testRequester, node.public(), testNow, nil, node.sign) },
		"empty entropy": func() ([]byte, error) {
			return Issue(node.id, testRequester, node.public(), testNow, bytes.NewReader(nil), node.sign)
		},
		"no signer": func() ([]byte, error) { return Issue(node.id, testRequester, node.public(), testNow, rand.Reader, nil) },
		"another signer": func() ([]byte, error) {
			return Issue(node.id, testRequester, node.public(), testNow, rand.Reader, other.sign)
		},
	}
	for name, issue := range cases {
		if document, err := issue(); err == nil {
			t.Fatalf("%s: Issue = %s; want an error", name, document)
		}
	}
}

func TestVerifyRefusesAnotherSigningKey(t *testing.T) {
	node := newTestNode(t, testNodeID)
	document := node.issue(t, testNow)
	refused(t, "another key's digest", document, node.id, newTestNode(t, testNodeID).digest(), testNow.Add(time.Minute))
	// Another key's signature over a payload naming that key, where the
	// verifier pins this Node's key.
	impostor := newTestNode(t, testNodeID)
	refused(t, "an impostor's authorization", impostor.issue(t, testNow), node.id, node.digest(), testNow.Add(time.Minute))
}

func TestVerifyRefusesATamperedPayload(t *testing.T) {
	node := newTestNode(t, testNodeID)
	original := node.issue(t, testNow)
	document, payload := decodeDocument(t, original)
	if _, err := Verify(withPayload(t, document, payload, nil), node.id, node.digest(), testNow.Add(time.Minute)); err != nil {
		t.Fatalf("the re-encoded original = %v", err)
	}
	nodeID := []byte(payload.NodeID)
	nodeID[0] ^= 1 // '6' → '7'
	tamperedNode := payload
	tamperedNode.NodeID = string(nodeID)
	tamperedExpiry := payload
	tamperedExpiry.ExpiresAt = testNow.Add(Lifetime + time.Second).Format(time.RFC3339)
	nonce, _ := base64.RawURLEncoding.DecodeString(payload.Nonce)
	nonce[0] ^= 1
	tamperedNonce := payload
	tamperedNonce.Nonce = base64.RawURLEncoding.EncodeToString(nonce)
	for name, tampered := range map[string]payloadWire{"nodeID": tamperedNode, "expiresAt": tamperedExpiry, "nonce": tamperedNonce} {
		tamperedID, err := identity.ParseDeviceID(tampered.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		refused(t, "tampered "+name, withPayload(t, document, tampered, nil), tamperedID, node.digest(), testNow.Add(time.Minute))
	}
}

func TestVerifyRefusesAnotherNode(t *testing.T) {
	node := newTestNode(t, testNodeID)
	other, err := identity.ParseDeviceID("6f1c5d2e-8a3b-4c7d-9e0f-1a2b3c4d5e70")
	if err != nil {
		t.Fatal(err)
	}
	refused(t, "another node", node.issue(t, testNow), other, node.digest(), testNow.Add(time.Minute))
}

func TestVerifyRefusesExpiredAndFuture(t *testing.T) {
	node := newTestNode(t, testNodeID)
	document := node.issue(t, testNow)
	refused(t, "at expiresAt", document, node.id, node.digest(), testNow.Add(Lifetime))
	refused(t, "after expiresAt", document, node.id, node.digest(), testNow.Add(Lifetime+time.Hour))
	refused(t, "31 s before issuedAt", document, node.id, node.digest(), testNow.Add(-31*time.Second))
	for _, now := range []time.Time{testNow.Add(-ClockSkew), testNow, testNow.Add(Lifetime - time.Second)} {
		if _, err := Verify(document, node.id, node.digest(), now); err != nil {
			t.Fatalf("Verify at %s = %v; want valid", now, err)
		}
	}
	if ClockSkew != 30*time.Second {
		t.Fatalf("ClockSkew = %s", ClockSkew)
	}
}

func TestVerifyRefusesALifetimeOtherThanTenMinutes(t *testing.T) {
	node := newTestNode(t, testNodeID)
	document, payload := decodeDocument(t, node.issue(t, testNow))
	for _, lifetime := range []time.Duration{11 * time.Minute, 9 * time.Minute, 0} {
		payload.ExpiresAt = testNow.Add(lifetime).Format(time.RFC3339)
		refused(t, "lifetime "+lifetime.String(), withPayload(t, document, payload, &node), node.id, node.digest(), testNow)
	}
}

func TestVerifyRefusesMalformedDocuments(t *testing.T) {
	node := newTestNode(t, testNodeID)
	original := node.issue(t, testNow)
	document, payload := decodeDocument(t, original)
	now := testNow.Add(time.Minute)
	sign := func(raw string) []byte {
		signed, err := linkwire.SignNodeDocument(Kind, []byte(raw), node.sign)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := signed.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return wire
	}
	signedKind := func(kind string) []byte {
		signed, err := linkwire.SignNodeDocument(kind, document.Payload, node.sign)
		if err != nil {
			t.Fatal(err)
		}
		wire, _ := signed.Encode()
		return wire
	}
	canonical, _ := json.Marshal(payload)
	cases := map[string][]byte{
		"empty":                   nil,
		"whitespace":              append(append([]byte(nil), original...), '\n'),
		"another kind":            signedKind("node.central-link-delete.v1"),
		"unknown member":          sign(string(canonical[:len(canonical)-1]) + `,"zone":"x"}`),
		"missing member":          sign(`{"expiresAt":"` + payload.ExpiresAt + `","issuedAt":"` + payload.IssuedAt + `","nodeID":"` + payload.NodeID + `","nonce":"` + payload.Nonce + `"}`),
		"unsorted members":        sign(`{"issuedAt":"` + payload.IssuedAt + `","expiresAt":"` + payload.ExpiresAt + `","nodeID":"` + payload.NodeID + `","nonce":"` + payload.Nonce + `","signingKey":"` + payload.SigningKey + `"}`),
		"fractional seconds":      sign(string(bytes.Replace(canonical, []byte(payload.IssuedAt), []byte("2026-10-28T12:00:00.5Z"), 1))),
		"offset time":             sign(string(bytes.Replace(canonical, []byte(payload.IssuedAt), []byte("2026-10-28T13:00:00+01:00"), 1))),
		"uppercase node ID":       sign(string(bytes.Replace(canonical, []byte(payload.NodeID), []byte("6F1C5D2E-8A3B-4C7D-9E0F-1A2B3C4D5E6F"), 1))),
		"padded nonce":            sign(string(bytes.Replace(canonical, []byte(payload.Nonce), []byte(payload.Nonce+"="), 1))),
		"short nonce":             sign(string(bytes.Replace(canonical, []byte(payload.Nonce), []byte(payload.Nonce[:40]), 1))),
		"zero nonce":              sign(string(bytes.Replace(canonical, []byte(payload.Nonce), []byte(base64.RawURLEncoding.EncodeToString(make([]byte, 32))), 1))),
		"payload not an object":   sign(`"` + payload.Nonce + `"`),
		"second value in payload": sign(string(canonical) + `{}`),
	}
	for name, wire := range cases {
		refused(t, name, wire, node.id, node.digest(), now)
	}
}

// vectorsFile is fixtures/erase-authorization-v1.json.
type vectorsFile struct {
	Kind          string
	SchemaVersion int
	NodeID        string
	SigningScalar string
	SigningKey    string
	Vectors       []struct {
		Expect, Note        string
		Document            string
		Now                 string
		NodeID              string
		SigningKeyDigest    string
		IssuedAt, ExpiresAt string
		Nonce, Payload      string
		RequesterDeviceID   string
	}
	// RouteCases are the route's answers by the requesting device's role
	// (internal/node/eraseauth reads them).
	RouteCases []struct {
		Name, Role string
	}
}

func TestEraseAuthorizationVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "Protocol", "node-sync-v1", "fixtures", "erase-authorization-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file vectorsFile
	if err := json.Unmarshal(raw, &file); err != nil || file.Kind != "node-sync-v1.erase-authorization-vectors" || file.SchemaVersion != 1 {
		t.Fatalf("vectors: %v", err)
	}
	scalar, err := base64.RawURLEncoding.DecodeString(file.SigningScalar)
	if err != nil {
		t.Fatal(err)
	}
	node := scalarNode(t, file.NodeID, scalar)
	if base64.RawURLEncoding.EncodeToString(node.public()) != file.SigningKey {
		t.Fatalf("signingKey is not the scalar's public key")
	}
	valid, invalid := 0, 0
	for index, vector := range file.Vectors {
		now, err := time.Parse(time.RFC3339, vector.Now)
		if err != nil {
			t.Fatalf("vector %d (%s): now: %v", index, vector.Note, err)
		}
		nodeID, digest := node.id, node.digest()
		if vector.NodeID != "" {
			if nodeID, err = identity.ParseDeviceID(vector.NodeID); err != nil {
				t.Fatal(err)
			}
		}
		if vector.SigningKeyDigest != "" {
			decoded, err := base64.RawURLEncoding.DecodeString(vector.SigningKeyDigest)
			if err != nil || len(decoded) != 32 {
				t.Fatalf("vector %d (%s): digest", index, vector.Note)
			}
			digest = [32]byte(decoded)
		}
		got, err := Verify([]byte(vector.Document), nodeID, digest, now)
		switch vector.Expect {
		case "valid":
			valid++
			if err != nil {
				t.Fatalf("vector %d (%s): %v", index, vector.Note, err)
			}
			nonce, _ := base64.RawURLEncoding.DecodeString(vector.Nonce)
			if got.RequesterDeviceID.String() != vector.RequesterDeviceID {
				t.Fatalf("vector %d (%s): requester = %s", index, vector.Note, got.RequesterDeviceID)
			}
			if got.NodeID != node.id || !bytes.Equal(got.SigningKey, node.public()) || got.IssuedAt.Format(time.RFC3339) != vector.IssuedAt || got.ExpiresAt.Format(time.RFC3339) != vector.ExpiresAt || !bytes.Equal(got.Nonce[:], nonce) {
				t.Fatalf("vector %d (%s): Verify = %+v", index, vector.Note, got)
			}
			// Issue with the vector's key, nonce and time makes exactly its
			// bytes: the payload, then the document (the signer hands back
			// the vector's signature once it has checked the transcript).
			document, err := linkwire.DecodeNodeDocument([]byte(vector.Document), Kind)
			if err != nil || string(document.Payload) != vector.Payload {
				t.Fatalf("vector %d (%s): payload = %s, %v", index, vector.Note, document.Payload, err)
			}
			issuedAt, _ := time.Parse(time.RFC3339, vector.IssuedAt)
			issued, err := Issue(node.id, got.RequesterDeviceID, node.public(), issuedAt, bytes.NewReader(nonce), func(transcript []byte) ([]byte, error) {
				if !bytes.Equal(transcript, trust.NodeDocumentTranscript(Kind, []byte(vector.Payload))) {
					t.Fatalf("vector %d (%s): Issue signed another transcript", index, vector.Note)
				}
				return document.Signature, nil
			})
			if err != nil || string(issued) != vector.Document {
				t.Fatalf("vector %d (%s): Issue = %s, %v; want %s", index, vector.Note, issued, err, vector.Document)
			}
		case "invalid":
			invalid++
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("vector %d (%s): Verify = %+v, %v; want ErrInvalid", index, vector.Note, got, err)
			}
		default:
			t.Fatalf("vector %d: expect %q", index, vector.Expect)
		}
	}
	if valid == 0 || invalid == 0 {
		t.Fatalf("vectors: %d valid, %d invalid", valid, invalid)
	}
}
