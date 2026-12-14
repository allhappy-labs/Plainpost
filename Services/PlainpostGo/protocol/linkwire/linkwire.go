// Package linkwire is the wire of the Central link (design §5, Batch 7): the
// optional add-on that joins a Node account to an identity at Central so the
// Node can send push through Plainpost's relay. Every push route names its
// transport (Transport): APNs today, others reserved. Central and the
// Sync Node both use it; the apps mirror it in Swift
// (Protocol/account-v1/fixtures/central-link-v1.json).
//
// Every JSON object here is canonical: keys in byte order, no unknown or
// missing members, byte arrays base64url without padding, times RFC 3339 in
// whole UTC seconds. Decoders re-encode and compare, so one value has one
// wire.
package linkwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// Kinds and route constants.
const (
	// Capability is listed in the Node's /v1/capabilities when it serves the
	// Central link routes below.
	Capability = "central_link.v1"

	// Node-signed documents (accounttrust's {"kind","payload","signature"}
	// with trust.NodeDocumentTranscript, operation node.document.verify).
	ChallengeKind     = "node.central-link-challenge.v1"
	DeletionOrderKind = "node.central-link-delete.v1"

	// Central-signed documents (CentralDocument, operation
	// central.document.verify, Central's trust-pagination key).
	LinkDocumentKind = "central.link.v1"
	EntitlementsKind = "central.link-entitlements.v1"

	// Central route bodies.
	LinkRequestKind          = "central.link-request.v1"
	LinkResultKind           = "central.link-result.v1"
	CredentialRequestKind    = "central.link-credential-request.v1"
	CredentialResultKind     = "central.link-credential.v1"
	RecipientsKind           = "central.link-recipients.v1"
	RecipientsResultKind     = "central.link-recipients-result.v1"
	LinkDeleteRequestKind    = "central.link-delete-request.v1"
	CentralProblemKind       = "central.link-problem.v1"
	NodeProblemKind          = "node.central-link-problem.v1"
	ChallengeResultKind      = "node.central-link-challenge-result.v1"
	LinkInstallKind          = "node.central-link-install.v1"
	LinkStateKind            = "node.central-link-state.v1"
	PushTokenKind            = "node.push-token.v1"
	PushTokenResultKind      = "node.push-token-result.v1"
	DeletionOrderResultKind  = "node.central-link-deletion-order.v1"
	StoredLinkKind           = "node.central-link-record.v1"
	FeaturePush              = "push"
	AuthorizationScheme      = "PlainpostLink"
	ProofHeader              = "Plainpost-Link-Proof"
	NoCredential             = "none"
	ChallengeLifetime        = 10 * time.Minute
	CredentialLifetime       = 30 * 24 * time.Hour
	ProofClockSkew           = 5 * time.Minute
	DeletionOrderLifetime    = 30 * 24 * time.Hour
	MaxRecipients            = 32
	MaxAPNsTokenBytes        = 128
	MaxTopicBytes            = 255
	MaxDocumentBytes         = 16 * 1024
	MaxAppleIdentityTokenLen = 16 * 1024
)

// Link states the Node reports in /v1/status and node.central-link-state.v1.
const (
	StateOn         = "on"
	StateOff        = "off"
	StateTurningOff = "turning-off"
)

// Transport is the push service a route goes through. Every push route on
// this wire names one, so a non-Apple client registers later by a new value,
// not a new wire (team-foundations design §4.3, owner decision D11). Both
// bodies that carry a route are requests a server decodes, so the set is
// closed (Protocol/README.md, forward-compatible rules): an unknown value is
// refused, and so is a reserved one until a release defines its route and
// Central serves it.
type Transport string

const (
	// TransportAPNs is Apple Push Notification service: the token is the
	// device token, with its topic and environment.
	TransportAPNs Transport = "apns"
	// TransportFCM (Firebase Cloud Messaging, Android) and TransportWNS
	// (Windows Push Notification Services) are reserved names.
	TransportFCM Transport = "fcm"
	TransportWNS Transport = "wns"
)

// Transports is every transport name the wire knows, served or reserved.
func Transports() []Transport { return []Transport{TransportAPNs, TransportFCM, TransportWNS} }

// Known says whether the name is one Transports lists.
func (value Transport) Known() bool {
	return value == TransportAPNs || value == TransportFCM || value == TransportWNS
}

// Served says whether a route on this transport is accepted today.
func (value Transport) Served() bool { return value == TransportAPNs }

// validRoute is a push route of a served transport: an APNs token with its
// topic and environment.
func validRoute(transport Transport, token []byte, topic, environment string) bool {
	switch transport {
	case TransportAPNs:
		return len(token) > 0 && len(token) <= MaxAPNsTokenBytes && validTopic(topic) && validEnvironment(environment)
	default:
		return false
	}
}

// Push-token registration states.
const (
	PushTokenRegistered = "registered"
	PushTokenWaiting    = "waiting"
)

// ErrInvalid is any wire that is not canonical or not well formed.
var ErrInvalid = errors.New("central link wire is invalid")

func b64(value []byte) string { return base64.RawURLEncoding.EncodeToString(value) }

func unb64(value string, size int) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || (size >= 0 && len(decoded) != size) {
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

// strict decodes document into target with no unknown members and nothing
// after it.
func strict(document []byte, target any) error {
	if len(document) == 0 || len(document) > MaxDocumentBytes {
		return ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return ErrInvalid
	}
	return nil
}

// canonical checks that document is exactly encode's output.
func canonical(document []byte, encode func() ([]byte, error)) error {
	again, err := encode()
	if err != nil || !bytes.Equal(again, document) {
		return ErrInvalid
	}
	return nil
}

func marshal(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, ErrInvalid
	}
	return bytes.TrimRight(buffer.Bytes(), "\n"), nil
}

// transcript is 4-byte big-endian length-prefixed parts.
func transcript(values ...[]byte) []byte {
	var result []byte
	for _, value := range values {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(value)))
		result = append(append(result, length[:]...), value...)
	}
	return result
}

var version1 = []byte{0, 1}

// AppleNonce is the Sign in with Apple nonce a device asks for when it turns
// notifications on: the token's nonce claim must be base64url of it, so an
// Apple token is good for one Node challenge only.
func AppleNonce(challengePayload []byte) [32]byte {
	return sha256.Sum256(transcript([]byte("Plainpost.CentralLink.AppleNonce.v1"), version1, challengePayload))
}

// NodeSigningKeyDigest is the SHA-256 of the Node's uncompressed P-256
// signing key, as the join code pins it.
func NodeSigningKeyDigest(signingPublicKey []byte) [32]byte {
	return sha256.Sum256(signingPublicKey)
}
