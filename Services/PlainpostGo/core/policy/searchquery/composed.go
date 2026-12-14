package searchquery

import (
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// composedOffsets is the UTF-16 offset of every boundary between NSString's composed character sequences
// (rangeOfComposedCharacterSequence), which the suggestion context widened a selection to. They aren't Swift's
// grapheme clusters: CR LF are two, a control takes the combining marks after it, a zero-width joiner joins the next
// scalar whatever it is, and a Prepend mark doesn't join what follows. Checked against Foundation on macOS 26
// (2026-11-10) for CR LF, controls with marks, Hangul, emoji ZWJ sequences, flags, skin tones, variation selectors,
// Devanagari spacing marks and conjuncts, and Thai.
func composedOffsets(query string) []int {
	runes := []rune(query)
	offsets := []int{0}
	offset := 0
	advance := func(r rune) {
		if r >= 0x10000 {
			offset += 2
		} else {
			offset++
		}
	}
	for i := 0; i < len(runes); {
		r := runes[i]
		advance(r)
		i++
		switch {
		case isRegionalIndicator(r):
			if i < len(runes) && isRegionalIndicator(runes[i]) {
				advance(runes[i])
				i++
			}
		case isHangulLeading(r) || isHangulVowel(r) || isHangulTrailing(r) || isHangulSyllable(r):
			for previous := r; i < len(runes) && hangulJoins(previous, runes[i]); i++ {
				previous = runes[i]
				advance(previous)
			}
		}
		for i < len(runes) {
			next := runes[i]
			switch {
			case isComposingExtend(next):
				advance(next)
				i++
			case next == '‍':
				advance(next)
				i++
				if i < len(runes) {
					advance(runes[i])
					i++
				}
			case isVirama(runes[i-1]) && unicode.IsLetter(next):
				advance(next)
				i++
			default:
				goto done
			}
		}
	done:
		offsets = append(offsets, offset)
	}
	return offsets
}

func isComposingExtend(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Mc, unicode.Other_Grapheme_Extend) ||
		r >= 0x1F3FB && r <= 0x1F3FF // emoji modifiers
}

func isVirama(r rune) bool {
	return norm.NFC.PropertiesString(string(r)).CCC() == 9
}

func isRegionalIndicator(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }

func isHangulLeading(r rune) bool  { return r >= 0x1100 && r <= 0x115F || r >= 0xA960 && r <= 0xA97C }
func isHangulVowel(r rune) bool    { return r >= 0x1160 && r <= 0x11A7 || r >= 0xD7B0 && r <= 0xD7C6 }
func isHangulTrailing(r rune) bool { return r >= 0x11A8 && r <= 0x11FF || r >= 0xD7CB && r <= 0xD7FB }
func isHangulSyllable(r rune) bool { return r >= 0xAC00 && r <= 0xD7A3 }

// hangulJoins is the Hangul syllable sequence rule (UAX 29 GB6–GB8).
func hangulJoins(previous, next rune) bool {
	lvSyllable := isHangulSyllable(previous) && (previous-0xAC00)%28 == 0
	switch {
	case isHangulLeading(previous):
		return isHangulLeading(next) || isHangulVowel(next) || isHangulSyllable(next)
	case isHangulVowel(previous) || lvSyllable:
		return isHangulVowel(next) || isHangulTrailing(next)
	case isHangulTrailing(previous) || isHangulSyllable(previous):
		return isHangulTrailing(next)
	}
	return false
}

// ComposedOffsets are the UTF-16 offsets of the boundaries between NSString's composed character sequences in text,
// 0 and the length included (rangeOfComposedCharacterSequence). The search engine's snippets and suggestions read
// them (core/store/sqlite, P5-S1).
func ComposedOffsets(text string) []int { return composedOffsets(text) }

// ComposedRange is NSString's rangeOfComposedCharacterSequences(for:) over text's UTF-16 units, as Foundation computes
// it: the start moves back to its sequence's start, the end forward to its sequence's end, and an empty range is read
// as the one-unit range at its location (an empty range at the end stays empty). r must lie within the text.
func ComposedRange(text string, r TextRange) TextRange {
	return composedRange(composedOffsets(text), r)
}

func composedRange(offsets []int, r TextRange) TextRange {
	length := offsets[len(offsets)-1]
	start := length
	if r.Location != length {
		start = sequenceStart(offsets, r.Location)
	}
	end := r.end()
	if end != length {
		if r.Length > 0 {
			end--
		}
		end = sequenceEnd(offsets, end)
	}
	return TextRange{Location: start, Length: end - start}
}

// sequenceStart is the last boundary at or before offset; sequenceEnd the first boundary after it.
func sequenceStart(offsets []int, offset int) int {
	start := 0
	for _, boundary := range offsets {
		if boundary > offset {
			break
		}
		start = boundary
	}
	return start
}

func sequenceEnd(offsets []int, offset int) int {
	for _, boundary := range offsets {
		if boundary > offset {
			return boundary
		}
	}
	return offsets[len(offsets)-1]
}
