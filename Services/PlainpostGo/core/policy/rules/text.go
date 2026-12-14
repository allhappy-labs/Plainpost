package rules

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// trim matches Foundation's trimmingCharacters(in: .whitespacesAndNewlines), which Swift
// uses for every address, rule name and condition value: Go's unicode.IsSpace plus
// U+200B, the one scalar Foundation treats as whitespace that Go does not.
func trim(value string) string {
	return strings.TrimFunc(value, func(r rune) bool { return unicode.IsSpace(r) || r == '\u200B' })
}

// equalCanonical matches Swift's String ==, which compares canonical equivalents.
func equalCanonical(a, b string) bool {
	return a == b || norm.NFC.String(a) == norm.NFC.String(b)
}

func hasSuffixCanonical(value, suffix string) bool {
	return strings.HasSuffix(value, suffix) || strings.HasSuffix(norm.NFC.String(value), norm.NFC.String(suffix))
}

// swiftLower matches Swift's String.lowercased(): the full Unicode lowercase
// mapping of each scalar with no context (no final-sigma rule). U+0130 is the
// only unconditional mapping that differs from the simple one.
func swiftLower(value string) string {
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

func fold(value string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(value)))
}

// foldedText is a subject folded once, with the byte offsets of its grapheme
// cluster boundaries, so every rule's subject condition reuses it.
type foldedText struct {
	text       string
	boundaries map[int]bool
}

func foldText(value string) foldedText {
	var builder strings.Builder
	boundaries := map[int]bool{0: true}
	for _, cluster := range graphemeClusters(norm.NFC.String(value)) {
		builder.WriteString(fold(cluster))
		boundaries[builder.Len()] = true
	}
	return foldedText{text: builder.String(), boundaries: boundaries}
}

// contains matches Foundation's range(of:options:.caseInsensitive): full case
// folding, canonical equivalence, and a match must start and end on grapheme
// cluster boundaries of the original text ("ß" folds to "ss" but never contains "s").
func (haystack foldedText) contains(needle string) bool {
	folded := fold(needle)
	if folded == "" {
		return false
	}
	text := haystack.text
	for start := 0; start <= len(text)-len(folded); {
		index := strings.Index(text[start:], folded)
		if index < 0 {
			return false
		}
		at := start + index
		if haystack.boundaries[at] && haystack.boundaries[at+len(folded)] {
			return true
		}
		start = at + 1
	}
	return false
}

// graphemeClusters splits value into Swift Characters. uniseg implements
// Unicode 15.0; Swift also applies Unicode 15.1's GB9c, which keeps an Indic
// conjunct (consonant, virama, consonant) in one cluster, so adjacent clusters
// joined that way are merged here.
func graphemeClusters(value string) []string {
	var clusters []string
	graphemes := uniseg.NewGraphemes(value)
	for graphemes.Next() {
		cluster := graphemes.Str()
		if count := len(clusters); count > 0 && endsWithConjunctLink(clusters[count-1]) && isConjunctConsonant(firstRune(cluster)) {
			clusters[count-1] += cluster
			continue
		}
		clusters = append(clusters, cluster)
	}
	return clusters
}

func firstRune(value string) rune {
	for _, r := range value {
		return r
	}
	return utf8.RuneError
}

// endsWithConjunctLink reports whether cluster ends in GB9c's left side:
// InCB=Consonant [InCB=Extend InCB=Linker]* InCB=Linker [InCB=Extend InCB=Linker]*.
func endsWithConjunctLink(cluster string) bool {
	runes := []rune(cluster)
	linked := false
	for index := len(runes) - 1; index >= 0; index-- {
		switch r := runes[index]; {
		case isConjunctLinker(r):
			linked = true
		case isConjunctExtend(r):
		default:
			return linked && isConjunctConsonant(r)
		}
	}
	return false
}

// The Indic_Conjunct_Break values of Unicode 15.1, as Swift's String uses them:
// the viramas and consonants of Devanagari, Bengali, Gujarati, Oriya, Telugu and
// Malayalam. Pinned by the Indic conjunct vectors.
func isConjunctLinker(r rune) bool {
	switch r {
	case 0x094D, 0x09CD, 0x0ACD, 0x0B4D, 0x0C4D, 0x0D4D:
		return true
	}
	return false
}

