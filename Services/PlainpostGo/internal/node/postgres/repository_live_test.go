package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const wantNodeMigrationHead = 127

var liveAccount = mustAccountID("00000000-0000-0000-0000-000000000001")

func mustAccountID(value string) identity.AccountID {
	id, err := identity.ParseAccountID(value)
	if err != nil {
		panic(err)
	}
	return id
}

func mustDeviceID(value string) identity.DeviceID {
	id, err := identity.ParseDeviceID(value)
	if err != nil {
		panic(err)
	}
	return id
}

func logicalMailboxID(t *testing.T, raw []byte) identity.LogicalMailboxID {
	t.Helper()
	id, err := identity.NewLogicalMailboxID(raw)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func setLiveLogicalAuthorityEpoch(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, epoch uint64) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), "UPDATE node_logical_mailboxes SET authority_epoch=$3 WHERE account_id=$1 AND id=$2", liveAccount.String(), logical.Bytes(), epoch); err != nil {
		t.Fatal(err)
	}
}

func TestLiveNodeMigrationLedgerDetectsDriftAheadAndNonContiguousHistory(t *testing.T) {
	t.Run("idempotency-drift-and-readiness", func(t *testing.T) {
		repository, _ := liveRepository(t)
		ctx := context.Background()
		if err := repository.Migrate(ctx); err != nil {
			t.Fatalf("second Migrate() = %v", err)
		}
		migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
		if err != nil {
			t.Fatal(err)
		}
		rows, err := repository.pool.Query(ctx, "SELECT version,name,checksum FROM node_schema_migrations ORDER BY version")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for index, migration := range migrations {
			if !rows.Next() {
				t.Fatalf("migration ledger stopped at %d, want version %d", index, migration.version)
			}
			var version int
			var name string
			var checksum []byte
			if err := rows.Scan(&version, &name, &checksum); err != nil {
				t.Fatal(err)
			}
			if version != migration.version || name != migration.name || !equalNodeBytes(checksum, migration.checksum[:]) {
				t.Fatalf("migration ledger entry = %d/%q/%x, want %d/%q/%x", version, name, checksum, migration.version, migration.name, migration.checksum)
			}
		}
		if rows.Next() {
			t.Fatal("migration ledger contains an entry after the embedded head")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		var nullable int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='node_schema_migrations' AND column_name IN ('name','checksum') AND is_nullable='YES'").Scan(&nullable); err != nil {
			t.Fatal(err)
		}
		if nullable != 0 {
			t.Fatalf("node migration ledger allows %d nullable name/checksum columns", nullable)
		}
		if err := repository.Ready(ctx); err != nil {
			t.Fatalf("Ready() = %v", err)
		}
		if _, err := repository.pool.Exec(ctx, "UPDATE node_schema_migrations SET checksum=decode(repeat('ff',32),'hex') WHERE version=1"); err != nil {
			t.Fatal(err)
		}
		if err := repository.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "drift") {
			t.Fatalf("Migrate() = %v, want drift", err)
		}
		if err := repository.Ready(ctx); err == nil || !strings.Contains(err.Error(), "drift") {
			t.Fatalf("Ready() = %v, want drift", err)
		}
	})

	t.Run("name-drift", func(t *testing.T) {
		repository, _ := liveRepository(t)
		ctx := context.Background()
		if _, err := repository.pool.Exec(ctx, "UPDATE node_schema_migrations SET name='0001_renamed.sql' WHERE version=1"); err != nil {
			t.Fatal(err)
		}
		if err := repository.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "drift") {
			t.Fatalf("Migrate() = %v, want name drift", err)
		}
	})

	t.Run("ahead", func(t *testing.T) {
		repository, _ := liveSchema(t)
		ctx := context.Background()
		if _, err := repository.pool.Exec(ctx, `CREATE TABLE node_schema_migrations (
			version INTEGER PRIMARY KEY, name TEXT NOT NULL, checksum BYTEA NOT NULL, applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES($1,$2,decode(repeat('00',32),'hex'))", wantNodeMigrationHead+1, "0029_future.sql"); err != nil {
			t.Fatal(err)
		}
		if err := repository.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "ahead") {
			t.Fatalf("Migrate() = %v, want ahead error", err)
		}
		var relation *string
		if err := repository.pool.QueryRow(ctx, "SELECT to_regclass('node_accounts')::text").Scan(&relation); err != nil {
			t.Fatal(err)
		}
		if relation != nil {
			t.Fatal("Migrate() changed the schema after rejecting an ahead ledger")
		}
	})

	t.Run("non-contiguous", func(t *testing.T) {
		repository, _ := liveSchema(t)
		ctx := context.Background()
		if _, err := repository.pool.Exec(ctx, `CREATE TABLE node_schema_migrations (
			version INTEGER PRIMARY KEY, name TEXT NOT NULL, checksum BYTEA NOT NULL, applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES(2,'0002_projection_integrity.sql',decode(repeat('00',32),'hex'))"); err != nil {
			t.Fatal(err)
		}
		if err := repository.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "non-contiguous") {
			t.Fatalf("Migrate() = %v, want non-contiguous history error", err)
		}
	})
}

func TestLiveTask6MigrationHeadAndHistory(t *testing.T) {
	TestLiveNodeMigrationLedgerDetectsDriftAheadAndNonContiguousHistory(t)
}

func TestLiveTask6MigrationResetsLegacyHydrationFailClosed(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal("load migration fixture")
	}
	for _, migration := range migrations[:9] {
		if _, err := repository.pool.Exec(ctx, string(migration.contents)); err != nil {
			t.Fatal("apply pre-Task 6 migration")
		}
		if migration.version == 1 {
			if err := ensureNodeLedgerColumns(ctx, repository.pool); err != nil {
				t.Fatal("upgrade migration ledger")
			}
		}
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES($1,$2,$3)", migration.version, migration.name, migration.checksum[:]); err != nil {
			t.Fatal("record pre-Task 6 migration")
		}
	}
	if err := sealNodeLedgerColumns(ctx, repository.pool); err != nil {
		t.Fatal("seal migration ledger")
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", liveAccount.String()); err != nil {
		t.Fatal("seed legacy account")
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_threads(account_id,id) VALUES($1,'legacy-attachment-thread')", liveAccount.String()); err != nil {
		t.Fatal("seed legacy thread")
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document)
		VALUES($1,'legacy-attachment-message','legacy-attachment-thread',clock_timestamp(),to_tsvector('simple','legacy'))`, liveAccount.String()); err != nil {
		t.Fatal("seed legacy message")
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_attachments(
		account_id,message_id,part_id,filename,mime,size,hydrated,content_digest,disposition,content_id
	) VALUES($1,'legacy-attachment-message','legacy:fixture','legacy.bin','application/octet-stream',7,true,decode(repeat('ab',32),'hex'),'attachment','')`, liveAccount.String()); err != nil {
		t.Fatal("seed legacy hydrated attachment")
	}

	if err := repository.Migrate(ctx); err != nil {
		t.Fatal("apply Task 6 migration")
	}
	var hydrated bool
	var digestCleared, actualSizeCleared, blobCleared bool
	if err := repository.pool.QueryRow(ctx, `SELECT hydrated,content_digest IS NULL,actual_size IS NULL,blob_id IS NULL
		FROM node_attachments WHERE account_id=$1 AND message_id='legacy-attachment-message' AND part_id='legacy:fixture'`, liveAccount.String()).Scan(&hydrated, &digestCleared, &actualSizeCleared, &blobCleared); err != nil {
		t.Fatal("read migrated legacy attachment")
	}
	var blobs, bindings, quotas int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_attachment_blobs WHERE account_id=$1", liveAccount.String()).Scan(&blobs); err != nil {
		t.Fatal("count migrated blobs")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_attachment_bindings WHERE account_id=$1", liveAccount.String()).Scan(&bindings); err != nil {
		t.Fatal("count migrated bindings")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_attachment_quota WHERE account_id=$1", liveAccount.String()).Scan(&quotas); err != nil {
		t.Fatal("count migrated quota rows")
	}
	if hydrated || !digestCleared || !actualSizeCleared || !blobCleared || blobs != 0 || bindings != 0 || quotas != 0 {
		t.Fatal("Task 6 migration fabricated lifecycle state for legacy hydration")
	}
}

func TestLiveAttachmentPublicationReceiptMigrationBackfillsLegacyRows(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal("load migration fixture")
	}
	for _, migration := range migrations[:21] {
		if _, err := repository.pool.Exec(ctx, string(migration.contents)); err != nil {
			t.Fatalf("apply migration %d: %v", migration.version, err)
		}
		if migration.version == 1 {
			if err := ensureNodeLedgerColumns(ctx, repository.pool); err != nil {
				t.Fatal("upgrade migration ledger")
			}
		}
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES($1,$2,$3)", migration.version, migration.name, migration.checksum[:]); err != nil {
			t.Fatalf("record migration %d: %v", migration.version, err)
		}
	}
	if err := sealNodeLedgerColumns(ctx, repository.pool); err != nil {
		t.Fatal("seal migration ledger")
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", liveAccount.String()); err != nil {
		t.Fatal("seed receipt migration account")
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_threads(account_id,id) VALUES($1,'receipt-migration-thread')", liveAccount.String()); err != nil {
		t.Fatal("seed receipt migration thread")
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document)
		VALUES($1,'receipt-migration-message','receipt-migration-thread',clock_timestamp(),to_tsvector('simple','receipt'))`, liveAccount.String()); err != nil {
		t.Fatal("seed receipt migration message")
	}
	logical := bytes.Repeat([]byte{0x71}, 32)
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical); err != nil {
		t.Fatal("seed receipt migration mailbox")
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_attachments(account_id,message_id,part_id,filename,mime,size,hydrated,content_digest,disposition,content_id)
		VALUES($1,'receipt-migration-message','receipt-migration-part','fixture.bin','application/octet-stream',4,false,NULL,'attachment','')`, liveAccount.String()); err != nil {
		t.Fatal("seed receipt migration attachment")
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin receipt migration fixture")
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document)
		VALUES($1,'receipt-migration-available','receipt-migration-thread',clock_timestamp(),to_tsvector('simple','receipt')),($1,'receipt-migration-s3','receipt-migration-thread',clock_timestamp(),to_tsvector('simple','receipt'))`, liveAccount.String()); err != nil {
		t.Fatal("seed receipt migration companion messages")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachments(account_id,message_id,part_id,filename,mime,size,hydrated,content_digest,actual_size,blob_id,disposition,content_id)
		VALUES($1,'receipt-migration-available','receipt-migration-part','fixture.bin','application/octet-stream',4,true,decode(repeat('12',32),'hex'),4,decode(repeat('02',32),'hex'),'attachment',''),
		($1,'receipt-migration-s3','receipt-migration-part','fixture.bin','application/octet-stream',4,false,NULL,NULL,NULL,'attachment','')`, liveAccount.String()); err != nil {
		t.Fatalf("seed receipt migration companion attachments: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_quota(account_id,limit_bytes,used_bytes,reserved_bytes)
		VALUES($1,209715200,4,104857600)`, liveAccount.String()); err != nil {
		t.Fatalf("seed receipt migration quota: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_bindings(
		account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,stage_id,claim_token,claim_started_at,lease_expires_at,reserved_bytes,
		captured_provider_mailbox_id,captured_provider_epoch,captured_provider_raw_id,captured_projection_revision)
		VALUES($1,$2,'receipt-migration-message','receipt-migration-part',1,'hydrating',decode(repeat('09',16),'hex'),decode(repeat('0b',16),'hex'),clock_timestamp(),clock_timestamp()+interval '1 hour',52428800,'inbox',1,'receipt-raw',1)`, liveAccount.String(), logical); err != nil {
		t.Fatalf("seed receipt migration stage owner: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_bindings(account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,blob_id,ref_wrap_nonce,ref_wrapped_data_key)
		VALUES($1,$2,'receipt-migration-available','receipt-migration-part',1,'available',decode(repeat('02',32),'hex'),decode(repeat('04',12),'hex'),decode(repeat('05',48),'hex'))`, liveAccount.String(), logical); err != nil {
		t.Fatalf("seed receipt migration available owner: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_bindings(
		account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,stage_id,claim_token,claim_started_at,lease_expires_at,reserved_bytes,
		captured_provider_mailbox_id,captured_provider_epoch,captured_provider_raw_id,captured_projection_revision)
		VALUES($1,$2,'receipt-migration-s3','receipt-migration-part',1,'hydrating',decode(repeat('0b',16),'hex'),decode(repeat('0d',16),'hex'),clock_timestamp(),clock_timestamp()+interval '1 hour',52428800,'inbox',1,'receipt-raw-s3',1)`, liveAccount.String(), logical); err != nil {
		t.Fatalf("seed receipt migration S3 stage owner: %v", err)
	}
	insertLegacy := func(exec func(context.Context, string, ...any) (pgconn.CommandTag, error), blob, digest, stage, token, backend, version, state string) {
		t.Helper()
		_, err := exec(ctx, `INSERT INTO node_attachment_blobs(
			account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
			canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,stage_id,publish_token,state,lease_expires_at,hard_deadline
		) VALUES($1,decode(repeat($2,32),'hex'),decode(repeat($3,32),'hex'),4,decode(repeat($4,32),'hex'),84,1,1048576,
			decode(repeat($5,32),'hex'),decode(repeat($6,4),'hex'),decode(repeat($7,12),'hex'),decode(repeat($8,48),'hex'),$9,$10,
			CASE WHEN $11='publishing' THEN decode(repeat($12,16),'hex') ELSE NULL END,
			CASE WHEN $11='publishing' THEN decode(repeat($13,16),'hex') ELSE NULL END,$11,
			CASE WHEN $11='publishing' THEN clock_timestamp()+interval '1 hour' ELSE NULL END,
			CASE WHEN $11='publishing' THEN clock_timestamp()+interval '2 hours' ELSE NULL END)`,
			liveAccount.String(), blob, digest, blob, blob, "01", "02", "03", backend, version, state, stage, token)
		if err != nil {
			t.Fatalf("seed legacy %s %s row: %v", backend, state, err)
		}
	}
	insertLegacy(tx.Exec, "01", "11", "09", "0a", "filesystem", "", "publishing")
	insertLegacy(tx.Exec, "02", "12", "00", "00", "filesystem", "", "available")
	insertLegacy(tx.Exec, "03", "13", "0b", "0c", "s3", "version-1", "publishing")
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit receipt migration fixture: %v", err)
	}
	// Only 0022 itself: these rows have the 48-byte wrappers of their time,
	// which 0122 (cutover-bound, no compatibility) refuses.
	if migrations[21].version != 22 {
		t.Fatalf("migration 22 = %d", migrations[21].version)
	}
	if _, err := repository.pool.Exec(ctx, string(migrations[21].contents)); err != nil {
		t.Fatalf("apply receipt migration: %v", err)
	}
	var filesystemPublishing, filesystemAvailable, s3Publishing bool
	if err := repository.pool.QueryRow(ctx, `SELECT
		(SELECT backend_receipt_recorded FROM node_attachment_blobs WHERE blob_id=decode(repeat('01',32),'hex')),
		(SELECT backend_receipt_recorded FROM node_attachment_blobs WHERE blob_id=decode(repeat('02',32),'hex')),
		(SELECT backend_receipt_recorded FROM node_attachment_blobs WHERE blob_id=decode(repeat('03',32),'hex'))`).Scan(&filesystemPublishing, &filesystemAvailable, &s3Publishing); err != nil {
		t.Fatal("read migrated receipt states")
	}
	if filesystemPublishing || !filesystemAvailable || !s3Publishing {
		t.Fatalf("legacy receipt states = filesystem publishing %t, filesystem available %t, s3 publishing %t; want false,true,true", filesystemPublishing, filesystemAvailable, s3Publishing)
	}
	newTx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin new receipt default fixture")
	}
	if _, err := newTx.Exec(ctx, "UPDATE node_attachment_quota SET used_bytes=used_bytes+4 WHERE account_id=$1", liveAccount.String()); err != nil {
		_ = newTx.Rollback(ctx)
		t.Fatal("reserve new receipt default quota")
	}
	insertLegacy(newTx.Exec, "04", "14", "0d", "0e", "filesystem", "", "corrupt")
	if err := newTx.Commit(ctx); err != nil {
		t.Fatalf("commit new receipt default fixture: %v", err)
	}
	var newDefault bool
	if err := repository.pool.QueryRow(ctx, `SELECT backend_receipt_recorded FROM node_attachment_blobs WHERE blob_id=decode(repeat('04',32),'hex')`).Scan(&newDefault); err != nil {
		t.Fatal("read new receipt default")
	}
	if newDefault {
		t.Fatal("new publication receipt defaulted to acknowledged")
	}
}

