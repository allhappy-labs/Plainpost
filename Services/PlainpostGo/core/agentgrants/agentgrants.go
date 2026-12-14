// Package agentgrants is the local agent grant (agent-actions design §8, owner decision 2026-11-21; team-foundations
// design §2.5's agent-grant.v1 as the core keeps it): what an issued grant may say (Issue), how it reads at a time
// (State, API, Policy), and how an outside agent's PerformAction is signed under it (the Plainpost.CoreAgentRequest.v1
// transcript, Transcript and Verify). Protocol/core-api-v1/README.md, "Agent grants", is the contract;
// fixtures/agent-requests.json pins the transcript and the canonical body. Nothing here touches a store or the clock:
// the caller passes now.
package agentgrants

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/policy/actionpolicy"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

const (
	// Domain is the first field of a signed local agent request's transcript. A domain of its own (not the Node's
	// Plainpost.NodeAgentRequest.v1 or Plainpost.NodeRequest.v1) means a local grant's signature never passes as a
	// Node one, and the reverse.
	Domain = "Plainpost.CoreAgentRequest.v1"
	// TranscriptVersion is the transcript's schema version field.
	TranscriptVersion = 1
	// MaxLifetime is the longest a grant may be in force after it is issued (team-foundations §2.5).
	MaxLifetime = 90 * 24 * time.Hour
	// IssuedAtSkew is how far a signed request's issuedAt may be from the core's clock, either way.
	IssuedAtSkew = 5 * time.Minute
	// MaxInForce is how many grants may be in force (unrevoked, unexpired) at once.
	MaxInForce = 32
	// KeptAfterEnd is how long an ended grant (expired or revoked) stays listed: dropped at the next issue after it.
	KeptAfterEnd = 90 * 24 * time.Hour
	// AgentKeyLength is a P-256 public key in SEC1 uncompressed form.
	AgentKeyLength = 65
	// SignatureLength is a P-256 signature as r ‖ s.
	SignatureLength = 64
)

// InvalidError is a request the core refuses as malformed (invalid_request).
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &InvalidError{Message: fmt.Sprintf(format, args...)}
}

// RefusedError is a signed request the core doesn't accept as the grant's (forbidden): an unknown grant, a signature
// that doesn't verify, an issuedAt outside the window, a sequence already used. Reason says which, on the wire as the
// error's agentRefusal.
type RefusedError struct {
	Message string
	Reason  api.AgentRefusal
}

func (e *RefusedError) Error() string { return e.Message }

func refused(reason api.AgentRefusal, format string, args ...any) error {
	return &RefusedError{Message: fmt.Sprintf(format, args...), Reason: reason}
}

var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ParseUUID is a canonical lowercase UUID's 16 bytes.
func ParseUUID(s string) ([16]byte, bool) {
	var out [16]byte
	if !canonicalUUID.MatchString(s) {
		return out, false
	}
	raw, err := hex.DecodeString(s[0:8] + s[9:13] + s[14:18] + s[19:23] + s[24:36])
	if err != nil {
		return out, false
	}
	copy(out[:], raw)
	return out, true
}

// GrantIDFor is the grant ID IssueAgentGrant derives from its idempotency key.
func GrantIDFor(idempotencyKey string) string {
	return router.OperationIDDerivedFrom("plainpost.agent-grant\x00" + idempotencyKey)
}

// decodeBase64URL is unpadded, canonical base64url (no trailing bits set, no padding).
func decodeBase64URL(s string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || base64.RawURLEncoding.EncodeToString(raw) != s {
		return nil, errors.New("not canonical unpadded base64url")
	}
	return raw, nil
}

// ParseAgentKey is an agentKey's bytes and its P-256 public key: SEC1 uncompressed (65 bytes), unpadded base64url, a
// point on the curve.
func ParseAgentKey(text string) ([]byte, *ecdsa.PublicKey, error) {
	raw, err := decodeBase64URL(text)
	if err != nil || len(raw) != AgentKeyLength {
		return nil, nil, invalid("agentKey is not a P-256 public key: 65 bytes of SEC1 uncompressed point, unpadded base64url")
	}
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
	if err != nil {
		return nil, nil, invalid("agentKey is not a P-256 public key: %v", err)
	}
	return raw, key, nil
}

