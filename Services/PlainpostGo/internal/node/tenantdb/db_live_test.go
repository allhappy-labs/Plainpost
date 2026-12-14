package tenantdb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const probe = "SELECT COALESCE(current_setting('" + Setting + "', true), '')"

// livePool opens a pool on TEST_POSTGRES_URL with its own scratch schema on
// the search path, or skips when no live PostgreSQL is configured.
func livePool(t testing.TB, maxConns int32) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("tenantdb_%d", time.Now().UnixNano())
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = maxConns
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	return pool
}

func fixed(id tenant.ID) Resolver {
	return func(context.Context) (tenant.ID, bool, error) { return id, true, nil }
}

func TestLiveEverySurfaceSetsTheTenant(t *testing.T) {
	pool := livePool(t, 4)
	ctx := context.Background()
	id := tenant.NewID()
	db := New(pool, fixed(id))
	want := id.String()

	if _, err := pool.Exec(ctx, "CREATE TABLE seen (k text, v text)"); err != nil {
		t.Fatal(err)
	}
	seen := func(k string) string {
		t.Helper()
		var v string
		if err := pool.QueryRow(ctx, "SELECT v FROM seen WHERE k=$1", k).Scan(&v); err != nil {
			t.Fatalf("seen %s: %v", k, err)
		}
		return v
	}

	t.Run("Exec with arguments", func(t *testing.T) {
		tag, err := db.Exec(ctx, "INSERT INTO seen SELECT $1, "+probe[len("SELECT "):], "exec-args")
		if err != nil {
			t.Fatal(err)
		}
		if tag.RowsAffected() != 1 {
			t.Fatal(tag)
		}
		if got := seen("exec-args"); got != want {
			t.Fatalf("Exec saw %q, want %q", got, want)
		}
	})

	t.Run("Exec without arguments, two statements", func(t *testing.T) {
		if _, err := db.Exec(ctx, "INSERT INTO seen SELECT 'multi-1', "+probe[len("SELECT "):]+"; INSERT INTO seen SELECT 'multi-2', "+probe[len("SELECT "):]); err != nil {
			t.Fatal(err)
		}
		if got := seen("multi-1"); got != want {
			t.Fatalf("first statement saw %q", got)
		}
		if got := seen("multi-2"); got != want {
			t.Fatalf("second statement saw %q", got)
		}
	})

	t.Run("Exec without arguments, CREATE FUNCTION; CREATE TRIGGER", func(t *testing.T) {
		if _, err := pool.Exec(ctx, "CREATE TABLE trig (k text)"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `CREATE FUNCTION record_tenant() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO seen VALUES (NEW.k, COALESCE(current_setting('`+Setting+`', true), '')); RETURN NEW; END $$;
			CREATE TRIGGER record_tenant BEFORE INSERT ON trig FOR EACH ROW EXECUTE FUNCTION record_tenant()`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, "INSERT INTO trig VALUES ('trigger')"); err != nil {
			t.Fatal(err)
		}
		if got := seen("trigger"); got != want {
			t.Fatalf("trigger saw %q", got)
		}
	})

	t.Run("Query", func(t *testing.T) {
		rows, err := db.Query(ctx, probe+" UNION ALL "+probe)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0] != want || got[1] != want {
			t.Fatalf("Query saw %q", got)
		}
	})

	t.Run("Query with arguments, early Close", func(t *testing.T) {
		rows, err := db.Query(ctx, probe+" FROM generate_series(1, $1::int)", 5)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatal(rows.Err())
		}
		var got string
		if err := rows.Scan(&got); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("Query saw %q", got)
		}
	})

	t.Run("Query error", func(t *testing.T) {
		rows, err := db.Query(ctx, "SELECT * FROM no_such_table")
		if err == nil {
			rows.Close()
			err = rows.Err()
		}
		if err == nil {
			t.Fatal("expected an error")
		}
	})

	t.Run("QueryRow", func(t *testing.T) {
		var got string
		if err := db.QueryRow(ctx, probe).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("QueryRow saw %q", got)
		}
		var n int
		if err := db.QueryRow(ctx, "SELECT 1 WHERE false").Scan(&n); err != pgx.ErrNoRows {
			t.Fatalf("no-row QueryRow = %v", err)
		}
	})

	txCases := []struct {
		name  string
		begin func() (pgx.Tx, error)
		iso   string
	}{
		{"Begin", func() (pgx.Tx, error) { return db.Begin(ctx) }, "read committed"},
		{"BeginTx serializable", func() (pgx.Tx, error) {
			return db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
		}, "serializable"},
		{"BeginTx read committed", func() (pgx.Tx, error) {
			return db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		}, "read committed"},
	}
	for _, tc := range txCases {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := tc.begin()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			for i := 0; i < 3; i++ {
				var got string
				if err := tx.QueryRow(ctx, probe).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("statement %d saw %q", i, got)
				}
			}
			var iso string
			if err := tx.QueryRow(ctx, "SHOW transaction_isolation").Scan(&iso); err != nil {
				t.Fatal(err)
			}
			if iso != tc.iso {
				t.Fatalf("isolation = %q, want %q", iso, tc.iso)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLiveSettingDoesNotSurviveOnThePooledConnection(t *testing.T) {
	pool := livePool(t, 1)
	ctx := context.Background()
	id := tenant.NewID()
	db := New(pool, fixed(id))

	check := func(after string) {
		t.Helper()
		var got string
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := pool.QueryRow(waitCtx, probe).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != "" {
			t.Fatalf("after %s the pooled connection still carries %q", after, got)
		}
	}
	var got string
	if err := db.QueryRow(ctx, probe).Scan(&got); err != nil || got != id.String() {
		t.Fatal(got, err)
	}
	check("QueryRow")
	if _, err := db.Exec(ctx, "SELECT $1::int", 1); err != nil {
		t.Fatal(err)
	}
	check("Exec with arguments")
	if _, err := db.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	check("Exec without arguments")
	rows, err := db.Query(ctx, probe)
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
	check("Query")
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	check("Begin/Commit")

	// Error paths release the only connection; a leak would block the next check.
	if rows, err := db.Query(ctx, "SELECT * FROM no_such_table"); err == nil {
		rows.Close()
	}
	check("failed Query")
	var n int
	if err := db.QueryRow(ctx, "SELECT * FROM no_such_table").Scan(&n); err == nil {
		t.Fatal("expected an error")
	}
	check("failed QueryRow")
	if _, err := db.Exec(ctx, "SELECT * FROM no_such_table WHERE x=$1", 1); err == nil {
		t.Fatal("expected an error")
	}
	check("failed Exec with arguments")
	if _, err := db.Exec(ctx, "SELECT * FROM no_such_table"); err == nil {
		t.Fatal("expected an error")
	}
	check("failed Exec without arguments")
}

func TestLiveNoTenantSchemaRunsWithoutSetting(t *testing.T) {
	pool := livePool(t, 2)
	ctx := context.Background()
	db := New(pool, func(context.Context) (tenant.ID, bool, error) { return tenant.ID{}, false, nil })
	schema := fmt.Sprintf("tenantdb_noschema_%d", time.Now().UnixNano())
	if _, err := db.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	var got string
	if err := db.QueryRow(ctx, probe).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("setting = %q, want empty", got)
	}
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, probe).Scan(&got); err != nil || got != "" {
		t.Fatal(got, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// A tenant transaction sends BEGIN with its first statement: one that ran
// nothing commits without the database and releases its connection, and an
// unavailable database still fails Begin itself.
func TestLiveLazyTransactionSendsNothingBeforeItsFirstStatement(t *testing.T) {
	pool := livePool(t, 1)
	ctx := context.Background()
	id := tenant.NewID()
	db := New(pool, fixed(id))
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	if stat := pool.Stat(); stat.AcquiredConns() != 1 {
		t.Fatalf("%d connections acquired by Begin, want 1", stat.AcquiredConns())
	}
	// The connection is idle on the server: no BEGIN went out.
	var state byte
	if state = tx.(*lazyTx).conn.Conn().PgConn().TxStatus(); state != 'I' {
		t.Fatalf("server transaction status %q before the first statement, want idle", state)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit of an empty transaction = %v", err)
	}
	if err := tx.Rollback(ctx); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("Rollback after Commit = %v, want ErrTxClosed", err)
	}
	if stat := pool.Stat(); stat.AcquiredConns() != 0 {
		t.Fatalf("%d connections still acquired", stat.AcquiredConns())
	}
	pool.Close()
	if _, err := db.Begin(ctx); err == nil {
		t.Fatal("Begin on a closed pool succeeded")
	}
}

// A failed first statement aborts the transaction: Commit reports the
// rollback, and the connection goes back clean.
func TestLiveLazyTransactionFailedFirstStatement(t *testing.T) {
	pool := livePool(t, 1)
	ctx := context.Background()
	id := tenant.NewID()
	db := New(pool, fixed(id))
	for _, first := range []func(pgx.Tx) error{
		func(tx pgx.Tx) error { _, err := tx.Exec(ctx, "SELECT * FROM no_such_table WHERE x=$1", 1); return err },
		func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, "SELECT * FROM no_such_table")
			if err == nil {
				rows.Close()
				err = rows.Err()
			}
			return err
		},
		func(tx pgx.Tx) error { var n int; return tx.QueryRow(ctx, "SELECT * FROM no_such_table").Scan(&n) },
	} {
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := first(tx); err == nil {
			t.Fatal("expected the first statement to fail")
		}
		// No later statement runs: BEGIN may not have, and it would run
		// outside the transaction.
		var pgErr *pgconn.PgError
		if _, err := tx.Exec(ctx, "SELECT $1::int", 1); !errors.As(err, &pgErr) || pgErr.Code != "25P02" {
			t.Fatalf("statement after a failed first one = %v, want 25P02", err)
		}
		if err := tx.Commit(ctx); !errors.Is(err, pgx.ErrTxCommitRollback) {
			t.Fatalf("Commit after a failed statement = %v, want ErrTxCommitRollback", err)
		}
		var got string
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := pool.QueryRow(waitCtx, probe).Scan(&got); err != nil || got != "" {
			cancel()
			t.Fatalf("after the failed transaction the connection carries %q, %v", got, err)
		}
		cancel()
	}
}

