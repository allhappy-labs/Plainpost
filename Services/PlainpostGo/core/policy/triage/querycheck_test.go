package triage

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
)

// vectorQueryCheck is the check Swift's InboxSplit.validatedCriterion makes, `MailSearchQueryParser().parse(value)`
// succeeding, through the Go grammar (search-query-v1 pins the two alike). The vectors' queries parse or fail whatever
// the clock and zone, so the reader fixes both; the apps pass their own (T1).
func vectorQueryCheck(*testing.T) QueryCheck {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	return func(query string) bool {
		_, err := searchquery.Parse(query, now, time.UTC)
		return err == nil
	}
}
