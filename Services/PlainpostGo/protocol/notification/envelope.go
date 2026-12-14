// Package notification owns the opaque, authenticated notification envelope
// produced after a mail projection commits. Its public surface is deliberately
// small: callers pass already-authorized bounded facts and receive one opaque
// wire value; canonical encoding, ECDH, AAD, and signatures remain internal.
package notification

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

const (
	envelopeMagic       = "PPN2"
	envelopeVersion     = byte(2)
	plaintextVersion    = byte(2)
	contentFormatV2     = byte(0xA2)
	contentFormatV3     = byte(0xA3)
	contentFormatV4     = byte(0xA4)
	envelopeLifetime    = 15 * time.Minute
	routingHandleBytes  = 32
	p256PublicKeyBytes  = 65
	hkdfSaltBytes       = 32
	gcmNonceBytes       = 12
	signatureBytes      = 64
	maxDeepLinkBytes    = 256
	maxSenderBytes      = 160
	maxSubjectBytes     = 200
	maxPreviewBytes     = 240
	maxPlaintextBytes   = 1024
	maxCiphertextBytes  = 2048
	maxEnvelopeBytes    = 4096
	maxBadge            = 999
	maxHintAddressBytes = 254
	// Hint tags and flag bits are wire values: never reuse one.
	hintTagAccountAddress   = byte(1)
	hintTagFromAddress      = byte(2)
	hintTagFlags            = byte(3)
	hintFlagListUnsubscribe = byte(1)
	hintTagPadding          = byte(0xFF)
	logicalMailboxBytes     = 32
	fixedHeaderBytes        = 4 + 1 + routingHandleBytes + 16 + 16 + logicalMailboxBytes + 8 + 8 + 8 + 32 + 2 + 32 + 32 + 8 + 8 + 32 + p256PublicKeyBytes + hkdfSaltBytes + gcmNonceBytes
	signatureDomain         = "Plainpost.ProducerNotification.v2.signature"
	hkdfDomain              = "Plainpost.ProducerNotification.v2.content-key"
)

// Exported protocol bounds are shared by Node and Central adapters. Keeping
// these in the protocol package prevents wire implementations from drifting.
const (
	EnvelopeLifetime    = envelopeLifetime
	RoutingHandleBytes  = routingHandleBytes
	LogicalMailboxBytes = logicalMailboxBytes
	P256PublicKeyBytes  = p256PublicKeyBytes
	HKDFSaltBytes       = hkdfSaltBytes
	GCMNonceBytes       = gcmNonceBytes
	SignatureBytes      = signatureBytes
	MaxDeepLinkBytes    = maxDeepLinkBytes
	MaxSenderBytes      = maxSenderBytes
	MaxSubjectBytes     = maxSubjectBytes
	MaxPreviewBytes     = maxPreviewBytes
	MaxPlaintextBytes   = maxPlaintextBytes
	MaxCiphertextBytes  = maxCiphertextBytes
	MaxEnvelopeBytes    = maxEnvelopeBytes
	MaxBadge            = maxBadge
	FixedHeaderBytes    = fixedHeaderBytes
)

var (
	ErrMalformed = errors.New("notification envelope malformed")
	ErrExpired   = errors.New("notification envelope expired")
	ErrConflict  = errors.New("notification envelope conflict")
)

// Recipient is the minimum, non-secret routing and agreement-key material
// that an already-current account-trust adapter hands to the producer.
type Recipient struct {
	DeviceID           identity.DeviceID
	RoutingHandle      [routingHandleBytes]byte
	AgreementPublicKey []byte
	// Stamp is the trust head a producer stamps this recipient's envelopes
	// with when it differs per recipient (a Sync Node's Central link,
	// Batch 7: each device registered the head its notification extension
	// checks). Zero means the recipient set's own head. It is producer state
	// only and never serialized.
	Stamp RecipientStamp
}

// RecipientStamp is a trust-chain position a recipient's envelopes carry.
type RecipientStamp struct {
	Epoch    identity.TrustEpoch
	Revision uint64
	Head     [32]byte
}

// IsZero reports whether no per-recipient stamp is set.
func (stamp RecipientStamp) IsZero() bool { return stamp == RecipientStamp{} }

// HeaderFromInput is the canonical projection from producer facts to the
// signed wire header.
func HeaderFromInput(input EnvelopeInput) Header { return headerFromInput(input) }

// ValidateContent validates the protocol's bounded plaintext presentation.
func ValidateContent(content Content) error { return validateContent(content) }

// ValidP256Point reports whether value is a canonical P-256 public point.
func ValidP256Point(value []byte) bool { return validP256Point(value) }

// The following narrow helpers are retained for conformance fixtures. They
// expose canonical protocol operations without duplicating their
// implementation in Node packages.
func MarshalContentForTesting(content Content, replay [32]byte, issuedAt, expiresAt time.Time) ([]byte, error) {
	return marshalContent(content, replay, issuedAt, expiresAt)
}
func UnmarshalContentForTesting(value []byte) (Content, [32]byte, time.Time, time.Time, error) {
	return unmarshalContent(value)
}
func MarshalHeaderForTesting(header Header, ephemeral []byte, salt [HKDFSaltBytes]byte, nonce [GCMNonceBytes]byte) ([]byte, error) {
	return marshalHeader(header, ephemeral, salt, nonce)
}
func ParseEnvelopeForTesting(wire []byte) (Header, *ecdh.PublicKey, [HKDFSaltBytes]byte, [GCMNonceBytes]byte, []byte, [SignatureBytes]byte, []byte, error) {
	return parseEnvelope(wire)
}
func DeriveKeyForTesting(shared, salt, aad []byte) ([]byte, error) {
	return deriveKey(shared, salt, aad)
}
func SignatureDigestForTesting(unsigned []byte) [sha256.Size]byte { return signatureDigest(unsigned) }
func WipeForTesting(value []byte)                                 { wipe(value) }

