package postgres

import "testing"

func TestTask6MigrationAuthorityAdvancesAfterInterveningAcceptedMigration(t *testing.T) {
	entries := []nodeMigration{{version: 1}, {version: 2}, {version: 3}, {version: 4}, {version: 5}, {version: 6}, {version: 7}, {version: 8}, {version: 9}, {version: 10}, {version: 11}}
	if got, err := nextContiguousMigrationVersion(entries); err != nil || got != 12 {
		t.Fatalf("next version = %d, %v; want 12 after intervening accepted migration", got, err)
	}
}
