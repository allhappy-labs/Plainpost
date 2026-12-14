package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/backup/canaryscan"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
	"github.com/google/uuid"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantdb"
)

// liveInstallationTenant migrates the Node database at url in single mode and
// returns its installation tenant, which every dump of it must set.
func liveInstallationTenant(t *testing.T, ctx context.Context, url string) tenant.ID {
	t.Helper()
	repository, err := nodepostgres.Open(ctx, url)
	if err != nil {
		t.Fatalf("open Node source: %v", err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	defer repository.Close()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatalf("migrate Node source: %v", err)
	}
	record, err := repository.InstallationTenant(ctx)
	if err != nil {
		t.Fatalf("installation tenant: %v", err)
	}
	return record.ID
}

// installationTenantPool runs every statement on pool in a transaction that
// first sets the installation tenant, so raw seeds and reads see the tenant's
// rows when the role is subject to row-level security.
func installationTenantPool(pool *pgxpool.Pool, id tenant.ID) *tenantdb.Pool {
	return tenantdb.New(pool, func(context.Context) (tenant.ID, bool, error) { return id, true, nil })
}

func TestPostgresActivationStageFactoryCarriesRestoreCommandPrefix(t *testing.T) {
	prefix := []string{"docker", "compose", "exec", "-T", "postgres"}
	factory := activationStageFactory("admin-url", "stage-url", "node-url", prefix)
	if !reflect.DeepEqual(factory.CommandPrefix, prefix) {
		t.Fatalf("activation restore command prefix = %#v, want %#v", factory.CommandPrefix, prefix)
	}
}

func activationStageFactory(adminURL, stageURL, nodeURL string, prefix []string) PostgresStageFactory {
	return PostgresStageFactory{AdminURL: adminURL, StageURL: stageURL, NodeURL: nodeURL, NodeRole: "plainpost_sync_node", CommandPrefix: prefix}
}

func TestPostgresDumpUsesDirectCustomFormatCommand(t *testing.T) {
	t.Setenv("GO_WANT_PG_DUMP_HELPER", "1")
	var payload bytes.Buffer
	runner := PostgresDump{URL: "postgres://backup:test@localhost:5432/plainpost", CommandPrefix: []string{os.Args[0], "-test.run=TestPostgresDumpHelper"}}
	if err := runner.Dump(context.Background(), &payload); err != nil {
		t.Fatalf("Dump: %v", err)
	}
	if got, want := payload.String(), "PGDMP"; got != want {
		t.Fatalf("dump payload = %q, want %q", got, want)
	}
}

func TestPostgresDumpHelper(t *testing.T) {
	if os.Getenv("GO_WANT_PG_DUMP_HELPER") != "1" {
		return
	}
	if got := os.Args[len(os.Args)-2:]; fmt.Sprint(got) == fmt.Sprint([]string{"pg_dump", "--version"}) {
		_, _ = os.Stdout.WriteString("pg_dump (PostgreSQL) 18.6\n")
		os.Exit(0)
	}
	want := []string{"pg_dump", "--format=custom", "--no-owner", "--no-privileges", "--dbname=postgres://backup@localhost:5432/plainpost"}
	if got := os.Args[len(os.Args)-len(want):]; fmt.Sprint(got) != fmt.Sprint(want) {
		os.Exit(2)
	}
	_, _ = os.Stdout.WriteString("PGDMP")
	os.Exit(0)
}

// TestPostgresDumpLivePostgres18 exercises the concrete direct-exec owner. A
// local host without pg_dump supplies PLAINPOST_TEST_PG_DUMP_PREFIX as a
// whitespace-separated direct command prefix, such as:
// docker compose -f test-compose.yml exec -T postgres
func TestPostgresDumpLivePostgres18(t *testing.T) {
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required for the PostgreSQL 18 live owner")
		}
		t.Skip("TEST_POSTGRES_URL is not configured")
	}
	prefix := strings.Fields(os.Getenv("PLAINPOST_TEST_PG_DUMP_PREFIX"))
	if len(prefix) == 0 {
		if _, err := exec.LookPath("pg_dump"); err != nil {
			if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
				t.Fatal("pg_dump is unavailable; set PLAINPOST_TEST_PG_DUMP_PREFIX to the PostgreSQL 18 Compose wrapper")
			}
			t.Skip("pg_dump is unavailable and no PostgreSQL 18 direct-exec wrapper is configured")
		}
	}
	installation := liveInstallationTenant(t, context.Background(), url)
	var payload bytes.Buffer
	if err := (PostgresDump{URL: url, CommandPrefix: prefix, Tenant: installation}).Dump(context.Background(), &payload); err != nil {
		t.Fatalf("PostgresDump.Dump: %v", err)
	}
	if !bytes.HasPrefix(payload.Bytes(), []byte("PGDMP")) {
		t.Fatalf("custom pg_dump header = %q, want PGDMP", payload.Bytes()[:min(len(payload.Bytes()), 16)])
	}
}

