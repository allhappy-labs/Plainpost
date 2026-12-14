package accounttrust

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// TrustCapability is the /v1/capabilities feature of a Node that orders its
// account's trust and serves the routes below. Feature names follow the
// capability grammar `name.vN` (Protocol/node-sync-v1), so a dotted
// "account.trust.v1" could never be listed.
const TrustCapability = "account_trust.v1"

const (
	// MaxCommitRequestBytes bounds POST /v1/trust/commits and
	// /v1/recovery/use: a 512-member entry (trust.MaxHistoryEntryV2Bytes) and
	// its request members, up to the signed session's own body bound.
	MaxCommitRequestBytes = nodesession.MaxRequestBodyBytes
	maxSmallRequestBytes  = 16 * 1024
	// JoinProofHeader carries a joining device's status proof:
	// "<deviceID> <issuedAt RFC 3339> <signature base64url>".
	JoinProofHeader = "Plainpost-Join-Proof"
)

// Trust problem codes. Every trust route failure is
// {"code","kind":"node.trust-problem.v1"} with, for stale-parent, the head
// and, for device-removed, a Node-signed chain page.
const (
	ProblemInvalid         = "invalid"
	ProblemNotSigner       = "not-signer"
	ProblemNotFound        = "not-found"
	ProblemStaleParent     = "stale-parent"
	ProblemRefused         = "refused"
	ProblemNodeTarget      = "node-target"
	ProblemRecoveryRefused = "recovery-refused"
	ProblemDeviceRemoved   = "device-removed"
	ProblemUnavailable     = "unavailable"
	// ProblemUpdateRequired: the change is signed under a key suite this Node
	// does not know; a newer client made it, and the Node needs updating.
	ProblemUpdateRequired = "update-required"
)

// IsTrustRoute reports whether path belongs to the authenticated trust routes
// NewHTTPHandler serves.
func IsTrustRoute(path string) bool {
	return path == "/v1/trust/commits" || path == "/v1/trust/chain" || path == "/v1/trust/recovery-confirm" || path == "/v1/trust/join-offers" || strings.HasPrefix(path, "/v1/trust/join-offers/") || path == "/v1/node/descriptor"
}

// IsJoinRoute reports whether path belongs to the unauthenticated join routes
// NewJoinHTTPHandler serves.
func IsJoinRoute(path string) bool {
	return path == "/v1/join/requests" || strings.HasPrefix(path, "/v1/join/requests/")
}

// IsRecoveryRoute reports whether path belongs to the unauthenticated recovery
// key routes NewJoinHTTPHandler serves.
func IsRecoveryRoute(path string) bool {
	return path == "/v1/recovery/chain" || path == "/v1/recovery/use"
}

// UnauthenticatedBodyLimit is the largest body the join or recovery route at
// path accepts: /v1/recovery/use carries a whole history entry
// (MaxCommitRequestBytes), every other one at most 16 KiB. The HTTP server
// reads a body before the request takes a slot, at most this much.
func UnauthenticatedBodyLimit(path string) int64 {
	if path == "/v1/recovery/use" {
		return MaxCommitRequestBytes
	}
	return maxSmallRequestBytes
}

