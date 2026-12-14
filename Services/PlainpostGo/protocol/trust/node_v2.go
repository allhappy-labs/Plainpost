package trust

// The Sync Node's trust v2 documents (Protocol/account-v1/trust-transcript.md,
// "Trust v2 on the Sync Node"): the history entry a Node stores and serves,
// the evidence a transition's evidenceDigest names, the join documents, and
// the rules a Node applies before it orders a v2 state on its own head. The
// chain rules themselves are ChainV2's; this file adds only what a Node checks
// against its own records (offers, pending devices, its keys, its setup
// capability).

import (
	"bytes"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The kinds of the Node's v2 documents.
const (
	HistoryEntryV2Kind = "account.trust-history-entry.v2"

	NodeJoinOfferKind     = "account.node-join-offer.v1"
	NodeJoinRequestV2Kind = "account.node-join-request.v2"
	NodeJoinPendingV2Kind = "account.node-join-pending.v2"

	EvidenceNodeGenesisV2         = "account.node-genesis-evidence.v2"
	EvidenceNodeJoinV2            = "account.node-join-evidence.v2"
	EvidenceNodeOperatorRemovalV2 = "account.node-operator-removal-evidence.v2"
	EvidenceRecoveryMemberV2      = "account.recovery-member-evidence.v2"
	EvidenceRecoveryUseV2         = "account.recovery-use-evidence.v2"
)

const (
	// MaxNodeJoinOfferLifetime bounds a join code's lifetime.
	MaxNodeJoinOfferLifetime = 10 * time.Minute
	// NodePendingDeviceLifetime is how long a joining device waits for the
	// approver once the Node accepted its request.
	NodePendingDeviceLifetime = 5 * time.Minute
	// NodeJoinClockSkew is how far an approver's clock may run ahead of the
	// Node's: an offer may be created up to this much in the Node's future.
	NodeJoinClockSkew = 5 * time.Minute
	// MaxNodeDeviceLabelBytes bounds a device label.
	MaxNodeDeviceLabelBytes = 128
	// NodePresentationPurposeGenesis is the purpose of a Server Setup file
	// that creates a Node account.
	NodePresentationPurposeGenesis = "genesis"
	// maxNodeDocumentBytes bounds every join and evidence document.
	maxNodeDocumentBytes = 8192
	// MaxHistoryEntryV2Bytes bounds a stored or sent history entry: the
	// longest state and its evidence.
	MaxHistoryEntryV2Bytes = account.MaxTrustStateV2WireBytes + 2*maxNodeDocumentBytes
)

var (
	// ErrRejected is a Node-side refusal of a v2 document or transition.
	ErrRejected = errors.New("trust change rejected")
	// ErrNodeTarget means a change targets the account's Sync Node. A Node is
	// replaced (node-move, reserved) or erased, never removed by a commit.
	ErrNodeTarget = errors.New("trust change targets the Sync Node")
	// ErrRecoveryRefused means a recovery use was sent where only ordinary
	// changes go: the Node takes a use only on its recovery route.
	ErrRecoveryRefused = errors.New("recovery uses go only to the recovery route")
	// ErrSuiteUnknown means the state's signer is a member of a key suite this
	// verifier does not know: a newer client signed it. It is "update
	// required", never tampering (trust-transcript.md, Suites).
	ErrSuiteUnknown = errors.New("trust change signed under a suite this verifier does not know")
)

// HistoryEntryV2 is one v2 state with the evidence its transition's
// evidenceDigest names. Evidence is the evidence document's exact bytes, or
// nil when the transition names none.
type HistoryEntryV2 struct {
	State    account.TrustStateV2
	Evidence []byte
}

// CommitDigest is the entry's commit digest.
func (entry HistoryEntryV2) CommitDigest() [32]byte { return account.TrustCommitV2Digest(entry.State) }

// Checkpoint is the entry's chain position.
func (entry HistoryEntryV2) Checkpoint() TrustCheckpoint {
	return TrustCheckpoint{Epoch: entry.State.Epoch, Revision: entry.State.Revision, CommitDigest: entry.CommitDigest()}
}

// EvidenceKind is the kind of the entry's evidence, or "".
func (entry HistoryEntryV2) EvidenceKind() string {
	if entry.Evidence == nil {
		return ""
	}
	fields, ok := scanObjectV2(entry.Evidence)
	if !ok {
		return ""
	}
	var kind string
	if json.Unmarshal(fields["kind"], &kind) != nil {
		return ""
	}
	return kind
}

// EncodeHistoryEntryV2 writes {"evidence","kind","state"}: the canonical
// state, and the evidence's exact bytes or null.
func EncodeHistoryEntryV2(entry HistoryEntryV2) ([]byte, error) {
	state, err := EncodeTrustStateV2(entry.State)
	if err != nil {
		return nil, err
	}
	evidence := json.RawMessage("null")
	if entry.Evidence != nil {
		evidence = json.RawMessage(entry.Evidence)
	}
	document, err := json.Marshal(struct {
		Evidence json.RawMessage `json:"evidence"`
		Kind     string          `json:"kind"`
		State    json.RawMessage `json:"state"`
	}{evidence, HistoryEntryV2Kind, state})
	if err != nil {
		return nil, err
	}
	if _, err := DecodeHistoryEntryV2(document); err != nil {
		return nil, err
	}
	return document, nil
}

// DecodeHistoryEntryV2 reads one canonical entry: its state passes the v2
// decoder, and its evidence is present exactly when the transition names an
// evidenceDigest, which is the SHA-256 of the evidence's bytes. Evidence of a
// kind this file does not define is refused.
func DecodeHistoryEntryV2(document []byte) (HistoryEntryV2, error) {
	if len(document) == 0 || len(document) > MaxHistoryEntryV2Bytes {
		return HistoryEntryV2{}, ErrRejected
	}
	fields, ok := scanObjectV2(document)
	if !ok || len(fields) != 3 || fields["kind"] == nil || fields["state"] == nil || fields["evidence"] == nil || string(fields["kind"]) != `"`+HistoryEntryV2Kind+`"` {
		return HistoryEntryV2{}, ErrRejected
	}
	state, err := DecodeTrustStateV2(fields["state"])
	if err != nil {
		return HistoryEntryV2{}, err
	}
	entry := HistoryEntryV2{State: state}
	if string(fields["evidence"]) != "null" {
		entry.Evidence = append([]byte(nil), fields["evidence"]...)
		if state.Transition.EvidenceDigest == nil || sha256.Sum256(entry.Evidence) != *state.Transition.EvidenceDigest || !knownEvidenceV2(entry.Evidence) {
			return HistoryEntryV2{}, ErrRejected
		}
	} else if state.Transition.EvidenceDigest != nil {
		return HistoryEntryV2{}, ErrRejected
	}
	canonical, err := json.Marshal(struct {
		Evidence json.RawMessage `json:"evidence"`
		Kind     string          `json:"kind"`
		State    json.RawMessage `json:"state"`
	}{fields["evidence"], HistoryEntryV2Kind, fields["state"]})
	if err != nil || !bytes.Equal(canonical, document) {
		return HistoryEntryV2{}, ErrRejected
	}
	return entry, nil
}

// knownEvidenceV2 decodes evidence as the kind it names.
func knownEvidenceV2(document []byte) bool {
	switch (HistoryEntryV2{Evidence: document}).EvidenceKind() {
	case EvidenceNodeGenesisV2:
		_, err := DecodeNodeGenesisEvidenceV2(document)
		return err == nil
	case EvidenceNodeJoinV2:
		_, err := DecodeNodeJoinEvidenceV2(document)
		return err == nil
	case EvidenceNodeOperatorRemovalV2:
		_, err := DecodeNodeOperatorRemovalEvidenceV2(document)
		return err == nil
	case EvidenceRecoveryMemberV2:
		_, err := DecodeRecoveryMemberEvidenceV2(document)
		return err == nil
	case EvidenceRecoveryUseV2:
		_, err := DecodeRecoveryUseEvidenceV2(document)
		return err == nil
	}
	return false
}

// EvidenceDigestV2 is the evidenceDigest a transition names for evidence.
func EvidenceDigestV2(evidence []byte) *[32]byte {
	digest := sha256.Sum256(evidence)
	return &digest
}

// NodeJoinOffer is a join code registered with the Node. Its creator signs it:
// a member device for a device-approved join, or the Node itself for an
// operator admission. The Node holds only the MAC key derived from the code's
// secret; the offer binds its digest.
type NodeJoinOffer struct {
	OfferID         account.ID
	AccountID       account.ID
	NodeID          identity.DeviceID
	CreatorDeviceID identity.DeviceID
	MACKeyDigest    [32]byte
	CreatedAt       time.Time
	ExpiresAt       time.Time
	Signature       []byte
}

// NodeJoinRequest is the joining device's request, signed with its own new
// signing key (suite p256-v1). The Node and the approver also check an HMAC of
// the same transcript with the offer's MAC key, which proves the device holds
// the code. Platform is any v2 device platform.
type NodeJoinRequest struct {
	OfferID      account.ID
	AccountID    account.ID
	NodeID       identity.DeviceID
	DeviceID     identity.DeviceID
	Platform     string
	PublicBundle account.DeviceBundle
	Label        string
	IssuedAt     time.Time
	Signature    []byte
}

// NodeJoinPending is the Node's record of a verified join request: when it
// received it, and until when the approver may admit the device.
type NodeJoinPending struct {
	OfferID       account.ID
	AccountID     account.ID
	DeviceID      identity.DeviceID
	RequestDigest [32]byte
	ReceivedAt    time.Time
	ExpiresAt     time.Time
}

// NodeJoinEvidenceV2 is the evidence of a join admission, device-approved or
// operator: the offer, the device's request and the Node's pending record.
type NodeJoinEvidenceV2 struct {
	Offer   NodeJoinOffer
	Request NodeJoinRequest
	Pending NodeJoinPending
}

// NodeGenesisEvidenceV2 binds a genesis to the Node it was made for and the
// single-use setup capability that authorized it: the Node's presentation of
// its keys, signed with its signing key.
type NodeGenesisEvidenceV2 struct {
	AccountID             account.ID
	NodeID                identity.DeviceID
	SigningKey            []byte
	AgreementKey          []byte
	NoiseStaticPublicKey  []byte
	CapabilityID          [16]byte
	CanonicalOrigin       string
	PresentationSignature []byte
}

// NodeOperatorRemovalEvidenceV2 is the evidence of a removal the Node's setup
// tool signs.
type NodeOperatorRemovalEvidenceV2 struct {
	AccountID      account.ID
	NodeID         identity.DeviceID
	TargetDeviceID identity.DeviceID
	IssuedAt       time.Time
}

// RecoveryMemberEvidenceV2 is the evidence of adding a recovery key: the key's
// own signature binding it to this account, this Node, its person and role.
type RecoveryMemberEvidenceV2 struct {
	AccountID            account.ID
	DeviceID             identity.DeviceID
	PersonID             account.PersonID
	Role                 string
	NodeID               identity.DeviceID
	NodeSigningKeyDigest [32]byte
	Bundle               account.DeviceBundle
	// IssuedAt is when the key was made: what every device's Settings shows.
	IssuedAt      time.Time
	SelfSignature []byte
}

// RecoveryUseEvidenceV2 is the evidence of a recovery use. The recovery key
// signs the state itself; the evidence adds when the use was made, which the
// state signature then covers.
type RecoveryUseEvidenceV2 struct {
	AccountID        account.ID
	RecoveryDeviceID identity.DeviceID
	NewDeviceID      identity.DeviceID
	IssuedAt         time.Time
}

// NodeJoinOfferTranscript is what the offer's creator signs.
func NodeJoinOfferTranscript(value NodeJoinOffer) []byte {
	return parts([]byte("Plainpost.NodeJoinOffer.v1"), u16(1), value.OfferID[:], value.AccountID[:], value.NodeID[:], value.CreatorDeviceID[:], value.MACKeyDigest[:], []byte(canonicalSecond(value.CreatedAt)), []byte(canonicalSecond(value.ExpiresAt)))
}

// NodeJoinRequestTranscript is what the joining device signs and MACs.
func NodeJoinRequestTranscript(value NodeJoinRequest) []byte {
	return parts([]byte("Plainpost.NodeJoinRequest.v2"), u16(2), value.OfferID[:], value.AccountID[:], value.NodeID[:], value.DeviceID[:], []byte(value.Platform), value.PublicBundle.SigningKey, value.PublicBundle.AgreementKey, []byte(value.Label), []byte(canonicalSecond(value.IssuedAt)))
}

// NodeJoinRequestDigest is SHA-256 of the signed request transcript.
func NodeJoinRequestDigest(value NodeJoinRequest) [32]byte {
	return sha256.Sum256(parts(NodeJoinRequestTranscript(value), value.Signature))
}

// NodeJoinMACKeyDigest is the digest of the MAC key an offer binds.
func NodeJoinMACKeyDigest(macKey []byte) [32]byte {
	return sha256.Sum256(parts([]byte("Plainpost.Join.MACKey.v1"), macKey))
}

// DeriveNodeJoinMACKey derives the MAC key the Node holds from a join code's
// 32-byte secret: HKDF-SHA256 with no salt and info "Plainpost.Join.MAC.v1".
func DeriveNodeJoinMACKey(secret []byte) ([32]byte, error) {
	var result [32]byte
	if len(secret) != 32 {
		return result, ErrRejected
	}
	key, err := hkdf.Key(sha256.New, secret, nil, "Plainpost.Join.MAC.v1", 32)
	if err != nil {
		return result, err
	}
	copy(result[:], key)
	return result, nil
}

// NodeJoinRequestMAC is HMAC-SHA256(macKey, NodeJoinRequestTranscript): the
// proof that the joining device holds the code.
func NodeJoinRequestMAC(macKey [32]byte, request NodeJoinRequest) [32]byte {
	mac := hmac.New(sha256.New, macKey[:])
	mac.Write(NodeJoinRequestTranscript(request))
	var result [32]byte
	copy(result[:], mac.Sum(nil))
	return result
}

// NodeJoinStatusTranscript is what a joining device signs to read the state
// of its own join request.
func NodeJoinStatusTranscript(offerID account.ID, deviceID identity.DeviceID, issuedAt time.Time) []byte {
	return parts([]byte("Plainpost.NodeJoinStatus.v1"), u16(1), offerID[:], deviceID[:], []byte(canonicalSecond(issuedAt)))
}

// NodeDocumentTranscript is what the Node signs for every document it serves
// (chain pages, join receipts, descriptors, presentations): the document kind
// and its exact payload bytes.
func NodeDocumentTranscript(kind string, payload []byte) []byte {
	return parts([]byte("Plainpost.NodeDocument.v1"), u16(1), []byte(kind), payload)
}

// NodePresentationTranscript is what a Node signs when it presents its keys
// to the holder of a Server Setup file. purpose is "genesis" or "replace".
func NodePresentationTranscript(capabilityID [16]byte, nodeID identity.DeviceID, signing, agreement, noise []byte, origin, purpose string) []byte {
	return parts([]byte("Plainpost.SyncNodePresentation.v1"), u16(1), capabilityID[:], nodeID[:], signing, agreement, noise, []byte(origin), []byte(purpose))
}

// RecoveryMemberTranscriptV2 is what a recovery key signs when it is added.
func RecoveryMemberTranscriptV2(value RecoveryMemberEvidenceV2) []byte {
	return parts([]byte("Plainpost.RecoveryMember.v2"), u16(2), value.AccountID[:], value.DeviceID[:], value.PersonID[:], []byte(value.Role), value.NodeID[:], value.NodeSigningKeyDigest[:], value.Bundle.SigningKey, value.Bundle.AgreementKey, []byte(canonicalSecond(value.IssuedAt)))
}

// RecoveryChainTranscript is what the key signs to read the chain. audience is
// the Node's host:port, as a signed request binds it, so a proof made for one
// server is no proof at another.
func RecoveryChainTranscript(deviceID identity.DeviceID, audience string, issuedAt time.Time) []byte {
	return parts([]byte("Plainpost.RecoveryChain.v1"), u16(1), deviceID[:], []byte(audience), []byte(canonicalSecond(issuedAt)))
}

// ValidNodeDeviceLabel is the label rule: 1 to 128 bytes of UTF-8 with no
// control characters.
func ValidNodeDeviceLabel(value string) bool {
	if value == "" || len(value) > MaxNodeDeviceLabelBytes || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f || (character >= 0x80 && character < 0xa0) {
			return false
		}
	}
	return true
}

