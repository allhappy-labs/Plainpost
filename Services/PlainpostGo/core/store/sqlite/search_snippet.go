package sqlite

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/rivo/uniseg"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
)

// Search snippets (Spec A phase 5, P5-S1): the port of SQLiteMailSearchService.safeSnippet and
// SQLiteMailSearchSnippetMarkers. FTS5's snippet() marks matches with per-request markers that mail can't predict;
// the marked text becomes plain text plus highlight ranges in UTF-16 units, at most 320 units, cut at whole
// characters. A snippet whose markers don't pair up, or whose source mail holds the request's own markers, keeps its
// text and loses its highlights.

const (
	snippetMaxUTF16      = 320
	snippetRawCharacters = 2048
	recordSeparator      = "\x1e"
	unitSeparator        = "\x1f"
)

// Snippet is MailSearchSnippet: text and its highlights (UTF-16 ranges, ascending and disjoint, on composed
// character sequence boundaries).
type Snippet struct {
	Text       string
	Highlights []searchquery.TextRange
}

// snippetMarkers are the start and end markers snippet() wraps each match in: a record separator, the nonce's ASCII
// letters, digits and dashes (lowercased, at most 64; "marker" when none), and a unit separator.
type snippetMarkers struct {
	start, end                 string
	startClusters, endClusters []string
}

func newSnippetMarkers(nonce string) *snippetMarkers {
	var token strings.Builder
	n := 0
	for _, r := range nonce {
		if n == 64 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			token.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			token.WriteRune(r + ('a' - 'A'))
		default:
			continue
		}
		n++
	}
	bounded := token.String()
	if bounded == "" {
		bounded = "marker"
	}
	m := &snippetMarkers{
		start: recordSeparator + "plainpost-search-" + bounded + "-start[",
		end:   "]plainpost-search-" + bounded + "-end" + unitSeparator,
	}
	m.startClusters, m.endClusters = graphemes(m.start), graphemes(m.end)
	return m
}

// randomSnippetNonce is a fresh nonce per request (Swift: a lowercased UUID).
func randomSnippetNonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// graphemes splits text into grapheme clusters (Swift's Characters).
func graphemes(text string) []string {
	var clusters []string
	state := -1
	for rest := text; rest != ""; {
		var cluster string
		cluster, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		clusters = append(clusters, cluster)
	}
	return clusters
}

// utf16Length counts text's UTF-16 code units.
func utf16Length(text string) int {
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

// safeSnippet is SQLiteMailSearchService.safeSnippet: markedText's first 2048 characters, markers turned into
// highlights (none when markers is nil, or allowHighlights is false), bounded to 320 UTF-16 units.
func safeSnippet(markedText string, markers *snippetMarkers, allowHighlights bool) Snippet {
	raw := graphemes(markedText)
	if len(raw) > snippetRawCharacters {
		raw = raw[:snippetRawCharacters]
	}
	if markers == nil {
		var kept strings.Builder
		for _, c := range raw {
			if c != recordSeparator && c != unitSeparator {
				kept.WriteString(c)
			}
		}
		text, _ := boundedUTF16(kept.String(), snippetMaxUTF16)
		return Snippet{Text: text, Highlights: []searchquery.TextRange{}}
	}
	var text strings.Builder
	units := 0
	var highlights []searchquery.TextRange
	activeStart := -1
	malformed := false
	for i := 0; i < len(raw); {
		switch {
		case hasClusterPrefix(raw[i:], markers.startClusters):
			if activeStart >= 0 {
				malformed = true
			}
			activeStart = units
			i += len(markers.startClusters)
		case hasClusterPrefix(raw[i:], markers.endClusters):
			i += len(markers.endClusters)
			if activeStart < 0 {
				malformed = true
				continue
			}
			if length := units - activeStart; length > 0 {
				highlights = append(highlights, searchquery.TextRange{Location: activeStart, Length: length})
			} else {
				malformed = true
			}
			activeStart = -1
		default:
			c := raw[i]
			if c == recordSeparator || c == unitSeparator {
				malformed = true
			} else {
				text.WriteString(c)
				units += utf16Length(c)
			}
			i++
		}
	}
	if activeStart >= 0 {
		malformed = true
	}
	bounded, boundedUnits := boundedUTF16(text.String(), snippetMaxUTF16)
	if malformed || !allowHighlights {
		return Snippet{Text: bounded, Highlights: []searchquery.TextRange{}}
	}
	kept := []searchquery.TextRange{}
	for _, h := range highlights {
		if h.Location >= 0 && h.Length > 0 && h.Location+h.Length <= boundedUnits {
			kept = append(kept, h)
		}
	}
	if !validHighlights(bounded, kept) {
		kept = []searchquery.TextRange{}
	}
	return Snippet{Text: bounded, Highlights: kept}
}

func hasClusterPrefix(clusters, prefix []string) bool {
	return len(clusters) >= len(prefix) && slices.Equal(clusters[:len(prefix)], prefix)
}

// boundedUTF16 is text's longest prefix of whole characters within maximum UTF-16 units, and its length.
func boundedUTF16(text string, maximum int) (string, int) {
	if utf16Length(text) <= maximum {
		return text, utf16Length(text)
	}
	var b strings.Builder
	length := 0
	for _, c := range graphemes(text) {
		n := utf16Length(c)
		if length+n > maximum {
			break
		}
		b.WriteString(c)
		length += n
	}
	return b.String(), length
}

// validHighlights is MailSearchSnippet's check: ascending, disjoint, non-empty ranges within the text, each starting
// and ending on a composed character sequence boundary.
func validHighlights(text string, highlights []searchquery.TextRange) bool {
	if len(highlights) == 0 {
		return true
	}
	offsets := searchquery.ComposedOffsets(text)
	length := offsets[len(offsets)-1]
	boundary := func(offset int) bool {
		_, found := slices.BinarySearch(offsets, offset)
		return found
	}
	previousEnd := 0
	for _, h := range highlights {
		end := h.Location + h.Length
		if h.Location < 0 || h.Length <= 0 || h.Location > length || h.Length > length-h.Location ||
			h.Location < previousEnd || !boundary(h.Location) || !boundary(end) {
			return false
		}
		previousEnd = end
	}
	return true
}
