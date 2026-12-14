package linkwire

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"math/big"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// NodeDocument is a Node-signed document: {"kind","payload","signature"},
// payload and signature base64url, signed over trust.NodeDocumentTranscript
// with the Node's signing key (operation node.document.verify), the same
// shape as the Node account's other signed documents.
type NodeDocument struct {
	Kind      string
	Payload   []byte
	Signature []byte
}

type nodeDocumentWire struct {
	Kind      string `json:"kind"`
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

func (document NodeDocument) Encode() ([]byte, error) {
	if document.Kind == "" || len(document.Payload) == 0 || len(document.Signature) != 64 {
		return nil, ErrInvalid
	}
	return marshal(nodeDocumentWire{Kind: document.Kind, Payload: b64(document.Payload), Signature: b64(document.Signature)})
}

func DecodeNodeDocument(wire []byte, kind string) (NodeDocument, error) {
	var value nodeDocumentWire
	if err := strict(wire, &value); err != nil || value.Kind != kind {
		return NodeDocument{}, ErrInvalid
	}
	payload, err := unb64(value.Payload, -1)
	if err != nil || len(payload) == 0 {
		return NodeDocument{}, ErrInvalid
	}
	signature, err := unb64(value.Signature, 64)
	if err != nil {
		return NodeDocument{}, ErrInvalid
	}
	document := NodeDocument{Kind: value.Kind, Payload: payload, Signature: signature}
	if err := canonical(wire, document.Encode); err != nil {
		return NodeDocument{}, err
	}
	return document, nil
}

// SignNodeDocument signs payload with sign, the Node's signing key over a
// transcript.
func SignNodeDocument(kind string, payload []byte, sign func([]byte) ([]byte, error)) (NodeDocument, error) {
	if sign == nil || kind == "" || len(payload) == 0 {
		return NodeDocument{}, ErrInvalid
	}
	signature, err := sign(trust.NodeDocumentTranscript(kind, payload))
	if err != nil || len(signature) != 64 {
		return NodeDocument{}, ErrInvalid
	}
	return NodeDocument{Kind: kind, Payload: append([]byte(nil), payload...), Signature: signature}, nil
}

// Verify checks the document's signature with the Node's signing key.
func (document NodeDocument) Verify(nodeSigningPublicKey []byte) bool {
	return account.VerifyProtocolSignature(account.OperationNodeDocumentVerify, account.RoleDeviceSigning, nodeSigningPublicKey, trust.NodeDocumentTranscript(document.Kind, document.Payload), document.Signature)
}

// Challenge is POST /v1/central/link-challenge's payload: the Node asks
// Central to link this key, for this account, once, before ExpiresAt.
type Challenge struct {
	AccountID              identity.AccountID
	ExpiresAt              time.Time
	NodeAgreementPublicKey []byte
	NodeID                 identity.DeviceID
	NodeSigningPublicKey   []byte
	Nonce                  [32]byte
}

type challengeWire struct {
	AccountID              string `json:"accountID"`
	ExpiresAt              string `json:"expiresAt"`
	NodeAgreementPublicKey string `json:"nodeAgreementPublicKey"`
	NodeID                 string `json:"nodeID"`
	NodeSigningPublicKey   string `json:"nodeSigningPublicKey"`
	Nonce                  string `json:"nonce"`
}

func validP256(value []byte) bool {
	if len(value) != 65 || value[0] != 4 {
		return false
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), value)
	return x != nil && y != nil
}

func (value Challenge) Encode() ([]byte, error) {
	if value.AccountID.IsZero() || value.NodeID.IsZero() || value.ExpiresAt.IsZero() || !validP256(value.NodeAgreementPublicKey) || !validP256(value.NodeSigningPublicKey) || value.Nonce == [32]byte{} {
		return nil, ErrInvalid
	}
	return marshal(challengeWire{AccountID: value.AccountID.String(), ExpiresAt: formatTime(value.ExpiresAt), NodeAgreementPublicKey: b64(value.NodeAgreementPublicKey), NodeID: value.NodeID.String(), NodeSigningPublicKey: b64(value.NodeSigningPublicKey), Nonce: b64(value.Nonce[:])})
}

