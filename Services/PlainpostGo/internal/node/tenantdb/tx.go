package tenantdb

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// lazyTx is a tenant transaction that sends its BEGIN with its first
// statement. Begin acquires the connection (so an unavailable database fails
// it, as an eager BEGIN did) but sends nothing; the first Exec (with
// arguments), Query or QueryRow sends BEGIN, the
// transaction-local set_config and the statement as one batch (one Sync, one
// round trip), so the setting is in force before the statement runs and, as
// with every tenant statement, never outlives the transaction. A transaction
// that ran no statement commits or rolls back without touching the database.
//
// Every other first use (Exec without arguments, which may carry several
// statements and so needs the simple protocol; SendBatch, CopyFrom, Prepare,
// LargeObjects, Conn, a savepoint) first sends BEGIN and set_config as one
// simple query, as the eager transaction did, then proceeds.
//
// Once BEGIN was sent the transaction is begun, whatever the batch's outcome:
// a failed statement aborts the server's transaction, and Commit then reports
// pgx.ErrTxCommitRollback, as pgx's own transaction does. A connection that is
// not idle when the transaction ends (a failed COMMIT or ROLLBACK) is
// destroyed by the pool on release, never reused mid-transaction.
type lazyTx struct {
	id      tenant.ID
	options pgx.TxOptions
	// background is BeginTx's context without its cancellation (it keeps the
	// tenant), for Conn, whose interface takes no context.
	background context.Context

	conn   *pgxpool.Conn
	begun  bool
	closed bool
	// failedFirst is set when the first statement's batch failed. pgx may
	// describe a new statement before it sends the batch, so the failure may
	// have come before BEGIN ran: Commit then rolls back and reports
	// pgx.ErrTxCommitRollback itself instead of trusting COMMIT's tag.
	failedFirst bool
	// savepoints numbers the nested transactions (Begin).
	savepoints int
}

var _ pgx.Tx = (*lazyTx)(nil)

// beginStatement is the BEGIN of options alone (no set_config).
func beginStatement(options pgx.TxOptions) string {
	if options.BeginQuery != "" {
		return options.BeginQuery
	}
	begin := "BEGIN"
	if options.IsoLevel != "" {
		begin += " ISOLATION LEVEL " + string(options.IsoLevel)
	}
	if options.AccessMode != "" {
		begin += " " + string(options.AccessMode)
	}
	if options.DeferrableMode != "" {
		begin += " " + string(options.DeferrableMode)
	}
	return begin
}

// errFirstStatementFailed refuses every statement after a failed first one,
// as PostgreSQL refuses them in an aborted transaction (25P02): BEGIN may not
// have run, and a statement sent anyway would run outside the transaction.
var errFirstStatementFailed = &pgconn.PgError{Severity: "ERROR", Code: "25P02", Message: "current transaction is aborted, commands ignored until end of transaction block"}

// acquire reports whether the transaction can take a statement.
func (tx *lazyTx) acquire(context.Context) error {
	if tx.closed || tx.conn == nil {
		return pgx.ErrTxClosed
	}
	if tx.failedFirst {
		return errFirstStatementFailed
	}
	return nil
}

// begin sends BEGIN and set_config on their own, if not sent yet.
func (tx *lazyTx) begin(ctx context.Context) error {
	if err := tx.acquire(ctx); err != nil {
		return err
	}
	if tx.begun {
		return nil
	}
	tx.begun = true
	if _, err := tx.conn.Exec(ctx, beginQuery(tx.id, tx.options)); err != nil {
		tx.end()
		return err
	}
	return nil
}

// firstBatch queues BEGIN and set_config ahead of sql, for the first
// statement; it reports false once the transaction has begun.
func (tx *lazyTx) firstBatch(ctx context.Context, sql string, args []any) (pgx.BatchResults, bool, error) {
	if err := tx.acquire(ctx); err != nil {
		return nil, false, err
	}
	if tx.begun {
		return nil, false, nil
	}
	tx.begun = true
	batch := &pgx.Batch{}
	batch.Queue(beginStatement(tx.options))
	batch.Queue(setConfigSQL, Setting, tx.id.String())
	batch.Queue(sql, args...)
	return tx.conn.SendBatch(ctx, batch), true, nil
}

// skipPrologue reads the results of BEGIN and set_config.
func skipPrologue(results pgx.BatchResults) error {
	for range 2 {
		if _, err := results.Exec(); err != nil {
			return err
		}
	}
	return nil
}