// NewNodeJoinPending is the Node's record of a verified join request: the
// device waits at most NodePendingDeviceLifetime for its admission.
func NewNodeJoinPending(request NodeJoinRequest, now time.Time) NodeJoinPending {
	received := now.UTC().Truncate(time.Second)
	return NodeJoinPending{OfferID: request.OfferID, AccountID: request.AccountID, DeviceID: request.DeviceID, RequestDigest: NodeJoinRequestDigest(request), ReceivedAt: received, ExpiresAt: received.Add(NodePendingDeviceLifetime)}
}

// The wires. Every struct lists its members in byte order, so json.Marshal
// writes the canonical form; every decoder re-encodes and compares.

type bundleWire struct {
	AgreementKey string `json:"agreementKey"`
	SigningKey   string `json:"signingKey"`
}

type nodeJoinOfferWire struct {
	AccountID       string `json:"accountID"`
	CreatedAt       string `json:"createdAt"`
	CreatorDeviceID string `json:"creatorDeviceID"`
	ExpiresAt       string `json:"expiresAt"`
	Kind            string `json:"kind"`
	MACKeyDigest    string `json:"macKeyDigest"`
	NodeID          string `json:"nodeID"`
	OfferID         string `json:"offerID"`
	Signature       string `json:"signature"`
}