// EncodeAgentKey is raw as agentKey text.
func EncodeAgentKey(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

// field is one length-prefixed transcript field (node-session-v1's framing: a four-byte big-endian length, then the
// bytes).
func field(out, value []byte) []byte {
	out = binary.BigEndian.AppendUint32(out, uint32(len(value)))
	return append(out, value...)
}

// Transcript is the Plainpost.CoreAgentRequest.v1 transcript (README, "Agent grants"): Domain, the schema version
// (two bytes, big-endian 1), the grant ID (16 bytes), the sequence (eight bytes, big-endian), the request's kind
// (UTF-8), the body's SHA-256 (32 bytes) and issuedAt (ASCII), each length-prefixed. The signature is over
// SHA-256 of these bytes.
func Transcript(grantID [16]byte, sequence uint64, kind string, bodySHA256 [32]byte, issuedAt string) []byte {
	out := field(nil, []byte(Domain))
	out = field(out, binary.BigEndian.AppendUint16(nil, TranscriptVersion))
	out = field(out, grantID[:])
	out = field(out, binary.BigEndian.AppendUint64(nil, sequence))
	out = field(out, []byte(kind))
	out = field(out, bodySHA256[:])
	return field(out, []byte(issuedAt))
}

// SignedBody is the canonical JSON (Canonical) of request as the wire carries it, without its signature member:
// what the transcript's body digest covers.
func SignedBody(request api.PerformAction) ([]byte, error) {
	request.Signature = nil
	raw, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	return Canonical(raw)
}

// RequestTranscript is request's transcript, from its grantID, signature (sequence, issuedAt) and body.
func RequestTranscript(request api.PerformAction) ([]byte, error) {
	if request.GrantID == nil || request.Signature == nil {
		return nil, invalid("a signed PerformAction names grantID and signature")
	}
	grantID, ok := ParseUUID(*request.GrantID)
	if !ok {
		return nil, invalid("grantID is not a canonical lowercase UUID")
	}
	if request.Signature.Sequence < 1 {
		return nil, invalid("signature.sequence must be at least 1")
	}
	body, err := SignedBody(request)
	if err != nil {
		return nil, invalid("the signed body: %v", err)
	}
	return Transcript(grantID, uint64(request.Signature.Sequence), api.PerformActionKind, sha256.Sum256(body), request.Signature.IssuedAt), nil
}

// ParseIssuedAt is issuedAt as RFC 3339 UTC in whole seconds, written as Go writes it (2026-11-21T10:00:00Z).
func ParseIssuedAt(text string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, text)
	if err != nil || t.Nanosecond() != 0 || t.UTC().Format(time.RFC3339) != text {
		return time.Time{}, invalid("signature.issuedAt is not RFC 3339 UTC in whole seconds")
	}
	return t, nil
}

type asn1Signature struct{ R, S *big.Int }

// Sign is a deterministic (RFC 6979) signature of transcript as r ‖ s: for vectors and tests. An agent signs with its
// own key and any randomness.
func Sign(key *ecdsa.PrivateKey, transcript []byte) ([]byte, error) {
	digest := sha256.Sum256(transcript)
	der, err := key.Sign(nil, digest[:], crypto.SHA256)
	if err != nil {
		return nil, err
	}
	var parsed asn1Signature
	if _, err := asn1.Unmarshal(der, &parsed); err != nil {
		return nil, err
	}
	out := make([]byte, SignatureLength)
	parsed.R.FillBytes(out[:32])
	parsed.S.FillBytes(out[32:])
	return out, nil
}

// Verify says whether signature (r ‖ s) is key's over SHA-256 of transcript.
func Verify(key *ecdsa.PublicKey, transcript, signature []byte) bool {
	if key == nil || len(signature) != SignatureLength {
		return false
	}
	digest := sha256.Sum256(transcript)
	r, s := new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])
	return ecdsa.Verify(key, digest[:], r, s)
}

