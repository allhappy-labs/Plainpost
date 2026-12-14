package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// liveMailboxSyncFixture creates two mail accounts: the first with an
// authentication-blocked INBOX, a retrying Archive and a current Sent; the
// second with one mailbox still in its first sync.
func liveMailboxSyncFixture(t *testing.T) (*Repository, identity.LogicalMailboxID, identity.LogicalMailboxID) {
	t.Helper()
	repo, _ := liveSchema(t)
	ctx := context.Background()
	if err := repo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	first := logicalMailboxID(t, []byte("first-mail-account-0123456789012"))
	second := logicalMailboxID(t, []byte("second-mail-account-012345678901"))
	for _, mailbox := range []struct {
		logical identity.LogicalMailboxID
		name    string
	}{{first, "INBOX"}, {first, "Archive"}, {first, "Sent"}, {second, "INBOX"}} {
		if err := repo.EnsureProviderMailbox(ctx, liveAccount, mailbox.logical, mailbox.name, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.EnsureProviderMailboxRole(ctx, liveAccount, first, "Sent", 1, provider.SpecialUseSent); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := repo.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE node_provider_mailboxes SET cursor='c',projection_revision=1,baseline_state='complete' WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), first.Bytes())
	exec("UPDATE node_provider_mailboxes SET failure_count=3,blocked_error_tag='authentication',last_error_tag='authentication' WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='INBOX'", liveAccount.String(), first.Bytes())
	exec("UPDATE node_provider_mailboxes SET failure_count=2,next_attempt_at=now()+interval '5 minutes',last_error_tag='resource_limit' WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='Archive'", liveAccount.String(), first.Bytes())
	return repo, first, second
}

func TestLiveMailboxSyncSummaryCountsStatesAndTagsOnly(t *testing.T) {
	repo, _, _ := liveMailboxSyncFixture(t)
	summary, err := repo.MailboxSyncSummary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.Total != 4 || summary.BaselineIncomplete != 1 {
		t.Fatalf("summary = %+v, want 4 mailboxes with 1 incomplete baseline", summary)
	}
	if len(summary.Blocked) != 1 || summary.Blocked["authentication"] != 1 {
		t.Fatalf("blocked = %v, want one authentication block", summary.Blocked)
	}
	if len(summary.Retrying) != 1 || summary.Retrying["resource_limit"] != 1 {
		t.Fatalf("retrying = %v, want one resource_limit retry", summary.Retrying)
	}
}

func TestLiveMailboxSyncStatusNamesNoMailbox(t *testing.T) {
	repo, first, second := liveMailboxSyncFixture(t)
	rows, err := repo.MailboxSyncStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("status rows = %d, want 4", len(rows))
	}
	handles := map[string]bool{}
	var blocked, retrying, sent, firstSync int
	for _, row := range rows {
		if row.Handle == "" || handles[row.Handle] || strings.Contains(row.Handle, "INBOX") {
			t.Fatalf("row handle %q is not an opaque unique handle", row.Handle)
		}
		handles[row.Handle] = true
		switch {
		case row.MailAccount == first && row.BlockedErrorTag == "authentication" && row.FailureCount == 3:
			blocked++
		case row.MailAccount == first && row.BlockedErrorTag == "" && row.LastErrorTag == "resource_limit" && row.FailureCount == 2 && row.NextAttemptAt != nil:
			retrying++
		case row.MailAccount == first && row.Role == string(provider.SpecialUseSent) && row.BaselineComplete:
			sent++
		case row.MailAccount == second && !row.BaselineComplete:
			firstSync++
		}
	}
	if blocked != 1 || retrying != 1 || sent != 1 || firstSync != 1 {
		t.Fatalf("status rows = %+v, want one of each state", rows)
	}
}

func TestLiveUnblockMailboxClearsOneMailboxByHandle(t *testing.T) {
	repo, first, _ := liveMailboxSyncFixture(t)
	ctx := context.Background()
	rows, err := repo.MailboxSyncStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var handle string
	for _, row := range rows {
		if row.BlockedErrorTag != "" {
			handle = row.Handle
		}
	}
	changed, err := repo.UnblockMailbox(ctx, handle)
	if err != nil || changed != 1 {
		t.Fatalf("UnblockMailbox = %d, %v; want one row", changed, err)
	}
	state, err := repo.LoadProviderSyncState(ctx, liveAccount, first, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if state.BlockedErrorTag != "" || state.FailureCount != 0 || state.NextAttemptAt != nil {
		t.Fatalf("unblocked mailbox = %+v, want block, failure count and next attempt cleared", state)
	}
	archive, err := repo.LoadProviderSyncState(ctx, liveAccount, first, "Archive")
	if err != nil {
		t.Fatal(err)
	}
	if archive.FailureCount != 2 {
		t.Fatalf("other mailbox = %+v, want it untouched", archive)
	}
	if changed, err := repo.UnblockMailbox(ctx, handle); err != nil || changed != 0 {
		t.Fatalf("repeated UnblockMailbox = %d, %v; want no change", changed, err)
	}
	if _, err := repo.UnblockMailbox(ctx, "no-such-handle"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("unknown handle = %v, want not found", err)
	}
}

func TestLiveUnblockMailAccountClearsEveryMailboxOfThatAccount(t *testing.T) {
	repo, first, second := liveMailboxSyncFixture(t)
	ctx := context.Background()
	if _, err := repo.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET failure_count=1,next_attempt_at=now()+interval '1 minute' WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), second.Bytes()); err != nil {
		t.Fatal(err)
	}
	changed, err := repo.UnblockMailAccount(ctx, first)
	if err != nil || changed != 2 {
		t.Fatalf("UnblockMailAccount = %d, %v; want the blocked and the retrying mailbox", changed, err)
	}
	summary, err := repo.MailboxSyncSummary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.Blocked) != 0 || summary.Retrying["unknown"] != 1 || len(summary.Retrying) != 1 {
		t.Fatalf("summary after unblocking the first account = %+v, want only the second account retrying", summary)
	}
	if _, err := repo.UnblockMailAccount(ctx, logicalMailboxID(t, []byte("missing-mail-account-01234567890"))); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("unknown mail account = %v, want not found", err)
	}
}
