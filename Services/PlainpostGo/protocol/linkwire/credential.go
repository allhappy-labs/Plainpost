package linkwire

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/sha256"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SealBinding is what a sealed link credential is bound to (its AEAD
// associated data): opening it for another link, account, Node or expiry
// fails.
type SealBinding struct {
	AccountID identity.AccountID
	ExpiresAt time.Time
	LinkID    [16]byte
	NodeID    identity.DeviceID
}

func (binding SealBinding) valid() bool {
	return !binding.AccountID.IsZero() && !binding.ExpiresAt.IsZero() && binding.LinkID != [16]byte{} && !binding.NodeID.IsZero()
}

func (binding SealBinding) aad(ephemeral []byte) []byte {
	return transcript([]byte("Plainpost.CentralLinkCredential.v1"), version1, binding.LinkID[:], binding.AccountID[:], binding.NodeID[:], []byte(formatTime(binding.ExpiresAt)), ephemeral)
}

// SealedCredential is the link credential sealed to the Node's agreement key
// (ECDH P-256 with an ephemeral key, HKDF-SHA256, AES-256-GCM). Only the
// Node can open it; the device that carries it from Central to the Node
// can't.
type SealedCredential struct {
	Ciphertext          []byte
	CredentialExpiresAt time.Time
	EphemeralPublicKey  []byte
	Nonce               [12]byte
}

type sealedCredentialWire struct {
	Ciphertext          string `json:"ciphertext"`
	CredentialExpiresAt string `json:"credentialExpiresAt"`
	EphemeralPublicKey  string `json:"ephemeralPublicKey"`
	Nonce               string `json:"nonce"`
}

func (value SealedCredential) wire() (sealedCredentialWire, error) {
	if len(value.Ciphertext) != 32+16 || value.CredentialExpiresAt.IsZero() || !validP256(value.EphemeralPublicKey) {
		return sealedCredentialWire{}, ErrInvalid
	}
	return sealedCredentialWire{Ciphertext: b64(value.Ciphertext), CredentialExpiresAt: formatTime(value.CredentialExpiresAt), EphemeralPublicKey: b64(value.EphemeralPublicKey), Nonce: b64(value.Nonce[:])}, nil
}

func (wire sealedCredentialWire) value() (SealedCredential, error) {
	ciphertext, err := unb64(wire.Ciphertext, 48)
	if err != nil {
		return SealedCredential{}, err
	}
	expires, err := parseTime(wire.CredentialExpiresAt)
	if err != nil {
		return SealedCredential{}, err
	}
	ephemeral, err := unb64(wire.EphemeralPublicKey, 65)
	if err != nil || !validP256(ephemeral) {
		return SealedCredential{}, ErrInvalid
	}
	nonce, err := unb64(wire.Nonce, 12)
	if err != nil {
		return SealedCredential{}, err
	}
	value := SealedCredential{Ciphertext: ciphertext, CredentialExpiresAt: expires, EphemeralPublicKey: ephemeral}
	copy(value.Nonce[:], nonce)
	return value, nil
}

func credentialKey(shared, aad []byte) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, shared, nil, string(aad), 32)
	if err != nil {
		return nil, ErrInvalid
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrInvalid
	}
	return cipher.NewGCM(block)
}

// SealCredential seals credential to nodeAgreementPublicKey. binding's
// ExpiresAt becomes the credential's expiry.
func SealCredential(random io.Reader, credential [32]byte, nodeAgreementPublicKey []byte, binding SealBinding) (SealedCredential, error) {
	binding.ExpiresAt = binding.ExpiresAt.UTC().Truncate(time.Second)
	if random == nil || !binding.valid() || credential == [32]byte{} {
		return SealedCredential{}, ErrInvalid
	}
	recipient, err := ecdh.P256().NewPublicKey(nodeAgreementPublicKey)
	if err != nil {
		return SealedCredential{}, ErrInvalid
	}
	ephemeral, err := ecdh.P256().GenerateKey(random)
	if err != nil {
		return SealedCredential{}, ErrInvalid
	}
	shared, err := ephemeral.ECDH(recipient)
	if err != nil {
		return SealedCredential{}, ErrInvalid
	}
	ephemeralPublic := ephemeral.PublicKey().Bytes()
	aad := binding.aad(ephemeralPublic)
	aead, err := credentialKey(shared, aad)
	if err != nil {
		return SealedCredential{}, err
	}
	sealed := SealedCredential{CredentialExpiresAt: binding.ExpiresAt, EphemeralPublicKey: ephemeralPublic}
	if _, err := io.ReadFull(random, sealed.Nonce[:]); err != nil {
		return SealedCredential{}, ErrInvalid
	}
	sealed.Ciphertext = aead.Seal(nil, sealed.Nonce[:], credential[:], aad)
	return sealed, nil
}

// OpenCredential opens sealed with the Node's agreement scalar, for exactly
// binding (whose ExpiresAt is taken from sealed).
func OpenCredential(sealed SealedCredential, agreementScalar [32]byte, binding SealBinding) ([32]byte, error) {
	binding.ExpiresAt = sealed.CredentialExpiresAt
	if !binding.valid() || len(sealed.Ciphertext) != 48 {
		return [32]byte{}, ErrInvalid
	}
	private, err := ecdh.P256().NewPrivateKey(agreementScalar[:])
	if err != nil {
		return [32]byte{}, ErrInvalid
	}
	ephemeral, err := ecdh.P256().NewPublicKey(sealed.EphemeralPublicKey)
	if err != nil {
		return [32]byte{}, ErrInvalid
	}
	shared, err := private.ECDH(ephemeral)
	if err != nil {
		return [32]byte{}, ErrInvalid
	}
	aad := binding.aad(sealed.EphemeralPublicKey)
	aead, err := credentialKey(shared, aad)
	if err != nil {
		return [32]byte{}, err
	}
	plain, err := aead.Open(nil, sealed.Nonce[:], sealed.Ciphertext, aad)
	if err != nil || len(plain) != 32 {
		return [32]byte{}, ErrInvalid
	}
	var credential [32]byte
	copy(credential[:], plain)
	if credential == [32]byte{} {
		return [32]byte{}, ErrInvalid
	}
	return credential, nil
}

