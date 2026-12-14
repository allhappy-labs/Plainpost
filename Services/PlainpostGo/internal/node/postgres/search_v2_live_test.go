package postgres

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func setObservedUIDValidity(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, validity uint32) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), "UPDATE node_provider_mailboxes SET observed_uid_validity=$3 WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes(), validity); err != nil {
		t.Fatal(err)
	}
}

func searchRef(logical identity.LogicalMailboxID, mailbox string, epoch uint64, validity uint32, raw string) provider.ProviderMessageRef {
	return provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: mailbox, Epoch: epoch}, ExpectedUIDValidity: validity}, RawID: raw}
}

func hitIDs(hits []ProviderHit) []string {
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, string(hit.MessageID))
	}
	slices.Sort(ids)
	return ids
}

// A provider ref names a projected message only through an active epoch's
// membership whose mailbox reported the same UIDVALIDITY; anything else (a
// changed UIDVALIDITY, another epoch or mail account, an unknown UID, a
// confirmed tombstone) surfaces nothing.
func TestLiveMessagesForProviderRefsMatchesOnlyKnownCurrentMessages(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	m1, m2 := newScopeMailbox(t, repository, 0x91), newScopeMailbox(t, repository, 0x92)
	m1.commit(t, repository, scopeMessage("a", "zebra"), scopeMessage("b", "zebra"), scopeMessage("gone", "zebra"))
	m2.commit(t, repository, scopeMessage("other", "zebra"))
	setObservedUIDValidity(t, repository, m1.logical, 7)
	setObservedUIDValidity(t, repository, m2.logical, 7)
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_tombstones(account_id,message_id,purge_at,retained_until,provider_confirmed,confirmed_at) VALUES($1,'gone',clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours',true,clock_timestamp())", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	refs := []provider.ProviderMessageRef{
		searchRef(m1.logical, "inbox", 1, 7, "raw-a"),
		searchRef(m1.logical, "inbox", 1, 7, "raw-a"),     // repeated
		searchRef(m1.logical, "inbox", 1, 8, "raw-b"),     // UIDVALIDITY changed
		searchRef(m1.logical, "inbox", 1, 0, "raw-b"),     // UIDVALIDITY unknown
		searchRef(m1.logical, "inbox", 2, 7, "raw-b"),     // another epoch
		searchRef(m1.logical, "archive", 1, 7, "raw-b"),   // another mailbox
		searchRef(m1.logical, "inbox", 1, 7, "raw-gone"),  // tombstoned
		searchRef(m1.logical, "inbox", 1, 7, "raw-none"),  // unknown to the projection
		searchRef(m1.logical, "inbox", 1, 7, "raw-other"), // m2's raw ID
		searchRef(m2.logical, "inbox", 1, 7, "raw-other"), // m2's ref, asked for m1
	}
	hits, err := repository.MessagesForProviderRefs(ctx, liveAccount, m1.logical, refs)
	if err != nil {
		t.Fatalf("MessagesForProviderRefs = %v", err)
	}
	if got := hitIDs(hits); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("hits = %v; want [a]", got)
	}
	if !hits[0].ReceivedAt.Equal(scopeMessage("a", "").ReceivedAt) {
		t.Fatalf("hit received at %s", hits[0].ReceivedAt)
	}
	// The other mail account answers for its own refs only.
	if hits, err = repository.MessagesForProviderRefs(ctx, liveAccount, m2.logical, refs); err != nil || !slices.Equal(hitIDs(hits), []string{"other"}) {
		t.Fatalf("m2 hits = %v, %v; want [other]", hitIDs(hits), err)
	}
	// An inactive epoch answers nothing.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET active=false WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), m2.logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if hits, err = repository.MessagesForProviderRefs(ctx, liveAccount, m2.logical, refs); err != nil || len(hits) != 0 {
		t.Fatalf("inactive epoch hits = %v, %v; want none", hitIDs(hits), err)
	}
	if hits, err = repository.MessagesForProviderRefs(ctx, liveAccount, m1.logical, nil); err != nil || len(hits) != 0 {
		t.Fatalf("no refs = %v, %v", hits, err)
	}
	if _, err := repository.MessagesForProviderRefs(ctx, liveAccount, m1.logical, make([]provider.ProviderMessageRef, maxProviderRefs+1)); err == nil {
		t.Fatal("too many refs accepted")
	}
	if _, err := repository.MessagesForProviderRefs(ctx, identity.AccountID{}, m1.logical, refs); err == nil {
		t.Fatal("zero account accepted")
	}
}

