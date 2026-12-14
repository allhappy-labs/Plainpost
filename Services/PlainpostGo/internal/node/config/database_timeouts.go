package config

import (
	"fmt"
	"os"
	"time"
)

// DatabaseTimeouts are the PostgreSQL session timeouts every connection pool
// the process opens starts its connections with, and the lock wait each
// migration is allowed. A zero duration turns that timeout off.
//
// They bound what nothing else does: a statement that runs away, a lock wait
// queued behind a long transaction (a migration's ACCESS EXCLUSIVE lock
// queues every later statement on its table), and a transaction left idle
// by a stalled goroutine, which holds its connection, its locks and the
// cell's xmin horizon. The tenant archive, account erase and tenant delete
// lift the statement and idle timeouts for their own transactions, and
// Migrate lifts the statement timeout and applies MigrationLock instead of
// Lock.
//
// They are set on the pool, never through the database URL: the production
// URL validator accepts no query parameters beyond TLS.
type DatabaseTimeouts struct {
	// Statement is statement_timeout (PLAINPOST_NODE_DATABASE_STATEMENT_TIMEOUT).
	Statement time.Duration
	// Lock is lock_timeout (PLAINPOST_NODE_DATABASE_LOCK_TIMEOUT).
	Lock time.Duration
	// IdleInTransaction is idle_in_transaction_session_timeout
	// (PLAINPOST_NODE_DATABASE_IDLE_IN_TRANSACTION_TIMEOUT).
	IdleInTransaction time.Duration
	// MigrationLock is the lock_timeout of each migration's transaction
	// (PLAINPOST_NODE_MIGRATION_LOCK_TIMEOUT). A migration that times out
	// waiting is rolled back and retried a bounded number of times.
	MigrationLock time.Duration
}

// The defaults and bounds of DatabaseTimeouts.
const (
	DefaultDatabaseStatementTimeout         = 60 * time.Second
	DefaultDatabaseLockTimeout              = 10 * time.Second
	DefaultDatabaseIdleInTransactionTimeout = 60 * time.Second
	DefaultMigrationLockTimeout             = 5 * time.Second
	// MaxDatabaseTimeout bounds every DatabaseTimeouts setting.
	MaxDatabaseTimeout = time.Hour
)

// DefaultDatabaseTimeouts is DatabaseTimeouts with no setting in the
// environment.
func DefaultDatabaseTimeouts() DatabaseTimeouts {
	return DatabaseTimeouts{
		Statement:         DefaultDatabaseStatementTimeout,
		Lock:              DefaultDatabaseLockTimeout,
		IdleInTransaction: DefaultDatabaseIdleInTransactionTimeout,
		MigrationLock:     DefaultMigrationLockTimeout,
	}
}

// loadDatabaseTimeouts reads the DatabaseTimeouts settings: each a Go
// duration of whole milliseconds from 0 (off) to MaxDatabaseTimeout, for
// example "30s" or "1500ms".
func loadDatabaseTimeouts() (DatabaseTimeouts, error) {
	timeouts := DefaultDatabaseTimeouts()
	for _, setting := range []struct {
		name   string
		target *time.Duration
	}{
		{"PLAINPOST_NODE_DATABASE_STATEMENT_TIMEOUT", &timeouts.Statement},
		{"PLAINPOST_NODE_DATABASE_LOCK_TIMEOUT", &timeouts.Lock},
		{"PLAINPOST_NODE_DATABASE_IDLE_IN_TRANSACTION_TIMEOUT", &timeouts.IdleInTransaction},
		{"PLAINPOST_NODE_MIGRATION_LOCK_TIMEOUT", &timeouts.MigrationLock},
	} {
		value := os.Getenv(setting.name)
		if value == "" {
			continue
		}
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed < 0 || parsed > MaxDatabaseTimeout || parsed%time.Millisecond != 0 {
			return DatabaseTimeouts{}, fmt.Errorf("%s must be a duration of whole milliseconds from 0 (off) to %s, like 30s", setting.name, MaxDatabaseTimeout)
		}
		*setting.target = parsed
	}
	return timeouts, nil
}
