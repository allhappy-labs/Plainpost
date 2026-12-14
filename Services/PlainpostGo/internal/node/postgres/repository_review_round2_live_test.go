package postgres

import (
	"context"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestLiveDatabaseRejectsAccountSingletonEscapeHatch(t *testing.T) {
	repository, _ := liveRepository(t)
	_, err := repository.pool.Exec(context.Background(), "INSERT INTO node_accounts(id,singleton) VALUES($1,false)", "00000000-0000-0000-0000-000000000002")
	if err == nil {
		t.Fatal("database accepted a second account with singleton=false")
	}
}

func TestLivePurgeRequiresConfirmationAndConfirmationCannotRegress(t *testing.T) {
	t.Run("unconfirmed tombstone retains content", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		delta := testDelta(logical, 1, "tentative-message", "tentative-thread", "tentative-raw", "tentative-body", 0)
		delta.Tombstones = []mail.Tombstone{{MessageID: "tentative-message", PurgeAt: now, ProviderConfirmed: false, RetainedUntil: now.Add(time.Hour)}}
		if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
			t.Fatal(err)
		}
		if err := repository.PurgeEligible(ctx, liveAccount, now.Add(time.Second), 1); err != nil {
			t.Fatal(err)
		}
		var bodies int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_message_bodies WHERE account_id=$1 AND message_id='tentative-message'", liveAccount.String()).Scan(&bodies); err != nil {
			t.Fatal(err)
		}
		if bodies != 1 {
			t.Fatalf("unconfirmed due tombstone purged %d bodies, want content retained", 1-bodies)
		}
	})

	t.Run("confirmed deadline is monotonic", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		confirmed := testDelta(logical, 1, "confirmed-message", "confirmed-thread", "confirmed-raw", "confirmed-body", 0)
		confirmedAt := now.Add(time.Minute)
		confirmed.Tombstones = []mail.Tombstone{{MessageID: "confirmed-message", PurgeAt: confirmedAt, ProviderConfirmed: true, RetainedUntil: confirmedAt.Add(time.Hour)}}
		if err := repository.CommitProviderDelta(ctx, liveAccount, confirmed); err != nil {
			t.Fatal(err)
		}
		downgrade := mail.ProviderDelta{
			LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1},
			ExpectedCursor: cursorFor(1), ExpectedRevision: 1, Cursor: cursorFor(2), Revision: 2,
			Tombstones: []mail.Tombstone{{MessageID: "confirmed-message", PurgeAt: now.Add(23 * time.Hour), ProviderConfirmed: false, RetainedUntil: now.Add(24 * time.Hour)}},
		}
		if err := repository.CommitProviderDelta(ctx, liveAccount, downgrade); err != nil {
			t.Fatal(err)
		}
		var providerConfirmed bool
		var purgeAt time.Time
		if err := repository.pool.QueryRow(ctx, "SELECT provider_confirmed,purge_at FROM node_tombstones WHERE account_id=$1 AND message_id='confirmed-message'", liveAccount.String()).Scan(&providerConfirmed, &purgeAt); err != nil {
			t.Fatal(err)
		}
		if !providerConfirmed || purgeAt.After(confirmedAt) {
			t.Fatalf("confirmed tombstone regressed to confirmed=%t purge_at=%s, want confirmed no later than %s", providerConfirmed, purgeAt, confirmedAt)
		}
	})
}

func TestLiveWatermarksAreMailboxAndEpochScopedWithForeignKeysAndCAS(t *testing.T) {
	repository, first := liveRepository(t)
	ctx := context.Background()
	second := logicalMailboxID(t, []byte("abcdefghijklmnopqrstuvwxyzABCDEF"))
	for _, logical := range []identity.LogicalMailboxID{first, second} {
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
			t.Fatal(err)
		}
	}
	client := mail.ClientID("watermark-client")
	if err := repository.CompareAndSetClient(ctx, liveAccount, client, 0, 1); err != nil {
		t.Fatal(err)
	}
	provider := mail.ProviderMailbox{ID: "inbox", Epoch: 1}
	for _, logical := range []identity.LogicalMailboxID{first, second} {
		if err := repository.CompareAndSetWatermark(ctx, liveAccount, client, logical, provider, 0, 1); err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			results <- repository.CompareAndSetWatermark(ctx, liveAccount, client, first, provider, 1, 2)
		}()
	}
	close(start)
	assertOneCASWinner(t, results)
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, first, "inbox", 2); err != nil {
		t.Fatal(err)
	}
	if err := repository.CompareAndSetWatermark(ctx, liveAccount, client, first, mail.ProviderMailbox{ID: "inbox", Epoch: 2}, 0, 1); err != nil {
		t.Fatalf("epoch-scoped baseline = %v", err)
	}
	var count int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_notification_watermarks WHERE account_id=$1 AND client_id=$2", liveAccount.String(), string(client)).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("mailbox- and epoch-scoped watermark rows = %d, want 3", count)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_notification_watermarks(account_id,client_id,logical_mailbox,provider_mailbox_id,epoch,watermark) VALUES($1,$2,$3,'missing',1,1)", liveAccount.String(), string(client), first.Bytes()); err == nil {
		t.Fatal("watermark accepted a missing provider mailbox")
	}
}