// NewHTTPHandler serves the authenticated trust routes. It must run behind
// the session middleware, which installs the principal.
func NewHTTPHandler(authority *LocalAuthority) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		principal, ok := sessionauth.PrincipalFromContext(request.Context())
		if !ok || authority == nil {
			writeTrustProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable, nil, nil)
			return
		}
		path := request.URL.Path
		switch {
		case path == "/v1/trust/commits":
			if !requireMethod(writer, request, http.MethodPost) || !requireNoQuery(writer, request) {
				return
			}
			serveSubmit(writer, request, authority, principal)
		case path == "/v1/trust/chain":
			if !requireMethod(writer, request, http.MethodGet) {
				return
			}
			after, limit, ok := parseChainQuery(request.URL)
			if !ok {
				writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
				return
			}
			serveChain(writer, request, authority, after, limit)
		case path == "/v1/trust/recovery-confirm":
			if !requireMethod(writer, request, http.MethodPost) || !requireNoQuery(writer, request) {
				return
			}
			serveConfirmRecovery(writer, request, authority)
		case path == "/v1/trust/join-offers":
			if !requireMethod(writer, request, http.MethodPost) || !requireNoQuery(writer, request) {
				return
			}
			serveRegisterOffer(writer, request, authority, principal)
		case strings.HasPrefix(path, "/v1/trust/join-offers/"):
			if !requireMethod(writer, request, http.MethodGet) {
				return
			}
			serveOfferStatus(writer, request, authority, principal, strings.TrimPrefix(path, "/v1/trust/join-offers/"))
		case path == "/v1/node/descriptor":
			if !requireMethod(writer, request, http.MethodGet) || !requireNoQuery(writer, request) {
				return
			}
			document, err := authority.Descriptor(request.Context())
			writeSignedDocument(writer, document, err)
		default:
			writeTrustProblem(writer, http.StatusNotFound, ProblemNotFound, nil, nil)
		}
	})
}

// NewJoinHTTPHandler serves the unauthenticated join and recovery key routes.
// The caller rate-limits it, as the bootstrap route.
func NewJoinHTTPHandler(authority *LocalAuthority) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if authority == nil {
			writeTrustProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable, nil, nil)
			return
		}
		path := request.URL.Path
		switch {
		case path == "/v1/join/requests":
			if !requireMethod(writer, request, http.MethodPost) || !requireNoQuery(writer, request) {
				return
			}
			serveJoinRequest(writer, request, authority)
		case strings.HasPrefix(path, "/v1/join/requests/"):
			if !requireMethod(writer, request, http.MethodGet) || !requireNoQuery(writer, request) {
				return
			}
			serveJoinStatus(writer, request, authority, strings.TrimPrefix(path, "/v1/join/requests/"))
		case path == "/v1/recovery/chain":
			if !requireMethod(writer, request, http.MethodPost) || !requireNoQuery(writer, request) {
				return
			}
			serveRecoveryChain(writer, request, authority)
		case path == "/v1/recovery/use":
			if !requireMethod(writer, request, http.MethodPost) || !requireNoQuery(writer, request) {
				return
			}
			serveRecoveryUse(writer, request, authority)
		default:
			writeTrustProblem(writer, http.StatusNotFound, ProblemNotFound, nil, nil)
		}
	})
}

// RemovalResponder answers a removed device's authentic request with 403
// device-removed and a Node-signed chain page: for GET /v1/trust/chain the
// page the request asked for, otherwise the page starting at the commit that
// removed it. The device verifies the chain before it believes it.
func RemovalResponder(authority *LocalAuthority) sessionauth.RemovalResponder {
	return func(writer http.ResponseWriter, request *http.Request, principal sessionauth.Principal, _ [32]byte) {
		if authority == nil {
			writeTrustProblem(writer, http.StatusUnauthorized, ProblemNotSigner, nil, nil)
			return
		}
		var after *trust.TrustCheckpoint
		limit := MaxChainPageEntries
		if request.URL.Path == "/v1/trust/chain" && request.Method == http.MethodGet {
			parsed, parsedLimit, ok := parseChainQuery(request.URL)
			if ok {
				after, limit = parsed, parsedLimit
			}
		}
		if after == nil && !(request.URL.Path == "/v1/trust/chain" && request.URL.Query().Get("after") == "genesis") {
			from, err := authority.RemovedFrom(request.Context(), principal.ClientID)
			if err == nil {
				after = &from
			}
		}
		// Only the chain route's own answer has the large response bound.
		budget := maxRemovalPageBytes
		if request.URL.Path == "/v1/trust/chain" && request.Method == http.MethodGet {
			budget = MaxChainPageBytes
		}
		page, err := authority.chain(request.Context(), after, limit, budget)
		if err != nil {
			writeTrustProblem(writer, http.StatusForbidden, ProblemDeviceRemoved, nil, nil)
			return
		}
		document, err := authority.SignChainPage(page, signedRequestDigest(request))
		if err != nil {
			writeTrustProblem(writer, http.StatusForbidden, ProblemDeviceRemoved, nil, nil)
			return
		}
		writeTrustProblem(writer, http.StatusForbidden, ProblemDeviceRemoved, nil, &document)
	}
}