// Content is the only plaintext accepted by the envelope module. It is
// deliberately presentation-bounded and cannot carry provider transcripts,
// HTML, attachment data, or credentials.
type Content struct {
	// Kind is new mail (format 0xA2) unless set; any other kind encodes as 0xA3.
	Kind Kind
	// Identity fields are stable, independently scoped opaque coordinates.
	MailboxToken string
	ThreadToken  string
	MessageToken string
	Sender       string
	Subject      string
	Preview      string
	Badge        uint16
	Hints        ContentHints
}

// ContentHints are the facts a recipient's notification extension sorts new
// mail by (Important, All or None), sealed with the rest of the content. Only new
// mail carries them, in format 0xA4, padded to MaxPlaintextBytes so a hint's
// length can't be read from the ciphertext's; none at all keeps the 0xA2 bytes,
// which is what the Generic policy sends.
type ContentHints struct {
	AccountAddress  string
	FromAddress     string
	ListUnsubscribe bool
}

// NewContentHints lowercases the addresses and leaves out one the envelope
// wouldn't accept: an alert is never refused over a hint.
func NewContentHints(accountAddress, fromAddress string, listUnsubscribe bool) ContentHints {
	normalize := func(value string) string {
		value = strings.ToLower(strings.TrimSpace(value))
		if !validHintAddress(value) {
			return ""
		}
		return value
	}
	return ContentHints{AccountAddress: normalize(accountAddress), FromAddress: normalize(fromAddress), ListUnsubscribe: listUnsubscribe}
}

func validHintAddress(value string) bool {
	return len(value) <= maxHintAddressBytes && utf8.ValidString(value) && !hasUnsafeControl(value)
}

// hintBlock is the hint TLVs: tag byte, length byte, value. It ends the 0xA4
// plaintext under a uint16 length, and readers skip tags and flag bits they
// don't know, so a later hint needs no new format and padding is just a tag no
// reader knows.
func hintBlock(hints ContentHints) []byte {
	block := make([]byte, 0, 2*(2+maxHintAddressBytes)+3)
	for _, entry := range []struct {
		tag   byte
		value string
	}{{hintTagAccountAddress, hints.AccountAddress}, {hintTagFromAddress, hints.FromAddress}} {
		if entry.value != "" {
			block = append(block, entry.tag, byte(len(entry.value)))
			block = append(block, entry.value...)
		}
	}
	if hints.ListUnsubscribe {
		block = append(block, hintTagFlags, 1, hintFlagListUnsubscribe)
	}
	return block
}

// appendHintPadding fills free bytes (zero or at least the two of an empty
// entry) with padding entries.
func appendHintPadding(block []byte, free int) []byte {
	for free > 0 {
		size := min(free-2, math.MaxUint8)
		if free-2-size == 1 {
			size-- // leave two for one more entry, not an unfillable one
		}
		block = append(block, hintTagPadding, byte(size))
		block = append(block, make([]byte, size)...)
		free -= 2 + size
	}
	return block
}

func parseHintBlock(block []byte) (ContentHints, error) {
	var hints ContentHints
	seen := map[byte]bool{}
	for len(block) > 0 {
		if len(block) < 2 || int(block[1]) > len(block)-2 {
			return ContentHints{}, ErrMalformed
		}
		tag, value := block[0], block[2:2+int(block[1])]
		block = block[2+len(value):]
		switch tag {
		case hintTagAccountAddress, hintTagFromAddress:
			if seen[tag] || len(value) == 0 || !validHintAddress(string(value)) {
				return ContentHints{}, ErrMalformed
			}
			if tag == hintTagAccountAddress {
				hints.AccountAddress = string(value)
			} else {
				hints.FromAddress = string(value)
			}
		case hintTagFlags:
			if seen[tag] || len(value) == 0 {
				return ContentHints{}, ErrMalformed
			}
			hints.ListUnsubscribe = value[0]&hintFlagListUnsubscribe != 0
		}
		seen[tag] = true
	}
	return hints, nil
}

// ContentPlaintextOverflow is how many bytes content's plaintext, with at least
// an empty padding entry when hinted, runs past MaxPlaintextBytes; zero or less
// fits.
func ContentPlaintextOverflow(content Content) int {
	size := 1 + 1 + 2*6 + len(content.MailboxToken) + len(content.ThreadToken) + len(content.MessageToken) + len(content.Sender) + len(content.Subject) + len(content.Preview) + 2 + 32 + 8 + 8
	if content.Kind != KindNewMail {
		size++
	}
	if content.Hints != (ContentHints{}) {
		size += 2 + len(hintBlock(content.Hints)) + 2
	}
	return size - maxPlaintextBytes
}

