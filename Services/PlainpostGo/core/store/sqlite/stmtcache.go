package sqlite

import (
	"context"
	"database/sql"
)

// stmtTx is a write transaction that prepares each distinct statement once: a sync page runs the same dozen
// statements for each of its messages. Its context has no cancellation (context.WithoutCancel): the driver
// would watch a cancellable one on a goroutine per statement, and a page commits or rolls back as a whole
// anyway; callers check the caller's context between messages.
type stmtTx struct {
	ctx   context.Context
	tx    *sql.Tx
	stmts map[string]*sql.Stmt
}

func newStmtTx(ctx context.Context, tx *sql.Tx) *stmtTx {
	return &stmtTx{ctx: context.WithoutCancel(ctx), tx: tx, stmts: map[string]*sql.Stmt{}}
}

func (s *stmtTx) stmt(query string) (*sql.Stmt, error) {
	if stmt := s.stmts[query]; stmt != nil {
		return stmt, nil
	}
	stmt, err := s.tx.PrepareContext(s.ctx, query)
	if err != nil {
		return nil, err
	}
	s.stmts[query] = stmt
	return stmt, nil
}

func (s *stmtTx) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	stmt, err := s.stmt(query)
	if err != nil {
		return nil, err
	}
	return stmt.ExecContext(s.ctx, args...)
}

func (s *stmtTx) QueryContext(_ context.Context, query string, args ...any) (*sql.Rows, error) {
	stmt, err := s.stmt(query)
	if err != nil {
		return nil, err
	}
	return stmt.QueryContext(s.ctx, args...)
}

// QueryRowContext returns an error row through a failed prepare's statement-less path.
func (s *stmtTx) QueryRowContext(_ context.Context, query string, args ...any) *sql.Row {
	stmt, err := s.stmt(query)
	if err != nil {
		return s.tx.QueryRowContext(s.ctx, query, args...)
	}
	return stmt.QueryRowContext(s.ctx, args...)
}

// sqlTx is what the sync's writers need of a transaction: a *sql.Tx or a stmtTx.
type sqlTx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}
