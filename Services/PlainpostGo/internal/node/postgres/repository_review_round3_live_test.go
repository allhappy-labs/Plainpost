package postgres

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

func TestLiveProviderConfirmedDeletionRemovesActiveProjectionAndRetainsTombstone(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	deletion := testDelta(logical, 1, "deleted-message", "deleted-thread", "deleted-raw", "bodyneedle", 0)
	deletion.Messages[0].Subject = "subjectneedle"
	deletion.Messages[0].Recipients = []string{"recipientneedle@example.test"}
	deletion.Messages[0].Attachments = []mail.Attachment{{PartID: "1.2", Filename: "attachmentneedle.txt", MIME: "text/plain", Size: 4}}
	deletion.Tombstones = []mail.Tombstone{{
		MessageID:         "deleted-message",
		PurgeAt:           now,
		ProviderConfirmed: true,
		RetainedUntil:     now.Add(time.Hour),
	}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, deletion); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"subjectneedle", "recipientneedle", "attachmentneedle", "bodyneedle"} {
		if got, err := repository.Search(ctx, liveAccount, query, 10); err != nil || len(got) != 0 {
			t.Fatalf("confirmed deletion search %q = %#v, %v; want no active result", query, got, err)
		}
	}
	assertDeletedMessageProjection(t, repository, "deleted-message", 1)
	assertThreadProjection(t, repository, "deleted-thread", 0)

	replay := testDelta(logical, 1, "deleted-message", "deleted-thread", "deleted-raw", "resurrection", 1)
	if err := repository.CommitProviderDelta(ctx, liveAccount, replay); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("retained tombstone allowed replay resurrection: %v", err)
	}
	if err := repository.PurgeEligible(ctx, liveAccount, now.Add(2*time.Hour), 16); err != nil {
		t.Fatal(err)
	}
	assertDeletedMessageProjection(t, repository, "deleted-message", 0)
}

func TestLiveLegacyThreadUpgradeRemovesOnlyOrphans(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	// Task 3 appends the independent secrets migration at head 8. Task 5 later
	// appends runtime state at head 9. This legacy
	// fixture specifically verifies Task 2's 0007 upgrade, so seed through 0006.
	for _, migration := range migrations[:6] {
		if _, err := repository.pool.Exec(ctx, string(migration.contents)); err != nil {
			t.Fatalf("apply legacy migration %d: %v", migration.version, err)
		}
		if migration.version == 1 {
			if err := ensureNodeLedgerColumns(ctx, repository.pool); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES($1,$2,$3)", migration.version, migration.name, migration.checksum[:]); err != nil {
			t.Fatalf("record legacy migration %d: %v", migration.version, err)
		}
	}
	if err := sealNodeLedgerColumns(ctx, repository.pool); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_threads(account_id,id) VALUES($1,'referenced-legacy-thread'),($1,'orphaned-legacy-thread')", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document) VALUES($1,'referenced-legacy-message','referenced-legacy-thread',now(),to_tsvector('simple','legacy'))", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if err := repository.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() populated legacy thread projection = %v", err)
	}
	assertThreadProjection(t, repository, "referenced-legacy-thread", 1)
	assertThreadProjection(t, repository, "orphaned-legacy-thread", 0)
	if err := repository.Ready(ctx); err != nil {
		t.Fatalf("Ready() after legacy thread cleanup = %v", err)
	}
}

func TestLiveAttachmentBoundsFailClosedForLegacyDataAndOwnershipMoves(t *testing.T) {
	t.Run("populated-v1-upgrade", func(t *testing.T) {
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
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document) VALUES($1,'legacy-attachment-message','legacy-thread',now(),to_tsvector('simple','legacy'))", liveAccount.String()); err != nil {
			t.Fatal(err)
		}
		for index := 0; index < 257; index++ {
			if _, err := repository.pool.Exec(ctx, "INSERT INTO node_attachments(account_id,message_id,filename,mime,size) VALUES($1,'legacy-attachment-message',$2,'application/octet-stream',1)", liveAccount.String(), fmt.Sprintf("legacy-%03d", index)); err != nil {
				t.Fatal(err)
			}
		}
		if err := repository.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "attachment projection exceeds bounded metadata") {
			t.Fatalf("Migrate() oversized populated v1 attachments = %v, want fail-closed attachment bound", err)
		}
	})

	t.Run("ownership-move", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
			t.Fatal(err)
		}
		if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "attachment-source", "attachment-source-thread", "attachment-source-raw", "source", 0)); err != nil {
			t.Fatal(err)
		}
		if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "attachment-target", "attachment-target-thread", "attachment-target-raw", "target", 1)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, "DELETE FROM node_attachments WHERE account_id=$1 AND message_id='attachment-target'", liveAccount.String()); err != nil {
			t.Fatal(err)
		}
		for index := 0; index < 256; index++ {
			if _, err := repository.pool.Exec(ctx, "INSERT INTO node_attachments(account_id,message_id,part_id,filename,mime,size,hydrated,content_digest) VALUES($1,'attachment-target',$2,'file','application/octet-stream',1,false,NULL)", liveAccount.String(), fmt.Sprintf("target-%03d", index)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := repository.pool.Exec(ctx, "UPDATE node_attachments SET message_id='attachment-target' WHERE account_id=$1 AND message_id='attachment-source'", liveAccount.String()); err == nil {
			t.Fatal("database accepted an ownership move beyond the attachment count bound")
		}
	})
}

func TestLivePendingOperationCannotBeMarkedReconciled(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.RecordOperation(ctx, liveAccount, mail.Operation{ID: "pending-reconciled", Digest: mail.Digest([]byte("pending-reconciled"))}); err != nil {
		t.Fatal(err)
	}
	if err := repository.TransitionOperation(ctx, liveAccount, "pending-reconciled", mail.OperationApplied, nil, true); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("pending -> applied with reconciled=true = %v, want ErrConflict", err)
	}
}

func assertDeletedMessageProjection(t *testing.T, repository *Repository, messageID string, wantTombstones int) {
	t.Helper()
	ctx := context.Background()
	for _, relation := range []struct {
		table string
		where string
	}{
		{"node_messages", "id"},
		{"node_message_bodies", "message_id"},
		{"node_memberships", "message_id"},
		{"node_attachments", "message_id"},
	} {
		var count int
		query := "SELECT count(*) FROM " + relation.table + " WHERE account_id=$1 AND " + relation.where + "=$2"
		if err := repository.pool.QueryRow(ctx, query, liveAccount.String(), messageID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("confirmed deletion retained %d active %s rows", count, relation.table)
		}
	}
	var tombstones int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_tombstones WHERE account_id=$1 AND message_id=$2", liveAccount.String(), messageID).Scan(&tombstones); err != nil {
		t.Fatal(err)
	}
	if tombstones != wantTombstones {
		t.Fatalf("confirmed deletion tombstones = %d, want %d", tombstones, wantTombstones)
	}
}