type nodeJoinRequestWire struct {
	AccountID    string     `json:"accountID"`
	DeviceID     string     `json:"deviceID"`
	IssuedAt     string     `json:"issuedAt"`
	Kind         string     `json:"kind"`
	Label        string     `json:"label"`
	NodeID       string     `json:"nodeID"`
	OfferID      string     `json:"offerID"`
	Platform     string     `json:"platform"`
	PublicBundle bundleWire `json:"publicBundle"`
	Signature    string     `json:"signature"`
}

type nodeJoinPendingWire struct {
	AccountID     string `json:"accountID"`
	DeviceID      string `json:"deviceID"`
	ExpiresAt     string `json:"expiresAt"`
	Kind          string `json:"kind"`
	OfferID       string `json:"offerID"`
	ReceivedAt    string `json:"receivedAt"`
	RequestDigest string `json:"requestDigest"`
}

type nodeJoinEvidenceWire struct {
	Kind    string          `json:"kind"`
	Offer   json.RawMessage `json:"offer"`
	Pending json.RawMessage `json:"pending"`
	Request json.RawMessage `json:"request"`
}

type nodeGenesisEvidenceWire struct {
	AccountID             string `json:"accountID"`
	AgreementKey          string `json:"agreementKey"`
	CanonicalOrigin       string `json:"canonicalOrigin"`
	CapabilityID          string `json:"capabilityID"`
	Kind                  string `json:"kind"`
	NodeID                string `json:"nodeID"`
	NoiseStaticPublicKey  string `json:"noiseStaticPublicKey"`
	PresentationSignature string `json:"presentationSignature"`
	SigningKey            string `json:"signingKey"`
}

