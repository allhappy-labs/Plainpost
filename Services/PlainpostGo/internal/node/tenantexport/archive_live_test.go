package tenantexport_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantadmin"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenanterase"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantexport"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const runtimePassword = "tenant-export-runtime"

// fixture is one PostgreSQL server (a superuser TEST_POSTGRES_URL) and one
// fake OpenBao Transit that every cell's key provider shares: a cell move
// keeps the tenant's Transit key, and only its wrapped data key travels.
type fixture struct {
	base      *pgxpool.Pool
	url       string
	transit   *openbaotest.Transit
	tokenFile string
}

// cell is one Node schema: migrated by the superuser (the BYPASSRLS
// migrator), served by a LOGIN runtime role that owns nothing, with its own
// filesystem attachment root and OpenBao provider over the runtime
// repository's node_tenant_keys.
type cell struct {
	schema string
	// sql is a superuser pool on the cell's schema (its search_path), for
	// seeding rows that only triggers' unqualified names reach.
	sql *pgxpool.Pool
	// runtimeURL logs in as the runtime role on the cell's schema.
	runtimeURL  string
	runtimeRole string
	// migratorRole is the NOSUPERUSER BYPASSRLS migrator (newCellAs), or ""
	// when the superuser migrated.
	migratorRole string
	migrator     *nodepostgres.Repository
	runtime      *nodepostgres.Repository
	root         string
	keys         tenantkeys.Provider
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	baseURL := os.Getenv("TEST_POSTGRES_URL")
	if baseURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(base.Close)
	var superuser bool
	if err := base.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser); err != nil || !superuser {
		t.Skip("the tenant export live tests need a superuser TEST_POSTGRES_URL")
	}
	f := &fixture{base: base, url: baseURL, transit: openbaotest.NewTransit(t)}
	archiveTransit = f.transit
	f.tokenFile = filepath.Join(t.TempDir(), "openbao-token")
	if err := os.WriteFile(f.tokenFile, []byte(f.transit.Token()), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) newCell(t *testing.T) *cell { return f.newCellAs(t, false) }

// newCellAs builds a cell. With bypassMigrator the schema belongs to, and is
// migrated by, a fresh LOGIN NOSUPERUSER BYPASSRLS migrator role (the
// production shape); otherwise the superuser migrates.
func (f *fixture) newCellAs(t *testing.T, bypassMigrator bool) *cell {
	t.Helper()
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	schema := fmt.Sprintf("node_tenant_export_%d", suffix)
	role := fmt.Sprintf("plainpost_rt_%d", suffix)
	migratorRole := ""
	if bypassMigrator {
		migratorRole = fmt.Sprintf("plainpost_mg_%d", suffix)
		if _, err := f.base.Exec(ctx, "CREATE ROLE "+migratorRole+" LOGIN PASSWORD '"+runtimePassword+"' NOSUPERUSER BYPASSRLS NOCREATEDB NOCREATEROLE"); err != nil {
			t.Fatal(err)
		}
	}
	createSchema := "CREATE SCHEMA " + pgx.Identifier{schema}.Sanitize()
	if migratorRole != "" {
		createSchema += " AUTHORIZATION " + migratorRole
	}
	if _, err := f.base.Exec(ctx, createSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := f.base.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+runtimePassword+"' NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = f.base.Exec(cleanup, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		for _, owned := range []string{role, migratorRole} {
			if owned != "" {
				_, _ = f.base.Exec(cleanup, "DROP OWNED BY "+owned)
				_, _ = f.base.Exec(cleanup, "DROP ROLE IF EXISTS "+owned)
			}
		}
	})
	parsed, err := url.Parse(f.url)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	superuserURL := parsed.String()
	if migratorRole != "" {
		parsed.User = url.UserPassword(migratorRole, runtimePassword)
	}
	migratorURL := parsed.String()
	migrator, err := nodepostgres.OpenTenancy(ctx, migratorURL, tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(migrator.Close)
	sql, err := pgxpool.New(ctx, superuserURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sql.Close)
	if err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("multi-mode Migrate: %v", err)
	}
	if err := migrator.GrantRuntimeRole(ctx, role); err != nil {
		t.Fatalf("GrantRuntimeRole: %v", err)
	}
	parsed.User = url.UserPassword(role, runtimePassword)
	runtime, err := nodepostgres.OpenTenancy(ctx, parsed.String(), tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	root := attachmenttest.Root(t)
	keys, err := tenantkeys.NewOpenBaoProvider(tenantkeys.OpenBaoConfig{Addr: f.transit.URL(), Mount: "transit", TokenFile: f.tokenFile}, runtime)
	if err != nil {
		t.Fatal(err)
	}
	runtime.SetContentSealer(contentseal.New(keys, runtime.TenantOf))
	migrator.SetContentSealer(contentseal.New(keys, migrator.TenantOf))
	archiveKeys = keys.(tenantkeys.ArchiveKeys)
	return &cell{schema: schema, sql: sql, runtimeURL: parsed.String(), runtimeRole: role, migratorRole: migratorRole, migrator: migrator, runtime: runtime, root: root, keys: keys}
}

// blobs opens tenant id's attachment store below the cell's root.
func (c *cell) blobs(_ context.Context, id tenant.ID) (attachment.BlobStore, error) {
	return attachment.NewFilesystemBlobStore(c.root, attachment.TenantNamespace(id))
}

func (c *cell) exporter() *tenantexport.Exporter {
	return &tenantexport.Exporter{Repository: c.runtime, Blobs: c.blobs, Keys: c.keys.(tenantkeys.ArchiveKeys)}
}

func (c *cell) migratorExporter() *tenantexport.Exporter {
	return &tenantexport.Exporter{Repository: c.migrator, Blobs: c.blobs, Keys: c.keys.(tenantkeys.ArchiveKeys)}
}

// archiveKeys opens and seals archives in the helpers below: the latest
// cell's provider, over the fixture's one Transit server, which every cell of
// a test shares (as the cells of one OpenBao do). The tests do not run in
// parallel.
var archiveKeys tenantkeys.ArchiveKeys

// archiveTransit is the fixture's Transit server, for a forger's key.
var archiveTransit *openbaotest.Transit

// openArchive is archive's tar stream and the tenant it was sealed for.
func openArchive(t *testing.T, archive []byte) (tenant.ID, []byte) {
	t.Helper()
	id, plain, err := tenantexport.OpenArchiveForTest(context.Background(), archiveKeys, archive)
	if err != nil {
		t.Fatalf("open the archive: %v", err)
	}
	return id, plain
}

// sealArchive seals a tar stream for tenant id, as Export does.
func sealArchive(t *testing.T, id tenant.ID, plain []byte) []byte {
	t.Helper()
	sealed, err := tenantexport.SealArchiveForTest(context.Background(), archiveKeys, id, plain)
	if err != nil {
		t.Fatalf("seal the archive: %v", err)
	}
	return sealed
}

func (c *cell) secretStore(t *testing.T, ctx context.Context, id tenant.ID) *secrets.PostgresSecretStore {
	t.Helper()
	key, err := c.keys.DataKey(ctx, id)
	if err != nil {
		t.Fatalf("DataKey: %v", err)
	}
	store, err := c.runtime.NewSecretStore(tenant.WithID(ctx, id), tenantkeys.MasterKeySource(key), secrets.StoreOptions{})
	if err != nil {
		t.Fatalf("NewSecretStore: %v", err)
	}
	t.Cleanup(store.Close)
	return store
}

