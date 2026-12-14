package sqlite

import (
	"strings"
	"testing"
	"time"
)

// ST-1: a search whose one text leaf every result must match is driven from the FTS matches. With the scores
// LEFT JOINed, SQLite scanned every search document and probed the scores for each, so a word with no hits cost as
// much as the store is large. A leaf under OR keeps the left join: documents without a match can still be results.
func TestSearchWithOneRequiredTextLeafIsDrivenFromItsMatches(t *testing.T) {
	requireSQLite(t)
	db := scaleStore(t)
	now := time.Unix(1_790_000_000, 0).UTC()
	cases := []struct {
		query    string
		required bool
	}{
		{"project", true},
		{"subject:project", true},
		{"\"quarterly report\"", true},
		{"project is:unread", true},
		{"project OR is:flagged", false},
	}
	for _, c := range cases {
		for _, mode := range []SearchMode{SearchMessages, SearchConversations} {
			parsed, err := ParseSearchRequest(c.query, SearchScope{}, now, time.UTC)
			if err != nil {
				t.Fatalf("%q: %v", c.query, err)
			}
			compiled := compileSearch(parsed, SearchScope{}, nil, mode, 50, nil, newSnippetMarkers("n"), float64(now.Unix()))
			left := strings.Contains(compiled.sql, "LEFT JOIN fts_scores")
			if left == c.required {
				t.Errorf("%q (%s): left join = %v, want %v", c.query, mode, left, !c.required)
			}
			if !c.required {
				continue
			}
			plan := explain(t, db, compiled.sql, compiled.args)
			for _, step := range plan {
				if strings.HasPrefix(step, "SCAN d") {
					t.Errorf("%q (%s) scans every search document:\n  %s", c.query, mode, strings.Join(plan, "\n  "))
				}
			}
		}
	}
}
