package postgres

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A deployed single-account Node upgrades in place: its one Gmail logical
// mailbox becomes primary with the web OAuth client, its message IDs stay
// byte-identical, and the legacy projection keeps the exact head and scope a
// client cursor authenticates, so pre-upgrade snapshot and delta cursors
// continue. 0042's DROP CONSTRAINT statements prove the real constraint names.
func TestMailModeLivePre0042SingleGmailMigratesAsPrimaryWebWithIdenticalProjection(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations {
		if migration.version > 41 {
			break
		}
		if _, err := repository.pool.Exec(ctx, string(migration.contents)); err != nil {
			t.Fatalf("apply migration %d: %v", migration.version, err)
		}
		if migration.version == 1 {
			if err := ensureNodeLedgerColumns(ctx, repository.pool); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES($1,$2,$3)", migration.version, migration.name, migration.checksum[:]); err != nil {
			t.Fatal(err)
		}
	}
	if err := sealNodeLedgerColumns(ctx, repository.pool); err != nil {
		t.Fatal(err)
	}
	// Current write paths need tenant-leading conflict targets (0071).
	unshim := shimTenantConflictTargets(t, ctx, repository)
	unshimContent := shimLegacyPlaintextContent(t, ctx, repository)
	unshimSearch := shimLegacySearchScope(t, ctx, repository)
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	if err := repository.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	// A reservation left behind by a failed Google assignment is older than
	// the configured Gmail mailbox and must not become primary.
	reservation := logicalMailboxID(t, []byte("reservation-left-behind-01234567"))
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id,created_at) VALUES($1,$2,'2020-01-01T00:00:00Z')", liveAccount.String(), reservation.Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)",
		"INSERT INTO node_search_revisions(account_id,logical_mailbox) VALUES($1,$2)",
		"INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,active) VALUES($1,$2,'INBOX',1,true)",
		"INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,'INBOX',1,'inbox')",
		"INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,enabled) VALUES($1,$2,'gmail','ada@example.test','ada@example.test',true)",
	} {
		if _, err := repository.pool.Exec(ctx, statement, liveAccount.String(), logical.Bytes()); err != nil {
			t.Fatalf("seed pre-0042 Gmail: %v", err)
		}
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_google_provider_identities(account_id,provider_identity_normalized) VALUES($1,'ada@example.test')", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	for index, raw := range []string{"1789", "1790", "1791"} {
		commitLiveRawGmailMessage(t, repository, liveAccount, logical, raw, time.Date(2026, 9, 14, 12, 0, index, 0, time.UTC))
	}
	unshim()
	before, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 2})
	if err != nil || len(before.Messages) != 2 {
		t.Fatalf("pre-0042 snapshot = %#v, %v", before, err)
	}
	beforeDeltas, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 1, Target: 3, AfterRevision: 1, AfterOrdinal: -1, Limit: 10})
	if err != nil || len(beforeDeltas.Changes) == 0 {
		t.Fatalf("pre-0042 deltas = %#v, %v", beforeDeltas, err)
	}
	var beforeIDs []string
	if err := repository.pool.QueryRow(ctx, "SELECT array_agg(id ORDER BY id)::text[] FROM node_messages WHERE account_id=$1", liveAccount.String()).Scan(&beforeIDs); err != nil {
		t.Fatal(err)
	}
	// A second pre-0042 Plainpost account with two logical mailboxes proves
	// the backfill picks exactly the oldest one per account.
	other := mustAccountID("00000000-0000-0000-0000-000000000042")
	older, newer := logicalMailboxID(t, []byte("older-logical-mailbox-0123456789")), logicalMailboxID(t, []byte("newer-logical-mailbox-0123456789"))
	allowLiveSecondPlainpostAccount(t, repository, other)
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id,created_at) VALUES($1,$2,'2026-01-02T00:00:00Z'),($1,$3,'2026-01-01T00:00:00Z')", other.String(), newer.Bytes(), older.Bytes()); err != nil {
		t.Fatal(err)
	}

	unshimSearch()
	unshimContent()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatalf("apply 0042: %v", err)
	}
	// The migrations through the head change column types (0097); a
	// connection's statements prepared before them would no longer match.
	repository.raw.Reset()

	var primary, raw bool
	var oauthClient string
	if err := repository.pool.QueryRow(ctx, "SELECT logical.is_primary,logical.raw_provider_ids,config.oauth_client FROM node_logical_mailboxes AS logical JOIN node_provider_session_configs AS config ON config.account_id=logical.account_id AND config.logical_mailbox=logical.id WHERE logical.account_id=$1 AND logical.id=$2", liveAccount.String(), logical.Bytes()).Scan(&primary, &raw, &oauthClient); err != nil {
		t.Fatal(err)
	}
	if !primary || !raw || oauthClient != "web" {
		t.Fatalf("migrated Gmail primary=%t raw_provider_ids=%t oauth_client=%q, want primary raw web", primary, raw, oauthClient)
	}
	if got, found, err := repository.PrimaryLogicalMailbox(ctx, liveAccount); err != nil || !found || got != logical {
		t.Fatalf("primary logical mailbox = %x/%t/%v", got.Bytes(), found, err)
	}
	if got, found, err := repository.PrimaryLogicalMailbox(ctx, other); err != nil || !found || got != older {
		t.Fatalf("second account primary = %x/%t/%v, want its oldest logical mailbox", got.Bytes(), found, err)
	}
	var afterIDs []string
	if err := repository.pool.QueryRow(ctx, "SELECT array_agg(id ORDER BY id)::text[] FROM node_messages WHERE account_id=$1", liveAccount.String()).Scan(&afterIDs); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeIDs, afterIDs) || !reflect.DeepEqual(afterIDs, []string{"1789", "1790", "1791"}) {
		t.Fatalf("message IDs before %v after %v, want identical raw Gmail IDs", beforeIDs, afterIDs)
	}
	legacyScope := []identity.LogicalMailboxID{logical}
	after, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 2, LogicalMailboxes: legacyScope})
	if err != nil || after.Head != before.Head || !reflect.DeepEqual(after.Scope, before.Scope) || projectionMessageIDs(after.Messages) != projectionMessageIDs(before.Messages) {
		t.Fatalf("post-0042 legacy snapshot = %#v, %v; want head/scope/messages of %#v", after, err, before)
	}
	boundary := before.Messages[0].Message
	continued, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 2, After: &ClientProjectionSnapshotBoundary{ReceivedAt: boundary.ReceivedAt, MessageID: boundary.ID}, ExpectedHead: before.Head, ExpectedScope: before.Scope, LogicalMailboxes: legacyScope})
	if err != nil || len(continued.Messages) != 2 {
		t.Fatalf("pre-0042 snapshot continuation = %#v, %v", continued, err)
	}
	afterDeltas, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 1, Target: 3, AfterRevision: 1, AfterOrdinal: -1, Limit: 10, LogicalMailboxes: legacyScope})
	if err != nil || afterDeltas.Head != beforeDeltas.Head || !reflect.DeepEqual(afterDeltas.Scope, beforeDeltas.Scope) || !reflect.DeepEqual(afterDeltas.Changes, beforeDeltas.Changes) {
		t.Fatalf("post-0042 legacy deltas = %#v, %v; want %#v", afterDeltas, err, beforeDeltas)
	}
	views, err := repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, liveAccount, 16, 16)
	if err != nil || len(views) != 1 || !views[0].RawProviderIDs || views[0].Session.GoogleOAuthClient != "" {
		t.Fatalf("runtime views = %#v, %v; want one raw-identifier web session", views, err)
	}
	if setup, err := repository.LoadGoogleMailboxSetup(ctx, liveAccount, logical); err != nil || setup.ProviderIdentity != "ada@example.test" || setup.Session.GoogleOAuthClient != "" {
		t.Fatalf("Google setup = %#v, %v", setup, err)
	}

	for _, check := range []struct{ query, want string }{
		{"SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='node_google_provider_identities'::regclass AND contype='p'", "PRIMARY KEY (tenant_id, account_id, provider_identity_normalized)"},
		{"SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='node_provider_session_configs'::regclass AND conname='node_provider_session_configs_oauth_client_kind'", "provider_kind = 'gmail'"},
		{"SELECT pg_get_indexdef(indexrelid) FROM pg_index WHERE indexrelid='node_logical_mailboxes_one_primary'::regclass", "WHERE is_primary"},
		{"SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='node_secrets'::regclass AND conname='node_secrets_secret_kind'", "provider_import_digest_key"},
		{"SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='node_secrets'::regclass AND conname='node_secrets_scope_kind'", "'attachment_blob_locator_key'::text, 'attachment_blob_wrap_root'::text, 'calendar_setup_digest_key'::text, 'provider_import_digest_key'::text"},
		{"SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='node_provider_imports'::regclass AND contype='f' AND conname<>'node_provider_imports_tenant_fk'", "REFERENCES node_logical_mailboxes(tenant_id, account_id, id) ON DELETE CASCADE"},
	} {
		var definition string
		if err := repository.pool.QueryRow(ctx, check.query).Scan(&definition); err != nil || !strings.Contains(definition, check.want) {
			t.Fatalf("schema check %q = %q, %v; want %q", check.query, definition, err, check.want)
		}
	}
}