// count is the number of tenant id's rows in table, read as the superuser.
func (f *fixture) count(t *testing.T, c *cell, table string, id tenant.ID) int64 {
	t.Helper()
	var count int64
	if err := f.base.QueryRow(context.Background(), "SELECT count(*) FROM "+pgx.Identifier{c.schema, table}.Sanitize()+" WHERE tenant_id = $1", id.String()).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

func (f *fixture) counts(t *testing.T, c *cell, tables []string, id tenant.ID) map[string]int64 {
	t.Helper()
	result := make(map[string]int64, len(tables))
	for _, table := range tables {
		result[table] = f.count(t, c, table, id)
	}
	return result
}

func (f *fixture) tenantRows(t *testing.T, c *cell) int {
	t.Helper()
	var count int
	if err := f.base.QueryRow(context.Background(), "SELECT count(*) FROM "+pgx.Identifier{c.schema, "node_tenants"}.Sanitize()).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// seeded is one tenant with an account, two messages (one with a hydrated
// attachment), a user record, a scheduled job and the secret store's root
// key, all written through the runtime role.
type seeded struct {
	record  tenant.Record
	ctx     context.Context
	account identity.AccountID
	mailbox identity.LogicalMailboxID
}

const partBody = "ATTACHMENT BYTES"

func (f *fixture) seed(t *testing.T, c *cell, host, account string, seed byte) seeded {
	t.Helper()
	origin, err := tenant.CanonicalOrigin(host)
	if err != nil {
		t.Fatal(err)
	}
	record, err := c.runtime.CreateTenant(context.Background(), origin)
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	if err := c.keys.Create(context.Background(), record.ID); err != nil {
		t.Fatalf("keys.Create: %v", err)
	}
	accountID, err := identity.ParseAccountID(account)
	if err != nil {
		t.Fatal(err)
	}
	mailbox, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	s := seeded{record: record, ctx: tenant.WithID(context.Background(), record.ID), account: accountID, mailbox: mailbox}
	repository := c.runtime
	if err := repository.EnsureAccount(s.ctx, accountID); err != nil {
		t.Fatalf("EnsureAccount: %v", err)
	}
	if err := repository.EnsureProviderMailbox(s.ctx, accountID, mailbox, "inbox", 1); err != nil {
		t.Fatalf("EnsureProviderMailbox: %v", err)
	}
	delta := providerDelta(mailbox, "message-1", "first body", "raw-1")
	second := providerDelta(mailbox, "message-2", "second body", "raw-2")
	delta.Messages = append(delta.Messages, second.Messages...)
	delta.Memberships = append(delta.Memberships, second.Memberships...)
	delta.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(s.ctx, accountID, delta); err != nil {
		t.Fatalf("CommitProjectionDelta: %v", err)
	}
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	if _, err := repository.ApplyUserRecordWrite(s.ctx, accountID, userrecord.Write{OperationID: "op-record", Kind: userrecord.KindTemplate, RecordID: "template-1", Payload: []byte(`{"v":1}`), Device: device}); err != nil {
		t.Fatalf("ApplyUserRecordWrite: %v", err)
	}
	// A conversation object: its payload is sealed under the tenant's key, and moves with it.
	scope := identity.EncodeLogicalMailboxID(mailbox)
	key := "cv1_" + strings.Repeat("d", 40)
	pin := convobject.Write{OperationID: "op-pin", Writer: "person", At: time.Now(), Object: convobjects.Write{ObjectID: convobjects.SingleObjectID(scope, "pin", "person", key),
		Scope: scope, ConversationKey: key, Keys: []string{key}, ObjectKind: "pin", Owner: "person", Visibility: convobjects.VisibilityOwner, BaseRevision: "0",
		Actor: []byte(`{}`), Payload: []byte(`{}`)}}
	if _, err := repository.ApplyConversationObjectWrite(s.ctx, accountID, pin); err != nil {
		t.Fatalf("ApplyConversationObjectWrite: %v", err)
	}
	if tag, err := c.sql.Exec(context.Background(), "UPDATE "+pgx.Identifier{c.schema, "node_logical_mailboxes"}.Sanitize()+" SET authority_epoch = 1 WHERE tenant_id = $1 AND account_id = $2 AND id = $3", record.ID.String(), accountID.String(), mailbox.Bytes()); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("authority epoch: %v (%d rows)", err, tag.RowsAffected())
	}
	registry := scheduler.NewRegistry()
	registry.Register(stubHandler{kind: scheduler.KindFollowUp})
	due := time.Now().UTC().Add(time.Hour)
	job := scheduler.SignedOperation{IdempotencyKey: "op-job", Digest: sha256.Sum256([]byte("op-job")), Device: device, LogicalMailbox: mailbox, AuthorityEpoch: 1, Operation: scheduler.OperationSchedule, JobID: "job-1", JobKind: scheduler.KindFollowUp, DueAt: &due, Payload: []byte(`{"thread_id":"t1"}`)}
	if result, err := repository.ApplyScheduledJobOperation(s.ctx, accountID, job, registry); err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("ApplyScheduledJobOperation = %#v, %v", result, err)
	}
	f.seedOperations(t, c, s)
	if _, err := c.sql.Exec(context.Background(), "INSERT INTO "+pgx.Identifier{c.schema, "node_google_provider_identities"}.Sanitize()+" (tenant_id, account_id, provider_identity_normalized) VALUES ($1, $2, $3)", record.ID.String(), accountID.String(), host+"@example.test"); err != nil {
		t.Fatalf("provider identity: %v", err)
	}
	if _, err := c.sql.Exec(context.Background(), "INSERT INTO "+pgx.Identifier{c.schema, "node_google_discovery_generations"}.Sanitize()+" (tenant_id, account_id, provider_identity_normalized) VALUES ($1, $2, $3)", record.ID.String(), accountID.String(), host+"@example.test"); err != nil {
		t.Fatalf("discovery generation: %v", err)
	}
	// The attachment: hydrated through the attachment repository, whose root
	// key lives in the tenant's secret store (node_secrets).
	attachments := c.attachments(t, s)
	if _, err := attachments.Hydrate(s.ctx, s.ref(t, "message-1")); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	// A second attachment whose binding goes: its blob row turns deleting
	// (the unreferenced-blob trigger), and travels without an object.
	if _, err := attachments.Hydrate(s.ctx, s.ref(t, "message-2")); err != nil {
		t.Fatalf("Hydrate(message-2): %v", err)
	}
	// As the attachment repository releases a part: the descriptor goes back
	// to unhydrated and the binding goes, in one transaction.
	unbind, err := c.sql.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unbind.Exec(context.Background(), "UPDATE node_attachments SET hydrated = false, content_digest = NULL, actual_size = NULL, blob_id = NULL WHERE tenant_id = $1 AND message_id = 'message-2'", record.ID.String()); err != nil {
		t.Fatalf("dehydrate message-2: %v", err)
	}
	if tag, err := unbind.Exec(context.Background(), "DELETE FROM node_attachment_bindings WHERE tenant_id = $1 AND message_id = 'message-2'", record.ID.String()); err != nil || tag.RowsAffected() == 0 {
		t.Fatalf("unbind message-2: %v (%d rows)", err, tag.RowsAffected())
	}
	if err := unbind.Commit(context.Background()); err != nil {
		t.Fatalf("unbind message-2: %v", err)
	}
	var deleting int
	if err := f.base.QueryRow(context.Background(), "SELECT count(*) FROM "+pgx.Identifier{c.schema, "node_attachment_blobs"}.Sanitize()+" WHERE tenant_id = $1 AND state = 'deleting'", record.ID.String()).Scan(&deleting); err != nil || deleting != 1 {
		t.Fatalf("deleting blob rows = %d, %v", deleting, err)
	}
	return s
}

// operationStates are the node_operations rows seedOperations writes: a
// continuous-sync operation in every state the ledger reaches (each through
// the transitions the guard admits), and a legacy one.
var operationStates = []string{"pending", "executing", "retry", "reconciling", "applied", "rejected", "conflicted", "uncertain", "reconciled", "legacy"}