func DecodeChallenge(payload []byte) (Challenge, error) {
	var wire challengeWire
	if err := strict(payload, &wire); err != nil {
		return Challenge{}, err
	}
	accountID, err := identity.ParseAccountID(wire.AccountID)
	if err != nil {
		return Challenge{}, ErrInvalid
	}
	nodeID, err := identity.ParseDeviceID(wire.NodeID)
	if err != nil {
		return Challenge{}, ErrInvalid
	}
	expires, err := parseTime(wire.ExpiresAt)
	if err != nil {
		return Challenge{}, err
	}
	agreement, err := unb64(wire.NodeAgreementPublicKey, 65)
	if err != nil {
		return Challenge{}, err
	}
	signing, err := unb64(wire.NodeSigningPublicKey, 65)
	if err != nil {
		return Challenge{}, err
	}
	nonce, err := unb64(wire.Nonce, 32)
	if err != nil {
		return Challenge{}, err
	}
	value := Challenge{AccountID: accountID, ExpiresAt: expires, NodeAgreementPublicKey: agreement, NodeID: nodeID, NodeSigningPublicKey: signing}
	copy(value.Nonce[:], nonce)
	if err := canonical(payload, value.Encode); err != nil {
		return Challenge{}, err
	}
	return value, nil
}

// VerifiedChallenge decodes a challenge document and checks it is signed by
// the key it names and not expired at now. Central uses it: it learns the
// Node's keys from the challenge itself.
func VerifiedChallenge(document NodeDocument, now time.Time) (Challenge, error) {
	if document.Kind != ChallengeKind {
		return Challenge{}, ErrInvalid
	}
	value, err := DecodeChallenge(document.Payload)
	if err != nil {
		return Challenge{}, err
	}
	if !document.Verify(value.NodeSigningPublicKey) {
		return Challenge{}, ErrInvalid
	}
	if !now.Before(value.ExpiresAt) || value.ExpiresAt.After(now.Add(ChallengeLifetime+ProofClockSkew)) {
		return Challenge{}, ErrExpired
	}
	return value, nil
}

// ErrExpired is a challenge, proof or order outside its time window.
var ErrExpired = errors.New("central link wire is expired")

// DeletionOrder is the Node's signed order to delete its link. A device that
// asked the Node to erase carries it to Central when the Node couldn't reach
// Central itself (design §4.5).
type DeletionOrder struct {
	IssuedAt time.Time
	LinkID   [16]byte
	NodeID   identity.DeviceID
}

type deletionOrderWire struct {
	IssuedAt string `json:"issuedAt"`
	LinkID   string `json:"linkID"`
	NodeID   string `json:"nodeID"`
}

func (value DeletionOrder) Encode() ([]byte, error) {
	if value.IssuedAt.IsZero() || value.LinkID == [16]byte{} || value.NodeID.IsZero() {
		return nil, ErrInvalid
	}
	return marshal(deletionOrderWire{IssuedAt: formatTime(value.IssuedAt), LinkID: identity.DeviceID(value.LinkID).String(), NodeID: value.NodeID.String()})
}

func DecodeDeletionOrder(payload []byte) (DeletionOrder, error) {
	var wire deletionOrderWire
	if err := strict(payload, &wire); err != nil {
		return DeletionOrder{}, err
	}
	issued, err := parseTime(wire.IssuedAt)
	if err != nil {
		return DeletionOrder{}, err
	}
	link, err := identity.ParseDeviceID(wire.LinkID)
	if err != nil {
		return DeletionOrder{}, ErrInvalid
	}
	node, err := identity.ParseDeviceID(wire.NodeID)
	if err != nil {
		return DeletionOrder{}, ErrInvalid
	}
	value := DeletionOrder{IssuedAt: issued, LinkID: [16]byte(link), NodeID: node}
	if err := canonical(payload, value.Encode); err != nil {
		return DeletionOrder{}, err
	}
	return value, nil
}

