package calendarsqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// querier is *sql.DB or *sql.Tx.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// errReadOnly: a reader's store refuses every write.
var errReadOnly = errors.New("calendar store: the reader's store is read-only")

// update runs fn in the writer's transaction.
func (d *DB) update(ctx context.Context, fn func(*sql.Tx) error) error {
	_, err := d.updateCounted(ctx, fn)
	return err
}

// updateUncounted is update for a write the memo keeps itself (an extending publication): the write count it returns
// is the count once it finished, not moved by it.
func (d *DB) updateUncounted(ctx context.Context, fn func(*sql.Tx) error) (uint64, error) {
	if d.role != store.Writer {
		return 0, errReadOnly
	}
	err := withTx(ctx, d.db, fn)
	return d.published.writes.Load(), err
}

// updateCounted is update, and the store's write count once it finished (publishedMemo).
func (d *DB) updateCounted(ctx context.Context, fn func(*sql.Tx) error) (uint64, error) {
	if d.role != store.Writer {
		return 0, errReadOnly
	}
	err := withTx(ctx, d.db, fn)
	return d.published.writes.Add(1), err
}

// placeholders is "?,?,…" for n arguments (n ≥ 1).
func placeholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func stringArgs[T ~string](values []T) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = string(v)
	}
	return out
}

// nanos is a time as stored (Unix nanoseconds).
func nanos(t time.Time) int64 { return t.UnixNano() }

// fromNanos reads nanos's value, in UTC.
func fromNanos(n int64) time.Time { return time.Unix(0, n).UTC() }

// nonNilBytes stores an absent payload as an empty blob, as the Node's NOT NULL bytea.
func nonNilBytes(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// rowsAffected is result's count (an error counts as none).
func rowsAffected(result sql.Result) int64 {
	n, err := result.RowsAffected()
	if err != nil {
		return 0
	}
	return n
}

// chunks splits ids into slices of at most n.
func chunks(ids []string, n int) [][]string {
	var out [][]string
	for len(ids) > n {
		out = append(out, ids[:n])
		ids = ids[n:]
	}
	if len(ids) > 0 {
		out = append(out, ids)
	}
	return out
}

func containsAny(s string, parts ...string) bool {
	for _, p := range parts {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}
