package triage

import (
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
	"golang.org/x/text/unicode/norm"
)

// The Swift string operations triage leans on, done as Swift does them: Characters are extended grapheme clusters,
// == is canonical equivalence, lowercased() is the context-free full mapping, and trimming uses Foundation's
// whitespacesAndNewlines. The other policy packages (rules, notifyfilter) keep their own copies; these stay private.

// trim is trimmingCharacters(in: .whitespacesAndNewlines): Go's White_Space set plus U+200B ZERO WIDTH SPACE, which
// Foundation's set holds though it isn't White_Space.
func trim(value string) string {
	return strings.TrimFunc(value, isWhitespaceOrNewline)
}

func isWhitespaceOrNewline(r rune) bool { return unicode.IsSpace(r) || r == '​' }

// Lowercased is lowercased, for the store's split SQL, which lowercases a criterion's value as Swift's InboxSplitSQL
// did.
func Lowercased(value string) string { return lowercased(value) }

// lowercased is Swift's String.lowercased(): each scalar's full lowercase mapping without context. U+0130 (İ) is the
// one unconditional mapping the simple one lacks.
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

// same is Swift's String ==, which compares canonical equivalents.
func same(a, b string) bool {
	return a == b || norm.NFC.String(a) == norm.NFC.String(b)
}

// characters splits value into Swift Characters.
func characters(value string) []string {
	var clusters []string
	graphemes := uniseg.NewGraphemes(value)
	for graphemes.Next() {
		clusters = append(clusters, graphemes.Str())
	}
	return clusters
}

// characterCount is String.count.
func characterCount(value string) int { return uniseg.GraphemeClusterCount(value) }

// lastCharacter is the byte offset of the last Character equal to c (lastIndex(of:)), or -1.
func lastCharacter(clusters []string, c string) int {
	for index := len(clusters) - 1; index >= 0; index-- {
		if clusters[index] == c {
			return index
		}
	}
	return -1
}

// firstCharacter is the index of the first Character from start on equal to c (firstIndex(of:)), or -1.
func firstCharacter(clusters []string, start int, c string) int {
	for index := start; index < len(clusters); index++ {
		if clusters[index] == c {
			return index
		}
	}
	return -1
}

// containsCharacter is String.contains(Character).
func containsCharacter(value, c string) bool {
	if !strings.Contains(value, c) {
		return false
	}
	return firstCharacter(characters(value), 0, c) >= 0
}

// hasPrefix is String.hasPrefix: prefix's Characters begin value's, compared canonically.
func hasPrefix(value, prefix string) bool {
	return hasCharacterPrefix(characters(value), characters(prefix))
}

// hasSuffix is String.hasSuffix.
func hasSuffix(value, suffix string) bool {
	clusters, tail := characters(value), characters(suffix)
	if len(tail) > len(clusters) {
		return false
	}
	return hasCharacterPrefix(clusters[len(clusters)-len(tail):], tail)
}

func hasCharacterPrefix(clusters, prefix []string) bool {
	if len(prefix) > len(clusters) {
		return false
	}
	for index, c := range prefix {
		if !same(clusters[index], c) {
			return false
		}
	}
	return true
}

// containsWhitespace is `contains(where: \.isWhitespace)`: a Character is whitespace when its first scalar is, and a
// White_Space scalar always starts a Character, so checking scalars is the same.
func containsWhitespace(value string) bool {
	return strings.ContainsFunc(value, unicode.IsSpace)
}

// NormalizedAddress is EmailAddress.normalized, how Plainpost compares addresses (contacts, sender overrides, sender
// mutes and blocks): trimmed, the address inside any "Name <…>", lowercased.
func NormalizedAddress(value string) string {
	trimmed := trim(value)
	clusters := characters(trimmed)
	if start := lastCharacter(clusters, "<"); start >= 0 {
		if end := firstCharacter(clusters, start+1, ">"); end >= 0 {
			return lowercased(trim(strings.Join(clusters[start+1:end], "")))
		}
	}
	return lowercased(trimmed)
}

// NormalizedDomain is MailRule.normalizedDomain: lowercased, trimmed, without any leading "@" or the spaces around
// them ("@ @X.com" is "x.com").
func NormalizedDomain(value string) string {
	domain := trim(lowercased(value))
	for hasPrefix(domain, "@") {
		domain = trim(strings.Join(characters(domain)[1:], ""))
	}
	return domain
}

// NormalizedMessageID is MailRule.normalizedMessageID, a Message-ID as thread rules compare it: trimmed, without
// every enclosing pair of angle brackets (by scalar, so a mark after "<" stays with the ID), lowercased.
func NormalizedMessageID(value string) string {
	id := trim(value)
	for len(id) >= 2 && id[0] == '<' && id[len(id)-1] == '>' {
		id = trim(id[1 : len(id)-1])
	}
	return lowercased(id)
}