// 0018 adds immutable provider generations for all newly-recorded membership
// evidence. Pre-0018 continuous operation receipts necessarily lack that
// column, though, so this fixture upgrades actual settled legacy membership
// and Move receipts through the normal migration ledger rather than assuming
// a fresh database.
func TestLiveSignedMutationDraftMigrationUpgradesSettledLegacyGenerationUnfencedReceipts(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) != wantNodeMigrationHead || migrations[17].version != 18 {
		t.Fatalf("migration fixture = %d entries ending at %d; want current history through 0027", len(migrations), migrations[len(migrations)-1].version)
	}
	for _, migration := range migrations[:17] {
		if _, err := repository.pool.Exec(ctx, string(migration.contents)); err != nil {
			t.Fatalf("apply pre-0018 migration %d: %v", migration.version, err)
		}
		if migration.version == 1 {
			if err := ensureNodeLedgerColumns(ctx, repository.pool); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES($1,$2,$3)", migration.version, migration.name, migration.checksum[:]); err != nil {
			t.Fatalf("record pre-0018 migration %d: %v", migration.version, err)
		}
	}
	if err := sealNodeLedgerColumns(ctx, repository.pool); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, receipt := range []struct {
		id   string
		kind string
		raw  string
	}{
		{id: "legacy-membership-operation", kind: "delete", raw: "legacy-raw"},
		{id: "legacy-move-operation", kind: "move", raw: "legacy-move-raw"},
	} {
		seedPre0018GenerationUnfencedOperation(t, repository, logical, receipt.id, receipt.kind, receipt.raw)
		settlePre0018GenerationUnfencedOperation(t, repository, receipt.id)
	}

	if err := repository.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() settled legacy receipts = %v; want compatible 0018 upgrade", err)
	}
	var compatibleRows int
	if err := repository.pool.QueryRow(ctx, `SELECT count(*)
		FROM node_operations
		WHERE account_id=$1
		  AND id IN ('legacy-membership-operation','legacy-move-operation')
		  AND provider_epoch IS NULL
		  AND move_target_provider_mailbox_id IS NULL
		  AND move_target_provider_epoch IS NULL
		  AND signer_device_id IS NULL
		  AND signer_trust_epoch IS NULL`, liveAccount.String()).Scan(&compatibleRows); err != nil {
		t.Fatal(err)
	}
	if compatibleRows != 2 {
		t.Fatalf("settled legacy membership/move receipts were rewritten as provider authority: compatible rows=%d; want 2", compatibleRows)
	}
	// A settled pre-0018 receipt is historical evidence, not a malformed new
	// receipt. Hydration must retain it as sealed data so exact signed replay
	// collides rather than turning a readable migration into a post-upgrade
	// recovery failure. The explicit marker must remain impossible to confuse
	// with ordinary epoch-zero authority.
	for _, receipt := range []struct {
		id   string
		kind provider.OperationKind
		raw  string
	}{
		{id: "legacy-membership-operation", kind: provider.OperationDelete, raw: "legacy-raw"},
		{id: "legacy-move-operation", kind: provider.OperationMove, raw: "legacy-move-raw"},
	} {
		t.Run(receipt.id, func(t *testing.T) {
			entry, err := repository.ReadDurableOperation(ctx, liveAccount, receipt.id)
			if err != nil {
				t.Fatalf("ReadDurableOperation(%q) after settled legacy upgrade = %v; want sealed historical receipt", receipt.id, err)
			}
			if !entry.LegacyGenerationUnfenced || entry.State != mail.OperationConflicted || !entry.State.Terminal() || entry.SignerDeviceID != (identity.DeviceID{}) || entry.SignerTrustEpoch.Uint64() != 0 || !entry.DraftChild.Empty() || entry.MoveDestination != (mail.ProviderMailbox{}) {
				t.Fatalf("hydrated settled legacy receipt = %#v; want sealed unsigned terminal generation-unfenced evidence", entry)
			}
			if entry.Kind != receipt.kind || entry.RecoveryEvidence != (mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", RawID: receipt.raw}) {
				t.Fatalf("hydrated settled legacy evidence = %#v; want exact old %s membership", entry, receipt.kind)
			}
		})
	}
	page, err := repository.ListDurableRecoveryHeadPage(ctx, liveAccount, nil, 1)
	if err != nil {
		t.Fatalf("ListDurableRecoveryHeadPage() settled legacy receipts = %v", err)
	}
	if len(page.Heads) != 0 || !page.Exhausted {
		t.Fatalf("settled legacy receipts appeared in recovery heads: %#v", page)
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	signer, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000095")
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrustEpoch(1)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("strict-signed-replay-collides-with-sealed-legacy")
	strictReplay := mail.OperationJournal{
		ID: "legacy-membership-operation", Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1,
		Kind: provider.OperationDelete, Canonical: canonical,
		RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "legacy-raw"},
		SignerDeviceID:   signer, SignerTrustEpoch: trust,
	}
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, strictReplay); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("RecordDurableOperation(new signed collision with sealed legacy) = %v; want ErrConflict", err)
	}
	legacyMint := strictReplay
	legacyMint.ID = "api-cannot-mint-generation-unfenced-legacy"
	legacyMint.LegacyGenerationUnfenced = true
	legacyMint.RecoveryEvidence.ProviderEpoch = 0
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, legacyMint); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("RecordDurableOperation(minted generation-unfenced legacy) = %v; want ErrConflict", err)
	}
}

// An unresolved receipt lacks the provider generation that would make future
// provider I/O safe. The migration therefore must stop before its first ALTER,
// retaining the exact 0017 schema and ledger for a later explicit resolution.
func TestLiveSignedMutationDraftMigrationRejectsUnresolvedLegacyGenerationUnfencedReceiptBeforeSchemaChange(t *testing.T) {
	repository, logical := livePre0018GenerationUnfencedFixture(t)
	ctx := context.Background()
	seedPre0018GenerationUnfencedOperation(t, repository, logical, "unresolved-legacy-membership", "delete", "unresolved-raw")

	err := repository.Migrate(ctx)
	if err == nil || !strings.Contains(err.Error(), "unresolved legacy provider-generation receipt") {
		t.Fatalf("Migrate() unresolved legacy receipt = %v; want deterministic preflight rejection", err)
	}
	var providerEpochColumn bool
	if err := repository.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name='node_operations' AND column_name='provider_epoch'
	)`).Scan(&providerEpochColumn); err != nil {
		t.Fatal(err)
	}
	if providerEpochColumn {
		t.Fatal("unresolved legacy preflight partially applied the 0018 provider_epoch schema")
	}
	var head int
	if err := repository.pool.QueryRow(ctx, "SELECT max(version) FROM node_schema_migrations").Scan(&head); err != nil {
		t.Fatal(err)
	}
	if head != 17 {
		t.Fatalf("unresolved legacy preflight recorded migration head %d; want 17", head)
	}
}

// Grandfathering applies only to records that already existed at the 0018
// boundary. A direct post-upgrade writer cannot mint an unsigned
// generation-unfenced logical receipt merely because the historical shape is
// still readable.
func TestLiveSignedMutationDraftMigrationRejectsNewLegacyGenerationUnfencedReceipt(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_operations(
		account_id,id,digest,state,result,reconciled,logical_mailbox,authority_epoch,operation_kind,canonical_bytes,
		evidence_kind,provider_mailbox_id,raw_id
	) VALUES($1,'new-legacy-membership-operation',decode(repeat('44',32),'hex'),'pending','',false,$2,1,'delete',decode('44','hex'),
		'membership','INBOX','new-legacy-raw')`, liveAccount.String(), logical.Bytes()); err == nil || !strings.Contains(err.Error(), "cannot omit provider generation evidence") {
		t.Fatalf("new legacy-shaped insert = %v; want forward-only provider-generation rejection", err)
	}
}

func livePre0018GenerationUnfencedFixture(t *testing.T) (*Repository, identity.LogicalMailboxID) {
	t.Helper()
	repository, _ := liveSchema(t)
	ctx := context.Background()
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations[:17] {
		if _, err := repository.pool.Exec(ctx, string(migration.contents)); err != nil {
			t.Fatalf("apply pre-0018 migration %d: %v", migration.version, err)
		}
		if migration.version == 1 {
			if err := ensureNodeLedgerColumns(ctx, repository.pool); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES($1,$2,$3)", migration.version, migration.name, migration.checksum[:]); err != nil {
			t.Fatalf("record pre-0018 migration %d: %v", migration.version, err)
		}
	}
	if err := sealNodeLedgerColumns(ctx, repository.pool); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	return repository, logical
}

