package tenantdb

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// The benchmarks below price the tenant setting on TEST_POSTGRES_URL: the
// same point read and the same one-statement transaction, through the raw
// pool and through Pool.

const benchRead = "SELECT v FROM bench WHERE k=$1"

func benchDB(b *testing.B) (DB, DB) {
	b.Helper()
	pool := livePool(b, 4)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "CREATE TABLE bench (k int PRIMARY KEY, v text)"); err != nil {
		b.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO bench SELECT g, md5(g::text) FROM generate_series(1,1000) g"); err != nil {
		b.Fatal(err)
	}
	return pool, New(pool, fixed(tenant.NewID()))
}

func BenchmarkQueryRow(b *testing.B) {
	raw, scoped := benchDB(b)
	ctx := context.Background()
	for name, db := range map[string]DB{"raw": raw, "tenant": scoped} {
		b.Run(name, func(b *testing.B) {
			var v string
			for b.Loop() {
				if err := db.QueryRow(ctx, benchRead, 42).Scan(&v); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkTx(b *testing.B) {
	raw, scoped := benchDB(b)
	ctx := context.Background()
	for name, db := range map[string]DB{"raw": raw, "tenant": scoped} {
		b.Run(name, func(b *testing.B) {
			var v string
			for b.Loop() {
				tx, err := db.BeginTx(ctx, pgx.TxOptions{})
				if err != nil {
					b.Fatal(err)
				}
				if err := tx.QueryRow(ctx, benchRead, 42).Scan(&v); err != nil {
					b.Fatal(err)
				}
				if err := tx.Commit(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