// CentralDocument is a Central-signed document: {"issuedAt","kind",
// "payload","serverKeyID","signature"} signed with Central's
// trust-pagination key over CentralDocumentTranscript (operation
// central.document.verify).
type CentralDocument struct {
	IssuedAt    time.Time
	Kind        string
	Payload     []byte
	ServerKeyID string
	Signature   []byte
}

type centralDocumentWire struct {
	IssuedAt    string `json:"issuedAt"`
	Kind        string `json:"kind"`
	Payload     string `json:"payload"`
	ServerKeyID string `json:"serverKeyID"`
	Signature   string `json:"signature"`
}

func CentralDocumentTranscript(kind string, payload []byte, issuedAt time.Time, serverKeyID string) []byte {
	return transcript([]byte("Plainpost.CentralDocument.v1"), version1, []byte(kind), payload, []byte(formatTime(issuedAt)), []byte(serverKeyID))
}

func (document CentralDocument) Encode() ([]byte, error) {
	if document.IssuedAt.IsZero() || document.Kind == "" || len(document.Payload) == 0 || document.ServerKeyID == "" || len(document.ServerKeyID) > 128 || len(document.Signature) != 64 {
		return nil, ErrInvalid
	}
	return marshal(centralDocumentWire{IssuedAt: formatTime(document.IssuedAt), Kind: document.Kind, Payload: b64(document.Payload), ServerKeyID: document.ServerKeyID, Signature: b64(document.Signature)})
}

func DecodeCentralDocument(wire []byte, kind string) (CentralDocument, error) {
	var value centralDocumentWire
	if err := strict(wire, &value); err != nil || value.Kind != kind {
		return CentralDocument{}, ErrInvalid
	}
	issued, err := parseTime(value.IssuedAt)
	if err != nil {
		return CentralDocument{}, err
	}
	payload, err := unb64(value.Payload, -1)
	if err != nil || len(payload) == 0 {
		return CentralDocument{}, ErrInvalid
	}
	signature, err := unb64(value.Signature, 64)
	if err != nil {
		return CentralDocument{}, err
	}
	document := CentralDocument{IssuedAt: issued, Kind: value.Kind, Payload: payload, ServerKeyID: value.ServerKeyID, Signature: signature}
	if err := canonical(wire, document.Encode); err != nil {
		return CentralDocument{}, err
	}
	return document, nil
}

// SignCentralDocument signs with Central's active trust-pagination key, valid
// at issuedAt.
func SignCentralDocument(key account.ManifestKey, kind string, payload []byte, issuedAt time.Time) (CentralDocument, error) {
	issuedAt = issuedAt.UTC().Truncate(time.Second)
	if key.PrivateKey == nil || key.ID == "" || key.Purpose != account.PurposeTrustPagination || key.Status != account.KeyActive || issuedAt.Before(key.NotBefore) || !issuedAt.Before(key.ExpiresAt) {
		return CentralDocument{}, errors.New("central link signer is unavailable")
	}
	signature, err := signLowS(key.PrivateKey, CentralDocumentTranscript(kind, payload, issuedAt, key.ID))
	if err != nil {
		return CentralDocument{}, err
	}
	return CentralDocument{IssuedAt: issuedAt, Kind: kind, Payload: append([]byte(nil), payload...), ServerKeyID: key.ID, Signature: signature}, nil
}

// VerifyWithKey checks the signature with a key that may have signed it:
// Central's active trust-pagination key, valid at the issue time.
func (document CentralDocument) VerifyWithKey(key account.ManifestKey) bool {
	if key.ID != document.ServerKeyID || key.Purpose != account.PurposeTrustPagination || key.Status != account.KeyActive || document.IssuedAt.Before(key.NotBefore) || !document.IssuedAt.Before(key.ExpiresAt) {
		return false
	}
	return account.VerifyProtocolSignature(account.OperationCentralDocumentVerify, account.RolePagination, key.PublicKey, CentralDocumentTranscript(document.Kind, document.Payload, document.IssuedAt, document.ServerKeyID), document.Signature)
}