func seedPre0018GenerationUnfencedOperation(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, id, kind, rawID string) {
	t.Helper()
	ctx := context.Background()
	canonical := []byte("pre-0018-generation-unfenced-" + id)
	digest := mail.Digest(canonical)
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_operations(
		account_id,id,digest,state,result,reconciled,logical_mailbox,authority_epoch,operation_kind,canonical_bytes,
		evidence_kind,provider_mailbox_id,raw_id
	) VALUES($1,$2,$3,'pending','',false,$4,1,$5,$6,
		'membership','INBOX',$7)`, liveAccount.String(), id, digest[:], logical.Bytes(), kind, canonical, rawID); err != nil {
		t.Fatalf("seed pre-0018 %s receipt: %v", kind, err)
	}
}

func settlePre0018GenerationUnfencedOperation(t *testing.T, repository *Repository, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, `UPDATE node_operations
		SET state='executing',attempt=attempt+1,lease_owner='legacy-settlement',lease_expires_at=clock_timestamp()+interval '1 minute'
		WHERE account_id=$1 AND id=$2 AND state='pending'`, liveAccount.String(), id); err != nil {
		t.Fatalf("claim legacy receipt %q: %v", id, err)
	}
	if _, err := repository.pool.Exec(ctx, `UPDATE node_operations
		SET state='conflicted',result=decode('01','hex'),lease_owner=NULL,lease_expires_at=NULL
		WHERE account_id=$1 AND id=$2 AND state='executing'`, liveAccount.String(), id); err != nil {
		t.Fatalf("settle legacy receipt %q: %v", id, err)
	}
}

func TestLiveSingletonEpochAndRawIdentifierIsolation(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureAccount(ctx, mustAccountID("00000000-0000-0000-0000-000000000002")); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("second account = %v, want ErrConflict", err)
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "raw-message-1", "thread-1", "same-raw", "first", 0)); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 2); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); !errors.Is(err, mail.ErrStaleEpoch) {
		t.Fatalf("provider epoch rollback = %v, want ErrStaleEpoch", err)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "stale", "thread-stale", "stale", "stale", 0)); !errors.Is(err, mail.ErrStaleEpoch) {
		t.Fatalf("stale epoch delta = %v, want ErrStaleEpoch", err)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 2, "raw-message-2", "thread-2", "same-raw", "second", 0)); err != nil {
		t.Fatalf("same raw identifier in new epoch = %v", err)
	}
	var active uint64
	if err := repository.pool.QueryRow(ctx, "SELECT epoch FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='inbox' AND active", liveAccount.String(), logical.Bytes()).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 2 {
		t.Fatalf("active epoch = %d, want 2", active)
	}
	var memberships int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_memberships WHERE account_id=$1 AND raw_id='same-raw'", liveAccount.String()).Scan(&memberships); err != nil {
		t.Fatal(err)
	}
	if memberships != 2 {
		t.Fatalf("same raw ID memberships = %d, want 2 isolated epochs", memberships)
	}
}

func TestLiveLoadMailboxAssignmentsProjectsGenericProvider(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	config := provider.SessionConfig{
		Account: liveAccount, Logical: logical, Provider: provider.ProviderGeneric,
		IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
		Generic: &provider.GenericProfile{
			Authentication:   provider.AuthenticationAppPassword,
			IMAP:             provider.Endpoint{Host: "imap.example.test", Port: 993, Security: provider.TransportImplicitTLS},
			SMTP:             provider.Endpoint{Host: "smtp.example.test", Port: 587, Security: provider.TransportSTARTTLS},
			SentPolicy:       provider.SentDisabled,
			ProviderIdentity: "sender@example.test",
		},
	}
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, logical, "INBOX", 1, config); err != nil {
		t.Fatal(err)
	}
	assignments, err := repository.LoadMailboxAssignments(ctx, liveAccount)
	if err != nil || len(assignments) != 1 {
		t.Fatalf("generic assignments = %#v, %v", assignments, err)
	}
	assignment := assignments[0]
	if assignment.ProviderKind != provider.ProviderGeneric || assignment.ProviderIdentity != config.Generic.ProviderIdentity || assignment.DisplayName != "Inbox" || assignment.Role != provider.SpecialUseInbox || assignment.MailboxHandle == "INBOX" || len(assignment.MailboxHandle) != 43 {
		t.Fatalf("generic assignment projection = %#v", assignment)
	}
}

func TestLiveProviderDeltaAndClientWatermarkCASAreAtomic(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, messageID := range []string{"concurrent-a", "concurrent-b"} {
		messageID := messageID
		go func() {
			<-start
			results <- repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, messageID, "thread-"+messageID, messageID, messageID, 0))
		}()
	}
	close(start)
	var success, conflicts int
	for range 2 {
		err := <-results
		if err == nil {
			success++
		} else if errors.Is(err, mail.ErrRevisionMismatch) {
			conflicts++
		} else {
			t.Fatalf("concurrent CommitProviderDelta() = %v", err)
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("concurrent commits success/conflicts = %d/%d, want 1/1", success, conflicts)
	}
	client := mail.ClientID("client-1")
	if err := repository.CompareAndSetClient(ctx, liveAccount, client, 5, 6); !errors.Is(err, mail.ErrRevisionMismatch) {
		t.Fatalf("client creation with non-create precondition = %v, want ErrRevisionMismatch", err)
	}
	if err := repository.CompareAndSetClient(ctx, liveAccount, client, 0, 1); err != nil {
		t.Fatal(err)
	}
	provider := mail.ProviderMailbox{ID: "inbox", Epoch: 1}
	if err := repository.CompareAndSetWatermark(ctx, liveAccount, client, logical, provider, 9, 10); !errors.Is(err, mail.ErrRevisionMismatch) {
		t.Fatalf("watermark creation with non-create precondition = %v, want ErrRevisionMismatch", err)
	}
	if err := repository.CompareAndSetWatermark(ctx, liveAccount, client, logical, provider, 0, 1); err != nil {
		t.Fatal(err)
	}
	start = make(chan struct{})
	results = make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			results <- repository.CompareAndSetClient(ctx, liveAccount, client, 1, 2)
		}()
	}
	close(start)
	success, conflicts = 0, 0
	for range 2 {
		err := <-results
		if err == nil {
			success++
		} else if errors.Is(err, mail.ErrRevisionMismatch) {
			conflicts++
		} else {
			t.Fatalf("concurrent client CAS = %v", err)
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("concurrent client CAS success/conflicts = %d/%d, want 1/1", success, conflicts)
	}
}

// This catches a restart/reconciliation bug where a checkpoint is committed
// separately from the exact known provider membership that produced it.  The
// Task 5 worker must reload both from one Task 2 projection transaction.
func TestLiveProviderSyncStateCommitsCheckpointAndKnownRawIDsAtomically(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	initial, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil {
		t.Fatalf("LoadProviderSyncState() before a page = %v", err)
	}
	if initial.Provider != (mail.ProviderMailbox{ID: "inbox", Epoch: 1}) || initial.Cursor != "" || initial.Revision != 0 || initial.BaselineComplete {
		t.Fatalf("initial sync state = %#v, want empty active checkpoint", initial)
	}

	first := testDelta(logical, 1, "sync-message-1", "sync-thread-1", "1", "first", 0)
	first.BaselineComplete = true
	first.Messages = append(first.Messages, mail.Message{ID: "sync-message-2", ThreadID: "sync-thread-2", Sender: "sender@example.test", Subject: "second", Body: "second", ReceivedAt: time.Now().UTC()})
	first.Memberships = append(first.Memberships, mail.Membership{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "2", MessageID: "sync-message-2"})
	if err := repository.CommitProviderDelta(ctx, liveAccount, first); err != nil {
		t.Fatalf("CommitProviderDelta(first page) = %v", err)
	}
	committed, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil {
		t.Fatalf("LoadProviderSyncState() after a page = %v", err)
	}
	known, err := repository.LoadKnownRawIDs(ctx, liveAccount, logical, committed.Provider, 1<<21)
	if err != nil {
		t.Fatalf("LoadKnownRawIDs() after a page = %v", err)
	}
	if committed.Cursor != "cursor-1" || committed.Revision != 1 || !committed.BaselineComplete || !reflect.DeepEqual(known, []string{"1", "2"}) {
		t.Fatalf("committed sync state = %#v, want one cursor/revision/membership snapshot", committed)
	}

	removal := mail.ProviderDelta{
		LogicalMailbox:   logical,
		Provider:         mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedCursor:   "cursor-1",
		ExpectedRevision: 1,
		Cursor:           "cursor-2",
		Revision:         2,
		BaselineComplete: false,
		MembershipRemovals: []mail.MembershipRemoval{{
			LogicalMailbox: logical,
			Provider:       mail.ProviderMailbox{ID: "inbox", Epoch: 1},
			RawID:          "1",
		}},
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, removal); err != nil {
		t.Fatalf("CommitProviderDelta(removal page) = %v", err)
	}
	afterRemoval, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil {
		t.Fatalf("LoadProviderSyncState() after removal = %v", err)
	}
	known, err = repository.LoadKnownRawIDs(ctx, liveAccount, logical, afterRemoval.Provider, 1<<21)
	if err != nil {
		t.Fatalf("LoadKnownRawIDs() after removal = %v", err)
	}
	if afterRemoval.Cursor != "cursor-2" || afterRemoval.Revision != 2 || !afterRemoval.BaselineComplete || !reflect.DeepEqual(known, []string{"2"}) {
		t.Fatalf("removal sync state = %#v, want cursor and exact known IDs from one commit", afterRemoval)
	}
}

// Retry state is part of the same durable checkpoint as cursor/revision. This
// production-adapter proof exercises the exact CAS shape that a restarted
// worker uses: stale callers cannot overwrite a newer schedule, and a later
// successful projection clears retry/blocked state atomically.
func TestLiveProviderFailureCheckpointSurvivesRestartAndSuccessClearsIt(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	initial, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil {
		t.Fatal(err)
	}
	retryAt := time.Date(2026, 8, 12, 13, 0, 0, 0, time.UTC)
	if err := repository.RecordProviderFailure(ctx, liveAccount, logical, initial, 1, &retryAt, ""); err != nil {
		t.Fatalf("RecordProviderFailure(retry) = %v", err)
	}
	persisted, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil {
		t.Fatal(err)
	}
	if persisted.FailureCount != 1 || persisted.NextAttemptAt == nil || !persisted.NextAttemptAt.Equal(retryAt) || persisted.BlockedErrorTag != "" {
		t.Fatalf("persisted retry checkpoint = %#v", persisted)
	}
	if err := repository.RecordProviderFailure(ctx, liveAccount, logical, initial, 2, nil, "authentication"); !errors.Is(err, mail.ErrRevisionMismatch) {
		t.Fatalf("stale RecordProviderFailure() = %v, want ErrRevisionMismatch", err)
	}
	success := testDelta(logical, 1, "retry-success", "retry-thread", "retry-raw", "retry success", 0)
	success.BaselineComplete = true
	success.ObservedUIDValidity = 17
	if err := repository.CommitProviderDelta(ctx, liveAccount, success); err != nil {
		t.Fatalf("CommitProviderDelta(success) = %v", err)
	}
	cleared, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil {
		t.Fatal(err)
	}
	if cleared.FailureCount != 0 || cleared.NextAttemptAt != nil || cleared.BlockedErrorTag != "" || cleared.Cursor != success.Cursor || cleared.Revision != success.Revision {
		t.Fatalf("successful checkpoint did not atomically clear retry state: %#v", cleared)
	}
	if err := repository.RecordProviderFailure(ctx, liveAccount, logical, cleared, 1, nil, "authentication"); err != nil {
		t.Fatalf("RecordProviderFailure(blocked) = %v", err)
	}
	blocked, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil {
		t.Fatal(err)
	}
	if blocked.FailureCount != 1 || blocked.NextAttemptAt != nil || blocked.BlockedErrorTag != "authentication" {
		t.Fatalf("blocked checkpoint = %#v", blocked)
	}
}

// A changed UIDVALIDITY starts a new node epoch; it must not manufacture a
// provider-wide content deletion merely because the old mailbox memberships
// are retired. The successor is baseline-pending and carries no old cursor.
func TestLiveProviderEpochResetCreatesSilentSuccessorWithoutTombstone(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	first := testDelta(logical, 1, "epoch-message", "epoch-thread", "7", "before reset", 0)
	first.BaselineComplete = true
	first.ObservedUIDValidity = 17
	if err := repository.CommitProviderDelta(ctx, liveAccount, first); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil {
		t.Fatal(err)
	}
	successor, err := repository.ResetProviderMailbox(ctx, liveAccount, logical, checkpoint, 23)
	if err != nil {
		t.Fatalf("ResetProviderMailbox() = %v", err)
	}
	if successor.Provider != (mail.ProviderMailbox{ID: "inbox", Epoch: 2}) || successor.Cursor != "" || successor.Revision != 0 || successor.BaselineComplete || successor.ObservedUIDValidity != 23 {
		t.Fatalf("epoch successor = %#v, want fresh baseline-pending epoch two", successor)
	}
	if got, err := repository.Search(ctx, liveAccount, "before", 10); err != nil || len(got) != 0 {
		t.Fatalf("retired epoch search = %#v, %v; want no active membership result", got, err)
	}
	var messages int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_messages WHERE account_id=$1 AND id='epoch-message'", liveAccount.String()).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if messages != 1 {
		t.Fatalf("epoch reset retained %d canonical message rows, want 1", messages)
	}
	var tombstones int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_tombstones WHERE account_id=$1 AND message_id='epoch-message'", liveAccount.String()).Scan(&tombstones); err != nil {
		t.Fatal(err)
	}
	if tombstones != 0 {
		t.Fatalf("epoch reset created %d content tombstones", tombstones)
	}
	publication, err := repository.LoadCommittedProjection(ctx, liveAccount, 2)
	if err != nil {
		t.Fatalf("LoadCommittedProjection(epoch reset) = %v", err)
	}
	if len(publication.Changes) != 1 || publication.Changes[0].Kind != mail.ProjectionEpochReset || publication.Changes[0].Provider != successor.Provider {
		t.Fatalf("epoch reset publication = %#v, want one successor reset change", publication)
	}
	var searchRevision uint64
	if err := repository.pool.QueryRow(ctx, "SELECT revision FROM node_search_revisions WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&searchRevision); err != nil {
		t.Fatal(err)
	}
	if searchRevision != 2 {
		t.Fatalf("epoch reset search revision = %d, want 2", searchRevision)
	}
	if _, err := repository.ResetProviderMailbox(ctx, liveAccount, logical, checkpoint, 29); !errors.Is(err, mail.ErrRevisionMismatch) {
		t.Fatalf("stale epoch reset = %v, want ErrRevisionMismatch", err)
	}
}

// The search service asks PostgreSQL for one extra row and carries this exact
// total-order tuple in its authenticated cursor. This live proof guards
// against replacing keyset paging with OFFSET, which would drift as sync
// commits new mail between requests.
func TestLiveSearchPageUsesFTSKeysetWithoutOffset(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	for index, item := range []struct {
		id string
		at time.Time
	}{
		{id: "keyset-first", at: base.Add(3 * time.Minute)},
		{id: "keyset-second", at: base.Add(2 * time.Minute)},
		{id: "keyset-third", at: base.Add(time.Minute)},
	} {
		delta := testDelta(logical, 1, item.id, "thread-"+item.id, "raw-"+item.id, "needle", uint64(index))
		delta.Messages[0].ReceivedAt = item.at
		if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
			t.Fatalf("CommitProviderDelta(%s) = %v", item.id, err)
		}
	}
	first, err := repository.SearchPage(ctx, liveAccount, true, nil, "needle", nil, 2)
	if err != nil {
		t.Fatalf("SearchPage(first) = %v", err)
	}
	if len(first.Results) != 2 || first.Results[0].MessageID != "keyset-first" || first.Results[1].MessageID != "keyset-second" || len(first.ScopeRevisions) != 1 || first.ScopeRevisions[0].Revision != 3 {
		t.Fatalf("first SearchPage = %#v, want two newest results and committed scope revision", first)
	}
	boundary := mail.SearchBoundary{Rank: first.Results[1].Rank, ReceivedAt: first.Results[1].ReceivedAt, MessageID: first.Results[1].MessageID,
		BestRank: first.Results[1].BestRank, NewestAt: first.Results[1].NewestAt}
	second, err := repository.SearchPage(ctx, liveAccount, true, nil, "needle", &boundary, 2)
	if err != nil {
		t.Fatalf("SearchPage(after keyset boundary) = %v", err)
	}
	if len(second.Results) != 1 || second.Results[0].MessageID != "keyset-third" {
		t.Fatalf("second SearchPage = %#v, want only nonoverlapping tail", second)
	}
	if strings.Contains(strings.ToUpper(searchPageRankedSQL(compiledNodeSearch{predicate: "TRUE", tier: "0"})), "OFFSET") {
		t.Fatal("search SQL contains OFFSET; authenticated paging must remain keyset-only")
	}
}

// This migration proof covers the durable ambiguity boundary rather than a
// fake journal: a crash before provider_started_at is reclaimable; one after
// that evidence becomes reconciling and cannot reissue a provider command.
func TestLiveDurableOperationJournalFencesProviderRestartAndTerminalReplay(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	canonical := []byte("live-durable-operation-canonical")
	entry := mail.OperationJournal{
		ID:             "durable-operation",
		Digest:         mail.Digest(canonical),
		LogicalMailbox: logical,
		AuthorityEpoch: 1,
		Kind:           "set_flags",
		RecoveryEvidence: mail.RecoveryEvidence{
			Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42",
		},
		Canonical: canonical,
	}
	first, err := repository.RecordDurableOperation(ctx, liveAccount, entry)
	if err != nil || first.State != mail.OperationPending {
		t.Fatalf("RecordDurableOperation() = %#v, %v; want pending", first, err)
	}
	if replay, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil || replay.State != mail.OperationPending || string(replay.Canonical) != string(canonical) {
		t.Fatalf("exact RecordDurableOperation replay = %#v, %v", replay, err)
	}
	conflict := entry
	conflict.Canonical = []byte("different-canonical")
	conflict.Digest = mail.Digest(conflict.Canonical)
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, conflict); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("different digest replay = %v, want ErrConflict", err)
	}
	// available_at is database-owned clock time; start just after the local
	// observation so the proof does not depend on sub-millisecond ordering.
	now := time.Now().UTC().Add(time.Second)
	claim, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "process-one", now, now.Add(time.Minute))
	if err != nil || !acquired || claim.State != mail.OperationExecuting || claim.ProviderStartedAt != nil {
		t.Fatalf("ClaimMailboxOperation() = %#v, acquired=%t, %v; want pre-side-effect executing", claim, acquired, err)
	}
	// The next owner may safely reclaim before the provider-started boundary.
	claim, acquired, err = repository.ClaimMailboxOperation(ctx, liveAccount, logical, "process-two", now.Add(2*time.Minute), now.Add(3*time.Minute))
	if err != nil || !acquired || claim.LeaseOwner != "process-two" || claim.Attempt != 2 {
		t.Fatalf("pre-side-effect reclaim = %#v, acquired=%t, %v", claim, acquired, err)
	}
	if _, err := repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, "process-two", now.Add(2*time.Minute)); err != nil {
		t.Fatalf("MarkOperationProviderStarted() = %v", err)
	}
	// A restarted process does not wait for a still-live lease after the
	// provider-started boundary: it must become reconciling immediately and
	// never reinterpret an uncertain effect as retryable work.
	claim, acquired, err = repository.ClaimMailboxOperation(ctx, liveAccount, logical, "process-three", now.Add(3*time.Second), now.Add(5*time.Minute))
	if err != nil || acquired || claim.State != mail.OperationReconciling || claim.ProviderStartedAt == nil {
		t.Fatalf("post-side-effect restart claim = %#v, acquired=%t, %v; want reconciling/no replay", claim, acquired, err)
	}
	if _, err := repository.CompleteDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, "process-three", mail.OperationApplied, []byte{1}, "", "not_applicable"); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("reconciling direct completion = %v, want ErrConflict", err)
	}
	// The trigger also rejects attempts to rewrite a Task 5 terminal state.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET state='pending' WHERE account_id=$1 AND id=$2", liveAccount.String(), entry.ID); err == nil {
		t.Fatal("journal trigger accepted reconciling-to-pending regression")
	}
}

// Semantic resolution reads an active writer authority epoch, but a rotation
// can commit before the child receipt is recorded. Admission must re-read that
// locked logical mailbox row so a stale signed operation never crosses the
// durable provider-start boundary after its resolver snapshot was current.
func TestLiveRecordDurableOperationFencesAuthorityEpochRotationAfterResolution(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	canonical := []byte("authority-rotation-after-resolution")
	entry := mail.OperationJournal{
		ID:               "authority-rotation-after-resolution",
		Digest:           mail.Digest(canonical),
		LogicalMailbox:   logical,
		AuthorityEpoch:   1,
		Kind:             provider.OperationSetFlags,
		Canonical:        canonical,
		RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "resolved-before-rotation"},
	}
	// This direct update models the epoch rotation after the resolver's RR
	// snapshot and before RecordDurableOperation acquires its logical lock.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET authority_epoch=2 WHERE account_id=$1 AND id=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); !errors.Is(err, mail.ErrStaleEpoch) {
		t.Fatalf("RecordDurableOperation(stale authority) = %v; want ErrStaleEpoch", err)
	}
	if _, err := repository.ReadDurableOperation(ctx, liveAccount, entry.ID); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("stale authority created child receipt: %v", err)
	}
	entry.AuthorityEpoch = 2
	if stored, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil || stored.State != mail.OperationPending {
		t.Fatalf("RecordDurableOperation(current authority) = %#v, %v; want pending", stored, err)
	}
}

// Writer authority can rotate after child admission. Both the mailbox-head
// claim and the final provider-start marker are fresh admission boundaries:
// neither may turn a receipt authenticated under the old logical epoch into
// provider work.
func TestLiveDurableOperationFencesAuthorityEpochAtClaimAndProviderStart(t *testing.T) {
	entryFor := func(logical identity.LogicalMailboxID, id string) mail.OperationJournal {
		canonical := []byte("authority-rotation-" + id)
		return mail.OperationJournal{
			ID: id, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1,
			Kind: provider.OperationSetFlags, Canonical: canonical,
			RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: id},
		}
	}
	t.Run("record to claim", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		entry := entryFor(logical, "authority-rotation-record-claim")
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
		setLiveLogicalAuthorityEpoch(t, repository, logical, 2)
		now := time.Now().UTC().Add(time.Second)
		if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "stale-claim-owner", now, now.Add(time.Minute)); err != nil || acquired || claimed.State != mail.OperationConflicted || claimed.ProviderStartedAt != nil || claimed.LeaseOwner != "" || claimed.LeaseExpiresAt != nil {
			t.Fatalf("ClaimMailboxOperation(stale authority) = %#v, acquired=%t, %v; want atomically terminal conflicted/no claim", claimed, acquired, err)
		}
	})
	t.Run("claim to provider start", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		entry := entryFor(logical, "authority-rotation-claim-mark")
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Add(time.Second)
		if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "stale-mark-owner", now, now.Add(time.Minute)); err != nil || !acquired || claimed.ID != entry.ID {
			t.Fatalf("ClaimMailboxOperation(current authority) = %#v, acquired=%t, %v", claimed, acquired, err)
		}
		setLiveLogicalAuthorityEpoch(t, repository, logical, 2)
		if marked, err := repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, "stale-mark-owner", now); err != nil || marked.State != mail.OperationConflicted || marked.ProviderStartedAt != nil || marked.LeaseOwner != "" || marked.LeaseExpiresAt != nil {
			t.Fatalf("MarkOperationProviderStarted(stale authority) = %#v, %v; want atomically terminal conflicted without provider start", marked, err)
		}
	})
	t.Run("rotation after provider start remains an observation barrier", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		entry := entryFor(logical, "authority-rotation-after-mark")
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Add(time.Second)
		if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "after-mark-owner", now, now.Add(time.Minute)); err != nil || !acquired || claimed.ID != entry.ID {
			t.Fatalf("ClaimMailboxOperation(current authority) = %#v, acquired=%t, %v", claimed, acquired, err)
		}
		if _, err := repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, "after-mark-owner", now); err != nil {
			t.Fatal(err)
		}
		setLiveLogicalAuthorityEpoch(t, repository, logical, 2)
		if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "after-mark-recovery", now.Add(time.Second), now.Add(2*time.Minute)); err != nil || acquired || claimed.State != mail.OperationReconciling || claimed.ProviderStartedAt == nil || claimed.LeaseOwner != "" || claimed.LeaseExpiresAt != nil {
			t.Fatalf("ClaimMailboxOperation(after provider start rotation) = %#v, acquired=%t, %v; want preserved reconciling observation barrier", claimed, acquired, err)
		}
	})
	t.Run("restart releases stale foreign future lease before provider start", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		entry := entryFor(logical, "authority-rotation-restart-lease")
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Add(time.Second)
		if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "dead-process-owner", now, now.Add(time.Hour)); err != nil || !acquired || claimed.ID != entry.ID {
			t.Fatalf("ClaimMailboxOperation(pre-restart) = %#v, acquired=%t, %v", claimed, acquired, err)
		}
		setLiveLogicalAuthorityEpoch(t, repository, logical, 2)
		if repaired, err := repository.RecoverDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, now.Add(time.Second)); err != nil || repaired.State != mail.OperationConflicted || repaired.ProviderStartedAt != nil || repaired.LeaseOwner != "" || repaired.LeaseExpiresAt != nil {
			t.Fatalf("RecoverDurableOperation(stale future lease) = %#v, %v; want atomic terminal no-effect conflict", repaired, err)
		}
	})
}

// The provider-start stamp is written after the claim and the command-lane
// wait, so the claim-time lease may be almost spent when the provider command
// begins. The same statement extends the lease to cover the whole provider
// call from its start, and restart recovery leaves the row executing until
// that extended lease expires.
func TestLiveMarkProviderStartedExtendsLeaseForTheProviderCall(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	canonical := []byte("provider-call-lease")
	entry := mail.OperationJournal{
		ID: "provider-call-lease", Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: provider.OperationDelete, Canonical: canonical,
		RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"},
	}
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
		t.Fatal(err)
	}
	// PostgreSQL keeps microseconds; the stamp must round-trip exactly.
	claimedAt := time.Now().UTC().Truncate(time.Microsecond).Add(time.Second)
	claimLease := claimedAt.Add(2 * time.Minute)
	if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "lane-waiter", claimedAt, claimLease); err != nil || !acquired || claimed.ID != entry.ID {
		t.Fatalf("ClaimMailboxOperation() = %#v acquired=%t err=%v", claimed, acquired, err)
	}
	// The command lane released after 110 s: 10 s of the claim lease remain.
	startedAt := claimedAt.Add(110 * time.Second)
	marked, err := repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, "lane-waiter", startedAt)
	if err != nil || marked.State != mail.OperationExecuting || marked.ProviderStartedAt == nil || marked.LeaseExpiresAt == nil {
		t.Fatalf("MarkOperationProviderStarted() = %#v, %v", marked, err)
	}
	if want := startedAt.Add(mail.ProviderCallLease); !marked.LeaseExpiresAt.Equal(want) || !marked.ProviderStartedAt.Equal(startedAt) {
		t.Fatalf("lease after provider start = %v started=%v; want lease %v from the stamp %v", marked.LeaseExpiresAt, marked.ProviderStartedAt, want, startedAt)
	}
	if mail.ProviderCallLease < 5*time.Minute {
		t.Fatalf("ProviderCallLease = %v; want at least the 5 min slowest provider call", mail.ProviderCallLease)
	}
	// Past the claim-time lease the SMTP call may still be running.
	if live, err := repository.RecoverDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, claimLease.Add(time.Minute)); err != nil || live.State != mail.OperationExecuting || live.LeaseOwner != "lane-waiter" {
		t.Fatalf("RecoverDurableOperation() past the claim lease = %#v, %v; want untouched executing row", live, err)
	}
	recovered, err := repository.RecoverDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, startedAt.Add(mail.ProviderCallLease))
	if err != nil || recovered.State != mail.OperationReconciling || recovered.LeaseOwner != "" {
		t.Fatalf("RecoverDurableOperation() after the provider call lease = %#v, %v; want reconciliation", recovered, err)
	}
}

// The logical writer epoch and provider mailbox generations fence different
// facts. After semantic resolution, every no-effect admission boundary must
// independently prove that the exact source/target generation remains active;
// a recycled raw UID is never a valid replay route.
func TestLiveDurableOperationFencesProviderEpochAtEveryAdmissionBoundary(t *testing.T) {
	entryFor := func(logical identity.LogicalMailboxID, id string, kind provider.OperationKind, evidence mail.RecoveryEvidence, target mail.ProviderMailbox, child mail.DraftChildEvidence) mail.OperationJournal {
		canonical := []byte("provider-generation-" + id)
		entry := mail.OperationJournal{
			ID: id, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: kind, Canonical: canonical,
			RecoveryEvidence: evidence, MoveDestination: target, DraftChild: child,
		}
		if !child.Empty() {
			signer, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000093")
			if err != nil {
				panic(err)
			}
			trust, err := identity.NewTrustEpoch(1)
			if err != nil {
				panic(err)
			}
			entry.SignerDeviceID, entry.SignerTrustEpoch = signer, trust
		}
		return entry
	}
	t.Run("resolution to record source rollover", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		entry := entryFor(logical, "provider-record-source", provider.OperationSetFlags, mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"}, mail.ProviderMailbox{}, mail.DraftChildEvidence{})
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 2); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); !errors.Is(err, mail.ErrStaleEpoch) {
			t.Fatalf("RecordDurableOperation(stale source generation) = %v; want ErrStaleEpoch", err)
		}
	})
	t.Run("record to claim source rollover", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		entry := entryFor(logical, "provider-claim-source", provider.OperationSetFlags, mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"}, mail.ProviderMailbox{}, mail.DraftChildEvidence{})
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 2); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Add(time.Second)
		if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "provider-source-claim", now, now.Add(time.Minute)); err != nil || acquired || claimed.State != mail.OperationConflicted || claimed.ProviderStartedAt != nil {
			t.Fatalf("ClaimMailboxOperation(stale source generation) = %#v acquired=%t err=%v; want terminal no-effect conflict", claimed, acquired, err)
		}
	})
	t.Run("claim to mark move target rollover", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		for _, mailbox := range []string{"INBOX", "Archive"} {
			if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, mailbox, 1); err != nil {
				t.Fatal(err)
			}
		}
		entry := entryFor(logical, "provider-mark-move-target", provider.OperationMove, mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"}, mail.ProviderMailbox{ID: "Archive", Epoch: 1}, mail.DraftChildEvidence{})
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Add(time.Second)
		if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "provider-target-mark", now, now.Add(time.Minute)); err != nil || !acquired || claimed.ID != entry.ID {
			t.Fatalf("ClaimMailboxOperation() = %#v acquired=%t err=%v", claimed, acquired, err)
		}
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Archive", 2); err != nil {
			t.Fatal(err)
		}
		if marked, err := repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, "provider-target-mark", now); err != nil || marked.State != mail.OperationConflicted || marked.ProviderStartedAt != nil {
			t.Fatalf("MarkOperationProviderStarted(stale move target generation) = %#v, %v; want terminal no-effect conflict", marked, err)
		}
	})
	t.Run("draft append target rollover rejects before record", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "DRAFTS", 1); err != nil {
			t.Fatal(err)
		}
		entry := entryFor(logical, "provider-record-draft-target", provider.OperationAppend, mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<provider-generation-draft@example.test>"}, mail.ProviderMailbox{}, mail.DraftChildEvidence{DraftID: "provider-generation-draft", Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}})
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "DRAFTS", 2); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); !errors.Is(err, mail.ErrStaleEpoch) {
			t.Fatalf("RecordDurableOperation(stale draft append target) = %v; want ErrStaleEpoch", err)
		}
	})
	t.Run("restart releases stale source despite foreign future lease", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		entry := entryFor(logical, "provider-recover-source", provider.OperationDelete, mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"}, mail.ProviderMailbox{}, mail.DraftChildEvidence{})
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Add(time.Second)
		if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "crashed-owner", now, now.Add(time.Hour)); err != nil || !acquired || claimed.ID != entry.ID {
			t.Fatalf("ClaimMailboxOperation() = %#v acquired=%t err=%v", claimed, acquired, err)
		}
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 2); err != nil {
			t.Fatal(err)
		}
		recovered, err := repository.RecoverDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, now.Add(time.Minute))
		if err != nil || recovered.State != mail.OperationConflicted || recovered.ProviderStartedAt != nil || recovered.LeaseOwner != "" || recovered.LeaseExpiresAt != nil {
			t.Fatalf("RecoverDurableOperation(stale source generation) = %#v, %v; want released terminal no-effect conflict", recovered, err)
		}
	})
	t.Run("restart preserves provider-started source rollover as reconciliation", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		entry := entryFor(logical, "provider-recover-started", provider.OperationDelete, mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"}, mail.ProviderMailbox{}, mail.DraftChildEvidence{})
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Add(time.Second)
		if _, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "started-owner", now, now.Add(time.Minute)); err != nil || !acquired {
			t.Fatalf("ClaimMailboxOperation() acquired=%t err=%v", acquired, err)
		}
		if _, err := repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, "started-owner", now); err != nil {
			t.Fatal(err)
		}
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 2); err != nil {
			t.Fatal(err)
		}
		// While the executor's lease is live it may still be inside the
		// provider call, so recovery leaves the row untouched. Provider start
		// extended the lease past the claim-time minute.
		if live, err := repository.RecoverDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, now.Add(2*time.Minute)); err != nil || live.State != mail.OperationExecuting || live.LeaseOwner != "started-owner" {
			t.Fatalf("RecoverDurableOperation(live lease) = %#v, %v; want untouched executing row", live, err)
		}
		recovered, err := repository.RecoverDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, now.Add(mail.ProviderCallLease))
		if err != nil || recovered.State != mail.OperationReconciling || recovered.ProviderStartedAt == nil || recovered.LeaseOwner != "" || recovered.LeaseExpiresAt != nil {
			t.Fatalf("RecoverDurableOperation(provider-started stale source generation) = %#v, %v; want reconciliation barrier", recovered, err)
		}
	})
	t.Run("same key raw UID with new generation conflicts", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		entry := entryFor(logical, "provider-generation-replay", provider.OperationDelete, mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"}, mail.ProviderMailbox{}, mail.DraftChildEvidence{})
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 2); err != nil {
			t.Fatal(err)
		}
		newGeneration := entry
		newGeneration.RecoveryEvidence.ProviderEpoch = 2
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, newGeneration); !errors.Is(err, mail.ErrConflict) {
			t.Fatalf("RecordDurableOperation(same key/raw new generation) = %v; want immutable conflict", err)
		}
	})
}

// A local provider-generation rollover proves that a prepared replacement or
// delete has not reached provider I/O, but it also proves that the retained
// old ref is no longer safe to expose as an appended draft. The atomic child
// rejection must retain it only as recovery evidence and leave generic
// observation to rebind (or discard) it under the current Drafts generation.
func TestLiveProviderEpochConflictReleasesPreparedDraftWithoutInvalidAppendedRef(t *testing.T) {
	now := time.Date(2026, 8, 21, 21, 0, 0, 0, time.UTC)
	for _, boundary := range []string{"claim", "mark"} {
		for _, action := range []mail.DraftMutationAction{mail.DraftMutationSave, mail.DraftMutationDelete} {
			name := boundary + "-" + string(action)
			t.Run(name, func(t *testing.T) {
				repository, logical := liveRepository(t)
				ctx := context.Background()
				if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "DRAFTS", 1); err != nil {
					t.Fatal(err)
				}
				setLiveLogicalAuthorityEpoch(t, repository, logical, 7)
				signer, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000094")
				if err != nil {
					t.Fatal(err)
				}
				trust, err := identity.NewTrustEpoch(7)
				if err != nil {
					t.Fatal(err)
				}
				id := mail.DraftID("provider-generation-" + name)
				rfc := []byte("Message-ID: <" + string(id) + "@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nexact")
				digest := mail.Digest(rfc)
				old := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "42"}
				base := mail.Draft{ID: id, Revision: 1, UpdatedAt: now, LogicalMailbox: logical, From: []mail.Address{{Mailbox: "sender@example.test"}}, To: []mail.Address{{Mailbox: "recipient@example.test"}}, RFCMessageID: "<" + string(id) + "@example.test>", RFC5322: rfc, ContentDigest: digest[:], ProviderRef: &old, SyncState: mail.DraftAppended}
				if err := repository.SaveDraft(ctx, liveAccount, base, 0); err != nil {
					t.Fatal(err)
				}
				prepared := base.Clone()
				prepared.Revision = 2
				prepared.UpdatedAt = now.Add(time.Second)
				var kind provider.OperationKind
				var evidence mail.RecoveryEvidence
				var child mail.DraftChildEvidence
				switch action {
				case mail.DraftMutationSave:
					prepared.ProviderRef = nil
					prepared.PreviousProviderRef = &old
					prepared.SyncState = mail.DraftAppendPending
					kind = provider.OperationAppend
					evidence = mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: prepared.RFCMessageID}
					child = mail.DraftChildEvidence{DraftID: id, Action: action, ExpectedRevision: 1, AppendDestination: old.Mailbox}
				case mail.DraftMutationDelete:
					prepared.SyncState = mail.DraftDeletePending
					deletedAt := prepared.UpdatedAt
					prepared.DeletedAt = &deletedAt
					kind = provider.OperationDelete
					evidence = mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: old.Mailbox.ID, ProviderEpoch: old.Mailbox.Epoch, RawID: old.RawID}
					child = mail.DraftChildEvidence{DraftID: id, Action: action, ExpectedRevision: 1}
				}
				if err := repository.SaveDraft(ctx, liveAccount, prepared, base.Revision); err != nil {
					t.Fatal(err)
				}
				canonical := []byte("provider-generation-conflict-" + name)
				entry := mail.OperationJournal{ID: "provider-generation-conflict-" + name, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 7, Kind: kind, Canonical: canonical, RecoveryEvidence: evidence, SignerDeviceID: signer, SignerTrustEpoch: trust, DraftChild: child}
				if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
					t.Fatal(err)
				}
				if boundary == "mark" {
					if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "provider-generation-owner", now.Add(2*time.Second), now.Add(time.Minute)); err != nil || !acquired || claimed.ID != entry.ID {
						t.Fatalf("ClaimMailboxOperation() = %#v acquired=%t err=%v", claimed, acquired, err)
					}
				}
				if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "DRAFTS", 2); err != nil {
					t.Fatal(err)
				}
				var terminal mail.OperationJournal
				if boundary == "claim" {
					var acquired bool
					terminal, acquired, err = repository.ClaimMailboxOperation(ctx, liveAccount, logical, "provider-generation-owner", now.Add(3*time.Second), now.Add(time.Minute))
					if err != nil || acquired {
						t.Fatalf("ClaimMailboxOperation(stale provider epoch) = %#v acquired=%t err=%v", terminal, acquired, err)
					}
				} else {
					terminal, err = repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, "provider-generation-owner", now.Add(3*time.Second))
					if err != nil {
						t.Fatalf("MarkOperationProviderStarted(stale provider epoch) = %v", err)
					}
				}
				outcome, err := provider.DecodeOperationOutcomeV1(terminal.Result)
				if err != nil || terminal.State != mail.OperationConflicted || outcome.Code != provider.CodeProviderEpochChanged || terminal.ProviderStartedAt != nil || terminal.LeaseOwner != "" || terminal.LeaseExpiresAt != nil {
					t.Fatalf("provider generation terminal child = %#v / %#v / %v; want no-effect provider-generation conflict", terminal, outcome, err)
				}
				stored, err := repository.ReadDraft(ctx, liveAccount, id)
				if err != nil || stored.Revision != 3 || stored.SyncState != mail.DraftReconciling || stored.ProviderRef != nil || stored.PreviousProviderRef == nil || *stored.PreviousProviderRef != old || stored.DeletedAt != nil {
					t.Fatalf("provider generation draft release = %#v, %v; want reconciling previous ref only", stored, err)
				}
			})
		}
	}
}

// Every deterministic pre-provider conflict owns the child terminalization,
// including its staged draft reversal. This exercises the PostgreSQL
// mailbox->child transaction rather than the mutation package's in-memory
// journal fake.
func TestLiveRejectUnstartedOperationFinalizesDraftOwnership(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "DRAFTS-REJECT", 1); err != nil {
		t.Fatal(err)
	}
	setLiveLogicalAuthorityEpoch(t, repository, logical, 7)
	signer, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000081")
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrustEpoch(7)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 21, 16, 30, 0, 0, time.UTC)
	draftFor := func(id string, revision uint64) mail.Draft {
		t.Helper()
		rfc := []byte("Message-ID: <" + id + "@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nexact " + id)
		digest := mail.Digest(rfc)
		return mail.Draft{ID: mail.DraftID(id), Revision: revision, Subject: "exact", Body: "exact", UpdatedAt: now, LogicalMailbox: logical, From: []mail.Address{{Mailbox: "sender@example.test"}}, To: []mail.Address{{Mailbox: "recipient@example.test"}}, RFCMessageID: "<" + id + "@example.test>", RFC5322: rfc, ContentDigest: digest[:], SyncState: mail.DraftLocal}
	}
	record := func(id string, kind provider.OperationKind, evidence mail.RecoveryEvidence, child mail.DraftChildEvidence) mail.OperationJournal {
		t.Helper()
		canonical := []byte("reject-unstarted-" + id)
		entry := mail.OperationJournal{ID: id, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 7, Kind: kind, Canonical: canonical, RecoveryEvidence: evidence, SignerDeviceID: signer, SignerTrustEpoch: trust, DraftChild: child}
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatalf("RecordDurableOperation(%s) = %v", id, err)
		}
		return entry
	}
	foreign := record("reject-unstarted-live-foreign", provider.OperationSetFlags, mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "DRAFTS-REJECT", ProviderEpoch: 1, RawID: "900"}, mail.DraftChildEvidence{})
	if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "other-live-owner", now, now.Add(time.Hour)); err != nil || !acquired || claimed.ID != foreign.ID {
		t.Fatalf("ClaimMailboxOperation(live foreign) = %#v acquired=%t err=%v", claimed, acquired, err)
	}
	if _, err := repository.RejectUnstartedOperation(ctx, liveAccount, foreign, "reject-unstarted-owner", now.Add(time.Second)); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("RejectUnstartedOperation(live foreign lease) = %v; want ErrConflict", err)
	}
	if stored, err := repository.ReadDurableOperation(ctx, liveAccount, foreign.ID); err != nil || stored.State != mail.OperationExecuting || stored.LeaseOwner != "other-live-owner" || stored.ProviderStartedAt != nil {
		t.Fatalf("live foreign child after reject attempt = %#v, %v; want unchanged execution barrier", stored, err)
	}
	for _, test := range []struct {
		name      string
		kind      provider.OperationKind
		prepare   func(mail.Draft) mail.Draft
		child     func(mail.Draft) mail.DraftChildEvidence
		evidence  func(mail.Draft) mail.RecoveryEvidence
		wantState mail.DraftSyncState
		wantOld   bool
	}{
		{
			name: "save", kind: provider.OperationAppend,
			prepare: func(draft mail.Draft) mail.Draft { draft.SyncState = mail.DraftAppendPending; return draft },
			child: func(draft mail.Draft) mail.DraftChildEvidence {
				return mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mail.ProviderMailbox{ID: "DRAFTS-REJECT", Epoch: 1}}
			},
			evidence: func(draft mail.Draft) mail.RecoveryEvidence {
				return mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: draft.RFCMessageID}
			}, wantState: mail.DraftLocal,
		},
		{
			name: "replacement save", kind: provider.OperationAppend,
			prepare: func(draft mail.Draft) mail.Draft {
				old := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS-REJECT", Epoch: 1}, RawID: "901"}
				draft.Revision = 2
				draft.ProviderRef = nil
				draft.PreviousProviderRef = &old
				draft.SyncState = mail.DraftAppendPending
				return draft
			},
			child: func(draft mail.Draft) mail.DraftChildEvidence {
				return mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationSave, ExpectedRevision: 1, AppendDestination: mail.ProviderMailbox{ID: "DRAFTS-REJECT", Epoch: 1}}
			},
			evidence: func(draft mail.Draft) mail.RecoveryEvidence {
				return mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: draft.RFCMessageID}
			}, wantState: mail.DraftAppended, wantOld: true,
		},
		{
			name: "delete", kind: provider.OperationDelete,
			prepare: func(draft mail.Draft) mail.Draft {
				ref := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS-REJECT", Epoch: 1}, RawID: "902"}
				draft.Revision = 2
				draft.ProviderRef, draft.SyncState = &ref, mail.DraftDeletePending
				deleted := now
				draft.DeletedAt = &deleted
				return draft
			},
			child: func(draft mail.Draft) mail.DraftChildEvidence {
				return mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationDelete, ExpectedRevision: 1}
			},
			evidence: func(mail.Draft) mail.RecoveryEvidence {
				return mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "DRAFTS-REJECT", ProviderEpoch: 1, RawID: "902"}
			}, wantState: mail.DraftAppended,
		},
		{
			name: "send", kind: provider.OperationSubmit,
			prepare: func(draft mail.Draft) mail.Draft {
				ref := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS-REJECT", Epoch: 1}, RawID: "903"}
				draft.Revision = 2
				draft.ProviderRef, draft.SyncState = &ref, mail.DraftSendPending
				return draft
			},
			child: func(draft mail.Draft) mail.DraftChildEvidence {
				return mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationSend, ExpectedRevision: 1}
			},
			evidence: func(draft mail.Draft) mail.RecoveryEvidence {
				return mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: draft.RFCMessageID}
			}, wantState: mail.DraftAppended,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			draft := test.prepare(draftFor("reject-unstarted-"+strings.ReplaceAll(test.name, " ", "-"), 1))
			if test.child(draft).ExpectedRevision == 0 {
				if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
					t.Fatalf("SaveDraft(%s prepared) = %v", test.name, err)
				}
			} else {
				base := draft.Clone()
				base.Revision, base.SyncState, base.DeletedAt = 1, mail.DraftAppended, nil
				if base.PreviousProviderRef != nil {
					base.ProviderRef, base.PreviousProviderRef = base.PreviousProviderRef, nil
				}
				if err := repository.SaveDraft(ctx, liveAccount, base, 0); err != nil {
					t.Fatalf("SaveDraft(%s base) = %v", test.name, err)
				}
				if err := repository.SaveDraft(ctx, liveAccount, draft, 1); err != nil {
					t.Fatalf("SaveDraft(%s prepared) = %v", test.name, err)
				}
			}
			entry := record("reject-unstarted-child-"+strings.ReplaceAll(test.name, " ", "-"), test.kind, test.evidence(draft), test.child(draft))
			terminal, err := repository.RejectUnstartedOperation(ctx, liveAccount, entry, "reject-unstarted-owner", now.Add(time.Second))
			if err != nil || terminal.State != mail.OperationConflicted || terminal.ProviderStartedAt != nil || terminal.LeaseOwner != "" || terminal.LeaseExpiresAt != nil {
				t.Fatalf("RejectUnstartedOperation(%s) = %#v, %v; want terminal no-effect conflict", test.name, terminal, err)
			}
			stored, err := repository.ReadDraft(ctx, liveAccount, draft.ID)
			if err != nil || stored.SyncState != test.wantState || stored.Revision != entry.DraftChild.ExpectedRevision+2 || stored.DeletedAt != nil {
				t.Fatalf("RejectUnstartedOperation(%s) draft = %#v, %v; want %q finalized", test.name, stored, err, test.wantState)
			}
			if test.wantOld && (stored.ProviderRef == nil || stored.ProviderRef.RawID != "901" || stored.PreviousProviderRef != nil) {
				t.Fatalf("replacement save did not restore old provider ref: %#v", stored)
			}
		})
	}
}

// A nonempty draft child is a signed ownership receipt, not a generic draft
// lifecycle hint. Direct SQL must enforce the same signer pair as the Go
// model while leaving legacy, non-draft operations on their nullable shape.
func TestLiveDraftChildShapeRequiresSignerCoordinates(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	for _, test := range []struct {
		name        string
		kind        provider.OperationKind
		evidence    mail.RecoveryEvidence
		action      mail.DraftMutationAction
		expected    uint64
		appendID    any
		appendEpoch any
	}{
		{
			name: "save", kind: provider.OperationAppend,
			evidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<unsigned-save@example.test>"},
			action:   mail.DraftMutationSave, expected: 0, appendID: "DRAFTS", appendEpoch: uint64(1),
		},
		{
			name: "delete", kind: provider.OperationDelete,
			evidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "DRAFTS", ProviderEpoch: 1, RawID: "1"},
			action:   mail.DraftMutationDelete, expected: 1,
		},
		{
			name: "send", kind: provider.OperationSubmit,
			evidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<unsigned-send@example.test>"},
			action:   mail.DraftMutationSend, expected: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			evidence, err := mail.EncodeRecoveryEvidence(test.evidence)
			if err != nil {
				t.Fatal(err)
			}
			_, err = repository.pool.Exec(ctx, `INSERT INTO node_operations(
				account_id,id,digest,state,result,reconciled,logical_mailbox,authority_epoch,operation_kind,canonical_bytes,
				evidence_kind,message_id,provider_mailbox_id,raw_id,draft_id,draft_action,draft_expected_revision,
				draft_append_provider_mailbox_id,draft_append_provider_epoch
			) VALUES($1,$2,$3,'pending','',false,$4,1,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
				liveAccount.String(), "unsigned-draft-child-"+test.name, make([]byte, 32), logical.Bytes(), string(test.kind), []byte("unsigned-draft-child-"+test.name),
				string(evidence.Kind), nullableEvidenceString(evidence.MessageID), nullableEvidenceString(evidence.ProviderMailboxID), nullableEvidenceString(evidence.RawID),
				"unsigned-draft-"+test.name, string(test.action), test.expected, test.appendID, test.appendEpoch)
			if err == nil {
				t.Fatal("unsigned draft child row was accepted")
			}
		})
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_operations(account_id,id,digest,state,result,reconciled) VALUES($1,$2,$3,'pending','',false)", liveAccount.String(), "legacy-null-signer-still-accepted", make([]byte, 32)); err != nil {
		t.Fatalf("legacy non-draft NULL signer row = %v", err)
	}
}