// Adding a second provider account changes nothing a legacy client can read
// about the primary account: messages, scope, delta changes and assignments
// stay identical (only the account-wide revision advances). Primary IDs stay
// raw while the secondary's colliding Gmail ID is namespaced.
func TestMailModeLiveAddingSecondAccountKeepsLegacyProjection(t *testing.T) {
	repository, primary := liveRepository(t)
	secondary := logicalMailboxID(t, []byte("second-provider-account-01234567"))
	ctx := context.Background()
	primaryConfig := liveGenericSessionConfig(primary, "ada@example.test")
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, primary, "INBOX", 1, primaryConfig); err != nil {
		t.Fatal(err)
	}
	primaryID := seedLiveProjectedMessageRaw(t, repository, liveAccount, primary, "1789")
	legacyScope := []identity.LogicalMailboxID{primary}
	snapshot, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 50, LogicalMailboxes: legacyScope})
	if err != nil {
		t.Fatal(err)
	}
	unscoped, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 50})
	if err != nil || !reflect.DeepEqual(unscoped, snapshot) {
		t.Fatalf("single-account legacy scope %#v differs from unscoped %#v (%v)", snapshot, unscoped, err)
	}
	assignments, err := repository.LoadPrimaryMailboxAssignments(ctx, liveAccount)
	if err != nil || len(assignments) != 1 {
		t.Fatalf("primary assignments = %#v, %v", assignments, err)
	}
	searchBefore, err := repository.SearchPage(ctx, liveAccount, false, legacyScope, "seed", nil, 10)
	if err != nil || len(searchBefore.Results) != 1 {
		t.Fatalf("primary search = %#v, %v", searchBefore, err)
	}

	seedLiveGmailLogicalMailbox(t, repository, liveAccount, secondary, "grace@example.test", provider.GoogleOAuthClientDesktop)
	secondaryID := seedLiveProjectedMessageRaw(t, repository, liveAccount, secondary, "1789")
	if primaryID != "1789" || secondaryID == "1789" || !strings.HasPrefix(string(secondaryID), "gm2.") {
		t.Fatalf("primary=%q secondary=%q, want raw primary and namespaced secondary", primaryID, secondaryID)
	}
	// An incremental page after the secondary baseline publishes a change.
	seedLiveProjectedMessageRaw(t, repository, liveAccount, secondary, "1800")

	later, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 50, LogicalMailboxes: legacyScope})
	if err != nil || later.Head <= snapshot.Head || !reflect.DeepEqual(later.Scope, snapshot.Scope) || !reflect.DeepEqual(later.Messages, snapshot.Messages) {
		t.Fatalf("legacy snapshot after second account = %#v, %v; want %#v at a later head", later, err, snapshot)
	}
	deltas, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: snapshot.Head, AfterRevision: snapshot.Head, AfterOrdinal: -1, Limit: 50, LogicalMailboxes: legacyScope})
	if err != nil || len(deltas.Changes) != 0 || !reflect.DeepEqual(deltas.Scope, snapshot.Scope) {
		t.Fatalf("legacy delta tail after second account = %#v, %v; want no secondary change and unchanged scope", deltas, err)
	}
	all, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: snapshot.Head, AfterRevision: snapshot.Head, AfterOrdinal: -1, Limit: 50})
	if err != nil || len(all.Changes) == 0 || all.Changes[0].Change.LogicalMailbox != secondary {
		t.Fatalf("all-account delta tail = %#v, %v; want the secondary change", all, err)
	}
	if laterAssignments, err := repository.LoadPrimaryMailboxAssignments(ctx, liveAccount); err != nil || !reflect.DeepEqual(laterAssignments, assignments) {
		t.Fatalf("primary assignments after second account = %#v, %v", laterAssignments, err)
	}
	if searchAfter, err := repository.SearchPage(ctx, liveAccount, false, legacyScope, "seed", nil, 10); err != nil || !reflect.DeepEqual(searchAfter.Results, searchBefore.Results) {
		t.Fatalf("primary search after second account = %#v, %v", searchAfter, err)
	}
	if message, err := repository.ReadClientProjectionMessage(ctx, liveAccount, secondaryID); err != nil || message.AttachmentOwner != secondary {
		t.Fatalf("unscoped message read of secondary = %#v, %v", message, err)
	}
	if _, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 50, LogicalMailboxes: []identity.LogicalMailboxID{logicalMailboxID(t, []byte("foreign-logical-mailbox-01234567"))}}); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("snapshot of a foreign logical mailbox = %v, want not found", err)
	}
	// Another account's incomplete baseline never hides the primary account.
	third := logicalMailboxID(t, []byte("baselining-provider-account-0123"))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, third, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 50, LogicalMailboxes: legacyScope}); err != nil {
		t.Fatalf("legacy snapshot during another account's baseline = %v", err)
	}
	if _, err := repository.ReadClientProjectionMessage(ctx, liveAccount, primaryID); err != nil {
		t.Fatalf("primary message during another account's baseline = %v", err)
	}
}

