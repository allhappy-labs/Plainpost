package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// isolationTenant is one seeded tenant of the isolation suite.
type isolationTenant struct {
	record  tenant.Record
	ctx     context.Context
	account identity.AccountID
	// imported is the logical mailbox of the provider import; mailbox holds
	// the projected provider delta.
	imported identity.LogicalMailboxID
	mailbox  identity.LogicalMailboxID
	verifier []byte
}

// tenantIsolationLive is the §15 isolation fixture: a schema migrated by the
// migrator (a superuser, so it bypasses RLS) and served by a runtime role that
// owns nothing and does not bypass RLS.
type tenantIsolationLive struct {
	schema string
	role   string
	// owner is the migrator: it owns the tables and bypasses RLS.
	owner *Repository
	// runtime is a multi-mode repository whose session role is the runtime role.
	runtime *Repository
	// transit is the fake OpenBao Transit behind keys, the OpenBao provider
	// (over the runtime repository's node_tenant_keys) that seedTenant
	// provisions each tenant's key with and that both repositories seal under.
	transit   *openbaotest.Transit
	tokenFile string
	keys      tenantkeys.Provider
	a, b      isolationTenant
}

const isolationProviderIdentity = "same@example.com"

func newTenantIsolationLive(t *testing.T) *tenantIsolationLive {
	t.Helper()
	_, schema := liveSchema(t)
	ctx := context.Background()
	owner := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	var superuser bool
	if err := owner.raw.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser); err != nil {
		t.Fatal(err)
	}
	if !superuser {
		t.Skip("the isolation suite needs a superuser TEST_POSTGRES_URL to create its runtime role")
	}
	if err := owner.Migrate(ctx); err != nil {
		t.Fatalf("multi-mode Migrate as the migrator: %v", err)
	}
	role := fmt.Sprintf("plainpost_rt_%d", time.Now().UnixNano())
	if _, err := owner.raw.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+liveRuntimePassword+"' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = owner.raw.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = owner.raw.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	if err := owner.GrantRuntimeRole(ctx, role); err != nil {
		t.Fatalf("GrantRuntimeRole: %v", err)
	}
	// The runtime role logs in as itself, as in production: CheckTenancy
	// refuses a session whose login role differs (a superuser session with
	// role=<rt> could RESET ROLE).
	runtime := openLiveLoginRepository(t, schema, role)
	var currentUser, sessionUser string
	var bypass bool
	if err := runtime.raw.QueryRow(ctx, "SELECT current_user, session_user, rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user").Scan(&currentUser, &sessionUser, &bypass); err != nil || currentUser != role || sessionUser != role || bypass {
		t.Fatalf("runtime session role = %q/%q bypass=%t err=%v; want %s logged in without bypass", currentUser, sessionUser, bypass, err, role)
	}
	fixture := &tenantIsolationLive{schema: schema, role: role, owner: owner, runtime: runtime, transit: openbaotest.NewTransit(t)}
	fixture.tokenFile = filepath.Join(t.TempDir(), "openbao-token")
	if err := os.WriteFile(fixture.tokenFile, []byte(fixture.transit.Token()), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.keys = fixture.openBaoProvider(t, runtime)
	runtime.SetContentSealer(contentseal.New(fixture.keys, runtime.TenantOf))
	owner.SetContentSealer(contentseal.New(fixture.keys, owner.TenantOf))
	fixture.a = fixture.seedTenant(t, "A-HOST.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	fixture.b = fixture.seedTenant(t, "B-HOST.tail0000.ts.net", "b0000000-0000-4000-8000-00000000000b", 0xb1)
	return fixture
}

// openBaoProvider is a new OpenBao provider (an empty key cache) over the
// fixture's fake Transit, whose wrapped keys live in store.
func (f *tenantIsolationLive) openBaoProvider(t *testing.T, store tenantkeys.WrappedKeyStore) tenantkeys.Provider {
	t.Helper()
	keys, err := tenantkeys.NewOpenBaoProvider(tenantkeys.OpenBaoConfig{Addr: f.transit.URL(), Mount: "transit", TokenFile: f.tokenFile}, store)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// seedTenant creates a tenant and its key through the runtime role and seeds
// it through the repository API in the tenant's context.
func (f *tenantIsolationLive) seedTenant(t *testing.T, host, account string, seed byte) isolationTenant {
	t.Helper()
	origin, err := tenant.CanonicalOrigin(host)
	if err != nil {
		t.Fatal(err)
	}
	record, err := f.runtime.CreateTenant(context.Background(), origin)
	if err != nil {
		t.Fatalf("CreateTenant(%s): %v", origin, err)
	}
	if record.ID.IsZero() || record.Origin != origin || record.Lifecycle != tenant.Active || record.Installation || record.CreatedAt.IsZero() {
		t.Fatalf("CreateTenant(%s) = %+v", origin, record)
	}
	// As the tenant admin flow will (P0-5): the key right after the tenant.
	if err := f.keys.Create(context.Background(), record.ID); err != nil {
		t.Fatalf("keys.Create(%s): %v", origin, err)
	}
	seeded := isolationTenant{
		record:   record,
		ctx:      tenant.WithID(context.Background(), record.ID),
		account:  mustAccountID(account),
		imported: logicalMailboxID(t, bytes.Repeat([]byte{seed}, 32)),
		mailbox:  logicalMailboxID(t, bytes.Repeat([]byte{seed + 1}, 32)),
		verifier: []byte("verifier-" + host),
	}
	ctx, repository := seeded.ctx, f.runtime
	if err := repository.EnsureAccount(ctx, seeded.account); err != nil {
		t.Fatalf("EnsureAccount: %v", err)
	}
	// Provider import with the same identity in every tenant.
	if err := repository.ReserveProviderImport(ctx, seeded.account, seeded.imported); err != nil {
		t.Fatalf("ReserveProviderImport: %v", err)
	}
	if state, _, err := repository.CommitProviderImport(ctx, isolationImportRecord(seeded.account, seeded.imported, isolationProviderIdentity)); err != nil || state != provider.ImportStateCreated {
		t.Fatalf("CommitProviderImport = %q, %v", state, err)
	}
	// Mailboxes and a provider delta with two messages.
	if err := repository.EnsureProviderMailbox(ctx, seeded.account, seeded.mailbox, "inbox", 1); err != nil {
		t.Fatalf("EnsureProviderMailbox: %v", err)
	}
	delta := testDelta(seeded.mailbox, 1, "message-1", "thread-1", "raw-1", "first", 0)
	second := testDelta(seeded.mailbox, 1, "message-2", "thread-1", "raw-2", "second", 0)
	delta.Messages = append(delta.Messages, second.Messages...)
	delta.Memberships = append(delta.Memberships, second.Memberships...)
	if err := repository.CommitProviderDelta(ctx, seeded.account, delta); err != nil {
		t.Fatalf("CommitProviderDelta: %v", err)
	}
	// A user record.
	if _, err := repository.ApplyUserRecordWrite(ctx, seeded.account, userrecord.Write{OperationID: "op-record", Kind: userrecord.KindTemplate, RecordID: "template-1", Payload: []byte(`{"v":1}`), Device: userRecordDevice(t)}); err != nil {
		t.Fatalf("ApplyUserRecordWrite: %v", err)
	}
	// A tenant-scope record, its payload naming the tenant.
	if _, err := repository.ApplyUserRecordWrite(ctx, seeded.account, userrecord.Write{OperationID: "op-tenant-record", Kind: userrecord.KindTemplate, RecordID: "team-template",
		Payload: tenantRecordSeed(seeded), Device: userRecordDevice(t), Scope: userrecord.ScopeTenant}); err != nil {
		t.Fatalf("ApplyUserRecordWrite (tenant scope): %v", err)
	}
	// A conversation object, its comment naming the tenant.
	if _, err := repository.ApplyConversationObjectWrite(ctx, seeded.account, liveConversationComment(seeded.imported, "person-"+seeded.record.Origin, "op-comment",
		"a.6f1d2c3b-4a5e-4f60-8172-839405162738", seeded.record.ID.String())); err != nil {
		t.Fatalf("ApplyConversationObjectWrite: %v", err)
	}
	// A scheduled job.
	registry := scheduler.NewRegistry()
	registry.Register(stubHandler{kind: scheduler.KindFollowUp})
	if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET authority_epoch=1 WHERE account_id=$1 AND id=$2", seeded.account.String(), seeded.imported.Bytes()); err != nil {
		t.Fatal(err)
	}
	if result, err := repository.ApplyScheduledJobOperation(ctx, seeded.account, scheduleOp(t, seeded.imported, "op-job", "job-1", time.Now().UTC().Add(time.Hour)), registry); err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("ApplyScheduledJobOperation = %#v, %v", result, err)
	}
	// A completed draft upload.
	content := bytes.Repeat([]byte(host), 64)
	key := DraftUploadKey{Digest: sha256.Sum256(content), TotalBytes: int64(len(content))}
	if received, err := repository.PutDraftUploadChunk(ctx, seeded.account, key, 0, content, time.Now().UTC()); err != nil || received != key.TotalBytes {
		t.Fatalf("PutDraftUploadChunk = %d, %v", received, err)
	}
	// The bootstrap verifier.
	if err := repository.PutBootstrapVerifier(ctx, seeded.verifier); err != nil {
		t.Fatalf("PutBootstrapVerifier: %v", err)
	}
	return seeded
}

