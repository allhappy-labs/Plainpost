package sqlite

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
)

// Search cursors (plan decision 2): the port of MailSearchCursorCodec. A cursor is opaque and stateless: base64url
// (no padding) of a JSON payload with sorted keys, authenticated with HMAC-SHA256 under the file's key
// (core_store_meta.search_cursor_key, which the DDL makes and a reset replaces). It carries the keyset boundary of
// the page's last hit, the first page's now (dates resolve against it on every page) and best bm25 (relevance is
// measured against it on every page, search_compile.go), the query fingerprint and the
// revision digest of the accounts searched; it expires a day after its first page. A payload that isn't exactly the
// canonical encoding of its own fields is invalid.
//
// The format is the core's own (version 4, since the rank score: version 3 carried the lexical score and a recency
// tiebreak, so its boundaries don't fall in today's order and it is invalid): Swift's codec (version 2) signed with a key file beside the app DB, so
// none of its cursors could be read here anyway. The checks and their refusals are Swift's: invalidCursor for a
// cursor that doesn't authenticate or decode, staleCursor for one from another query, mode, scope, page size or index
// revision; and, new, staleCursor for one signed with another file's key (keyID: a store reset), so the search
// restarts.

const (
	cursorVersion          = 4
	cursorMaxEncodedLength = 4096
	cursorMaxAge           = 24 * 60 * 60 // seconds
	cursorMaxIdentifier    = 1024         // UTF-8 bytes of stableID and conversationID
	searchMaxLimit         = 100
	searchDefaultLimit     = 50
)

// cursorBoundary is the keyset boundary (SQLiteMailSearchCursorBoundary): the last hit's sort key. In messages mode
// activityDate is sortDate and conversationID is stableID.
type cursorBoundary struct {
	exactTier      int
	rankScore      float64
	bestLexical    float64 // the first page's best raw bm25 (0 without text)
	sortDate       float64
	stableID       string
	activityDate   float64
	conversationID string
}

// cursorUnsigned is the signed part of the payload; cursorPayload adds the tag. Fields are in key order, so
// encoding/json writes sorted keys.
type cursorUnsigned struct {
	ActivityDate         float64 `json:"activityDate"`
	BestLexicalBits      string  `json:"bestLexicalBits"`
	ConversationID       string  `json:"conversationID"`
	ExactTier            int     `json:"exactTier"`
	ExpiresAtBits        string  `json:"expiresAtBits"`
	Fingerprint          string  `json:"fingerprint"`
	KeyID                string  `json:"keyID"`
	Limit                int     `json:"limit"`
	Mode                 string  `json:"mode"`
	RankBits             string  `json:"rankBits"`
	ResolutionAnchorBits string  `json:"resolutionAnchorBits"`
	Revision             string  `json:"revision"`
	ScopeFingerprint     string  `json:"scopeFingerprint"`
	SortDate             float64 `json:"sortDate"`
	StableID             string  `json:"stableID"`
	Version              int     `json:"version"`
}

type cursorPayload struct {
	ActivityDate         float64 `json:"activityDate"`
	AuthTag              string  `json:"authTag"`
	BestLexicalBits      string  `json:"bestLexicalBits"`
	ConversationID       string  `json:"conversationID"`
	ExactTier            int     `json:"exactTier"`
	ExpiresAtBits        string  `json:"expiresAtBits"`
	Fingerprint          string  `json:"fingerprint"`
	KeyID                string  `json:"keyID"`
	Limit                int     `json:"limit"`
	Mode                 string  `json:"mode"`
	RankBits             string  `json:"rankBits"`
	ResolutionAnchorBits string  `json:"resolutionAnchorBits"`
	Revision             string  `json:"revision"`
	ScopeFingerprint     string  `json:"scopeFingerprint"`
	SortDate             float64 `json:"sortDate"`
	StableID             string  `json:"stableID"`
	Version              int     `json:"version"`
}