func TestMailModeLiveSameIdentityUnderAnotherPlainpostAccountIsRejected(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	other := mustAccountID("00000000-0000-0000-0000-000000000043")
	allowLiveSecondPlainpostAccount(t, repository, other)
	for _, value := range []string{"ada@example.test", "grace@example.test"} {
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_google_provider_identities(account_id,provider_identity_normalized) VALUES($1,$2)", liveAccount.String(), value); err != nil {
			t.Fatalf("identity %q in one account: %v", value, err)
		}
	}
	_, err := repository.pool.Exec(ctx, "INSERT INTO node_google_provider_identities(account_id,provider_identity_normalized) VALUES($1,'ada@example.test')", other.String())
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("same identity under another Plainpost account = %v, want unique violation", err)
	}
}

// Mutations name their logical mailbox; the resolver finds only that
// account's messages even when two Gmail accounts share a raw X-GM-MSGID.
func TestMailModeLiveMutationsResolveOnlyTheirOwnLogicalMailbox(t *testing.T) {
	repository, primary := liveRepository(t)
	secondary := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	ctx := context.Background()
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, primary, "ada@example.test", provider.GoogleOAuthClientWeb)
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, secondary, "grace@example.test", provider.GoogleOAuthClientDesktop)
	primaryID := seedLiveProjectedMessageRaw(t, repository, liveAccount, primary, "1789")
	secondaryID := seedLiveProjectedMessageRaw(t, repository, liveAccount, secondary, "1789")
	if ref, err := repository.ResolveClientMutationMessage(ctx, liveAccount, secondary, 1, string(secondaryID)); err != nil || ref.Mailbox.Logical != secondary {
		t.Fatalf("secondary message in secondary mailbox = %#v, %v", ref, err)
	}
	if _, err := repository.ResolveClientMutationMessage(ctx, liveAccount, secondary, 1, string(primaryID)); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("primary message through secondary mailbox = %v, want not found", err)
	}
	if _, err := repository.ResolveClientMutationMessage(ctx, liveAccount, primary, 1, string(secondaryID)); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("secondary message through primary mailbox = %v, want not found", err)
	}
}