// EnvelopeInput holds the authority coordinates bound to both AAD and the
// Node signature. Account is validation-only and is never serialized.
type EnvelopeInput struct {
	Account   identity.AccountID
	Recipient Recipient
	// NodeID is retained only so the existing Node adapter can be migrated in
	// one atomic release. New callers must set ProducerDeviceID.
	NodeID                       identity.DeviceID
	ProducerDeviceID             identity.DeviceID
	LogicalMailboxID             identity.LogicalMailboxID
	ProducerAssignmentGeneration uint64
	TrustEpoch                   identity.TrustEpoch
	TrustRevision                uint64
	TrustHead                    [32]byte
	PolicyVersion                uint16
	MessageDigest                [32]byte
	ReplayID                     [32]byte
	CollapseDigest               [32]byte
	IssuedAt                     time.Time
	Content                      Content
}

// Header is the bounded, plaintext routing/authentication portion of an
// envelope. It intentionally omits account, mail, provider, and endpoint
// identities so it is safe for a ciphertext-only relay to retain.
type Header struct {
	RecipientRoutingHandle       [routingHandleBytes]byte
	RecipientDeviceID            identity.DeviceID
	ProducerDeviceID             identity.DeviceID
	LogicalMailboxID             identity.LogicalMailboxID
	ProducerAssignmentGeneration uint64
	// NodeID is an internal migration alias; it is never serialized separately.
	NodeID         identity.DeviceID
	TrustEpoch     identity.TrustEpoch
	TrustRevision  uint64
	TrustHead      [32]byte
	PolicyVersion  uint16
	MessageDigest  [32]byte
	ReplayID       [32]byte
	IssuedAt       time.Time
	ExpiresAt      time.Time
	CollapseDigest [32]byte
}

// OpenedEnvelope is returned only to a recipient which supplied the matching
// P-256 private key and a current Node signing public key.
type OpenedEnvelope struct {
	Header  Header
	Content Content
}

// NodeSigner keeps private Node signing-key custody outside this package.
// SignDigest must return a raw 64-byte P-256 low-S signature.
type ProducerSigner interface {
	ProducerDeviceID() identity.DeviceID
	SignDigest(context.Context, [sha256.Size]byte) ([signatureBytes]byte, error)
}

// NodeSigner is kept as a source-level adapter for the existing Sync Node
// package. It does not define a second wire format or alter producer auth.
type NodeSigner interface {
	NodeID() identity.DeviceID
	SignDigest(context.Context, [sha256.Size]byte) ([signatureBytes]byte, error)
}

// P256Signer is the small mounted-key adapter usable by later startup
// assembly. Tests can supply a narrower fake NodeSigner instead.
type P256Signer struct {
	producerDeviceID identity.DeviceID
	key              *ecdsa.PrivateKey
}

func NewP256Signer(producerDeviceID identity.DeviceID, key *ecdsa.PrivateKey) *P256Signer {
	return &P256Signer{producerDeviceID: producerDeviceID, key: key}
}

func (signer *P256Signer) ProducerDeviceID() identity.DeviceID {
	if signer == nil {
		return identity.DeviceID{}
	}
	return signer.producerDeviceID
}

func (signer *P256Signer) NodeID() identity.DeviceID { return signer.ProducerDeviceID() }

func (signer *P256Signer) SignDigest(ctx context.Context, digest [sha256.Size]byte) ([signatureBytes]byte, error) {
	var result [signatureBytes]byte
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if signer == nil || signer.producerDeviceID.IsZero() || signer.key == nil || signer.key.Curve != elliptic.P256() || signer.key.D == nil {
		return result, fmt.Errorf("%w: producer signer is unavailable", ErrConflict)
	}
	r, s, err := ecdsa.Sign(rand.Reader, signer.key, digest[:])
	if err != nil {
		return result, fmt.Errorf("sign notification envelope: %w", err)
	}
	order := elliptic.P256().Params().N
	halfOrder := new(big.Int).Rsh(new(big.Int).Set(order), 1)
	if s.Cmp(halfOrder) > 0 {
		s.Sub(order, s)
	}
	r.FillBytes(result[:32])
	s.FillBytes(result[32:])
	return result, nil
}

// SealEnvelope serializes one canonical v1 envelope. The supplied random
// source is intentionally explicit for deterministic conformance fixtures;
// production passes crypto/rand.Reader.
func SealEnvelope(ctx context.Context, random io.Reader, input EnvelopeInput, suppliedSigner any) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	signer := normalizeSigner(suppliedSigner)
	if err := validateInput(input, signer); err != nil {
		return nil, err
	}
	if random == nil {
		return nil, fmt.Errorf("%w: random source is unavailable", ErrConflict)
	}
	header := headerFromInput(input)
	plaintext, err := marshalContent(input.Content, input.ReplayID, header.IssuedAt, header.ExpiresAt)
	if err != nil {
		return nil, err
	}
	defer wipe(plaintext)

	recipient, err := ecdh.P256().NewPublicKey(input.Recipient.AgreementPublicKey)
	if err != nil {
		return nil, fmt.Errorf("%w: recipient agreement key", ErrMalformed)
	}
	ephemeralBytes := make([]byte, 32)
	if _, err := io.ReadFull(random, ephemeralBytes); err != nil {
		return nil, fmt.Errorf("read notification ephemeral key: %w", err)
	}
	ephemeral, err := ecdh.P256().NewPrivateKey(ephemeralBytes)
	wipe(ephemeralBytes)
	if err != nil {
		return nil, fmt.Errorf("generate notification ephemeral key: %w", err)
	}
	shared, err := ephemeral.ECDH(recipient)
	if err != nil {
		return nil, fmt.Errorf("derive notification shared secret: %w", err)
	}
	defer wipe(shared)
	var salt [hkdfSaltBytes]byte
	var nonce [gcmNonceBytes]byte
	if _, err := io.ReadFull(random, salt[:]); err != nil {
		return nil, fmt.Errorf("read notification salt: %w", err)
	}
	if _, err := io.ReadFull(random, nonce[:]); err != nil {
		return nil, fmt.Errorf("read notification nonce: %w", err)
	}
	encodedHeader, err := marshalHeader(header, ephemeral.PublicKey().Bytes(), salt, nonce)
	if err != nil {
		return nil, err
	}
	key, err := deriveKey(shared, salt[:], encodedHeader)
	if err != nil {
		return nil, err
	}
	defer wipe(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize notification cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize notification GCM: %w", err)
	}
	ciphertext := gcm.Seal(nil, nonce[:], plaintext, encodedHeader)
	defer wipe(ciphertext)
	if len(ciphertext) > maxCiphertextBytes {
		return nil, fmt.Errorf("%w: notification ciphertext exceeds bound", ErrConflict)
	}
	unsigned := make([]byte, 0, len(encodedHeader)+2+len(ciphertext))
	unsigned = append(unsigned, encodedHeader...)
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(len(ciphertext)))
	unsigned = append(unsigned, length[:]...)
	unsigned = append(unsigned, ciphertext...)
	digest := signatureDigest(unsigned)
	signature, err := signer.SignDigest(ctx, digest)
	if err != nil {
		return nil, fmt.Errorf("sign notification envelope: %w", err)
	}
	if !validLowSSignature(signature) {
		return nil, fmt.Errorf("%w: Node signer returned a noncanonical signature", ErrConflict)
	}
	wire := append(unsigned, signature[:]...)
	if len(wire) > maxEnvelopeBytes {
		return nil, fmt.Errorf("%w: notification envelope exceeds bound", ErrConflict)
	}
	return wire, nil
}

func normalizeSigner(value any) ProducerSigner {
	if signer, ok := value.(ProducerSigner); ok {
		return signer
	}
	if signer, ok := value.(NodeSigner); ok {
		return producerSignerAdapter{signer: signer}
	}
	return nil
}

type producerSignerAdapter struct{ signer NodeSigner }

func (adapter producerSignerAdapter) ProducerDeviceID() identity.DeviceID {
	return adapter.signer.NodeID()
}
func (adapter producerSignerAdapter) SignDigest(ctx context.Context, digest [sha256.Size]byte) ([signatureBytes]byte, error) {
	return adapter.signer.SignDigest(ctx, digest)
}

// OpenEnvelope parses, authenticates, and decrypts a canonical v1 envelope.
func OpenEnvelope(wire []byte, recipient *ecdsa.PrivateKey, nodePublic ecdsa.PublicKey, now time.Time) (OpenedEnvelope, error) {
	var result OpenedEnvelope
	header, ephemeral, salt, nonce, ciphertext, signature, unsigned, err := parseEnvelope(wire)
	if err != nil {
		return result, err
	}
	digest := signatureDigest(unsigned)
	if !validECDSAPublic(&nodePublic) || !validLowSSignature(signature) || !ecdsa.Verify(&nodePublic, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
		return result, fmt.Errorf("%w: notification signature", ErrMalformed)
	}
	if !now.Before(header.ExpiresAt) || now.Before(header.IssuedAt) {
		return result, ErrExpired
	}
	private, err := ecdhPrivate(recipient)
	if err != nil {
		return result, fmt.Errorf("%w: recipient private key", ErrMalformed)
	}
	shared, err := private.ECDH(ephemeral)
	if err != nil {
		return result, fmt.Errorf("%w: notification shared secret", ErrMalformed)
	}
	defer wipe(shared)
	encodedHeader, err := marshalHeader(header, ephemeral.Bytes(), salt, nonce)
	if err != nil {
		return result, err
	}
	key, err := deriveKey(shared, salt[:], encodedHeader)
	if err != nil {
		return result, err
	}
	defer wipe(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return result, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return result, err
	}
	plaintext, err := gcm.Open(nil, nonce[:], ciphertext, encodedHeader)
	if err != nil {
		return result, fmt.Errorf("%w: notification ciphertext", ErrMalformed)
	}
	defer wipe(plaintext)
	content, replay, issuedAt, expiresAt, err := unmarshalContent(plaintext)
	if err != nil || replay != header.ReplayID || !issuedAt.Equal(header.IssuedAt) || !expiresAt.Equal(header.ExpiresAt) {
		return result, fmt.Errorf("%w: notification plaintext", ErrMalformed)
	}
	return OpenedEnvelope{Header: header, Content: content}, nil
}