// seedOperations writes one node_operations row per operationStates entry
// as the superuser, so the insert and transition guards check every row.
func (f *fixture) seedOperations(t *testing.T, c *cell, s seeded) {
	t.Helper()
	ctx := context.Background()
	table := pgx.Identifier{c.schema, "node_operations"}.Sanitize()
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := c.sql.Exec(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	tenantID, account := s.record.ID.String(), s.account.String()
	update := func(id, set string) {
		t.Helper()
		exec("UPDATE "+table+" SET "+set+" WHERE tenant_id = $1 AND account_id = $2 AND id = $3", tenantID, account, id)
	}
	for _, state := range operationStates {
		id := "op-" + state
		if state == "legacy" {
			exec("INSERT INTO "+table+" (tenant_id, account_id, id, digest, state, result, reconciled) VALUES ($1, $2, $3, $4, 'applied', 'legacy', false)", tenantID, account, id, make([]byte, 32))
			continue
		}
		exec("INSERT INTO "+table+` (tenant_id, account_id, id, digest, state, result, reconciled, logical_mailbox, authority_epoch, operation_kind, canonical_bytes,
  evidence_kind, provider_mailbox_id, provider_epoch, raw_id) VALUES ($1, $2, $3, $4, 'pending', '', false, $5, 1, 'set_flags', $6, 'membership', 'INBOX', 1, $7)`,
			tenantID, account, id, make([]byte, 32), s.mailbox.Bytes(), []byte("canonical-"+id), "raw-"+id)
		if state == "pending" {
			continue
		}
		update(id, "state = 'executing', lease_owner = 'worker', lease_expires_at = clock_timestamp() + interval '1 hour', provider_started_at = clock_timestamp(), attempt = 1")
		switch state {
		case "retry":
			update(id, "state = 'pending', retry_disposition = 'safe', provider_started_at = NULL, lease_owner = NULL, lease_expires_at = NULL")
		case "reconciling":
			update(id, "state = 'reconciling', lease_owner = NULL, lease_expires_at = NULL, reconciliation_started_at = clock_timestamp()")
		case "applied":
			update(id, "state = 'applied', lease_owner = NULL, lease_expires_at = NULL, result = 'applied', provider_reference = 'reference', sent_copy_state = 'not_applicable'")
		case "rejected", "conflicted":
			update(id, "state = '"+state+"', lease_owner = NULL, lease_expires_at = NULL, result = '"+state+"', retry_disposition = 'never'")
		case "uncertain":
			update(id, "state = 'delivery_uncertain', lease_owner = NULL, lease_expires_at = NULL")
		case "reconciled":
			update(id, "state = 'delivery_uncertain', lease_owner = NULL, lease_expires_at = NULL")
			update(id, "state = 'applied', reconciled = true, result = 'reconciled'")
		}
	}
}

func (s seeded) ref(t *testing.T, message string) attachment.AttachmentRef {
	t.Helper()
	ref, err := attachment.NewAttachmentRef(s.account, s.mailbox, mail.MessageID(message), "2")
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// attachments is an attachment repository for s in cell c.
func (c *cell) attachments(t *testing.T, s seeded) *attachment.Repository {
	t.Helper()
	blobs, err := c.blobs(s.ctx, s.record.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.(io.Closer).Close() })
	repository, err := c.runtime.NewAttachmentRepository(s.ctx, c.secretStore(t, s.ctx, s.record.ID), partSource{}, blobs, 100<<20)
	if err != nil {
		t.Fatalf("NewAttachmentRepository: %v", err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	if err := repository.StartMaintenance(s.ctx, s.account); err != nil {
		t.Fatalf("StartMaintenance: %v", err)
	}
	return repository
}

func providerDelta(logical identity.LogicalMailboxID, messageID, body, rawID string) mail.ProviderDelta {
	return mail.ProviderDelta{
		LogicalMailbox: logical,
		Provider:       mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		Revision:       1,
		Cursor:         "cursor-1",
		Messages: []mail.Message{{
			ID: mail.MessageID(messageID), ThreadID: "thread-1", Sender: "sender@example.test", Recipients: []string{"recipient@example.test"},
			Subject: "subject " + body, Body: body, ReceivedAt: time.Now().UTC(),
			Attachments: []mail.Attachment{{PartID: "2", Filename: "attachment.txt", MIME: "text/plain", Size: uint64(len(partBody))}},
		}},
		Memberships: []mail.Membership{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: rawID, MessageID: mail.MessageID(messageID)}},
	}
}

type stubHandler struct{ kind string }

func (h stubHandler) Kind() string                                                { return h.kind }
func (h stubHandler) Run(context.Context, scheduler.Job, scheduler.Outcome) error { return nil }

type partSource struct{}

func (partSource) FetchPart(_ context.Context, _ identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	body := []byte(partBody)
	if request.Ref.RawID == "raw-2" {
		// The same length, other bytes: another blob.
		body = []byte("SECOND ATTACHMNT")
	}
	return &fetchedPart{reader: bytes.NewReader(body), digest: sha256.Sum256(body), descriptor: provider.PartDescriptor{
		Path: request.Path, Filename: "attachment.txt", MIMEType: "text/plain", Disposition: provider.DispositionNone, DeclaredSize: uint64(len(body)),
	}}, nil
}

type fetchedPart struct {
	reader     *bytes.Reader
	read       uint64
	digest     [32]byte
	descriptor provider.PartDescriptor
}

func (part *fetchedPart) Read(destination []byte) (int, error) {
	count, err := part.reader.Read(destination)
	part.read += uint64(count)
	return count, err
}
func (part *fetchedPart) Close() error                        { return nil }
func (part *fetchedPart) Descriptor() provider.PartDescriptor { return part.descriptor }
func (part *fetchedPart) BytesRead() uint64                   { return part.read }
func (part *fetchedPart) SHA256() ([sha256.Size]byte, bool) {
	return part.digest, part.read == uint64(part.reader.Size())
}

// beginMove sets id's move hold in cell c: nothing runs the tenant and its row does not change.
func beginMove(t *testing.T, c *cell, id tenant.ID) {
	t.Helper()
	if err := c.runtime.BeginTenantMove(context.Background(), id); err != nil {
		t.Fatalf("begin the move: %v", err)
	}
}

// endMove clears id's move hold in cell c: the tenant is an ordinary tenant again.
func endMove(t *testing.T, c *cell, id tenant.ID) {
	t.Helper()
	if err := c.runtime.EndTenantMove(context.Background(), id); err != nil {
		t.Fatalf("end the move: %v", err)
	}
}

// export begins id's move (only a held tenant is exported; a hold that is set stays) and exports it.
func export(t *testing.T, exporter *tenantexport.Exporter, id tenant.ID) []byte {
	t.Helper()
	if err := exporter.Repository.BeginTenantMove(context.Background(), id); err != nil {
		t.Fatalf("begin the move: %v", err)
	}
	var archive bytes.Buffer
	if err := exporter.Export(context.Background(), id, &archive); err != nil {
		t.Fatalf("Export: %v", err)
	}
	return archive.Bytes()
}

// entries opens archive and reads every entry in order.
func entries(t *testing.T, archive []byte) ([]*tar.Header, [][]byte) {
	t.Helper()
	_, plain := openArchive(t, archive)
	reader := tar.NewReader(bytes.NewReader(plain))
	var headers []*tar.Header
	var bodies [][]byte
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return headers, bodies
		}
		if err != nil {
			t.Fatalf("archive: %v", err)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		headers, bodies = append(headers, header), append(bodies, body)
	}
}

func manifestOf(t *testing.T, archive []byte) map[string]any {
	t.Helper()
	headers, bodies := entries(t, archive)
	if len(headers) == 0 || headers[0].Name != "manifest.json" {
		t.Fatalf("first entry is not manifest.json")
	}
	var manifest map[string]any
	if err := json.Unmarshal(bodies[0], &manifest); err != nil {
		t.Fatal(err)
	}
	return manifest
}

// rewrite rebuilds archive with each entry passed through edit, which may
// change the header or body or drop the entry (nil body). extra entries are
// appended. The result is sealed again, for the tenant its manifest now
// names (as a forger holding Transit access would), so the import's own
// checks of the tar stream are what refuse it.
func rewrite(t *testing.T, archive []byte, edit func(header *tar.Header, body []byte) []byte, extra ...[2]string) []byte {
	t.Helper()
	id, _ := openArchive(t, archive)
	headers, bodies := entries(t, archive)
	var out bytes.Buffer
	writer := tar.NewWriter(&out)
	write := func(header *tar.Header, body []byte) {
		header.Size = int64(len(body))
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	for index, header := range headers {
		body := bodies[index]
		if edit != nil {
			body = edit(header, body)
		}
		if body != nil {
			write(header, body)
		}
		if header.Name == "manifest.json" && body != nil {
			var manifest struct{ Tenant string }
			if json.Unmarshal(body, &manifest) == nil {
				if named, err := tenant.ParseID(manifest.Tenant); err == nil && !named.IsZero() {
					// A forger with Transit access makes the named tenant a key.
					id = named
					archiveTransit.CreateKey(tenantkeys.TransitKeyName(id))
				}
			}
		}
	}
	for _, entry := range extra {
		write(&tar.Header{Name: entry[0], Mode: 0o600, Typeflag: tar.TypeReg, Format: tar.FormatPAX}, []byte(entry[1]))
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return sealArchive(t, id, out.Bytes())
}

// editManifest rewrites the manifest's members.
func editManifest(t *testing.T, archive []byte, edit func(map[string]any)) []byte {
	t.Helper()
	return rewrite(t, archive, func(header *tar.Header, body []byte) []byte {
		if header.Name != "manifest.json" {
			return body
		}
		var manifest map[string]any
		if err := json.Unmarshal(body, &manifest); err != nil {
			t.Fatal(err)
		}
		edit(manifest)
		edited, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		return edited
	})
}

func tableNames(t *testing.T, repository *nodepostgres.Repository) []string {
	t.Helper()
	tables, err := repository.TenantTables(context.Background())
	if err != nil {
		t.Fatalf("TenantTables: %v", err)
	}
	return tables
}

// The archive is sealed for its tenant: no plaintext of the tenant's rows or
// manifest at rest, and an archive changed, cut, or sealed for another tenant
// does not import and leaves nothing behind.
func TestLiveArchiveIsSealedForItsTenant(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	b := f.seed(t, source, "b-host.tail0000.ts.net", "b0000000-0000-4000-8000-00000000000b", 0xb1)
	archive := export(t, source.exporter(), a.record.ID)
	for _, plain := range []string{tenantexport.ManifestKind, a.record.Origin, "manifest.json", "node_messages"} {
		if bytes.Contains(archive, []byte(plain)) {
			t.Fatalf("the sealed archive holds %q in the clear", plain)
		}
	}
	sealedFor, plain := openArchive(t, archive)
	if sealedFor != a.record.ID {
		t.Fatalf("sealed for %s, want %s", sealedFor, a.record.ID)
	}
	flipped := bytes.Clone(archive)
	flipped[len(flipped)/2] ^= 1
	cases := map[string][]byte{
		"a flipped byte":          flipped,
		"cut short":               archive[:len(archive)-1],
		"final record cut":        archive[:len(archive)-21],
		"extended":                append(bytes.Clone(archive), 0),
		"sealed for B":            sealArchive(t, b.record.ID, plain),
		"bare tar (version 1)":    plain,
		"header names B's tenant": append(append(bytes.Clone(archive[:24+1]), b.record.ID[:]...), archive[24+1+16:]...),
	}
	for name, refused := range cases {
		if _, err := destination.exporter().Import(context.Background(), bytes.NewReader(refused)); !errors.Is(err, tenantexport.ErrInvalidArchive) {
			t.Fatalf("%s: Import = %v, want ErrInvalidArchive", name, err)
		}
		if rows := f.tenantRows(t, destination); rows != 0 || !namespaceEmpty(t, destination, a.record.ID) || !namespaceEmpty(t, destination, b.record.ID) {
			t.Fatalf("%s: the refused import left %d tenants or objects", name, rows)
		}
	}
	if _, err := destination.exporter().Import(context.Background(), bytes.NewReader(archive)); err != nil {
		t.Fatalf("Import of the untouched archive: %v", err)
	}
}

// Export A, remove it from the source with DeleteTenant (no key destruction,
// no receipt), import it into a fresh cell: every table's row count matches,
// a body decrypts under the same data key in the new cell, the attachment
// reads back, and B is untouched in the source.
func TestLiveTenantExportImportRoundTrip(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	b := f.seed(t, source, "b-host.tail0000.ts.net", "b0000000-0000-4000-8000-00000000000b", 0xb1)
	tables := tableNames(t, source.runtime)
	wantA, wantB := f.counts(t, source, tables, a.record.ID), f.counts(t, source, tables, b.record.ID)
	rowsA := f.digests(t, source, tables, a.record.ID)
	for _, table := range []string{"node_accounts", "node_messages", "node_message_bodies", "node_user_records", "node_conversation_objects", "node_conversation_object_heads", "node_conversation_object_operations", "node_scheduled_jobs", "node_attachment_blobs", "node_secrets", "node_tenant_keys", "node_operations", "node_google_discovery_generations"} {
		if wantA[table] == 0 {
			t.Fatalf("seeded tenant A has no %s rows; the round trip would prove nothing", table)
		}
	}

	archive := export(t, source.exporter(), a.record.ID)
	manifest := manifestOf(t, archive)
	if manifest["kind"] != tenantexport.ManifestKind || manifest["tenant"] != a.record.ID.String() || manifest["origin"] != a.record.Origin || manifest["objects"] != float64(1) {
		t.Fatalf("manifest = %v", manifest)
	}

	// Remove A from the source: erasing, then the delete, with no receipt.
	endMove(t, source, a.record.ID)
	if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if err := source.runtime.DeleteTenant(ctx, a.record.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := source.runtime.TenantErasure(ctx, a.record.ID); err != nil || found {
		t.Fatalf("receipt after DeleteTenant = %t, %v; want none", found, err)
	}

	record, err := destination.exporter().Import(ctx, bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if record.ID != a.record.ID || record.Origin != a.record.Origin || record.Lifecycle != tenant.Active {
		t.Fatalf("imported record = %+v, want A's ID and origin", record)
	}
	if got := f.counts(t, destination, tables, a.record.ID); !equalCounts(got, wantA) {
		t.Fatalf("imported counts differ:\n got %v\nwant %v", got, wantA)
	}
	// Every row restored exactly, every column, operations in every state
	// included.
	for table, want := range rowsA {
		if got := f.digest(t, destination, table, a.record.ID); got != want {
			t.Errorf("%s rows differ after the import", table)
		}
	}
	if got := f.operationStates(t, destination, a.record.ID); got != strings.Join(operationStates, ",") {
		t.Fatalf("imported operation rows = %s", got)
	}
	// The body decrypts under the same data key: the new cell's provider
	// unwraps the imported node_tenant_keys row through the shared Transit.
	message, err := destination.runtime.ReadMessage(a.ctx, a.account, "message-2")
	if err != nil || message.Body != "second body" {
		t.Fatalf("ReadMessage in the new cell = %+v, %v", message, err)
	}
	// The conversation object's payload opens under the same key in the new cell.
	objects, err := destination.runtime.ConversationObjectChanges(a.ctx, a.account, "person", convobjects.ChangesRequest{Scope: identity.EncodeLogicalMailboxID(a.mailbox), Limit: 10})
	if err != nil || len(objects.Objects) != 1 || string(objects.Objects[0].Payload) != `{}` || objects.Revision != 1 {
		t.Fatalf("conversation objects in the new cell = %+v, %v", objects, err)
	}
	reader, err := destination.attachments(t, a).Open(a.ctx, a.ref(t, "message-1"))
	if err != nil {
		t.Fatalf("attachment Open in the new cell: %v", err)
	}
	got, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || string(got) != partBody {
		t.Fatalf("attachment = %q, %v", got, err)
	}
	if gotB := f.counts(t, source, tables, b.record.ID); !equalCounts(gotB, wantB) {
		t.Fatalf("B's counts in the source changed:\n got %v\nwant %v", gotB, wantB)
	}
	if message, err := source.runtime.ReadMessage(b.ctx, b.account, "message-1"); err != nil || message.Body != "first body" {
		t.Fatalf("B's message = %+v, %v", message, err)
	}
	// The import advanced the cell's sequences past the archive's IDs, so
	// the tenant's next row cannot collide with an imported one.
	for _, table := range []string{"node_secrets", "node_google_discovery_generations"} {
		var largest, last *int64
		if err := f.base.QueryRow(ctx, "SELECT max(id) FROM "+pgx.Identifier{destination.schema, table}.Sanitize()).Scan(&largest); err != nil || largest == nil {
			t.Fatalf("largest imported %s ID = %v, %v", table, largest, err)
		}
		if err := f.base.QueryRow(ctx, "SELECT pg_sequence_last_value($1::regclass)", pgx.Identifier{destination.schema, table + "_id_seq"}.Sanitize()).Scan(&last); err != nil || last == nil || *last < *largest {
			t.Fatalf("%s_id_seq = %v (%v), want at least the imported %d", table, last, err, *largest)
		}
	}
}

// digest is a hash of tenant id's rows of table, every column, in a fixed
// order.
func (f *fixture) digest(t *testing.T, c *cell, table string, id tenant.ID) string {
	t.Helper()
	var digest string
	name := pgx.Identifier{c.schema, table}.Sanitize()
	if err := f.base.QueryRow(context.Background(), "SELECT coalesce(md5(string_agg(row_text, E'\\n' ORDER BY row_text)), '') FROM (SELECT x::text AS row_text FROM "+name+" x WHERE tenant_id = $1) rows", id.String()).Scan(&digest); err != nil {
		t.Fatalf("digest %s: %v", table, err)
	}
	return digest
}

func (f *fixture) digests(t *testing.T, c *cell, tables []string, id tenant.ID) map[string]string {
	t.Helper()
	result := make(map[string]string, len(tables))
	for _, table := range tables {
		result[table] = f.digest(t, c, table, id)
	}
	return result
}

// operationStates lists tenant id's operation rows as their seeded names,
// in operationStates order, with the state each holds checked.
func (f *fixture) operationStates(t *testing.T, c *cell, id tenant.ID) string {
	t.Helper()
	want := map[string]string{"pending": "pending", "executing": "executing", "retry": "pending", "reconciling": "reconciling", "applied": "applied", "rejected": "rejected", "conflicted": "conflicted", "uncertain": "delivery_uncertain", "reconciled": "applied", "legacy": "applied"}
	var names []string
	for _, name := range operationStates {
		var state string
		if err := f.base.QueryRow(context.Background(), "SELECT state FROM "+pgx.Identifier{c.schema, "node_operations"}.Sanitize()+" WHERE tenant_id = $1 AND id = $2", id.String(), "op-"+name).Scan(&state); err != nil || state != want[name] {
			t.Fatalf("operation %s = %q, %v; want %s", name, state, err, want[name])
		}
		names = append(names, name)
	}
	return strings.Join(names, ",")
}

func equalCounts(left, right map[string]int64) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

func TestImportRefusesOtherSchemaVersion(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	archive := editManifest(t, export(t, source.exporter(), a.record.ID), func(manifest map[string]any) {
		manifest["schemaVersion"] = manifest["schemaVersion"].(float64) - 1
	})
	if _, err := destination.exporter().Import(context.Background(), bytes.NewReader(archive)); !errors.Is(err, tenantexport.ErrSchemaVersion) {
		t.Fatalf("Import of another schema version = %v, want ErrSchemaVersion", err)
	}
	// Refused before the attachment store opened: no namespace directory.
	if _, err := os.Stat(filepath.Join(destination.root, "plainpost", "tenants", a.record.ID.String())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused import touched the tenant's namespace: %v", err)
	}
	if rows := f.tenantRows(t, destination); rows != 0 {
		t.Fatalf("tenants after the refusal = %d", rows)
	}
}

func TestImportRefusesExistingTenant(t *testing.T) {
	f := newFixture(t)
	source := f.newCell(t)
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	tables := tableNames(t, source.runtime)
	before := f.counts(t, source, tables, a.record.ID)
	archive := export(t, source.exporter(), a.record.ID)
	// The same ID (and origin) still exists.
	if _, err := source.exporter().Import(context.Background(), bytes.NewReader(archive)); !errors.Is(err, nodepostgres.ErrTenantExists) {
		t.Fatalf("Import of an existing tenant = %v, want ErrTenantExists", err)
	}
	// Another ID with the existing origin.
	other := editManifest(t, archive, func(manifest map[string]any) { manifest["tenant"] = tenant.NewID().String() })
	if _, err := source.exporter().Import(context.Background(), bytes.NewReader(other)); !errors.Is(err, nodepostgres.ErrTenantExists) {
		t.Fatalf("Import of an existing origin = %v, want ErrTenantExists", err)
	}
	if rows := f.tenantRows(t, source); rows != 1 {
		t.Fatalf("tenants = %d, want 1", rows)
	}
	if after := f.counts(t, source, tables, a.record.ID); !equalCounts(after, before) {
		t.Fatalf("A changed:\n got %v\nwant %v", after, before)
	}
}

// countingKeys records Create calls.
type countingKeys struct {
	tenantkeys.Provider
	mu      sync.Mutex
	created int
}

func (k *countingKeys) Create(ctx context.Context, id tenant.ID) error {
	k.mu.Lock()
	k.created++
	k.mu.Unlock()
	return k.Provider.Create(ctx, id)
}

func (c *cell) adminHandler(keys tenantkeys.Provider, exporter *tenantexport.Exporter) http.Handler {
	return tenantadmin.NewHandler(tenantadmin.Dependencies{
		Repository: c.runtime, Directory: c.runtime.TenantDirectory(time.Hour), Keys: keys,
		SecretStore: func(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error) {
			key, err := keys.DataKey(ctx, id)
			if err != nil {
				return nil, err
			}
			return c.runtime.NewSecretStore(tenant.WithID(ctx, id), tenantkeys.MasterKeySource(key), secrets.StoreOptions{})
		},
		Exporter: exporter, Now: time.Now,
	})
}

func serve(h http.Handler, method, path, contentType string, body []byte) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	return response
}

// The source tenant was erased through the saga: an Import of its archive
// is refused, nothing is created, and no key is made.
func TestImportRefusesAnErasedTenant(t *testing.T) {
	f := newFixture(t)
	source := f.newCell(t)
	ctx := context.Background()
	origin, _ := tenant.CanonicalOrigin("e-host.tail0000.ts.net")
	record, err := source.runtime.CreateTenant(ctx, origin)
	if err != nil {
		t.Fatal(err)
	}
	if err := source.keys.Create(ctx, record.ID); err != nil {
		t.Fatal(err)
	}
	archive := export(t, source.exporter(), record.ID)
	endMove(t, source, record.ID)
	if _, err := source.runtime.RequestTenantErase(ctx, record.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	saga := &tenanterase.Saga{
		Repository: source.runtime, Keys: source.keys, Destroyer: tenanterase.NodeKeyDestroyer(source.keys), Holder: "export-test",
		SecretStore: func(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error) {
			key, err := source.keys.DataKey(ctx, id)
			if err != nil {
				return nil, err
			}
			return source.runtime.NewSecretStore(tenant.WithID(ctx, id), tenantkeys.MasterKeySource(key), secrets.StoreOptions{})
		},
		Blobs: source.blobs,
	}
	for range 5 {
		if _, err := saga.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if erasure, found, err := source.runtime.TenantErasure(ctx, record.ID); err != nil || !found || erasure.Phase != nodepostgres.TenantErasePurged {
		t.Fatalf("receipt = %+v, %t, %v; want purged", erasure, found, err)
	}
	if _, err := source.exporter().Import(ctx, bytes.NewReader(archive)); !errors.Is(err, nodepostgres.ErrTenantErased) {
		t.Fatalf("Import of an erased tenant = %v, want ErrTenantErased", err)
	}
	// The erase destroyed the tenant's Transit key, so no cell opens the
	// archive any more, receipt or not.
	if _, _, err := tenantexport.OpenArchiveForTest(ctx, archiveKeys, archive); !errors.Is(err, nodepostgres.ErrTenantErased) {
		t.Fatalf("open of an erased tenant's archive = %v, want ErrTenantErased", err)
	}
	if _, err := f.newCell(t).exporter().Import(ctx, bytes.NewReader(archive)); !errors.Is(err, nodepostgres.ErrTenantErased) {
		t.Fatalf("Import of an erased tenant's archive into a fresh cell = %v, want ErrTenantErased", err)
	}
	keys := &countingKeys{Provider: source.keys}
	response := serve(source.adminHandler(keys, source.exporter()), http.MethodPost, "/admin/v1/tenants/import", "application/vnd.plainpost.tenant-archive", archive)
	if response.Code != http.StatusConflict || response.Body.String() != `{"code":"tenant_erasing","kind":"node-admin.problem.v1"}` {
		t.Fatalf("admin import of an erased tenant = %d %s", response.Code, response.Body)
	}
	if keys.created != 0 {
		t.Fatalf("Keys.Create called %d times", keys.created)
	}
	if rows := f.tenantRows(t, source); rows != 0 {
		t.Fatalf("tenants after the refusal = %d", rows)
	}
	if empty := namespaceEmpty(t, source, record.ID); !empty {
		t.Fatal("the refused import wrote objects")
	}
}

func namespaceEmpty(t *testing.T, c *cell, id tenant.ID) bool {
	t.Helper()
	store, err := c.blobs(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.(io.Closer).Close() }()
	empty, err := attachment.NamespaceEmpty(context.Background(), store)
	if err != nil {
		t.Fatal(err)
	}
	return empty
}

// Import through the admin handler on a runtime-role pool succeeds. An
// archive whose rows carry another tenant_id than the manifest's is refused
// by RLS WITH CHECK (42501), and nothing is imported.
func TestLiveImportRunsAsTheRuntimeRole(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	archive := export(t, source.exporter(), a.record.ID)
	tables := tableNames(t, source.runtime)

	// Rows of A under a manifest naming another tenant (and origin).
	foreign := tenant.NewID()
	mismatched := editManifest(t, archive, func(manifest map[string]any) {
		manifest["tenant"] = foreign.String()
		manifest["origin"] = "https://other-host.tail0000.ts.net:443"
	})
	_, err := destination.exporter().Import(context.Background(), bytes.NewReader(mismatched))
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != "42501" {
		t.Fatalf("Import of rows of another tenant = %v, want SQLSTATE 42501", err)
	}
	if rows := f.tenantRows(t, destination); rows != 0 {
		t.Fatalf("tenants after the refusal = %d", rows)
	}
	for _, id := range []tenant.ID{a.record.ID, foreign} {
		for table, count := range f.counts(t, destination, tables, id) {
			if count != 0 {
				t.Fatalf("%s holds %d rows after the refusal", table, count)
			}
		}
		if !namespaceEmpty(t, destination, id) {
			t.Fatal("the refused import left objects")
		}
	}

	h := destination.adminHandler(destination.keys, destination.exporter())
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/import", "application/json", archive); response.Code != http.StatusBadRequest {
		t.Fatalf("import without application/vnd.plainpost.tenant-archive = %d %s", response.Code, response.Body)
	}
	response := serve(h, http.MethodPost, "/admin/v1/tenants/import", "application/vnd.plainpost.tenant-archive", archive)
	if response.Code != http.StatusCreated {
		t.Fatalf("admin import = %d %s", response.Code, response.Body)
	}
	var wire map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &wire); err != nil || wire["id"] != a.record.ID.String() || wire["kind"] != "node-admin.tenant.v1" || wire["lifecycle"] != "active" || wire["origin"] != a.record.Origin || wire["genesisComplete"] != false {
		t.Fatalf("admin import body = %s (%v)", response.Body, err)
	}
	if got, want := f.counts(t, destination, tables, a.record.ID), f.counts(t, source, tables, a.record.ID); !equalCounts(got, want) {
		t.Fatalf("imported counts differ:\n got %v\nwant %v", got, want)
	}
	// A second import of the same archive: 409 tenant_exists.
	if again := serve(h, http.MethodPost, "/admin/v1/tenants/import", "application/vnd.plainpost.tenant-archive", archive); again.Code != http.StatusConflict || again.Body.String() != `{"code":"tenant_exists","kind":"node-admin.problem.v1"}` {
		t.Fatalf("second admin import = %d %s", again.Code, again.Body)
	}
}

// Export as the BYPASSRLS migrator: RLS filters nothing, and every row of
// every tables/*.copy still carries the manifest's tenant_id.
func TestLiveExportAsMigratorHoldsOnlyOneTenant(t *testing.T) {
	f := newFixture(t)
	source := f.newCell(t)
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	b := f.seed(t, source, "b-host.tail0000.ts.net", "b0000000-0000-4000-8000-00000000000b", 0xb1)
	archive := export(t, source.migratorExporter(), a.record.ID)
	manifest := manifestOf(t, archive)
	headers, bodies := entries(t, archive)
	ctx := context.Background()
	connection, err := f.base.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	checked := 0
	for index, header := range headers {
		name, ok := strings.CutPrefix(header.Name, "tables/")
		if !ok {
			continue
		}
		name = strings.TrimSuffix(name, ".copy")
		var entry map[string]any
		for _, table := range manifest["tables"].([]any) {
			if table.(map[string]any)["name"] == name {
				entry = table.(map[string]any)
			}
		}
		var columns []string
		for _, column := range entry["columns"].([]any) {
			columns = append(columns, pgx.Identifier{column.(string)}.Sanitize())
		}
		temp := fmt.Sprintf("export_check_%d", index)
		if _, err := connection.Exec(ctx, "CREATE TEMP TABLE "+temp+" (LIKE "+pgx.Identifier{source.schema, name}.Sanitize()+")"); err != nil {
			t.Fatal(err)
		}
		tag, err := connection.Conn().PgConn().CopyFrom(ctx, bytes.NewReader(bodies[index]), "COPY "+temp+" ("+strings.Join(columns, ",")+") FROM STDIN (FORMAT binary)")
		if err != nil {
			t.Fatalf("COPY %s: %v", name, err)
		}
		var foreign int64
		if err := connection.QueryRow(ctx, "SELECT count(*) FROM "+temp+" WHERE tenant_id <> $1", a.record.ID.String()).Scan(&foreign); err != nil {
			t.Fatal(err)
		}
		if foreign != 0 {
			t.Errorf("tables/%s.copy holds %d rows of another tenant", name, foreign)
		}
		if want := f.count(t, source, name, a.record.ID); tag.RowsAffected() != want || entry["rows"] != float64(want) {
			t.Errorf("tables/%s.copy holds %d rows (manifest %v), want A's %d", name, tag.RowsAffected(), entry["rows"], want)
		}
		if f.count(t, source, name, b.record.ID) > 0 {
			checked++
		}
	}
	if checked < 8 {
		t.Fatalf("only %d tables hold B rows; the check would prove little", checked)
	}
}

// The archive is untrusted: Import refuses a wrong kind, an unknown,
// duplicate or missing table, a table out of order, an object name outside
// the canonical form, an object no row records, extra entries, a truncated
// archive and an oversized manifest, and creates nothing.
func TestImportRefusesMalformedArchives(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	archive := export(t, source.exporter(), a.record.ID)
	headers, bodies := entries(t, archive)
	var objectName string
	var objectBody []byte
	for index, header := range headers {
		if strings.HasPrefix(header.Name, "objects/") {
			objectName, objectBody = header.Name, bodies[index]
		}
	}
	if objectName == "" {
		t.Fatal("the archive has no object")
	}
	swapTables := func(manifest map[string]any) {
		tables := manifest["tables"].([]any)
		tables[0], tables[1] = tables[1], tables[0]
	}
	cases := map[string][]byte{
		"kind":                    editManifest(t, archive, func(m map[string]any) { m["kind"] = "node-admin.tenant-archive.v1" }),
		"erasing lifecycle":       editManifest(t, archive, func(m map[string]any) { m["lifecycle"] = "erasing" }),
		"no lifecycle":            editManifest(t, archive, func(m map[string]any) { delete(m, "lifecycle") }),
		"non-canonical pause":     editManifest(t, archive, func(m map[string]any) { m["pausesAt"] = "2026-11-01T01:00:00+01:00" }),
		"null erase":              editManifest(t, archive, func(m map[string]any) { m["erasesAt"] = nil }),
		"unknown manifest member": editManifest(t, archive, func(m map[string]any) { m["extra"] = true }),
		"unknown table": editManifest(t, archive, func(m map[string]any) {
			m["tables"].([]any)[0].(map[string]any)["name"] = "pg_authid"
		}),
		"duplicate table": editManifest(t, archive, func(m map[string]any) {
			tables := m["tables"].([]any)
			tables[1] = tables[0]
		}),
		"missing table":       editManifest(t, archive, func(m map[string]any) { m["tables"] = m["tables"].([]any)[1:] }),
		"tables out of order": editManifest(t, archive, swapTables),
		"objects count":       editManifest(t, archive, func(m map[string]any) { m["objects"] = float64(2) }),
		"object zero ID": rewrite(t, archive, func(header *tar.Header, body []byte) []byte {
			if strings.HasPrefix(header.Name, "objects/") {
				header.Name = "objects/00/" + strings.Repeat("00", 32) + ".blob"
			}
			return body
		}),
		"object traversal": rewrite(t, archive, func(header *tar.Header, body []byte) []byte {
			if strings.HasPrefix(header.Name, "objects/") {
				header.Name = "objects/../../../escape.blob"
			}
			return body
		}),
		"object absolute": rewrite(t, archive, func(header *tar.Header, body []byte) []byte {
			if strings.HasPrefix(header.Name, "objects/") {
				header.Name = "/" + header.Name
			}
			return body
		}),
		"object of no row": rewrite(t, archive, func(header *tar.Header, body []byte) []byte {
			if strings.HasPrefix(header.Name, "objects/") {
				header.Name = "objects/01/" + strings.Repeat("01", 32) + ".blob"
			}
			return body
		}),
		"object altered": rewrite(t, archive, func(header *tar.Header, body []byte) []byte {
			if strings.HasPrefix(header.Name, "objects/") {
				altered := bytes.Clone(body)
				altered[len(altered)-1] ^= 1
				return altered
			}
			return body
		}),
		"duplicate object": editManifest(t, rewrite(t, archive, nil, [2]string{objectName, string(objectBody)}), func(m map[string]any) { m["objects"] = float64(2) }),
		"extra entry":      rewrite(t, archive, nil, [2]string{"notes.txt", "hello"}),
		"symlink entry": rewrite(t, archive, func(header *tar.Header, body []byte) []byte {
			if strings.HasPrefix(header.Name, "objects/") {
				header.Typeflag, header.Linkname = tar.TypeSymlink, "/etc/passwd"
				return []byte{}
			}
			return body
		}),
		"truncated": archive[:len(archive)/2],
		"oversized manifest": rewrite(t, archive, func(header *tar.Header, body []byte) []byte {
			if header.Name == "manifest.json" {
				return append(bytes.TrimSuffix(body, []byte("}")), []byte(`,"pad":"`+strings.Repeat("x", 2<<20)+`"}`)...)
			}
			return body
		}),
		"no manifest": rewrite(t, archive, func(header *tar.Header, body []byte) []byte {
			if header.Name == "manifest.json" {
				return nil
			}
			return body
		}),
	}
	for name, malformed := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := destination.exporter().Import(context.Background(), bytes.NewReader(malformed)); err == nil {
				t.Fatal("Import accepted the malformed archive")
			}
			if rows := f.tenantRows(t, destination); rows != 0 {
				t.Fatalf("tenants after the refusal = %d", rows)
			}
			if !namespaceEmpty(t, destination, a.record.ID) {
				t.Fatal("the refused import left objects")
			}
		})
	}
	// The untouched archive still imports.
	if _, err := destination.exporter().Import(context.Background(), bytes.NewReader(archive)); err != nil {
		t.Fatalf("Import of the original archive: %v", err)
	}
}

// Export refuses an erasing tenant and an unknown one.
func TestExportRefusesErasingAndUnknownTenants(t *testing.T) {
	f := newFixture(t)
	source := f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	if err := source.exporter().Export(ctx, tenant.NewID(), io.Discard); !errors.Is(err, nodepostgres.ErrTenantNotFound) {
		t.Fatalf("Export of an unknown tenant = %v", err)
	}
	h := source.adminHandler(source.keys, source.exporter())
	// Only a tenant under a move's hold is exported (NL-3): the routes begin it and read it.
	movePath := "/admin/v1/tenants/" + a.record.ID.String() + "/move"
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+a.record.ID.String()+"/export", "", nil); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"code":"tenant_not_moving"`) {
		t.Fatalf("admin export without the hold = %d %s", response.Code, response.Body.String())
	}
	if response := serve(h, http.MethodGet, movePath, "", nil); response.Code != http.StatusOK || response.Body.String() != `{"kind":"node-admin.tenant-move.v1","moving":false,"running":false}` {
		t.Fatalf("GET move before the hold = %d %s", response.Code, response.Body.String())
	}
	for range 2 { // a repeated begin answers the same
		if response := serve(h, http.MethodPost, movePath+"/begin", "", nil); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"moving":true`) || !strings.Contains(response.Body.String(), `"running":false`) {
			t.Fatalf("POST move/begin = %d %s", response.Code, response.Body.String())
		}
	}
	// A held tenant's row does not change: the lifecycle routes answer 409 tenant_moving, to be tried again.
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+a.record.ID.String()+"/suspend", "application/json", []byte(`{"kind":"node-admin.lifecycle-request.v1"}`)); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"code":"tenant_moving"`) {
		t.Fatalf("suspend of a held tenant = %d %s", response.Code, response.Body.String())
	}
	response := serve(h, http.MethodPost, "/admin/v1/tenants/"+a.record.ID.String()+"/export", "", nil)
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/vnd.plainpost.tenant-archive" {
		t.Fatalf("admin export = %d %s", response.Code, response.Header())
	}
	if manifest := manifestOf(t, response.Body.Bytes()); manifest["tenant"] != a.record.ID.String() {
		t.Fatalf("admin export manifest = %v", manifest)
	}
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+tenant.NewID().String()+"/export", "", nil); response.Code != http.StatusNotFound {
		t.Fatalf("admin export of an unknown tenant = %d %s", response.Code, response.Body)
	}
	// The move is called off through its route: the tenant is an ordinary tenant again, and may be erased.
	if response := serve(h, http.MethodPost, movePath+"/end", "", nil); response.Code != http.StatusOK || response.Body.String() != `{"kind":"node-admin.tenant-move.v1","moving":false,"running":false}` {
		t.Fatalf("POST move/end = %d %s", response.Code, response.Body.String())
	}
	if _, err := source.runtime.RequestTenantErase(ctx, a.record.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if response := serve(h, http.MethodPost, movePath+"/begin", "", nil); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"code":"tenant_erasing"`) {
		t.Fatalf("POST move/begin of an erasing tenant = %d %s", response.Code, response.Body.String())
	}
	if err := source.exporter().Export(ctx, a.record.ID, io.Discard); !errors.Is(err, nodepostgres.ErrTenantErasing) {
		t.Fatalf("Export of an erasing tenant = %v", err)
	}
	if response := serve(source.adminHandler(source.keys, source.exporter()), http.MethodPost, "/admin/v1/tenants/"+a.record.ID.String()+"/export", "", nil); response.Code != http.StatusConflict || response.Body.String() != `{"code":"tenant_erasing","kind":"node-admin.problem.v1"}` {
		t.Fatalf("admin export of an erasing tenant = %d %s", response.Code, response.Body)
	}
}