// Delivery-uncertain is terminal to a caller but remains a recovery head until
// authoritative observation reconciles it. Admission must reserve the same
// bounded mailbox budget as ListDurableRecoveryHeadPage, or client sends can
// create an unbounded restart scan despite every row being "terminal".
func TestLiveRecordDurableOperationBoundsUnreconciledDeliveryUncertainRecoveryHeads(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	entry := func(id string) mail.OperationJournal {
		canonical := []byte("uncertain-recovery-" + id)
		return mail.OperationJournal{
			ID:               id,
			Digest:           mail.Digest(canonical),
			LogicalMailbox:   logical,
			AuthorityEpoch:   1,
			Kind:             provider.OperationSetFlags,
			Canonical:        canonical,
			RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: id},
		}
	}
	makeUncertain := func(stored mail.OperationJournal, index int) {
		t.Helper()
		now := time.Now().UTC().Add(time.Minute)
		owner := fmt.Sprintf("uncertain-owner-%03d", index)
		claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, owner, now, now.Add(time.Minute))
		if err != nil || !acquired || claimed.ID != stored.ID {
			t.Fatalf("ClaimMailboxOperation(%d) = %#v acquired=%t err=%v", index, claimed, acquired, err)
		}
		if _, err := repository.MarkOperationProviderStarted(ctx, liveAccount, stored.ID, stored.Digest, owner, now); err != nil {
			t.Fatalf("MarkOperationProviderStarted(%d) = %v", index, err)
		}
		if _, err := repository.CompleteDurableOperation(ctx, liveAccount, stored.ID, stored.Digest, owner, mail.OperationDeliveryUncertain, []byte("uncertain"), "", provider.SentCopyNotApplicable); err != nil {
			t.Fatalf("CompleteDurableOperation(%d -> delivery_uncertain) = %v", index, err)
		}
	}
	for index := 0; index < maxNonterminalMailboxOperations; index++ {
		stored := entry(fmt.Sprintf("unreconciled-%03d", index))
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, stored); err != nil {
			t.Fatalf("RecordDurableOperation(%d) = %v", index, err)
		}
		makeUncertain(stored, index)
	}
	overflow := entry("unreconciled-overflow")
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, overflow); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("257th unreconciled recovery head = %v; want mailbox bound conflict", err)
	}

	resolved := entry("unreconciled-000")
	if _, err := repository.ResolveDurableOperation(ctx, liveAccount, resolved.ID, resolved.Digest, mail.OperationApplied, []byte("resolved"), "", provider.SentCopyNotApplicable); err != nil {
		t.Fatalf("ResolveDurableOperation(delivery_uncertain -> reconciled applied) = %v", err)
	}
	if stored, err := repository.RecordDurableOperation(ctx, liveAccount, overflow); err != nil || stored.State != mail.OperationPending {
		t.Fatalf("record after one reconciled terminal = %#v, %v; want admitted pending receipt", stored, err)
	}
}