// VerifyOpaqueEnvelope verifies the fixed v1 syntax, expiry, and Node
// signature without accepting a recipient private key or exposing plaintext.
// It is the only envelope operation a ciphertext-only relay needs.
func VerifyOpaqueEnvelope(wire []byte, nodePublic ecdsa.PublicKey, now time.Time) (Header, error) {
	header, _, _, _, ciphertext, signature, unsigned, err := parseEnvelope(wire)
	if err != nil {
		return Header{}, err
	}
	defer wipe(ciphertext)
	digest := signatureDigest(unsigned)
	if !validECDSAPublic(&nodePublic) || !validLowSSignature(signature) || !ecdsa.Verify(&nodePublic, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
		return Header{}, fmt.Errorf("%w: notification signature", ErrMalformed)
	}
	if !now.Before(header.ExpiresAt) || now.Before(header.IssuedAt) {
		return Header{}, ErrExpired
	}
	return header, nil
}

// ParseOpaqueHeader checks exact v1 framing and canonical header coordinates
// without accepting a key or content. Durable adapters use it to prove their
// separately indexed routing/trust columns still match the stored envelope.
func ParseOpaqueHeader(wire []byte) (Header, error) {
	header, _, _, _, ciphertext, _, _, err := parseEnvelope(wire)
	if err != nil {
		return Header{}, err
	}
	wipe(ciphertext)
	return header, nil
}

func headerFromInput(input EnvelopeInput) Header {
	issued := input.IssuedAt.UTC().Truncate(time.Second)
	producerID := input.ProducerDeviceID
	if producerID.IsZero() {
		producerID = input.NodeID
	}
	return Header{RecipientRoutingHandle: input.Recipient.RoutingHandle, RecipientDeviceID: input.Recipient.DeviceID, ProducerDeviceID: producerID, NodeID: producerID, LogicalMailboxID: input.LogicalMailboxID, ProducerAssignmentGeneration: input.ProducerAssignmentGeneration, TrustEpoch: input.TrustEpoch, TrustRevision: input.TrustRevision, TrustHead: input.TrustHead, PolicyVersion: input.PolicyVersion, MessageDigest: input.MessageDigest, ReplayID: input.ReplayID, IssuedAt: issued, ExpiresAt: issued.Add(envelopeLifetime), CollapseDigest: input.CollapseDigest}
}

func validateInput(input EnvelopeInput, signer ProducerSigner) error {
	producerID := input.ProducerDeviceID
	if producerID.IsZero() {
		producerID = input.NodeID
	}
	if signer == nil || input.Account.IsZero() || input.Recipient.DeviceID.IsZero() || producerID.IsZero() || producerID != signer.ProducerDeviceID() || input.LogicalMailboxID == (identity.LogicalMailboxID{}) || input.ProducerAssignmentGeneration == 0 || input.TrustEpoch == 0 || uint64(input.TrustEpoch) > math.MaxInt64 || input.TrustRevision == 0 || input.PolicyVersion == 0 || input.IssuedAt.IsZero() || input.IssuedAt.Nanosecond() != 0 || input.TrustHead == [32]byte{} || input.MessageDigest == [32]byte{} || input.ReplayID == [32]byte{} || input.CollapseDigest == [32]byte{} {
		return fmt.Errorf("%w: envelope authority coordinates", ErrConflict)
	}
	if input.Recipient.RoutingHandle == [routingHandleBytes]byte{} || !validP256Point(input.Recipient.AgreementPublicKey) {
		return fmt.Errorf("%w: envelope recipient", ErrConflict)
	}
	return validateContent(input.Content)
}

func validateContent(content Content) error {
	if !content.Kind.Valid() {
		return fmt.Errorf("%w: notification kind", ErrConflict)
	}
	mailboxToken, threadToken, messageToken := content.MailboxToken, content.ThreadToken, content.MessageToken
	for index, value := range []struct {
		name  string
		value string
		max   int
	}{{"mailbox token", mailboxToken, maxDeepLinkBytes}, {"thread token", threadToken, maxDeepLinkBytes}, {"message token", messageToken, maxDeepLinkBytes}, {"sender", content.Sender, maxSenderBytes}, {"subject", content.Subject, maxSubjectBytes}, {"preview", content.Preview, maxPreviewBytes}} {
		// Sender and Subject mode keeps the fourth, length-prefixed field but
		// canonically encodes it with zero bytes. The identity fields remain
		// mandatory and are never provider-readable.
		if (index < 3 && value.value == "") || index >= 3 && index != 5 && value.value == "" || !utf8.ValidString(value.value) || len(value.value) > value.max || hasUnsafeControl(value.value) {
			return fmt.Errorf("%w: notification %s", ErrConflict, value.name)
		}
	}
	if content.Badge > maxBadge {
		return fmt.Errorf("%w: notification badge", ErrConflict)
	}
	if content.Hints != (ContentHints{}) && content.Kind != KindNewMail {
		return fmt.Errorf("%w: notification hints on a typed event", ErrConflict)
	}
	if !validHintAddress(content.Hints.AccountAddress) || !validHintAddress(content.Hints.FromAddress) {
		return fmt.Errorf("%w: notification hint address", ErrConflict)
	}
	return nil
}

func hasUnsafeControl(value string) bool {
	for _, character := range value {
		if (unicode.IsControl(character) || unicode.Is(unicode.Cf, character)) && character != '\u200c' && character != '\u200d' {
			return true
		}
	}
	return false
}

