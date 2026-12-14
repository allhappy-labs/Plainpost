package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

func TestTransientAndDataErrorClasses(t *testing.T) {
	for _, test := range []struct {
		name      string
		err       error
		transient bool
		data      bool
	}{
		{"serialization", &pgconn.PgError{Code: "40001"}, true, false},
		{"deadlock", &pgconn.PgError{Code: "40P01"}, true, false},
		{"connection failure", &pgconn.PgError{Code: "08006"}, true, false},
		{"admin shutdown", &pgconn.PgError{Code: "57P01"}, true, false},
		{"cannot connect now", &pgconn.PgError{Code: "57P03"}, true, false},
		{"too many connections", &pgconn.PgError{Code: "53300"}, true, false},
		{"statement timeout", &pgconn.PgError{Code: "57014"}, true, false},
		{"dropped socket", fmt.Errorf("commit: %w", io.ErrUnexpectedEOF), true, false},
		{"deadline", context.DeadlineExceeded, true, false},
		{"check violation", &pgconn.PgError{Code: "23514"}, false, true},
		{"value too long", &pgconn.PgError{Code: "22001"}, false, true},
		{"normalized conflict", fmt.Errorf("commit: %w", mail.ErrConflict), false, true},
		{"revision mismatch", mail.ErrRevisionMismatch, false, false},
		{"unique violation", &pgconn.PgError{Code: "23505"}, false, false},
		{"other", errors.New("boom"), false, false},
		{"key provider unavailable", fmt.Errorf("seal body: %w", tenantkeys.ErrUnavailable), true, false},
		{"key destroyed", fmt.Errorf("open body: %w", tenantkeys.ErrDestroyed), false, false},
		{"wrapped key corrupt", fmt.Errorf("open body: %w", tenantkeys.ErrCorrupt), false, false},
		{"sealed value corrupt", fmt.Errorf("open body: %w", contentseal.ErrCorrupt), false, false},
	} {
		if got := IsTransientError(test.err); got != test.transient {
			t.Errorf("%s: IsTransientError = %t, want %t", test.name, got, test.transient)
		}
		if got := IsDataError(test.err); got != test.data {
			t.Errorf("%s: IsDataError = %t, want %t", test.name, got, test.data)
		}
	}
}
