package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// A created Archive is offered only to generic IMAP accounts whose scope takes new folders,
// and once registered it is the archive destination rules and Done resolve (after its sync).
func TestLiveArchiveFolderIsCreatableOnlyForGenericAndRegistersTheRole(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_logical_mailboxes(account_id,id,authority_epoch) VALUES($1,$2,1) ON CONFLICT DO NOTHING`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []struct {
		name, kind string
		profile    any
		want       bool
	}{
		{"gmail", "gmail", nil, false},
		{"generic without a list", "generic", `{"IMAP":{"Host":"imap.example.test"}}`, true},
		{"generic with a list", "generic", `{"SyncMailboxIDs":["INBOX","Sent"]}`, false},
	} {
		if _, err := repository.pool.Exec(ctx, `DELETE FROM node_provider_session_configs WHERE account_id=$1`, liveAccount.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,generic_profile,enabled)
			VALUES($1,$2,$3,'ada','ada',$4::jsonb,true)`, liveAccount.String(), logical.Bytes(), scope.kind, scope.profile); err != nil {
			t.Fatalf("%s: %v", scope.name, err)
		}
		if got, err := repository.ArchiveFolderCreatable(ctx, liveAccount, logical); err != nil || got != scope.want {
			t.Fatalf("%s = %t, %v; want %t", scope.name, got, err, scope.want)
		}
	}

	if registered, err := repository.ArchiveMailboxRegistered(ctx, liveAccount, logical); err != nil || registered {
		t.Fatalf("before registration = %t, %v", registered, err)
	}
	if err := repository.RegisterArchiveMailbox(ctx, liveAccount, logical, "Archive"); err != nil {
		t.Fatalf("RegisterArchiveMailbox() = %v", err)
	}
	if registered, err := repository.ArchiveMailboxRegistered(ctx, liveAccount, logical); err != nil || !registered {
		t.Fatalf("after registration = %t, %v", registered, err)
	}
	if err := repository.RegisterArchiveMailbox(ctx, liveAccount, logical, "Archive"); err != nil {
		t.Fatalf("repeated RegisterArchiveMailbox() = %v", err)
	}
	if _, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseArchive); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("before its sync = %v, want not found", err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET observed_uid_validity=17 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='Archive'", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	destination, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseArchive)
	if err != nil || destination.Provider.ID != "Archive" || destination.Provider.Epoch != 1 || destination.ExpectedUIDValidity != 17 {
		t.Fatalf("after its sync = %#v, %v", destination, err)
	}
	if err := repository.RegisterArchiveMailbox(ctx, liveAccount, logical, "INBOX.Archive"); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("a second archive mailbox = %v, want conflict", err)
	}
}
