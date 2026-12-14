package sessionauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

const SignedRequestHeader = "Plainpost-Signed-Request"

var ErrRejected = errors.New("node request rejected")

// ErrDeviceRemoved is a rejection of an authentic request from a device the
// trust chain removed. Only a Node that orders its own trust reports it;
// everything else treats it as ErrRejected.
var ErrDeviceRemoved = fmt.Errorf("%w: device removed", ErrRejected)

// Verifier checks a signed client request and asks CurrentAuthority, the
// Node's trust head, whether its client is a member.
type Verifier struct {
	principal Principal
	audience  string
	clock     func() time.Time
	maxAge    time.Duration
	authority CurrentAuthority
}

// LocalVerifierConfig configures a verifier for a Node that authorizes
// requests against its own trust head.
type LocalVerifierConfig struct {
	AccountID    identity.AccountID
	NodeID       identity.DeviceID
	Audience     string
	Clock        func() time.Time
	MaxIssuedAge time.Duration
	Authority    CurrentAuthority
}

// NewLocalVerifier builds a verifier with no lease and no pinned epoch: the
// Node's trust head is the only authority. The request's epoch must equal the
// head's, which CurrentAuthority checks and returns in the principal.
func NewLocalVerifier(config LocalVerifierConfig) (*Verifier, error) {
	if config.AccountID.IsZero() || config.NodeID.IsZero() || config.Audience == "" || config.Authority == nil {
		return nil, ErrRejected
	}
	clock := config.Clock
	if clock == nil {
		clock = time.Now
	}
	maxAge := config.MaxIssuedAge
	if maxAge <= 0 || maxAge > 5*time.Minute {
		maxAge = 5 * time.Minute
	}
	return &Verifier{principal: Principal{AccountID: config.AccountID, NodeID: config.NodeID}, audience: config.Audience, clock: clock, maxAge: maxAge, authority: config.Authority}, nil
}

func (verifier *Verifier) Verify(request *http.Request, body []byte) (Principal, uint64, [32]byte, error) {
	candidate, _, err := verifier.Preflight(request, body)
	if err != nil {
		return Principal{}, 0, [32]byte{}, ErrRejected
	}
	return verifier.verifyCandidate(request.Context(), candidate)
}

// verifyCandidate is Verify for a candidate whose header passed preflight.
// It reads nothing of the body: the signature covers the header's
// BodySHA256, which the caller compares with the body.
func (verifier *Verifier) verifyCandidate(ctx context.Context, candidate Candidate) (Principal, uint64, [32]byte, error) {
	// CurrentAuthority validates the candidate signature under the current
	// record before returning a principal.
	if verifier.authority == nil { // Defensive: NewLocalVerifier makes this impossible.
		return Principal{}, 0, [32]byte{}, ErrRejected
	}
	sequence := candidate.Signed.Sequence
	principal, err := verifier.authority.Authorize(ctx, candidate)
	if errors.Is(err, ErrDeviceRemoved) {
		now := verifier.clock().UTC().Truncate(time.Second)
		if candidate.Signed.IssuedAt.Before(now.Add(-verifier.maxAge)) || candidate.Signed.IssuedAt.After(now.Add(verifier.maxAge)) {
			return Principal{}, 0, [32]byte{}, ErrRejected
		}
		removed := Principal{AccountID: verifier.principal.AccountID, NodeID: verifier.principal.NodeID, ClientID: candidate.Signed.ClientID, TrustEpoch: candidate.Signed.TrustEpoch}
		return removed, candidate.Signed.Sequence, sha256.Sum256(candidate.Transcript), ErrDeviceRemoved
	}
	if err != nil {
		// CurrentAuthority is the trust boundary that can establish a definite
		// rejection. Every other failure is operational or otherwise ambiguous:
		// consuming the request or telling the client to discard its reservation
		// would make a lost response unrecoverable.
		if errors.Is(err, ErrRejected) {
			return Principal{}, 0, [32]byte{}, ErrRejected
		}
		return Principal{}, 0, [32]byte{}, ErrSequenceUnavailable
	}
	if principal.AccountID != verifier.principal.AccountID || principal.NodeID != verifier.principal.NodeID || principal.ClientID != candidate.Signed.ClientID || principal.TrustEpoch != candidate.Signed.TrustEpoch {
		return Principal{}, 0, [32]byte{}, ErrRejected
	}
	digest := sha256.Sum256(candidate.Transcript)
	now := verifier.clock().UTC().Truncate(time.Second)
	if candidate.Signed.IssuedAt.Before(now.Add(-verifier.maxAge)) || candidate.Signed.IssuedAt.After(now.Add(verifier.maxAge)) {
		return principal, sequence, digest, ErrRequestStale
	}
	return principal, sequence, digest, nil
}

// VerifyKept is Verify against the trust head the authority read last, for
// a request it accepts: it reads nothing, and returns that head's stamp,
// which StampedSequences checks when it consumes the sequence. ok is false
// for everything else (no kept head, any rejection, a removed device, a
// stale request, an authority without a kept head); Verify then decides
// against the stored head.
func (verifier *Verifier) VerifyKept(request *http.Request, body []byte) (Principal, uint64, [32]byte, TrustStamp, bool) {
	if verifier == nil {
		return Principal{}, 0, [32]byte{}, TrustStamp{}, false
	}
	candidate, _, err := verifier.Preflight(request, body)
	if err != nil {
		return Principal{}, 0, [32]byte{}, TrustStamp{}, false
	}
	return verifier.verifyKeptCandidate(request.Context(), candidate)
}

// verifyKeptCandidate is VerifyKept for a candidate whose header passed
// preflight; like verifyCandidate it reads nothing of the body.
func (verifier *Verifier) verifyKeptCandidate(ctx context.Context, candidate Candidate) (Principal, uint64, [32]byte, TrustStamp, bool) {
	authority, kept := verifier.authority.(KeptAuthority)
	if !kept {
		return Principal{}, 0, [32]byte{}, TrustStamp{}, false
	}
	principal, stamp, ok := authority.AuthorizeKept(ctx, candidate)
	if !ok || principal.AccountID != verifier.principal.AccountID || principal.NodeID != verifier.principal.NodeID || principal.ClientID != candidate.Signed.ClientID || principal.TrustEpoch != candidate.Signed.TrustEpoch {
		return Principal{}, 0, [32]byte{}, TrustStamp{}, false
	}
	now := verifier.clock().UTC().Truncate(time.Second)
	if candidate.Signed.IssuedAt.Before(now.Add(-verifier.maxAge)) || candidate.Signed.IssuedAt.After(now.Add(verifier.maxAge)) {
		return Principal{}, 0, [32]byte{}, TrustStamp{}, false
	}
	return principal, candidate.Signed.Sequence, sha256.Sum256(candidate.Transcript), stamp, true
}

// Preflight rejects malformed or reflected traffic. It intentionally does
// not grant current client authority; that decision, and the epoch, is
// deferred to CurrentAuthority.Authorize.
func (verifier *Verifier) Preflight(request *http.Request, body []byte) (Candidate, uint64, error) {
	if nodesession.ValidateRequestBodyV1(body) != nil {
		return Candidate{}, 0, ErrRejected
	}
	candidate, sequence, err := verifier.preflightHeader(request)
	if err != nil || !bodyMatches(candidate.Signed, body) {
		return Candidate{}, 0, ErrRejected
	}
	candidate.Body = append([]byte(nil), body...)
	return candidate, sequence, nil
}

// preflightHeader is Preflight's check of the signed-request header alone:
// the body is neither needed nor read. Its candidate has no Body.
func (verifier *Verifier) preflightHeader(request *http.Request) (Candidate, uint64, error) {
	if verifier == nil || request == nil {
		return Candidate{}, 0, ErrRejected
	}
	signed, err := DecodeSignedRequestHeader(request.Header.Get(SignedRequestHeader))
	if err != nil || signed.AccountID != verifier.principal.AccountID || signed.NodeID != verifier.principal.NodeID || signed.Audience != verifier.audience || signed.Method != request.Method || signed.Path != request.URL.RequestURI() {
		return Candidate{}, 0, ErrRejected
	}
	return Candidate{Signed: signed, Transcript: nodesession.RequestTranscript(signed)}, signed.Sequence, nil
}

// bodyMatches reports whether body is the one signed's BodySHA256 names.
func bodyMatches(signed nodesession.SignedRequestV1, body []byte) bool {
	return nodesession.ValidateRequestBodyV1(body) == nil && sha256.Sum256(body) == signed.BodySHA256
}