// RetrySafe is the sole durable exception to an attempt's ambiguity boundary:
// it clears only the adapter-proven-safe attempt, then a later claim must
// record a fresh provider_started_at before it can complete. This exercises the
// migration trigger and repository transaction, not the in-memory test seam.
func TestLiveRetrySafeCreatesFreshDurableProviderAttempt(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	canonical := []byte("live-retry-safe-fresh-attempt")
	entry := mail.OperationJournal{
		ID:             "retry-safe-fresh-attempt",
		Digest:         mail.Digest(canonical),
		LogicalMailbox: logical,
		AuthorityEpoch: 1,
		Kind:           "set_flags",
		RecoveryEvidence: mail.RecoveryEvidence{
			Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "retry-safe",
		},
		Canonical: canonical,
	}
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
		t.Fatal(err)
	}
	// PostgreSQL keeps microseconds; Linux clocks read nanoseconds.
	firstNow := time.Now().UTC().Add(time.Second).Truncate(time.Microsecond)
	first, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "retry-safe-first", firstNow, firstNow.Add(time.Minute))
	if err != nil || !acquired || first.State != mail.OperationExecuting || first.Attempt != 1 || first.ProviderStartedAt != nil {
		t.Fatalf("first durable claim = %#v, acquired=%t, %v", first, acquired, err)
	}
	if _, err := repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, "retry-safe-first", firstNow); err != nil {
		t.Fatal(err)
	}
	// The migration must retain provider-start evidence unless the transition is
	// exactly executing -> pending with retry_disposition='safe'.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET provider_started_at=NULL WHERE account_id=$1 AND id=$2", liveAccount.String(), entry.ID); err == nil {
		t.Fatal("migration accepted clearing provider start outside RetrySafe transition")
	}
	retryAt := firstNow.Add(4 * time.Second)
	retried, err := repository.RetryDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, "retry-safe-first", firstNow, retryAt)
	if err != nil || retried.State != mail.OperationPending || retried.ProviderStartedAt != nil || !retried.AvailableAt.Equal(retryAt) {
		t.Fatalf("RetryDurableOperation() = %#v, %v; want pending with cleared prior attempt boundary", retried, err)
	}
	second, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "retry-safe-second", retryAt, retryAt.Add(time.Minute))
	if err != nil || !acquired || second.State != mail.OperationExecuting || second.Attempt != 2 || second.ProviderStartedAt != nil || second.LeaseOwner != "retry-safe-second" {
		t.Fatalf("second durable claim = %#v, acquired=%t, %v; want fresh unstarted attempt", second, acquired, err)
	}
	secondStartedAt := retryAt.Add(time.Second)
	started, err := repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, "retry-safe-second", secondStartedAt)
	if err != nil || started.ProviderStartedAt == nil || !started.ProviderStartedAt.Equal(secondStartedAt) {
		t.Fatalf("second MarkOperationProviderStarted() = %#v, %v; want fresh attempt evidence", started, err)
	}
	completed, err := repository.CompleteDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, "retry-safe-second", mail.OperationApplied, []byte{1}, "", "not_applicable")
	if err != nil || completed.State != mail.OperationApplied || completed.Attempt != 2 {
		t.Fatalf("second attempt completion = %#v, %v; want terminal attempt 2", completed, err)
	}
}