func TestMailModeLiveAccountsRuntimeViewsAndPrimaryBookkeeping(t *testing.T) {
	repository, primary := liveRepository(t)
	secondary := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	generic := logicalMailboxID(t, []byte("generic-provider-account-0123456"))
	ctx := context.Background()
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, primary, "ada@example.test", provider.GoogleOAuthClientWeb)
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, secondary, "grace@example.test", provider.GoogleOAuthClientDesktop)
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, generic, "INBOX", 1, liveGenericSessionConfig(generic, "lin@example.test")); err != nil {
		t.Fatal(err)
	}

	views, err := repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, liveAccount, 16, 16)
	if err != nil || len(views) != 3 {
		t.Fatalf("runtime views = %#v, %v", views, err)
	}
	for _, view := range views {
		wantRaw, wantClient := view.ProviderMailbox.Logical == primary, provider.GoogleOAuthClientKind("")
		if view.ProviderMailbox.Logical == secondary {
			wantClient = provider.GoogleOAuthClientDesktop
		}
		if view.RawProviderIDs != wantRaw || view.Session.GoogleOAuthClient != wantClient {
			t.Fatalf("runtime view %x raw=%t client=%q", view.ProviderMailbox.Logical.Bytes()[:4], view.RawProviderIDs, view.Session.GoogleOAuthClient)
		}
	}
	// Two identity rows in one account: each session loads its own identity.
	for logical, want := range map[identity.LogicalMailboxID]string{primary: "ada@example.test", secondary: "grace@example.test"} {
		if setup, err := repository.LoadGoogleMailboxSetup(ctx, liveAccount, logical); err != nil || setup.ProviderIdentity != want {
			t.Fatalf("Google setup for %q = %#v, %v", want, setup, err)
		}
	}

	if err := repository.EnsureProviderMailbox(ctx, liveAccount, secondary, "[Gmail]/Sent Mail", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag=CASE provider_mailbox_id WHEN 'INBOX' THEN 'tls' ELSE 'authentication' END WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), secondary.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag='rate_limited' WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), generic.Bytes()); err != nil {
		t.Fatal(err)
	}
	rows, err := repository.LoadMailAccounts(ctx, liveAccount)
	if err != nil || len(rows) != 3 {
		t.Fatalf("accounts = %#v, %v", rows, err)
	}
	want := []MailAccountRow{
		{LogicalMailboxID: primary, Primary: true, ProviderIdentity: "ada@example.test", ProviderKind: provider.ProviderGmail},
		{LogicalMailboxID: secondary, ProviderIdentity: "grace@example.test", ProviderKind: provider.ProviderGmail, BlockedErrorTag: vocabulary.ErrorAuthentication},
		{LogicalMailboxID: generic, ProviderIdentity: "lin@example.test", ProviderKind: provider.ProviderGeneric, BlockedErrorTag: vocabulary.ErrorRateLimited},
	}
	for index, expected := range want {
		got := rows[index]
		got.Assignments = nil
		if !reflect.DeepEqual(got, expected) {
			t.Fatalf("account %d = %#v, want %#v", index, got, expected)
		}
	}
	if len(rows[2].Assignments) != 1 || rows[2].Assignments[0].LogicalMailboxID != generic {
		t.Fatalf("generic account assignments = %#v, want its own inbox", rows[2].Assignments)
	}

	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,generic_profile,enabled,oauth_client) SELECT account_id,$2,'generic','x','x',generic_profile,true,'desktop' FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$3", liveAccount.String(), logicalMailboxID(t, []byte("desktop-generic-mailbox-01234567")).Bytes(), generic.Bytes()); err == nil {
		t.Fatal("generic session accepted the Desktop OAuth client")
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET is_primary=true WHERE account_id=$1 AND id=$2", liveAccount.String(), secondary.Bytes()); err == nil {
		t.Fatal("a second primary account was accepted")
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET is_primary=false WHERE account_id=$1", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.PrimaryLogicalMailbox(ctx, liveAccount); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("logical mailboxes without a primary = %v, want conflict", err)
	}
}

// Concurrent first configurations for a fresh Plainpost account serialize on
// the account row: every configuration commits, exactly one becomes primary
// and exactly one keeps raw provider identifiers.
func TestMailModeLiveConcurrentFirstConfigurationsKeepOnePrimary(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	if _, found, err := repository.PrimaryLogicalMailbox(ctx, liveAccount); err != nil || found {
		t.Fatalf("fresh account primary = %t, %v; want none", found, err)
	}
	logicals := make([]identity.LogicalMailboxID, 8)
	errs := make([]error, len(logicals))
	var group sync.WaitGroup
	start := make(chan struct{})
	for index := range logicals {
		logicals[index] = logicalMailboxID(t, []byte(strings.Repeat(string(rune('a'+index)), 32)))
		group.Add(1)
		go func(index int) {
			defer group.Done()
			<-start
			errs[index] = repository.EnsureGenericProviderSession(ctx, liveAccount, logicals[index], "INBOX", 1, liveGenericSessionConfig(logicals[index], "user"+string(rune('a'+index))+"@example.test"))
		}(index)
	}
	close(start)
	group.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatalf("configuration %d = %v", index, err)
		}
	}
	var primaries, raw int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FILTER (WHERE is_primary),count(*) FILTER (WHERE raw_provider_ids) FROM node_logical_mailboxes WHERE account_id=$1", liveAccount.String()).Scan(&primaries, &raw); err != nil || primaries != 1 || raw != 1 {
		t.Fatalf("primaries=%d raw=%d, %v; want exactly one each", primaries, raw, err)
	}
}