// VerifyRequest checks request's signature under the grant's agentKey at now: issuedAt within IssuedAtSkew, and the
// signature over its transcript. The sequence is the store's to claim (ClaimAgentGrantSequence). Errors are
// *InvalidError (malformed members) or *RefusedError.
func VerifyRequest(request api.PerformAction, agentKey []byte, now time.Time) error {
	transcript, err := RequestTranscript(request)
	if err != nil {
		return err
	}
	issuedAt, err := ParseIssuedAt(request.Signature.IssuedAt)
	if err != nil {
		return err
	}
	if skew := now.Sub(issuedAt); skew > IssuedAtSkew || skew < -IssuedAtSkew {
		return refused(api.AgentRefusalIssuedAtSkew, "the request's issuedAt %s is more than %s from the core's clock", request.Signature.IssuedAt, IssuedAtSkew)
	}
	signature, err := decodeBase64URL(request.Signature.Value)
	if err != nil || len(signature) != SignatureLength {
		return invalid("signature.value is not a P-256 signature: 64 bytes (r ‖ s), unpadded base64url")
	}
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), agentKey)
	if err != nil {
		return fmt.Errorf("the grant's stored agent key: %w", err)
	}
	if !Verify(key, transcript, signature) {
		return refused(api.AgentRefusalBadSignature, "the request's signature is not the grant's")
	}
	return nil
}

