package bodytext

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// The Swift passes are ICU regular expressions over UTF-16. Go's regexp is RE2 with ASCII \s, \w and \b and
// simple case folding, so the classes and folds ICU uses are spelled out here.

// isSpace is ICU's \s: the Unicode White_Space property (it includes VT, FF, NEL, NBSP and the line and
// paragraph separators, but not ZWSP or U+180E).
func isSpace(r rune) bool {
	if r < utf8.RuneSelf {
		return r == ' ' || (r >= '\t' && r <= '\r')
	}
	return unicode.Is(unicode.White_Space, r)
}

// spaceClass is isSpace as a character-class body for Go's regexp.
const spaceClass = `\t-\r \x{85}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}`

// isWord is ICU's \w: Alphabetic, marks, decimal digits, connector punctuation, ZWNJ and ZWJ. ICU's \b is the
// boundary between a word character and anything else.
func isWord(r rune) bool {
	if r < utf8.RuneSelf {
		return r == '_' || (r >= '0' && r <= '9') || (r|0x20 >= 'a' && r|0x20 <= 'z')
	}
	return unicode.IsLetter(r) || unicode.IsMark(r) || unicode.Is(unicode.Nd, r) || unicode.Is(unicode.Pc, r) ||
		unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_Alphabetic, r) || r == 0x200C || r == 0x200D
}

// isLineTerminator is what ICU's `.` (without the s flag) does not match, and what (?m)^ and $ stand beside.
func isLineTerminator(r rune) bool {
	return (r >= '\n' && r <= '\r') || r == 0x85 || r == 0x2028 || r == 0x2029
}

// isInvisible is the preview's `[\p{Cf}͏]`.
func isInvisible(r rune) bool {
	return r == 0x034F || (r >= 0x80 && unicode.Is(unicode.Cf, r))
}

// isGraphemeExtend is Grapheme_Cluster_Break=Extend: Grapheme_Extend (Mn, Me and Other_Grapheme_Extend) and the
// emoji skin-tone modifiers. ZWJ and spacing marks are not in it.
func isGraphemeExtend(r rune) bool {
	return r >= 0x300 && (unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) ||
		unicode.Is(unicode.Other_Grapheme_Extend, r) || (r >= 0x1F3FB && r <= 0x1F3FF))
}

// fullFolds are the characters whose full case folding is ASCII text and so can match part of an ASCII literal
// under ICU's (?i): "meßage" matches `(?i)message` and "<ﬅyle" matches `(?i)<style`.
var fullFolds = map[rune]string{
	0x00DF: "ss", 0x1E9E: "ss", 0x017F: "s", 0x212A: "k",
	0xFB00: "ff", 0xFB01: "fi", 0xFB02: "fl", 0xFB03: "ffi", 0xFB04: "ffl", 0xFB05: "st", 0xFB06: "st",
}

// matchFold matches the lowercase ASCII literal needle at s[i:] case-insensitively as ICU does (full case
// folding; a folded character must fall wholly inside the literal). It returns the end of the match.
func matchFold(s string, i int, needle string) (int, bool) {
	for j := 0; j < len(needle); {
		if i >= len(s) {
			return 0, false
		}
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != needle[j] {
				return 0, false
			}
			i++
			j++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		fold, ok := fullFolds[r]
		if !ok || !strings.HasPrefix(needle[j:], fold) {
			return 0, false
		}
		i += size
		j += len(fold)
	}
	return i, true
}

// mayStartFold says whether a match of needle (lowercase ASCII) could start with the byte c.
func mayStartFold(c byte, needle string) bool {
	first := needle[0]
	if c == first || (first >= 'a' && first <= 'z' && c == first-('a'-'A')) {
		return true
	}
	// Lead bytes of the fullFolds characters: U+00DF, U+017F (0xC3, 0xC5), U+1E9E, U+212A (0xE1, 0xE2),
	// U+FB00–FB06 (0xEF).
	return c == 0xC3 || c == 0xC5 || c == 0xE1 || c == 0xE2 || c == 0xEF
}

// indexFold is the first position at or after from where needle matches (matchFold), or -1.
func indexFold(s string, from int, needle string) (start, end int) {
	if first := needle[0]; first < 'a' || first > 'z' {
		// A non-letter first byte only matches itself.
		for from <= len(s) {
			k := strings.IndexByte(s[from:], first)
			if k < 0 {
				return -1, -1
			}
			start = from + k
			if end, ok := matchFold(s, start, needle); ok {
				return start, end
			}
			from = start + 1
		}
		return -1, -1
	}
	for i := from; i < len(s); i++ {
		if !mayStartFold(s[i], needle) || (s[i] >= 0x80 && !utf8.RuneStart(s[i])) {
			continue
		}
		if end, ok := matchFold(s, i, needle); ok {
			return i, end
		}
	}
	return -1, -1
}

// wordBoundaryAfterWord is ICU's \b right after a word character: the next character is not a word character.
func wordBoundaryAfterWord(s string, i int) bool {
	if i >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return !isWord(r)
}

// skipSpaces returns the end of the run of isSpace characters starting at i.
func skipSpaces(s string, i int) int {
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !isSpace(r) {
			break
		}
		i += size
	}
	return i
}

// replaceUnlessExtended is Foundation's replacingOccurrences(of:with:) without options: a literal search that
// skips a match followed by a Grapheme_Extend character (a combining mark, ZWNJ, an emoji modifier), since that
// character belongs to the match's last character.
func replaceUnlessExtended(s, old, replacement string) string {
	k := strings.Index(s, old)
	if k < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for k >= 0 {
		end := k + len(old)
		r, _ := utf8.DecodeRuneInString(s[end:])
		if end < len(s) && isGraphemeExtend(r) {
			next := strings.Index(s[k+1:], old)
			if next < 0 {
				break
			}
			k += 1 + next
			continue
		}
		b.WriteString(s[last:k])
		b.WriteString(replacement)
		last = end
		next := strings.Index(s[end:], old)
		if next < 0 {
			break
		}
		k = end + next
	}
	b.WriteString(s[last:])
	return b.String()
}

// prefixGraphemes is Swift's String(s.prefix(n)): the first n extended grapheme clusters.
func prefixGraphemes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	i, count := 0, 0
	for i < len(s) && count < n {
		// An ASCII byte followed by another ASCII byte is a cluster of its own, except CR LF.
		if s[i] < utf8.RuneSelf && i+1 < len(s) && s[i+1] < utf8.RuneSelf {
			if s[i] == '\r' && s[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			count++
			continue
		}
		if s[i] < utf8.RuneSelf && i+1 == len(s) {
			i++
			count++
			continue
		}
		cluster, _, _, _ := uniseg.FirstGraphemeClusterInString(s[i:], -1)
		i += len(cluster)
		count++
	}
	return s[:i]
}

// trimSwiftWhitespaces is trimmingCharacters(in: .whitespaces) at both ends: Foundation's set is Zs and tab plus
// U+200B ZERO WIDTH SPACE (which is Cf), so a zero-width space glued to the text's first or last word goes too.
func trimSwiftWhitespaces(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r == '\t' || r == 0x200B || unicode.Is(unicode.Zs, r) })
}
