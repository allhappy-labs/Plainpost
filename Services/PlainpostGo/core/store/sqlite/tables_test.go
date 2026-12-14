//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// liveSchemaTables lists the tables a fresh writer open creates, less SQLite's own and the shadow tables of a
// virtual table (mail_search_fts_data and the rest follow their virtual table's class).
func liveSchemaTables(t *testing.T) []string {
	t.Helper()
	db := openStore(t, t.TempDir(), store.Writer)
	rows, err := db.db.QueryContext(context.Background(), `SELECT name, sql FROM sqlite_schema WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names, virtual []string
	for rows.Next() {
		var name, sqlText string
		if err := rows.Scan(&name, &sqlText); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(name, "sqlite_") {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(sqlText), "CREATE VIRTUAL TABLE") {
			virtual = append(virtual, name)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var tables []string
	for _, name := range names {
		shadow := false
		for _, v := range virtual {
			shadow = shadow || strings.HasPrefix(name, v+"_")
		}
		if !shadow {
			tables = append(tables, name)
		}
	}
	sort.Strings(tables)
	return tables
}

// TestEveryTableHasAClass: a table in the live schema with no class would be wiped on the next schema bump without
// anyone having decided it can be.
func TestEveryTableHasAClass(t *testing.T) {
	live := liveSchemaTables(t)
	inSchema := map[string]bool{}
	for _, name := range live {
		inSchema[name] = true
		if tableClasses[name] == 0 {
			t.Errorf("table %s has no class. Add it to tableClasses in tables.go as TableCache (the provider, the Node or the app can give it back; a schema bump wipes it) or TableDurable (it holds what exists nowhere else; a schema bump carries it over, so also add it to carryOverTables in carryover.go, parents first)", name)
		}
	}
	for name, class := range tableClasses {
		if class != TableCache && class != TableDurable {
			t.Errorf("tableClasses[%s] = %d is not TableCache or TableDurable", name, class)
		}
		if !inSchema[name] {
			t.Errorf("tableClasses names %s, which schemaSQL doesn't create: remove it from tables.go", name)
		}
	}
}

// TestDurableTablesAreCarriedOver: the durable class and the carry-over's list (what a bump keeps) say the same.
func TestDurableTablesAreCarriedOver(t *testing.T) {
	carried := map[string]bool{}
	for _, name := range carryOverTables {
		if carried[name] {
			t.Errorf("carryOverTables lists %s twice", name)
		}
		carried[name] = true
		switch tableClasses[name] {
		case TableDurable:
		case TableCache:
			t.Errorf("carryOverTables keeps %s, which tables.go classes as cache: a bump would keep a table that is meant to resync. Declare it TableDurable (and keep it only additive), or take it out of carryOverTables", name)
		default:
			t.Errorf("carryOverTables keeps %s, which has no class in tables.go: add it as TableDurable", name)
		}
	}
	for name, class := range tableClasses {
		if class == TableDurable && !carried[name] {
			t.Errorf("table %s is durable but carryOverTables (carryover.go) doesn't keep it, so a schema bump would drop its rows. Add it to carryOverTables (parents first); or, if it can be rebuilt, declare it TableCache", name)
		}
	}
}

// TestDurableTablesOnlyGrow: a durable table changes additively (tables.go), so every column a durable table had in
// a frozen schema is still in the current one. A dropped or renamed column silently loses that column's data in the
// carry-over, which copies by column name.
func TestDurableTablesOnlyGrow(t *testing.T) {
	current := openStore(t, t.TempDir(), store.Writer)
	columns := func(db interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	}, table string) map[string]bool {
		rows, err := db.QueryContext(context.Background(), `SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string]bool{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			got[name] = true
		}
		return got
	}
	for _, version := range frozenVersions(t) {
		if version >= SchemaVersion {
			continue
		}
		ddl, err := os.ReadFile(frozenSchemaPath(version))
		if err != nil {
			t.Fatal(err)
		}
		old := rawOpen(t, filepath.Join(t.TempDir(), "old.sqlite"))
		mustExec(t, old, string(ddl))
		for table, class := range tableClasses {
			if class != TableDurable {
				continue
			}
			was := columns(old, table)
			now := columns(current.db, table)
			for column := range was {
				if !now[column] {
					t.Errorf("durable table %s lost column %s since schema %d: a durable table only changes additively (a column with a default, an index, a trigger); a drop or rename loses the data in it on a schema bump", table, column, version)
				}
			}
		}
		_ = old.Close()
	}
}