type nodeOperatorRemovalWire struct {
	AccountID      string `json:"accountID"`
	IssuedAt       string `json:"issuedAt"`
	Kind           string `json:"kind"`
	NodeID         string `json:"nodeID"`
	TargetDeviceID string `json:"targetDeviceID"`
}

type recoveryMemberWire struct {
	AccountID            string     `json:"accountID"`
	DeviceID             string     `json:"deviceID"`
	IssuedAt             string     `json:"issuedAt"`
	Kind                 string     `json:"kind"`
	NodeID               string     `json:"nodeID"`
	NodeSigningKeyDigest string     `json:"nodeSigningKeyDigest"`
	PersonID             string     `json:"personID"`
	PublicBundle         bundleWire `json:"publicBundle"`
	Role                 string     `json:"role"`
	SelfSignature        string     `json:"selfSignature"`
}

type recoveryUseWire struct {
	AccountID        string `json:"accountID"`
	IssuedAt         string `json:"issuedAt"`
	Kind             string `json:"kind"`
	NewDeviceID      string `json:"newDeviceID"`
	RecoveryDeviceID string `json:"recoveryDeviceID"`
}

func encodeBundle(value account.DeviceBundle) bundleWire {
	return bundleWire{AgreementKey: b64(value.AgreementKey), SigningKey: b64(value.SigningKey)}
}

