package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
)

// The Node-start pass (provider.ProviderImport.EnsureIMAPJunkRole) on an existing
// generic account imported without a Junk role: it commits the stored import again
// with the catalog provider.IMAPImportCatalog builds from the provider's mailboxes.
// The account gains an active Junk role; a block rule's move waits while the new
// mailbox is unsynced and then resolves to it.
func TestLiveAnExistingGenericAccountGainsJunkAndABlockMoveResolvesIt(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.ReserveProviderImport(ctx, liveAccount, logical); err != nil {
		t.Fatal(err)
	}
	if state, _, err := repository.CommitProviderImport(ctx, liveGenericImportRecord(logical, "ada@example.test", 3)); err != nil || state != provider.ImportStateCreated {
		t.Fatalf("created state=%q err=%v", state, err)
	}
	arrival := testDelta(logical, 1, "message-blocked", "thread-blocked", "41", "blocked", 0)
	arrival.Provider = mail.ProviderMailbox{ID: "INBOX", Epoch: 1}
	arrival.Memberships[0].Provider = arrival.Provider
	arrival.ObservedUIDValidity, arrival.BaselineComplete = 7, true
	if err := repository.CommitProviderDelta(ctx, liveAccount, arrival); err != nil {
		t.Fatal(err)
	}
	insertRuleRows(t, repository, rules.ActionRow{Account: liveAccount, Logical: logical, MessageID: "message-blocked", Action: rules.ActionMoveToJunk, RuleIDs: []string{"block"}, State: rules.StatePending})
	if _, _, err := repository.RuleActionTarget(ctx, liveAccount, logical, "message-blocked", provider.SpecialUseJunk); !errors.Is(err, rules.ErrNoDestination) {
		t.Fatalf("before the pass: %v, want rules.ErrNoDestination", err)
	}

	stored, found, err := repository.LoadProviderImport(ctx, liveAccount, logical)
	if err != nil || !found {
		t.Fatalf("stored import = %v, %v", found, err)
	}
	discovered := provider.MailboxCatalog{Mailboxes: append(append([]provider.ProviderMailboxDescriptor(nil), stored.Catalog.Mailboxes...),
		provider.ProviderMailboxDescriptor{ID: "INBOX.Spam", DisplayName: "Spam", Selectable: true, SpecialUse: provider.SpecialUseNone})}
	selected, hasJunk, err := provider.IMAPImportCatalog(discovered, stored.Catalog.Mailboxes)
	if err != nil || !hasJunk {
		t.Fatalf("IMAPImportCatalog() hasJunk=%v err=%v", hasJunk, err)
	}
	upgrade := provider.ProviderImportRecord{Account: liveAccount, Logical: logical, ProviderIdentity: stored.ProviderIdentity, ProviderKind: stored.ProviderKind, Digest: stored.Digest, Session: stored.Session, Catalog: selected}
	if state, _, err := repository.CommitProviderImport(ctx, upgrade); err != nil || state != provider.ImportStateUnchanged {
		t.Fatalf("upgrade state=%q err=%v", state, err)
	}
	after, _, err := repository.LoadProviderImport(ctx, liveAccount, logical)
	if err != nil {
		t.Fatal(err)
	}
	roles := map[provider.SpecialUse]string{}
	for _, mailbox := range after.Catalog.Mailboxes {
		roles[mailbox.SpecialUse] = mailbox.ID
	}
	if roles[provider.SpecialUseJunk] != "INBOX.Spam" || roles[provider.SpecialUseArchive] != "Archive" || roles[provider.SpecialUseInbox] != "INBOX" {
		t.Fatalf("roles after the pass = %v", roles)
	}

	// The new Junk mailbox has not synced yet: the move waits instead of failing.
	if _, _, err := repository.RuleActionTarget(ctx, liveAccount, logical, "message-blocked", provider.SpecialUseJunk); !errors.Is(err, rules.ErrTargetNotReady) {
		t.Fatalf("unsynced Junk: %v, want rules.ErrTargetNotReady", err)
	}
	if _, err := repository.pool.Exec(ctx, `UPDATE node_provider_mailboxes SET observed_uid_validity=13 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='INBOX.Spam' AND active`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	ref, destination, err := repository.RuleActionTarget(ctx, liveAccount, logical, "message-blocked", provider.SpecialUseJunk)
	if err != nil || ref.RawID != "41" || ref.Mailbox.Provider.ID != "INBOX" || destination.Provider.ID != "INBOX.Spam" || destination.ExpectedUIDValidity != 13 {
		t.Fatalf("Junk move target = %#v, %#v, %v", ref, destination, err)
	}
}
