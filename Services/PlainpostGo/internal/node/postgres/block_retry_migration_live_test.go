package postgres

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
)

// Migration 0060 retries, once, every mailbox the earlier sync durably blocked
// with anything but authentication, such as the resource_limit a big
// mailbox's UID SEARCH raised. An authentication block stays (a credential
// replacement clears it), and a block recorded after the migration stays too:
// the migration never runs again, so it cannot loop.
func TestLiveBlockRetryMigrationRetriesEachNonAuthenticationBlockOnce(t *testing.T) {
	repo, _ := liveSchema(t)
	ctx := context.Background()
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version > 59 {
			break
		}
		if _, err = repo.pool.Exec(ctx, string(m.contents)); err != nil {
			t.Fatal(err)
		}
		if m.version == 1 {
			if err = ensureNodeLedgerColumns(ctx, repo.pool); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = repo.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES($1,$2,$3)", m.version, m.name, m.checksum[:]); err != nil {
			t.Fatal(err)
		}
	}
	if err = sealNodeLedgerColumns(ctx, repo.pool); err != nil {
		t.Fatal(err)
	}
	// Current write paths need tenant-leading conflict targets (0071).
	unshim := shimTenantConflictTargets(t, ctx, repo)
	if err = repo.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	for _, view := range []string{"[Gmail]/All Mail", "INBOX", "[Gmail]/Spam"} {
		if err = repo.EnsureProviderMailbox(ctx, liveAccount, logical, view, 1); err != nil {
			t.Fatal(err)
		}
	}
	// What the previous release wrote for a durable block, before the
	// last_error_tag column existed.
	legacyBlock := func(view, tag string) {
		t.Helper()
		if _, err := repo.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET failure_count=failure_count+1,next_attempt_at=NULL,blocked_error_tag=$3 WHERE account_id=$1 AND provider_mailbox_id=$2", liveAccount.String(), view, tag); err != nil {
			t.Fatal(err)
		}
	}
	block := func(view, tag string) {
		t.Helper()
		state, err := repo.LoadProviderSyncState(ctx, liveAccount, logical, view)
		if err != nil {
			t.Fatal(err)
		}
		if err = repo.RecordProviderFailure(ctx, liveAccount, logical, state, state.FailureCount+1, nil, vocabulary.ErrorTag(tag)); err != nil {
			t.Fatal(err)
		}
	}
	legacyBlock("[Gmail]/All Mail", "resource_limit")
	legacyBlock("INBOX", "authentication")
	legacyBlock("[Gmail]/Spam", "protocol")

	unshim()
	if err = repo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	retried, err := repo.LoadProviderSyncState(ctx, liveAccount, logical, "[Gmail]/All Mail")
	if err != nil {
		t.Fatal(err)
	}
	if retried.BlockedErrorTag != "" || retried.NextAttemptAt != nil || retried.FailureCount != 1 || liveLastErrorTag(t, repo, "[Gmail]/All Mail") != "resource_limit" {
		t.Fatalf("resource_limit mailbox after migration = %#v, want unblocked for one retry", retried)
	}
	protocol, err := repo.LoadProviderSyncState(ctx, liveAccount, logical, "[Gmail]/Spam")
	if err != nil {
		t.Fatal(err)
	}
	if protocol.BlockedErrorTag != "" || liveLastErrorTag(t, repo, "[Gmail]/Spam") != "protocol" {
		t.Fatalf("protocol mailbox after migration = %#v, want unblocked for one retry", protocol)
	}
	other, err := repo.LoadProviderSyncState(ctx, liveAccount, logical, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if other.BlockedErrorTag != "authentication" {
		t.Fatalf("authentication block after migration = %#v, want it kept", other)
	}

	block("[Gmail]/All Mail", "resource_limit")
	if err = repo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	reblocked, err := repo.LoadProviderSyncState(ctx, liveAccount, logical, "[Gmail]/All Mail")
	if err != nil {
		t.Fatal(err)
	}
	if reblocked.BlockedErrorTag != "resource_limit" || reblocked.FailureCount != 2 {
		t.Fatalf("resource_limit block recorded after the migration = %#v, want it kept", reblocked)
	}
}

func liveLastErrorTag(t *testing.T, repo *Repository, view string) string {
	t.Helper()
	var tag *string
	if err := repo.pool.QueryRow(context.Background(), "SELECT last_error_tag FROM node_provider_mailboxes WHERE account_id=$1 AND provider_mailbox_id=$2 AND active", liveAccount.String(), view).Scan(&tag); err != nil {
		t.Fatal(err)
	}
	if tag == nil {
		return ""
	}
	return *tag
}
