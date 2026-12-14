package postgres

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var searchSettingsTables = []string{"node_search_settings", "node_search_mailbox_overrides", "node_search_rebuilds", "node_search_applied"}

// liveSearchSettingsRepository is a migrated repository with liveAccount and
// three logical mailboxes, returned in ID byte order.
func liveSearchSettingsRepository(t *testing.T) (*Repository, []identity.LogicalMailboxID) {
	t.Helper()
	repository, _ := liveRepository(t)
	mailboxes := []identity.LogicalMailboxID{
		logicalMailboxID(t, bytes.Repeat([]byte{0x31}, 32)),
		logicalMailboxID(t, bytes.Repeat([]byte{0x32}, 32)),
		logicalMailboxID(t, bytes.Repeat([]byte{0x33}, 32)),
	}
	// Created out of order: SearchSettings sorts by ID bytes.
	for _, index := range []int{2, 0, 1} {
		if err := repository.EnsureProviderMailbox(context.Background(), liveAccount, mailboxes[index], "inbox", 1); err != nil {
			t.Fatal(err)
		}
	}
	return repository, mailboxes
}

func searchSettingsRowCount(t *testing.T, ctx context.Context, repository *Repository, table string) int {
	t.Helper()
	var count int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

func TestLiveSearchSettingsDefaultsToConfig(t *testing.T) {
	repository, mailboxes := liveSearchSettingsRepository(t)
	ctx := context.Background()
	for _, configDefault := range []bool{true, false} {
		settings, err := repository.SearchSettings(ctx, liveAccount, configDefault)
		if err != nil {
			t.Fatal(err)
		}
		want := SearchSettings{Default: configDefault}
		for _, mailbox := range mailboxes {
			want.Accounts = append(want.Accounts, SearchAccountSetting{Logical: mailbox, Override: SearchOverrideInherit, Effective: configDefault})
		}
		if !reflect.DeepEqual(settings, want) {
			t.Fatalf("SearchSettings(%t) = %+v, want %+v", configDefault, settings, want)
		}
	}
	for _, table := range searchSettingsTables {
		if count := searchSettingsRowCount(t, ctx, repository, table); count != 0 {
			t.Fatalf("a read wrote %d rows to %s", count, table)
		}
	}
}

func TestLivePutSearchSettingsQueuesOnlyChangedMailboxes(t *testing.T) {
	repository, mailboxes := liveSearchSettingsRepository(t)
	ctx := context.Background()
	m1, m2, m3 := mailboxes[0], mailboxes[1], mailboxes[2]
	settings, err := repository.PutSearchSettings(ctx, liveAccount, true, SearchSettingsUpdate{Default: false, Overrides: map[identity.LogicalMailboxID]SearchOverride{m2: SearchOverrideOn}})
	if err != nil {
		t.Fatal(err)
	}
	want := SearchSettings{Default: false, Accounts: []SearchAccountSetting{
		{Logical: m1, Override: SearchOverrideInherit, Effective: false, Rebuilding: true},
		{Logical: m2, Override: SearchOverrideOn, Effective: true, Rebuilding: false},
		{Logical: m3, Override: SearchOverrideInherit, Effective: false, Rebuilding: true},
	}}
	if !reflect.DeepEqual(settings, want) {
		t.Fatalf("PutSearchSettings = %+v, want %+v", settings, want)
	}
	if read, err := repository.SearchSettings(ctx, liveAccount, true); err != nil || !reflect.DeepEqual(read, want) {
		t.Fatalf("SearchSettings after Put = %+v, %v; want %+v", read, err, want)
	}
	// The stored setting wins over the config default from now on.
	if read, err := repository.SearchSettings(ctx, liveAccount, false); err != nil || !reflect.DeepEqual(read, want) {
		t.Fatalf("SearchSettings(config off) after Put = %+v, %v; want %+v", read, err, want)
	}
	rows, err := repository.pool.Query(ctx, "SELECT logical_mailbox,target,after_message FROM node_search_rebuilds WHERE account_id=$1 ORDER BY logical_mailbox", liveAccount.String())
	if err != nil {
		t.Fatal(err)
	}
	var queued [][]byte
	for rows.Next() {
		var logical []byte
		var target int16
		var after string
		if err := rows.Scan(&logical, &target, &after); err != nil {
			t.Fatal(err)
		}
		if target != searchScopeHeaders || after != "" {
			t.Fatalf("queued rebuild target=%d after=%q, want headers-only from the start", target, after)
		}
		queued = append(queued, logical)
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	if !reflect.DeepEqual(queued, [][]byte{m1.Bytes(), m3.Bytes()}) {
		t.Fatalf("queued = %x, want M1 and M3", queued)
	}

	// M2 back to inherit flips it to off and queues it; M1 is unlisted and
	// keeps its inherited setting and its queued rebuild.
	settings, err = repository.PutSearchSettings(ctx, liveAccount, true, SearchSettingsUpdate{Default: false, Overrides: map[identity.LogicalMailboxID]SearchOverride{m2: SearchOverrideInherit, m3: SearchOverrideOn}})
	if err != nil {
		t.Fatal(err)
	}
	want = SearchSettings{Default: false, Accounts: []SearchAccountSetting{
		{Logical: m1, Override: SearchOverrideInherit, Effective: false, Rebuilding: true},
		{Logical: m2, Override: SearchOverrideInherit, Effective: false, Rebuilding: true},
		{Logical: m3, Override: SearchOverrideOn, Effective: true, Rebuilding: true},
	}}
	if !reflect.DeepEqual(settings, want) {
		t.Fatalf("second PutSearchSettings = %+v, want %+v", settings, want)
	}
	var target int16
	if err := repository.pool.QueryRow(ctx, "SELECT target FROM node_search_rebuilds WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), m3.Bytes()).Scan(&target); err != nil || target != searchScopeFull {
		t.Fatalf("M3 rebuild target = %d, %v; want 2 (full)", target, err)
	}
	if count := searchSettingsRowCount(t, ctx, repository, "node_search_mailbox_overrides"); count != 1 {
		t.Fatalf("override rows = %d, want only M3's", count)
	}
}

func TestLivePutSearchSettingsUnknownMailbox(t *testing.T) {
	repository, mailboxes := liveSearchSettingsRepository(t)
	ctx := context.Background()
	unknown := logicalMailboxID(t, bytes.Repeat([]byte{0x7f}, 32))
	_, err := repository.PutSearchSettings(ctx, liveAccount, true, SearchSettingsUpdate{Default: false, Overrides: map[identity.LogicalMailboxID]SearchOverride{mailboxes[0]: SearchOverrideOn, unknown: SearchOverrideOff}})
	if !errors.Is(err, ErrUnknownLogicalMailbox) {
		t.Fatalf("PutSearchSettings(unknown) = %v, want ErrUnknownLogicalMailbox", err)
	}
	for _, table := range searchSettingsTables {
		if count := searchSettingsRowCount(t, ctx, repository, table); count != 0 {
			t.Fatalf("a refused Put wrote %d rows to %s", count, table)
		}
	}
	if _, err := repository.PutSearchSettings(ctx, liveAccount, true, SearchSettingsUpdate{Default: true, Overrides: map[identity.LogicalMailboxID]SearchOverride{mailboxes[0]: "sometimes"}}); !errors.Is(err, ErrInvalidSearchOverride) {
		t.Fatalf("PutSearchSettings(bad override) = %v, want ErrInvalidSearchOverride", err)
	}
	for _, table := range searchSettingsTables {
		if count := searchSettingsRowCount(t, ctx, repository, table); count != 0 {
			t.Fatalf("a refused Put wrote %d rows to %s", count, table)
		}
	}
}

// A Put for an account the database doesn't have is mail.ErrNotFound and
// writes nothing; a read answers the config default with no mail accounts.
func TestLivePutSearchSettingsMissingAccount(t *testing.T) {
	repository, _ := liveSearchSettingsRepository(t)
	ctx := context.Background()
	missing, err := identity.ParseAccountID("7f000000-0000-4000-8000-00000000007f")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PutSearchSettings(ctx, missing, true, SearchSettingsUpdate{Default: false}); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("PutSearchSettings(missing account) = %v, want mail.ErrNotFound", err)
	}
	for _, table := range searchSettingsTables {
		if count := searchSettingsRowCount(t, ctx, repository, table); count != 0 {
			t.Fatalf("a refused Put wrote %d rows to %s", count, table)
		}
	}
	settings, err := repository.SearchSettings(ctx, missing, false)
	if err != nil || settings.Default || len(settings.Accounts) != 0 {
		t.Fatalf("SearchSettings(missing account) = %+v, %v", settings, err)
	}
}

func TestLiveSearchSettingsAreTenantIsolated(t *testing.T) {
	f := newTenantIsolationLive(t)
	repository := f.runtime
	before, err := repository.SearchSettings(f.b.ctx, f.b.account, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Accounts) != 2 {
		t.Fatalf("tenant B settings = %+v, want its two logical mailboxes", before)
	}
	// A cannot name B's mailbox: RLS hides it.
	if _, err := repository.PutSearchSettings(f.a.ctx, f.a.account, true, SearchSettingsUpdate{Default: false, Overrides: map[identity.LogicalMailboxID]SearchOverride{f.b.mailbox: SearchOverrideOn}}); !errors.Is(err, ErrUnknownLogicalMailbox) {
		t.Fatalf("A's Put naming B's mailbox = %v, want ErrUnknownLogicalMailbox", err)
	}
	settings, err := repository.PutSearchSettings(f.a.ctx, f.a.account, true, SearchSettingsUpdate{Default: false, Overrides: map[identity.LogicalMailboxID]SearchOverride{f.a.mailbox: SearchOverrideOn}})
	if err != nil {
		t.Fatal(err)
	}
	if settings.Default || len(settings.Accounts) != 2 {
		t.Fatalf("A's Put = %+v", settings)
	}
	after, err := repository.SearchSettings(f.b.ctx, f.b.account, true)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("tenant B settings after A's Put = %+v, %v; want %+v", after, err, before)
	}
	for _, table := range searchSettingsTables {
		if count := f.ownerCount(t, table, f.b.record.ID); count != 0 {
			t.Fatalf("A's Put wrote %d %s rows under tenant B", count, table)
		}
		var visible int
		if err := repository.pool.QueryRow(f.b.ctx, "SELECT count(*) FROM "+table).Scan(&visible); err != nil || visible != 0 {
			t.Fatalf("tenant B sees %d %s rows, %v", visible, table, err)
		}
	}
	if count := f.ownerCount(t, "node_search_settings", f.a.record.ID); count != 1 {
		t.Fatalf("tenant A settings rows = %d, want 1", count)
	}
}

