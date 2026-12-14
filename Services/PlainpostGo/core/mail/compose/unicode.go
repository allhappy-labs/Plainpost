package compose

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"golang.org/x/text/unicode/norm"
)

// isWhitespaces is CharacterSet.whitespaces: Zs and tab, plus U+200B, which Foundation's set still holds.
func isWhitespaces(r rune) bool {
	return r == '\t' || r == 0x200B || unicode.Is(unicode.Zs, r)
}

// isNewlines is CharacterSet.newlines: LF through CR, NEL, LS and PS.
func isNewlines(r rune) bool {
	return (r >= 0x0A && r <= 0x0D) || r == 0x85 || r == 0x2028 || r == 0x2029
}

// isWhitespacesAndNewlines is CharacterSet.whitespacesAndNewlines.
func isWhitespacesAndNewlines(r rune) bool {
	return r == '\t' || (r >= 0x0A && r <= 0x0D) || r == 0x85 || r == 0x200B || unicode.In(r, unicode.Z)
}

// isControlCharacters is CharacterSet.controlCharacters: Cc and Cf.
func isControlCharacters(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf)
}

// isICUSpace is ICU's \s: the Unicode White_Space property.
func isICUSpace(r rune) bool {
	if r < utf8.RuneSelf {
		return r == ' ' || (r >= '\t' && r <= '\r')
	}
	return unicode.Is(unicode.White_Space, r)
}

// isICULineTerminator is what ICU's `.` doesn't match.
func isICULineTerminator(r rune) bool {
	return (r >= '\n' && r <= '\r') || r == 0x85 || r == 0x2028 || r == 0x2029
}

// trimSwift is String.trimmingCharacters(in:): scalars from both ends.
func trimSwift(s string, set func(rune) bool) string {
	return strings.TrimFunc(s, set)
}

// trimAddress is EmailAddress(_:): trimmed of whitespace and newlines.
func trimAddress(s string) string { return trimSwift(s, isWhitespacesAndNewlines) }

// graphemes is a String's Characters.
func graphemes(s string) []string {
	var out []string
	state := -1
	var cluster string
	for len(s) > 0 {
		cluster, s, _, state = uniseg.FirstGraphemeClusterInString(s, state)
		out = append(out, cluster)
	}
	return out
}

// hasCharPrefix is Swift's String.hasPrefix for an ASCII prefix: the bytes match and the prefix ends on a
// Character boundary ("> " isn't a prefix of "> ́x", whose second Character is the space with its mark).
func hasCharPrefix(s, prefix string) bool {
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	if len(s) == len(prefix) {
		return true
	}
	offset := 0
	state := -1
	rest := s
	var cluster string
	for offset < len(prefix) {
		cluster, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		offset += len(cluster)
	}
	return offset == len(prefix)
}

// dropChars is String.dropFirst(n): s without its first n Characters.
func dropChars(s string, n int) string {
	state := -1
	var cluster string
	for i := 0; i < n && len(s) > 0; i++ {
		cluster, s, _, state = uniseg.FirstGraphemeClusterInString(s, state)
		_ = cluster
	}
	return s
}

// swiftEqual is String ==: canonical equivalence.
func swiftEqual(a, b string) bool {
	return a == b || norm.NFC.String(a) == norm.NFC.String(b)
}

// swiftKey is a String as a Set or Dictionary key: canonically equivalent strings are one key.
func swiftKey(s string) string { return norm.NFC.String(s) }

// lowercased is Swift's String.lowercased(): each scalar's full lowercase mapping without context; the one
// unconditional full mapping simple case mapping lacks is U+0130 (İ → "i̇").
func lowercased(value string) string {
	if !strings.ContainsRune(value, 'İ') {
		return strings.ToLower(value)
	}
	var builder strings.Builder
	for _, r := range value {
		if r == 'İ' {
			builder.WriteString("i̇")
			continue
		}
		builder.WriteRune(unicode.ToLower(r))
	}
	return builder.String()
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