// A reservation left behind by a failed assignment (committed logical
// mailbox, no configuration) never owns the account: the first configured
// mailbox becomes primary with raw identifiers even though it is newer, and a
// reservation that was primary yields when a configuration commits.
func TestMailModeLiveReservationLeftBehindNeverBecomesPrimary(t *testing.T) {
	for _, migratedPrimary := range []bool{false, true} {
		name := "insert"
		if migratedPrimary {
			name = "migrationFallbackPrimary"
		}
		t.Run(name, func(t *testing.T) {
			repository, _ := liveRepository(t)
			ctx := context.Background()
			reservation := logicalMailboxID(t, []byte("reservation-left-behind-01234567"))
			configured := logicalMailboxID(t, []byte("configured-after-retry-012345678"))
			if err := repository.EnsureProviderMailbox(ctx, liveAccount, reservation, "INBOX", 1); err != nil {
				t.Fatal(err)
			}
			if migratedPrimary {
				// 0042 falls back to the oldest mailbox when none is configured.
				if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET is_primary=true,raw_provider_ids=true WHERE account_id=$1 AND id=$2", liveAccount.String(), reservation.Bytes()); err != nil {
					t.Fatal(err)
				}
			} else if _, found, err := repository.PrimaryLogicalMailbox(ctx, liveAccount); err != nil || found {
				t.Fatalf("reservation-only account primary = %t, %v; want none", found, err)
			}
			if err := repository.EnsureGenericProviderSession(ctx, liveAccount, configured, "INBOX", 1, liveGenericSessionConfig(configured, "ada@example.test")); err != nil {
				t.Fatal(err)
			}
			if got, found, err := repository.PrimaryLogicalMailbox(ctx, liveAccount); err != nil || !found || got != configured {
				t.Fatalf("primary = %x/%t/%v, want the configured mailbox", got.Bytes(), found, err)
			}
			rows, err := repository.LoadMailAccounts(ctx, liveAccount)
			if err != nil || len(rows) != 1 || rows[0].LogicalMailboxID != configured || !rows[0].Primary {
				t.Fatalf("accounts = %#v, %v", rows, err)
			}
			var configuredRaw bool
			if err := repository.pool.QueryRow(ctx, "SELECT raw_provider_ids FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2", liveAccount.String(), configured.Bytes()).Scan(&configuredRaw); err != nil || !configuredRaw {
				t.Fatalf("configured raw_provider_ids = %t, %v; want the first configured mailbox raw", configuredRaw, err)
			}
			assignments, err := repository.LoadPrimaryMailboxAssignments(ctx, liveAccount)
			if err != nil || len(assignments) != 1 || assignments[0].LogicalMailboxID != configured {
				t.Fatalf("legacy assignments = %#v, %v; want the configured account", assignments, err)
			}
		})
	}
}

// Primary promotion never switches identifiers: the promoted account keeps
// its namespaced message IDs, its rows stay resolvable, and runtime views
// keep deciding namespacing from the sticky flag rather than is_primary.
func TestMailModeLivePromotionNeverRewritesMessageIDs(t *testing.T) {
	repository, primary := liveRepository(t)
	secondary := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	ctx := context.Background()
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, primary, "ada@example.test", provider.GoogleOAuthClientWeb)
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, secondary, "grace@example.test", provider.GoogleOAuthClientDesktop)
	seedLiveProjectedMessageRaw(t, repository, liveAccount, primary, "1789")
	secondaryID := seedLiveProjectedMessageRaw(t, repository, liveAccount, secondary, "1789")
	if !strings.HasPrefix(string(secondaryID), "gm2.") {
		t.Fatalf("secondary message ID = %q, want namespaced", secondaryID)
	}
	// Remove the primary account and promote the secondary, as provider
	// removal does.
	for _, statement := range []string{
		"DELETE FROM node_memberships WHERE account_id=$1 AND logical_mailbox=$2",
		"DELETE FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2",
	} {
		if _, err := repository.pool.Exec(ctx, statement, liveAccount.String(), primary.Bytes()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_google_provider_identities WHERE account_id=$1 AND provider_identity_normalized='ada@example.test'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET is_primary=true WHERE account_id=$1 AND id=$2", liveAccount.String(), secondary.Bytes()); err != nil {
		t.Fatal(err)
	}
	if got, found, err := repository.PrimaryLogicalMailbox(ctx, liveAccount); err != nil || !found || got != secondary {
		t.Fatalf("promoted primary = %x/%t/%v", got.Bytes(), found, err)
	}
	views, err := repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, liveAccount, 16, 16)
	if err != nil || len(views) != 1 || views[0].RawProviderIDs {
		t.Fatalf("promoted runtime view = %#v, %v; want namespaced identifiers kept", views, err)
	}
	// The promoted account's next page for the same provider message keeps
	// the stored ID instead of switching to the raw X-GM-MSGID.
	again := seedLiveProjectedMessageRaw(t, repository, liveAccount, secondary, "1789")
	if again != secondaryID {
		t.Fatalf("promoted message ID = %q, want the stored %q", again, secondaryID)
	}
	var ids []string
	if err := repository.pool.QueryRow(ctx, "SELECT array_agg(DISTINCT message_id ORDER BY message_id)::text[] FROM node_memberships WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), secondary.Bytes()).Scan(&ids); err != nil || len(ids) != 1 || ids[0] != string(secondaryID) {
		t.Fatalf("promoted memberships = %v, %v; want only the namespaced ID", ids, err)
	}
	if message, err := repository.ReadClientProjectionMessage(ctx, liveAccount, secondaryID); err != nil || message.AttachmentOwner != secondary {
		t.Fatalf("promoted message = %#v, %v; want resolvable", message, err)
	}
	legacy, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 50, LogicalMailboxes: []identity.LogicalMailboxID{secondary}})
	if err != nil || len(legacy.Messages) != 1 || legacy.Messages[0].Message.ID != secondaryID {
		t.Fatalf("promoted legacy snapshot = %#v, %v", legacy.Messages, err)
	}
}

