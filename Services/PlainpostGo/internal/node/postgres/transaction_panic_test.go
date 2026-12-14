package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
)

type rollbackTx struct {
	pgx.Tx
	rolledBack int
}

func (tx *rollbackTx) Rollback(context.Context) error { tx.rolledBack++; return nil }

// A transaction body that panics rolls its transaction back before the panic goes on, so the
// worker that recovers it does not leak the pool connection (OPS-2). A body that returns
// leaves the transaction to its caller.
func TestTransactionBodyPanicRollsBack(t *testing.T) {
	tx := &rollbackTx{}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic did not go on")
			}
		}()
		_ = runTransactionBody(context.Background(), tx, nil, func(pgx.Tx, *unstartedHeadAttempt) error { panic("body bug") })
	}()
	if tx.rolledBack != 1 {
		t.Fatalf("rollbacks after a panic = %d, want 1", tx.rolledBack)
	}
	tx = &rollbackTx{}
	failed := errors.New("failed")
	if err := runTransactionBody(context.Background(), tx, nil, func(pgx.Tx, *unstartedHeadAttempt) error { return failed }); !errors.Is(err, failed) || tx.rolledBack != 0 {
		t.Fatalf("err=%v rollbacks=%d", err, tx.rolledBack)
	}
}