func (tx *lazyTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if len(args) == 0 {
		// Perhaps several statements: the simple protocol, after BEGIN.
		if err := tx.begin(ctx); err != nil {
			return pgconn.CommandTag{}, err
		}
		return tx.conn.Exec(ctx, sql)
	}
	results, first, err := tx.firstBatch(ctx, sql, args)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	if !first {
		return tx.conn.Exec(ctx, sql, args...)
	}
	if err := skipPrologue(results); err != nil {
		_ = results.Close()
		tx.failedFirst = true
		return pgconn.CommandTag{}, err
	}
	tag, err := results.Exec()
	closeErr := results.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		tx.failedFirst = true
		return pgconn.CommandTag{}, err
	}
	return tag, nil
}

func (tx *lazyTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	results, first, err := tx.firstBatch(ctx, sql, args)
	if err != nil {
		return nil, err
	}
	if !first {
		return tx.conn.Query(ctx, sql, args...)
	}
	if err := skipPrologue(results); err != nil {
		_ = results.Close()
		tx.failedFirst = true
		return nil, err
	}
	rows, err := results.Query()
	if err != nil {
		rows.Close()
		_ = results.Close()
		tx.failedFirst = true
		return nil, err
	}
	return &batchRows{Rows: rows, results: results, failed: &tx.failedFirst}, nil
}

func (tx *lazyTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	results, first, err := tx.firstBatch(ctx, sql, args)
	if err != nil {
		return errRow{err: err}
	}
	if !first {
		return tx.conn.QueryRow(ctx, sql, args...)
	}
	return &prologueRow{results: results, tx: tx}
}

// prologueRow scans the single row of a first statement's batch.
type prologueRow struct {
	results pgx.BatchResults
	tx      *lazyTx
}

func (r *prologueRow) Scan(dest ...any) error {
	if err := skipPrologue(r.results); err != nil {
		_ = r.results.Close()
		r.tx.failedFirst = true
		return err
	}
	scanErr := r.results.QueryRow().Scan(dest...)
	closeErr := r.results.Close()
	if scanErr != nil {
		// No row is a result, not a failed statement.
		if !errors.Is(scanErr, pgx.ErrNoRows) {
			r.tx.failedFirst = true
		}
		return scanErr
	}
	if closeErr != nil {
		r.tx.failedFirst = true
	}
	return closeErr
}

func (tx *lazyTx) SendBatch(ctx context.Context, batch *pgx.Batch) pgx.BatchResults {
	if err := tx.begin(ctx); err != nil {
		return errBatchResults{err: err}
	}
	return tx.conn.SendBatch(ctx, batch)
}

func (tx *lazyTx) CopyFrom(ctx context.Context, table pgx.Identifier, columns []string, source pgx.CopyFromSource) (int64, error) {
	if err := tx.begin(ctx); err != nil {
		return 0, err
	}
	return tx.conn.CopyFrom(ctx, table, columns, source)
}

func (tx *lazyTx) Prepare(ctx context.Context, name, sql string) (*pgconn.StatementDescription, error) {
	if err := tx.begin(ctx); err != nil {
		return nil, err
	}
	return tx.conn.Conn().Prepare(ctx, name, sql)
}

// LargeObjects is not supported: the Node stores no large objects, and pgx
// builds them only over its own transaction type. The zero value it returns
// fails on use.
func (tx *lazyTx) LargeObjects() pgx.LargeObjects { return pgx.LargeObjects{} }

// Conn begins the transaction (with BeginTx's context, uncancelled: the
// interface takes none) and returns its connection, for COPY.
func (tx *lazyTx) Conn() *pgx.Conn {
	if err := tx.begin(tx.background); err != nil || tx.conn == nil {
		return nil
	}
	return tx.conn.Conn()
}

// Begin starts a savepoint, after BEGIN.
func (tx *lazyTx) Begin(ctx context.Context) (pgx.Tx, error) {
	if err := tx.begin(ctx); err != nil {
		return nil, err
	}
	if tx.failedFirst {
		return nil, errFirstStatementFailed
	}
	tx.savepoints++
	savepoint := &savepointTx{parent: tx, name: fmt.Sprintf("sp_%d", tx.savepoints)}
	if _, err := tx.conn.Exec(ctx, "SAVEPOINT "+savepoint.name); err != nil {
		return nil, err
	}
	return savepoint, nil
}