// signedRequestFields are the header's twelve members, each a JSON string.
var signedRequestFields = [...]string{"accountID", "audience", "bodySHA256", "clientID", "issuedAt", "kind", "method", "nodeID", "path", "sequence", "signature", "trustEpoch"}

const (
	fieldAccountID = iota
	fieldAudience
	fieldBodySHA256
	fieldClientID
	fieldIssuedAt
	fieldKind
	fieldMethod
	fieldNodeID
	fieldPath
	fieldSequence
	fieldSignature
	fieldTrustEpoch
	fieldCount
)

// decodeSignedRequestFields reads the header in one pass: exactly one JSON
// object of the twelve members, each once and each a string, then nothing
// but whitespace. Anything else (an unknown or repeated member, a value of
// another type, trailing data, invalid JSON) is refused.
func decodeSignedRequestFields(value string) ([fieldCount]string, bool) {
	var fields [fieldCount]string
	decoder := json.NewDecoder(strings.NewReader(value))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return fields, false
	}
	var seen uint16
	for decoder.More() {
		key, err := decoder.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return fields, false
		}
		index := -1
		for candidate, field := range signedRequestFields {
			if field == name {
				index = candidate
				break
			}
		}
		if index < 0 || seen&(1<<index) != 0 {
			return fields, false
		}
		member, err := decoder.Token()
		text, ok := member.(string)
		if err != nil || !ok {
			return fields, false
		}
		fields[index] = text
		seen |= 1 << index
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return fields, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fields, false
	}
	return fields, seen == 1<<fieldCount-1
}

func DecodeSignedRequestHeader(value string) (nodesession.SignedRequestV1, error) {
	if len(value) == 0 || len(value) > 8192 {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	fields, ok := decodeSignedRequestFields(value)
	if !ok {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	accountText, clientText, nodeText, epochText := fields[fieldAccountID], fields[fieldClientID], fields[fieldNodeID], fields[fieldTrustEpoch]
	sequenceText, audience, method, path := fields[fieldSequence], fields[fieldAudience], fields[fieldMethod], fields[fieldPath]
	bodyText, issuedText, signatureText := fields[fieldBodySHA256], fields[fieldIssuedAt], fields[fieldSignature]
	if fields[fieldKind] != "node.signed-request.v1" {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	accountID, err := identity.ParseAccountID(accountText)
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	clientID, err := identity.ParseDeviceID(clientText)
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	nodeID, err := identity.ParseDeviceID(nodeText)
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	epochValue, err := strconv.ParseUint(epochText, 10, 64)
	if err != nil || strconv.FormatUint(epochValue, 10) != epochText {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	epoch, err := identity.NewTrustEpoch(epochValue)
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	sequence, err := strconv.ParseUint(sequenceText, 10, 64)
	if err != nil || strconv.FormatUint(sequence, 10) != sequenceText {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	body, err := nodesession.DecodeBase64URLV1(bodyText)
	if err != nil || len(body) != sha256.Size {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	signature, err := nodesession.DecodeBase64URLV1(signatureText)
	if err != nil || len(signature) != 64 {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	issued, err := nodesession.ParseTimestampV1(issuedText)
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	var digest [sha256.Size]byte
	copy(digest[:], body)
	return nodesession.NewSignedRequestV1(nodesession.SignedRequestV1{AccountID: accountID, ClientID: clientID, NodeID: nodeID, TrustEpoch: epoch, Audience: audience, Sequence: sequence, Method: method, Path: path, BodySHA256: digest, IssuedAt: issued, Signature: signature})
}

func EncodeSignedRequestHeader(value nodesession.SignedRequestV1) (string, error) {
	value, err := nodesession.NewSignedRequestV1(value)
	if err != nil {
		return "", ErrRejected
	}
	return fmt.Sprintf(`{"accountID":%q,"audience":%q,"bodySHA256":%q,"clientID":%q,"issuedAt":%q,"kind":"node.signed-request.v1","method":%q,"nodeID":%q,"path":%q,"sequence":%q,"signature":%q,"trustEpoch":%q}`,
		value.AccountID.String(), value.Audience, base64.RawURLEncoding.EncodeToString(value.BodySHA256[:]), value.ClientID.String(), value.IssuedAt.Format(time.RFC3339), value.Method, value.NodeID.String(), value.Path, strconv.FormatUint(value.Sequence, 10), base64.RawURLEncoding.EncodeToString(value.Signature), strconv.FormatUint(value.TrustEpoch.Uint64(), 10)), nil
}
