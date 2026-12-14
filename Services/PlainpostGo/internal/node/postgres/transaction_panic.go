package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// runTransactionBody runs f on tx. When f panics, tx is rolled back before the
// panic goes on, so a worker that recovers it (internal/node/safego, OPS-2)
// does not leak the transaction's pool connection. The panic is not recovered
// here: its stack still shows its site to whoever recovers it.
func runTransactionBody(ctx context.Context, tx pgx.Tx, heads *unstartedHeadAttempt, f func(pgx.Tx, *unstartedHeadAttempt) error) error {
	returned := false
	defer func() {
		if !returned {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()
	err := f(tx, heads)
	returned = true
	return err
}