// Import as the BYPASSRLS migrator (the CLI's restore path): RLS checks
// nothing, so the explicit tenant_id check refuses rows of another tenant,
// and a well-formed archive imports.
func TestLiveImportAsMigratorChecksTenantIDs(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	archive := export(t, source.migratorExporter(), a.record.ID)
	tables := tableNames(t, source.runtime)
	// A's ID exists in the destination (under another origin), so no
	// foreign key stops A's rows before the explicit check does.
	ctx := context.Background()
	if _, err := destination.runtime.CreateTenantWithID(ctx, a.record.ID, "https://other-host.tail0000.ts.net:443"); err != nil {
		t.Fatal(err)
	}
	mismatched := editManifest(t, archive, func(manifest map[string]any) {
		manifest["tenant"] = tenant.NewID().String()
		manifest["origin"] = "https://third-host.tail0000.ts.net:443"
	})
	_, err := destination.migratorExporter().Import(ctx, bytes.NewReader(mismatched))
	if !errors.Is(err, tenantexport.ErrInvalidArchive) || !strings.Contains(err.Error(), "rows of another tenant") {
		t.Fatalf("migrator Import of rows of another tenant = %v, want the tenant_id refusal", err)
	}
	if rows := f.tenantRows(t, destination); rows != 1 {
		t.Fatalf("tenants after the refusal = %d, want only A's placeholder", rows)
	}
	for table, count := range f.counts(t, destination, tables, a.record.ID) {
		if count != 0 {
			t.Fatalf("%s holds %d of A's rows after the refusal", table, count)
		}
	}
	if err := destination.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if err := destination.runtime.DeleteTenant(ctx, a.record.ID); err != nil {
		t.Fatal(err)
	}
	record, err := destination.migratorExporter().Import(ctx, bytes.NewReader(archive))
	if err != nil || record.ID != a.record.ID {
		t.Fatalf("migrator Import = %+v, %v", record, err)
	}
	if got, want := f.counts(t, destination, tables, a.record.ID), f.counts(t, source, tables, a.record.ID); !equalCounts(got, want) {
		t.Fatalf("imported counts differ:\n got %v\nwant %v", got, want)
	}
	if message, err := destination.runtime.ReadMessage(a.ctx, a.account, "message-1"); err != nil || message.Body != "first body" {
		t.Fatalf("ReadMessage after the migrator import = %+v, %v", message, err)
	}
}