func seconds(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

func secondsTime(value float64) time.Time {
	whole := int64(value)
	return time.Unix(whole, int64((value-float64(whole))*1e9)).UTC()
}

// Issue is IssueAgentGrant's record at now, or why it is refused (*InvalidError). The store adds the rules that need
// the other grants (one in force per key, MaxInForce).
func Issue(request api.IssueAgentGrant, now time.Time) (sqlite.AgentGrantRecord, error) {
	if !canonicalUUID.MatchString(request.IdempotencyKey) {
		return sqlite.AgentGrantRecord{}, invalid("idempotencyKey is not a canonical lowercase UUID")
	}
	if request.IssuedBy.Origin != api.ActionActorOriginHuman {
		return sqlite.AgentGrantRecord{}, invalid("issuedBy: a grant is issued by a person (origin human), never an agent or a rule")
	}
	if request.IssuedBy.GrantID != nil {
		return sqlite.AgentGrantRecord{}, invalid("issuedBy.grantID: the grant is the core's to name")
	}
	key, _, err := ParseAgentKey(request.AgentKey)
	if err != nil {
		return sqlite.AgentGrantRecord{}, err
	}
	if len(request.Capabilities) == 0 {
		return sqlite.AgentGrantRecord{}, invalid("capabilities: a grant holds at least one class")
	}
	var capabilities []string
	for _, capability := range request.Capabilities {
		if !capability.Known() {
			return sqlite.AgentGrantRecord{}, invalid("capabilities: %q is not a class (read, draft, change, send, erase)", capability)
		}
		if slices.Contains(capabilities, string(capability)) {
			return sqlite.AgentGrantRecord{}, invalid("capabilities names %q twice", capability)
		}
		capabilities = append(capabilities, string(capability))
	}
	// The scope is explicit: a missing or null list never widens a grant to every mailbox.
	switch {
	case request.AllMailboxes && request.LogicalMailboxIDs != nil:
		return sqlite.AgentGrantRecord{}, invalid("logicalMailboxIDs: a grant for every mailbox (allMailboxes) names none")
	case !request.AllMailboxes && len(request.LogicalMailboxIDs) == 0:
		return sqlite.AgentGrantRecord{}, invalid("logicalMailboxIDs: a grant without allMailboxes names at least one mailbox")
	}
	notBefore := now
	if request.NotBefore != nil {
		notBefore = secondsTime(*request.NotBefore)
	}
	expiresAt := secondsTime(request.ExpiresAt)
	switch {
	case !expiresAt.After(now):
		return sqlite.AgentGrantRecord{}, invalid("expiresAt is not after now")
	case expiresAt.After(now.Add(MaxLifetime)):
		return sqlite.AgentGrantRecord{}, invalid("expiresAt is more than 90 days from now")
	case !notBefore.Before(expiresAt):
		return sqlite.AgentGrantRecord{}, invalid("notBefore is not before expiresAt")
	}
	issuedBy, err := json.Marshal(request.IssuedBy)
	if err != nil {
		return sqlite.AgentGrantRecord{}, err
	}
	fingerprint, err := Fingerprint(request)
	if err != nil {
		return sqlite.AgentGrantRecord{}, err
	}
	record := sqlite.AgentGrantRecord{GrantID: GrantIDFor(request.IdempotencyKey), IssueFingerprint: fingerprint,
		Label: request.Label, ClientName: request.ClientName, AgentKey: key, Capabilities: capabilities,
		NotBefore: seconds(notBefore), ExpiresAt: request.ExpiresAt, IssuedAt: seconds(now), IssuedBy: string(issuedBy)}
	if request.NotBefore != nil {
		record.NotBefore = *request.NotBefore
	}
	if request.LogicalMailboxIDs != nil {
		record.LogicalMailboxIDs = slices.Clone(request.LogicalMailboxIDs)
	}
	return record, nil
}

// Fingerprint is the SHA-256 hex of request as issued: a retry with the same members has the same one.
func Fingerprint(request api.IssueAgentGrant) (string, error) {
	raw, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// State is the grant at now: revoked, expired, not yet valid, or active.
func State(g sqlite.AgentGrantRecord, now time.Time) api.AgentGrantState {
	switch t := seconds(now); {
	case g.RevokedAt != nil:
		return api.AgentGrantStateRevoked
	case t >= g.ExpiresAt:
		return api.AgentGrantStateExpired
	case t < g.NotBefore:
		return api.AgentGrantStateNotYetValid
	}
	return api.AgentGrantStateActive
}

// API is the grant as core-api-v1 answers it at now.
func API(g sqlite.AgentGrantRecord, now time.Time) (api.AgentGrant, error) {
	out := api.AgentGrant{GrantID: g.GrantID, Label: g.Label, ClientName: g.ClientName, AgentKey: EncodeAgentKey(g.AgentKey),
		NotBefore: g.NotBefore, ExpiresAt: g.ExpiresAt, IssuedAt: g.IssuedAt, RevokedAt: g.RevokedAt, LastUsedAt: g.LastUsedAt,
		State: State(g, now), LogicalMailboxIDs: g.LogicalMailboxIDs, Capabilities: []api.ActionCapability{}}
	for _, capability := range g.Capabilities {
		out.Capabilities = append(out.Capabilities, api.ActionCapability(capability))
	}
	if err := json.Unmarshal([]byte(g.IssuedBy), &out.IssuedBy); err != nil {
		return out, fmt.Errorf("agent grant %s: issued_by: %w", g.GrantID, err)
	}
	if g.RevokedBy != nil {
		var by api.ActionActor
		if err := json.Unmarshal([]byte(*g.RevokedBy), &by); err != nil {
			return out, fmt.Errorf("agent grant %s: revoked_by: %w", g.GrantID, err)
		}
		out.RevokedBy = &by
	}
	return out, nil
}

// Policy is the grant as the policy decides with it (actionpolicy.Decide checks it is in force, its mailboxes and its
// classes).
func Policy(g sqlite.AgentGrantRecord) *actionpolicy.Grant {
	out := &actionpolicy.Grant{GrantID: g.GrantID, NotBefore: secondsTime(g.NotBefore), ExpiresAt: secondsTime(g.ExpiresAt),
		Revoked: g.RevokedAt != nil, LogicalMailboxIDs: g.LogicalMailboxIDs}
	for _, capability := range g.Capabilities {
		out.Capabilities = append(out.Capabilities, mailactionsv1.ActionCapability(capability))
	}
	return out
}