// TestPostgresRestoreLivePostgres18 is the disposable PostgreSQL 18 owner.
// It remains opt-in locally, but require mode deliberately fails instead of
// silently skipping when either role URL or a real direct pg client is absent.
func TestPostgresRestoreLivePostgres18(t *testing.T) {
	sourceURL, adminURL := os.Getenv("TEST_POSTGRES_URL"), os.Getenv("TEST_POSTGRES_ADMIN_URL")
	stageURL := os.Getenv("TEST_POSTGRES_STAGE_URL")
	require := os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1"
	if sourceURL == "" || adminURL == "" || stageURL == "" {
		if require {
			t.Fatal("TEST_POSTGRES_URL, TEST_POSTGRES_ADMIN_URL, and TEST_POSTGRES_STAGE_URL are required for the PostgreSQL 18 restore live owner")
		}
		t.Skip("PostgreSQL 18 restore URLs are not configured")
	}
	prefix := strings.Fields(os.Getenv("PLAINPOST_TEST_PG_RESTORE_PREFIX"))
	if len(prefix) == 0 {
		if _, err := exec.LookPath("pg_restore"); err != nil {
			if require {
				t.Fatal("pg_restore is unavailable; run this owner inside the PostgreSQL 18 container or set PLAINPOST_TEST_PG_RESTORE_PREFIX")
			}
			t.Skip("pg_restore is unavailable")
		}
	}
	ctx := context.Background()
	nodeRepository, err := nodepostgres.Open(ctx, sourceURL)
	if err != nil {
		t.Fatalf("open disposable Node source: %v", err)
	}
	nodeRepository.SetContentSealer(contentseal.New(testContentKeys, nodeRepository.TenantOf))
	defer nodeRepository.Close()
	if err := nodeRepository.Migrate(ctx); err != nil {
		t.Fatalf("migrate disposable Node source: %v", err)
	}
	if err := nodeRepository.Ready(ctx); err != nil {
		t.Fatalf("ready disposable Node source: %v", err)
	}
	installation, err := nodeRepository.InstallationTenant(ctx)
	if err != nil {
		t.Fatalf("installation tenant: %v", err)
	}
	sourcePool, err := pgxpool.New(ctx, sourceURL)
	if err != nil {
		t.Fatalf("open disposable source: %v", err)
	}
	defer sourcePool.Close()
	source := installationTenantPool(sourcePool, installation.ID)
	var serverVersion string
	if err := source.QueryRow(ctx, "SHOW server_version").Scan(&serverVersion); err != nil || !strings.HasPrefix(serverVersion, "18.") {
		t.Fatalf("PostgreSQL server major = %q, %v; want 18", serverVersion, err)
	}
	authority, err := CurrentNodeSchemaAuthority()
	if err != nil {
		t.Fatalf("CurrentNodeSchemaAuthority() = %v", err)
	}
	if err := ValidatePostgresMigrationAuthority(ctx, sourceURL, authority); err != nil {
		t.Fatalf("source migration authority = %v", err)
	}
	if _, err := source.Exec(ctx, "CREATE TABLE IF NOT EXISTS plainpost_restore_live_sentinel (value text PRIMARY KEY)"); err != nil {
		t.Fatalf("create source sentinel: %v", err)
	}
	const restoreLiveAccount = "00000000-0000-0000-0000-000000000003"
	if _, err := source.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1) ON CONFLICT DO NOTHING", restoreLiveAccount); err != nil {
		t.Fatalf("seed source restore account: %v", err)
	}
	defer func() {
		_, _ = source.Exec(context.Background(), "DELETE FROM node_accounts WHERE id=$1", restoreLiveAccount)
	}()
	if _, err := source.Exec(ctx, "INSERT INTO node_threads(account_id,id) VALUES($1,'restore-live-thread') ON CONFLICT DO NOTHING", restoreLiveAccount); err != nil {
		t.Fatalf("seed source restore thread: %v", err)
	}
	if _, err := source.Exec(ctx, `INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document,sender_address)
		VALUES($1,'restore-live-message','restore-live-thread',clock_timestamp(),to_tsvector('simple','restore live'),'{"display_name":"Fixture Sender","mailbox":"fixture@example.test"}'::jsonb)
		ON CONFLICT(tenant_id,account_id,id) DO UPDATE SET sender_address=excluded.sender_address`, restoreLiveAccount); err != nil {
		t.Fatalf("seed source message with sender address: %v", err)
	}
	calendarAccount, _ := identity.ParseAccountID(restoreLiveAccount)
	calendarRepo, err := nodepostgres.Open(ctx, sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	calendarRepo.SetContentSealer(contentseal.New(testContentKeys, calendarRepo.TenantOf))
	defer calendarRepo.Close()
	calendarConn := calendar.Connection{Account: calendarAccount, ID: "10000000-0000-0000-0000-000000000003", Generation: 1, Kind: "caldav", Enabled: true, Delivery: "email"}
	if err := calendarRepo.PutConnection(ctx, calendarConn, 0); err != nil {
		t.Fatal(err)
	}
	if err := calendarRepo.PutCollections(ctx, calendarAccount, calendarConn.ID, 1, []calendar.Collection{{ID: "restore-cal", Connection: calendarConn.ID, ProviderID: "/restore"}}); err != nil {
		t.Fatal(err)
	}
	calendarResource := calendar.Resource{Account: calendarAccount, Connection: calendarConn.ID, Calendar: "restore-cal", Kind: "caldav", ProviderID: "/restore/event", Revision: "etag", Data: []byte("original calendar resource")}
	if err := calendarRepo.CommitBatch(ctx, calendarAccount, calendarConn.ID, 1, "restore-cal", calendar.Batch{Complete: true, Checkpoint: "restore-checkpoint", Resources: []calendar.Resource{calendarResource}}); err != nil {
		t.Fatal(err)
	}
	command := calendar.Command{OperationID: "restore-calendar-op", Connection: calendarConn.ID, Generation: 1, Event: "restore-event", Revision: "etag", Scope: "series", Edit: &calendar.Edit{Title: "restore"}}
	commandBody, _ := json.Marshal(command)
	if _, err := calendarRepo.BeginOperation(ctx, calendar.OperationRecord{Account: calendarAccount, Command: command, Digest: sha256.Sum256(commandBody), RequestBody: commandBody, Generation: 1, Receipt: calendar.Receipt{OperationID: command.OperationID, Owner: "email", Calendar: "pending", Delivery: "pending", Event: command.Event}}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, "INSERT INTO node_calendar_events(account_id,connection_id,calendar_id,event_id,provider_id,recurrence_id,event) VALUES($1,$2,'restore-cal','restore-event','/restore/event','recurrence',$3)", restoreLiveAccount, string(calendarConn.ID), []byte("projection")); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, "INSERT INTO node_calendar_invitation_links(account_id,connection_id,calendar_id,invitation_id,message_id,event_id,invitation) VALUES($1,$2,'restore-cal','restore-invite','restore-live-message','restore-event',$3)", restoreLiveAccount, string(calendarConn.ID), []byte("invitation")); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, "INSERT INTO node_calendar_sync_staging(account_id,connection_id,calendar_id,generation,provider_id,resource) VALUES($1,$2,'restore-cal',1,'/staging',$3)", restoreLiveAccount, string(calendarConn.ID), []byte("uncommitted")); err != nil {
		t.Fatal(err)
	}
	secretSource := calendarBackupKeys{}
	calendarSecrets, err := secrets.NewPostgresSecretStore(ctx, source, secretSource, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	calendarRef, _ := secrets.NewCalendarSecretRef(calendarAccount, uuid.MustParse(string(calendarConn.ID)), secrets.SecretKindCalendarPassword)
	if err := calendarSecrets.Put(ctx, calendarRef, []byte("backup fixture credential")); err != nil {
		t.Fatal(err)
	}
	calendarSecrets.Close()
	sentinel := "restore-" + time.Now().UTC().Format("20060102150405.000000000")
	if _, err := source.Exec(ctx, "INSERT INTO plainpost_restore_live_sentinel(value) VALUES($1)", sentinel); err != nil {
		t.Fatalf("seed source sentinel: %v", err)
	}
	defer source.Exec(ctx, "DROP TABLE plainpost_restore_live_sentinel")
	var archive bytes.Buffer
	if err := (PostgresDump{URL: sourceURL, CommandPrefix: prefix, Tenant: installation.ID}).Dump(ctx, &archive); err != nil {
		t.Fatalf("pg_dump 18 stream: %v", err)
	}
	factory := PostgresStageFactory{AdminURL: adminURL, StageURL: stageURL, CommandPrefix: prefix}
	planID := "restore_" + strings.Repeat("a", 32)
	stage, err := factory.Create(ctx, planID)
	if err != nil {
		t.Fatalf("create distinct-role restore stage: %v", err)
	}
	defer factory.Cleanup(ctx, planID)
	if err := stage.Restore(ctx, bytes.NewReader(archive.Bytes())); err != nil {
		t.Fatalf("pg_restore 18 stream: %v", err)
	}
	if err := stage.Validate(ctx, authority); err != nil {
		t.Fatalf("complete restored migration authority: %v", err)
	}
	restoredStageURL, err := postgresStageURL(stageURL, planID)
	if err != nil {
		t.Fatal(err)
	}
	restoredPool, err := pgxpool.New(ctx, restoredStageURL)
	if err != nil {
		t.Fatalf("open restored stage: %v", err)
	}
	restored := installationTenantPool(restoredPool, installation.ID)
	var got string
	err = restored.QueryRow(ctx, "SELECT value FROM plainpost_restore_live_sentinel").Scan(&got)
	if err == nil {
		for _, table := range []string{"node_calendar_connections", "node_calendar_collections", "node_calendar_resources", "node_calendar_events", "node_calendar_invitation_links", "node_calendar_sync_generations", "node_calendar_sync_staging", "node_calendar_operations"} {
			var count int
			if err := restored.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", restoreLiveAccount).Scan(&count); err != nil || count != 1 {
				t.Fatalf("restored %s count=%d err=%v", table, count, err)
			}
		}
		var original []byte
		var checkpoint, recurrence string
		if err := restored.QueryRow(ctx, "SELECT original_bytes FROM node_calendar_resources WHERE account_id=$1", restoreLiveAccount).Scan(&original); err != nil || string(original) != "original calendar resource" {
			t.Fatalf("restored original bytes: %q %v", original, err)
		}
		if err := restored.QueryRow(ctx, "SELECT checkpoint FROM node_calendar_sync_generations WHERE account_id=$1", restoreLiveAccount).Scan(&checkpoint); err != nil || checkpoint != "restore-checkpoint" {
			t.Fatalf("restored checkpoint: %q %v", checkpoint, err)
		}
		if err := restored.QueryRow(ctx, "SELECT recurrence_id FROM node_calendar_events WHERE account_id=$1", restoreLiveAccount).Scan(&recurrence); err != nil || recurrence != "recurrence" {
			t.Fatalf("restored recurrence: %q %v", recurrence, err)
		}
		restoredSecrets, err := secrets.OpenPostgresSecretStoreReadOnly(ctx, restored, secretSource)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := restoredSecrets.Get(ctx, calendarRef)
		restoredSecrets.Close()
		if err != nil || string(plain) != "backup fixture credential" {
			t.Fatalf("restored encrypted calendar credential: %v", err)
		}
	}
	restoredPool.Close()
	if err != nil || got != sentinel {
		t.Fatalf("restored sentinel = %q, %v", got, err)
	}
	if err := factory.Verify(ctx, planID, authority); err != nil {
		t.Fatalf("factory full-authority verification: %v", err)
	}
	if err := factory.Cleanup(ctx, planID); err != nil {
		t.Fatalf("force cleanup restore stage: %v", err)
	}
	admin, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatalf("open disposable PostgreSQL admin: %v", err)
	}
	defer admin.Close()
	var exists bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname=$1)", planID).Scan(&exists); err != nil || exists {
		t.Fatalf("cleaned opaque restore stage exists=%t, %v", exists, err)
	}
}

