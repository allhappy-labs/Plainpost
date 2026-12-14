//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// CR-5's store half: AddAccount's one transaction, the switcher's catalog rows, a deletion's end, and the facts the
// Node client reads from the core's own tables.

func TestAddRegistryAccountWritesTheRowItsSourceAndInboxOnce(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	special := `\Inbox`
	inbox := SetupInbox{ID: "mbx_acc2_registry_inbox", Name: "INBOX", Path: "INBOX", SpecialUse: &special}
	added, err := db.AddRegistryAccount(ctx, registryFixture(), inbox, time.Unix(1_000, 0))
	if err != nil || !added {
		t.Fatalf("AddRegistryAccount = %v, %v", added, err)
	}
	if _, found, _ := db.RegistryAccount(ctx, "acc2_registry"); !found {
		t.Fatal("no registry row")
	}
	sources, _ := db.MailSources(ctx)
	if len(sources) != 1 || sources[0].Kind != "direct" || sources[0].Generation != 1 {
		t.Fatalf("sources %+v", sources)
	}
	mailboxes, _ := db.Mailboxes(ctx, store.AllAccounts(), 10)
	if len(mailboxes) != 1 || mailboxes[0].ID != inbox.ID {
		t.Fatalf("mailboxes %+v", mailboxes)
	}
	// The source write logged its sourceChanged in the same transaction.
	changes, _ := db.ChangesSince(ctx, 0, 100)
	sawSource := false
	for _, change := range changes {
		sawSource = sawSource || change.Kind == "sourceChanged"
	}
	if !sawSource {
		t.Fatalf("no sourceChanged: %+v", changes)
	}
	// The same account again writes nothing.
	changed := registryFixture()
	changed.DisplayName = "Someone else"
	if added, err := db.AddRegistryAccount(ctx, changed, inbox, time.Unix(2_000, 0)); err != nil || added {
		t.Fatalf("second add = %v, %v", added, err)
	}
	if row, _, _ := db.RegistryAccount(ctx, "acc2_registry"); row.DisplayName != "Person" {
		t.Fatalf("the second add changed the row: %+v", row)
	}
	// A row with no server is a catalog row's, never an add's.
	serverless := registryFixture()
	serverless.ID, serverless.IMAP.Host, serverless.SMTP.Host = "acc2_none", "", ""
	if _, err := db.AddRegistryAccount(ctx, serverless, inbox, time.Now()); err == nil {
		t.Fatal("an add without servers was written")
	}
}

func TestANodeCatalogRowKnowsNoServerAndNeverOverwritesARow(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	generic := NodeRegistryAccount("acc2_node", "node@example.test", false)
	if inserted, err := db.InsertRegistryAccountIfAbsent(ctx, generic, time.Now()); err != nil || !inserted {
		t.Fatalf("insert = %v, %v", inserted, err)
	}
	row, _, _ := db.RegistryAccount(ctx, "acc2_node")
	if row.HasServers() || row.Origin != RegistryOriginNode || row.AuthKind != RegistryAuthPassword || row.Email != "node@example.test" {
		t.Fatalf("catalog row %+v", row)
	}
	gmail := NodeRegistryAccount("acc2_gmail", "pat@gmail.com", true)
	if _, err := db.InsertRegistryAccountIfAbsent(ctx, gmail, time.Now()); err != nil {
		t.Fatal(err)
	}
	if row, _, _ := db.RegistryAccount(ctx, "acc2_gmail"); row.IMAP.Host != "imap.gmail.com" || row.SMTP.Host != "smtp.gmail.com" {
		t.Fatalf("Gmail catalog row %+v", row)
	}
	// A device account's row stays as it is (a retry, or a catalog entry for an account set up here).
	device := registryFixture()
	if err := db.PutRegistryAccount(ctx, device, time.Now()); err != nil {
		t.Fatal(err)
	}
	if inserted, err := db.InsertRegistryAccountIfAbsent(ctx, NodeRegistryAccount(device.ID, "x@example.test", false), time.Now()); err != nil || inserted {
		t.Fatalf("over a device row = %v, %v", inserted, err)
	}
	if row, _, _ := db.RegistryAccount(ctx, device.ID); row.Origin != RegistryOriginDevice || !row.HasServers() {
		t.Fatalf("device row changed: %+v", row)
	}
	// Only a Node row may lack servers, and then both.
	half := registryFixture()
	half.ID, half.SMTP.Host = "acc2_half", ""
	half.Origin = RegistryOriginNode
	if err := db.PutRegistryAccount(ctx, half, time.Now()); !errors.Is(err, ErrInvalidRegistryAccount) {
		t.Fatalf("a row with one server: %v", err)
	}
}

