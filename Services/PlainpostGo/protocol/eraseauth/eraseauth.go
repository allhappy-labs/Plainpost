// Package eraseauth is erase_authorization.v1: a short-lived document the
// Node signs for an admin device of its account (trust v2), naming that
// device, which hands it on with an erase request. A verifier (Sync Control,
// Central) that pins the Node's ID and signing-key digest learns from it that
// an admin device asked for the erase, so a party that only relays the
// request can't erase an account on its own
// (Protocol/node-sync-v1/erase-authorization.md).
//
// The document is a linkwire.NodeDocument of kind Kind, signed over
// trust.NodeDocumentTranscript (operation node.document.verify). Its payload
// is canonical JSON: keys in byte order, no unknown or missing members, byte
// arrays base64url without padding, times YYYY-MM-DDTHH:MM:SSZ. Decoding
// re-encodes and compares, so one authorization has one wire.
//
// Verify does not remember nonces: refusing a reused authorization within
// its lifetime is the verifier's job.
package eraseauth

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

const (
	// Kind is the signed document's kind.
	Kind = "node-account.erase-authorization.v1"
	// RequestKind is the device's request body's kind: the body is exactly
	// {"kind":"node-account.erase-authorization-request.v1"}.
	RequestKind = "node-account.erase-authorization-request.v1"
	// Lifetime is ExpiresAt − IssuedAt, exactly.
	Lifetime = 10 * time.Minute
	// ClockSkew is how far IssuedAt may be ahead of the verifier's clock.
	ClockSkew = 30 * time.Second

	maxDocumentBytes = 4 * 1024
)

// ErrInvalid is any authorization Verify refuses, and any Issue can't make.
var ErrInvalid = errors.New("erase authorization is invalid")

// Authorization is the signed payload: NodeID, holding SigningKey, issued it
// at IssuedAt for the admin device RequesterDeviceID, good until ExpiresAt.
type Authorization struct {
	NodeID            identity.DeviceID
	RequesterDeviceID identity.DeviceID
	SigningKey        []byte    // uncompressed P-256, 65 bytes
	IssuedAt          time.Time // UTC, whole seconds
	ExpiresAt         time.Time // IssuedAt + Lifetime exactly
	Nonce             [32]byte
}

type authorizationWire struct {
	ExpiresAt         string `json:"expiresAt"`
	IssuedAt          string `json:"issuedAt"`
	NodeID            string `json:"nodeID"`
	Nonce             string `json:"nonce"`
	RequesterDeviceID string `json:"requesterDeviceID"`
	SigningKey        string `json:"signingKey"`
}

// Issue signs a fresh authorization for the admin device requester: payload
// {"expiresAt","issuedAt","nodeID","nonce","requesterDeviceID","signingKey"}
// (canonical, sorted, base64url bytes, YYYY-MM-DDTHH:MM:SSZ) inside a
// linkwire.NodeDocument of kind Kind. The nonce is 32 bytes read from entropy
// (crypto/rand.Reader in production); sign is the Node's signing key over a
// transcript. The result is checked against signingKey before it is
// returned. Who may ask (an admin) is the Node route's rule.
func Issue(nodeID, requester identity.DeviceID, signingKey []byte, now time.Time, entropy io.Reader, sign func([]byte) ([]byte, error)) ([]byte, error) {
	if now.IsZero() || entropy == nil || sign == nil {
		return nil, ErrInvalid
	}
	issuedAt := now.UTC().Truncate(time.Second)
	value := Authorization{NodeID: nodeID, RequesterDeviceID: requester, SigningKey: append([]byte(nil), signingKey...), IssuedAt: issuedAt, ExpiresAt: issuedAt.Add(Lifetime)}
	if _, err := io.ReadFull(entropy, value.Nonce[:]); err != nil {
		return nil, ErrInvalid
	}
	payload, err := value.encode()
	if err != nil {
		return nil, err
	}
	document, err := linkwire.SignNodeDocument(Kind, payload, sign)
	if err != nil || !document.Verify(signingKey) {
		return nil, ErrInvalid
	}
	wire, err := document.Encode()
	if err != nil || len(wire) > maxDocumentBytes {
		return nil, ErrInvalid
	}
	return wire, nil
}