// Later statements, a no-argument multi-statement Exec, savepoints and the
// connection all run inside the one transaction, under the tenant.
func TestLiveLazyTransactionStatementsAndSavepoints(t *testing.T) {
	pool := livePool(t, 2)
	ctx := context.Background()
	id := tenant.NewID()
	db := New(pool, fixed(id))
	want := id.String()
	if _, err := pool.Exec(ctx, "CREATE TABLE seen (k text, v text)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "INSERT INTO seen SELECT 'a', "+probe[len("SELECT "):]+"; INSERT INTO seen SELECT 'b', "+probe[len("SELECT "):]); err != nil {
		t.Fatal(err)
	}
	savepoint, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := savepoint.Exec(ctx, "INSERT INTO seen VALUES ($1, $2)", "dropped", "x"); err != nil {
		t.Fatal(err)
	}
	if err := savepoint.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	kept, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kept.Exec(ctx, "INSERT INTO seen SELECT $1, "+probe[len("SELECT "):], "kept"); err != nil {
		t.Fatal(err)
	}
	if err := kept.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var connSaw string
	if err := tx.Conn().QueryRow(ctx, probe).Scan(&connSaw); err != nil || connSaw != want {
		t.Fatalf("the transaction's connection saw %q, %v", connSaw, err)
	}
	// Uncommitted: another connection sees nothing yet.
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM seen").Scan(&count); err != nil || count != 0 {
		t.Fatalf("rows visible before Commit = %d, %v", count, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, "SELECT k, v FROM seen ORDER BY k")
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var k, v string
		err := row.Scan(&k, &v)
		return k + "=" + v, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint([]string{"a=" + want, "b=" + want, "kept=" + want}) {
		t.Fatalf("committed rows = %v", got)
	}
}