func TestLiveAttachmentsPreserveEqualMetadataByStablePartIdentity(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "attachment-message", "attachment-thread", "attachment-raw", "attachment-body", 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_attachments WHERE account_id=$1 AND message_id='attachment-message'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	for _, partID := range []string{"1.2", "1.3"} {
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_attachments(account_id,message_id,part_id,filename,mime,size,hydrated,content_digest) VALUES($1,'attachment-message',$2,'same.pdf','application/pdf',7,false,NULL)", liveAccount.String(), partID); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_attachments WHERE account_id=$1 AND message_id='attachment-message'", liveAccount.String()).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("equal-metadata attachment siblings = %d, want 2", count)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_attachments(account_id,message_id,part_id,filename,mime,size,hydrated,content_digest) VALUES($1,'attachment-message','1.2','replacement.pdf','application/pdf',8,false,NULL)", liveAccount.String()); err == nil {
		t.Fatal("attachment accepted a duplicate provider-neutral part ID")
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_attachments(account_id,message_id,part_id,filename,mime,size,hydrated,content_digest) VALUES($1,'attachment-message','1.4','same.pdf','application/pdf',7,true,NULL)", liveAccount.String()); err == nil {
		t.Fatal("attachment accepted hydrated state without a digest")
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_attachments(account_id,message_id,part_id,filename,mime,size,hydrated,content_digest) VALUES($1,'attachment-message','1.5','same.pdf','application/pdf',7,false,$2)", liveAccount.String(), make([]byte, 32)); err == nil {
		t.Fatal("attachment accepted a digest while marked unhydrated")
	}
}

func TestLiveAttachmentAggregateMetadataLimitIsDatabaseEnforced(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "attachment-limit-message", "attachment-limit-thread", "attachment-limit-raw", "attachment-limit-body", 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_attachments WHERE account_id=$1 AND message_id='attachment-limit-message'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	part := strings.Repeat("p", 500)
	filename := strings.Repeat("f", 512)
	mime := strings.Repeat("m", 255)
	for index := 0; index < 129; index++ {
		_, err := repository.pool.Exec(ctx, "INSERT INTO node_attachments(account_id,message_id,part_id,filename,mime,size,hydrated,content_digest) VALUES($1,'attachment-limit-message',$2,$3,$4,7,false,NULL)", liveAccount.String(), fmt.Sprintf("%03d-%s", index, part), filename, mime)
		if err != nil {
			return
		}
	}
	t.Fatal("database accepted attachment metadata beyond the aggregate projection bound")
}

func TestLiveVersionOnlyV1UpgradeRepairsBodiesAndDiscardsUnscopedWatermarks(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	first, err := fs.ReadFile(embeddedNodeMigrations, "migrations/0001_node.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, string(first)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version) VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch) VALUES($1,$2,'inbox',1)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_messages(account_id,id,thread_id,body,received_at,search_document) VALUES($1,'legacy-message','legacy-thread','legacy-body',now(),to_tsvector('simple','legacy-body'))", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id) VALUES($1,$2,'inbox',1,'legacy-raw','legacy-message')", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_tombstones(account_id,message_id,purge_at,provider_confirmed) VALUES($1,'legacy-message',now(),false)", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_clients(account_id,id,revision) VALUES($1,'legacy-client',1)", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_notification_watermarks(account_id,client_id,watermark) VALUES($1,'legacy-client',1),($1,'orphan-client',1)", liveAccount.String()); err != nil {
		t.Fatal(err)
	}

	if err := repository.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() populated v1 schema = %v", err)
	}
	var body string
	if err := repository.pool.QueryRow(ctx, "SELECT body FROM node_message_bodies WHERE account_id=$1 AND message_id='legacy-message'", liveAccount.String()).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if body != "legacy-body" {
		t.Fatalf("legacy body = %q, want preserved body", body)
	}
	if results, err := repository.Search(ctx, liveAccount, "legacy-body", 10); err != nil || len(results) != 1 || results[0].MessageID != "legacy-message" {
		t.Fatalf("legacy search = %#v, %v", results, err)
	}
	var clients, watermarks, tombstones int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_clients WHERE account_id=$1", liveAccount.String()).Scan(&clients); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_notification_watermarks WHERE account_id=$1", liveAccount.String()).Scan(&watermarks); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_tombstones WHERE account_id=$1 AND message_id='legacy-message'", liveAccount.String()).Scan(&tombstones); err != nil {
		t.Fatal(err)
	}
	if clients != 1 || watermarks != 0 || tombstones != 1 {
		t.Fatalf("v1 upgrade clients/watermarks/tombstones = %d/%d/%d, want 1/0/1", clients, watermarks, tombstones)
	}
	if err := repository.Ready(ctx); err != nil {
		t.Fatalf("Ready() after v1 upgrade = %v", err)
	}
}
