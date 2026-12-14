// Package searchquery is the mail search grammar: a query string typed in the apps' search field (or a split's
// `query:` criterion, or an agent's search) to its expression tree, canonical query and presentation tokens, or its
// error. It is the core's port of Swift's MailSearchQueryParser (deleted in P5-f; the expression's normalising and
// canonical form stay in Sources/PlainpostCore/MailSearchModels.swift), pinned by
// Protocol/search-query-v1 (TestVectorSearchQuery).
//
// The grammar: bare words are prefix terms, quoted text is a phrase (escapes \" and \\), words side by side are ANDed,
// NOT (or a leading minus) binds tighter than AND, which binds tighter than OR, and parentheses group. `field:value`
// applies a field from the registry (Fields): text fields take a term, phrase or group; has/with, is and in take a
// word from a closed set; since, after, before, on and date take dates. Ranges in tokens and errors count UTF-16 code
// units, as the apps' text fields do; limits count grapheme clusters (Swift's Characters).
//
// Inputs are explicit: `now` and the time zone dates are read in. The package never reads the wall clock or the
// process's zone.
package searchquery

import (
	"fmt"
	"time"
)

// Limits, as in Swift.
const (
	MaxQueryCharacters = 2048 // grapheme clusters
	MaxQueryUTF8Bytes  = MaxQueryCharacters * 4
	MaxTerms           = 64
	MaxClauses         = 32
	MaxDepth           = 8
	// maxExpressionNodeCount bounds IsTextOnly's walk.
	maxExpressionNodeCount = MaxQueryCharacters + 1
)

// The supported dates: [1582-10-15T00:00:00Z, 10000-01-01T00:00:00Z). Foundation's calendars are Julian before the
// first Gregorian day (0001-01-01 parses two days early, 1000-02-29 exists) while Go's are proleptic; from it on
// every calendar names the same days (search-query-v1).
var (
	MinimumSupportedDate          = time.Unix(-12_219_292_800, 0).UTC()
	MaximumSupportedDateExclusive = time.Unix(253_402_300_800, 0).UTC()
)

// IsSupportedDate reports whether t is in the supported range; allowsUpperExclusive admits the exclusive upper bound
// itself, for an interval's end.
func IsSupportedDate(t time.Time, allowsUpperExclusive bool) bool {
	if t.Before(MinimumSupportedDate) {
		return false
	}
	if allowsUpperExclusive {
		return !t.After(MaximumSupportedDateExclusive)
	}
	return t.Before(MaximumSupportedDateExclusive)
}

// TextRange is a range of UTF-16 code units in the query.
type TextRange struct {
	Location int
	Length   int
}

func (r TextRange) end() int { return r.Location + r.Length }

// TokenKind is how the search field shows a token.
type TokenKind string

const (
	TokenText     TokenKind = "text"
	TokenPhrase   TokenKind = "phrase"
	TokenFilter   TokenKind = "filter"
	TokenBoolean  TokenKind = "boolean"
	TokenGrouping TokenKind = "grouping"
)

// Token is a presentation token: what the search field draws as a chip or plain text.
type Token struct {
	Kind  TokenKind
	Text  string
	Range TextRange
}

// ParsedQuery is a parsed query: its normalised expression, its tokens and its canonical form.
type ParsedQuery struct {
	Expression     Expression
	Tokens         []Token
	CanonicalQuery string
}

// ErrorCode is a search error's wire code (MailSearchError's).
type ErrorCode string

const (
	CodeInvalidQuery     ErrorCode = "INVALID_QUERY"
	CodeUnsupportedField ErrorCode = "UNSUPPORTED_FIELD"
	CodeUnsupportedValue ErrorCode = "UNSUPPORTED_VALUE"
	CodeRequestTooLarge  ErrorCode = "REQUEST_TOO_LARGE"
	CodeInvalidCursor    ErrorCode = "INVALID_CURSOR"
	CodeStaleCursor      ErrorCode = "STALE_CURSOR"
	CodeRebuilding       ErrorCode = "SEARCH_REBUILDING"
	CodeUnavailable      ErrorCode = "SEARCH_UNAVAILABLE"
	CodeCancelled        ErrorCode = "CANCELLED"
)

// Error is a search error. Which fields are set depends on the code, as in MailSearchError:
//   - INVALID_QUERY: Reason, and Range unless the whole query is at fault;
//   - UNSUPPORTED_FIELD: Name (case-folded) and Range;
//   - UNSUPPORTED_VALUE: Field (canonical) and Range; the rejected value is never echoed;
//   - REQUEST_TOO_LARGE: Maximum.
type Error struct {
	Code    ErrorCode
	Reason  string
	Range   *TextRange
	Name    string
	Field   string
	Maximum int
}

func (e *Error) Error() string {
	switch e.Code {
	case CodeInvalidQuery:
		return fmt.Sprintf("%s: %s", e.Code, e.Reason)
	case CodeUnsupportedField:
		return fmt.Sprintf("%s: %s", e.Code, e.Name)
	case CodeUnsupportedValue:
		return fmt.Sprintf("%s: %s", e.Code, e.Field)
	case CodeRequestTooLarge:
		return fmt.Sprintf("%s: maximum %d", e.Code, e.Maximum)
	default:
		return string(e.Code)
	}
}

func invalidQuery(reason string, r *TextRange) *Error {
	return &Error{Code: CodeInvalidQuery, Reason: reason, Range: r}
}

func invalidAt(reason string, r TextRange) *Error { return invalidQuery(reason, &r) }

func tooLarge() *Error { return &Error{Code: CodeRequestTooLarge, Maximum: MaxQueryCharacters} }

// Parse parses query, reading dates in loc (nil is UTC) with now as today's anchor (`since:7d`, `on:today`). The
// error, when there is one, is an *Error.
func Parse(query string, now time.Time, loc *time.Location) (ParsedQuery, error) {
	if loc == nil {
		loc = time.UTC
	}
	if !withinLimits(query) {
		return ParsedQuery{}, tooLarge()
	}
	source := segment(query)
	tokens, err := source.scan(false)
	if err != nil {
		return ParsedQuery{}, err
	}
	p := parser{tokens: tokens, now: now, loc: loc}
	if p.atEnd() {
		return ParsedQuery{}, invalidQuery("Query is empty.", nil)
	}
	expression, err := p.parseOr(0)
	if err != nil {
		return ParsedQuery{}, err
	}
	expression = expression.normalized()
	if err := p.requireEnd(); err != nil {
		return ParsedQuery{}, err
	}
	return ParsedQuery{
		Expression:     expression,
		Tokens:         presentationTokens(tokens),
		CanonicalQuery: expression.Canonical(),
	}, nil
}

// withinLimits checks the size limits: at most MaxQueryUTF8Bytes bytes, then at most MaxQueryCharacters grapheme
// clusters.
func withinLimits(query string) bool {
	return len(query) <= MaxQueryUTF8Bytes && graphemeCountAtMost(query, MaxQueryCharacters)
}
