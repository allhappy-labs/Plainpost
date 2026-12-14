//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Frozen schemas (STO-7). The carry-over is the mail store's only migration (decision 11), and it fails closed when
// a bumped schema refuses old rows. So every SchemaVersion has its schemaSQL frozen in
// testdata/core-schema-v<N>.sql, with a seed holding a row in every carry-over table
// (testdata/core-schema-v<N>-seed.sql), and TestCarryOverFromEveryFrozenSchema carries each older fixture into the
// current schema. A schema change without a bump, or a bump without its fixture, fails
// TestSchemaVersionHasItsFrozenFixture. To bump:
//
//  1. change schemaSQL and SchemaVersion (and regenerate the Swift copy, swift_schema_copy_test.go);
//  2. freeze it: PLAINPOST_FREEZE_CORE_SCHEMA=1 go test -tags "libsqlite3 sqlite_omit_load_extension" \
//     -run TestSchemaVersionHasItsFrozenFixture ./core/store/sqlite (writes core-schema-v<N>.sql; it never
//     overwrites one);
//  3. copy the previous seed to core-schema-v<N>-seed.sql and give any new carry-over table a row.

const freezeSchemaEnv = "PLAINPOST_FREEZE_CORE_SCHEMA"

// reservedSchemaVersions are versions another unmerged branch took, so this one skipped them: until that branch
// lands (and freezes its fixture) the previous frozen schema is the one before. The merge that brings a version's
// fixture deletes its entry here.
var reservedSchemaVersions = map[int]string{}

func frozenSchemaPath(version int) string {
	return filepath.Join("testdata", fmt.Sprintf("core-schema-v%d.sql", version))
}

func frozenSeedPath(version int) string {
	return filepath.Join("testdata", fmt.Sprintf("core-schema-v%d-seed.sql", version))
}

func TestSchemaVersionHasItsFrozenFixture(t *testing.T) {
	path := frozenSchemaPath(SchemaVersion)
	got, err := os.ReadFile(path)
	if os.Getenv(freezeSchemaEnv) == "1" {
		switch {
		case os.IsNotExist(err):
			if err := os.WriteFile(path, []byte(schemaSQL), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Logf("froze schema %d in %s", SchemaVersion, path)
			return
		case err == nil && string(got) != schemaSQL:
			t.Fatalf("%s is frozen and differs from schemaSQL: a schema change bumps SchemaVersion (%d) first", path, SchemaVersion)
		}
	}
	if err != nil {
		t.Fatalf("SchemaVersion %d has no frozen schema %s: freeze it (%s=1, see schema_fixture_test.go): %v", SchemaVersion, path, freezeSchemaEnv, err)
	}
	if string(got) != schemaSQL {
		t.Fatalf("schemaSQL differs from %s: a schema change bumps SchemaVersion and freezes the new schema (schema_fixture_test.go)", path)
	}
	previous := SchemaVersion - 1
	for reservedSchemaVersions[previous] != "" {
		previous--
	}
	if _, err := os.Stat(frozenSchemaPath(previous)); err != nil {
		t.Fatalf("the previous schema (%d) has no frozen fixture, so no test carries an upgrading user's file: %v", previous, err)
	}
	if _, err := os.Stat(frozenSeedPath(SchemaVersion)); err != nil {
		t.Fatalf("schema %d has no seed %s (copy the previous one; give new carry-over tables a row): %v", SchemaVersion, frozenSeedPath(SchemaVersion), err)
	}
}

// frozenVersions are the versions with a frozen schema, ascending.
func frozenVersions(t *testing.T) []int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join("testdata", "core-schema-v*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	pattern := regexp.MustCompile(`core-schema-v(\d+)\.sql$`)
	var versions []int
	for _, m := range matches {
		if sub := pattern.FindStringSubmatch(m); sub != nil {
			v, _ := strconv.Atoi(sub[1])
			versions = append(versions, v)
		}
	}
	sort.Ints(versions)
	return versions
}

// TestCarryOverFromEveryFrozenSchema makes a file of each earlier frozen schema holding its seed (a row in every
// carry-over table), opens the current writer on it, and checks that every row came over.
func TestCarryOverFromEveryFrozenSchema(t *testing.T) {
	requireSQLite(t)
	versions := frozenVersions(t)
	older := 0
	for _, version := range versions {
		if version >= SchemaVersion {
			continue
		}
		older++
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			ddl, err := os.ReadFile(frozenSchemaPath(version))
			if err != nil {
				t.Fatal(err)
			}
			seed, err := os.ReadFile(frozenSeedPath(version))
			if err != nil {
				t.Fatalf("schema %d has no seed: %v", version, err)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, store.FileName)
			raw := rawOpen(t, path)
			mustExec(t, raw, `PRAGMA journal_mode = WAL`)
			mustExec(t, raw, string(ddl))
			mustExec(t, raw, fmt.Sprintf(`PRAGMA user_version = %d`, version))
			mustExec(t, raw, string(seed))
			want := map[string]int{}
			for _, table := range carryOverTables {
				if count(t, raw, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = ?`, table) == 0 {
					continue
				}
				n := count(t, raw, `SELECT count(*) FROM "`+table+`"`)
				if n == 0 {
					t.Errorf("%s has no row for carry-over table %s: give it one", frozenSeedPath(version), table)
				}
				want[table] = n
			}
			_ = raw.Close()

			db := openStore(t, dir, store.Writer)
			if !db.WasReset() {
				t.Fatal("WasReset = false")
			}
			if pending, err := db.CarryOverPending(); pending || err != nil {
				t.Fatalf("carry-over from schema %d: CarryOverPending = %v, %v", version, pending, err)
			}
			if kept, err := db.CarryOverFailed(); kept != "" {
				t.Fatalf("carry-over from schema %d given up: %s: %v", version, kept, err)
			}
			for table, n := range want {
				got := count(t, db.db, `SELECT count(*) FROM "`+table+`"`)
				// The carried-orphan record also gains the messages this carry-over's child rows name (orphans.go), so
				// it holds at least the old file's rows.
				if carriedOrphanTables[table] && got >= n {
					continue
				}
				if got != n {
					t.Errorf("%s: %d of %d rows came over from schema %d", table, got, n, version)
				}
			}
			if got := count(t, db.db, `SELECT count(*) FROM core_store_meta WHERE key = 'client.carried.fixture'`); got != 1 {
				t.Errorf("carried client value: %d", got)
			}
			if n := count(t, db.db, `SELECT count(*) FROM messages`); n != 0 {
				t.Errorf("messages (a cache) came over: %d", n)
			}
		})
	}
	if older == 0 {
		t.Fatalf("no frozen schema older than %d in testdata: an upgrading user's file is untested", SchemaVersion)
	}
}

// carriedOrphanTables are the carry-over tables the carry-over itself adds to (the carried-orphan record).
var carriedOrphanTables = map[string]bool{"core_carried_messages": true, "core_carried_copies": true}