// TestPostgresActivationLivePostgres18 is the least-privilege activation
// owner. It is opt-in with the other PostgreSQL live owners and deliberately
// fails in require mode unless URLs for all three role identities are given.
// The restored database remains owned by restore-admin, while the runtime
// Node role can perform a subsequent migration and restore-stage access is
// denied after activation.
func TestPostgresActivationLivePostgres18(t *testing.T) {
	sourceURL := os.Getenv("TEST_POSTGRES_URL")
	adminURL := os.Getenv("TEST_POSTGRES_ADMIN_URL")
	stageURL := os.Getenv("TEST_POSTGRES_STAGE_URL")
	nodeURL := os.Getenv("TEST_POSTGRES_NODE_URL")
	require := os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1"
	if nodeURL == "" {
		nodeURL = sourceURL
	}
	if sourceURL == "" || adminURL == "" || stageURL == "" || nodeURL == "" {
		if require {
			t.Fatal("TEST_POSTGRES_URL, TEST_POSTGRES_ADMIN_URL, TEST_POSTGRES_STAGE_URL, and TEST_POSTGRES_NODE_URL are required for PostgreSQL 18 activation")
		}
		t.Skip("PostgreSQL 18 activation URLs are not configured")
	}
	ctx := context.Background()
	authority, err := CurrentNodeSchemaAuthority()
	if err != nil {
		t.Fatalf("CurrentNodeSchemaAuthority() = %v", err)
	}
	if err := ValidatePostgresMigrationAuthority(ctx, sourceURL, authority); err != nil {
		t.Fatalf("source migration authority = %v", err)
	}
	prefix := strings.Fields(os.Getenv("PLAINPOST_TEST_PG_RESTORE_PREFIX"))
	dumpPrefix := strings.Fields(os.Getenv("PLAINPOST_TEST_PG_DUMP_PREFIX"))
	if len(prefix) == 0 {
		prefix = dumpPrefix
	}
	factory := activationStageFactory(adminURL, stageURL, nodeURL, prefix)
	planID := "restore_" + strings.Repeat("b", 32)
	stage, err := factory.Create(ctx, planID)
	if err != nil {
		t.Fatalf("create activation stage: %v", err)
	}
	defer factory.Cleanup(ctx, planID)
	if len(prefix) == 0 {
		if _, err := exec.LookPath("pg_restore"); err != nil {
			t.Fatal("pg_restore is unavailable; set PLAINPOST_TEST_PG_RESTORE_PREFIX")
		}
		if _, err := exec.LookPath("pg_dump"); err != nil {
			t.Fatal("pg_dump is unavailable; set PLAINPOST_TEST_PG_DUMP_PREFIX")
		}
	}
	installation := liveInstallationTenant(t, ctx, sourceURL)
	var archive bytes.Buffer
	if err := (PostgresDump{URL: sourceURL, CommandPrefix: dumpPrefix, Tenant: installation}).Dump(ctx, &archive); err != nil {
		t.Fatalf("pg_dump activation source: %v", err)
	}
	if err := stage.Restore(ctx, bytes.NewReader(archive.Bytes())); err != nil {
		t.Fatalf("pg_restore activation stage: %v", err)
	}
	if err := stage.Validate(ctx, authority); err != nil {
		t.Fatalf("validate activation stage: %v", err)
	}
	if err := factory.Activate(ctx, planID); err != nil {
		t.Fatalf("Activate() = %v", err)
	}
	activeURL, err := postgresNodeStageURL(nodeURL, planID)
	if err != nil {
		t.Fatal(err)
	}
	nodePool, err := pgxpool.New(ctx, activeURL)
	if err != nil {
		t.Fatalf("open activated Node role: %v", err)
	}
	defer nodePool.Close()
	if _, err := nodePool.Exec(ctx, "CREATE TABLE plainpost_activation_migration_sentinel (value text PRIMARY KEY)"); err != nil {
		t.Fatalf("subsequent migration as Node role: %v", err)
	}
	var owner string
	if err := nodePool.QueryRow(ctx, "SELECT pg_get_userbyid(c.relowner) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relname='plainpost_activation_migration_sentinel'").Scan(&owner); err != nil || owner != "plainpost_sync_node" {
		t.Fatalf("subsequent migration owner = %q/%v, want plainpost_sync_node", owner, err)
	}
	if err := factory.VerifyActive(ctx, planID, authority); err != nil {
		t.Fatalf("VerifyActive() = %v", err)
	}
	stageAuthority, err := postgresNodeStageURL(stageURL, planID)
	if err != nil {
		t.Fatal(err)
	}
	stagePool, err := pgxpool.New(ctx, stageAuthority)
	if err != nil {
		t.Fatalf("open stage probe: %v", err)
	}
	probeErr := stagePool.Ping(ctx)
	stagePool.Close()
	if probeErr == nil {
		t.Fatal("restore-stage role retained access after activation")
	}
	adminAuthority, err := url.Parse(adminURL)
	if err != nil {
		t.Fatal(err)
	}
	adminPool, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatalf("open restore admin: %v", err)
	}
	defer adminPool.Close()
	var databaseOwner string
	if err := adminPool.QueryRow(ctx, "SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname=$1", planID).Scan(&databaseOwner); err != nil || databaseOwner != adminAuthority.User.Username() {
		t.Fatalf("activated database owner = %q/%v, want %q", databaseOwner, err, adminAuthority.User.Username())
	}
}

type calendarBackupKeys struct{}

func (calendarBackupKeys) LoadMasterKeys() (secrets.KeySet, error) {
	return secrets.KeySet{CurrentVersion: 1, Current: [32]byte{91}}, nil
}

// calendarBackupFrozenResponse is an admitted basic-CalDAV RSVP whose exact
// provider payload and MIME were frozen before any external effect.
func calendarBackupFrozenResponse(account identity.AccountID, connection calendar.ConnectionID, id, invitation string, response calendar.Participation) calendar.OperationRecord {
	q := calendar.Command{OperationID: id, Connection: connection, Generation: 1, Event: "backup-event", Invitation: calendar.InvitationID(invitation), Revision: "etag-1", Scope: "occurrence", Response: &response}
	body, _ := json.Marshal(q)
	source := calendar.Resource{Account: account, Connection: connection, Calendar: "backup-cal", Kind: "caldav", ProviderID: "/backup/event.ics", Revision: "etag-1", Data: []byte("BEGIN:VCALENDAR backup original")}
	prepared := source
	prepared.Data = []byte("BEGIN:VCALENDAR PARTSTAT=" + string(response))
	mime := []byte("Message-ID: <calendar-" + id + "@example.test>\r\nContent-Type: text/calendar; method=REPLY\r\n\r\nfrozen " + id)
	return calendar.OperationRecord{Account: account, Command: q, Digest: sha256.Sum256(body), Generation: 1, RequestBody: body,
		Receipt: calendar.Receipt{OperationID: id, Owner: "email", Calendar: "pending", Delivery: "pending", Event: q.Event, Revision: q.Revision},
		Frozen: &calendar.FrozenOperation{Source: source, Prepared: prepared, Target: calendar.Collection{ID: "backup-cal", Connection: connection, ProviderID: "/backup/", Writable: true}, TrustEpoch: 1, Attendee: "me@example.test", InvitationRevision: invitation + "-v1",
			Mail: calendar.MailSubmission{ID: id, MessageID: "<calendar-" + id + "@example.test>", From: "me@example.test", To: []string{"host@example.test"}, MIME: mime}}}
}

var calendarBackupTables = []string{"node_calendar_connections", "node_calendar_collections", "node_calendar_resources", "node_calendar_events", "node_calendar_invitation_links", "node_calendar_sync_generations", "node_calendar_sync_staging", "node_calendar_operations", "node_calendar_operation_aliases", "node_calendar_setup", "node_calendar_disconnect", "node_calendar_invitations", "node_calendar_invitation_jobs", "node_mail_calendar_parts"}

