package postgres

import (
	"context"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The catalog names what it does not describe (SW-3). A provider account removed from the Node leaves its logical
// mailbox behind as removed, for removedMailboxRetention and until it is added again; a logical mailbox whose
// configuration is switched off is held, not removed. A device lets go of its copy only for the first.
func TestLiveTheCatalogNamesRemovedAndUnconfiguredAccounts(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	secrets := liveSecretStore(t, repository)
	seedLiveImportedGmail(t, repository, secrets, liveAccount, logical, "ada@example.test")
	names := func() MailAccountNames {
		t.Helper()
		read, err := repository.LoadMailAccountNames(ctx, liveAccount)
		if err != nil {
			t.Fatal(err)
		}
		return read
	}
	if read := names(); slices.Contains(read.Unconfigured, logical) || len(read.Removed) != 0 {
		t.Fatalf("a configured account is named: %+v", read)
	}

	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_session_configs SET enabled=false WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if read := names(); !slices.Contains(read.Unconfigured, logical) || len(read.Removed) != 0 {
		t.Fatalf("a switched-off account is held, not removed: %+v", read)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_session_configs SET enabled=true WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}

	if removed, err := repository.RemoveProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	if read := names(); !slices.Equal(read.Removed, []identity.LogicalMailboxID{logical}) || slices.Contains(read.Unconfigured, logical) {
		t.Fatalf("a removed account is named as removed: %+v", read)
	}

	// Past the retention the catalog forgets it; the next removal clears the row.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_removed_logical_mailboxes SET removed_at=clock_timestamp()-$2::interval WHERE account_id=$1", liveAccount.String(), (removedMailboxRetention + removedMailboxRetention/180).String()); err != nil {
		t.Fatal(err)
	}
	if read := names(); len(read.Removed) != 0 {
		t.Fatalf("an old removal is still named: %+v", read)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_removed_logical_mailboxes SET removed_at=clock_timestamp() WHERE account_id=$1", liveAccount.String()); err != nil {
		t.Fatal(err)
	}

	// Added again under the same logical mailbox: it is held, so it is not removed.
	seedLiveImportedGmail(t, repository, secrets, liveAccount, logical, "ada@example.test")
	if read := names(); len(read.Removed) != 0 {
		t.Fatalf("an account added again is still named as removed: %+v", read)
	}
}