// VerifyWithManifests finds the key in root-authenticated manifests: a key
// any manifest lists as revoked is refused, as is a document issued more
// than ProofClockSkew after now.
func (document CentralDocument) VerifyWithManifests(manifests []account.SignedManifest, now time.Time) bool {
	if document.IssuedAt.After(now.Add(ProofClockSkew)) {
		return false
	}
	var selected *account.ManifestKey
	for _, manifest := range manifests {
		for index := range manifest.Keys {
			key := manifest.Keys[index]
			if key.ID != document.ServerKeyID {
				continue
			}
			if key.Status != account.KeyActive {
				return false
			}
			if key.Purpose == account.PurposeTrustPagination && !document.IssuedAt.Before(key.NotBefore) && document.IssuedAt.Before(key.ExpiresAt) && selected == nil {
				selected = &key
			}
		}
	}
	return selected != nil && document.VerifyWithKey(*selected)
}

// VerifyWithPinnedKey checks the signature with a key a member device
// handed the Node (a Node with no mounted Central manifests).
func (document CentralDocument) VerifyWithPinnedKey(key PinnedKey) bool {
	if key.ServerKeyID != document.ServerKeyID || !validP256(key.PublicKey) {
		return false
	}
	return account.VerifyProtocolSignature(account.OperationCentralDocumentVerify, account.RolePagination, key.PublicKey, CentralDocumentTranscript(document.Kind, document.Payload, document.IssuedAt, document.ServerKeyID), document.Signature)
}

// PinnedKey is Central's document key as a device found it in its own
// root-authenticated manifests.
type PinnedKey struct {
	PublicKey   []byte
	ServerKeyID string
}

func signLowS(privateKey *ecdsa.PrivateKey, message []byte) ([]byte, error) {
	if privateKey == nil {
		return nil, errors.New("signer is unavailable")
	}
	digest := sha256.Sum256(message)
	r, s, err := ecdsa.Sign(rand.Reader, privateKey, digest[:])
	if err != nil {
		return nil, err
	}
	order := privateKey.Curve.Params().N
	if s.Cmp(new(big.Int).Rsh(new(big.Int).Set(order), 1)) > 0 {
		s.Sub(order, s)
	}
	result := make([]byte, 64)
	r.FillBytes(result[:32])
	s.FillBytes(result[32:])
	return result, nil
}

// LinkDocument is the central.link.v1 payload: Central linked NodeID's key
// for AccountID. ChallengeNonce is the Node challenge it answered (absent
// for a link Central mapped from the Node's existing Central installation,
// Mapped true).
type LinkDocument struct {
	AccountID            identity.AccountID
	ChallengeNonce       *[32]byte
	LinkID               [16]byte
	Mapped               bool
	NodeID               identity.DeviceID
	NodeSigningKeyDigest [32]byte
}

type linkDocumentWire struct {
	AccountID            string `json:"accountID"`
	ChallengeNonce       string `json:"challengeNonce,omitempty"`
	LinkID               string `json:"linkID"`
	Mapped               bool   `json:"mapped,omitempty"`
	NodeID               string `json:"nodeID"`
	NodeSigningKeyDigest string `json:"nodeSigningKeyDigest"`
}

func (value LinkDocument) Encode() ([]byte, error) {
	if value.AccountID.IsZero() || value.LinkID == [16]byte{} || value.NodeID.IsZero() || value.NodeSigningKeyDigest == [32]byte{} || (value.ChallengeNonce == nil) != value.Mapped {
		return nil, ErrInvalid
	}
	wire := linkDocumentWire{AccountID: value.AccountID.String(), LinkID: identity.DeviceID(value.LinkID).String(), Mapped: value.Mapped, NodeID: value.NodeID.String(), NodeSigningKeyDigest: b64(value.NodeSigningKeyDigest[:])}
	if value.ChallengeNonce != nil {
		wire.ChallengeNonce = b64(value.ChallengeNonce[:])
	}
	return marshal(wire)
}