// All-account deltas never stall on one account: a secondary whose first
// import is stuck on authentication is reported as waiting and contributes
// nothing, while the primary's changes keep flowing. Legacy (strict) reads of
// every account still refuse an incomplete scope.
func TestMailModeLiveWaitingAccountDoesNotBlockAllAccountDeltas(t *testing.T) {
	repository, primary := liveRepository(t)
	secondary := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	ctx := context.Background()
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, primary, "ada@example.test", provider.GoogleOAuthClientWeb)
	seedLiveProjectedMessageRaw(t, repository, liveAccount, primary, "1789")
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, secondary, "grace@example.test", provider.GoogleOAuthClientDesktop)
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag='authentication',failure_count=3 WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), secondary.Bytes()); err != nil {
		t.Fatal(err)
	}
	bootstrap, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Bootstrap: true, AfterOrdinal: -1, Limit: 50, ExcludeWaitingAccounts: true})
	if err != nil || len(bootstrap.WaitingAccounts) != 1 || bootstrap.WaitingAccounts[0] != secondary || len(bootstrap.Scope) != 1 || bootstrap.Scope[0].LogicalMailbox != primary {
		t.Fatalf("bootstrap = %#v, %v; want the secondary waiting and the primary in scope", bootstrap, err)
	}
	if _, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Bootstrap: true, AfterOrdinal: -1, Limit: 50}); !errors.Is(err, ErrProjectionUnavailable) {
		t.Fatalf("strict all-account bootstrap = %v, want unavailable", err)
	}
	seedLiveProjectedMessageRaw(t, repository, liveAccount, primary, "1800")
	page, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: bootstrap.Head, AfterRevision: bootstrap.Head, AfterOrdinal: -1, Limit: 50, ExcludeWaitingAccounts: true})
	if err != nil || len(page.Changes) == 0 || len(page.WaitingAccounts) != 1 {
		t.Fatalf("all-account tail = %#v, %v; want the primary change and the waiting secondary", page, err)
	}
	for _, change := range page.Changes {
		if change.Change.LogicalMailbox != primary {
			t.Fatalf("change of a waiting account: %#v", change)
		}
	}
	legacy, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: bootstrap.Head, AfterRevision: bootstrap.Head, AfterOrdinal: -1, Limit: 50, LogicalMailboxes: []identity.LogicalMailboxID{primary}})
	if err != nil || len(legacy.Changes) != len(page.Changes) {
		t.Fatalf("legacy primary tail = %#v, %v", legacy, err)
	}
	// Once the secondary completes its first import it joins the scope.
	seedLiveProjectedMessageRaw(t, repository, liveAccount, secondary, "1789")
	joined, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Bootstrap: true, AfterOrdinal: -1, Limit: 50, ExcludeWaitingAccounts: true})
	if err != nil || len(joined.WaitingAccounts) != 0 || len(joined.Scope) != 2 {
		t.Fatalf("after the secondary baseline = %#v, %v", joined, err)
	}
}

// Notification policy and watermarks stay per logical mailbox: a second
// provider account neither inherits nor moves the primary account's state.
func TestMailModeLiveNotificationPolicyAndWatermarksStayPerLogicalMailbox(t *testing.T) {
	repository, primary := liveRepository(t)
	secondary := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	ctx := context.Background()
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, primary, "ada@example.test", provider.GoogleOAuthClientWeb)
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, secondary, "grace@example.test", provider.GoogleOAuthClientDesktop)
	if err := repository.SetNotificationMailboxPolicy(ctx, liveAccount, secondary, notification.MailboxPolicy{Mode: notification.PolicyOff, Version: 2}); err != nil {
		t.Fatal(err)
	}
	if err := repository.AdvanceNotificationWatermark(ctx, liveAccount, secondary, 9); err != nil {
		t.Fatal(err)
	}
	if policy, err := repository.NotificationPolicy(ctx, liveAccount, primary); err != nil || policy.Mode != notification.PolicyRich {
		t.Fatalf("primary policy = %#v, %v; want untouched default", policy, err)
	}
	if policy, err := repository.NotificationPolicy(ctx, liveAccount, secondary); err != nil || policy.Mode != notification.PolicyOff {
		t.Fatalf("secondary policy = %#v, %v", policy, err)
	}
	if watermark, err := repository.NotificationWatermark(ctx, liveAccount, primary); err != nil || watermark.Revision != 0 {
		t.Fatalf("primary watermark = %#v, %v; want untouched", watermark, err)
	}
	if watermark, err := repository.NotificationWatermark(ctx, liveAccount, secondary); err != nil || watermark.Revision != 9 {
		t.Fatalf("secondary watermark = %#v, %v", watermark, err)
	}
}

func liveGenericSessionConfig(logical identity.LogicalMailboxID, providerIdentity string) provider.SessionConfig {
	return provider.SessionConfig{
		Account: liveAccount, Logical: logical, Provider: provider.ProviderGeneric,
		IMAPUsername: providerIdentity, SMTPUsername: providerIdentity,
		Generic: &provider.GenericProfile{
			Authentication:   provider.AuthenticationAppPassword,
			IMAP:             provider.Endpoint{Host: "imap.example.test", Port: 993, Security: provider.TransportImplicitTLS},
			SMTP:             provider.Endpoint{Host: "smtp.example.test", Port: 587, Security: provider.TransportSTARTTLS},
			SentPolicy:       provider.SentDisabled,
			ProviderIdentity: providerIdentity,
		},
	}
}