// tenantRecordSeed is the payload of the tenant-scope record seedTenant writes: it names the tenant.
func tenantRecordSeed(seeded isolationTenant) []byte {
	return []byte(`{"tenant":"` + seeded.record.ID.String() + `"}`)
}

func isolationImportRecord(account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string) provider.ProviderImportRecord {
	record := liveGmailImportRecord(logical, providerIdentity, 1)
	record.Account = account
	record.Session.Account = account
	return record
}

// tenantTables enumerates the schema's tenant tables through
// Repository.TenantTables (TestLiveTenantTablesAreTheCatalogsInReferenceOrder
// checks it against the catalog).
func (f *tenantIsolationLive) tenantTables(t *testing.T) []string {
	t.Helper()
	tables, err := f.owner.TenantTables(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) < 88 {
		t.Fatalf("catalog enumeration returned %d tenant tables, want at least 88", len(tables))
	}
	return tables
}

func (f *tenantIsolationLive) ownerCount(t *testing.T, table string, id tenant.ID) int64 {
	t.Helper()
	var count int64
	if err := f.owner.raw.QueryRow(context.Background(), "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()+" WHERE tenant_id = $1", id.String()).Scan(&count); err != nil {
		t.Fatalf("owner count of %s: %v", table, err)
	}
	return count
}

func (f *tenantIsolationLive) runtimeCount(t *testing.T, ctx context.Context, table string) int64 {
	t.Helper()
	var count int64
	if err := f.runtime.pool.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&count); err != nil {
		t.Fatalf("runtime count of %s: %v", table, err)
	}
	return count
}

func TestLiveIsolationEveryTableSeesOnlyItsTenant(t *testing.T) {
	f := newTenantIsolationLive(t)
	populated := map[string]bool{}
	for _, table := range f.tenantTables(t) {
		for _, seeded := range []isolationTenant{f.a, f.b} {
			want := f.ownerCount(t, table, seeded.record.ID)
			if got := f.runtimeCount(t, seeded.ctx, table); got != want {
				t.Errorf("%s: runtime count in %s's context = %d, want the owner's count %d for that tenant", table, seeded.record.Origin, got, want)
			}
		}
		populated[table] = f.ownerCount(t, table, f.a.record.ID) > 0 && f.ownerCount(t, table, f.b.record.ID) > 0
	}
	for _, table := range []string{"node_accounts", "node_messages", "node_message_bodies", "node_user_records", "node_tenant_records", "node_tenant_record_heads", "node_tenant_record_operations", "node_scheduled_jobs", "node_provider_imports", "node_draft_uploads", "node_draft_upload_chunks", "node_bootstrap_verifiers",
		"node_conversation_objects", "node_conversation_object_heads", "node_conversation_object_operations"} {
		if !populated[table] {
			t.Errorf("%s is not seeded in both tenants; the isolation proof would be vacuous for it", table)
		}
	}
	for _, seeded := range []isolationTenant{f.a, f.b} {
		page, err := f.runtime.TenantRecordChanges(seeded.ctx, 0, 10)
		if err != nil || len(page.Records) != 1 || page.Revision != 1 || !bytes.Equal(page.Records[0].Payload, tenantRecordSeed(seeded)) {
			t.Errorf("TenantRecordChanges in %s = %+v, %v; want its own one record", seeded.record.Origin, page, err)
		}
		objects, err := f.runtime.ConversationObjectChanges(seeded.ctx, seeded.account, "anyone", convobjects.ChangesRequest{Scope: identity.EncodeLogicalMailboxID(seeded.imported), Limit: 10})
		if err != nil || len(objects.Objects) != 1 || !strings.Contains(string(objects.Objects[0].Payload), seeded.record.ID.String()) {
			t.Errorf("ConversationObjectChanges in %s = %+v, %v; want its own one comment", seeded.record.Origin, objects, err)
		}
		verifier, found, err := f.runtime.BootstrapVerifier(seeded.ctx)
		if err != nil || !found || !bytes.Equal(verifier, seeded.verifier) {
			t.Errorf("BootstrapVerifier in %s = %q, %t, %v; want %q", seeded.record.Origin, verifier, found, err, seeded.verifier)
		}
	}
}