func TestLiveHasSearchWords(t *testing.T) {
	repository, _ := liveRepository(t)
	for query, want := range map[string]bool{"*": false, "!!": false, "-": false, "hello": true, "a-b": true, "Grüße": true, "foo\" OR ALL": true} {
		got, err := repository.HasSearchWords(context.Background(), query)
		if err != nil || got != want {
			t.Fatalf("HasSearchWords(%q) = %t, %v; want %t", query, got, err, want)
		}
	}
}

// The index match removes provider hits the server index already returned:
// a headers-only row matches its headers, never its body.
func TestLiveSearchIndexMatchesHonoursTheScope(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	m1 := newScopeMailbox(t, repository, 0x93)
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: true, Overrides: map[identity.LogicalMailboxID]SearchOverride{m1.logical: SearchOverrideOff}})
	m1.commit(t, repository, scopeMessage("headers-only", "zebra"))
	ids := []mail.MessageID{"headers-only", "unknown"}
	if got, err := repository.SearchIndexMatches(ctx, liveAccount, ids, "zebra"); err != nil || len(got) != 0 {
		t.Fatalf("body word matches = %v, %v; want none", got, err)
	}
	if got, err := repository.SearchIndexMatches(ctx, liveAccount, ids, "Quarterly"); err != nil || !slices.Equal(got, []mail.MessageID{"headers-only"}) {
		t.Fatalf("subject matches = %v, %v; want [headers-only]", got, err)
	}
}

// The searcher asks the provider for each active provider mailbox of the
// mail account, with its role and the UIDVALIDITY its epoch was synced at.
func TestLiveProviderSearchMailboxesListsActiveMailboxesWithRoles(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := logicalMailboxID(t, bytes.Repeat([]byte{0x94}, 32))
	for _, name := range []string{"INBOX", "[Gmail]/All Mail", "Old"} {
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, name, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, "[Gmail]/All Mail", 1, provider.SpecialUseAll); err != nil {
		t.Fatal(err)
	}
	setObservedUIDValidity(t, repository, logical, 9)
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET active=false WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='Old'", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	mailboxes, err := repository.ProviderSearchMailboxes(ctx, liveAccount, logical)
	if err != nil {
		t.Fatalf("ProviderSearchMailboxes = %v", err)
	}
	want := []provider.TextSearchMailbox{
		{Ref: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 9}, Role: provider.SpecialUseNone},
		{Ref: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/All Mail", Epoch: 1}, ExpectedUIDValidity: 9}, Role: provider.SpecialUseAll},
	}
	slices.SortFunc(mailboxes, func(a, b provider.TextSearchMailbox) int {
		return strings.Compare(a.Ref.Provider.ID, b.Ref.Provider.ID)
	})
	if !slices.Equal(mailboxes, want) {
		t.Fatalf("mailboxes = %+v; want %+v", mailboxes, want)
	}
	other := logicalMailboxID(t, bytes.Repeat([]byte{0x95}, 32))
	if mailboxes, err := repository.ProviderSearchMailboxes(ctx, liveAccount, other); err != nil || len(mailboxes) != 0 {
		t.Fatalf("unknown mail account = %+v, %v", mailboxes, err)
	}
}

// SearchPageAndSettings is SearchPage together with the settings, under the
// cell default the projection commit uses, from one snapshot.
func TestLiveSearchPageAndSettingsUsesTheCellDefault(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	m1 := newScopeMailbox(t, repository, 0x96)
	m1.commit(t, repository, scopeMessage("paged", "zebra"))
	for _, on := range []bool{false, true} {
		repository.SetSearchBodyIndexDefault(on)
		page, settings, err := repository.SearchPageAndSettings(ctx, liveAccount, false, []identity.LogicalMailboxID{m1.logical}, "Quarterly", nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(settings.Accounts, func(account SearchAccountSetting) bool { return account.Logical == m1.logical })
		if settings.Default != on || index < 0 || settings.Accounts[index].Effective != on {
			t.Fatalf("cell default %t: settings %+v", on, settings)
		}
		if len(page.Results) != 1 || page.Results[0].MessageID != "paged" || len(page.ScopeRevisions) != 1 {
			t.Fatalf("page = %+v", page)
		}
	}
	if _, _, err := repository.SearchPageAndSettings(ctx, liveAccount, true, []identity.LogicalMailboxID{m1.logical}, "Quarterly", nil, 10); err == nil {
		t.Fatal("all-current with a selection accepted")
	}
}