// commitLiveRawGmailMessage writes one page through the durable projection
// writer only (no mail-mode repository method), so it also runs against a
// pre-0042 schema.
func commitLiveRawGmailMessage(t *testing.T, repository *Repository, account identity.AccountID, logical identity.LogicalMailboxID, raw string, receivedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	checkpoint, err := repository.LoadMailboxCheckpoint(ctx, account, logical, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	delta := testDelta(logical, 1, raw, raw+"0", raw, "raw "+raw, checkpoint.Revision)
	delta.Provider.ID, delta.Memberships[0].Provider.ID = "INBOX", "INBOX"
	delta.ExpectedCursor, delta.Cursor = checkpoint.Cursor, checkpoint.Cursor+"+"+raw
	delta.BaselineComplete, delta.ObservedUIDValidity = true, 7
	delta.Messages[0].ReceivedAt = receivedAt
	delta.Memberships[0].ProviderStableID, delta.Memberships[0].ProviderThreadID = raw, raw+"0"
	if _, err := repository.CommitProjectionDelta(ctx, account, delta); err != nil {
		t.Fatal(err)
	}
}

func projectionMessageIDs(messages []ClientProjectionMessage) string {
	ids := make([]string, len(messages))
	for index, message := range messages {
		ids[index] = string(message.Message.ID)
	}
	return strings.Join(ids, ",")
}

// allowLiveSecondPlainpostAccount lifts the Node's singleton-account guard in
// this disposable schema only, so cross-account invariants that the schema
// still enforces can be exercised.
func allowLiveSecondPlainpostAccount(t *testing.T, repository *Repository, account identity.AccountID) {
	t.Helper()
	ctx := context.Background()
	for _, statement := range []string{
		"ALTER TABLE node_accounts DROP CONSTRAINT node_account_singleton_value",
		"DROP INDEX node_account_singleton",
	} {
		if _, err := repository.pool.Exec(ctx, statement); err != nil {
			t.Fatalf("lift singleton guard: %v", err)
		}
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", account.String()); err != nil {
		t.Fatal(err)
	}
}

// A leftover reservation (logical mailbox with a provider mailbox row still
// waiting for a baseline, but no enabled configuration) is not a provider
// account: it is never reported as waiting and never makes the page fail.
func TestMailModeLiveReservationIsNeverAWaitingAccount(t *testing.T) {
	repository, primary := liveRepository(t)
	secondary := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	reservation := logicalMailboxID(t, []byte("reservation-left-behind-01234567"))
	ctx := context.Background()
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, primary, "ada@example.test", provider.GoogleOAuthClientWeb)
	seedLiveProjectedMessageRaw(t, repository, liveAccount, primary, "1789")
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, reservation, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	page, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Bootstrap: true, AfterOrdinal: -1, Limit: 50, ExcludeWaitingAccounts: true})
	if err != nil || len(page.WaitingAccounts) != 0 || len(page.Scope) != 1 || page.Scope[0].LogicalMailbox != primary {
		t.Fatalf("with a reservation = %#v, %v; want no waiting account and the primary in scope", page, err)
	}
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, secondary, "grace@example.test", provider.GoogleOAuthClientDesktop)
	page, err = repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Bootstrap: true, AfterOrdinal: -1, Limit: 50, ExcludeWaitingAccounts: true})
	if err != nil || len(page.WaitingAccounts) != 1 || page.WaitingAccounts[0] != secondary {
		t.Fatalf("with a reservation and a configured waiting account = %#v, %v; want only the configured account waiting", page.WaitingAccounts, err)
	}
}