// CredentialDigest is what Central stores of a credential.
func CredentialDigest(credential [32]byte) [32]byte {
	return sha256.Sum256(transcript([]byte("Plainpost.CentralLinkCredential.Digest.v1"), credential[:]))
}

// RequestProof is the Plainpost-Link-Proof header of every request a Node
// sends Central under its link:
// "<linkID>.<unix seconds>.<nonce base64url>.<signature base64url>", signed
// with the Node's signing key over ProofTranscript. The Authorization header
// is "PlainpostLink <credential base64url>", or "PlainpostLink none" on the
// credential route when the Node lost its credential (resume: the link is
// bound to the Node key).
type RequestProof struct {
	LinkID    [16]byte
	Timestamp time.Time
	Nonce     [16]byte
	Signature []byte
}

// ProofTranscript binds the link, the exact method, target (path and query)
// and body, the credential presented (the digest of an empty credential for
// "none"), the time and a nonce.
func ProofTranscript(linkID [16]byte, method, target string, body []byte, credential []byte, timestamp time.Time, nonce [16]byte) []byte {
	bodyDigest := sha256.Sum256(body)
	credentialDigest := sha256.Sum256(credential)
	return transcript([]byte("Plainpost.CentralLinkRequest.v1"), version1, linkID[:], []byte(method), []byte(target), bodyDigest[:], credentialDigest[:], []byte(strconv.FormatInt(timestamp.Unix(), 10)), nonce[:])
}

func (proof RequestProof) Encode() (string, error) {
	if proof.LinkID == [16]byte{} || proof.Timestamp.IsZero() || len(proof.Signature) != 64 {
		return "", ErrInvalid
	}
	return identity.DeviceID(proof.LinkID).String() + "." + strconv.FormatInt(proof.Timestamp.Unix(), 10) + "." + b64(proof.Nonce[:]) + "." + b64(proof.Signature), nil
}

func DecodeRequestProof(header string) (RequestProof, error) {
	fields := strings.Split(header, ".")
	if len(header) > 256 || len(fields) != 4 {
		return RequestProof{}, ErrInvalid
	}
	link, err := identity.ParseDeviceID(fields[0])
	if err != nil {
		return RequestProof{}, ErrInvalid
	}
	seconds, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || seconds <= 0 || strconv.FormatInt(seconds, 10) != fields[1] {
		return RequestProof{}, ErrInvalid
	}
	nonce, err := unb64(fields[2], 16)
	if err != nil {
		return RequestProof{}, err
	}
	signature, err := unb64(fields[3], 64)
	if err != nil {
		return RequestProof{}, err
	}
	proof := RequestProof{LinkID: [16]byte(link), Timestamp: time.Unix(seconds, 0).UTC(), Signature: signature}
	copy(proof.Nonce[:], nonce)
	return proof, nil
}

// SignRequestProof signs a request with sign, the Node's signing key.
func SignRequestProof(random io.Reader, linkID [16]byte, method, target string, body, credential []byte, now time.Time, sign func([]byte) ([]byte, error)) (RequestProof, error) {
	proof := RequestProof{LinkID: linkID, Timestamp: now.UTC().Truncate(time.Second)}
	if random == nil || sign == nil {
		return RequestProof{}, ErrInvalid
	}
	if _, err := io.ReadFull(random, proof.Nonce[:]); err != nil {
		return RequestProof{}, ErrInvalid
	}
	signature, err := sign(ProofTranscript(linkID, method, target, body, credential, proof.Timestamp, proof.Nonce))
	if err != nil || len(signature) != 64 {
		return RequestProof{}, ErrInvalid
	}
	proof.Signature = signature
	return proof, nil
}

// Verify checks the proof's signature with the link's Node key and its time
// against now. The caller checks the credential and the nonce's single use.
func (proof RequestProof) Verify(nodeSigningPublicKey []byte, method, target string, body, credential []byte, now time.Time) error {
	if proof.Timestamp.Before(now.Add(-ProofClockSkew)) || proof.Timestamp.After(now.Add(ProofClockSkew)) {
		return ErrExpired
	}
	if !account.VerifyProtocolSignature(account.OperationCentralLinkRequestVerify, account.RoleDeviceSigning, nodeSigningPublicKey, ProofTranscript(proof.LinkID, method, target, body, credential, proof.Timestamp, proof.Nonce), proof.Signature) {
		return ErrInvalid
	}
	return nil
}

// EncodeAuthorization is the Authorization header value; credential nil is
// "PlainpostLink none".
func EncodeAuthorization(credential *[32]byte) string {
	if credential == nil {
		return AuthorizationScheme + " " + NoCredential
	}
	return AuthorizationScheme + " " + b64(credential[:])
}

// DecodeAuthorization returns the presented credential, or nil for "none".
func DecodeAuthorization(header string) (*[32]byte, error) {
	value, found := strings.CutPrefix(header, AuthorizationScheme+" ")
	if !found || value == "" {
		return nil, ErrInvalid
	}
	if value == NoCredential {
		return nil, nil
	}
	decoded, err := unb64(value, 32)
	if err != nil {
		return nil, err
	}
	var credential [32]byte
	copy(credential[:], decoded)
	return &credential, nil
}