// decodeNodeDocument reads document strictly into wire (known members only,
// exactly the struct's members) and checks kind. canonical re-encodes the
// decoded value; the bytes must match.
func decodeNodeDocument(document []byte, kind string, wire any) bool {
	if len(document) == 0 || len(document) > maxNodeDocumentBytes {
		return false
	}
	if _, ok := scanObjectV2(document); !ok {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if decoder.Decode(wire) != nil || decoder.More() {
		return false
	}
	reencoded, err := json.Marshal(wire)
	if err != nil || !bytes.Equal(reencoded, document) {
		return false
	}
	var head struct {
		Kind string `json:"kind"`
	}
	return json.Unmarshal(document, &head) == nil && head.Kind == kind
}

func parseSecond(value string) (time.Time, bool) {
	parsed, err := time.Parse(time.RFC3339, value)
	return parsed.UTC(), err == nil && canonicalSecond(parsed) == value
}

func parseBundle(value bundleWire) (account.DeviceBundle, bool) {
	signing, ok := parseBytes(value.SigningKey, 65)
	if !ok || !validP256PointV2(signing) {
		return account.DeviceBundle{}, false
	}
	agreement, ok := parseBytes(value.AgreementKey, 65)
	if !ok || !validP256PointV2(agreement) || bytes.Equal(signing, agreement) {
		return account.DeviceBundle{}, false
	}
	return account.DeviceBundle{SigningKey: signing, AgreementKey: agreement}, true
}

func parseNonZeroPerson(value string) (account.PersonID, bool) {
	parsed, ok := parseNonZeroDevice(value)
	return account.PersonID(parsed), ok
}

// EncodeNodeJoinOffer emits the offer's canonical wire.
func EncodeNodeJoinOffer(value NodeJoinOffer) ([]byte, error) {
	document, err := json.Marshal(nodeJoinOfferWire{AccountID: value.AccountID.String(), CreatedAt: canonicalSecond(value.CreatedAt), CreatorDeviceID: value.CreatorDeviceID.String(), ExpiresAt: canonicalSecond(value.ExpiresAt), Kind: NodeJoinOfferKind, MACKeyDigest: b64(value.MACKeyDigest[:]), NodeID: value.NodeID.String(), OfferID: value.OfferID.String(), Signature: b64(value.Signature)})
	if err != nil {
		return nil, err
	}
	if _, err := DecodeNodeJoinOffer(document); err != nil {
		return nil, err
	}
	return document, nil
}

// DecodeNodeJoinOffer accepts only the canonical, well-formed offer. It does
// not check the signature: who may create an offer depends on the chain.
func DecodeNodeJoinOffer(document []byte) (NodeJoinOffer, error) {
	var wire nodeJoinOfferWire
	if !decodeNodeDocument(document, NodeJoinOfferKind, &wire) {
		return NodeJoinOffer{}, ErrRejected
	}
	var value NodeJoinOffer
	var ok [8]bool
	value.OfferID, ok[0] = parseNonZeroAccount(wire.OfferID)
	value.AccountID, ok[1] = parseNonZeroAccount(wire.AccountID)
	value.NodeID, ok[2] = parseNonZeroDevice(wire.NodeID)
	value.CreatorDeviceID, ok[3] = parseNonZeroDevice(wire.CreatorDeviceID)
	value.MACKeyDigest, ok[4] = parseDigest(wire.MACKeyDigest)
	value.CreatedAt, ok[5] = parseSecond(wire.CreatedAt)
	value.ExpiresAt, ok[6] = parseSecond(wire.ExpiresAt)
	value.Signature, ok[7] = parseBytes(wire.Signature, 64)
	for _, item := range ok {
		if !item {
			return NodeJoinOffer{}, ErrRejected
		}
	}
	if !value.CreatedAt.Before(value.ExpiresAt) || value.ExpiresAt.Sub(value.CreatedAt) > MaxNodeJoinOfferLifetime {
		return NodeJoinOffer{}, ErrRejected
	}
	return value, nil
}

func encodeJoinRequestWire(value NodeJoinRequest) nodeJoinRequestWire {
	return nodeJoinRequestWire{AccountID: value.AccountID.String(), DeviceID: value.DeviceID.String(), IssuedAt: canonicalSecond(value.IssuedAt), Kind: NodeJoinRequestV2Kind, Label: value.Label, NodeID: value.NodeID.String(), OfferID: value.OfferID.String(), Platform: value.Platform, PublicBundle: encodeBundle(value.PublicBundle), Signature: b64(value.Signature)}
}

// EncodeNodeJoinRequest emits the request's canonical wire.
func EncodeNodeJoinRequest(value NodeJoinRequest) ([]byte, error) {
	document, err := json.Marshal(encodeJoinRequestWire(value))
	if err != nil {
		return nil, err
	}
	if _, err := DecodeNodeJoinRequest(document); err != nil {
		return nil, err
	}
	return document, nil
}

// DecodeNodeJoinRequest accepts only the canonical, well-formed request and
// checks the device's own signature over it.
func DecodeNodeJoinRequest(document []byte) (NodeJoinRequest, error) {
	var wire nodeJoinRequestWire
	if !decodeNodeDocument(document, NodeJoinRequestV2Kind, &wire) {
		return NodeJoinRequest{}, ErrRejected
	}
	var value NodeJoinRequest
	var ok [7]bool
	value.OfferID, ok[0] = parseNonZeroAccount(wire.OfferID)
	value.AccountID, ok[1] = parseNonZeroAccount(wire.AccountID)
	value.NodeID, ok[2] = parseNonZeroDevice(wire.NodeID)
	value.DeviceID, ok[3] = parseNonZeroDevice(wire.DeviceID)
	value.PublicBundle, ok[4] = parseBundle(wire.PublicBundle)
	value.IssuedAt, ok[5] = parseSecond(wire.IssuedAt)
	value.Signature, ok[6] = parseBytes(wire.Signature, 64)
	for _, item := range ok {
		if !item {
			return NodeJoinRequest{}, ErrRejected
		}
	}
	value.Platform, value.Label = wire.Platform, wire.Label
	if value.DeviceID == value.NodeID || !validNameV2(value.Platform) || !ValidNodeDeviceLabel(value.Label) {
		return NodeJoinRequest{}, ErrRejected
	}
	if !account.VerifyProtocolSignature(account.OperationNodeJoinRequestVerify, account.RoleDeviceSigning, value.PublicBundle.SigningKey, NodeJoinRequestTranscript(value), value.Signature) {
		return NodeJoinRequest{}, ErrRejected
	}
	return value, nil
}

// EncodeNodeJoinPending emits the pending record's canonical wire.
func EncodeNodeJoinPending(value NodeJoinPending) ([]byte, error) {
	document, err := json.Marshal(nodeJoinPendingWire{AccountID: value.AccountID.String(), DeviceID: value.DeviceID.String(), ExpiresAt: canonicalSecond(value.ExpiresAt), Kind: NodeJoinPendingV2Kind, OfferID: value.OfferID.String(), ReceivedAt: canonicalSecond(value.ReceivedAt), RequestDigest: b64(value.RequestDigest[:])})
	if err != nil {
		return nil, err
	}
	if _, err := DecodeNodeJoinPending(document); err != nil {
		return nil, err
	}
	return document, nil
}

// DecodeNodeJoinPending accepts only the canonical pending record.
func DecodeNodeJoinPending(document []byte) (NodeJoinPending, error) {
	var wire nodeJoinPendingWire
	if !decodeNodeDocument(document, NodeJoinPendingV2Kind, &wire) {
		return NodeJoinPending{}, ErrRejected
	}
	var value NodeJoinPending
	var ok [6]bool
	value.OfferID, ok[0] = parseNonZeroAccount(wire.OfferID)
	value.AccountID, ok[1] = parseNonZeroAccount(wire.AccountID)
	value.DeviceID, ok[2] = parseNonZeroDevice(wire.DeviceID)
	value.RequestDigest, ok[3] = parseDigest(wire.RequestDigest)
	value.ReceivedAt, ok[4] = parseSecond(wire.ReceivedAt)
	value.ExpiresAt, ok[5] = parseSecond(wire.ExpiresAt)
	for _, item := range ok {
		if !item {
			return NodeJoinPending{}, ErrRejected
		}
	}
	if !value.ReceivedAt.Before(value.ExpiresAt) || value.ExpiresAt.Sub(value.ReceivedAt) > NodePendingDeviceLifetime {
		return NodeJoinPending{}, ErrRejected
	}
	return value, nil
}

// EncodeNodeJoinEvidenceV2 emits the canonical join evidence.
func EncodeNodeJoinEvidenceV2(value NodeJoinEvidenceV2) ([]byte, error) {
	offer, err := EncodeNodeJoinOffer(value.Offer)
	if err != nil {
		return nil, err
	}
	request, err := EncodeNodeJoinRequest(value.Request)
	if err != nil {
		return nil, err
	}
	pending, err := EncodeNodeJoinPending(value.Pending)
	if err != nil {
		return nil, err
	}
	document, err := json.Marshal(nodeJoinEvidenceWire{Kind: EvidenceNodeJoinV2, Offer: offer, Pending: pending, Request: request})
	if err != nil {
		return nil, err
	}
	if _, err := DecodeNodeJoinEvidenceV2(document); err != nil {
		return nil, err
	}
	return document, nil
}

// DecodeNodeJoinEvidenceV2 reads canonical join evidence whose three parts
// name one offer, account, Node and device.
func DecodeNodeJoinEvidenceV2(document []byte) (NodeJoinEvidenceV2, error) {
	if len(document) == 0 || len(document) > 3*maxNodeDocumentBytes {
		return NodeJoinEvidenceV2{}, ErrRejected
	}
	fields, ok := scanObjectV2(document)
	if !ok || len(fields) != 4 || string(fields["kind"]) != `"`+EvidenceNodeJoinV2+`"` {
		return NodeJoinEvidenceV2{}, ErrRejected
	}
	var value NodeJoinEvidenceV2
	var err error
	if value.Offer, err = DecodeNodeJoinOffer(fields["offer"]); err != nil {
		return NodeJoinEvidenceV2{}, err
	}
	if value.Request, err = DecodeNodeJoinRequest(fields["request"]); err != nil {
		return NodeJoinEvidenceV2{}, err
	}
	if value.Pending, err = DecodeNodeJoinPending(fields["pending"]); err != nil {
		return NodeJoinEvidenceV2{}, err
	}
	canonical, err := json.Marshal(nodeJoinEvidenceWire{Kind: EvidenceNodeJoinV2, Offer: fields["offer"], Pending: fields["pending"], Request: fields["request"]})
	if err != nil || !bytes.Equal(canonical, document) {
		return NodeJoinEvidenceV2{}, ErrRejected
	}
	offer, request, pending := value.Offer, value.Request, value.Pending
	if request.OfferID != offer.OfferID || request.AccountID != offer.AccountID || request.NodeID != offer.NodeID || pending.OfferID != offer.OfferID || pending.AccountID != offer.AccountID || pending.DeviceID != request.DeviceID || pending.RequestDigest != NodeJoinRequestDigest(request) {
		return NodeJoinEvidenceV2{}, ErrRejected
	}
	return value, nil
}

// EncodeNodeGenesisEvidenceV2 emits the canonical genesis evidence.
func EncodeNodeGenesisEvidenceV2(value NodeGenesisEvidenceV2) ([]byte, error) {
	document, err := json.Marshal(nodeGenesisEvidenceWire{AccountID: value.AccountID.String(), AgreementKey: b64(value.AgreementKey), CanonicalOrigin: value.CanonicalOrigin, CapabilityID: b64(value.CapabilityID[:]), Kind: EvidenceNodeGenesisV2, NodeID: value.NodeID.String(), NoiseStaticPublicKey: b64(value.NoiseStaticPublicKey), PresentationSignature: b64(value.PresentationSignature), SigningKey: b64(value.SigningKey)})
	if err != nil {
		return nil, err
	}
	if _, err := DecodeNodeGenesisEvidenceV2(document); err != nil {
		return nil, err
	}
	return document, nil
}

// DecodeNodeGenesisEvidenceV2 reads canonical genesis evidence. The
// presentation signature is checked by ValidateNodeGenesisV2.
func DecodeNodeGenesisEvidenceV2(document []byte) (NodeGenesisEvidenceV2, error) {
	var wire nodeGenesisEvidenceWire
	if !decodeNodeDocument(document, EvidenceNodeGenesisV2, &wire) {
		return NodeGenesisEvidenceV2{}, ErrRejected
	}
	var value NodeGenesisEvidenceV2
	var ok [7]bool
	var capability []byte
	value.AccountID, ok[0] = parseNonZeroAccount(wire.AccountID)
	value.NodeID, ok[1] = parseNonZeroDevice(wire.NodeID)
	bundle, bundleOK := parseBundle(bundleWire{AgreementKey: wire.AgreementKey, SigningKey: wire.SigningKey})
	value.SigningKey, value.AgreementKey, ok[2] = bundle.SigningKey, bundle.AgreementKey, bundleOK
	value.NoiseStaticPublicKey, ok[3] = parseBytes(wire.NoiseStaticPublicKey, 32)
	capability, ok[4] = parseBytes(wire.CapabilityID, 16)
	value.PresentationSignature, ok[5] = parseBytes(wire.PresentationSignature, 64)
	value.CanonicalOrigin, ok[6] = wire.CanonicalOrigin, wire.CanonicalOrigin != "" && len(wire.CanonicalOrigin) <= 512
	for _, item := range ok {
		if !item {
			return NodeGenesisEvidenceV2{}, ErrRejected
		}
	}
	copy(value.CapabilityID[:], capability)
	if value.CapabilityID == ([16]byte{}) {
		return NodeGenesisEvidenceV2{}, ErrRejected
	}
	return value, nil
}

// EncodeNodeOperatorRemovalEvidenceV2 emits the canonical removal evidence.
func EncodeNodeOperatorRemovalEvidenceV2(value NodeOperatorRemovalEvidenceV2) ([]byte, error) {
	document, err := json.Marshal(nodeOperatorRemovalWire{AccountID: value.AccountID.String(), IssuedAt: canonicalSecond(value.IssuedAt), Kind: EvidenceNodeOperatorRemovalV2, NodeID: value.NodeID.String(), TargetDeviceID: value.TargetDeviceID.String()})
	if err != nil {
		return nil, err
	}
	if _, err := DecodeNodeOperatorRemovalEvidenceV2(document); err != nil {
		return nil, err
	}
	return document, nil
}

// DecodeNodeOperatorRemovalEvidenceV2 reads canonical removal evidence.
func DecodeNodeOperatorRemovalEvidenceV2(document []byte) (NodeOperatorRemovalEvidenceV2, error) {
	var wire nodeOperatorRemovalWire
	if !decodeNodeDocument(document, EvidenceNodeOperatorRemovalV2, &wire) {
		return NodeOperatorRemovalEvidenceV2{}, ErrRejected
	}
	var value NodeOperatorRemovalEvidenceV2
	var ok [4]bool
	value.AccountID, ok[0] = parseNonZeroAccount(wire.AccountID)
	value.NodeID, ok[1] = parseNonZeroDevice(wire.NodeID)
	value.TargetDeviceID, ok[2] = parseNonZeroDevice(wire.TargetDeviceID)
	value.IssuedAt, ok[3] = parseSecond(wire.IssuedAt)
	for _, item := range ok {
		if !item {
			return NodeOperatorRemovalEvidenceV2{}, ErrRejected
		}
	}
	if value.TargetDeviceID == value.NodeID {
		return NodeOperatorRemovalEvidenceV2{}, ErrRejected
	}
	return value, nil
}

// EncodeRecoveryMemberEvidenceV2 emits the canonical evidence.
func EncodeRecoveryMemberEvidenceV2(value RecoveryMemberEvidenceV2) ([]byte, error) {
	document, err := json.Marshal(recoveryMemberWire{AccountID: value.AccountID.String(), DeviceID: value.DeviceID.String(), IssuedAt: canonicalSecond(value.IssuedAt), Kind: EvidenceRecoveryMemberV2, NodeID: value.NodeID.String(), NodeSigningKeyDigest: b64(value.NodeSigningKeyDigest[:]), PersonID: identity.DeviceID(value.PersonID).String(), PublicBundle: encodeBundle(value.Bundle), Role: value.Role, SelfSignature: b64(value.SelfSignature)})
	if err != nil {
		return nil, err
	}
	if _, err := DecodeRecoveryMemberEvidenceV2(document); err != nil {
		return nil, err
	}
	return document, nil
}

// DecodeRecoveryMemberEvidenceV2 reads canonical evidence and checks the
// key's own signature over it.
func DecodeRecoveryMemberEvidenceV2(document []byte) (RecoveryMemberEvidenceV2, error) {
	var wire recoveryMemberWire
	if !decodeNodeDocument(document, EvidenceRecoveryMemberV2, &wire) {
		return RecoveryMemberEvidenceV2{}, ErrRejected
	}
	var value RecoveryMemberEvidenceV2
	var ok [8]bool
	value.AccountID, ok[0] = parseNonZeroAccount(wire.AccountID)
	value.DeviceID, ok[1] = parseNonZeroDevice(wire.DeviceID)
	value.PersonID, ok[2] = parseNonZeroPerson(wire.PersonID)
	value.NodeID, ok[3] = parseNonZeroDevice(wire.NodeID)
	value.NodeSigningKeyDigest, ok[4] = parseDigest(wire.NodeSigningKeyDigest)
	value.Bundle, ok[5] = parseBundle(wire.PublicBundle)
	value.IssuedAt, ok[6] = parseSecond(wire.IssuedAt)
	value.SelfSignature, ok[7] = parseBytes(wire.SelfSignature, 64)
	for _, item := range ok {
		if !item {
			return RecoveryMemberEvidenceV2{}, ErrRejected
		}
	}
	value.Role = wire.Role
	if (value.Role != account.RoleAdmin && value.Role != account.RoleMember) || value.DeviceID == value.NodeID {
		return RecoveryMemberEvidenceV2{}, ErrRejected
	}
	if !account.VerifyProtocolSignature(account.OperationRecoveryMemberVerify, account.RoleDeviceSigning, value.Bundle.SigningKey, RecoveryMemberTranscriptV2(value), value.SelfSignature) {
		return RecoveryMemberEvidenceV2{}, ErrRejected
	}
	return value, nil
}

// EncodeRecoveryUseEvidenceV2 emits the canonical evidence.
func EncodeRecoveryUseEvidenceV2(value RecoveryUseEvidenceV2) ([]byte, error) {
	document, err := json.Marshal(recoveryUseWire{AccountID: value.AccountID.String(), IssuedAt: canonicalSecond(value.IssuedAt), Kind: EvidenceRecoveryUseV2, NewDeviceID: value.NewDeviceID.String(), RecoveryDeviceID: value.RecoveryDeviceID.String()})
	if err != nil {
		return nil, err
	}
	if _, err := DecodeRecoveryUseEvidenceV2(document); err != nil {
		return nil, err
	}
	return document, nil
}

// DecodeRecoveryUseEvidenceV2 reads canonical evidence.
func DecodeRecoveryUseEvidenceV2(document []byte) (RecoveryUseEvidenceV2, error) {
	var wire recoveryUseWire
	if !decodeNodeDocument(document, EvidenceRecoveryUseV2, &wire) {
		return RecoveryUseEvidenceV2{}, ErrRejected
	}
	var value RecoveryUseEvidenceV2
	var ok [4]bool
	value.AccountID, ok[0] = parseNonZeroAccount(wire.AccountID)
	value.RecoveryDeviceID, ok[1] = parseNonZeroDevice(wire.RecoveryDeviceID)
	value.NewDeviceID, ok[2] = parseNonZeroDevice(wire.NewDeviceID)
	value.IssuedAt, ok[3] = parseSecond(wire.IssuedAt)
	for _, item := range ok {
		if !item {
			return RecoveryUseEvidenceV2{}, ErrRejected
		}
	}
	if value.RecoveryDeviceID == value.NewDeviceID {
		return RecoveryUseEvidenceV2{}, ErrRejected
	}
	return value, nil
}