func TestLiveSignedOperationSignerCoordinatesAreImmutable(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	setLiveLogicalAuthorityEpoch(t, repository, logical, 7)
	signer, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000071")
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := identity.NewTrustEpoch(7)
	if err != nil {
		t.Fatal(err)
	}
	parent := mail.Operation{ID: "signed-parent-immutable", Digest: mail.Digest([]byte("parent")), SignerDeviceID: signer, SignerTrustEpoch: epoch}
	if _, err := repository.RecordOperation(ctx, liveAccount, parent); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET signer_trust_epoch=8 WHERE account_id=$1 AND id=$2", liveAccount.String(), parent.ID); err == nil {
		t.Fatal("direct parent signer mutation was accepted")
	}
	canonical := []byte("signed-child-immutable")
	child := mail.OperationJournal{ID: "signed-child-immutable", Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 7, Kind: "set_flags", Canonical: canonical, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "child"}, SignerDeviceID: signer, SignerTrustEpoch: epoch}
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, child); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET signer_device_id='00000000-0000-4000-8000-000000000072' WHERE account_id=$1 AND id=$2", liveAccount.String(), child.ID); err == nil {
		t.Fatal("direct child signer mutation was accepted")
	}
	legacy := mail.Operation{ID: "legacy-null-signer", Digest: mail.Digest([]byte("legacy"))}
	if _, err := repository.RecordOperation(ctx, liveAccount, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET signer_device_id=$3,signer_trust_epoch=7 WHERE account_id=$1 AND id=$2", liveAccount.String(), legacy.ID, signer.String()); err == nil {
		t.Fatal("legacy signer coordinates were added by direct update")
	}
}