// A paused or suspended tenant moves as it is: its lifecycle and schedule
// travel in the manifest and the import restores them.
func TestLiveImportRestoresLifecycleAndSchedule(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	pausesAt := time.Date(2026, 11, 1, 12, 30, 15, 123456000, time.UTC)
	erasesAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, lifecycle := range []tenant.Lifecycle{tenant.Suspended, tenant.Paused} {
		t.Run(string(lifecycle), func(t *testing.T) {
			if err := source.runtime.SetTenantLifecycleAndSchedule(ctx, a.record.ID, lifecycle, &pausesAt, &erasesAt); err != nil {
				t.Fatal(err)
			}
			archive := export(t, source.exporter(), a.record.ID)
			manifest := manifestOf(t, archive)
			if manifest["lifecycle"] != string(lifecycle) || manifest["pausesAt"] != "2026-11-01T12:30:15.123456Z" || manifest["erasesAt"] != "2026-12-01T00:00:00Z" {
				t.Fatalf("manifest lifecycle and schedule = %v %v %v", manifest["lifecycle"], manifest["pausesAt"], manifest["erasesAt"])
			}
			target := f.newCell(t)
			record, err := target.exporter().Import(ctx, bytes.NewReader(archive))
			if err != nil {
				t.Fatalf("Import: %v", err)
			}
			read, found, err := target.runtime.TenantDirectory(0).ByID(ctx, a.record.ID)
			if err != nil || !found || read.Lifecycle != lifecycle || record.Lifecycle != lifecycle || read.PausesAt == nil || !read.PausesAt.Equal(pausesAt) || read.ErasesAt == nil || !read.ErasesAt.Equal(erasesAt) {
				t.Fatalf("imported tenant = %+v (returned %+v), %t, %v; want %s with its schedule", read, record, found, err, lifecycle)
			}
			// It arrives under the move's hold: nothing runs it until the operator ends the move there.
			if move, held, err := target.runtime.TenantMove(ctx, a.record.ID); err != nil || !held || !move.Quiesced() {
				t.Fatalf("imported tenant's hold = %+v, %t, %v; want held and not running", move, held, err)
			}
			endMove(t, source, a.record.ID)
		})
	}
	// Active with no schedule stays so.
	if err := source.runtime.SetTenantLifecycleAndSchedule(ctx, a.record.ID, tenant.Active, nil, nil); err != nil {
		t.Fatal(err)
	}
	archive := export(t, source.exporter(), a.record.ID)
	if manifest := manifestOf(t, archive); manifest["lifecycle"] != "active" || manifest["pausesAt"] != nil || manifest["erasesAt"] != nil {
		t.Fatalf("active manifest = %v", manifest)
	}
	if _, err := destination.exporter().Import(ctx, bytes.NewReader(archive)); err != nil {
		t.Fatal(err)
	}
	if read, _, err := destination.runtime.TenantDirectory(0).ByID(ctx, a.record.ID); err != nil || read.Lifecycle != tenant.Active || read.PausesAt != nil || read.ErasesAt != nil {
		t.Fatalf("imported active tenant = %+v, %v", read, err)
	}
}