var conjunctConsonants = &unicode.RangeTable{R16: []unicode.Range16{
	{Lo: 0x0915, Hi: 0x0939, Stride: 1}, {Lo: 0x0958, Hi: 0x095F, Stride: 1}, {Lo: 0x0978, Hi: 0x097F, Stride: 1},
	{Lo: 0x0995, Hi: 0x09A8, Stride: 1}, {Lo: 0x09AA, Hi: 0x09B0, Stride: 1}, {Lo: 0x09B2, Hi: 0x09B2, Stride: 1},
	{Lo: 0x09B6, Hi: 0x09B9, Stride: 1}, {Lo: 0x09DC, Hi: 0x09DD, Stride: 1}, {Lo: 0x09DF, Hi: 0x09DF, Stride: 1},
	{Lo: 0x09F0, Hi: 0x09F1, Stride: 1},
	{Lo: 0x0A95, Hi: 0x0AA8, Stride: 1}, {Lo: 0x0AAA, Hi: 0x0AB0, Stride: 1}, {Lo: 0x0AB2, Hi: 0x0AB3, Stride: 1},
	{Lo: 0x0AB5, Hi: 0x0AB9, Stride: 1}, {Lo: 0x0AF9, Hi: 0x0AF9, Stride: 1},
	{Lo: 0x0B15, Hi: 0x0B28, Stride: 1}, {Lo: 0x0B2A, Hi: 0x0B30, Stride: 1}, {Lo: 0x0B32, Hi: 0x0B33, Stride: 1},
	{Lo: 0x0B35, Hi: 0x0B39, Stride: 1}, {Lo: 0x0B5C, Hi: 0x0B5D, Stride: 1}, {Lo: 0x0B5F, Hi: 0x0B5F, Stride: 1},
	{Lo: 0x0B71, Hi: 0x0B71, Stride: 1},
	{Lo: 0x0C15, Hi: 0x0C28, Stride: 1}, {Lo: 0x0C2A, Hi: 0x0C39, Stride: 1}, {Lo: 0x0C58, Hi: 0x0C5A, Stride: 1},
	{Lo: 0x0D15, Hi: 0x0D3A, Stride: 1},
}}

func isConjunctConsonant(r rune) bool { return unicode.Is(conjunctConsonants, r) }

// isConjunctExtend approximates InCB=Extend by Grapheme_Cluster_Break Extend or
// ZWJ: nonspacing and enclosing marks, Other_Grapheme_Extend, emoji modifiers.
// ZWNJ (U+200C, Other_Grapheme_Extend) is excluded: it keeps a conjunct apart.
func isConjunctExtend(r rune) bool {
	if r == 0x200C {
		return false
	}
	return r == 0x200D || unicode.In(r, unicode.Mn, unicode.Me, unicode.Other_Grapheme_Extend) || (r >= 0x1F3FB && r <= 0x1F3FF)
}

// StableAccountIDv1 is the mail account ID builds before account ID v2 gave the account at
// email: "acc_" plus the lowercased address with each character that is neither a letter nor
// a number replaced by "_" (a character is a grapheme cluster, judged by its first scalar, as in
// Swift), so a.b@, a_b@, a-b@ and a+b@ collide. Nothing derives it any more: it is only the
// rescope's matcher, which finds the rules (core/store/sqlite RescopeV1MailRules) and labels
// (Swift's MailLabel rescope) still scoped to an account's old ID. Protocol/mail-rules-v1
// stableAccountIDs pins it, with Swift's AccountID.stableAccountIDv1(email:).
func StableAccountIDv1(email string) string {
	var builder strings.Builder
	builder.WriteString("acc_")
	for _, cluster := range graphemeClusters(swiftLower(trim(email))) {
		first := firstRune(cluster)
		if unicode.IsLetter(first) || unicode.Is(unicode.Nl, first) || unicode.Is(unicode.Other_Alphabetic, first) || unicode.IsNumber(first) {
			builder.WriteString(cluster)
		} else {
			builder.WriteByte('_')
		}
	}
	return builder.String()
}