func TestFinishAccountDeletionRemovesTheRowsLast(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	if _, err := db.AddRegistryAccount(ctx, registryFixture(), SetupInbox{ID: "mbx_i", Name: "INBOX", Path: "INBOX"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.PutAccountDeletion(ctx, AccountDeletion{AccountID: "acc2_registry", SecretKinds: []string{"imapPassword"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if deletion, found, err := db.AccountDeletion(ctx, "acc2_registry"); err != nil || !found || deletion.SecretKinds[0] != "imapPassword" {
		t.Fatalf("AccountDeletion = %+v, %v, %v", deletion, found, err)
	}
	if err := db.FinishAccountDeletion(ctx, "acc2_registry"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := db.RegistryAccount(ctx, "acc2_registry"); found {
		t.Fatal("registry row stayed")
	}
	if sources, _ := db.MailSources(ctx); len(sources) != 0 {
		t.Fatalf("source stayed: %+v", sources)
	}
	if _, found, _ := db.AccountDeletion(ctx, "acc2_registry"); found {
		t.Fatal("deletion row stayed")
	}
}

func TestAccountHostFactsAreTheCoresOwn(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	facts, err := db.AccountHostFacts(ctx, "acc2_registry")
	if err != nil || facts != (AccountHostFacts{DraftsMailboxPath: "Drafts"}) {
		t.Fatalf("an unknown account's facts = %+v, %v", facts, err)
	}
	account := registryFixture()
	sent := "Sent Items"
	account.SentMailbox = &sent
	if err := db.PutRegistryAccount(ctx, account, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES ('mbx_b', 'acc2_registry', 'Drafts', 'Work/Drafts', '\DRAFTS')`,
		`INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES ('mbx_c', 'acc2_registry', 'Other', 'Other/Drafts', '\Drafts')`,
		`INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES ('mbx_a', 'acc2_other', 'Drafts', 'Theirs', '\Drafts')`,
		`INSERT INTO core_jobs (id, kind, account_id, due_at, run_at, payload_json, state, created_at)
			VALUES ('job-1', 'approvedDelivery', 'acc2_registry', 1, 1, '{"requestID":"r","actorID":"a"}', 'scheduled', 1)`,
		`INSERT INTO core_jobs (id, kind, account_id, due_at, run_at, payload_json, state, created_at)
			VALUES ('job-2', 'directSnooze', 'acc2_other', 1, 1, '{}', 'scheduled', 1)`,
	} {
		if err := db.ExecForTest(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.PutAccountDeletion(ctx, AccountDeletion{AccountID: "acc2_registry"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	facts, err = db.AccountHostFacts(ctx, "acc2_registry")
	want := AccountHostFacts{DeliveryJobsUnresolved: true, JobsUnresolved: true, DeletionPending: true, SentMailbox: "Sent Items",
		DraftsMailboxPath: "Work/Drafts"}
	if err != nil || facts != want {
		t.Fatalf("facts = %+v, %v; want %+v", facts, err, want)
	}
	// A snooze holds no switch: the switch hands it over.
	if other, _ := db.AccountHostFacts(ctx, "acc2_other"); other.JobsUnresolved || other.DraftsMailboxPath != "Theirs" {
		t.Fatalf("other account's facts = %+v", other)
	}
}

func TestSourceOpsReadTheCoresDeletionInTheirTransaction(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	logical, node := strings.Repeat("A", 43), "00000000-0000-4000-8000-000000000001"
	if err := db.ExecForTest(ctx, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
		provider_identity, generation, mode_changed_at) VALUES ('acc2_registry', 'node_backed', 'node', ?, ?, 'p', 4, 0)`, node, logical); err != nil {
		t.Fatal(err)
	}
	if err := db.PutAccountDeletion(ctx, AccountDeletion{AccountID: "acc2_registry"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	source := map[string]any{"accountID": "acc2_registry", "kind": "node_backed", "mode": "node", "nodeID": node,
		"logicalMailboxID": logical, "providerIdentity": "p", "generation": 4}
	err := applyJournal(t, db, "ReleaseNodeBackedAccountToDirect", map[string]any{"source": source, "deletionPending": false}, nil)
	if reason, ok := AsRefusal(err); !ok || reason != RefusalGenerationConflict {
		t.Fatalf("release during a core deletion: %v", err)
	}
	next := map[string]any{"accountID": "acc2_registry", "kind": "node_backed", "mode": "fallback", "nodeID": node,
		"logicalMailboxID": logical, "providerIdentity": "p", "generation": 5}
	err = applyJournal(t, db, "ReplaceMailSource", map[string]any{"source": next, "expectedGeneration": 4,
		"deliveryJobsUnresolved": false, "jobsUnresolved": false, "deletionPending": false}, nil)
	if reason, ok := AsRefusal(err); !ok || reason != RefusalGenerationConflict {
		t.Fatalf("replace during a core deletion: %v", err)
	}
}
