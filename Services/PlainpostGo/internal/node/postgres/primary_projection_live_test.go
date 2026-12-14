package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestMailModeLiveLegacyRoutesProjectPrimaryWhileNewRoutesSeeEveryAccount(t *testing.T) {
	repository, primary := liveRepository(t)
	secondary := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	ctx := context.Background()
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, primary, "ada@example.test", provider.GoogleOAuthClientWeb)
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, secondary, "grace@example.test", provider.GoogleOAuthClientDesktop)
	seedLiveProjectedMessageRaw(t, repository, liveAccount, primary, "1789")
	seedLiveProjectedMessageRaw(t, repository, liveAccount, secondary, "1789") // same Gmail X-GM-MSGID in both accounts

	rows, err := repository.LoadMailAccounts(ctx, liveAccount)
	if err != nil || len(rows) != 2 || !rows[0].Primary || rows[1].Primary {
		t.Fatalf("accounts=%+v err=%v", rows, err)
	}
	legacy, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 50, LogicalMailboxes: []identity.LogicalMailboxID{primary}})
	if err != nil || len(legacy.Messages) != 1 || legacy.Messages[0].Message.ID != "1789" {
		t.Fatalf("legacy=%+v err=%v", legacy.Messages, err)
	}
	all, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 50})
	if err != nil || len(all.Messages) != 2 {
		t.Fatalf("all=%d err=%v", len(all.Messages), err)
	}
}

// seedLiveGmailLogicalMailbox commits one Gmail provider account: logical
// mailbox, identity row, inbox role and the enabled session configuration,
// whose commit makes the first configured account primary.
func seedLiveGmailLogicalMailbox(t *testing.T, repository *Repository, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string, client provider.GoogleOAuthClientKind) {
	t.Helper()
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, account, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, account, logical, "INBOX", 1, provider.SpecialUseInbox); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_google_provider_identities(account_id,provider_identity_normalized) VALUES($1,$2)", account.String(), providerIdentity); err != nil {
		t.Fatal(err)
	}
	// The configuration commits with the same primary and identifier-namespace
	// bookkeeping as every production configuration writer.
	if err := repository.transact(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,enabled,oauth_client) VALUES($1,$2,'gmail',$3,$3,true,$4)", account.String(), logical.Bytes(), providerIdentity, string(client)); err != nil {
			return err
		}
		return claimConfiguredLogicalMailbox(ctx, tx, account, logical, true)
	}); err != nil {
		t.Fatal(err)
	}
}

// seedLiveProjectedMessageRaw commits one baseline-complete projection page
// whose Gmail X-GM-MSGID/X-GM-THRID pass through mail.ScopedProviderIdentity
// exactly like sync/runtime.go does for a provider page.
func seedLiveProjectedMessageRaw(t *testing.T, repository *Repository, account identity.AccountID, logical identity.LogicalMailboxID, rawID string) mail.MessageID {
	t.Helper()
	ctx := context.Background()
	var raw bool
	if err := repository.pool.QueryRow(ctx, "SELECT raw_provider_ids FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2", account.String(), logical.Bytes()).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := repository.LoadMailboxCheckpoint(ctx, account, logical, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	id := mail.ScopedProviderIdentity(logical, raw, rawID)
	delta := testDelta(logical, 1, id, mail.ScopedProviderIdentity(logical, raw, rawID+"0"), rawID, "seed "+rawID, checkpoint.Revision)
	delta.Provider.ID, delta.Memberships[0].Provider.ID = "INBOX", "INBOX"
	delta.ExpectedCursor = checkpoint.Cursor
	delta.Cursor = checkpoint.Cursor + "+" + rawID
	delta.BaselineComplete, delta.ObservedUIDValidity = true, 7
	delta.Messages[0].ReceivedAt = time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	delta.Memberships[0].ProviderStableID, delta.Memberships[0].ProviderThreadID = rawID, rawID+"0"
	if _, err := repository.CommitProjectionDelta(ctx, account, delta); err != nil {
		t.Fatal(err)
	}
	return mail.MessageID(id)
}