func TestLiveIsolationNoTenantSeesNothing(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	tables := f.tenantTables(t)
	var ownerTotal int64
	for _, table := range tables {
		var count int64
		if err := f.owner.raw.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&count); err != nil {
			t.Fatal(err)
		}
		ownerTotal += count
	}
	if ownerTotal == 0 {
		t.Fatal("owner sees no rows; the no-tenant proof would be vacuous")
	}
	tx, err := f.runtime.raw.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var setting *string
	if err := tx.QueryRow(ctx, "SELECT current_setting('plainpost.tenant_id', true)").Scan(&setting); err != nil {
		t.Fatal(err)
	}
	if setting != nil && *setting != "" {
		t.Fatalf("raw runtime transaction has plainpost.tenant_id = %q, want unset", *setting)
	}
	for _, table := range tables {
		var count int64
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&count); err != nil {
			t.Fatalf("runtime count of %s without a tenant: %v", table, err)
		}
		if count != 0 {
			t.Errorf("%s: runtime without a tenant counts %d rows, want 0", table, count)
		}
	}
	if _, _, err := f.runtime.BootstrapVerifier(ctx); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("BootstrapVerifier without a tenant = %v, want tenant.ErrNoTenant", err)
	}
}

// TestLiveIsolationCrossTenantStatementsSeeNothing: in A's context the runtime
// role cannot read, update or delete B's rows, even naming them by key, and
// cannot move a row into B or write one there.
func TestLiveIsolationCrossTenantStatementsSeeNothing(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := f.a.ctx
	bMessages := f.ownerCount(t, "node_messages", f.b.record.ID)
	bAccounts := f.ownerCount(t, "node_accounts", f.b.record.ID)
	if bMessages == 0 || bAccounts != 1 {
		t.Fatalf("B holds %d messages and %d accounts, want both seeded", bMessages, bAccounts)
	}
	var visible int64
	if err := f.runtime.pool.QueryRow(ctx, "SELECT count(*) FROM node_messages WHERE account_id = $1", f.b.account.String()).Scan(&visible); err != nil || visible != 0 {
		t.Fatalf("SELECT of B's messages in A = %d, %v; want 0", visible, err)
	}
	if err := f.runtime.pool.QueryRow(ctx, "SELECT count(*) FROM node_accounts WHERE tenant_id = $1", f.b.record.ID.String()).Scan(&visible); err != nil || visible != 0 {
		t.Fatalf("SELECT of B's tenant rows in A = %d, %v; want 0", visible, err)
	}
	if _, err := f.runtime.ReadMessage(ctx, f.b.account, "message-1"); err == nil {
		t.Fatal("ReadMessage of B's account in A succeeded")
	}
	tag, err := f.runtime.pool.Exec(ctx, "UPDATE node_messages SET subject = 'stolen' WHERE account_id = $1", f.b.account.String())
	if err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("UPDATE of B's messages in A = %v, %v; want 0 rows", tag, err)
	}
	tag, err = f.runtime.pool.Exec(ctx, "DELETE FROM node_messages WHERE tenant_id = $1", f.b.record.ID.String())
	if err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("DELETE of B's messages in A = %v, %v; want 0 rows", tag, err)
	}
	tag, err = f.runtime.pool.Exec(ctx, "DELETE FROM node_accounts WHERE id = $1", f.b.account.String())
	if err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("DELETE of B's account in A = %v, %v; want 0 rows", tag, err)
	}
	// Moving A's own row into B fails the policy's WITH CHECK.
	_, err = f.runtime.pool.Exec(ctx, "UPDATE node_user_records SET tenant_id = $1", f.b.record.ID.String())
	assertSQLState(t, "UPDATE moving A's rows into B", err, "42501")
	// Writing a row for B from A's context fails it too.
	_, err = f.runtime.pool.Exec(ctx, "INSERT INTO node_bootstrap_verifiers (tenant_id, descriptor) VALUES ($1, 'x')", f.b.record.ID.String())
	assertSQLState(t, "INSERT naming B in A", err, "42501")
	if got := f.ownerCount(t, "node_messages", f.b.record.ID); got != bMessages {
		t.Fatalf("B's messages = %d after A's statements, want %d", got, bMessages)
	}
	var subjects int64
	if err := f.owner.raw.QueryRow(context.Background(), "SELECT count(*) FROM node_messages WHERE subject = 'stolen'").Scan(&subjects); err != nil || subjects != 0 {
		t.Fatalf("messages changed by A's UPDATE = %d, %v; want 0", subjects, err)
	}
	if got := f.ownerCount(t, "node_accounts", f.b.record.ID); got != 1 {
		t.Fatalf("B's accounts = %d after A's DELETE, want 1", got)
	}
	if got, want := f.ownerCount(t, "node_user_records", f.b.record.ID), f.runtimeCount(t, f.b.ctx, "node_user_records"); got != want || got != 1 {
		t.Fatalf("B's user records = %d (runtime %d), want 1", got, want)
	}
}

func TestLiveIsolationUniquePerTenant(t *testing.T) {
	f := newTenantIsolationLive(t)
	for _, seeded := range []isolationTenant{f.a, f.b} {
		record, found, err := f.runtime.LookupProviderImportByIdentity(seeded.ctx, seeded.account, isolationProviderIdentity)
		if err != nil || !found || record.Logical != seeded.imported {
			t.Fatalf("LookupProviderImportByIdentity in %s = %+v, %t, %v; want its own import", seeded.record.Origin, record, found, err)
		}
	}
	forbidden := []string{f.a.record.ID.String(), f.a.account.String()}
	// Through the API: the same identity on another logical mailbox of B.
	other := logicalMailboxID(t, bytes.Repeat([]byte{0xbe}, 32))
	if err := f.runtime.ReserveProviderImport(f.b.ctx, f.b.account, other); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.runtime.CommitProviderImport(f.b.ctx, isolationImportRecord(f.b.account, other, isolationProviderIdentity))
	if err == nil {
		t.Fatal("a duplicate provider identity inside B succeeded")
	}
	assertNoneOf(t, "API duplicate in B", err.Error(), forbidden)
	// Through SQL: the database's own unique violation names only B's key.
	_, err = f.runtime.pool.Exec(f.b.ctx, "INSERT INTO node_google_provider_identities (account_id, provider_identity_normalized) VALUES ($1, $2)", f.b.account.String(), isolationProviderIdentity)
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != "23505" {
		t.Fatalf("duplicate identity row in B = %v, want 23505", err)
	}
	assertNoneOf(t, "SQL duplicate in B", strings.Join([]string{pgError.Error(), pgError.Detail, pgError.Hint, pgError.Where}, "\n"), forbidden)
}