// An import stops reading past MaxImportBytes.
func TestImportRefusesAnArchiveOverTheLimit(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	archive := export(t, source.exporter(), a.record.ID)
	limited := destination.exporter()
	for _, limit := range []int64{int64(len(archive)) / 2, int64(len(archive)) - 1024, int64(len(archive)) - 1} {
		limited.MaxImportBytes = limit
		if _, err := limited.Import(context.Background(), bytes.NewReader(archive)); !errors.Is(err, tenantexport.ErrArchiveTooLarge) || !errors.Is(err, tenantexport.ErrInvalidArchive) {
			t.Fatalf("Import over the limit %d = %v, want ErrArchiveTooLarge", limit, err)
		}
		if rows := f.tenantRows(t, destination); rows != 0 || !namespaceEmpty(t, destination, a.record.ID) {
			t.Fatalf("the refused import left %d tenants or objects", rows)
		}
	}
	limited.MaxImportBytes = int64(len(archive))
	if _, err := limited.Import(context.Background(), bytes.NewReader(archive)); err != nil {
		t.Fatalf("Import at exactly the limit: %v", err)
	}
}

// The insert guards admit an import's rows only: the runtime role cannot
// set the restore marker and insert a terminal operation itself, and the
// definers refuse a tenant this transaction did not create, rows of another
// tenant, a table that is not a tenant table and a source that is not a
// temporary table of the session.
func TestLiveRestoreBypassAdmitsOnlyImports(t *testing.T) {
	f := newFixture(t)
	c := f.newCell(t)
	a := f.seed(t, c, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	assertRestoreBypassRefused(t, c, a)
}

// assertRestoreBypassRefused runs the runtime role's refusals against
// tenant a of cell c, which exists (seeded or imported).
func assertRestoreBypassRefused(t *testing.T, c *cell, a seeded) {
	t.Helper()
	ctx := context.Background()
	// An imported tenant arrives held, and a held tenant's row refuses every write for that reason first.
	endMove(t, c, a.record.ID)
	runtime, err := pgx.Connect(ctx, c.runtimeURL)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close(ctx)
	sqlState := func(err error) string {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) {
			return pgError.Code
		}
		return ""
	}
	inTenant := func(t *testing.T, id tenant.ID, body func(tx pgx.Tx) error) error {
		t.Helper()
		tx, err := runtime.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, "SELECT set_config('plainpost.tenant_id', $1, true)", id.String()); err != nil {
			t.Fatal(err)
		}
		return body(tx)
	}
	terminal := `INSERT INTO node_operations (account_id, id, digest, state, result, reconciled, logical_mailbox, authority_epoch, operation_kind, canonical_bytes,
  evidence_kind, provider_mailbox_id, provider_epoch, raw_id) VALUES ($1, 'forged', $2, 'applied', 'forged', false, $3, 1, 'set_flags', 'forged', 'membership', 'INBOX', 1, 'forged')`
	err = inTenant(t, a.record.ID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('plainpost.tenant_restore', $1, true)", a.record.ID.String()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, terminal, a.account.String(), make([]byte, 32), a.mailbox.Bytes())
		return err
	})
	if sqlState(err) != "23514" {
		t.Fatalf("runtime insert of a terminal operation under its own marker = %v, want 23514", err)
	}
	copyOperations := []string{"CREATE TEMP TABLE forged (LIKE node_operations) ON COMMIT DROP", "INSERT INTO forged SELECT * FROM node_operations"}
	// An existing tenant is not being restored.
	err = inTenant(t, a.record.ID, func(tx pgx.Tx) error {
		for _, statement := range copyOperations {
			if _, err := tx.Exec(ctx, statement); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, "SELECT plainpost_restore_tenant_rows($1, 'node_operations', 'pg_temp.forged')", a.record.ID.String())
		return err
	})
	if sqlState(err) != "42501" {
		t.Fatalf("restore rows into an existing tenant = %v, want 42501", err)
	}
	err = inTenant(t, a.record.ID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "SELECT plainpost_advance_tenant_sequence($1, 'node_secrets', 'id')", a.record.ID.String())
		return err
	})
	if sqlState(err) != "42501" {
		t.Fatalf("advance a sequence for an existing tenant = %v, want 42501", err)
	}
	// N1: writing the existing tenant's directory row in the same
	// transaction (its xmin becomes this transaction's) proves nothing.
	for _, touch := range []string{
		"SELECT plainpost_set_tenant_lifecycle($1, 'active')",
		"SELECT plainpost_set_tenant_schedule($1, NULL, NULL)",
	} {
		for name, call := range map[string]string{
			"restore rows":     "SELECT plainpost_restore_tenant_rows($1, 'node_operations', 'pg_temp.forged')",
			"advance sequence": "SELECT plainpost_advance_tenant_sequence($1, 'node_secrets', 'id')",
		} {
			err := inTenant(t, a.record.ID, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, touch, a.record.ID.String()); err != nil {
					return err
				}
				for _, statement := range copyOperations {
					if _, err := tx.Exec(ctx, statement); err != nil {
						return err
					}
				}
				_, err := tx.Exec(ctx, call, a.record.ID.String())
				return err
			})
			if sqlState(err) != "42501" {
				t.Errorf("%s after %q on an existing tenant = %v, want 42501", name, touch, err)
			}
		}
	}
	// restore_xact never changes, not even through the owner.
	if _, err := c.sql.Exec(ctx, "UPDATE node_tenants SET restore_xact = pg_current_xact_id() WHERE tenant_id = $1", a.record.ID.String()); sqlState(err) != "42501" {
		t.Errorf("UPDATE of restore_xact = %v, want 42501", err)
	}
	// A tenant this transaction created: A's rows are foreign to it, a
	// directory table is not a tenant table, a regular table is no session
	// temporary table, and another tenant than the transaction's is refused.
	fresh := tenant.NewID()
	for name, call := range map[string]string{
		"foreign rows":    "SELECT plainpost_restore_tenant_rows($1, 'node_operations', 'pg_temp.forged')",
		"directory table": "SELECT plainpost_restore_tenant_rows($1, 'node_tenants', 'pg_temp.forged')",
		"unguarded table": "SELECT plainpost_restore_tenant_rows($1, 'node_messages', 'pg_temp.forged')",
		"regular source":  "SELECT plainpost_restore_tenant_rows($1, 'node_operations', 'node_messages')",
		"other tenant":    "SELECT plainpost_restore_tenant_rows('" + a.record.ID.String() + "', 'node_operations', 'pg_temp.forged')",
	} {
		err := inTenant(t, fresh, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT plainpost_create_restored_tenant($1, 'https://fresh-host.tail0000.ts.net:443')", fresh.String()); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SELECT set_config('plainpost.tenant_id', $1, true)", a.record.ID.String()); err != nil {
				return err
			}
			for _, statement := range copyOperations {
				if _, err := tx.Exec(ctx, statement); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, "SELECT set_config('plainpost.tenant_id', $1, true)", fresh.String()); err != nil {
				return err
			}
			if !strings.Contains(call, "$1") {
				_, err := tx.Exec(ctx, call)
				return err
			}
			_, err := tx.Exec(ctx, call, fresh.String())
			return err
		})
		if sqlState(err) != "42501" {
			t.Errorf("%s = %v, want 42501", name, err)
		}
	}
	var public bool
	if err := c.sql.QueryRow(ctx, "SELECT has_function_privilege('public', 'plainpost_restore_tenant_rows(uuid, regclass, regclass)', 'EXECUTE') OR has_function_privilege('public', 'plainpost_advance_tenant_sequence(uuid, regclass, text)', 'EXECUTE')").Scan(&public); err != nil || public {
		t.Fatalf("PUBLIC EXECUTE on the restore definers = %t, %v", public, err)
	}
}