func TestLiveInstallationEraseClearsSearchSettings(t *testing.T) {
	repository, mailboxes := liveSearchSettingsRepository(t)
	ctx := context.Background()
	if _, err := repository.PutSearchSettings(ctx, liveAccount, true, SearchSettingsUpdate{Default: false, Overrides: map[identity.LogicalMailboxID]SearchOverride{mailboxes[1]: SearchOverrideOff, mailboxes[2]: SearchOverrideOn}}); err != nil {
		t.Fatal(err)
	}
	// A finished rebuild's applied scope.
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_search_applied(account_id,logical_mailbox,scope) VALUES($1,$2,4)", liveAccount.String(), mailboxes[2].Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, table := range searchSettingsTables {
		if count := searchSettingsRowCount(t, ctx, repository, table); count == 0 {
			t.Fatalf("seed: %s is empty", table)
		}
	}
	if _, err := repository.PurgeAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	for _, table := range searchSettingsTables {
		if count := searchSettingsRowCount(t, ctx, repository, table); count != 0 {
			t.Fatalf("installation erase left %d rows in %s", count, table)
		}
	}
}

// 0081 is a contract migration (preflight F1): a 0080 binary writes full
// documents whatever the setting, so it must refuse the 0081 schema.
func TestLive0080BinaryRefuses0081(t *testing.T) {
	ctx := context.Background()
	embedded, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(embedded) < 81 || embedded[80].name != "0081_search_settings.sql" || embedded[80].expand {
		t.Fatal("0081 must be the search settings contract migration")
	}
	migrated, _ := liveSchema(t)
	migrateLiveSet(t, migrated, embedded[:81])
	err = validateNodeMigrations(ctx, migrated.pool, embedded[:80])
	if err == nil || err.Error() != "node database schema is ahead of embedded migrations" {
		t.Fatalf("0080 binary on a 0081 schema = %v, want ahead-of-embedded refusal", err)
	}
	var validated bool
	if err := migrated.pool.QueryRow(ctx, "SELECT convalidated FROM pg_constraint WHERE conrelid='node_messages'::regclass AND conname='node_messages_search_scope'").Scan(&validated); err != nil || !validated {
		t.Fatalf("node_messages_search_scope validated=%t err=%v", validated, err)
	}
}