func marshalContent(content Content, replay [32]byte, issuedAt, expiresAt time.Time) ([]byte, error) {
	if err := validateContent(content); err != nil {
		return nil, err
	}
	if issuedAt.Unix() <= 0 || expiresAt.Unix() <= 0 || issuedAt.Nanosecond() != 0 || expiresAt.Nanosecond() != 0 || !issuedAt.Before(expiresAt) || expiresAt.Sub(issuedAt) != envelopeLifetime {
		return nil, fmt.Errorf("%w: notification plaintext times", ErrConflict)
	}
	result := make([]byte, 0, maxPlaintextBytes)
	result = append(result, plaintextVersion)
	hinted := content.Hints != (ContentHints{})
	switch {
	case hinted:
		result = append(result, contentFormatV4)
	case content.Kind == KindNewMail:
		result = append(result, contentFormatV2)
	default:
		result = append(result, contentFormatV3, byte(content.Kind))
	}
	mailboxToken, threadToken, messageToken := content.MailboxToken, content.ThreadToken, content.MessageToken
	fields := []string{mailboxToken, threadToken, messageToken, content.Sender, content.Subject, content.Preview}
	for _, value := range fields {
		var length [2]byte
		binary.BigEndian.PutUint16(length[:], uint16(len(value)))
		result = append(result, length[:]...)
		result = append(result, value...)
	}
	var badge [2]byte
	binary.BigEndian.PutUint16(badge[:], content.Badge)
	result = append(result, badge[:]...)
	result = append(result, replay[:]...)
	var timestamp [8]byte
	binary.BigEndian.PutUint64(timestamp[:], uint64(issuedAt.Unix()))
	result = append(result, timestamp[:]...)
	binary.BigEndian.PutUint64(timestamp[:], uint64(expiresAt.Unix()))
	result = append(result, timestamp[:]...)
	if hinted {
		if ContentPlaintextOverflow(content) > 0 {
			wipe(result)
			return nil, fmt.Errorf("%w: notification plaintext exceeds bound", ErrConflict)
		}
		block := hintBlock(content.Hints)
		block = appendHintPadding(block, maxPlaintextBytes-len(result)-2-len(block))
		result = binary.BigEndian.AppendUint16(result, uint16(len(block)))
		result = append(result, block...)
	}
	if len(result) > maxPlaintextBytes {
		wipe(result)
		return nil, fmt.Errorf("%w: notification plaintext exceeds bound", ErrConflict)
	}
	return result, nil
}

func unmarshalContent(value []byte) (Content, [32]byte, time.Time, time.Time, error) {
	var replay [32]byte
	if len(value) < 1+4*2+2+32+8+8 || len(value) > maxPlaintextBytes || value[0] != plaintextVersion {
		return Content{}, replay, time.Time{}, time.Time{}, ErrMalformed
	}
	value = value[1:]
	kind := KindNewMail
	hinted := false
	switch {
	case len(value) > 0 && value[0] == contentFormatV2:
		value = value[1:]
	case len(value) > 0 && value[0] == contentFormatV4:
		value = value[1:]
		hinted = true
	case len(value) > 1 && value[0] == contentFormatV3:
		kind = Kind(value[1])
		if kind == KindNewMail || !kind.Valid() {
			return Content{}, replay, time.Time{}, time.Time{}, ErrMalformed
		}
		value = value[2:]
	default:
		return Content{}, replay, time.Time{}, time.Time{}, ErrMalformed
	}
	fieldCount := 6
	parts := make([]string, fieldCount)
	for index := range parts {
		if len(value) < 2 {
			return Content{}, replay, time.Time{}, time.Time{}, ErrMalformed
		}
		length := int(binary.BigEndian.Uint16(value[:2]))
		value = value[2:]
		if index < 5 && length == 0 || length > len(value) {
			return Content{}, replay, time.Time{}, time.Time{}, ErrMalformed
		}
		parts[index] = string(value[:length])
		value = value[length:]
	}
	const fixedTail = 2 + len(replay) + 8 + 8
	var hints ContentHints
	if hinted {
		if len(value) < fixedTail+2 || int(binary.BigEndian.Uint16(value[fixedTail:fixedTail+2])) != len(value)-fixedTail-2 {
			return Content{}, replay, time.Time{}, time.Time{}, ErrMalformed
		}
		var err error
		if hints, err = parseHintBlock(value[fixedTail+2:]); err != nil {
			return Content{}, replay, time.Time{}, time.Time{}, err
		}
		value = value[:fixedTail]
	}
	if len(value) != fixedTail {
		return Content{}, replay, time.Time{}, time.Time{}, ErrMalformed
	}
	badge := binary.BigEndian.Uint16(value[:2])
	copy(replay[:], value[2:])
	issuedRaw := binary.BigEndian.Uint64(value[2+len(replay) : 2+len(replay)+8])
	expiresRaw := binary.BigEndian.Uint64(value[2+len(replay)+8 : fixedTail])
	if issuedRaw == 0 || expiresRaw == 0 || issuedRaw > math.MaxInt64 || expiresRaw > math.MaxInt64 {
		return Content{}, replay, time.Time{}, time.Time{}, ErrMalformed
	}
	issuedAt := time.Unix(int64(issuedRaw), 0).UTC()
	expiresAt := time.Unix(int64(expiresRaw), 0).UTC()
	content := Content{Kind: kind, MailboxToken: parts[0], ThreadToken: parts[1], MessageToken: parts[2], Sender: parts[3], Subject: parts[4], Preview: parts[5], Badge: badge, Hints: hints}
	if err := validateContent(content); err != nil || issuedAt.Nanosecond() != 0 || expiresAt.Nanosecond() != 0 || !issuedAt.Before(expiresAt) || expiresAt.Sub(issuedAt) != envelopeLifetime {
		return Content{}, replay, time.Time{}, time.Time{}, ErrMalformed
	}
	return content, replay, issuedAt, expiresAt, nil
}