func (tx *lazyTx) Commit(ctx context.Context) error {
	if tx.closed {
		return pgx.ErrTxClosed
	}
	if !tx.begun {
		tx.end()
		return nil
	}
	if tx.failedFirst {
		_, err := tx.conn.Exec(ctx, "ROLLBACK")
		tx.end()
		if err != nil {
			return err
		}
		return pgx.ErrTxCommitRollback
	}
	commit := tx.options.CommitQuery
	if commit == "" {
		commit = "COMMIT"
	}
	tag, err := tx.conn.Exec(ctx, commit)
	tx.end()
	if err != nil {
		return err
	}
	if strings.EqualFold(tag.String(), "ROLLBACK") {
		return pgx.ErrTxCommitRollback
	}
	return nil
}

func (tx *lazyTx) Rollback(ctx context.Context) error {
	if tx.closed {
		return pgx.ErrTxClosed
	}
	if !tx.begun {
		tx.end()
		return nil
	}
	_, err := tx.conn.Exec(ctx, "ROLLBACK")
	tx.end()
	return err
}

// end releases the connection; the pool destroys one left in a transaction.
func (tx *lazyTx) end() {
	tx.closed = true
	if tx.conn != nil {
		tx.conn.Release()
		tx.conn = nil
	}
}

// savepointTx is a nested transaction: a savepoint of its lazyTx.
type savepointTx struct {
	parent *lazyTx
	name   string
	closed bool
}

var _ pgx.Tx = (*savepointTx)(nil)

func (s *savepointTx) usable() error {
	if s.closed || s.parent.closed {
		return pgx.ErrTxClosed
	}
	return nil
}

func (s *savepointTx) Begin(ctx context.Context) (pgx.Tx, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}
	return s.parent.Begin(ctx)
}

func (s *savepointTx) Commit(ctx context.Context) error {
	if err := s.usable(); err != nil {
		return err
	}
	s.closed = true
	_, err := s.parent.conn.Exec(ctx, "RELEASE SAVEPOINT "+s.name)
	return err
}

func (s *savepointTx) Rollback(ctx context.Context) error {
	if err := s.usable(); err != nil {
		return err
	}
	s.closed = true
	_, err := s.parent.conn.Exec(ctx, "ROLLBACK TO SAVEPOINT "+s.name)
	return err
}

func (s *savepointTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := s.usable(); err != nil {
		return pgconn.CommandTag{}, err
	}
	return s.parent.Exec(ctx, sql, args...)
}

func (s *savepointTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}
	return s.parent.Query(ctx, sql, args...)
}

func (s *savepointTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := s.usable(); err != nil {
		return errRow{err: err}
	}
	return s.parent.QueryRow(ctx, sql, args...)
}

func (s *savepointTx) SendBatch(ctx context.Context, batch *pgx.Batch) pgx.BatchResults {
	if err := s.usable(); err != nil {
		return errBatchResults{err: err}
	}
	return s.parent.SendBatch(ctx, batch)
}

func (s *savepointTx) CopyFrom(ctx context.Context, table pgx.Identifier, columns []string, source pgx.CopyFromSource) (int64, error) {
	if err := s.usable(); err != nil {
		return 0, err
	}
	return s.parent.CopyFrom(ctx, table, columns, source)
}

func (s *savepointTx) Prepare(ctx context.Context, name, sql string) (*pgconn.StatementDescription, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}
	return s.parent.Prepare(ctx, name, sql)
}

func (s *savepointTx) LargeObjects() pgx.LargeObjects { return s.parent.LargeObjects() }

func (s *savepointTx) Conn() *pgx.Conn { return s.parent.Conn() }

// errBatchResults reports err for every result.
type errBatchResults struct{ err error }

func (r errBatchResults) Exec() (pgconn.CommandTag, error) { return pgconn.CommandTag{}, r.err }
func (r errBatchResults) Query() (pgx.Rows, error)         { return errRows{err: r.err}, r.err }
func (r errBatchResults) QueryRow() pgx.Row                { return errRow{err: r.err} }
func (r errBatchResults) Close() error                     { return r.err }

// errRows is the closed, failed rows of an errBatchResults. The embedded
// interface is nil: only the methods below may be called on failed rows.
type errRows struct {
	pgx.Rows
	err error
}

func (r errRows) Close()                                       {}
func (r errRows) Err() error                                   { return r.err }
func (r errRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r errRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r errRows) Next() bool                                   { return false }
func (r errRows) Scan(...any) error                            { return r.err }
func (r errRows) Values() ([]any, error)                       { return nil, r.err }
func (r errRows) RawValues() [][]byte                          { return nil }
func (r errRows) Conn() *pgx.Conn                              { return nil }
