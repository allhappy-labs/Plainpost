package searchquery

import (
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// source is the query split into grapheme clusters (Swift's Characters), which the lexer walks as Swift did, with
// each cluster's UTF-16 offset.
type source struct {
	clusters []string
	offsets  []int // UTF-16 offset of each cluster, then the total
}

func segment(query string) source {
	var s source
	state := -1
	offset := 0
	for rest := query; rest != ""; {
		var cluster string
		cluster, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		s.clusters = append(s.clusters, cluster)
		s.offsets = append(s.offsets, offset)
		offset += utf16Len(cluster)
	}
	s.offsets = append(s.offsets, offset)
	return s
}

func (s source) utf16Count() int { return s.offsets[len(s.offsets)-1] }

// span is the UTF-16 range of clusters [from, to).
func (s source) span(from, to int) TextRange {
	return TextRange{Location: s.offsets[from], Length: s.offsets[to] - s.offsets[from]}
}

func utf16Len(text string) int {
	n := 0
	for _, r := range text {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func graphemeCountAtMost(text string, limit int) bool {
	count := 0
	state := -1
	for rest := text; rest != ""; {
		_, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		count++
		if count > limit {
			return false
		}
	}
	return true
}

type tokenKind int

const (
	tokenWord tokenKind = iota
	tokenPhrase
	tokenColon
	tokenLeftParenthesis
	tokenRightParenthesis
	tokenMinus
	tokenEnd
)

type lexToken struct {
	kind  tokenKind
	value string // a word's or phrase's text, NFC
	rng   TextRange
}

// scan splits the query into tokens, ending with an end token at the query's end. allowUnclosedPhrase is the
// suggestion context's: a phrase still being typed.
func (s source) scan(allowUnclosedPhrase bool) ([]lexToken, *Error) {
	var tokens []lexToken
	n := len(s.clusters)
	i := 0
	for i < n {
		c := s.clusters[i]
		if isWhitespace(c) || isControl(c) {
			i++
			continue
		}
		start := i
		switch c {
		case ":":
			i++
			tokens = append(tokens, lexToken{kind: tokenColon, rng: s.span(start, i)})
		case "(":
			i++
			tokens = append(tokens, lexToken{kind: tokenLeftParenthesis, rng: s.span(start, i)})
		case ")":
			i++
			tokens = append(tokens, lexToken{kind: tokenRightParenthesis, rng: s.span(start, i)})
		case "-":
			i++
			tokens = append(tokens, lexToken{kind: tokenMinus, rng: s.span(start, i)})
		case `"`:
			i++
			var value strings.Builder
			closed := false
			for i < n {
				c := s.clusters[i]
				if c == `"` {
					i++
					closed = true
					break
				}
				if c == `\` {
					escapeStart := i
					i++
					if i >= n {
						return nil, invalidAt("Quoted phrase has a dangling escape.", s.span(escapeStart, n))
					}
					escaped := s.clusters[i]
					if escaped != `\` && escaped != `"` {
						return nil, invalidAt("Quoted phrase contains an unsupported escape.", s.span(escapeStart, i+1))
					}
					value.WriteString(escaped)
					i++
					continue
				}
				if !isControl(c) {
					value.WriteString(c)
				}
				i++
			}
			if !closed && !allowUnclosedPhrase {
				return nil, invalidAt("Quoted phrase is not closed.", s.span(start, n))
			}
			tokens = append(tokens, lexToken{kind: tokenPhrase, value: norm.NFC.String(value.String()), rng: s.span(start, i)})
		default:
			var value strings.Builder
			for i < n {
				c := s.clusters[i]
				if isControl(c) {
					i++
					continue
				}
				if isWhitespace(c) || isDelimiter(c) {
					break
				}
				value.WriteString(c)
				i++
			}
			if value.Len() > 0 {
				tokens = append(tokens, lexToken{kind: tokenWord, value: norm.NFC.String(value.String()), rng: s.span(start, i)})
			}
		}
	}
	end := s.utf16Count()
	return append(tokens, lexToken{kind: tokenEnd, rng: TextRange{Location: end}}), nil
}

// isWhitespace is Swift's Character.isWhitespace: the cluster's first scalar has the White_Space property.
func isWhitespace(cluster string) bool {
	for _, r := range cluster {
		return unicode.Is(unicode.White_Space, r)
	}
	return false
}

// isControl: every scalar is in Foundation's CharacterSet.controlCharacters, the general categories Cc and Cf.
func isControl(cluster string) bool {
	for _, r := range cluster {
		if !unicode.Is(unicode.Cc, r) && !unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return cluster != ""
}

func isDelimiter(cluster string) bool {
	return cluster == ":" || cluster == "(" || cluster == ")" || cluster == `"`
}

// fold is Foundation's case-insensitive folding in en_US_POSIX: full Unicode case folding ("Straße" is "strasse").
func fold(value string) string {
	return cases.Fold().String(value)
}

func presentationTokens(tokens []lexToken) []Token {
	result := make([]Token, 0, len(tokens))
	for index, token := range tokens {
		var kind TokenKind
		var text string
		switch token.kind {
		case tokenWord:
			text = token.value
			switch folded := fold(token.value); {
			case index+1 < len(tokens) && tokens[index+1].kind == tokenColon:
				kind = TokenFilter
			case folded == "and" || folded == "or" || folded == "not":
				kind = TokenBoolean
			default:
				kind = TokenText
			}
		case tokenPhrase:
			kind, text = TokenPhrase, token.value
		case tokenColon:
			kind, text = TokenFilter, ":"
		case tokenLeftParenthesis:
			kind, text = TokenGrouping, "("
		case tokenRightParenthesis:
			kind, text = TokenGrouping, ")"
		case tokenMinus:
			kind, text = TokenBoolean, "-"
		case tokenEnd:
			continue
		}
		result = append(result, Token{Kind: kind, Text: text, Range: token.rng})
	}
	return result
}