func marshalHeader(header Header, ephemeral []byte, salt [hkdfSaltBytes]byte, nonce [gcmNonceBytes]byte) ([]byte, error) {
	if len(ephemeral) != p256PublicKeyBytes || !validP256Point(ephemeral) || header.RecipientRoutingHandle == [routingHandleBytes]byte{} || header.RecipientDeviceID.IsZero() || header.ProducerDeviceID.IsZero() || header.TrustEpoch == 0 || uint64(header.TrustEpoch) > math.MaxInt64 || header.TrustRevision == 0 || header.TrustRevision > math.MaxInt64 || header.PolicyVersion == 0 || header.TrustHead == [32]byte{} || header.MessageDigest == [32]byte{} || header.ReplayID == [32]byte{} || header.CollapseDigest == [32]byte{} || header.IssuedAt.Unix() <= 0 || header.ExpiresAt.Unix() <= 0 || header.IssuedAt.Nanosecond() != 0 || header.ExpiresAt.Nanosecond() != 0 || !header.IssuedAt.Before(header.ExpiresAt) || header.ExpiresAt.Sub(header.IssuedAt) != envelopeLifetime {
		return nil, fmt.Errorf("%w: envelope header", ErrMalformed)
	}
	result := make([]byte, 0, fixedHeaderBytes)
	result = append(result, envelopeMagic...)
	result = append(result, envelopeVersion)
	result = append(result, header.RecipientRoutingHandle[:]...)
	recipientID := uuid.UUID(header.RecipientDeviceID)
	producerID := uuid.UUID(header.ProducerDeviceID)
	result = append(result, recipientID[:]...)
	result = append(result, producerID[:]...)
	result = append(result, header.LogicalMailboxID[:]...)
	var values [8]byte
	binary.BigEndian.PutUint64(values[:], header.TrustEpoch.Uint64())
	result = append(result, values[:]...)
	binary.BigEndian.PutUint64(values[:], header.TrustRevision)
	result = append(result, values[:]...)
	binary.BigEndian.PutUint64(values[:], header.ProducerAssignmentGeneration)
	result = append(result, values[:]...)
	result = append(result, header.TrustHead[:]...)
	var policy [2]byte
	binary.BigEndian.PutUint16(policy[:], header.PolicyVersion)
	result = append(result, policy[:]...)
	result = append(result, header.MessageDigest[:]...)
	result = append(result, header.ReplayID[:]...)
	binary.BigEndian.PutUint64(values[:], uint64(header.IssuedAt.Unix()))
	result = append(result, values[:]...)
	binary.BigEndian.PutUint64(values[:], uint64(header.ExpiresAt.Unix()))
	result = append(result, values[:]...)
	result = append(result, header.CollapseDigest[:]...)
	result = append(result, ephemeral...)
	result = append(result, salt[:]...)
	result = append(result, nonce[:]...)
	return result, nil
}