var cursorPayloadKeys = []string{
	"activityDate", "authTag", "bestLexicalBits", "conversationID", "exactTier", "expiresAtBits", "fingerprint", "keyID", "limit",
	"mode", "rankBits", "resolutionAnchorBits", "revision", "scopeFingerprint", "sortDate", "stableID", "version",
}

func (p cursorPayload) unsigned() cursorUnsigned {
	return cursorUnsigned{
		ActivityDate: p.ActivityDate, BestLexicalBits: p.BestLexicalBits, ConversationID: p.ConversationID,
		ExactTier:     p.ExactTier,
		ExpiresAtBits: p.ExpiresAtBits, Fingerprint: p.Fingerprint, KeyID: p.KeyID, RankBits: p.RankBits,
		Limit: p.Limit,
		Mode:  p.Mode, ResolutionAnchorBits: p.ResolutionAnchorBits, Revision: p.Revision,
		ScopeFingerprint: p.ScopeFingerprint, SortDate: p.SortDate, StableID: p.StableID, Version: p.Version,
	}
}

// authenticatedCursor is a cursor whose tag, encoding and expiry checked out; validate compares it with the request.
// resolutionAnchor is its first page's now, in seconds since 1970, exactly as signed.
type authenticatedCursor struct {
	resolutionAnchor float64
	payload          cursorPayload
}

// cursorCodec signs and checks cursors under one file's key.
type cursorCodec struct{ key []byte }

// keyID names the key a cursor was signed with, so a cursor from before a store reset (another file, another key)
// is stale, as the plan's decision 2 has it, rather than invalid: the search restarts. It reveals nothing of the key.
func (c cursorCodec) keyID() string {
	return sha256Hex("plainpost-search-cursor-key|" + string(c.key))[:16]
}

func invalidCursor() *searchquery.Error {
	return &searchquery.Error{Code: searchquery.CodeInvalidCursor}
}
func staleCursor() *searchquery.Error { return &searchquery.Error{Code: searchquery.CodeStaleCursor} }

// sha256Hex is the lowercase hex SHA-256 of input (the codec's fingerprint and revision digests).
func sha256Hex(input string) string {
	digest := sha256.Sum256([]byte(input))
	return hex.EncodeToString(digest[:])
}

// revisionDigest digests the per-account revision entries, one per line.
func revisionDigest(entries []string) string { return sha256Hex(strings.Join(entries, "\n")) }

// lengthPrefixed is "<UTF-8 length>:<value>", joined with commas (the fingerprints' list encoding).
func lengthPrefixed(values []string) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = strconv.Itoa(len(v)) + ":" + v
	}
	return strings.Join(parts, ",")
}

func scopeFingerprint(scope SearchScope) string {
	return sha256Hex("accounts:" + lengthPrefixed(scope.AccountIDs) + "|mailboxes:" + lengthPrefixed(scope.MailboxIDs))
}

func (c cursorCodec) encode(boundary cursorBoundary, anchorSeconds float64, fingerprint string, mode SearchMode,
	scope SearchScope, limit int, revision string) (string, error) {
	expiresAt := anchorSeconds + cursorMaxAge
	if !isDigest(fingerprint) || !isDigest(revision) || !finite(anchorSeconds) || !finite(expiresAt) ||
		limit < 1 || limit > searchMaxLimit || !boundary.valid(mode) {
		return "", invalidCursor()
	}
	unsigned := cursorUnsigned{
		Version:              cursorVersion,
		Fingerprint:          fingerprint,
		KeyID:                c.keyID(),
		Mode:                 string(mode),
		ScopeFingerprint:     scopeFingerprint(scope),
		Limit:                limit,
		Revision:             revision,
		ResolutionAnchorBits: bitsHex(anchorSeconds),
		ExpiresAtBits:        bitsHex(expiresAt),
		ExactTier:            boundary.exactTier,
		RankBits:             bitsHex(boundary.rankScore),
		BestLexicalBits:      bitsHex(boundary.bestLexical),
		SortDate:             boundary.sortDate,
		StableID:             boundary.stableID,
		ActivityDate:         boundary.activityDate,
		ConversationID:       boundary.conversationID,
	}
	unsignedJSON, err := canonicalJSON(unsigned)
	if err != nil {
		return "", invalidCursor()
	}
	payload := cursorPayload{
		ActivityDate: unsigned.ActivityDate, AuthTag: c.tag(unsignedJSON), BestLexicalBits: unsigned.BestLexicalBits,
		ConversationID: unsigned.ConversationID,
		ExactTier:      unsigned.ExactTier, ExpiresAtBits: unsigned.ExpiresAtBits, Fingerprint: unsigned.Fingerprint,
		KeyID: unsigned.KeyID, RankBits: unsigned.RankBits, Limit: unsigned.Limit, Mode: unsigned.Mode,
		ResolutionAnchorBits: unsigned.ResolutionAnchorBits, Revision: unsigned.Revision,
		ScopeFingerprint: unsigned.ScopeFingerprint, SortDate: unsigned.SortDate, StableID: unsigned.StableID,
		Version: unsigned.Version,
	}
	data, err := canonicalJSON(payload)
	if err != nil {
		return "", invalidCursor()
	}
	raw := base64.RawURLEncoding.EncodeToString(data)
	if len(raw) > cursorMaxEncodedLength {
		return "", invalidCursor()
	}
	return raw, nil
}

func (c cursorCodec) tag(unsigned []byte) string {
	mac := hmac.New(sha256.New, c.key)
	mac.Write(unsigned)
	return hex.EncodeToString(mac.Sum(nil))
}

