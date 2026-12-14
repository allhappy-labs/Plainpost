package postgres

import (
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
)

// 0093 only adds partial indexes on node_ingest_actions: each claim class's work index (the
// foreground worker must not scan past a sweep's 10k queued bulk moves, nor the bulk worker
// past other work) and the pending bulk moves by message, for the unread counts. The 0092
// binary keeps working on it (expand). The literals match ingestActionClassFilters.
func TestIngestActionClassesMigrationIsExpandAndIndexOnly(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 93 {
		t.Fatalf("%d migrations, want 0093", len(migrations))
	}
	migration := migrations[92]
	if migration.name != "0093_ingest_action_classes.sql" || !migration.expand {
		t.Fatalf("migration 93 = %s expand=%t, want 0093_ingest_action_classes.sql with the expand header", migration.name, migration.expand)
	}
	contents := string(migration.contents)
	for _, required := range []string{
		"CREATE INDEX node_ingest_actions_work_bulk ON node_ingest_actions(tenant_id, next_attempt_at, created_at) WHERE state IN ('pending','running') AND source='bulk_mail';",
		"CREATE INDEX node_ingest_actions_work_foreground ON node_ingest_actions(tenant_id, next_attempt_at, created_at) WHERE state IN ('pending','running') AND source<>'bulk_mail';",
		"CREATE INDEX node_ingest_actions_bulk_pending ON node_ingest_actions(tenant_id, account_id, message_id) WHERE state IN ('pending','running') AND source='bulk_mail';",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("0093 omits %q", required)
		}
	}
	if strings.Contains(contents, "ALTER") || strings.Contains(contents, "DROP") || strings.Contains(contents, "CREATE TABLE") {
		t.Fatal("0093 must only add indexes")
	}
	if !strings.Contains(ingestActionClassFilters[ingest.BulkMailActions], "source='bulk_mail'") || !strings.Contains(ingestActionClassFilters[ingest.ForegroundActions], "source<>'bulk_mail'") {
		t.Fatal("the claim filters no longer match the partial indexes")
	}
}