func parseEnvelope(wire []byte) (Header, *ecdh.PublicKey, [hkdfSaltBytes]byte, [gcmNonceBytes]byte, []byte, [signatureBytes]byte, []byte, error) {
	var header Header
	var salt [hkdfSaltBytes]byte
	var nonce [gcmNonceBytes]byte
	var signature [signatureBytes]byte
	if len(wire) < fixedHeaderBytes+2+16+signatureBytes || len(wire) > maxEnvelopeBytes {
		return header, nil, salt, nonce, nil, signature, nil, ErrMalformed
	}
	unsignedEnd := len(wire) - signatureBytes
	unsigned := wire[:unsignedEnd]
	copy(signature[:], wire[unsignedEnd:])
	encodedHeader := unsigned[:fixedHeaderBytes]
	if !bytes.Equal(encodedHeader[:4], []byte(envelopeMagic)) || encodedHeader[4] != envelopeVersion {
		return header, nil, salt, nonce, nil, signature, nil, ErrMalformed
	}
	offset := 5
	copy(header.RecipientRoutingHandle[:], encodedHeader[offset:offset+routingHandleBytes])
	offset += routingHandleBytes
	header.RecipientDeviceID = identity.DeviceID(uuid.UUID(encodedHeader[offset : offset+16]))
	offset += 16
	header.ProducerDeviceID = identity.DeviceID(uuid.UUID(encodedHeader[offset : offset+16]))
	header.NodeID = header.ProducerDeviceID
	offset += 16
	copy(header.LogicalMailboxID[:], encodedHeader[offset:offset+logicalMailboxBytes])
	offset += logicalMailboxBytes
	header.TrustEpoch = identity.TrustEpoch(binary.BigEndian.Uint64(encodedHeader[offset : offset+8]))
	offset += 8
	header.TrustRevision = binary.BigEndian.Uint64(encodedHeader[offset : offset+8])
	offset += 8
	header.ProducerAssignmentGeneration = binary.BigEndian.Uint64(encodedHeader[offset : offset+8])
	offset += 8
	copy(header.TrustHead[:], encodedHeader[offset:offset+32])
	offset += 32
	header.PolicyVersion = binary.BigEndian.Uint16(encodedHeader[offset : offset+2])
	offset += 2
	copy(header.MessageDigest[:], encodedHeader[offset:offset+32])
	offset += 32
	copy(header.ReplayID[:], encodedHeader[offset:offset+32])
	offset += 32
	issuedRaw := binary.BigEndian.Uint64(encodedHeader[offset : offset+8])
	if issuedRaw > math.MaxInt64 {
		return header, nil, salt, nonce, nil, signature, nil, ErrMalformed
	}
	issued := int64(issuedRaw)
	offset += 8
	expiresRaw := binary.BigEndian.Uint64(encodedHeader[offset : offset+8])
	if expiresRaw > math.MaxInt64 {
		return header, nil, salt, nonce, nil, signature, nil, ErrMalformed
	}
	expires := int64(expiresRaw)
	offset += 8
	header.IssuedAt = time.Unix(issued, 0).UTC()
	header.ExpiresAt = time.Unix(expires, 0).UTC()
	copy(header.CollapseDigest[:], encodedHeader[offset:offset+32])
	offset += 32
	ephemeral, err := ecdh.P256().NewPublicKey(encodedHeader[offset : offset+p256PublicKeyBytes])
	if err != nil {
		return header, nil, salt, nonce, nil, signature, nil, ErrMalformed
	}
	offset += p256PublicKeyBytes
	copy(salt[:], encodedHeader[offset:offset+hkdfSaltBytes])
	offset += hkdfSaltBytes
	copy(nonce[:], encodedHeader[offset:offset+gcmNonceBytes])
	ciphertextLength := int(binary.BigEndian.Uint16(unsigned[fixedHeaderBytes : fixedHeaderBytes+2]))
	if ciphertextLength < 16 || ciphertextLength > maxCiphertextBytes || len(unsigned) != fixedHeaderBytes+2+ciphertextLength {
		return header, nil, salt, nonce, nil, signature, nil, ErrMalformed
	}
	ciphertext := append([]byte(nil), unsigned[fixedHeaderBytes+2:]...)
	if header.RecipientRoutingHandle == [routingHandleBytes]byte{} || header.RecipientDeviceID.IsZero() || header.ProducerDeviceID.IsZero() || header.LogicalMailboxID == (identity.LogicalMailboxID{}) || header.ProducerAssignmentGeneration == 0 || header.TrustEpoch == 0 || header.TrustRevision == 0 || header.TrustHead == [32]byte{} || header.PolicyVersion == 0 || header.MessageDigest == [32]byte{} || header.ReplayID == [32]byte{} || header.CollapseDigest == [32]byte{} {
		wipe(ciphertext)
		return header, nil, salt, nonce, nil, signature, nil, ErrMalformed
	}
	if _, err := marshalHeader(header, ephemeral.Bytes(), salt, nonce); err != nil {
		wipe(ciphertext)
		return header, nil, salt, nonce, nil, signature, nil, ErrMalformed
	}
	return header, ephemeral, salt, nonce, ciphertext, signature, unsigned, nil
}

func deriveKey(shared, salt, aad []byte) ([]byte, error) {
	infoDigest := sha256.Sum256(append([]byte(hkdfDomain+"\x00"), aad...))
	key, err := hkdf.Key(sha256.New, shared, salt, string(infoDigest[:]), 32)
	if err != nil {
		return nil, fmt.Errorf("derive notification content key: %w", err)
	}
	return key, nil
}

func signatureDigest(unsigned []byte) [sha256.Size]byte {
	return sha256.Sum256(append([]byte(signatureDomain+"\x00"), unsigned...))
}

func validLowSSignature(signature [signatureBytes]byte) bool {
	r := new(big.Int).SetBytes(signature[:32])
	s := new(big.Int).SetBytes(signature[32:])
	order := elliptic.P256().Params().N
	return r.Sign() > 0 && r.Cmp(order) < 0 && s.Sign() > 0 && s.Cmp(order) < 0 && s.Cmp(new(big.Int).Rsh(new(big.Int).Set(order), 1)) <= 0
}

func validP256Point(value []byte) bool {
	x, y := elliptic.Unmarshal(elliptic.P256(), value)
	return x != nil && y != nil
}

func validECDSAPublic(value *ecdsa.PublicKey) bool {
	return value != nil && value.Curve == elliptic.P256() && value.X != nil && value.Y != nil && value.Curve.IsOnCurve(value.X, value.Y)
}

func ecdhPrivate(value *ecdsa.PrivateKey) (*ecdh.PrivateKey, error) {
	if value == nil || value.Curve != elliptic.P256() || value.D == nil || value.D.Sign() <= 0 || value.D.Cmp(elliptic.P256().Params().N) >= 0 {
		return nil, ErrMalformed
	}
	bytes := make([]byte, 32)
	value.D.FillBytes(bytes)
	defer wipe(bytes)
	return ecdh.P256().NewPrivateKey(bytes)
}

func wipe(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
