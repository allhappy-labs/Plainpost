// Package notification's wire implementation lives in the shared protocol
// package. This file is deliberately only a compatibility facade for Node
// producer callers and historical in-package conformance fixtures.
package notification

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/sha256"
	"io"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocol "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

type Recipient = protocol.Recipient
type RecipientStamp = protocol.RecipientStamp
type Content = protocol.Content
type ContentHints = protocol.ContentHints
type IdentityTokens = protocol.IdentityTokens
type EnvelopeInput = protocol.EnvelopeInput
type Header = protocol.Header
type OpenedEnvelope = protocol.OpenedEnvelope
type NodeSigner = protocol.NodeSigner
type P256Signer = protocol.P256Signer

var (
	ErrMalformed = protocol.ErrMalformed
	ErrExpired   = protocol.ErrExpired
	ErrConflict  = protocol.ErrConflict
)

const (
	envelopeLifetime   = protocol.EnvelopeLifetime
	routingHandleBytes = protocol.RoutingHandleBytes
	p256PublicKeyBytes = protocol.P256PublicKeyBytes
	hkdfSaltBytes      = protocol.HKDFSaltBytes
	gcmNonceBytes      = protocol.GCMNonceBytes
	signatureBytes     = protocol.SignatureBytes
	maxDeepLinkBytes   = protocol.MaxDeepLinkBytes
	maxSenderBytes     = protocol.MaxSenderBytes
	maxSubjectBytes    = protocol.MaxSubjectBytes
	maxPreviewBytes    = protocol.MaxPreviewBytes
	maxCiphertextBytes = protocol.MaxCiphertextBytes
	maxEnvelopeBytes   = protocol.MaxEnvelopeBytes
	maxBadge           = protocol.MaxBadge
	fixedHeaderBytes   = protocol.FixedHeaderBytes
)

const MaxBadge = protocol.MaxBadge

func NewP256Signer(producerDeviceID identity.DeviceID, key *ecdsa.PrivateKey) *P256Signer {
	return protocol.NewP256Signer(producerDeviceID, key)
}

// NewContentHints is protocol.NewContentHints.
func NewContentHints(accountAddress, fromAddress string, listUnsubscribe bool) ContentHints {
	return protocol.NewContentHints(accountAddress, fromAddress, listUnsubscribe)
}

func SealEnvelope(ctx context.Context, random io.Reader, input EnvelopeInput, signer any) ([]byte, error) {
	return protocol.SealEnvelope(ctx, random, input, signer)
}
func OpenEnvelope(wire []byte, recipient *ecdsa.PrivateKey, nodePublic ecdsa.PublicKey, now time.Time) (OpenedEnvelope, error) {
	return protocol.OpenEnvelope(wire, recipient, nodePublic, now)
}
func VerifyOpaqueEnvelope(wire []byte, nodePublic ecdsa.PublicKey, now time.Time) (Header, error) {
	return protocol.VerifyOpaqueEnvelope(wire, nodePublic, now)
}
func ParseOpaqueHeader(wire []byte) (Header, error) { return protocol.ParseOpaqueHeader(wire) }
func DeriveIdentityTokens(logical identity.LogicalMailboxID, messageID, threadID string) IdentityTokens {
	return protocol.DeriveIdentityTokens(logical, messageID, threadID)
}

func headerFromInput(input EnvelopeInput) Header { return protocol.HeaderFromInput(input) }
func ValidateContent(content Content) error      { return protocol.ValidateContent(content) }
func validateContent(content Content) error      { return protocol.ValidateContent(content) }
func validP256Point(value []byte) bool           { return protocol.ValidP256Point(value) }

func marshalContent(content Content, replay [32]byte, issuedAt, expiresAt time.Time) ([]byte, error) {
	return protocol.MarshalContentForTesting(content, replay, issuedAt, expiresAt)
}
func unmarshalContent(value []byte) (Content, [32]byte, time.Time, time.Time, error) {
	return protocol.UnmarshalContentForTesting(value)
}
func marshalHeader(header Header, ephemeral []byte, salt [hkdfSaltBytes]byte, nonce [gcmNonceBytes]byte) ([]byte, error) {
	return protocol.MarshalHeaderForTesting(header, ephemeral, salt, nonce)
}
func parseEnvelope(wire []byte) (Header, *ecdh.PublicKey, [hkdfSaltBytes]byte, [gcmNonceBytes]byte, []byte, [signatureBytes]byte, []byte, error) {
	return protocol.ParseEnvelopeForTesting(wire)
}
func deriveKey(shared, salt, aad []byte) ([]byte, error) {
	return protocol.DeriveKeyForTesting(shared, salt, aad)
}
func signatureDigest(unsigned []byte) [sha256.Size]byte {
	return protocol.SignatureDigestForTesting(unsigned)
}
func wipe(value []byte) { protocol.WipeForTesting(value) }