// Verify checks, in order: the document and payload decode strictly;
// NodeSigningKeyDigest(SigningKey) == expectedSigningKeyDigest; the
// signature with SigningKey; NodeID == expectedNodeID; ExpiresAt ==
// IssuedAt+Lifetime; IssuedAt <= now+ClockSkew and now < ExpiresAt. Every
// refusal is ErrInvalid.
func Verify(document []byte, expectedNodeID identity.DeviceID, expectedSigningKeyDigest [32]byte, now time.Time) (Authorization, error) {
	if len(document) == 0 || len(document) > maxDocumentBytes || now.IsZero() {
		return Authorization{}, ErrInvalid
	}
	decoded, err := linkwire.DecodeNodeDocument(document, Kind)
	if err != nil {
		return Authorization{}, ErrInvalid
	}
	value, err := decode(decoded.Payload)
	if err != nil {
		return Authorization{}, ErrInvalid
	}
	if linkwire.NodeSigningKeyDigest(value.SigningKey) != expectedSigningKeyDigest {
		return Authorization{}, ErrInvalid
	}
	if !decoded.Verify(value.SigningKey) {
		return Authorization{}, ErrInvalid
	}
	if expectedNodeID.IsZero() || value.NodeID != expectedNodeID {
		return Authorization{}, ErrInvalid
	}
	if !value.ExpiresAt.Equal(value.IssuedAt.Add(Lifetime)) {
		return Authorization{}, ErrInvalid
	}
	if value.IssuedAt.After(now.Add(ClockSkew)) || !now.Before(value.ExpiresAt) {
		return Authorization{}, ErrInvalid
	}
	return value, nil
}

func (value Authorization) encode() ([]byte, error) {
	if value.NodeID.IsZero() || value.RequesterDeviceID.IsZero() || value.RequesterDeviceID == value.NodeID || !validP256(value.SigningKey) || value.IssuedAt.IsZero() || value.ExpiresAt.IsZero() || value.Nonce == [32]byte{} {
		return nil, ErrInvalid
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(authorizationWire{ExpiresAt: formatTime(value.ExpiresAt), IssuedAt: formatTime(value.IssuedAt), NodeID: value.NodeID.String(), Nonce: b64(value.Nonce[:]), RequesterDeviceID: value.RequesterDeviceID.String(), SigningKey: b64(value.SigningKey)}); err != nil {
		return nil, ErrInvalid
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

func decode(payload []byte) (Authorization, error) {
	var wire authorizationWire
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&wire) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return Authorization{}, ErrInvalid
	}
	nodeID, err := identity.ParseDeviceID(wire.NodeID)
	if err != nil {
		return Authorization{}, ErrInvalid
	}
	requester, err := identity.ParseDeviceID(wire.RequesterDeviceID)
	if err != nil {
		return Authorization{}, ErrInvalid
	}
	issuedAt, err := parseTime(wire.IssuedAt)
	if err != nil {
		return Authorization{}, err
	}
	expiresAt, err := parseTime(wire.ExpiresAt)
	if err != nil {
		return Authorization{}, err
	}
	nonce, err := unb64(wire.Nonce, 32)
	if err != nil {
		return Authorization{}, err
	}
	signingKey, err := unb64(wire.SigningKey, 65)
	if err != nil {
		return Authorization{}, err
	}
	value := Authorization{NodeID: nodeID, RequesterDeviceID: requester, SigningKey: signingKey, IssuedAt: issuedAt, ExpiresAt: expiresAt, Nonce: [32]byte(nonce)}
	again, err := value.encode()
	if err != nil || !bytes.Equal(again, payload) {
		return Authorization{}, ErrInvalid
	}
	return value, nil
}

func validP256(value []byte) bool {
	if len(value) != 65 || value[0] != 4 {
		return false
	}
	_, err := ecdh.P256().NewPublicKey(value)
	return err == nil
}

func b64(value []byte) string { return base64.RawURLEncoding.EncodeToString(value) }

func unb64(value string, size int) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(decoded) != size {
		return nil, ErrInvalid
	}
	return decoded, nil
}

func formatTime(value time.Time) string {
	return value.UTC().Truncate(time.Second).Format(time.RFC3339)
}

func parseTime(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil || formatTime(parsed) != value {
		return time.Time{}, ErrInvalid
	}
	return parsed.UTC(), nil
}
