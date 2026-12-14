package tenantdb

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

func TestResolverErrorStopsBeforeAcquire(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	db := New(pool, func(context.Context) (tenant.ID, bool, error) {
		return tenant.ID{}, false, tenant.ErrNoTenant
	})

	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, tenant.ErrNoTenant) {
			t.Fatalf("%s error = %v, want tenant.ErrNoTenant", name, err)
		}
	}
	_, err = db.Exec(ctx, "SELECT 1")
	check("Exec", err)
	_, err = db.Exec(ctx, "SELECT $1::int", 1)
	check("Exec with args", err)
	_, err = db.Query(ctx, "SELECT 1")
	check("Query", err)
	var one int
	check("QueryRow", db.QueryRow(ctx, "SELECT 1").Scan(&one))
	_, err = db.Begin(ctx)
	check("Begin", err)
	_, err = db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	check("BeginTx", err)
}

func TestPoolImplementsDB(t *testing.T) {
	var _ DB = (*Pool)(nil)
	if Setting != "plainpost.tenant_id" {
		t.Fatal(Setting)
	}
}