// calendarBackupFingerprint is an exact per-table row image for one account.
func calendarBackupFingerprint(t *testing.T, ctx context.Context, pool tenantdb.DB, account string) map[string]string {
	t.Helper()
	out := map[string]string{}
	tables := append(append([]string{}, calendarBackupTables...), "node_secrets")
	for _, table := range tables {
		filter := ""
		if table == "node_secrets" {
			filter = " AND t.scope='calendar'"
		}
		var count int
		var digest string
		if err := pool.QueryRow(ctx, "SELECT count(*),coalesce(md5(string_agg(t::text,'|' ORDER BY t::text)),'') FROM "+table+" t WHERE t.account_id=$1"+filter, account).Scan(&count, &digest); err != nil {
			t.Fatalf("fingerprint %s: %v", table, err)
		}
		out[table] = fmt.Sprintf("%d:%s", count, digest)
	}
	return out
}

// TestCalendarLiveBackupRestore dumps a Node with pending and ambiguous
// calendar work, restores it through the distinct-role stage, activates it for
// the runtime role and proves exact calendar rows, receipts, frozen payloads,
// secrets, histories and generation fences survive. Restored in-flight phases
// become reconciliation work and are never dispatched as new.
func TestCalendarLiveBackupRestore(t *testing.T) {
	sourceURL, adminURL, stageURL := os.Getenv("TEST_POSTGRES_URL"), os.Getenv("TEST_POSTGRES_ADMIN_URL"), os.Getenv("TEST_POSTGRES_STAGE_URL")
	nodeURL := os.Getenv("TEST_POSTGRES_NODE_URL")
	require := os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1"
	if sourceURL == "" || adminURL == "" || stageURL == "" || nodeURL == "" {
		if require {
			t.Fatal("TEST_POSTGRES_URL, TEST_POSTGRES_ADMIN_URL, TEST_POSTGRES_STAGE_URL, and TEST_POSTGRES_NODE_URL are required for the calendar backup/restore live owner")
		}
		t.Skip("PostgreSQL 18 calendar backup/restore URLs are not configured")
	}
	restorePrefix := strings.Fields(os.Getenv("PLAINPOST_TEST_PG_RESTORE_PREFIX"))
	dumpPrefix := strings.Fields(os.Getenv("PLAINPOST_TEST_PG_DUMP_PREFIX"))
	if len(restorePrefix) == 0 || len(dumpPrefix) == 0 {
		for _, tool := range []string{"pg_dump", "pg_restore"} {
			if _, err := exec.LookPath(tool); err != nil {
				if require {
					t.Fatalf("%s is unavailable; set PLAINPOST_TEST_PG_DUMP_PREFIX and PLAINPOST_TEST_PG_RESTORE_PREFIX", tool)
				}
				t.Skip("PostgreSQL client tools are unavailable")
			}
		}
	}
	ctx := context.Background()
	const accountText = "00000000-0000-0000-0000-000000000004"
	account, err := identity.ParseAccountID(accountText)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := nodepostgres.Open(ctx, sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	defer repository.Close()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	installation, err := repository.InstallationTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sourcePool, err := pgxpool.New(ctx, sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	defer sourcePool.Close()
	source := installationTenantPool(sourcePool, installation.ID)
	var serverVersion string
	if err := source.QueryRow(ctx, "SHOW server_version").Scan(&serverVersion); err != nil || !strings.HasPrefix(serverVersion, "18.") {
		t.Fatalf("PostgreSQL server major = %q, %v; want 18", serverVersion, err)
	}
	var existing int
	if err := source.QueryRow(ctx, "SELECT count(*) FROM node_accounts").Scan(&existing); err != nil || existing != 0 {
		t.Fatalf("backup source must be an empty singleton Node before seeding: accounts=%d %v", existing, err)
	}
	if _, err := source.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", accountText); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = source.Exec(context.Background(), "DELETE FROM node_secrets WHERE account_id=$1", accountText)
		_, _ = source.Exec(context.Background(), "DELETE FROM node_accounts WHERE id=$1", accountText)
	}()
	for _, statement := range []string{
		"INSERT INTO node_threads(account_id,id) VALUES($1,'backup-thread')",
		`INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document,sender_address) VALUES($1,'backup-message','backup-thread',clock_timestamp(),to_tsvector('simple','backup'),'{"display_name":"Organizer","mailbox":"host@example.test"}'::jsonb)`,
		"INSERT INTO node_mail_calendar_parts(account_id,message_id,path,method,content_type,payload) VALUES($1,'backup-message','1','REQUEST','text/calendar','BEGIN:VCALENDAR part')",
		"INSERT INTO node_calendar_invitations(account_id,message_id,invitation_id,uid,invitation) VALUES($1,'backup-message','backup-invite','backup-uid','invitation evidence')",
		"INSERT INTO node_calendar_invitation_jobs(account_id,invitation_id,message_id,state) VALUES($1,'backup-invite','backup-message','uncertain')",
	} {
		if _, err := source.Exec(ctx, statement, accountText); err != nil {
			t.Fatalf("seed %q: %v", statement, err)
		}
	}
	connection := calendar.Connection{Account: account, ID: "10000000-0000-4000-8000-0000000000b1", Generation: 1, Kind: "caldav", Endpoint: "https://calendar.example.test", Username: "backup-user", AttendeeAddress: "me@example.test", Enabled: true, Delivery: "email"}
	if err := repository.PutConnection(ctx, connection, 0); err != nil {
		t.Fatal(err)
	}
	if err := repository.PutCollections(ctx, account, connection.ID, 1, []calendar.Collection{{ID: "backup-cal", Connection: connection.ID, ProviderID: "/backup/", Writable: true, Name: "Backup", Timezone: "Europe/Zurich"}}); err != nil {
		t.Fatal(err)
	}
	resource := calendar.Resource{Account: account, Connection: connection.ID, Calendar: "backup-cal", Kind: "caldav", ProviderID: "/backup/event.ics", Revision: "etag-1", ScheduleTag: "tag-1", Data: []byte("BEGIN:VCALENDAR backup original")}
	event := calendar.Event{ID: "backup-event", Key: calendar.EventKey{Account: account, Connection: connection.ID, Calendar: "backup-cal", ProviderID: resource.ProviderID, UID: "backup-uid", RecurrenceID: "20261025T090000Z"}, Revision: resource.Revision, Title: "Backup event"}
	if err := repository.PublishProjection(ctx, account, connection.ID, 1, "backup-cal", "", &calendar.Batch{Complete: true, Checkpoint: "backup-checkpoint", Resources: []calendar.Resource{resource}}, time.Now(), []calendar.Event{event}); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"INSERT INTO node_calendar_invitation_links(account_id,connection_id,calendar_id,invitation_id,message_id,event_id,invitation) VALUES($1,$2,'backup-cal','backup-invite','backup-message','backup-event','link')",
		"INSERT INTO node_calendar_sync_staging(account_id,connection_id,calendar_id,generation,provider_id,resource) VALUES($1,$2,'backup-cal',1,'/backup/staged.ics','uncommitted page')",
	} {
		if _, err := source.Exec(ctx, statement, accountText, string(connection.ID)); err != nil {
			t.Fatal(err)
		}
	}
	// Pending work: a dispatched provider write without its result, an SMTP
	// submission in progress, and a repeated click aliased to the first.
	provider := calendarBackupFrozenResponse(account, connection.ID, "backup-provider-op", "backup-invite", "accepted")
	smtp := calendarBackupFrozenResponse(account, connection.ID, "backup-smtp-op", "backup-invite-2", "declined")
	click := calendarBackupFrozenResponse(account, connection.ID, "backup-click-op", "backup-invite", "accepted")
	for _, op := range []calendar.OperationRecord{provider, smtp, click} {
		if _, err := repository.BeginOperation(ctx, op); err != nil {
			t.Fatalf("admit %s: %v", op.Command.OperationID, err)
		}
	}
	advance := func(id string, prior calendar.Receipt, change func(*calendar.Receipt)) calendar.Receipt {
		t.Helper()
		next := prior
		change(&next)
		if err := repository.AdvanceOperation(ctx, account, id, prior, next); err != nil {
			t.Fatalf("advance %s: %v", id, err)
		}
		return next
	}
	providerReceipt := advance(provider.Command.OperationID, provider.Receipt, func(r *calendar.Receipt) { r.Calendar = "in_flight" })
	smtpReceipt := advance(smtp.Command.OperationID, smtp.Receipt, func(r *calendar.Receipt) { r.Calendar = "in_flight" })
	smtpReceipt = advance(smtp.Command.OperationID, smtpReceipt, func(r *calendar.Receipt) { r.Calendar, r.Revision = "confirmed", "etag-2" })
	smtpReceipt = advance(smtp.Command.OperationID, smtpReceipt, func(r *calendar.Receipt) { r.Delivery = "in_flight" })
	setupConnection := calendar.ConnectionID("10000000-0000-4000-8000-0000000000b2")
	if _, err := repository.BeginCalendarSetup(ctx, calendar.SetupRecord{Account: account, OperationID: "backup-setup", Connection: setupConnection, Generation: 1, TrustEpoch: 1, Digest: sha256.Sum256([]byte("backup-setup")), AuthorizationDigest: sha256.Sum256([]byte("backup-code")), State: "pending"}, calendar.Connection{Account: account, ID: setupConnection, Generation: 1, Kind: "google", Delivery: "google", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	disconnected := connection
	disconnected.ID = "10000000-0000-4000-8000-0000000000b3"
	if err := repository.PutConnection(ctx, disconnected, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.DisconnectCalendar(ctx, calendar.SetupRecord{Account: account, OperationID: "backup-disconnect", Connection: disconnected.ID, ExpectedGeneration: 1, Generation: 2, TrustEpoch: 1, Digest: sha256.Sum256([]byte("backup-disconnect"))}); err != nil {
		t.Fatal(err)
	}
	keys := calendarBackupKeys{}
	sourceSecrets, err := secrets.NewPostgresSecretStore(ctx, source, keys, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	credential, _ := secrets.NewCalendarSecretRef(account, uuid.MustParse(string(connection.ID)), secrets.SecretKindCalendarPassword)
	if err := sourceSecrets.Put(ctx, credential, []byte("backup calendar credential")); err != nil {
		t.Fatal(err)
	}
	sourceSecrets.Close()
	want := calendarBackupFingerprint(t, ctx, source, accountText)
	for table, value := range want {
		if strings.HasPrefix(value, "0:") {
			t.Fatalf("fixture did not seed %s", table)
		}
	}

	var archive bytes.Buffer
	if err := (PostgresDump{URL: sourceURL, CommandPrefix: dumpPrefix, Tenant: installation.ID}).Dump(ctx, &archive); err != nil {
		t.Fatalf("pg_dump: %v", err)
	}
	if len(restorePrefix) == 0 {
		restorePrefix = dumpPrefix
	}
	authority, err := CurrentNodeSchemaAuthority()
	if err != nil {
		t.Fatal(err)
	}
	factory := activationStageFactory(adminURL, stageURL, nodeURL, restorePrefix)
	planID := "restore_" + strings.Repeat("c", 32)
	stage, err := factory.Create(ctx, planID)
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	defer factory.Cleanup(context.Background(), planID)
	if err := stage.Restore(ctx, bytes.NewReader(archive.Bytes())); err != nil {
		t.Fatalf("pg_restore: %v", err)
	}
	if err := stage.Validate(ctx, authority); err != nil {
		t.Fatalf("validate restored authority: %v", err)
	}
	if err := factory.Activate(ctx, planID); err != nil {
		t.Fatalf("activate: %v", err)
	}
	activeURL, err := postgresNodeStageURL(nodeURL, planID)
	if err != nil {
		t.Fatal(err)
	}
	activePool, err := pgxpool.New(ctx, activeURL)
	if err != nil {
		t.Fatal(err)
	}
	defer activePool.Close()
	active := installationTenantPool(activePool, installation.ID)
	got := calendarBackupFingerprint(t, ctx, active, accountText)
	for table, value := range want {
		if got[table] != value {
			t.Errorf("restored %s = %s, source %s", table, got[table], value)
		}
	}
	restored, err := nodepostgres.Open(ctx, activeURL)
	if err != nil {
		t.Fatal(err)
	}
	restored.SetContentSealer(contentseal.New(testContentKeys, restored.TenantOf))
	defer restored.Close()
	for _, check := range []struct {
		op      calendar.OperationRecord
		receipt calendar.Receipt
	}{{provider, providerReceipt}, {smtp, smtpReceipt}} {
		record, err := restored.Operation(ctx, account, check.op.Command.OperationID)
		if err != nil || record.Receipt != check.receipt || record.Frozen == nil || !bytes.Equal(record.Frozen.Mail.MIME, check.op.Frozen.Mail.MIME) || !bytes.Equal(record.Frozen.Prepared.Data, check.op.Frozen.Prepared.Data) {
			t.Fatalf("restored %s receipt/frozen payload changed: %+v %v", check.op.Command.OperationID, record.Receipt, err)
		}
	}
	if alias, err := restored.Operation(ctx, account, click.Command.OperationID); err != nil || alias.Receipt != providerReceipt {
		t.Fatalf("restored repeated-click alias = %+v %v", alias.Receipt, err)
	}
	restoredSecrets, err := secrets.OpenPostgresSecretStoreReadOnly(ctx, active, keys)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := restoredSecrets.Get(ctx, credential)
	restoredSecrets.Close()
	if err != nil || string(plain) != "backup calendar credential" {
		t.Fatalf("restored calendar credential: %v", err)
	}
	// A restored process lifetime reconciles ambiguous phases; nothing returns
	// to a dispatchable pending state.
	later := time.Now().Add(24 * time.Hour)
	for i := 0; i < 4; i++ {
		claimed, err := restored.ClaimPending(ctx, "restored-worker", later)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range claimed {
			if op.Receipt.Calendar == "pending" || op.Receipt.Delivery == "in_flight" {
				t.Fatalf("restored ambiguous work became dispatchable: %+v", op.Receipt)
			}
		}
	}
	reconciled, err := restored.Operation(ctx, account, provider.Command.OperationID)
	if err != nil || reconciled.Receipt.Calendar != "uncertain" || reconciled.Receipt.Code != "reconciliation_required" {
		t.Fatalf("restored provider write not reconciliation work: %+v %v", reconciled.Receipt, err)
	}
	unknown, err := restored.Operation(ctx, account, smtp.Command.OperationID)
	if err != nil || unknown.Receipt.Delivery != "uncertain" || unknown.Receipt.Code != "acceptance_unknown" {
		t.Fatalf("restored SMTP submission not uncertain: %+v %v", unknown.Receipt, err)
	}
	// Generation fences and terminal histories survive restore.
	terminal := disconnected
	terminal.Generation = 3
	if err := restored.PutConnection(ctx, terminal, 2); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatalf("restored terminal UUID reusable: %v", err)
	}
	if _, err := restored.DisconnectCalendar(ctx, calendar.SetupRecord{Account: account, OperationID: "backup-disconnect", Connection: disconnected.ID, ExpectedGeneration: 1, Generation: 2, TrustEpoch: 1, Digest: sha256.Sum256([]byte("changed"))}); !errors.Is(err, calendar.ErrConflict) {
		t.Fatalf("restored disconnect history lost: %v", err)
	}
	if _, err := restored.BeginCalendarSetup(ctx, calendar.SetupRecord{Account: account, OperationID: "backup-code-reuse", Connection: "10000000-0000-4000-8000-0000000000b4", Generation: 1, TrustEpoch: 1, Digest: sha256.Sum256([]byte("reuse")), AuthorizationDigest: sha256.Sum256([]byte("backup-code")), State: "pending"}, calendar.Connection{Account: account, ID: "10000000-0000-4000-8000-0000000000b4", Generation: 1, Kind: "google", Delivery: "google", Enabled: true}); !errors.Is(err, calendar.ErrConflict) {
		t.Fatalf("restored consumed authorization code reusable: %v", err)
	}
	if _, err := restored.DisconnectCalendar(ctx, calendar.SetupRecord{Account: account, OperationID: "restored-disconnect", Connection: connection.ID, ExpectedGeneration: 1, Generation: 2, TrustEpoch: 1, Digest: sha256.Sum256([]byte("restored-disconnect"))}); err != nil {
		t.Fatal(err)
	}
	if err := restored.AdvanceOperation(ctx, account, provider.Command.OperationID, reconciled.Receipt, reconciled.Receipt); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatalf("late write after restored disconnect: %v", err)
	}
	// The restored lifecycle is independent of the source.
	if after := calendarBackupFingerprint(t, ctx, source, accountText); after["node_calendar_operations"] != want["node_calendar_operations"] || after["node_secrets"] != want["node_secrets"] {
		t.Fatal("restored-side disconnect changed the backup source")
	}
	if err := factory.VerifyActive(ctx, planID, authority); err != nil {
		t.Fatalf("verify active: %v", err)
	}
}

// liveTableCounts returns the row count of every ordinary table in the current
// schema, read through pool.
func liveTableCounts(t *testing.T, ctx context.Context, pool tenantdb.DB) map[string]int64 {
	t.Helper()
	rows, err := pool.Query(ctx, "SELECT relname FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relkind = 'r' ORDER BY relname")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int64{}
	for _, table := range tables {
		var count int64
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		counts[table] = count
	}
	return counts
}

// TestLiveBackupDumpUnderForcedRLSIsComplete dumps the Node as its non-bypass
// owner, the self-host shape: FORCE ROW LEVEL SECURITY subjects the owner to
// the tenant policies, so only a dump that runs under row security with the
// installation tenant set can read the tables. It restores as the
// non-superuser stage role and compares every table.
func TestLiveBackupDumpUnderForcedRLSIsComplete(t *testing.T) {
	sourceURL, adminURL, stageURL := os.Getenv("TEST_POSTGRES_URL"), os.Getenv("TEST_POSTGRES_ADMIN_URL"), os.Getenv("TEST_POSTGRES_STAGE_URL")
	require := os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1"
	if sourceURL == "" || adminURL == "" || stageURL == "" {
		if require {
			t.Fatal("TEST_POSTGRES_URL, TEST_POSTGRES_ADMIN_URL, and TEST_POSTGRES_STAGE_URL are required for the forced RLS backup live owner")
		}
		t.Skip("PostgreSQL 18 backup/restore URLs are not configured")
	}
	dumpPrefix := strings.Fields(os.Getenv("PLAINPOST_TEST_PG_DUMP_PREFIX"))
	restorePrefix := strings.Fields(os.Getenv("PLAINPOST_TEST_PG_RESTORE_PREFIX"))
	if len(restorePrefix) == 0 {
		restorePrefix = dumpPrefix
	}
	if len(dumpPrefix) == 0 {
		for _, tool := range []string{"pg_dump", "pg_restore"} {
			if _, err := exec.LookPath(tool); err != nil {
				if require {
					t.Fatalf("%s is unavailable; set PLAINPOST_TEST_PG_DUMP_PREFIX and PLAINPOST_TEST_PG_RESTORE_PREFIX", tool)
				}
				t.Skip("PostgreSQL client tools are unavailable")
			}
		}
	}
	ctx := context.Background()
	repository, err := nodepostgres.Open(ctx, sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	defer repository.Close()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	installation, err := repository.InstallationTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sourcePool, err := pgxpool.New(ctx, sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	defer sourcePool.Close()
	var bypass bool
	if err := sourcePool.QueryRow(ctx, "SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user").Scan(&bypass); err != nil {
		t.Fatal(err)
	}
	if bypass {
		if require {
			t.Fatal("the forced RLS backup owner needs a TEST_POSTGRES_URL role without SUPERUSER or BYPASSRLS")
		}
		t.Skip("TEST_POSTGRES_URL bypasses row-level security")
	}
	source := installationTenantPool(sourcePool, installation.ID)
	const accountText = "00000000-0000-0000-0000-000000000005"
	account, err := identity.ParseAccountID(accountText)
	if err != nil {
		t.Fatal(err)
	}
	var existing int
	if err := source.QueryRow(ctx, "SELECT count(*) FROM node_accounts").Scan(&existing); err != nil || existing != 0 {
		t.Fatalf("backup source must be an empty singleton Node before seeding: accounts=%d %v", existing, err)
	}
	if err := repository.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = source.Exec(context.Background(), "DELETE FROM node_accounts WHERE id=$1", accountText)
	}()
	for _, statement := range []string{
		"INSERT INTO node_threads(account_id,id) VALUES($1,'rls-thread')",
		`INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document,sender_address) VALUES($1,'rls-message','rls-thread',clock_timestamp(),to_tsvector('simple','rls backup'),'{"display_name":"Sender","mailbox":"sender@example.test"}'::jsonb)`,
	} {
		if _, err := source.Exec(ctx, statement, accountText); err != nil {
			t.Fatalf("seed %q: %v", statement, err)
		}
	}
	want := liveTableCounts(t, ctx, source)
	if want["node_accounts"] != 1 || want["node_messages"] != 1 || want["node_tenants"] != 1 {
		t.Fatalf("source counts = %v; want the seeded account, message and installation tenant", want)
	}
	if err := (PostgresDump{URL: sourceURL, CommandPrefix: dumpPrefix}).Dump(ctx, io.Discard); !errors.Is(err, ErrPostgresDumpRowSecurity) {
		t.Fatalf("dump without Tenant = %v, want pg_dump's row-level security refusal", err)
	}
	// Under row security a dump that misses or mistakes the tenant exits 0 with
	// empty tenant tables, so the preflight must refuse it before pg_dump runs.
	wrong, err := tenant.ParseID(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	var refused bytes.Buffer
	if err := (PostgresDump{URL: sourceURL, CommandPrefix: dumpPrefix, Tenant: wrong}).Dump(ctx, &refused); !errors.Is(err, ErrPostgresDumpTenantUnverified) || refused.Len() != 0 {
		t.Fatalf("dump with a tenant the database does not hold = %v, %d bytes; want a preflight refusal and no archive", err, refused.Len())
	}
	// A proxy or service file that drops the options startup parameter.
	dropOptions := func(ctx context.Context, config *pgx.ConnConfig, id tenant.ID) error {
		delete(config.RuntimeParams, "options")
		return verifyDumpTenant(ctx, config, id)
	}
	if err := (PostgresDump{URL: sourceURL, CommandPrefix: dumpPrefix, Tenant: installation.ID, preflight: dropOptions}).Dump(ctx, &refused); !errors.Is(err, ErrPostgresDumpTenantUnverified) || refused.Len() != 0 {
		t.Fatalf("dump whose startup option is dropped = %v, %d bytes; want a preflight refusal and no archive", err, refused.Len())
	}
	var archive bytes.Buffer
	if err := (PostgresDump{URL: sourceURL, CommandPrefix: dumpPrefix, Tenant: installation.ID}).Dump(ctx, &archive); err != nil {
		t.Fatalf("pg_dump with Tenant: %v", err)
	}
	factory := PostgresStageFactory{AdminURL: adminURL, StageURL: stageURL, CommandPrefix: restorePrefix}
	planID := "restore_" + strings.Repeat("d", 32)
	stage, err := factory.Create(ctx, planID)
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	defer factory.Cleanup(context.Background(), planID)
	if err := stage.Restore(ctx, bytes.NewReader(archive.Bytes())); err != nil {
		t.Fatalf("pg_restore: %v", err)
	}
	restoredURL, err := postgresStageURL(stageURL, planID)
	if err != nil {
		t.Fatal(err)
	}
	restoredPool, err := pgxpool.New(ctx, restoredURL)
	if err != nil {
		t.Fatal(err)
	}
	defer restoredPool.Close()
	if err := restoredPool.QueryRow(ctx, "SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user").Scan(&bypass); err != nil || bypass {
		t.Fatalf("stage role bypasses row security = %t, %v; want a non-superuser stage role", bypass, err)
	}
	got := liveTableCounts(t, ctx, installationTenantPool(restoredPool, installation.ID))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restored counts = %v, source %v", got, want)
	}
	var unforced []string
	rows, err := restoredPool.Query(ctx, `SELECT c.relname FROM pg_class c
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r'
  AND c.relname NOT IN ('node_schema_migrations', 'node_tenants', 'node_tenant_runtime_leases', 'node_tenant_runtime_holders', 'node_tenant_erasures', 'node_tenant_erase_schedules')
  AND EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped)
  AND NOT (c.relrowsecurity AND c.relforcerowsecurity) ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		unforced = append(unforced, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(unforced) != 0 {
		t.Fatalf("restored tenant tables without forced row security: %v", unforced)
	}
}

// testContentKeys is the package tests' one content key provider: every
// repository a test opens seals under it.
var testContentKeys = tenantkeystest.NewEphemeral()

// backupCanaryContent is the single-mode §15 backup seed: every sealed
// content family carrying "CANARY-<kind>", and the message subject, a
// readable header (§7.1), as the scan's control.
type backupCanaryContent struct {
	account        identity.AccountID
	inbox, drafts  identity.LogicalMailboxID
	upload         nodepostgres.DraftUploadKey
	uploadContent  []byte
	operationID    string
	subjectControl string
}

const (
	backupCanaryMessage = "backup-seal-message"
	backupCanaryDraft   = "backup-seal-draft"
	backupCanaryRecord  = "backup-seal-template"
	backupCanaryEvent   = "backup-seal-snooze"
)

func seedBackupCanaryContent(t *testing.T, ctx context.Context, repository *nodepostgres.Repository, tenantPool tenantdb.DB, account identity.AccountID) backupCanaryContent {
	t.Helper()
	logical := func(seed byte) identity.LogicalMailboxID {
		value, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{seed}, 32))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	c := backupCanaryContent{account: account, inbox: logical(0x7a), drafts: logical(0x7b), operationID: "backup-seal-save", subjectControl: "CANARY-subject"}
	if err := repository.EnsureProviderMailbox(ctx, account, c.inbox, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	box := mail.ProviderMailbox{ID: "INBOX", Epoch: 1}
	delta := mail.ProviderDelta{
		LogicalMailbox: c.inbox, Provider: box, Revision: 1, Cursor: "cursor-1", BaselineComplete: true,
		Messages: []mail.Message{{
			ID: backupCanaryMessage, ThreadID: "backup-seal-thread", Sender: "sender@example.test", Recipients: []string{"recipient@example.test"},
			Subject: c.subjectControl, Body: "CANARY-body", ReceivedAt: time.Now().UTC(),
			TextBody: mail.BodyValue{State: mail.BodyComplete, Value: "CANARY-body"}, HTMLBody: mail.BodyValue{State: mail.BodyComplete, Value: "<p>CANARY-html</p>"},
		}},
		Memberships: []mail.Membership{{LogicalMailbox: c.inbox, Provider: box, RawID: "raw-seal", MessageID: backupCanaryMessage}},
	}
	if _, err := repository.CommitProjectionDelta(ctx, account, delta); err != nil {
		t.Fatalf("CommitProjectionDelta: %v", err)
	}
	if err := repository.EnsureProviderMailbox(ctx, account, c.drafts, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := tenantPool.Exec(ctx, "UPDATE node_logical_mailboxes SET authority_epoch=7 WHERE account_id=$1 AND id=$2", account.String(), c.drafts.Bytes()); err != nil {
		t.Fatal(err)
	}
	rfc := []byte("Message-ID: <" + backupCanaryDraft + "@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\nSubject: Plans\r\n\r\nCANARY-rfc")
	digest := mail.Digest(rfc)
	draft := mail.Draft{ID: backupCanaryDraft, Revision: 1, Body: "CANARY-draft", MarkdownBody: "CANARY-markdown", UpdatedAt: time.Now().UTC().Truncate(time.Second),
		LogicalMailbox: c.drafts, From: []mail.Address{{Mailbox: "me@example.test"}}, To: []mail.Address{{Mailbox: "ada@example.test"}},
		RFCMessageID: "<" + backupCanaryDraft + "@plainpost.local>", RFC5322: rfc, ContentDigest: digest[:], SyncState: mail.DraftLocal}
	if err := repository.SaveDraft(ctx, account, draft, 0); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	c.uploadContent = bytes.Repeat([]byte{0x5c}, nodepostgres.DraftUploadChunkBytes+1000)
	copy(c.uploadContent, "CANARY-upload")
	c.upload = nodepostgres.DraftUploadKey{Digest: sha256.Sum256(c.uploadContent), TotalBytes: int64(len(c.uploadContent))}
	now := time.Now().UTC()
	for _, offset := range []int64{0, nodepostgres.DraftUploadChunkBytes} {
		end := offset + nodepostgres.DraftUploadChunkBytes
		if size := int64(len(c.uploadContent)); end > size {
			end = size
		}
		if _, err := repository.PutDraftUploadChunk(ctx, account, c.upload, offset, c.uploadContent[offset:end], now); err != nil {
			t.Fatalf("PutDraftUploadChunk(%d): %v", offset, err)
		}
	}
	device, err := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyUserRecordWrite(ctx, account, userrecord.Write{OperationID: "op-" + backupCanaryRecord, Kind: userrecord.KindTemplate, RecordID: backupCanaryRecord,
		Payload: []byte(`{"name":"CANARY-record"}`), Device: device}); err != nil {
		t.Fatalf("ApplyUserRecordWrite: %v", err)
	}
	scope := identity.EncodeLogicalMailboxID(c.inbox)
	if _, err := repository.ApplyConversationObjectWrite(ctx, account, convobject.Write{OperationID: "op-comment", Writer: "person", At: time.Now(), Object: convobjects.Write{
		ObjectID: backupCanaryComment, Scope: scope, ConversationKey: backupCanaryConversation, Keys: []string{backupCanaryConversation}, ObjectKind: "comment",
		Owner: "person", Visibility: convobjects.VisibilityScope, BaseRevision: "0", Actor: []byte(`{}`), Payload: []byte(`{"bodyMarkdown":"CANARY-convobject","mentions":[]}`)}}); err != nil {
		t.Fatalf("ApplyConversationObjectWrite: %v", err)
	}
	canonical := []byte(`{"kind":"save_draft","rfc5322":"CANARY-operation"}`)
	signer, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000077")
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrustEpoch(7)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.RecordDurableOperation(ctx, account, mail.OperationJournal{
		ID: c.operationID, Digest: mail.Digest(canonical), LogicalMailbox: c.drafts, AuthorityEpoch: 7, Kind: provider.OperationAppend, Canonical: canonical,
		RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<" + c.operationID + "@plainpost.local>"},
		SignerDeviceID:   signer, SignerTrustEpoch: trust,
		DraftChild: mail.DraftChildEvidence{DraftID: mail.DraftID(c.operationID), Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mail.ProviderMailbox{ID: "Drafts", Epoch: 1}},
	}); err != nil {
		t.Fatalf("RecordDurableOperation: %v", err)
	}
	event := notification.Event{ID: backupCanaryEvent, Kind: protocolnotification.KindSnoozeReturned, MailboxID: identity.EncodeLogicalMailboxID(c.inbox),
		ThreadID: "backup-seal-thread", MessageID: backupCanaryMessage, Sender: "Back", Subject: "Lunch?", Preview: "CANARY-preview"}
	if err := repository.Transact(ctx, func(tx pgx.Tx) error {
		return notification.EventPublisher{Sealer: repository.ContentSealer()}.PublishEvent(ctx, tx, account.String(), event)
	}); err != nil {
		t.Fatalf("PublishEvent: %v", err)
	}
	return c
}

// backupCanaryRead is one reader's result: the values it returned, by
// canary kind, or its error.
type backupCanaryRead struct {
	name   string
	values map[string]string
	err    error
}

// reads runs each of the repository's content readers on its own, so every
// reader is checked whatever another one returned.
func (c backupCanaryContent) reads(ctx context.Context, repository *nodepostgres.Repository) []backupCanaryRead {
	run := func(name string, read func() (map[string]string, error)) backupCanaryRead {
		values, err := read()
		return backupCanaryRead{name: name, values: values, err: err}
	}
	return []backupCanaryRead{
		run("ReadMessage", func() (map[string]string, error) {
			message, err := repository.ReadMessage(ctx, c.account, backupCanaryMessage)
			return map[string]string{"body": message.TextBody.Value, "html": message.HTMLBody.Value}, err
		}),
		run("ReadDraft", func() (map[string]string, error) {
			draft, err := repository.ReadDraft(ctx, c.account, backupCanaryDraft)
			return map[string]string{"draft": draft.Body, "markdown": draft.MarkdownBody, "rfc": string(draft.RFC5322)}, err
		}),
		run("ReadDraftUploadContent", func() (map[string]string, error) {
			upload, err := repository.ReadDraftUploadContent(ctx, c.account, c.upload.Digest, c.upload.TotalBytes, time.Now().UTC())
			if err == nil && !bytes.Equal(upload, c.uploadContent) {
				err = errors.New("ReadDraftUploadContent returned other bytes")
			}
			if err != nil {
				return nil, err
			}
			return map[string]string{"upload": string(upload[:len("CANARY-upload")])}, nil
		}),
		run("UserRecordChanges", func() (map[string]string, error) {
			page, err := repository.UserRecordChanges(ctx, c.account, 0, userrecord.MaxPageSize)
			out := map[string]string{}
			for _, record := range page.Records {
				if record.RecordID == backupCanaryRecord {
					out["record"] = string(record.Payload)
				}
			}
			return out, err
		}),
		run("ConversationObjectChanges", func() (map[string]string, error) {
			page, err := repository.ConversationObjectChanges(ctx, c.account, "person", convobjects.ChangesRequest{Scope: identity.EncodeLogicalMailboxID(c.inbox), Limit: convobjects.MaxPageSize})
			out := map[string]string{}
			for _, object := range page.Objects {
				if object.ObjectID == backupCanaryComment {
					out["convobject"] = string(object.Payload)
				}
			}
			return out, err
		}),
		run("ReadDurableOperation", func() (map[string]string, error) {
			operation, err := repository.ReadDurableOperation(ctx, c.account, c.operationID)
			return map[string]string{"operation": string(operation.Canonical)}, err
		}),
		run("PendingNotificationEvents", func() (map[string]string, error) {
			events, err := repository.PendingNotificationEvents(ctx, c.account, 100)
			out := map[string]string{}
			for _, event := range events {
				if event.EventID == backupCanaryEvent {
					out["preview"] = event.Preview
				}
			}
			return out, err
		}),
	}
}

var backupCanaryKinds = []string{"body", "html", "draft", "markdown", "rfc", "upload", "record", "convobject", "operation", "preview"}

const (
	backupCanaryComment      = "a.6f1d2c3b-4a5e-4f60-8172-839405162738"
	backupCanaryConversation = "cv1_cccccccccccccccccccccccccccccccccccccccc"
)

// runPostgresTool runs a PostgreSQL 18 client through prefix (or directly)
// with stdin and returns its stdout.
func runPostgresTool(t *testing.T, prefix []string, binary string, stdin io.Reader, args ...string) []byte {
	t.Helper()
	argv := append(append(append([]string(nil), prefix...), binary), args...)
	command := exec.Command(argv[0], argv[1:]...)
	command.Stdin = stdin
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("%s: %v: %s", binary, err, stderr.String())
	}
	return stdout.Bytes()
}

// TestLiveSingleModeBackupHoldsNoPlaintextContent is §15 for self-hosting:
// a single-mode Node on the file provider, its content sealed (backfill
// complete), dumps through PostgresDump with its installation tenant; the
// dump's SQL holds no content canary outside the search document, and a
// restore read with the same master key files returns every canary (and
// with any other key file, none).
func TestLiveSingleModeBackupHoldsNoPlaintextContent(t *testing.T) {
	sourceURL, adminURL, stageURL := os.Getenv("TEST_POSTGRES_URL"), os.Getenv("TEST_POSTGRES_ADMIN_URL"), os.Getenv("TEST_POSTGRES_STAGE_URL")
	require := os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1"
	if sourceURL == "" || adminURL == "" || stageURL == "" {
		if require {
			t.Fatal("TEST_POSTGRES_URL, TEST_POSTGRES_ADMIN_URL, and TEST_POSTGRES_STAGE_URL are required for the plaintext backup live owner")
		}
		t.Skip("PostgreSQL 18 backup/restore URLs are not configured")
	}
	dumpPrefix := strings.Fields(os.Getenv("PLAINPOST_TEST_PG_DUMP_PREFIX"))
	restorePrefix := strings.Fields(os.Getenv("PLAINPOST_TEST_PG_RESTORE_PREFIX"))
	if len(restorePrefix) == 0 {
		restorePrefix = dumpPrefix
	}
	if len(dumpPrefix) == 0 {
		for _, tool := range []string{"pg_dump", "pg_restore"} {
			if _, err := exec.LookPath(tool); err != nil {
				if require {
					t.Fatalf("%s is unavailable; set PLAINPOST_TEST_PG_DUMP_PREFIX and PLAINPOST_TEST_PG_RESTORE_PREFIX", tool)
				}
				t.Skip("PostgreSQL client tools are unavailable")
			}
		}
	}
	ctx := context.Background()
	keyDir := t.TempDir()
	keyFile := func(name string) secrets.FileMasterKeySource {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(keyDir, name)
		if err := os.WriteFile(path, key, 0o600); err != nil {
			t.Fatal(err)
		}
		return secrets.FileMasterKeySource{CurrentPath: path, CurrentVersion: 1}
	}
	masterKey, otherKey := keyFile("master.key"), keyFile("other.key")
	sealerFor := func(repository *nodepostgres.Repository, source secrets.FileMasterKeySource) *contentseal.Sealer {
		keys, err := tenantkeys.NewFileProvider(source)
		if err != nil {
			t.Fatal(err)
		}
		return contentseal.New(keys, repository.TenantOf)
	}
	repository, err := nodepostgres.Open(ctx, sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	repository.SetContentSealer(sealerFor(repository, masterKey))
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	installation, err := repository.InstallationTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sourcePool, err := pgxpool.New(ctx, sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	defer sourcePool.Close()
	source := installationTenantPool(sourcePool, installation.ID)
	const accountText = "00000000-0000-0000-0000-000000000011"
	account, err := identity.ParseAccountID(accountText)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = source.Exec(context.Background(), "DELETE FROM node_accounts WHERE id=$1", accountText)
		_, _ = source.Exec(context.Background(), "DELETE FROM node_content_seal_state")
	}()
	content := seedBackupCanaryContent(t, ctx, repository, source, account)
	backfill := &contentseal.Backfill{Store: repository, Sealer: repository.ContentSealer(), Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
	if err := backfill.Run(ctx); err != nil {
		t.Fatalf("content backfill: %v", err)
	}
	if complete, err := repository.ContentSealComplete(ctx, 1); err != nil || !complete {
		t.Fatalf("content backfill complete = %t, %v", complete, err)
	}
	var archive bytes.Buffer
	if err := (PostgresDump{URL: sourceURL, CommandPrefix: dumpPrefix, Tenant: installation.ID}).Dump(ctx, &archive); err != nil {
		t.Fatalf("pg_dump with Tenant: %v", err)
	}
	sql := runPostgresTool(t, restorePrefix, "pg_restore", bytes.NewReader(archive.Bytes()), "--file=-")
	canaryscan.RequireNoPlaintext(t, sql, content.subjectControl)

	factory := PostgresStageFactory{AdminURL: adminURL, StageURL: stageURL, CommandPrefix: restorePrefix}
	planID := "restore_" + strings.Repeat("e", 32)
	stage, err := factory.Create(ctx, planID)
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	defer factory.Cleanup(context.Background(), planID)
	if err := stage.Restore(ctx, bytes.NewReader(archive.Bytes())); err != nil {
		t.Fatalf("pg_restore: %v", err)
	}
	restoredURL, err := postgresStageURL(stageURL, planID)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := nodepostgres.Open(ctx, restoredURL)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	restored.SetContentSealer(sealerFor(restored, otherKey))
	// Each reader on its own: under another key file every one is refused
	// (the preview drain publishes an undecryptable preview empty instead,
	// so it must return no canary), and no reader returns content.
	for _, read := range content.reads(ctx, restored) {
		if read.name == "PendingNotificationEvents" {
			if read.err != nil || read.values["preview"] != "" {
				t.Errorf("the restore's %s with another master key = %q, %v; want the event without its preview", read.name, read.values["preview"], read.err)
			}
		} else if !errors.Is(read.err, contentseal.ErrCorrupt) {
			t.Errorf("the restore's %s with another master key = %v, want ErrCorrupt", read.name, read.err)
		}
		for kind, value := range read.values {
			if strings.Contains(strings.ToLower(value), canaryscan.Marker) {
				t.Errorf("the restore's %s returned %s content under another master key", read.name, kind)
			}
		}
	}
	restored.SetContentSealer(sealerFor(restored, masterKey))
	values := map[string]string{}
	for _, read := range content.reads(ctx, restored) {
		if read.err != nil {
			t.Errorf("the restore's %s with the same master key: %v", read.name, read.err)
		}
		for kind, value := range read.values {
			values[kind] = value
		}
	}
	for _, kind := range backupCanaryKinds {
		if !strings.Contains(values[kind], "CANARY-"+kind) {
			t.Errorf("restored %s = %q, want CANARY-%s", kind, values[kind], kind)
		}
	}
}