func TestLiveIsolationForeignKeysStayInTenant(t *testing.T) {
	f := newTenantIsolationLive(t)
	logical := logicalMailboxID(t, bytes.Repeat([]byte{0xfa}, 32))
	before := f.ownerCount(t, "node_logical_mailboxes", f.a.record.ID)
	_, err := f.runtime.pool.Exec(f.a.ctx, "INSERT INTO node_logical_mailboxes (account_id, id) VALUES ($1, $2)", f.b.account.String(), logical.Bytes())
	assertSQLState(t, "mailbox in A naming B's account", err, "23503")
	if err := f.runtime.EnsureProviderMailbox(f.a.ctx, f.b.account, logical, "inbox", 1); err == nil {
		t.Fatal("EnsureProviderMailbox in A for B's account succeeded")
	}
	if got := f.ownerCount(t, "node_logical_mailboxes", f.a.record.ID); got != before {
		t.Fatalf("A's logical mailboxes = %d, want the seeded %d", got, before)
	}
}

func TestLiveRuntimeRoleCannotReadDirectory(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	_, err := f.runtime.raw.Exec(ctx, "SELECT count(*) FROM node_tenants")
	assertSQLState(t, "runtime SELECT FROM node_tenants", err, "42501")
	_, err = f.runtime.raw.Exec(ctx, "UPDATE node_tenants SET lifecycle = 'paused'")
	assertSQLState(t, "runtime UPDATE node_tenants", err, "42501")
	_, err = f.runtime.raw.Exec(ctx, "SELECT plainpost_installation_tenant()")
	assertSQLState(t, "runtime plainpost_installation_tenant()", err, "42501")
	// The runtime leases are reachable only through their functions.
	_, err = f.runtime.raw.Exec(ctx, "SELECT count(*) FROM node_tenant_runtime_leases")
	assertSQLState(t, "runtime SELECT FROM node_tenant_runtime_leases", err, "42501")
	_, err = f.runtime.raw.Exec(ctx, "INSERT INTO node_tenant_runtime_leases (tenant_id, holder, address, fence, expires_at) VALUES ($1, 'h', 'https://h.test:443', 1, now())", f.a.record.ID.String())
	assertSQLState(t, "runtime INSERT INTO node_tenant_runtime_leases", err, "42501")
	_, err = f.runtime.raw.Exec(ctx, "DELETE FROM node_tenant_runtime_leases")
	assertSQLState(t, "runtime DELETE FROM node_tenant_runtime_leases", err, "42501")
	_, err = f.runtime.raw.Exec(ctx, "SELECT count(*) FROM node_tenant_runtime_holders")
	assertSQLState(t, "runtime SELECT FROM node_tenant_runtime_holders", err, "42501")
	_, err = f.runtime.raw.Exec(ctx, "INSERT INTO node_tenant_runtime_holders (holder, seen_until) VALUES ('h', now())")
	assertSQLState(t, "runtime INSERT INTO node_tenant_runtime_holders", err, "42501")
	_, err = f.runtime.raw.Exec(ctx, "DELETE FROM node_tenant_runtime_holders")
	assertSQLState(t, "runtime DELETE FROM node_tenant_runtime_holders", err, "42501")
	if _, err := f.runtime.TenantRuntimeBalance(ctx, "isolation-probe", time.Second, true); err != nil {
		t.Fatalf("TenantRuntimeBalance as the runtime role = %v", err)
	}
	// Out again: a checked-in holder counts in the claim's fair share below.
	if _, err := f.runtime.TenantRuntimeBalance(ctx, "isolation-probe", 0, false); err != nil {
		t.Fatalf("TenantRuntimeBalance check-out as the runtime role = %v", err)
	}
	claims, err := f.runtime.ClaimTenantRuntimes(ctx, "runtime-holder", "https://cell.test:8443", time.Minute, 8, nil)
	if err != nil || len(claims) != 2 {
		t.Fatalf("runtime ClaimTenantRuntimes = %+v, %v; want tenants A and B", claims, err)
	}
	if held, err := f.runtime.TenantRuntimeHeld(ctx, "runtime-holder", claims[0]); err != nil || !held {
		t.Fatalf("runtime TenantRuntimeHeld = %t, %v", held, err)
	}
	if address, found, err := f.runtime.TenantRuntimeHolder(ctx, claims[0].Tenant); err != nil || !found || address != "https://cell.test:8443" {
		t.Fatalf("runtime TenantRuntimeHolder = %q, %t, %v", address, found, err)
	}
	if err := f.runtime.ReleaseTenantRuntime(ctx, "runtime-holder", claims[0]); err != nil {
		t.Fatalf("runtime ReleaseTenantRuntime = %v", err)
	}
	var id string
	var installation bool
	if err := f.runtime.raw.QueryRow(ctx, "SELECT tenant_id::text, installation FROM plainpost_tenant_by_host($1)", f.a.record.Origin).Scan(&id, &installation); err != nil || id != f.a.record.ID.String() || installation {
		t.Fatalf("runtime plainpost_tenant_by_host = %s, %t, %v; want A", id, installation, err)
	}
	// The runtime role passes CheckTenancy; it is the role the serving process uses.
	if err := f.runtime.CheckTenancy(ctx); err != nil {
		t.Fatalf("CheckTenancy as the runtime role = %v", err)
	}
	// Only the definer functions reach the directory: PUBLIC may not call them.
	rows, err := f.owner.raw.Query(ctx, `SELECT p.proname FROM pg_proc p
WHERE p.pronamespace = current_schema()::regnamespace AND p.prosecdef
  AND has_function_privilege('public', p.oid, 'EXECUTE')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		t.Errorf("PUBLIC may execute SECURITY DEFINER function %s", name)
	}
}

func TestLiveDirectoryResolvesHosts(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	directory := f.runtime.TenantDirectory(time.Hour)
	origin, err := tenant.CanonicalOrigin("A-HOST.tail0000.ts.net")
	if err != nil {
		t.Fatal(err)
	}
	record, found, err := directory.ByHost(ctx, origin)
	if err != nil || !found || record.ID != f.a.record.ID || record.Origin != origin || record.Lifecycle != tenant.Active || record.Installation || !record.CreatedAt.Equal(f.a.record.CreatedAt) {
		t.Fatalf("ByHost(%s) = %+v, %t, %v; want A %+v", origin, record, found, err, f.a.record)
	}
	if record, found, err := directory.ByID(ctx, f.b.record.ID); err != nil || !found || record.Origin != f.b.record.Origin {
		t.Fatalf("ByID(B) = %+v, %t, %v; want B", record, found, err)
	}
	unknown, _ := tenant.CanonicalOrigin("nobody.tail0000.ts.net")
	if _, found, err := directory.ByHost(ctx, unknown); err != nil || found {
		t.Fatalf("ByHost(unknown) = %t, %v; want not found", found, err)
	}
	if _, found, err := directory.ByID(ctx, tenant.NewID()); err != nil || found {
		t.Fatalf("ByID(unknown) = %t, %v; want not found", found, err)
	}
	if _, found, err := directory.ByHost(ctx, "A-HOST.tail0000.ts.net"); err != nil || found {
		t.Fatalf("ByHost(raw host) = %t, %v; want not found: the directory does not canonicalize", found, err)
	}
	if err := f.runtime.SetTenantLifecycle(ctx, f.a.record.ID, tenant.Paused); err != nil {
		t.Fatal(err)
	}
	if record, _, _ := directory.ByHost(ctx, origin); record.Lifecycle != tenant.Active {
		t.Fatalf("cached ByHost lifecycle = %s before Forget, want the cached active", record.Lifecycle)
	}
	directory.Forget(f.a.record.ID)
	if record, found, err := directory.ByHost(ctx, origin); err != nil || !found || record.Lifecycle != tenant.Paused {
		t.Fatalf("ByHost after Forget = %+v, %t, %v; want paused", record, found, err)
	}
	if record, found, err := directory.ByID(ctx, f.a.record.ID); err != nil || !found || record.Lifecycle != tenant.Paused {
		t.Fatalf("ByID after Forget = %+v, %t, %v; want paused", record, found, err)
	}
	if err := f.runtime.SetTenantLifecycle(ctx, tenant.NewID(), tenant.Paused); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("SetTenantLifecycle(unknown) = %v, want ErrTenantNotFound", err)
	}
	if err := f.runtime.SetTenantLifecycle(ctx, f.a.record.ID, tenant.Lifecycle("gone")); err == nil {
		t.Fatal("SetTenantLifecycle with an unknown lifecycle succeeded")
	}
	// A negative entry expires after its short TTL.
	late, _ := tenant.CanonicalOrigin("late.tail0000.ts.net")
	if _, found, _ := directory.ByHost(ctx, late); found {
		t.Fatal("late tenant found before it exists")
	}
	created, err := f.runtime.CreateTenant(ctx, late)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, _ := directory.ByHost(ctx, late); found {
		t.Fatal("negative cache entry did not hold")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		record, found, err := directory.ByHost(ctx, late)
		if err != nil {
			t.Fatal(err)
		}
		if found {
			if record.ID != created.ID {
				t.Fatalf("late tenant = %s, want %s", record.ID, created.ID)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("negative cache entry outlived its TTL")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

const liveRuntimePassword = "plainpost-runtime-test"

// openLiveLoginRepository opens a multi-mode repository on schema that logs in
// as role (created LOGIN PASSWORD liveRuntimePassword).
func openLiveLoginRepository(t *testing.T, schema, role string) *Repository {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_POSTGRES_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.User = role
	cfg.ConnConfig.Password = liveRuntimePassword
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return withLiveSealer(newRepository(pool, tenant.Multi))
}

// createLiveLoginRole creates a granted LOGIN runtime role named
// <fixture role>_<suffix>, dropped at cleanup.
func (f *tenantIsolationLive) createLiveLoginRole(t *testing.T, suffix string) string {
	t.Helper()
	ctx := context.Background()
	role := f.role + "_" + suffix
	if _, err := f.owner.raw.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+liveRuntimePassword+"' NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.owner.raw.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = f.owner.raw.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	if err := f.owner.GrantRuntimeRole(ctx, role); err != nil {
		t.Fatal(err)
	}
	return role
}

func TestLiveCheckTenancyRefusesOwnerRuntime(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	if err := f.runtime.CheckTenancy(ctx); err != nil {
		t.Fatalf("CheckTenancy as the runtime role = %v", err)
	}
	if err := f.owner.CheckTenancy(ctx); !errors.Is(err, ErrUnsafeRuntimeRole) {
		t.Fatalf("CheckTenancy as the owner (superuser) = %v, want ErrUnsafeRuntimeRole", err)
	}
	exec := func(statement string) {
		t.Helper()
		if _, err := f.owner.raw.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	schema := pgx.Identifier{f.schema}.Sanitize()
	cases := []struct {
		name  string
		setup func(role string) func()
		// viaRole reaches the role through a superuser session's role=
		// startup parameter instead of logging in.
		viaRole bool
	}{
		{name: "session role differs from login", setup: func(string) func() { return func() {} }, viaRole: true},
		{name: "owns a table", setup: func(role string) func() {
			exec("ALTER TABLE node_bootstrap_verifiers OWNER TO " + role)
			return func() { exec("ALTER TABLE node_bootstrap_verifiers OWNER TO current_user") }
		}},
		{name: "member of a table owner", setup: func(role string) func() {
			owner := role + "_tbl"
			exec("CREATE ROLE " + owner + " NOLOGIN")
			exec("ALTER TABLE node_bootstrap_verifiers OWNER TO " + owner)
			exec("GRANT " + owner + " TO " + role)
			return func() {
				exec("ALTER TABLE node_bootstrap_verifiers OWNER TO current_user")
				exec("DROP ROLE " + owner)
			}
		}},
		{name: "owns the schema", setup: func(role string) func() {
			exec("ALTER SCHEMA " + schema + " OWNER TO " + role)
			return func() { exec("ALTER SCHEMA " + schema + " OWNER TO current_user") }
		}},
		{name: "CREATE on the schema", setup: func(role string) func() {
			exec("GRANT CREATE ON SCHEMA " + schema + " TO " + role)
			return func() { exec("REVOKE CREATE ON SCHEMA " + schema + " FROM " + role) }
		}},
		{name: "BYPASSRLS", setup: func(role string) func() {
			exec("ALTER ROLE " + role + " BYPASSRLS")
			return func() {}
		}},
		{name: "member of a BYPASSRLS role", setup: func(role string) func() {
			bypass := role + "_byp"
			exec("CREATE ROLE " + bypass + " NOLOGIN BYPASSRLS")
			exec("GRANT " + bypass + " TO " + role)
			return func() { exec("DROP ROLE " + bypass) }
		}},
		{name: "inherited member of a BYPASSRLS role", setup: func(role string) func() {
			bypass, middle := role+"_byp2", role+"_mid"
			exec("CREATE ROLE " + bypass + " NOLOGIN BYPASSRLS")
			exec("CREATE ROLE " + middle + " NOLOGIN NOINHERIT")
			exec("GRANT " + bypass + " TO " + middle)
			exec("GRANT " + middle + " TO " + role)
			return func() {
				exec("DROP ROLE " + middle)
				exec("DROP ROLE " + bypass)
			}
		}},
		// M4: the directory tables are reached only through their definers;
		// the restore gate and the erase fencing rely on it.
		{name: "INSERT on node_tenants", setup: func(role string) func() {
			exec("GRANT INSERT ON TABLE node_tenants TO " + role)
			return func() { exec("REVOKE ALL ON TABLE node_tenants FROM " + role) }
		}},
		{name: "UPDATE on node_tenant_erasures", setup: func(role string) func() {
			exec("GRANT UPDATE ON TABLE node_tenant_erasures TO " + role)
			return func() { exec("REVOKE ALL ON TABLE node_tenant_erasures FROM " + role) }
		}},
		{name: "SELECT on node_tenant_runtime_holders", setup: func(role string) func() {
			exec("GRANT SELECT ON TABLE node_tenant_runtime_holders TO " + role)
			return func() { exec("REVOKE ALL ON TABLE node_tenant_runtime_holders FROM " + role) }
		}},
		{name: "SELECT on node_tenant_runtime_leases", setup: func(role string) func() {
			exec("GRANT SELECT ON TABLE node_tenant_runtime_leases TO " + role)
			return func() { exec("REVOKE ALL ON TABLE node_tenant_runtime_leases FROM " + role) }
		}},
		{name: "DELETE on node_tenants through PUBLIC", setup: func(string) func() {
			exec("GRANT DELETE ON TABLE node_tenants TO PUBLIC")
			return func() { exec("REVOKE ALL ON TABLE node_tenants FROM PUBLIC") }
		}},
		{name: "TRUNCATE on node_tenant_erasures through a member role", setup: func(role string) func() {
			grantee := role + "_dir"
			exec("CREATE ROLE " + grantee + " NOLOGIN")
			exec("GRANT TRUNCATE ON TABLE node_tenant_erasures TO " + grantee)
			exec("GRANT " + grantee + " TO " + role)
			return func() {
				exec("REVOKE ALL ON TABLE node_tenant_erasures FROM " + grantee)
				exec("DROP ROLE " + grantee)
			}
		}},
		{name: "member of a superuser role", setup: func(role string) func() {
			exec("GRANT " + pgx.Identifier{currentRole(t, f.owner)}.Sanitize() + " TO " + role)
			return func() { exec("REVOKE " + pgx.Identifier{currentRole(t, f.owner)}.Sanitize() + " FROM " + role) }
		}},
	}
	for index, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			role := f.createLiveLoginRole(t, fmt.Sprintf("c%d", index))
			restore := test.setup(role)
			defer restore()
			repository := openLiveLoginRepository(t, f.schema, role)
			if test.viaRole {
				repository = openLiveSchemaRepository(t, f.schema, tenant.Multi, map[string]string{"role": role})
			}
			if err := repository.CheckTenancy(ctx); !errors.Is(err, ErrUnsafeRuntimeRole) {
				t.Fatalf("CheckTenancy for a runtime role that %s = %v, want ErrUnsafeRuntimeRole", test.name, err)
			}
		})
	}
	if err := f.runtime.CheckTenancy(ctx); err != nil {
		t.Fatalf("CheckTenancy as the runtime role after the cases = %v", err)
	}
	// Single mode: refused on a database with hosted tenants.
	single := openLiveSchemaRepository(t, f.schema, tenant.Single, nil)
	if err := single.CheckTenancy(ctx); !errors.Is(err, ErrMultiTenantDatabase) {
		t.Fatalf("single CheckTenancy on a hosted database = %v, want ErrMultiTenantDatabase", err)
	}
}

// TestLiveCheckTenancyRefusesDispatchDefinerUnderRLS: plainpost_due_job_tenants
// reads node_scheduled_jobs under forced RLS with no tenant set, so it sees
// rows only while its owner bypasses RLS. Owned by any other role it would
// silently find nothing due, and multi mode refuses to serve.
func TestLiveCheckTenancyRefusesDispatchDefinerUnderRLS(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	if err := f.runtime.CheckTenancy(ctx); err != nil {
		t.Fatalf("CheckTenancy with the migrator owning the definer = %v", err)
	}
	if _, err := f.runtime.ClaimTenantRuntimes(ctx, "definer-h", "https://definer.cell.test:8443", time.Minute, 8, nil); err != nil {
		t.Fatal(err)
	}
	later := time.Now().UTC().Add(2 * time.Hour)
	if due, err := f.runtime.DueJobTenants(ctx, "definer-h", later, 16); err != nil || len(due) != 2 {
		t.Fatalf("DueJobTenants under the migrator = %v, %v; want both tenants", due, err)
	}
	owner := fmt.Sprintf("plainpost_definer_%d", time.Now().UnixNano())
	exec := func(statement string) {
		t.Helper()
		if _, err := f.owner.raw.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	const function = "plainpost_due_job_tenants(text, timestamptz, int)"
	exec("CREATE ROLE " + owner + " NOLOGIN NOSUPERUSER NOBYPASSRLS")
	exec("GRANT USAGE ON SCHEMA " + pgx.Identifier{f.schema}.Sanitize() + " TO " + owner)
	exec("GRANT SELECT ON node_scheduled_jobs, node_tenant_runtime_leases, node_tenants TO " + owner)
	exec("ALTER FUNCTION " + function + " OWNER TO " + owner)
	t.Cleanup(func() {
		_, _ = f.owner.raw.Exec(context.Background(), "ALTER FUNCTION "+function+" OWNER TO current_user")
		_, _ = f.owner.raw.Exec(context.Background(), "DROP OWNED BY "+owner)
		_, _ = f.owner.raw.Exec(context.Background(), "DROP ROLE IF EXISTS "+owner)
	})
	// The failure the check prevents: RLS hides every job from the owner.
	if due, err := f.runtime.DueJobTenants(ctx, "definer-h", later, 16); err != nil || len(due) != 0 {
		t.Fatalf("DueJobTenants under a non-bypass owner = %v, %v; want the silent []", due, err)
	}
	if err := f.runtime.CheckTenancy(ctx); !errors.Is(err, ErrUnsafeDefinerOwner) {
		t.Fatalf("CheckTenancy with a non-bypass definer owner = %v, want ErrUnsafeDefinerOwner", err)
	}
	exec("ALTER ROLE " + owner + " BYPASSRLS")
	if err := f.runtime.CheckTenancy(ctx); err != nil {
		t.Fatalf("CheckTenancy with a BYPASSRLS definer owner = %v", err)
	}
	exec("ALTER ROLE " + owner + " NOBYPASSRLS")
	exec("ALTER FUNCTION " + function + " OWNER TO current_user")
	if err := f.runtime.CheckTenancy(ctx); err != nil {
		t.Fatalf("CheckTenancy after the owner is restored = %v", err)
	}
}

func currentRole(t *testing.T, repository *Repository) string {
	t.Helper()
	var role string
	if err := repository.raw.QueryRow(context.Background(), "SELECT current_user").Scan(&role); err != nil {
		t.Fatal(err)
	}
	return role
}

// TestLiveGrantRuntimeRoleRefusesPrivilegedRoles: the migrator never grants a
// runtime role that is, or is a member of, a superuser or BYPASSRLS role.
func TestLiveGrantRuntimeRoleRefusesPrivilegedRoles(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	for _, attribute := range []string{"BYPASSRLS", "SUPERUSER"} {
		role := f.role + "_" + strings.ToLower(attribute)
		if _, err := f.owner.raw.Exec(ctx, "CREATE ROLE "+role+" NOLOGIN "+attribute); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = f.owner.raw.Exec(context.Background(), "DROP ROLE IF EXISTS "+role) })
		if err := f.owner.GrantRuntimeRole(ctx, role); !errors.Is(err, ErrUnsafeRuntimeRole) {
			t.Fatalf("GrantRuntimeRole(%s role) = %v, want ErrUnsafeRuntimeRole", attribute, err)
		}
		member := role + "_member"
		if _, err := f.owner.raw.Exec(ctx, "CREATE ROLE "+member+" NOLOGIN IN ROLE "+role); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = f.owner.raw.Exec(context.Background(), "DROP ROLE IF EXISTS "+member) })
		if err := f.owner.GrantRuntimeRole(ctx, member); !errors.Is(err, ErrUnsafeRuntimeRole) {
			t.Fatalf("GrantRuntimeRole(member of a %s role) = %v, want ErrUnsafeRuntimeRole", attribute, err)
		}
	}
}

func TestLiveCheckTenancyRefusesInstallationDatabaseInMultiMode(t *testing.T) {
	repository, schema := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.CheckTenancy(ctx); err != nil {
		t.Fatalf("single CheckTenancy on a self-hosted database = %v", err)
	}
	role := fmt.Sprintf("plainpost_rt_%d", time.Now().UnixNano())
	if _, err := repository.raw.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+liveRuntimePassword+"' NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = repository.raw.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = repository.raw.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	if err := repository.GrantRuntimeRole(ctx, role); err != nil {
		t.Fatal(err)
	}
	runtime := openLiveLoginRepository(t, schema, role)
	if err := runtime.CheckTenancy(ctx); !errors.Is(err, ErrInstallationDatabase) {
		t.Fatalf("multi CheckTenancy on a self-hosted database = %v, want ErrInstallationDatabase", err)
	}
	multi := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	if err := multi.Migrate(ctx); !errors.Is(err, ErrInstallationDatabase) {
		t.Fatalf("multi Migrate on a self-hosted database = %v, want ErrInstallationDatabase", err)
	}
}

func TestLiveCreateTenantRefusesInstallationDatabase(t *testing.T) {
	repository, schema := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	multi := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	origin, _ := tenant.CanonicalOrigin("a.tail0000.ts.net")
	if _, err := multi.CreateTenant(ctx, origin); !errors.Is(err, ErrInstallationDatabase) {
		t.Fatalf("CreateTenant on a self-hosted database = %v, want ErrInstallationDatabase", err)
	}
	if _, count := installationTenantRows(t, ctx, repository); count != 1 {
		t.Fatalf("node_tenants rows = %d, want only the installation tenant", count)
	}
	if _, err := repository.CreateTenant(ctx, origin); err == nil {
		t.Fatal("CreateTenant on a single-mode repository succeeded")
	}
}

func TestLiveCreateTenantRefusesDuplicateAndNonCanonicalOrigins(t *testing.T) {
	_, schema := liveSchema(t)
	ctx := context.Background()
	multi := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	if err := multi.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	origin, _ := tenant.CanonicalOrigin("a.tail0000.ts.net")
	if _, err := multi.CreateTenant(ctx, origin); err != nil {
		t.Fatal(err)
	}
	if _, err := multi.CreateTenant(ctx, origin); !errors.Is(err, ErrTenantExists) {
		t.Fatalf("CreateTenant duplicate = %v, want ErrTenantExists", err)
	}
	for _, bad := range []string{"", "a.tail0000.ts.net", "https://A.tail0000.ts.net:443", "https://a.tail0000.ts.net", "http://b.tail0000.ts.net:443", "https://b.tail0000.ts.net:443/", "https://b.tail0000.ts.net:0443"} {
		if _, err := multi.CreateTenant(ctx, bad); err == nil || errors.Is(err, ErrTenantExists) {
			t.Errorf("CreateTenant(%q) = %v, want a non-canonical refusal", bad, err)
		}
	}
}

func TestLiveBootstrapVerifierReplacesAndBounds(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, found, err := repository.BootstrapVerifier(ctx); err != nil || found {
		t.Fatalf("BootstrapVerifier before any = %t, %v; want none", found, err)
	}
	if err := repository.PutBootstrapVerifier(ctx, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := repository.PutBootstrapVerifier(ctx, []byte("second")); err != nil {
		t.Fatal(err)
	}
	if got, found, err := repository.BootstrapVerifier(ctx); err != nil || !found || string(got) != "second" {
		t.Fatalf("BootstrapVerifier = %q, %t, %v; want the replacement", got, found, err)
	}
	for _, size := range []int{0, 4097} {
		if err := repository.PutBootstrapVerifier(ctx, make([]byte, size)); err == nil {
			t.Errorf("PutBootstrapVerifier(%d bytes) succeeded", size)
		}
	}
	if err := repository.PutBootstrapVerifier(ctx, bytes.Repeat([]byte{1}, 4096)); err != nil {
		t.Fatalf("PutBootstrapVerifier(4096 bytes) = %v", err)
	}
}

// TestLiveGrantRuntimeRoleIsIdempotentAndExact runs the grant twice and checks
// the runtime role's privileges against the catalog.
func TestLiveGrantRuntimeRoleIsIdempotentAndExact(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	if err := f.owner.GrantRuntimeRole(ctx, f.role); err != nil {
		t.Fatalf("second GrantRuntimeRole = %v", err)
	}
	var missing []string
	rows, err := f.owner.raw.Query(ctx, `SELECT c.relname FROM pg_class c
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r'
  AND c.relname NOT IN ('node_schema_migrations', 'node_restore_generation', 'node_tenants', 'node_tenant_runtime_leases', 'node_tenant_runtime_holders', 'node_tenant_erasures', 'node_tenant_erase_schedules')
  AND NOT (has_table_privilege($1, c.oid, 'SELECT') AND has_table_privilege($1, c.oid, 'INSERT')
       AND has_table_privilege($1, c.oid, 'UPDATE') AND has_table_privilege($1, c.oid, 'DELETE'))`, f.role)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		missing = append(missing, name)
	}
	rows.Close()
	if len(missing) != 0 {
		t.Errorf("runtime role lacks data privileges on %v", missing)
	}
	var ledgerSelect, ledgerWrite, directoryAny, schemaUsage, schemaCreate, sequences bool
	if err := f.owner.raw.QueryRow(ctx, `SELECT
  has_table_privilege($1, 'node_schema_migrations', 'SELECT'),
  has_table_privilege($1, 'node_schema_migrations', 'INSERT,UPDATE,DELETE,TRUNCATE'),
  has_table_privilege($1, 'node_tenants', 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')
    OR has_table_privilege($1, 'node_tenant_runtime_leases', 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')
    OR has_table_privilege($1, 'node_tenant_runtime_holders', 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')
    OR has_table_privilege($1, 'node_tenant_erasures', 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')
    OR has_table_privilege($1, 'node_tenant_erase_schedules', 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER'),
  has_schema_privilege($1, current_schema(), 'USAGE'),
  has_schema_privilege($1, current_schema(), 'CREATE'),
  coalesce(bool_and(has_sequence_privilege($1, s.oid, 'USAGE') AND has_sequence_privilege($1, s.oid, 'SELECT')), true)
FROM pg_class s WHERE s.relnamespace = current_schema()::regnamespace AND s.relkind = 'S'`, f.role).Scan(&ledgerSelect, &ledgerWrite, &directoryAny, &schemaUsage, &schemaCreate, &sequences); err != nil {
		t.Fatal(err)
	}
	if !ledgerSelect || ledgerWrite || directoryAny || !schemaUsage || schemaCreate || !sequences {
		t.Fatalf("runtime ledger select=%t write=%t directory=%t schema usage=%t create=%t sequences=%t; want t f f t f t", ledgerSelect, ledgerWrite, directoryAny, schemaUsage, schemaCreate, sequences)
	}
	var installationExecute, defaultExecute bool
	if err := f.owner.raw.QueryRow(ctx, `SELECT has_function_privilege($1, 'plainpost_installation_tenant()', 'EXECUTE'),
  has_function_privilege($1, 'plainpost_tenant_default()', 'EXECUTE')`, f.role).Scan(&installationExecute, &defaultExecute); err != nil {
		t.Fatal(err)
	}
	if installationExecute || !defaultExecute {
		t.Fatalf("runtime EXECUTE installation=%t default=%t; want false true", installationExecute, defaultExecute)
	}
	if err := f.owner.GrantRuntimeRole(ctx, ""); err == nil {
		t.Fatal("GrantRuntimeRole(\"\") succeeded")
	}
	var self string
	if err := f.owner.raw.QueryRow(ctx, "SELECT current_user").Scan(&self); err != nil {
		t.Fatal(err)
	}
	if err := f.owner.GrantRuntimeRole(ctx, self); err == nil {
		t.Fatal("GrantRuntimeRole to the migrator itself succeeded")
	}
}

// TestLiveRuntimePermissionErrorIsGeneric: a privilege failure reaches callers
// as ErrDatabaseUnavailable, never the database's message.
func TestLiveRuntimePermissionErrorIsGeneric(t *testing.T) {
	f := newTenantIsolationLive(t)
	if _, err := f.owner.raw.Exec(context.Background(), "REVOKE INSERT ON node_user_records FROM "+f.role); err != nil {
		t.Fatal(err)
	}
	_, err := f.runtime.ApplyUserRecordWrite(f.a.ctx, f.a.account, userrecord.Write{OperationID: "op-denied", Kind: userrecord.KindTemplate, RecordID: "template-2", Payload: []byte(`{"v":2}`), Device: userRecordDevice(t)})
	if !errors.Is(err, ErrDatabaseUnavailable) || strings.Contains(err.Error(), "node_user_records") || strings.Contains(err.Error(), "permission") {
		t.Fatalf("write without privilege = %v, want the generic ErrDatabaseUnavailable", err)
	}
	if !errors.Is(normalizeNodeError(&pgconn.PgError{Code: "42501", Message: "permission denied for table node_tenants"}), ErrDatabaseUnavailable) {
		t.Fatal("normalizeNodeError(42501) is not ErrDatabaseUnavailable")
	}
}

// TestLiveSingleMigrateRefusesHostedSchemaBeforeApplying: with 0070 in the
// ledger, a single-mode Node refuses a hosted database before it applies any
// pending migration.
func TestLiveSingleMigrateRefusesHostedSchemaBeforeApplying(t *testing.T) {
	_, schema := liveSchema(t)
	ctx := context.Background()
	multi := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	migrations := embeddedMigrationsForTest(t)
	partial := migrations[:len(migrations)-1]
	if err := multi.migrateNodeSet(ctx, partial); err != nil {
		t.Fatal(err)
	}
	if _, err := multi.raw.Exec(ctx, "INSERT INTO node_tenants(tenant_id, origin) VALUES($1, 'https://a.tail0000.ts.net:443')", tenant.NewID().String()); err != nil {
		t.Fatal(err)
	}
	single := openLiveSchemaRepository(t, schema, tenant.Single, nil)
	if err := single.Migrate(ctx); !errors.Is(err, ErrMultiTenantDatabase) {
		t.Fatalf("single Migrate on a hosted database = %v, want ErrMultiTenantDatabase", err)
	}
	var applied int
	if err := multi.raw.QueryRow(ctx, "SELECT count(*) FROM node_schema_migrations").Scan(&applied); err != nil || applied != len(partial) {
		t.Fatalf("ledger = %d entries, %v after the refusal; want %d (nothing applied)", applied, err, len(partial))
	}
}

// TestLiveMultiMigrateRequiresBypassRLS (M5): the multi-mode migrator must
// bypass RLS, and it refuses before touching the schema.
func TestLiveMultiMigrateRequiresBypassRLS(t *testing.T) {
	admin, schema := liveSchema(t)
	ctx := context.Background()
	var superuser bool
	if err := admin.raw.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser); err != nil || !superuser {
		t.Skip("needs a superuser TEST_POSTGRES_URL to create the role")
	}
	role := fmt.Sprintf("plainpost_mig_%d", time.Now().UnixNano())
	if _, err := admin.raw.Exec(ctx, "CREATE ROLE "+role+" NOLOGIN NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.raw.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		_, _ = admin.raw.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = admin.raw.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	if _, err := admin.raw.Exec(ctx, "ALTER SCHEMA "+schema+" OWNER TO "+role); err != nil {
		t.Fatal(err)
	}
	migrator := openLiveSchemaRepository(t, schema, tenant.Multi, map[string]string{"role": role})
	if err := migrator.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "BYPASSRLS") {
		t.Fatalf("multi Migrate as a non-bypass role = %v, want a BYPASSRLS refusal", err)
	}
	var ledger bool
	if err := admin.raw.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", schema+".node_schema_migrations").Scan(&ledger); err != nil || ledger {
		t.Fatalf("ledger exists = %t, %v after the refusal; want untouched", ledger, err)
	}
	if _, err := admin.raw.Exec(ctx, "ALTER ROLE "+role+" BYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	bypassing := openLiveSchemaRepository(t, schema, tenant.Multi, map[string]string{"role": role})
	if err := bypassing.Migrate(ctx); err != nil {
		t.Fatalf("multi Migrate as a BYPASSRLS owner = %v", err)
	}
	if _, count := installationTenantRows(t, ctx, bypassing); count != 0 {
		t.Fatalf("multi Migrate created %d tenants, want none", count)
	}
}

func assertSQLState(t *testing.T, what string, err error, code string) {
	t.Helper()
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != code {
		t.Fatalf("%s = %v, want SQLSTATE %s", what, err, code)
	}
}

func assertNoneOf(t *testing.T, what, text string, forbidden []string) {
	t.Helper()
	for _, value := range forbidden {
		if strings.Contains(text, value) {
			t.Fatalf("%s error text names %s: %q", what, value, text)
		}
	}
}