// The signed draft child joins a prepared draft to one immutable durable
// receipt. This exercises the real transaction ordering: draft final state
// first, child terminal in the same transaction, and no generic operation
// resolver bypass for that child type.
func TestLiveSignedDraftChildFinalizerAndRejectFenceFullIdentity(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "DRAFTS-FINALIZE", 1); err != nil {
		t.Fatal(err)
	}
	setLiveLogicalAuthorityEpoch(t, repository, logical, 7)
	signer, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000073")
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrustEpoch(7)
	if err != nil {
		t.Fatal(err)
	}
	draftFor := func(id string, logicalMailbox identity.LogicalMailboxID, revision uint64) mail.Draft {
		t.Helper()
		rfc := []byte("Message-ID: <" + id + "@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nexact " + id)
		digest := mail.Digest(rfc)
		return mail.Draft{
			ID: mail.DraftID(id), Revision: revision, Subject: "exact", Body: "exact", UpdatedAt: time.Now().UTC(), LogicalMailbox: logicalMailbox,
			From: []mail.Address{{Mailbox: "sender@example.test"}}, To: []mail.Address{{Mailbox: "recipient@example.test"}},
			RFCMessageID: "<" + id + "@example.test>", RFC5322: rfc, ContentDigest: digest[:], SyncState: mail.DraftLocal,
		}
	}
	recordChild := func(id string, kind provider.OperationKind, child mail.DraftChildEvidence, recovery mail.RecoveryEvidence) mail.OperationJournal {
		t.Helper()
		canonical := []byte(id + "-canonical")
		entry := mail.OperationJournal{
			ID: id, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 7, Kind: kind, Canonical: canonical,
			RecoveryEvidence: recovery, SignerDeviceID: signer, SignerTrustEpoch: trust, DraftChild: child,
		}
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatalf("RecordDurableOperation(%s) = %v", id, err)
		}
		return entry
	}
	startChild := func(entry mail.OperationJournal) {
		t.Helper()
		now := time.Now().UTC().Add(time.Second)
		if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, entry.ID+"-owner", now, now.Add(time.Minute)); err != nil || !acquired || claimed.ID != entry.ID {
			t.Fatalf("ClaimMailboxOperation(%s) = %#v acquired=%t err=%v", entry.ID, claimed, acquired, err)
		}
		if _, err := repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, entry.ID+"-owner", now); err != nil {
			t.Fatalf("MarkOperationProviderStarted(%s) = %v", entry.ID, err)
		}
	}
	draft := draftFor("signed-finalize-draft", logical, 1)
	draft.SyncState = mail.DraftAppendPending
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatalf("persist prepared signed draft = %v", err)
	}
	canonical := []byte("signed-finalize-canonical")
	evidence := mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mail.ProviderMailbox{ID: "DRAFTS-FINALIZE", Epoch: 1}}
	entry := mail.OperationJournal{
		ID: "signed-finalize-child", Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 7, Kind: provider.OperationAppend,
		Canonical: canonical, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: draft.RFCMessageID},
		SignerDeviceID: signer, SignerTrustEpoch: trust, DraftChild: evidence,
	}
	if recorded, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil || recorded.DraftChild != evidence || recorded.SignerDeviceID != signer || recorded.SignerTrustEpoch != trust {
		t.Fatalf("RecordDurableOperation(signed draft child) = %#v, %v", recorded, err)
	}
	now := time.Now().UTC().Add(time.Second)
	if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, logical, "draft-finalizer-owner", now, now.Add(time.Minute)); err != nil || !acquired || claimed.ID != entry.ID {
		t.Fatalf("ClaimMailboxOperation(signed draft child) = %#v, acquired=%t, %v", claimed, acquired, err)
	}
	if _, err := repository.MarkOperationProviderStarted(ctx, liveAccount, entry.ID, entry.Digest, "draft-finalizer-owner", now); err != nil {
		t.Fatalf("MarkOperationProviderStarted(signed draft child) = %v", err)
	}
	outcome := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "provider-draft-final", SentCopy: provider.SentCopyNotApplicable}
	result := []byte("exact-finalizer-result")
	final, err := repository.FinalizeDraftChild(ctx, liveAccount, entry, "draft-finalizer-owner", outcome, result, now.Add(time.Second))
	if err != nil || final.State != mail.OperationApplied || final.Reconciled || final.DraftChild != evidence || final.SignerDeviceID != signer || final.SignerTrustEpoch != trust {
		t.Fatalf("FinalizeDraftChild() = %#v, %v; want terminal signed child", final, err)
	}
	stored, err := repository.ReadDraft(ctx, liveAccount, draft.ID)
	if err != nil || stored.Revision != 2 || stored.SyncState != mail.DraftAppended || stored.ProviderRef == nil || stored.ProviderRef.Mailbox != evidence.AppendDestination || stored.ProviderRef.RawID != outcome.DestinationRawID {
		t.Fatalf("FinalizeDraftChild() draft = %#v, %v; want exact appended revision", stored, err)
	}
	if replay, err := repository.FinalizeDraftChild(ctx, liveAccount, entry, "draft-finalizer-owner", outcome, result, now.Add(2*time.Second)); err != nil || replay.State != mail.OperationApplied {
		t.Fatalf("exact FinalizeDraftChild replay = %#v, %v", replay, err)
	}
	if _, err := repository.ResolveDurableOperation(ctx, liveAccount, entry.ID, entry.Digest, mail.OperationApplied, result, "", provider.SentCopyNotApplicable); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("generic ResolveDurableOperation(signed draft child) = %v; want ErrConflict", err)
	}

	rejectCanonical := []byte("signed-reject-canonical")
	reject := entry
	reject.ID, reject.Canonical, reject.Digest = "signed-reject-child", rejectCanonical, mail.Digest(rejectCanonical)
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, reject); err != nil {
		t.Fatalf("RecordDurableOperation(reject child) = %v", err)
	}
	forged := reject
	forged.DraftChild.ExpectedRevision = 1
	if _, err := repository.RejectPreparedDraftChild(ctx, liveAccount, forged, "draft-reject-owner", []byte("conflicted"), now); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("RejectPreparedDraftChild(forged identity) = %v; want ErrConflict", err)
	}
	if rejected, err := repository.RejectPreparedDraftChild(ctx, liveAccount, reject, "draft-reject-owner", []byte("conflicted"), now); err != nil || rejected.State != mail.OperationConflicted || rejected.SignerDeviceID != signer || rejected.SignerTrustEpoch != trust {
		t.Fatalf("RejectPreparedDraftChild(exact identity) = %#v, %v", rejected, err)
	}

	// A replacement save's append is child-owned until the result has installed
	// the new provider ref and transferred the old-ref deletion to the generic
	// draft lifecycle. The active partial index must hide only the prepared
	// window, then release exactly that cleanup head after terminalization.
	transferLogical := logicalMailboxID(t, bytes.Repeat([]byte{0x76}, 32))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, transferLogical, "DRAFTS-FINALIZE", 1); err != nil {
		t.Fatal(err)
	}
	setLiveLogicalAuthorityEpoch(t, repository, transferLogical, 7)
	replacement := draftFor("signed-replacement-draft", transferLogical, 1)
	oldRef := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS-FINALIZE", Epoch: 1}, RawID: "old-replacement-ref"}
	replacement.ProviderRef, replacement.SyncState = &oldRef, mail.DraftAppended
	if err := repository.SaveDraft(ctx, liveAccount, replacement, 0); err != nil {
		t.Fatalf("SaveDraft(replacement base) = %v", err)
	}
	transferEvidence := mail.DraftChildEvidence{DraftID: replacement.ID, Action: mail.DraftMutationSave, ExpectedRevision: 1, AppendDestination: oldRef.Mailbox}
	transferCanonical := []byte("signed-replacement-child-canonical")
	transfer := mail.OperationJournal{ID: "signed-replacement-child", Digest: mail.Digest(transferCanonical), LogicalMailbox: transferLogical, AuthorityEpoch: 7, Kind: provider.OperationAppend, Canonical: transferCanonical, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: replacement.RFCMessageID}, SignerDeviceID: signer, SignerTrustEpoch: trust, DraftChild: transferEvidence}
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, transfer); err != nil {
		t.Fatalf("RecordDurableOperation(replacement child) = %v", err)
	}
	preparedReplacement := replacement
	preparedReplacement.Revision++
	preparedReplacement.UpdatedAt = time.Now().UTC()
	preparedReplacement.ProviderRef = nil
	preparedReplacement.PreviousProviderRef = &oldRef
	preparedReplacement.SyncState = mail.DraftAppendPending
	if err := repository.SaveDraft(ctx, liveAccount, preparedReplacement, replacement.Revision); err != nil {
		t.Fatalf("SaveDraft(replacement append pending) = %v", err)
	}
	if page, err := repository.ListDurableDraftRecoveryHeadPage(ctx, liveAccount, nil, 16); err != nil || len(page.Heads) != 0 {
		t.Fatalf("active replacement child draft recovery page = %#v, %v; want no generic owner", page, err)
	}
	transferNow := time.Now().UTC().Add(time.Second)
	if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, liveAccount, transferLogical, "replacement-owner", transferNow, transferNow.Add(time.Minute)); err != nil || !acquired || claimed.ID != transfer.ID {
		t.Fatalf("ClaimMailboxOperation(replacement child) = %#v acquired=%t err=%v", claimed, acquired, err)
	}
	if _, err := repository.MarkOperationProviderStarted(ctx, liveAccount, transfer.ID, transfer.Digest, "replacement-owner", transferNow); err != nil {
		t.Fatalf("MarkOperationProviderStarted(replacement child) = %v", err)
	}
	if _, err := repository.FinalizeDraftChild(ctx, liveAccount, transfer, "replacement-owner", provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "new-replacement-ref", SentCopy: provider.SentCopyNotApplicable}, []byte("replacement-applied"), transferNow.Add(time.Second)); err != nil {
		t.Fatalf("FinalizeDraftChild(replacement child) = %v", err)
	}
	if page, err := repository.ListDurableDraftRecoveryHeadPage(ctx, liveAccount, nil, 16); err != nil || len(page.Heads) != 1 || page.Heads[0].ID != replacement.ID || page.Heads[0].SyncState != mail.DraftDeletePending || page.Heads[0].PreviousProviderRef == nil || page.Heads[0].PreviousProviderRef.RawID != oldRef.RawID {
		t.Fatalf("terminal replacement generic recovery page = %#v, %v; want released old-ref cleanup", page, err)
	}

	// Delete's definitive outcomes both terminalize the exact child only after
	// the tombstone reaches its correct durable final state.
	for _, test := range []struct {
		name       string
		outcome    provider.OperationOutcome
		wantState  mail.DraftSyncState
		wantDelete bool
	}{
		{"applied", provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, mail.DraftDeleted, true},
		{"rejected", provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied, SentCopy: provider.SentCopyNotApplicable}, mail.DraftAppended, false},
	} {
		t.Run("delete_"+test.name, func(t *testing.T) {
			draft := draftFor("signed-delete-"+test.name, logical, 1)
			ref := mail.DraftProviderReference{Mailbox: oldRef.Mailbox, RawID: "delete-" + test.name}
			draft.ProviderRef, draft.SyncState = &ref, mail.DraftAppended
			if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
				t.Fatal(err)
			}
			evidence := mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationDelete, ExpectedRevision: draft.Revision}
			entry := recordChild("signed-delete-child-"+test.name, provider.OperationDelete, evidence, mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: ref.Mailbox.ID, ProviderEpoch: ref.Mailbox.Epoch, RawID: ref.RawID})
			pending := draft
			pending.Revision++
			pending.UpdatedAt = time.Now().UTC()
			pending.SyncState = mail.DraftDeletePending
			deletedAt := pending.UpdatedAt
			pending.DeletedAt = &deletedAt
			if err := repository.SaveDraft(ctx, liveAccount, pending, draft.Revision); err != nil {
				t.Fatal(err)
			}
			startChild(entry)
			if final, err := repository.FinalizeDraftChild(ctx, liveAccount, entry, entry.ID+"-owner", test.outcome, []byte("delete-"+test.name), time.Now().UTC()); err != nil || final.State != mail.OperationState(test.outcome.State) {
				t.Fatalf("FinalizeDraftChild(delete %s) = %#v, %v", test.name, final, err)
			}
			stored, err := repository.ReadDraft(ctx, liveAccount, draft.ID)
			if err != nil || stored.Revision != 3 || stored.SyncState != test.wantState || (stored.DeletedAt != nil) != test.wantDelete || stored.ProviderRef == nil || *stored.ProviderRef != ref {
				t.Fatalf("delete %s draft = %#v, %v", test.name, stored, err)
			}
		})
	}

	// SMTP uncertainty is terminal for Apply, but an observed Sent result later
	// consumes one more revision before resolving the child. Generic Resolve is
	// forbidden throughout because it cannot make the coupled draft transition.
	send := draftFor("signed-send-uncertain", logical, 1)
	sendRef := mail.DraftProviderReference{Mailbox: oldRef.Mailbox, RawID: "send-uncertain-ref"}
	send.ProviderRef, send.SyncState = &sendRef, mail.DraftAppended
	if err := repository.SaveDraft(ctx, liveAccount, send, 0); err != nil {
		t.Fatal(err)
	}
	sendEvidence := mail.DraftChildEvidence{DraftID: send.ID, Action: mail.DraftMutationSend, ExpectedRevision: send.Revision}
	sendEntry := recordChild("signed-send-uncertain-child", provider.OperationSubmit, sendEvidence, mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: send.RFCMessageID})
	sendPending := send
	sendPending.Revision++
	sendPending.UpdatedAt = time.Now().UTC()
	sendPending.SyncState = mail.DraftSendPending
	if err := repository.SaveDraft(ctx, liveAccount, sendPending, send.Revision); err != nil {
		t.Fatal(err)
	}
	startChild(sendEntry)
	uncertain := provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}
	if final, err := repository.FinalizeDraftChild(ctx, liveAccount, sendEntry, sendEntry.ID+"-owner", uncertain, []byte("send-uncertain"), time.Now().UTC()); err != nil || final.State != mail.OperationDeliveryUncertain || final.Reconciled {
		t.Fatalf("FinalizeDraftChild(send uncertainty) = %#v, %v", final, err)
	}
	if _, err := repository.ResolveDurableOperation(ctx, liveAccount, sendEntry.ID, sendEntry.Digest, mail.OperationApplied, []byte("forged generic resolution"), "", provider.SentCopyObserved); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("ResolveDurableOperation(send draft child) = %v; want ErrConflict", err)
	}
	if stored, err := repository.ReadDraft(ctx, liveAccount, send.ID); err != nil || stored.Revision != 3 || stored.SyncState != mail.DraftSendUncertain || stored.DeletedAt != nil {
		t.Fatalf("send uncertainty draft = %#v, %v", stored, err)
	}
	observed := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyObserved}
	if final, err := repository.FinalizeDraftChild(ctx, liveAccount, sendEntry, "", observed, []byte("send-observed"), time.Now().UTC()); err != nil || final.State != mail.OperationApplied || !final.Reconciled {
		t.Fatalf("FinalizeDraftChild(send observation) = %#v, %v", final, err)
	}
	if stored, err := repository.ReadDraft(ctx, liveAccount, send.ID); err != nil || stored.Revision != 4 || stored.SyncState != mail.DraftDeletePending || stored.DeletedAt == nil || string(stored.RFC5322) != string(send.RFC5322) || stored.RFCMessageID != send.RFCMessageID {
		t.Fatalf("send observed draft = %#v, %v; want expected+3 exact tombstone", stored, err)
	}
	if page, err := repository.ListDurableDraftRecoveryHeadPage(ctx, liveAccount, nil, 16); err != nil {
		t.Fatalf("terminal send generic recovery page = %v", err)
	} else {
		var found bool
		for _, head := range page.Heads {
			if head.ID == send.ID {
				found = head.SyncState == mail.DraftDeletePending && head.DeletedAt != nil
			}
		}
		if !found {
			t.Fatalf("terminal send generic recovery page = %#v; want released send delete-pending cleanup", page)
		}
	}
}