func DecodeLinkDocument(payload []byte) (LinkDocument, error) {
	var wire linkDocumentWire
	if err := strict(payload, &wire); err != nil {
		return LinkDocument{}, err
	}
	accountID, err := identity.ParseAccountID(wire.AccountID)
	if err != nil {
		return LinkDocument{}, ErrInvalid
	}
	link, err := identity.ParseDeviceID(wire.LinkID)
	if err != nil {
		return LinkDocument{}, ErrInvalid
	}
	node, err := identity.ParseDeviceID(wire.NodeID)
	if err != nil {
		return LinkDocument{}, ErrInvalid
	}
	digest, err := unb64(wire.NodeSigningKeyDigest, 32)
	if err != nil {
		return LinkDocument{}, err
	}
	value := LinkDocument{AccountID: accountID, LinkID: [16]byte(link), Mapped: wire.Mapped, NodeID: node}
	copy(value.NodeSigningKeyDigest[:], digest)
	if wire.ChallengeNonce != "" {
		nonce, err := unb64(wire.ChallengeNonce, 32)
		if err != nil {
			return LinkDocument{}, err
		}
		value.ChallengeNonce = new([32]byte)
		copy(value.ChallengeNonce[:], nonce)
	}
	if err := canonical(payload, value.Encode); err != nil {
		return LinkDocument{}, err
	}
	return value, nil
}

// Entitlements is the central.link-entitlements.v1 payload. Features gate
// only services Central or Plainpost runs (push); never trust, mail or
// anything a device or the Node does by itself (design §5.3).
type Entitlements struct {
	ExpiresAt time.Time
	Features  []string
	LinkID    [16]byte
	NodeID    identity.DeviceID
}

type entitlementsWire struct {
	ExpiresAt string   `json:"expiresAt"`
	Features  []string `json:"features"`
	LinkID    string   `json:"linkID"`
	NodeID    string   `json:"nodeID"`
}

func validFeatures(features []string) bool {
	if len(features) > 32 {
		return false
	}
	previous := ""
	for index, feature := range features {
		if feature == "" || len(feature) > 64 || (index > 0 && feature <= previous) {
			return false
		}
		for _, character := range feature {
			if !(character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '_' || character == '-' || character == '.') {
				return false
			}
		}
		previous = feature
	}
	return true
}

func (value Entitlements) Encode() ([]byte, error) {
	if value.ExpiresAt.IsZero() || value.LinkID == [16]byte{} || value.NodeID.IsZero() || !validFeatures(value.Features) {
		return nil, ErrInvalid
	}
	features := value.Features
	if features == nil {
		features = []string{}
	}
	return marshal(entitlementsWire{ExpiresAt: formatTime(value.ExpiresAt), Features: features, LinkID: identity.DeviceID(value.LinkID).String(), NodeID: value.NodeID.String()})
}

func DecodeEntitlements(payload []byte) (Entitlements, error) {
	var wire entitlementsWire
	if err := strict(payload, &wire); err != nil || wire.Features == nil {
		return Entitlements{}, ErrInvalid
	}
	expires, err := parseTime(wire.ExpiresAt)
	if err != nil {
		return Entitlements{}, err
	}
	link, err := identity.ParseDeviceID(wire.LinkID)
	if err != nil {
		return Entitlements{}, ErrInvalid
	}
	node, err := identity.ParseDeviceID(wire.NodeID)
	if err != nil {
		return Entitlements{}, ErrInvalid
	}
	value := Entitlements{ExpiresAt: expires, Features: wire.Features, LinkID: [16]byte(link), NodeID: node}
	if err := canonical(payload, value.Encode); err != nil {
		return Entitlements{}, err
	}
	return value, nil
}

// Has reports whether feature is listed and the entitlements are current.
func (value Entitlements) Has(feature string, now time.Time) bool {
	if !now.Before(value.ExpiresAt) {
		return false
	}
	for _, listed := range value.Features {
		if listed == feature {
			return true
		}
	}
	return false
}