// The production shape: the cell's schema belongs to, and is migrated by,
// a LOGIN NOSUPERUSER BYPASSRLS migrator, and served by a NOBYPASSRLS
// runtime role. An import through the admin route (the runtime role: the
// temporary-table grant to the definers' owner) and through the CLI (the
// migrator itself) restores terminal operations and moves sequences that
// were behind the archive; nextval then never collides; and the bypass
// refusals hold under these roles too.
func TestLiveImportUnderABypassRLSMigrator(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCellAs(t, true)
	ctx := context.Background()
	owner := func(query string) string {
		t.Helper()
		var name string
		if err := destination.sql.QueryRow(ctx, query).Scan(&name); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return name
	}
	for _, query := range []string{
		"SELECT pg_get_userbyid(proowner)::text FROM pg_proc WHERE oid = 'plainpost_restore_tenant_rows(uuid, regclass, regclass)'::regprocedure",
		"SELECT pg_get_userbyid(proowner)::text FROM pg_proc WHERE oid = 'plainpost_advance_tenant_sequence(uuid, regclass, text)'::regprocedure",
		"SELECT pg_get_userbyid(proowner)::text FROM pg_proc WHERE oid = 'plainpost_create_restored_tenant(uuid, text)'::regprocedure",
		"SELECT pg_get_userbyid(relowner)::text FROM pg_class WHERE oid = 'node_operations'::regclass",
		"SELECT pg_get_userbyid(relowner)::text FROM pg_class WHERE oid = 'node_secrets'::regclass",
		"SELECT pg_get_userbyid(relowner)::text FROM pg_class WHERE oid = 'node_secrets_id_seq'::regclass",
		"SELECT pg_get_userbyid(relowner)::text FROM pg_class WHERE oid = 'node_google_discovery_generations_id_seq'::regclass",
	} {
		if got := owner(query); got != destination.migratorRole {
			t.Fatalf("%s = %q, want the migrator %q", query, got, destination.migratorRole)
		}
	}
	var superuser, bypass, runtimeBypass bool
	if err := destination.sql.QueryRow(ctx, "SELECT m.rolsuper, m.rolbypassrls, r.rolbypassrls OR r.rolsuper FROM pg_roles m, pg_roles r WHERE m.rolname = $1 AND r.rolname = $2", destination.migratorRole, destination.runtimeRole).Scan(&superuser, &bypass, &runtimeBypass); err != nil || superuser || !bypass || runtimeBypass {
		t.Fatalf("migrator super=%t bypass=%t, runtime bypass=%t (%v); want NOSUPERUSER BYPASSRLS and a NOBYPASSRLS runtime", superuser, bypass, runtimeBypass, err)
	}
	if err := destination.runtime.CheckTenancy(ctx); err != nil {
		t.Fatalf("CheckTenancy as the runtime role: %v", err)
	}

	// The destination's sequences have drawn already (tenant C); the
	// source's are further on (B first, then A and D), so A's and D's IDs
	// are ahead of the destination's.
	f.seed(t, destination, "c-host.tail0000.ts.net", "c0000000-0000-4000-8000-00000000000c", 0xc1)
	f.seed(t, source, "b-host.tail0000.ts.net", "b0000000-0000-4000-8000-00000000000b", 0xb1)
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	d := f.seed(t, source, "d-host.tail0000.ts.net", "d0000000-0000-4000-8000-00000000000d", 0xd1)
	tables := tableNames(t, source.runtime)
	sequences := []string{"node_secrets", "node_google_discovery_generations"}
	largest := func(c *cell, table string) int64 {
		t.Helper()
		var value int64
		if err := c.sql.QueryRow(ctx, "SELECT coalesce(max(id), 0) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	for _, table := range sequences {
		if largest(source, table) <= largest(destination, table) {
			t.Fatalf("%s: the source's IDs are not ahead of the destination's", table)
		}
	}
	archiveA := export(t, source.exporter(), a.record.ID)
	archiveD := export(t, source.exporter(), d.record.ID)
	rowsA, rowsD := f.digests(t, source, tables, a.record.ID), f.digests(t, source, tables, d.record.ID)

	// The admin route, as the NOBYPASSRLS runtime role.
	response := serve(destination.adminHandler(destination.keys, destination.exporter()), http.MethodPost, "/admin/v1/tenants/import", "application/vnd.plainpost.tenant-archive", archiveA)
	if response.Code != http.StatusCreated {
		t.Fatalf("admin import under the BYPASSRLS migrator = %d %s", response.Code, response.Body)
	}
	// The CLI path, as the migrator itself.
	if _, err := destination.migratorExporter().Import(ctx, bytes.NewReader(archiveD)); err != nil {
		t.Fatalf("migrator import: %v", err)
	}
	for id, want := range map[tenant.ID]map[string]string{a.record.ID: rowsA, d.record.ID: rowsD} {
		for table, digest := range want {
			if got := f.digest(t, destination, table, id); got != digest {
				t.Errorf("%s rows differ after the import", table)
			}
		}
		if got := f.operationStates(t, destination, id); got != strings.Join(operationStates, ",") {
			t.Fatalf("imported operation rows = %s", got)
		}
	}
	// Every sequence is at or past the largest imported value, and the
	// runtime role's next value collides with nothing.
	runtime, err := pgx.Connect(ctx, destination.runtimeURL)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close(ctx)
	for _, table := range sequences {
		max := largest(destination, table)
		var next int64
		if err := runtime.QueryRow(ctx, "SELECT nextval($1::regclass)", table+"_id_seq").Scan(&next); err != nil || next <= max {
			t.Fatalf("nextval(%s_id_seq) as the runtime role = %d, %v; want past the imported %d", table, next, err, max)
		}
	}
	ref, err := secrets.NewMailboxSecretRef(a.account, a.mailbox, secrets.SecretKindProviderPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := destination.secretStore(t, a.ctx, a.record.ID).Put(a.ctx, ref, []byte("after import")); err != nil {
		t.Fatalf("secret write after import: %v", err)
	}
	if message, err := destination.runtime.ReadMessage(a.ctx, a.account, "message-1"); err != nil || message.Body != "first body" {
		t.Fatalf("ReadMessage after the admin import = %+v, %v", message, err)
	}
	assertRestoreBypassRefused(t, destination, a)
}

// gatedFrameChunk is the frame record size of an export a gatedWriter
// takes: small, so the manifest entry fills the first records and the third
// write comes well before the archive's end.
const gatedFrameChunk = 512

// gatedWriter captures an export's archive. Its third write (the frame
// header, then two records of gatedFrameChunk bytes, inside the manifest
// entry) blocks until release is closed, after closing reached; delay, when
// set, then sleeps.
type gatedWriter struct {
	mu      sync.Mutex
	archive bytes.Buffer
	writes  int
	reached chan struct{}
	release chan struct{}
	delay   time.Duration
}

func newGatedWriter() *gatedWriter {
	return &gatedWriter{reached: make(chan struct{}), release: make(chan struct{})}
}

func (w *gatedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	gate := w.writes == 3
	w.mu.Unlock()
	if gate {
		close(w.reached)
		<-w.release
		time.Sleep(w.delay)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.archive.Write(p)
}

func (w *gatedWriter) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.archive.Bytes())
}

// An export already streaming when its tenant's move is called off stops: the
// tenant may run and change again, and its REPEATABLE READ snapshot would
// not show it. The watcher, reading the directory on a fresh connection,
// cancels the export. Export returns ErrTenantNotMoving promptly, and the
// captured archive, which lacks its closing record, is refused by Import.
// An erase cannot begin under the hold at all.
func TestLiveExportStopsWhenTheMoveEnds(t *testing.T) {
	const interval = 20 * time.Millisecond
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	exporter := source.exporter()
	tenantexport.SetFrameChunkForTest(exporter, gatedFrameChunk)
	exporter.EraseCheckInterval = interval
	cancelled := make(chan struct{})
	tenantexport.SetEraseCheckedForTest(exporter, func(stopped bool) {
		if stopped {
			close(cancelled)
		}
	})
	writer := newGatedWriter()
	result := make(chan error, 1)
	beginMove(t, source, a.record.ID)
	go func() { result <- exporter.Export(ctx, a.record.ID, writer) }()
	select {
	case <-writer.reached:
	case err := <-result:
		t.Fatalf("Export ended before writing past its manifest: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("Export never wrote past its manifest")
	}
	// A held tenant is not erased: the erase would work on what the destination uses too.
	if _, err := source.runtime.RequestTenantErase(ctx, a.record.ID, time.Now()); !errors.Is(err, nodepostgres.ErrTenantMoving) {
		t.Fatalf("RequestTenantErase during the export = %v, want ErrTenantMoving", err)
	}
	// The move is called off: the tenant may run again, so the archive is no longer the whole tenant.
	endMove(t, source, a.record.ID)
	// The watcher sees the hold end while the writer still holds the export.
	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("the watcher did not cancel the export when the move ended")
	}
	released := time.Now()
	close(writer.release)
	select {
	case err := <-result:
		if !errors.Is(err, nodepostgres.ErrTenantNotMoving) {
			t.Fatalf("Export after the move ended = %v, want ErrTenantNotMoving", err)
		}
		if took := time.Since(released); took > time.Second {
			t.Fatalf("Export stopped %v after the writer accepted bytes, want within 1 s", took)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Export did not stop after the move ended")
	}
	if _, err := destination.exporter().Import(ctx, bytes.NewReader(writer.bytes())); !errors.Is(err, tenantexport.ErrInvalidArchive) {
		t.Fatalf("Import of the stopped export = %v, want ErrInvalidArchive", err)
	}
	if rows := f.tenantRows(t, destination); rows != 0 {
		t.Fatalf("tenants in the destination after the refusal = %d", rows)
	}
}

// No erase schedule is set while a tenant is held for its move: the archive
// carries none, so the destination would lose it. The set is refused (to be
// made again at the destination), and the export is whole.
func TestLiveExportRefusesAnEraseScheduleMeanwhile(t *testing.T) {
	const interval = 20 * time.Millisecond
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	exporter := source.exporter()
	tenantexport.SetFrameChunkForTest(exporter, gatedFrameChunk)
	exporter.EraseCheckInterval = interval
	cancelled := make(chan struct{})
	tenantexport.SetEraseCheckedForTest(exporter, func(stopped bool) {
		if stopped {
			close(cancelled)
		}
	})
	writer := newGatedWriter()
	result := make(chan error, 1)
	beginMove(t, source, a.record.ID)
	go func() { result <- exporter.Export(ctx, a.record.ID, writer) }()
	select {
	case <-writer.reached:
	case err := <-result:
		t.Fatalf("Export ended before writing past its manifest: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("Export never wrote past its manifest")
	}
	now := time.Now()
	if _, _, err := source.runtime.SetTenantEraseSchedule(ctx, a.record.ID, uuid.New(), nodepostgres.EraseScheduleReasonStartOver, now.Add(time.Hour), now); !errors.Is(err, nodepostgres.ErrTenantMoving) {
		t.Fatalf("SetTenantEraseSchedule during the export = %v, want ErrTenantMoving", err)
	}
	select {
	case <-cancelled:
		t.Fatal("the watcher cancelled an export nothing disturbed")
	default:
	}
	close(writer.release)
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("Export after the refused schedule = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Export did not finish")
	}
	if _, err := destination.exporter().Import(ctx, bytes.NewReader(writer.bytes())); err != nil {
		t.Fatalf("Import of the export = %v", err)
	}
}

// The watcher leaves an export of an active tenant alone: with checks every
// 20 ms through a slow writer, the archive is whole and imports as before.
func TestLiveExportOfAnActiveTenantIsUnaffectedByTheWatcher(t *testing.T) {
	const interval = 20 * time.Millisecond
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	tables := tableNames(t, source.runtime)
	want := f.counts(t, source, tables, a.record.ID)
	exporter := source.exporter()
	tenantexport.SetFrameChunkForTest(exporter, gatedFrameChunk)
	exporter.EraseCheckInterval = interval
	var checksMu sync.Mutex
	checks, cancels := 0, 0
	tenantexport.SetEraseCheckedForTest(exporter, func(stopped bool) {
		checksMu.Lock()
		defer checksMu.Unlock()
		checks++
		if stopped {
			cancels++
		}
	})
	writer := newGatedWriter()
	writer.delay = 10 * interval
	close(writer.release)
	beginMove(t, source, a.record.ID)
	if err := exporter.Export(ctx, a.record.ID, writer); err != nil {
		t.Fatalf("Export of an active tenant: %v", err)
	}
	checksMu.Lock()
	if checks == 0 || cancels != 0 {
		t.Fatalf("erase checks during the export = %d (cancelled %d); want at least one, none cancelling", checks, cancels)
	}
	checksMu.Unlock()
	endMove(t, source, a.record.ID)
	if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if err := source.runtime.DeleteTenant(ctx, a.record.ID); err != nil {
		t.Fatal(err)
	}
	record, err := destination.exporter().Import(ctx, bytes.NewReader(writer.bytes()))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if record.ID != a.record.ID || record.Origin != a.record.Origin || record.Lifecycle != tenant.Active {
		t.Fatalf("imported record = %+v, want A's ID and origin", record)
	}
	if got := f.counts(t, destination, tables, a.record.ID); !equalCounts(got, want) {
		t.Fatalf("imported counts differ:\n got %v\nwant %v", got, want)
	}
}

// An export holds its snapshot only while it reads the rows: by the time
// the archive's first table bytes reach a slow reader the transaction has
// ended, so the reader never pins the cell's xmin horizon (SEC-3). The
// archive still imports exactly.
func TestLiveExportReleasesItsSnapshotBeforeWriting(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	tables := tableNames(t, source.runtime)
	want := f.counts(t, source, tables, a.record.ID)
	writer := newGatedWriter()
	result := make(chan error, 1)
	gated := source.exporter()
	tenantexport.SetFrameChunkForTest(gated, gatedFrameChunk)
	beginMove(t, source, a.record.ID)
	go func() { result <- gated.Export(ctx, a.record.ID, writer) }()
	select {
	case <-writer.reached:
	case err := <-result:
		t.Fatalf("Export ended before writing past its manifest: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("Export never wrote past its manifest")
	}
	open := nodepostgres.OpenTenantSnapshots()
	close(writer.release)
	if err := <-result; err != nil {
		t.Fatalf("Export: %v", err)
	}
	if open != 0 {
		t.Fatalf("tenant snapshots open while the archive streams = %d, want 0", open)
	}
	if _, err := destination.exporter().Import(ctx, bytes.NewReader(writer.bytes())); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if got := f.counts(t, destination, tables, a.record.ID); !equalCounts(got, want) {
		t.Fatalf("imported counts differ:\n got %v\nwant %v", got, want)
	}
}

// A spool that cannot hold every table falls back, for the tables it could
// not take, to copying them again from the still-open snapshot: the archive
// is the same, byte for byte, and imports exactly.
func TestLiveExportFallsBackWhenTheSpoolIsFull(t *testing.T) {
	f := newFixture(t)
	source, destination := f.newCell(t), f.newCell(t)
	ctx := context.Background()
	a := f.seed(t, source, "a-host.tail0000.ts.net", "a0000000-0000-4000-8000-00000000000a", 0xa1)
	tables := tableNames(t, source.runtime)
	want := f.counts(t, source, tables, a.record.ID)
	whole := export(t, source.exporter(), a.record.ID)
	_, wholePlain := openArchive(t, whole)
	for _, limit := range []int64{1, int64(len(whole) / 4)} {
		exporter := source.exporter()
		tenantexport.SetFrameChunkForTest(exporter, gatedFrameChunk)
		tenantexport.SetSpoolLimitForTest(exporter, limit)
		writer := newGatedWriter()
		result := make(chan error, 1)
		beginMove(t, source, a.record.ID)
		go func() { result <- exporter.Export(ctx, a.record.ID, writer) }()
		select {
		case <-writer.reached:
		case err := <-result:
			t.Fatalf("limit %d: Export ended before writing past its manifest: %v", limit, err)
		case <-time.After(30 * time.Second):
			t.Fatalf("limit %d: Export never wrote past its manifest", limit)
		}
		close(writer.release)
		if err := <-result; err != nil {
			t.Fatalf("limit %d: Export: %v", limit, err)
		}
		// Each export seals under its own key: the tar streams must match.
		if _, got := openArchive(t, writer.bytes()); !bytes.Equal(got, wholePlain) {
			t.Fatalf("limit %d: the archive differs from a spooled export's", limit)
		}
	}
	endMove(t, source, a.record.ID)
	if err := source.runtime.SetTenantLifecycle(ctx, a.record.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if err := source.runtime.DeleteTenant(ctx, a.record.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.exporter().Import(ctx, bytes.NewReader(whole)); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if got := f.counts(t, destination, tables, a.record.ID); !equalCounts(got, want) {
		t.Fatalf("imported counts differ:\n got %v\nwant %v", got, want)
	}
}