// The model protects normal RecordDurableOperation calls, but a restored or
// manually-corrupted database must get the identical finalization headroom
// fence at its first SQL boundary. Exercise each one-above-max row directly.
func TestLiveDraftChildSQLRevisionBoundsRejectUnfinalizableRows(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "DRAFTS-BOUNDARY", 1); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name        string
		kind        provider.OperationKind
		evidence    mail.RecoveryEvidence
		action      mail.DraftMutationAction
		expected    string
		appendID    any
		appendEpoch any
	}{
		{
			name: "save", kind: provider.OperationAppend,
			evidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<save-boundary@example.test>"},
			action:   mail.DraftMutationSave, expected: "18446744073709551614", appendID: "DRAFTS-BOUNDARY", appendEpoch: uint64(1),
		},
		{
			name: "delete", kind: provider.OperationDelete,
			evidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "DRAFTS-BOUNDARY", ProviderEpoch: 1, RawID: "delete-boundary"},
			action:   mail.DraftMutationDelete, expected: "18446744073709551614",
		},
		{
			name: "send", kind: provider.OperationSubmit,
			evidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<send-boundary@example.test>"},
			action:   mail.DraftMutationSend, expected: "18446744073709551613",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			evidence, err := mail.EncodeRecoveryEvidence(test.evidence)
			if err != nil {
				t.Fatal(err)
			}
			_, err = repository.pool.Exec(ctx, `INSERT INTO node_operations(
				account_id,id,digest,state,result,reconciled,logical_mailbox,authority_epoch,operation_kind,canonical_bytes,
				evidence_kind,message_id,provider_mailbox_id,provider_epoch,raw_id,draft_id,draft_action,draft_expected_revision,
				draft_append_provider_mailbox_id,draft_append_provider_epoch
			) VALUES($1,$2,$3,'pending','',false,$4,1,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
				liveAccount.String(), "direct-overflow-"+test.name, make([]byte, 32), logical.Bytes(), string(test.kind), []byte("direct-overflow-"+test.name),
				string(evidence.Kind), nullableEvidenceString(evidence.MessageID), nullableEvidenceString(evidence.ProviderMailboxID), nullableEvidenceUint64(evidence.ProviderEpoch), nullableEvidenceString(evidence.RawID),
				"draft-overflow-"+test.name, string(test.action), test.expected, test.appendID, test.appendEpoch)
			if err == nil {
				t.Fatal("direct unfinalizable draft child row was accepted")
			}
		})
	}
}

// The legacy Task 2 operation shape has no recovery evidence. Every Task 5
// identity must instead carry exactly one closed evidence variant. Exercise
// the real constraints directly so a migration cannot accidentally preserve a
// crossed-nullability row that ordinary repository writes never construct.
func TestLiveOperationIdentityAndRecoveryEvidenceShapeFailsClosed(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	insert := func(t *testing.T, id string, logicalMailbox any, authorityEpoch any, kind any, canonical any, evidenceKind any, messageID any, providerMailboxID any, providerEpoch any, rawID any, moveTargetID any, moveTargetEpoch any) error {
		t.Helper()
		_, err := repository.pool.Exec(ctx, "INSERT INTO node_operations(account_id,id,digest,state,result,reconciled,logical_mailbox,authority_epoch,operation_kind,canonical_bytes,evidence_kind,message_id,provider_mailbox_id,provider_epoch,raw_id,move_target_provider_mailbox_id,move_target_provider_epoch) VALUES($1,$2,$3,'pending','',false,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)", liveAccount.String(), id, make([]byte, 32), logicalMailbox, authorityEpoch, kind, canonical, evidenceKind, messageID, providerMailboxID, providerEpoch, rawID, moveTargetID, moveTargetEpoch)
		return err
	}

	t.Run("accepts only exact legacy and task5 shapes", func(t *testing.T) {
		for _, test := range []struct {
			name              string
			logicalMailbox    any
			authorityEpoch    any
			kind              any
			canonical         any
			evidenceKind      any
			messageID         any
			providerMailboxID any
			providerEpoch     any
			rawID             any
			moveTargetID      any
			moveTargetEpoch   any
		}{
			{name: "legacy-without-evidence"},
			{name: "task5-message-id", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "append", canonical: []byte("message-id-canonical"), evidenceKind: "message_id", messageID: "<shape@example.test>"},
			{name: "task5-membership", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "set_flags", canonical: []byte("membership-canonical"), evidenceKind: "membership", providerMailboxID: "INBOX", providerEpoch: uint64(1), rawID: "shape-raw"},
			{name: "task5-move", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "move", canonical: []byte("move-canonical"), evidenceKind: "membership", providerMailboxID: "INBOX", providerEpoch: uint64(1), rawID: "shape-raw", moveTargetID: "All Mail", moveTargetEpoch: uint64(2)},
		} {
			t.Run(test.name, func(t *testing.T) {
				if err := insert(t, "shape-valid-"+test.name, test.logicalMailbox, test.authorityEpoch, test.kind, test.canonical, test.evidenceKind, test.messageID, test.providerMailboxID, test.providerEpoch, test.rawID, test.moveTargetID, test.moveTargetEpoch); err != nil {
					t.Fatalf("direct valid shape insert = %v", err)
				}
			})
		}
	})

	t.Run("rejects every identity-evidence crossing", func(t *testing.T) {
		for _, test := range []struct {
			name              string
			logicalMailbox    any
			authorityEpoch    any
			kind              any
			canonical         any
			evidenceKind      any
			messageID         any
			providerMailboxID any
			providerEpoch     any
			rawID             any
			moveTargetID      any
			moveTargetEpoch   any
		}{
			{name: "legacy-message-id-evidence", evidenceKind: "message_id", messageID: "<legacy@example.test>"},
			{name: "legacy-membership-evidence", evidenceKind: "membership", providerMailboxID: "INBOX", rawID: "legacy-raw"},
			{name: "task5-without-evidence", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "set_flags", canonical: []byte("no-evidence")},
			{name: "task5-message-id-without-message-id", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "append", canonical: []byte("missing-message"), evidenceKind: "message_id"},
			{name: "task5-message-id-with-membership-fields", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "append", canonical: []byte("cross-message"), evidenceKind: "message_id", messageID: "<cross@example.test>", providerMailboxID: "INBOX", providerEpoch: uint64(1), rawID: "cross-raw"},
			{name: "task5-membership-without-provider-mailbox", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "set_flags", canonical: []byte("missing-mailbox"), evidenceKind: "membership", rawID: "cross-raw"},
			{name: "task5-membership-without-provider-epoch", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "set_flags", canonical: []byte("missing-epoch"), evidenceKind: "membership", providerMailboxID: "INBOX", rawID: "cross-raw"},
			{name: "task5-membership-without-raw-id", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "set_flags", canonical: []byte("missing-raw"), evidenceKind: "membership", providerMailboxID: "INBOX", providerEpoch: uint64(1)},
			{name: "task5-membership-with-message-id", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "set_flags", canonical: []byte("cross-membership"), evidenceKind: "membership", messageID: "<cross@example.test>", providerMailboxID: "INBOX", providerEpoch: uint64(1), rawID: "cross-raw"},
			{name: "task5-move-without-target", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "move", canonical: []byte("move-missing-target"), evidenceKind: "membership", providerMailboxID: "INBOX", providerEpoch: uint64(1), rawID: "cross-raw"},
			{name: "task5-non-move-with-target", logicalMailbox: logical.Bytes(), authorityEpoch: uint64(1), kind: "delete", canonical: []byte("delete-extra-target"), evidenceKind: "membership", providerMailboxID: "INBOX", providerEpoch: uint64(1), rawID: "cross-raw", moveTargetID: "All Mail", moveTargetEpoch: uint64(2)},
		} {
			t.Run(test.name, func(t *testing.T) {
				if err := insert(t, "shape-invalid-"+test.name, test.logicalMailbox, test.authorityEpoch, test.kind, test.canonical, test.evidenceKind, test.messageID, test.providerMailboxID, test.providerEpoch, test.rawID, test.moveTargetID, test.moveTargetEpoch); err == nil {
					t.Fatal("direct malformed identity/evidence row was accepted")
				}
			})
		}
	})

	// The SQL constraint is the first boundary. Keep the repository decoder
	// independently fail-closed so a damaged/restored database cannot silently
	// reinterpret malformed legacy evidence as a valid Task 2 operation.
	if _, err := repository.pool.Exec(ctx, "ALTER TABLE node_operations DROP CONSTRAINT node_operations_identity_shape"); err != nil {
		t.Fatalf("remove identity/evidence constraint for decoder corruption test = %v", err)
	}
	if _, err := repository.pool.Exec(ctx, "ALTER TABLE node_operations DISABLE TRIGGER node_operation_transition_guard"); err != nil {
		t.Fatalf("disable identity/evidence trigger for decoder corruption test = %v", err)
	}
	const malformedID = "shape-malformed-legacy-decode"
	if err := insert(t, malformedID, nil, nil, nil, nil, "message_id", "<malformed@example.test>", nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("insert intentionally malformed legacy row = %v", err)
	}
	if entry, found, err := repository.readDurableOperation(ctx, liveAccount, malformedID); err == nil || found {
		t.Fatalf("readDurableOperation() = %#v, found=%t, err=%v; want fail-closed malformed-row rejection", entry, found, err)
	}
}

func liveRepository(t *testing.T) (*Repository, identity.LogicalMailboxID) {
	t.Helper()
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	return repository, logicalMailboxID(t, []byte("01234567890123456789012345678901"))
}

// liveSchema opens a repository on a fresh schema with the test binary's
// content sealer (withLiveSealer).
func liveSchema(t *testing.T) (*Repository, string) {
	t.Helper()
	repository, schema := liveSchemaUnsealed(t)
	return withLiveSealer(repository), schema
}

// liveSchemaUnsealed is liveSchema without a content sealer: every seal and
// open is refused.
func liveSchemaUnsealed(t *testing.T) (*Repository, string) {
	t.Helper()
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	admin, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_projection_%d", time.Now().UnixNano())
	if _, err := admin.pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	repository, err := openSchema(ctx, url, schema)
	if err != nil {
		_, _ = admin.pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		repository.Close()
		_, _ = admin.pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		// Lease owners claimed by this test must not look like this
		// process's owners to a later test or repeated run.
		processOperationLeaseOwners.reset()
	})
	// The self-host default these tests were written under; the
	// repository's own zero value is off.
	repository.SetSearchBodyIndexDefault(true)
	return repository, schema
}

func TestLiveOptionalAddressValidatorWorksWithEmptyCallerSearchPath(t *testing.T) {
	repository, schema := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	connection, err := repository.raw.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	if _, err := connection.Exec(ctx, "SET search_path TO ''"); err != nil {
		t.Fatal(err)
	}
	var valid bool
	query := "SELECT " + pgx.Identifier{schema}.Sanitize() + ".node_valid_optional_address($1::jsonb)"
	if err := connection.QueryRow(ctx, query, `{"display_name":"Fixture Sender","mailbox":"fixture@example.test"}`).Scan(&valid); err != nil {
		t.Fatalf("execute optional address validator with empty caller search_path: %v", err)
	}
	if !valid {
		t.Fatal("optional address validator rejected a valid sender address")
	}
}

func testDelta(logical identity.LogicalMailboxID, epoch uint64, messageID, threadID, rawID, body string, expected uint64) mail.ProviderDelta {
	return mail.ProviderDelta{
		LogicalMailbox:   logical,
		Provider:         mail.ProviderMailbox{ID: "inbox", Epoch: epoch},
		ExpectedRevision: expected,
		Revision:         expected + 1,
		ExpectedCursor:   cursorFor(expected),
		Cursor:           cursorFor(expected + 1),
		Messages: []mail.Message{{
			ID:          mail.MessageID(messageID),
			ThreadID:    mail.ThreadID(threadID),
			Sender:      "sender@example.test",
			Recipients:  []string{"recipient@example.test"},
			Subject:     "subject " + body,
			Body:        body,
			ReceivedAt:  time.Now().UTC(),
			Attachments: []mail.Attachment{{PartID: "part-" + body, Filename: "attachment-" + body, MIME: "text/plain", Size: 4}},
		}},
		Memberships: []mail.Membership{{
			LogicalMailbox: logical,
			Provider:       mail.ProviderMailbox{ID: "inbox", Epoch: epoch},
			RawID:          rawID,
			MessageID:      mail.MessageID(messageID),
		}},
	}
}

func cursorFor(revision uint64) string {
	if revision == 0 {
		return ""
	}
	return fmt.Sprintf("cursor-%d", revision)
}