// authenticate decodes and authenticates raw at now: invalidCursor unless it is the canonical encoding of a payload
// with exactly the expected keys, this file's tag, well-formed digests and bit patterns, a limit in 1…100, an expiry a
// day after its anchor that hasn't passed, and a boundary valid for its mode.
func (c cursorCodec) authenticate(raw string, now float64) (*authenticatedCursor, error) {
	if raw == "" || len(raw) > cursorMaxEncodedLength {
		return nil, invalidCursor()
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || base64.RawURLEncoding.EncodeToString(data) != raw {
		return nil, invalidCursor()
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || len(object) != len(cursorPayloadKeys) {
		return nil, invalidCursor()
	}
	for _, key := range cursorPayloadKeys {
		if _, ok := object[key]; !ok {
			return nil, invalidCursor()
		}
	}
	var payload cursorPayload
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil || decoder.More() {
		return nil, invalidCursor()
	}
	reencoded, err := canonicalJSON(payload)
	if err != nil || !bytes.Equal(reencoded, data) || payload.Version != cursorVersion || !isDigest(payload.AuthTag) ||
		!isHex(payload.KeyID, 16) {
		return nil, invalidCursor()
	}
	if payload.KeyID != c.keyID() {
		return nil, staleCursor()
	}
	unsignedJSON, err := canonicalJSON(payload.unsigned())
	if err != nil {
		return nil, invalidCursor()
	}
	received, _ := hex.DecodeString(payload.AuthTag)
	expected, _ := hex.DecodeString(c.tag(unsignedJSON))
	if !hmac.Equal(received, expected) {
		return nil, invalidCursor()
	}
	anchor, ok1 := parseBits(payload.ResolutionAnchorBits)
	expiresAt, ok2 := parseBits(payload.ExpiresAtBits)
	rank, ok3 := parseBits(payload.RankBits)
	best, ok4 := parseBits(payload.BestLexicalBits)
	if !ok4 {
		return nil, invalidCursor()
	}
	if !isDigest(payload.Fingerprint) || !isDigest(payload.ScopeFingerprint) || !isDigest(payload.Revision) ||
		payload.Limit < 1 || payload.Limit > searchMaxLimit || !ok1 || !ok2 || !ok3 {
		return nil, invalidCursor()
	}
	boundary := payload.boundary(rank, best)
	if !finite(anchor) || !finite(expiresAt) || !finite(now) || expiresAt != anchor+cursorMaxAge ||
		now > expiresAt || !boundary.valid(SearchMode(payload.Mode)) {
		return nil, invalidCursor()
	}
	return &authenticatedCursor{resolutionAnchor: anchor, payload: payload}, nil
}

// validate checks an authenticated cursor against this request: staleCursor when it came from another query, mode,
// scope, page size or index revision.
func (c cursorCodec) validate(cursor *authenticatedCursor, fingerprint string, mode SearchMode, scope SearchScope,
	limit int, revision string) (cursorBoundary, error) {
	p := cursor.payload
	if p.Mode != string(mode) || p.ScopeFingerprint != scopeFingerprint(scope) || p.Limit != limit ||
		p.Fingerprint != fingerprint {
		return cursorBoundary{}, staleCursor()
	}
	if p.Revision != revision {
		return cursorBoundary{}, staleCursor()
	}
	rank, ok := parseBits(p.RankBits)
	best, okBest := parseBits(p.BestLexicalBits)
	boundary := p.boundary(rank, best)
	if !ok || !okBest || !boundary.valid(mode) {
		return cursorBoundary{}, invalidCursor()
	}
	return boundary, nil
}

func (p cursorPayload) boundary(rankScore, bestLexical float64) cursorBoundary {
	return cursorBoundary{exactTier: p.ExactTier, rankScore: rankScore, bestLexical: bestLexical, sortDate: p.SortDate,
		stableID: p.StableID, activityDate: p.ActivityDate, conversationID: p.ConversationID}
}

// valid is MailSearchCursorCodec.isValid: a tier in 0…3, a finite rank score in 0…1, a finite best bm25 not below 0,
// finite dates, identities of
// 1…1024 UTF-8 bytes; in messages mode the activity date is the sort date and the conversation is the message.
func (b cursorBoundary) valid(mode SearchMode) bool {
	if b.exactTier < 0 || b.exactTier > 3 || !finite(b.rankScore) || b.rankScore < 0 || b.rankScore > 1 || !finite(b.bestLexical) || b.bestLexical < 0 ||
		!finite(b.sortDate) || !finite(b.activityDate) || b.stableID == "" || len(b.stableID) > cursorMaxIdentifier ||
		b.conversationID == "" || len(b.conversationID) > cursorMaxIdentifier {
		return false
	}
	switch mode {
	case SearchMessages:
		return b.activityDate == b.sortDate && b.conversationID == b.stableID
	case SearchConversations:
		return true
	}
	return false
}

// canonicalJSON is the payload's one encoding: sorted keys (the structs' field order), no HTML escaping.
func canonicalJSON(value any) ([]byte, error) {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

func isDigest(value string) bool { return isHex(value, 64) }

// isHex reports length lowercase hex digits.
func isHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for i := 0; i < len(value); i++ {
		if c := value[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func bitsHex(value float64) string { return fmt.Sprintf("%016x", math.Float64bits(value)) }

// parseBits reads a double from its canonical 16-digit lowercase hex bit pattern.
func parseBits(value string) (float64, bool) {
	bits, err := strconv.ParseUint(value, 16, 64)
	if err != nil || fmt.Sprintf("%016x", bits) != value {
		return 0, false
	}
	return math.Float64frombits(bits), true
}

func finite(value float64) bool { return !math.IsInf(value, 0) && !math.IsNaN(value) }

// secondsSince1970 is Date.timeIntervalSince1970 for t.
func secondsSince1970(t time.Time) float64 {
	return float64(t.Unix()) + float64(t.Nanosecond())/1e9
}

// timeFromSeconds is Date(timeIntervalSince1970:), to the nanosecond.
func timeFromSeconds(seconds float64) time.Time {
	whole := math.Floor(seconds)
	return time.Unix(int64(whole), int64(math.Round((seconds-whole)*1e9))).UTC()
}