// An account's failing state is its worst unblocked mailbox: the most
// consecutive failures and their tag. Blocked mailboxes are the block's, and
// a successful sync (failure_count back to 0) clears it.
func TestMailAccountsLiveReportTheFailingMailbox(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := logicalMailboxID(t, []byte("failing-account-0123456789abcdef"))
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, logical, "INBOX", 1, liveGenericSessionConfig(logical, "plain@example.test")); err != nil {
		t.Fatal(err)
	}
	load := func() MailAccountRow {
		t.Helper()
		rows, err := repository.LoadMailAccounts(ctx, liveAccount)
		if err != nil || len(rows) != 1 {
			t.Fatalf("accounts = %#v, %v", rows, err)
		}
		return rows[0]
	}
	if row := load(); row.FailureCount != 0 || row.FailingErrorTag != "" {
		t.Fatalf("healthy account = %#v", row)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET failure_count=2,last_error_tag='unavailable' WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if row := load(); row.FailureCount != 2 || row.FailingErrorTag != vocabulary.ErrorUnavailable || row.BlockedErrorTag != "" {
		t.Fatalf("failing account = %#v, want two unavailable failures", row)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag='authentication',last_error_tag='authentication' WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if row := load(); row.FailureCount != 0 || row.BlockedErrorTag != vocabulary.ErrorAuthentication {
		t.Fatalf("blocked account = %#v, want the block and no separate failure", row)
	}
}

// shimLegacyPlaintextContent lets current write paths, which seal message
// bodies (0077), ingest into a pre-tenancy schema the way that schema's own
// binary would read them: it adds 0077's sealed body columns and seals under
// a fixed tenant. It also adds 0082's List-Unsubscribe columns, which the
// current message read and write paths name. The returned function, called
// before the real migrations run, rewrites every sealed body as the legacy
// plaintext row and drops the shim columns, so 0082 applies as it would in
// production.
func shimLegacyPlaintextContent(t *testing.T, ctx context.Context, repository *Repository) func() {
	t.Helper()
	fixed := tenant.NewID()
	repository.SetContentSealer(contentseal.New(liveContentKeys, func(context.Context) (tenant.ID, error) { return fixed, nil }))
	if _, err := repository.raw.Exec(ctx, "ALTER TABLE node_message_bodies ADD COLUMN body_sealed bytea, ADD COLUMN html_body_sealed bytea, ADD COLUMN list_unsubscribe text, ADD COLUMN list_unsubscribe_sealed bytea, ADD COLUMN list_unsubscribe_post text, ADD COLUMN list_unsubscribe_post_sealed bytea"); err != nil {
		t.Fatalf("shim sealed body columns: %v", err)
	}
	return func() {
		t.Helper()
		rows, err := repository.raw.Query(ctx, "SELECT account_id::text,message_id,body_sealed,html_body_sealed FROM node_message_bodies WHERE body_sealed IS NOT NULL OR html_body_sealed IS NOT NULL")
		if err != nil {
			t.Fatal(err)
		}
		type sealedBody struct {
			account, message string
			text, html       []byte
		}
		var bodies []sealedBody
		for rows.Next() {
			var body sealedBody
			if err := rows.Scan(&body.account, &body.message, &body.text, &body.html); err != nil {
				t.Fatal(err)
			}
			bodies = append(bodies, body)
		}
		rows.Close()
		for _, body := range bodies {
			row := messageBodyRow(body.account, body.message)
			text, err := repository.openText(ctx, contentseal.BodyText, row, "", body.text)
			if err != nil {
				t.Fatal(err)
			}
			var html *string
			if body.html != nil {
				opened, err := repository.openText(ctx, contentseal.BodyHTML, row, "", body.html)
				if err != nil {
					t.Fatal(err)
				}
				html = &opened
			}
			if _, err := repository.raw.Exec(ctx, "UPDATE node_message_bodies SET body=$3, html_body=COALESCE($4,html_body) WHERE account_id=$1 AND message_id=$2", body.account, body.message, text, html); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := repository.raw.Exec(ctx, "ALTER TABLE node_message_bodies DROP COLUMN body_sealed, DROP COLUMN html_body_sealed, DROP COLUMN list_unsubscribe, DROP COLUMN list_unsubscribe_sealed, DROP COLUMN list_unsubscribe_post, DROP COLUMN list_unsubscribe_post_sealed"); err != nil {
			t.Fatalf("remove sealed body column shim: %v", err)
		}
		withLiveSealer(repository)
	}
}

// shimLegacySearchScope lets the current projection commit write a
// pre-0081 schema: it adds node_messages.search_scope and empty settings
// tables (every account then has the config default), and removes them so
// 0081 applies as it would in production.
func shimLegacySearchScope(t *testing.T, ctx context.Context, repository *Repository) func() {
	t.Helper()
	for _, statement := range []string{
		"ALTER TABLE node_messages ADD COLUMN search_scope smallint NOT NULL DEFAULT 2",
		// The projection upsert writes auto_submitted (0102) too.
		"ALTER TABLE node_messages ADD COLUMN auto_submitted boolean NOT NULL DEFAULT false",
		// And conversation_key (0106).
		"ALTER TABLE node_messages ADD COLUMN conversation_key text",
		"CREATE TABLE node_search_settings (account_id uuid NOT NULL, body_index boolean NOT NULL)",
		"CREATE TABLE node_search_mailbox_overrides (account_id uuid NOT NULL, logical_mailbox bytea NOT NULL, body_index boolean NOT NULL)",
		"CREATE TABLE node_search_applied (account_id uuid NOT NULL, logical_mailbox bytea NOT NULL, scope smallint NOT NULL)",
		// A published change writes flags_only (0118).
		"ALTER TABLE node_projection_changes ADD COLUMN flags_only boolean NOT NULL DEFAULT false",
	} {
		if _, err := repository.raw.Exec(ctx, statement); err != nil {
			t.Fatalf("shim search scope: %v", err)
		}
	}
	return func() {
		t.Helper()
		if _, err := repository.raw.Exec(ctx, "ALTER TABLE node_messages DROP COLUMN search_scope, DROP COLUMN auto_submitted, DROP COLUMN conversation_key; DROP TABLE node_search_settings, node_search_mailbox_overrides, node_search_applied; ALTER TABLE node_projection_changes DROP COLUMN flags_only"); err != nil {
			t.Fatalf("remove search scope shim: %v", err)
		}
	}
}

// NA-1: an account that finished its first import stays in the delta scope when it gains a folder that is not
// imported yet (one the Node creates itself, as its Snoozed folder). The folder is left out by itself. The account
// used to go back to waiting: its new Inbox mail reached no device and its snapshot was refused until the folder was
// imported, and the scope changed twice, each change a full re-mirror on every device.
func TestMailModeLiveAFolderAddedAfterTheFirstImportDoesNotMakeTheAccountWait(t *testing.T) {
	repository, primary := liveRepository(t)
	ctx := context.Background()
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, primary, "ada@example.test", provider.GoogleOAuthClientWeb)
	seedLiveProjectedMessageRaw(t, repository, liveAccount, primary, "1789")
	bootstrap, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Bootstrap: true, AfterOrdinal: -1, Limit: 50, ExcludeWaitingAccounts: true})
	if err != nil || len(bootstrap.WaitingAccounts) != 0 || len(bootstrap.Scope) != 1 {
		t.Fatalf("bootstrap = %#v, %v; want the imported account in scope", bootstrap, err)
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, primary, "Plainpost/Snoozed", 1); err != nil {
		t.Fatal(err)
	}
	seedLiveProjectedMessageRaw(t, repository, liveAccount, primary, "1800")
	page, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: bootstrap.Head, AfterRevision: bootstrap.Head, AfterOrdinal: -1, Limit: 50, ExcludeWaitingAccounts: true})
	if err != nil || len(page.WaitingAccounts) != 0 || len(page.Changes) == 0 {
		t.Fatalf("deltas after the new folder = %#v, %v; want the new Inbox mail and no waiting account", page, err)
	}
	if !sameClientProjectionScope(page.Scope, bootstrap.Scope) {
		t.Fatalf("scope %v changed to %v: every device's cursor would go stale", bootstrap.Scope, page.Scope)
	}
	if snapshot, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 10, LogicalMailboxes: []identity.LogicalMailboxID{primary}}); err != nil || len(snapshot.Messages) != 2 {
		t.Fatalf("snapshot with the folder still importing = %#v, %v; want both messages", snapshot, err)
	}
}
