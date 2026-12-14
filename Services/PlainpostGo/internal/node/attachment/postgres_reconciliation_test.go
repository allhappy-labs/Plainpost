package attachment

import (
	"strings"
	"testing"
)

// TestPostgresReconciliationCandidateQueriesClaimBoundedAttemptedRows keeps
// the lifecycle SQL on the durable fair-rotation contract: every returned
// page is lock-safe, exactly bounded, and records an attempt before its rows
// are handed to backend I/O. The live regression separately proves the tail
// becomes visible across a reconstructed ledger.
func TestPostgresReconciliationCandidateQueriesClaimBoundedAttemptedRows(t *testing.T) {
	for _, test := range []struct {
		name  string
		query string
		limit string
	}{
		{name: "publishing", query: postgresPublishingCandidatesQuery, limit: "LIMIT $1"},
		{name: "available", query: postgresAvailableVerificationCandidatesQuery, limit: "LIMIT $1"},
		{name: "deleting", query: postgresDeletionCandidatesQuery, limit: "LIMIT $2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, required := range []string{
				"WITH candidates AS",
				"FOR UPDATE",
				"SKIP LOCKED",
				"ORDER BY reconcile_attempted_at NULLS FIRST",
				test.limit,
				"inspected AS",
				"SET reconcile_attempted_at=clock_timestamp()",
				"FROM candidates",
				"RETURNING",
			} {
				if !strings.Contains(test.query, required) {
					t.Fatal("reconciliation query misses a required durable rotation clause")
				}
			}
		})
	}
}