func serveSubmit(writer http.ResponseWriter, request *http.Request, authority *LocalAuthority, principal sessionauth.Principal) {
	raw, ok := readBody(writer, request, MaxCommitRequestBytes)
	if !ok {
		return
	}
	fields, err := exactJSON(raw, "kind", "parent", "entry")
	if err != nil || stringOf(fields["kind"]) != "node.trust-commit-request.v2" {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	var parentWire checkpointWire
	if decodeStrict(fields["parent"], &parentWire) != nil {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	parent, err := decodeCheckpoint(parentWire)
	if err != nil {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	head, err := authority.Submit(request.Context(), principal, parent, fields["entry"])
	if err != nil {
		writeAuthorityError(writer, err, head.Checkpoint)
		return
	}
	writeJSON(writer, struct {
		Head checkpointWire `json:"head"`
		Kind string         `json:"kind"`
	}{encodeCheckpoint(head.Checkpoint), "node.trust-commit-result.v1"})
}

// serveConfirmRecovery is POST /v1/trust/recovery-confirm: {head, kind}. A member device says this
// restored Node's head is the one it holds.
func serveConfirmRecovery(writer http.ResponseWriter, request *http.Request, authority *LocalAuthority) {
	raw, ok := readBody(writer, request, maxSmallRequestBytes)
	if !ok {
		return
	}
	fields, err := exactJSON(raw, "head", "kind")
	if err != nil || stringOf(fields["kind"]) != "node.recovery-confirm-request.v1" {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	var headWire checkpointWire
	if decodeStrict(fields["head"], &headWire) != nil {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	head, err := decodeCheckpoint(headWire)
	if err != nil {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	if err := authority.ConfirmRecoveryRoutes(request.Context(), head); err != nil {
		writeAuthorityError(writer, err, trust.TrustCheckpoint{})
		return
	}
	writeJSON(writer, struct {
		Kind string `json:"kind"`
	}{"node.recovery-confirm-result.v1"})
}

func serveChain(writer http.ResponseWriter, request *http.Request, authority *LocalAuthority, after *trust.TrustCheckpoint, limit int) {
	page, err := authority.Chain(request.Context(), after, limit)
	if err != nil {
		writeAuthorityError(writer, err, trust.TrustCheckpoint{})
		return
	}
	document, err := authority.SignChainPage(page, signedRequestDigest(request))
	writeSignedDocument(writer, document, err)
}

func serveRegisterOffer(writer http.ResponseWriter, request *http.Request, authority *LocalAuthority, principal sessionauth.Principal) {
	raw, ok := readBody(writer, request, maxSmallRequestBytes)
	if !ok {
		return
	}
	fields, err := exactJSON(raw, "kind", "offer", "macKey")
	macKey, keyErr := decodeFixed(stringOf(fields["macKey"]), 32)
	if err != nil || keyErr != nil || stringOf(fields["kind"]) != "node.join-offer-registration.v1" {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	offer, err := authority.RegisterOffer(request.Context(), principal, fields["offer"], [32]byte(macKey))
	if err != nil {
		writeAuthorityError(writer, err, trust.TrustCheckpoint{})
		return
	}
	writeJSON(writer, struct {
		ExpiresAt string `json:"expiresAt"`
		Kind      string `json:"kind"`
		OfferID   string `json:"offerID"`
	}{offer.Offer.ExpiresAt.UTC().Format(time.RFC3339), "node.join-offer-registered.v1", offer.Offer.OfferID.String()})
}

func serveOfferStatus(writer http.ResponseWriter, request *http.Request, authority *LocalAuthority, principal sessionauth.Principal, segment string) {
	offerID, err := account.ParseID(segment)
	if err != nil || offerID.String() != segment {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	var wait time.Duration
	query := request.URL.Query()
	for key, values := range query {
		if key != "waitMilliseconds" || len(values) != 1 {
			writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
			return
		}
		milliseconds, err := strconv.ParseUint(values[0], 10, 32)
		if err != nil || strconv.FormatUint(milliseconds, 10) != values[0] || time.Duration(milliseconds)*time.Millisecond > MaxOfferWait {
			writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
			return
		}
		wait = time.Duration(milliseconds) * time.Millisecond
	}
	state, err := authority.OfferStatus(request.Context(), principal, offerID, wait)
	if err != nil {
		writeAuthorityError(writer, err, trust.TrustCheckpoint{})
		return
	}
	type stateWire struct {
		Kind       string          `json:"kind"`
		OfferID    string          `json:"offerID"`
		Pending    json.RawMessage `json:"pending,omitempty"`
		Request    json.RawMessage `json:"request,omitempty"`
		RequestMAC string          `json:"requestMAC,omitempty"`
		State      string          `json:"state"`
	}
	value := stateWire{Kind: "node.join-offer-state.v2", OfferID: offerID.String(), State: state.State}
	if state.Pending != nil {
		value.Pending, value.Request, value.RequestMAC = state.Pending.PendingWire, state.Pending.RequestWire, base64.RawURLEncoding.EncodeToString(state.Pending.MAC[:])
	}
	writeJSON(writer, value)
}

func serveJoinRequest(writer http.ResponseWriter, request *http.Request, authority *LocalAuthority) {
	raw, ok := readBody(writer, request, maxSmallRequestBytes)
	if !ok {
		return
	}
	fields, err := exactJSON(raw, "kind", "request", "mac")
	mac, macErr := decodeFixed(stringOf(fields["mac"]), 32)
	if err != nil || macErr != nil || stringOf(fields["kind"]) != "node.join-request-submission.v1" {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	receipt, err := authority.SubmitJoin(request.Context(), fields["request"], [32]byte(mac))
	if err != nil {
		writeAuthorityError(writer, err, trust.TrustCheckpoint{})
		return
	}
	document, err := authority.SignReceipt(receipt)
	writeSignedDocument(writer, document, err)
}

func serveJoinStatus(writer http.ResponseWriter, request *http.Request, authority *LocalAuthority, segment string) {
	offerID, err := account.ParseID(segment)
	values := request.Header.Values(JoinProofHeader)
	if err != nil || offerID.String() != segment || len(values) != 1 {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	parts := strings.Split(values[0], " ")
	if len(parts) != 3 {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	deviceID, deviceErr := identity.ParseDeviceID(parts[0])
	issuedAt, timeErr := time.Parse(time.RFC3339, parts[1])
	proof, proofErr := decodeFixed(parts[2], 64)
	if deviceErr != nil || timeErr != nil || proofErr != nil || deviceID.String() != parts[0] || issuedAt.UTC().Format(time.RFC3339) != parts[1] {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	state, err := authority.JoinStatus(request.Context(), offerID, deviceID, issuedAt.UTC(), proof)
	if err != nil {
		writeAuthorityError(writer, err, trust.TrustCheckpoint{})
		return
	}
	document, err := authority.SignJoinState(offerID, deviceID, state)
	writeSignedDocument(writer, document, err)
}

// serveRecoveryChain is POST /v1/recovery/chain: {after?, deviceID, issuedAt,
// kind, limit?, proof}. The Node-signed page binds the digest of the body it
// answers, as a chain page binds its signed request.
func serveRecoveryChain(writer http.ResponseWriter, request *http.Request, authority *LocalAuthority) {
	raw, ok := readBody(writer, request, maxSmallRequestBytes)
	if !ok {
		return
	}
	var body struct {
		After    *checkpointWire `json:"after"`
		DeviceID string          `json:"deviceID"`
		IssuedAt string          `json:"issuedAt"`
		Kind     string          `json:"kind"`
		Limit    *int            `json:"limit"`
		Proof    string          `json:"proof"`
	}
	if decodeStrict(raw, &body) != nil || body.Kind != "node.recovery-chain-request.v1" {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	deviceID, deviceErr := identity.ParseDeviceID(body.DeviceID)
	issuedAt, timeErr := time.Parse(time.RFC3339, body.IssuedAt)
	proof, proofErr := decodeProof(body.Proof)
	limit := MaxChainPageEntries
	if body.Limit != nil {
		limit = *body.Limit
	}
	if deviceErr != nil || timeErr != nil || proofErr != nil || limit < 1 || limit > MaxChainPageEntries || deviceID.String() != body.DeviceID || issuedAt.UTC().Format(time.RFC3339) != body.IssuedAt {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	var after *trust.TrustCheckpoint
	if body.After != nil {
		decoded, err := decodeCheckpoint(*body.After)
		if err != nil {
			writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
			return
		}
		after = &decoded
	}
	page, err := authority.RecoveryChain(request.Context(), deviceID, issuedAt.UTC(), proof, after, limit)
	if err != nil {
		writeAuthorityError(writer, err, trust.TrustCheckpoint{})
		return
	}
	document, err := authority.SignChainPage(page, sha256.Sum256(raw))
	writeSignedDocument(writer, document, err)
}

// serveRecoveryUse is POST /v1/recovery/use: {entry, kind, label, parent}.
func serveRecoveryUse(writer http.ResponseWriter, request *http.Request, authority *LocalAuthority) {
	raw, ok := readBody(writer, request, MaxCommitRequestBytes)
	if !ok {
		return
	}
	fields, err := exactJSON(raw, "entry", "kind", "label", "parent")
	if err != nil || stringOf(fields["kind"]) != "node.recovery-use-request.v2" {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	var parentWire checkpointWire
	if decodeStrict(fields["parent"], &parentWire) != nil {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	parent, err := decodeCheckpoint(parentWire)
	if err != nil {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return
	}
	receipt, err := authority.UseRecoveryKey(request.Context(), parent, fields["entry"], stringOf(fields["label"]))
	if err != nil {
		writeAuthorityError(writer, err, trust.TrustCheckpoint{})
		return
	}
	document, err := authority.SignRecoveryReceipt(receipt)
	writeSignedDocument(writer, document, err)
}

// parseChainQuery reads the chain query shape: after=genesis, or
// afterEpoch, afterRevision and afterCommitDigest together, and an optional
// limit from 1 to 32.
func parseChainQuery(location *url.URL) (*trust.TrustCheckpoint, int, bool) {
	query := location.Query()
	allowed := map[string]bool{"after": true, "afterEpoch": true, "afterRevision": true, "afterCommitDigest": true, "limit": true}
	for key, values := range query {
		if !allowed[key] || len(values) != 1 {
			return nil, 0, false
		}
	}
	limit := MaxChainPageEntries
	if query.Has("limit") {
		value, err := strconv.Atoi(query.Get("limit"))
		if err != nil || value < 1 || value > MaxChainPageEntries || strconv.Itoa(value) != query.Get("limit") {
			return nil, 0, false
		}
		limit = value
	}
	checkpoint := query.Has("afterEpoch") || query.Has("afterRevision") || query.Has("afterCommitDigest")
	switch {
	case query.Has("after") && !checkpoint:
		return nil, limit, query.Get("after") == "genesis"
	case !query.Has("after") && checkpoint:
		after, err := decodeCheckpoint(checkpointWire{Epoch: query.Get("afterEpoch"), Revision: query.Get("afterRevision"), CommitDigest: query.Get("afterCommitDigest")})
		if err != nil {
			return nil, 0, false
		}
		return &after, limit, true
	default:
		return nil, 0, false
	}
}

// requestDigest binds a Node-signed page to the signed request it answers.
func signedRequestDigest(request *http.Request) [32]byte {
	return sha256.Sum256([]byte(request.Header.Get(sessionauth.SignedRequestHeader)))
}

func writeAuthorityError(writer http.ResponseWriter, err error, head trust.TrustCheckpoint) {
	var stale StaleParentError
	switch {
	case errors.As(err, &stale):
		writeTrustProblem(writer, http.StatusConflict, ProblemStaleParent, &stale.Head, nil)
	case errors.Is(err, ErrInvalid):
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
	case errors.Is(err, ErrNotSigner):
		writeTrustProblem(writer, http.StatusForbidden, ProblemNotSigner, nil, nil)
	case errors.Is(err, ErrNotFound):
		writeTrustProblem(writer, http.StatusNotFound, ProblemNotFound, nil, nil)
	case errors.Is(err, ErrNodeTarget):
		writeTrustProblem(writer, http.StatusUnprocessableEntity, ProblemNodeTarget, nil, nil)
	case errors.Is(err, ErrRecoveryRefused):
		writeTrustProblem(writer, http.StatusUnprocessableEntity, ProblemRecoveryRefused, nil, nil)
	case errors.Is(err, ErrUpdateRequired):
		writeTrustProblem(writer, http.StatusUnprocessableEntity, ProblemUpdateRequired, nil, nil)
	case errors.Is(err, ErrRefused):
		writeTrustProblem(writer, http.StatusUnprocessableEntity, ProblemRefused, nil, nil)
	default:
		writeTrustProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable, nil, nil)
	}
}

func writeTrustProblem(writer http.ResponseWriter, status int, code string, head *trust.TrustCheckpoint, page *SignedDocument) {
	value := struct {
		Code string          `json:"code"`
		Head *checkpointWire `json:"head,omitempty"`
		Kind string          `json:"kind"`
		Page json.RawMessage `json:"page,omitempty"`
	}{Code: code, Kind: "node.trust-problem.v1"}
	if head != nil {
		wire := encodeCheckpoint(*head)
		value.Head = &wire
	}
	if page != nil {
		if raw, err := page.Encode(); err == nil {
			value.Page = raw
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		writer.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	writer.Header().Set("Content-Type", "application/problem+json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_, _ = writer.Write(raw)
}

func writeSignedDocument(writer http.ResponseWriter, document SignedDocument, err error) {
	if err != nil {
		writeAuthorityError(writer, err, trust.TrustCheckpoint{})
		return
	}
	raw, err := document.Encode()
	if err != nil {
		writeTrustProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable, nil, nil)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(raw)
}

func writeJSON(writer http.ResponseWriter, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		writeTrustProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable, nil, nil)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(raw)
}

func requireMethod(writer http.ResponseWriter, request *http.Request, method string) bool {
	if request.Method == method {
		return true
	}
	writer.Header().Set("Allow", method)
	writeTrustProblem(writer, http.StatusMethodNotAllowed, ProblemInvalid, nil, nil)
	return false
}

func requireNoQuery(writer http.ResponseWriter, request *http.Request) bool {
	if request.URL.RawQuery == "" && !request.URL.ForceQuery {
		return true
	}
	writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
	return false
}

func readBody(writer http.ResponseWriter, request *http.Request, limit int64) ([]byte, bool) {
	if values := request.Header.Values("Content-Type"); len(values) != 1 || values[0] != "application/json" {
		writeTrustProblem(writer, http.StatusUnsupportedMediaType, ProblemInvalid, nil, nil)
		return nil, false
	}
	if request.ContentLength > limit {
		writeTrustProblem(writer, http.StatusRequestEntityTooLarge, ProblemInvalid, nil, nil)
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, limit+1))
	if err != nil || int64(len(raw)) > limit || len(raw) == 0 {
		writeTrustProblem(writer, http.StatusBadRequest, ProblemInvalid, nil, nil)
		return nil, false
	}
	return raw, true
}

func exactJSON(raw []byte, names ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&fields); err != nil || decoder.More() || len(fields) != len(names) {
		return nil, ErrInvalid
	}
	for _, name := range names {
		if _, ok := fields[name]; !ok {
			return nil, ErrInvalid
		}
	}
	return fields, nil
}

func decodeStrict(raw []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil || decoder.More() {
		return ErrInvalid
	}
	return nil
}

func stringOf(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

func decodeFixed(value string, size int) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(decoded) != size || base64.RawURLEncoding.EncodeToString(decoded) != value {
		return nil, ErrInvalid
	}
	return decoded, nil
}
