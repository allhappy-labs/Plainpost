package config

import (
	"testing"
	"time"
)

func TestLoadDatabaseTimeouts(t *testing.T) {
	validEnvironment(t)
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.DatabaseTimeouts != DefaultDatabaseTimeouts() || got.DatabaseTimeouts.Statement == 0 || got.DatabaseTimeouts.Lock == 0 || got.DatabaseTimeouts.IdleInTransaction == 0 || got.DatabaseTimeouts.MigrationLock == 0 {
		t.Fatalf("default timeouts = %+v", got.DatabaseTimeouts)
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_DATABASE_STATEMENT_TIMEOUT", "2m")
	t.Setenv("PLAINPOST_NODE_DATABASE_LOCK_TIMEOUT", "1500ms")
	t.Setenv("PLAINPOST_NODE_DATABASE_IDLE_IN_TRANSACTION_TIMEOUT", "0")
	t.Setenv("PLAINPOST_NODE_MIGRATION_LOCK_TIMEOUT", "1h")
	want := DatabaseTimeouts{Statement: 2 * time.Minute, Lock: 1500 * time.Millisecond, IdleInTransaction: 0, MigrationLock: time.Hour}
	if got, err := Load(); err != nil || got.DatabaseTimeouts != want {
		t.Fatalf("configured timeouts = %+v, %v; want %+v", got.DatabaseTimeouts, err, want)
	}

	for _, name := range []string{"PLAINPOST_NODE_DATABASE_STATEMENT_TIMEOUT", "PLAINPOST_NODE_DATABASE_LOCK_TIMEOUT", "PLAINPOST_NODE_DATABASE_IDLE_IN_TRANSACTION_TIMEOUT", "PLAINPOST_NODE_MIGRATION_LOCK_TIMEOUT"} {
		for _, value := range []string{"30", "-1s", "61m", "1.5ms", "1us", "ten", " 5s"} {
			validEnvironment(t)
			t.Setenv(name, value)
			if got, err := Load(); err == nil {
				t.Fatalf("%s=%q accepted as %+v", name, value, got.DatabaseTimeouts)
			}
		}
	}
}
