package postgres

import (
	"strings"
	"testing"
)

func TestReadMigrationHeaderKnowsOnlyItsMarkers(t *testing.T) {
	for _, tc := range []struct {
		contents             string
		expand, notx, failed bool
	}{
		{"CREATE TABLE x(id int);", false, false, false},
		{"-- plainpost:expand\nCREATE TABLE x(id int);", true, false, false},
		{"-- plainpost:no-transaction\n-- plainpost:expand\nCREATE INDEX CONCURRENTLY x ON y(id);", true, true, false},
		{"-- plainpost:expand\n-- plainpost:no-transaction\nCREATE INDEX CONCURRENTLY x ON y(id);", true, true, false},
		{"-- a comment\n-- plainpost:expand\nCREATE TABLE x(id int);", false, false, false},
		{"-- plainpost:expnad\nCREATE TABLE x(id int);", false, false, true},
		{"-- plainpost:expand \nCREATE TABLE x(id int);", false, false, true},
	} {
		header, err := readMigrationHeader([]byte(tc.contents))
		if (err != nil) != tc.failed || header.expand != tc.expand || header.noTransaction != tc.notx {
			t.Fatalf("readMigrationHeader(%q) = %+v, %v", tc.contents, header, err)
		}
	}
}

func TestEmbeddedMigrationsHaveKnownHeaders(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations {
		if migration.expand != isExpandMigration(migration.contents) {
			t.Fatalf("%s: expand flag differs", migration.name)
		}
	}
}

func TestMigrationStatementsSplitsAtLineEndSemicolons(t *testing.T) {
	statements, err := migrationStatements([]byte(`-- plainpost:expand
-- plainpost:no-transaction
-- Drop an index a failed concurrent build left invalid.
DROP INDEX CONCURRENTLY IF EXISTS node_x_probe_idx;

CREATE INDEX CONCURRENTLY node_x_probe_idx
  ON node_x_probe(id) WHERE state = 'live';
ALTER TABLE node_x_probe VALIDATE CONSTRAINT node_x_probe_check;
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DROP INDEX CONCURRENTLY IF EXISTS node_x_probe_idx;",
		"CREATE INDEX CONCURRENTLY node_x_probe_idx\n  ON node_x_probe(id) WHERE state = 'live';",
		"ALTER TABLE node_x_probe VALIDATE CONSTRAINT node_x_probe_check;",
	}
	if strings.Join(statements, "|") != strings.Join(want, "|") {
		t.Fatalf("statements = %q, want %q", statements, want)
	}
	for _, refused := range []string{
		"-- plainpost:no-transaction\nCREATE FUNCTION f() RETURNS int AS $$ SELECT 1 $$ LANGUAGE sql;",
		"-- plainpost:no-transaction\nCREATE INDEX CONCURRENTLY x ON y(id)",
		"-- plainpost:no-transaction\n-- nothing\n",
	} {
		if _, err := migrationStatements([]byte(refused)); err == nil {
			t.Fatalf("migrationStatements(%q) accepted", refused)
		}
	}
}
