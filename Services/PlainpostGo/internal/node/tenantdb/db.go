// Package tenantdb is the single choke point through which Node database
// access sets the tenant. Every statement runs with the PostgreSQL setting
// plainpost.tenant_id set transaction-locally (set_config(..., true)), so the
// setting never outlives the transaction and never survives on a pooled
// connection. No session-level SET is issued, which keeps PgBouncer
// transaction mode safe.
package tenantdb

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// Setting is the transaction-local PostgreSQL setting that carries the tenant
// for row-level security.
const Setting = "plainpost.tenant_id"

// DB is the database surface Node code uses. *Pool implements it.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
	BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error)
}

// Resolver returns the tenant for ctx. ok=false with a nil error means
// "no tenant schema yet": statements run without the setting.
type Resolver func(ctx context.Context) (id tenant.ID, ok bool, err error)

// Pool wraps a pgxpool.Pool and sets the resolved tenant on every statement.
type Pool struct {
	pool    *pgxpool.Pool
	resolve Resolver
}

// New returns a Pool that resolves the tenant with resolve before it acquires
// a connection. A resolver error is returned without touching the pool.
func New(pool *pgxpool.Pool, resolve Resolver) *Pool {
	return &Pool{pool: pool, resolve: resolve}
}

var _ DB = (*Pool)(nil)

const setConfigSQL = "SELECT set_config($1, $2, true)"

// tenantBatch queues the transaction-local set_config ahead of sql. A batch is
// one implicit transaction (a single Sync), so the setting is local to it.
func tenantBatch(id tenant.ID, sql string, args []any) *pgx.Batch {
	batch := &pgx.Batch{}
	batch.Queue(setConfigSQL, Setting, id.String())
	batch.Queue(sql, args...)
	return batch
}

// beginQuery returns the single round-trip BEGIN for options followed by the
// transaction-local set_config. The tenant UUID comes from ID.String(), so it is
// hex digits and hyphens only and safe to inline.
func beginQuery(id tenant.ID, options pgx.TxOptions) string {
	begin := options.BeginQuery
	if begin == "" {
		begin = "BEGIN"
		if options.IsoLevel != "" {
			begin += " ISOLATION LEVEL " + string(options.IsoLevel)
		}
		if options.AccessMode != "" {
			begin += " " + string(options.AccessMode)
		}
		if options.DeferrableMode != "" {
			begin += " " + string(options.DeferrableMode)
		}
	}
	return begin + "; SELECT set_config('" + Setting + "', '" + id.String() + "', true)"
}

func (p *Pool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	id, ok, err := p.resolve(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	if !ok {
		return p.pool.Exec(ctx, sql, args...)
	}
	if len(args) == 0 {
		// A no-argument Exec may carry several statements. The batch path uses the
		// extended protocol, which refuses that (42601); a transaction's
		// no-argument Exec uses the simple protocol.
		tx, err := p.beginTenantTx(ctx, id, pgx.TxOptions{})
		if err != nil {
			return pgconn.CommandTag{}, err
		}
		tag, err := tx.Exec(ctx, sql)
		if err != nil {
			_ = tx.Rollback(ctx)
			return pgconn.CommandTag{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return pgconn.CommandTag{}, err
		}
		return tag, nil
	}
	results := p.pool.SendBatch(ctx, tenantBatch(id, sql, args))
	if _, err := results.Exec(); err != nil {
		_ = results.Close()
		return pgconn.CommandTag{}, err
	}
	tag, err := results.Exec()
	closeErr := results.Close()
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	if closeErr != nil {
		return pgconn.CommandTag{}, closeErr
	}
	return tag, nil
}

func (p *Pool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	id, ok, err := p.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return p.pool.Query(ctx, sql, args...)
	}
	results := p.pool.SendBatch(ctx, tenantBatch(id, sql, args))
	if _, err := results.Exec(); err != nil {
		_ = results.Close()
		return nil, err
	}
	rows, err := results.Query()
	if err != nil {
		rows.Close()
		_ = results.Close()
		return nil, err
	}
	return &batchRows{Rows: rows, results: results}, nil
}

func (p *Pool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	id, ok, err := p.resolve(ctx)
	if err != nil {
		return errRow{err: err}
	}
	if !ok {
		return p.pool.QueryRow(ctx, sql, args...)
	}
	return &batchRow{results: p.pool.SendBatch(ctx, tenantBatch(id, sql, args))}
}

func (p *Pool) Begin(ctx context.Context) (pgx.Tx, error) {
	return p.BeginTx(ctx, pgx.TxOptions{})
}

func (p *Pool) BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	id, ok, err := p.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return p.pool.BeginTx(ctx, options)
	}
	return p.beginTenantTx(ctx, id, options)
}

// beginTenantTx returns a lazyTx on a connection acquired now, so an
// unavailable database fails BeginTx as before; nothing is sent until its
// first statement, which goes with BEGIN and set_config in one round trip.
func (p *Pool) beginTenantTx(ctx context.Context, id tenant.ID, options pgx.TxOptions) (pgx.Tx, error) {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	return &lazyTx{conn: conn, id: id, options: options, background: context.WithoutCancel(ctx)}, nil
}

// batchRows closes the batch, releasing its connection, when the rows close.
type batchRows struct {
	pgx.Rows
	results pgx.BatchResults
	closed  bool
	err     error
	// failed, when set, is marked when the rows end in an error (a lazy
	// transaction's first statement).
	failed *bool
}

func (r *batchRows) Next() bool {
	if r.closed {
		return false
	}
	if r.Rows.Next() {
		return true
	}
	r.Close()
	return false
}

func (r *batchRows) Close() {
	if r.closed {
		return
	}
	r.closed = true
	r.Rows.Close()
	if err := r.results.Close(); err != nil && r.Rows.Err() == nil {
		r.err = err
	}
	if r.failed != nil && r.Err() != nil {
		*r.failed = true
	}
}

func (r *batchRows) Err() error {
	if err := r.Rows.Err(); err != nil {
		return err
	}
	return r.err
}

// batchRow scans the single row of the batch's statement, then closes the
// batch.
type batchRow struct {
	results pgx.BatchResults
}

func (r *batchRow) Scan(dest ...any) error {
	if _, err := r.results.Exec(); err != nil {
		_ = r.results.Close()
		return err
	}
	scanErr := r.results.QueryRow().Scan(dest...)
	closeErr := r.results.Close()
	if scanErr != nil {
		return scanErr
	}
	return closeErr
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }
