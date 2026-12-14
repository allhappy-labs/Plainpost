package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestOperationsDispatchesStatusAndUnblockArguments(t *testing.T) {
	var statusCalls int
	var target operationsUnblockTarget
	runners := operationsCommandRunners{
		status: func(context.Context, io.Writer) error { statusCalls++; return nil },
		unblock: func(_ context.Context, requested operationsUnblockTarget, _ io.Writer) error {
			target = requested
			return nil
		},
	}
	run := func(args ...string) error {
		return runOperationsCommandWithTerminalInputAndRunners(context.Background(), args, strings.NewReader(""), &strings.Builder{}, func(io.Reader) bool { return false }, func() (io.ReadCloser, error) {
			return nil, errors.New("no terminal")
		}, runners)
	}
	if err := run("status"); err != nil || statusCalls != 1 {
		t.Fatalf("status = %v after %d calls, want one non-interactive run", err, statusCalls)
	}
	if err := run("status", "extra"); err == nil || !strings.Contains(err.Error(), "usage: operations status") {
		t.Fatalf("status with an argument = %v, want usage", err)
	}
	if err := run("unblock-mailbox", "--mailbox", "abc"); err != nil || target != (operationsUnblockTarget{mailbox: "abc"}) {
		t.Fatalf("unblock --mailbox = %v, target %+v", err, target)
	}
	if err := run("unblock-mailbox", "--account", "def"); err != nil || target != (operationsUnblockTarget{account: "def"}) {
		t.Fatalf("unblock --account = %v, target %+v", err, target)
	}
	for _, args := range [][]string{{"unblock-mailbox"}, {"unblock-mailbox", "--mailbox"}, {"unblock-mailbox", "--mailbox", ""}, {"unblock-mailbox", "--other", "x"}, {"unblock-mailbox", "--mailbox", "a", "--account", "b"}} {
		if err := run(args...); err == nil || !strings.Contains(err.Error(), "usage: operations unblock-mailbox") {
			t.Fatalf("%v = %v, want usage", args, err)
		}
	}
}

// operationsStatusRepository opens a migrated Node repository in a fresh
// schema through the operations command's own database configuration path.
func operationsStatusRepository(t *testing.T) (config.Config, *pgxpool.Pool) {
	t.Helper()
	baseURL := os.Getenv("TEST_POSTGRES_URL")
	if baseURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for operations status")
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_operations_status_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		base.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = base.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		base.Close()
	})
	schemaDatabaseURL := schemaURL(t, baseURL, schema)
	urlFile := filepath.Join(t.TempDir(), "database-url")
	if err := os.WriteFile(urlFile, []byte(schemaDatabaseURL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{DatabaseURLFile: urlFile}
	repository, closeRepository, err := openOperationsRepository(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	_ = closeRepository()
	pool, err := pgxpool.New(ctx, schemaDatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	account := "00000000-0000-4000-8000-000000000071"
	logical := []byte("operations-status-mail-account-1")
	for _, statement := range []string{
		"INSERT INTO node_accounts(id) VALUES($1)",
		"INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)",
		"INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch) VALUES($1,$2,'Private Folder',1)",
		"INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,cursor,projection_revision,baseline_state) VALUES($1,$2,'INBOX',1,'c',1,'complete')",
		"UPDATE node_provider_mailboxes SET failure_count=4,blocked_error_tag='authentication',last_error_tag='authentication' WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='Private Folder'",
		"INSERT INTO node_provider_download_usage(account_id,logical_mailbox,hour_start,bytes) VALUES($1,$2,date_trunc('hour',now()),3145728),($1,$2,date_trunc('hour',now())-interval '1 hour',1048576),($1,$2,date_trunc('hour',now())-interval '30 hours',99999999)",
	} {
		args := []any{account}
		if strings.Contains(statement, "$2") {
			args = append(args, logical)
		}
		if _, err := pool.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	return cfg, pool
}

func TestOperationsStatusAndUnblockAgainstPostgres(t *testing.T) {
	cfg, pool := operationsStatusRepository(t)
	ctx := context.Background()
	var output strings.Builder
	if err := runLocalMailboxStatusWithConfig(ctx, cfg, &output); err != nil {
		t.Fatal(err)
	}
	status := output.String()
	for _, forbidden := range []string{"Private Folder", "INBOX", "00000000-0000-4000-8000-000000000071"} {
		if strings.Contains(status, forbidden) {
			t.Fatalf("status output names %q:\n%s", forbidden, status)
		}
	}
	logical, err := identity.NewLogicalMailboxID([]byte("operations-status-mail-account-1"))
	if err != nil {
		t.Fatal(err)
	}
	mailAccount := identity.EncodeLogicalMailboxID(logical)
	for _, want := range []string{"mailboxes=2 baseline_incomplete=1 blocked=1 retrying=0", "mail_account=" + mailAccount, "blocked=authentication", "failure_count=4", "baseline=complete", "baseline=incomplete",
		// The last 24 hours only, of an account with no provider session.
		"mail_account=" + mailAccount + " provider=- imap_download_24h_mb=4 daily_budget_mb=none first_sync_paused=false"} {
		if !strings.Contains(status, want) {
			t.Fatalf("status output lacks %q:\n%s", want, status)
		}
	}
	match := regexp.MustCompile(`mailbox=(\S+) role=\S+ baseline=incomplete failure_count=4`).FindStringSubmatch(status)
	if match == nil {
		t.Fatalf("status output has no blocked mailbox handle:\n%s", status)
	}

	output.Reset()
	if err := runLocalUnblockMailboxWithConfig(ctx, cfg, operationsUnblockTarget{mailbox: match[1]}, &output); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(output.String()) != "changed=1" {
		t.Fatalf("unblock output = %q, want changed=1", output.String())
	}
	var blocked *string
	var failures int
	if err := pool.QueryRow(ctx, "SELECT blocked_error_tag,failure_count FROM node_provider_mailboxes WHERE provider_mailbox_id='Private Folder'").Scan(&blocked, &failures); err != nil {
		t.Fatal(err)
	}
	if blocked != nil || failures != 0 {
		t.Fatalf("unblocked mailbox = %v %d, want cleared", blocked, failures)
	}

	output.Reset()
	if err := runLocalUnblockMailboxWithConfig(ctx, cfg, operationsUnblockTarget{account: mailAccount}, &output); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(output.String()) != "changed=0" {
		t.Fatalf("account unblock output = %q, want changed=0", output.String())
	}
	if err := runLocalUnblockMailboxWithConfig(ctx, cfg, operationsUnblockTarget{account: "not-a-mail-account"}, &output); err == nil {
		t.Fatal("unblock accepted a malformed mail account ID")
	}
	if err := runLocalUnblockMailboxWithConfig(ctx, cfg, operationsUnblockTarget{mailbox: "unknown"}, &output); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unblock of an unknown mailbox = %v, want not found", err)
	}
}

func TestOperationsStatusFailuresAreReportedToTheOperator(t *testing.T) {
	diagnostic, ok := operationsFailureDiagnostic([]string{"unblock-mailbox", "--mailbox", "x"}, errors.New("mailbox not found; copy its handle or mail account from operations status"))
	if !ok || diagnostic != "ERROR operations-unblock-mailbox mailbox not found; copy its handle or mail account from operations status" {
		t.Fatalf("diagnostic = %q, %t", diagnostic, ok)
	}
	if _, ok := operationsFailureDiagnostic([]string{"status"}, errors.New(operationsStatusUsage)); !ok {
		t.Fatal("status failure produced no diagnostic")
	}
}

// operations status against a database a pre-tenancy binary migrated (its
// ledger at 0069, without the expand column) reports the schema as behind
// and changes nothing.
func TestOperationsStatusReportsA0069SchemaAsBehind(t *testing.T) {
	cfg, pool := operationsStatusRepository(t)
	ctx := context.Background()
	for _, statement := range []string{
		"DELETE FROM node_schema_migrations WHERE version >= 70",
		"ALTER TABLE node_schema_migrations DROP COLUMN expand",
	} {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	var output strings.Builder
	err := runLocalMailboxStatusWithConfig(ctx, cfg, &output)
	if err == nil || err.Error() != nodepostgres.ErrSchemaBehind.Error() {
		t.Fatalf("operations status on a 0069 schema = %v, want %q", err, nodepostgres.ErrSchemaBehind)
	}
	if output.Len() != 0 {
		t.Fatalf("operations status printed %q for a schema that is behind", output.String())
	}
	var expand, entries int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM pg_attribute WHERE attrelid = 'node_schema_migrations'::regclass AND attname = 'expand' AND NOT attisdropped").Scan(&expand); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM node_schema_migrations").Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if expand != 0 || entries != 69 {
		t.Fatalf("operations status changed the ledger: expand column %d, %d entries", expand, entries)
	}
}
