// Package searchrank is the search ranking both engines share: the device's (core/store/sqlite, SQLite FTS5 and
// bm25) and the Sync Node's (internal/node/postgres, PostgreSQL text search and ts_rank). Each writes the formula in
// its own SQL over its own text score; the weights, the bands, the recency curve and the plural stems are these.
//
// Within a search, a hit ranks by three signals, each within 0…1, then by its date (newest first) and its identity:
//   - relevance: its text score over the best text score among the search's matches, in tenths, anything within a
//     tenth of the best counting as the best. Text scores favour one of two near-identical messages for its length,
//     so the same receipt every week came back in length order; now such mail ties on relevance and the newest
//     comes first. The best is the first page's, carried in the cursor, so every page measures against it.
//   - recency: 1 / (1 + age / RecencyHalfLife), the age taken at a time the cursor pins.
//   - proximity: 1 when the query's plain words (two or more) sit close together.
//
// score = RelevanceWeight·relevance + RecencyWeight·recency + ProximityWeight·proximity. A strong match keeps its
// place over a passing mention a few months newer; among equally good matches the newer wins.
package searchrank

import "strings"

const (
	RelevanceWeight = 0.55
	RecencyWeight   = 0.35
	ProximityWeight = 0.10
	// RelevanceTop: a text score within a tenth of the best counts as the best.
	RelevanceTop = 0.9
	// RecencyHalfLife is the age, in seconds, at which recency is ½ (60 days).
	RecencyHalfLife = 60 * 24 * 60 * 60.0
)

// Stem is a plural's stem for an unquoted word, so "orders" finds "order" (and "ordered") too: a word of ASCII
// letters ending in ies loses it when at least five letters stay (deliveries finds delivery); one ending in ches,
// shes, sses, xes or zes loses the es, and one ending in s (not ss, us or is) the s, when at least four stay. The
// stem is always a prefix of the word, so a prefix search for it only ever finds more. Any other word comes back
// unchanged.
func Stem(word string) string {
	for _, r := range word {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return word
		}
	}
	lower := strings.ToLower(word)
	cut, keep := 0, 4
	switch {
	case strings.HasSuffix(lower, "ies"):
		cut, keep = 3, 5
	case strings.HasSuffix(lower, "ches"), strings.HasSuffix(lower, "shes"), strings.HasSuffix(lower, "sses"),
		strings.HasSuffix(lower, "xes"), strings.HasSuffix(lower, "zes"):
		cut = 2
	case strings.HasSuffix(lower, "ss"), strings.HasSuffix(lower, "us"), strings.HasSuffix(lower, "is"):
		return word
	case strings.HasSuffix(lower, "s"):
		cut = 1
	}
	if cut == 0 || len(word)-cut < keep {
		return word
	}
	return word[:len(word)-cut]
}
