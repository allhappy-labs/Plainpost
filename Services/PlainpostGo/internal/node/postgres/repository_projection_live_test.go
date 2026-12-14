package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestLiveProjectionReplayMaintainsReferencesAndSafeSearch(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal("test operation failed")
	}
	first := testDelta(logical, 1, "message-one", "thread-one", "stable-raw", "Привіт 世界 body-needle", 0)
	first.Messages[0].Attachments = []mail.Attachment{{PartID: "1.2", Filename: "stale-metadata", MIME: "text/plain", Size: 4}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, first); err != nil {
		t.Fatal("test operation failed")
	}
	if got, err := repository.Search(ctx, liveAccount, "привіт", 10); err != nil || len(got) != 1 || got[0].MessageID != "message-one" {
		t.Fatal("test assertion failed")
	}
	replay := testDelta(logical, 1, "message-one", "thread-two", "stable-raw", "updated-body", 1)
	replay.Messages[0].Attachments = []mail.Attachment{{PartID: "1.2", Filename: "replacement-metadata", MIME: "application/pdf", Size: 9}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, replay); err != nil {
		t.Fatal("test operation failed")
	}
	if got, err := repository.Search(ctx, liveAccount, "replacement", 10); err != nil || len(got) != 1 || got[0].MessageID != "message-one" {
		t.Fatal("test assertion failed")
	}
	if got, err := repository.Search(ctx, liveAccount, "stale", 10); err != nil || len(got) != 0 {
		t.Fatal("test assertion failed")
	}
	moveMembership := testDelta(logical, 1, "message-two", "thread-three", "stable-raw", "second-message", 2)
	if err := repository.CommitProviderDelta(ctx, liveAccount, moveMembership); err != nil {
		t.Fatal("test operation failed")
	}
	var attachment, membership string
	if err := repository.pool.QueryRow(ctx, "SELECT filename FROM node_attachments WHERE account_id=$1 AND message_id='message-one'", liveAccount.String()).Scan(&attachment); err != nil {
		t.Fatal("test operation failed")
	}
	if attachment != "replacement-metadata" {
		t.Fatalf("replayed attachment = %q, want replacement metadata", attachment)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT message_id FROM node_memberships WHERE account_id=$1 AND raw_id='stable-raw'", liveAccount.String()).Scan(&membership); err != nil {
		t.Fatal("test operation failed")
	}
	if membership != "message-two" {
		t.Fatalf("replayed membership message = %q, want message-two", membership)
	}

	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document) VALUES($1,'orphan-message','missing-thread',now(),to_tsvector('simple','orphan'))", liveAccount.String()); err == nil {
		t.Fatal("thread FK accepted a missing thread")
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_message_bodies(account_id,message_id,body) VALUES($1,'missing-message','body')", liveAccount.String()); err == nil {
		t.Fatal("body FK accepted a missing message")
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id) VALUES($1,$2,'inbox',1,'missing-message','missing-message')", liveAccount.String(), logical.Bytes()); err == nil {
		t.Fatal("provider/mailbox and message FKs accepted a missing message")
	}
	badMembership := mail.ProviderDelta{
		LogicalMailbox:   logical,
		Provider:         mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedCursor:   cursorFor(3),
		ExpectedRevision: 3,
		Cursor:           cursorFor(4),
		Revision:         4,
		Memberships: []mail.Membership{{
			LogicalMailbox: logical,
			Provider:       mail.ProviderMailbox{ID: "inbox", Epoch: 1},
			RawID:          "missing-provider-raw",
			MessageID:      "does-not-exist",
		}},
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, badMembership); !errors.Is(err, mail.ErrNotFound) {
		t.Fatal("test assertion failed")
	}

	if err := repository.SaveDraft(ctx, liveAccount, mail.Draft{ID: "draft-secret", Revision: 1, Body: "draft-only-secret", UpdatedAt: time.Now().UTC(), To: []mail.Address{{Mailbox: "recipient@example.test"}}}, 0); err != nil {
		t.Fatal("test operation failed")
	}
	op, err := repository.RecordOperation(ctx, liveAccount, mail.Operation{ID: "operation-secret", Digest: mail.Digest([]byte("operation"))})
	if err != nil || op.State != mail.OperationPending {
		t.Fatal("test assertion failed")
	}
	if err := repository.TransitionOperation(ctx, liveAccount, "operation-secret", mail.OperationApplied, []byte("operation-only-secret"), false); err != nil {
		t.Fatal("test operation failed")
	}
	if got, err := repository.Search(ctx, liveAccount, "secret", 10); err != nil || len(got) != 0 {
		t.Fatal("test assertion failed")
	}
	connection, err := repository.raw.Acquire(ctx)
	if err != nil {
		t.Fatal("test operation failed")
	}
	defer connection.Release()
	if _, err := connection.Exec(ctx, "SET enable_seqscan=off"); err != nil {
		t.Fatal("test operation failed")
	}
	rows, err := connection.Query(ctx, "EXPLAIN SELECT id FROM node_messages WHERE search_document @@ plainto_tsquery('simple',$1)", "replacement")
	if err != nil {
		t.Fatal("test operation failed")
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal("test operation failed")
		}
		plan.WriteString(line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal("test operation failed")
	}
	if !strings.Contains(plan.String(), "node_messages_search") {
		t.Fatalf("FTS plan did not use the GIN index: %s", plan.String())
	}
}

func TestLiveClientProjectionScopeIgnoresGenericMutationOnlyMailbox(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	config := provider.SessionConfig{
		Account: liveAccount, Logical: logical, Provider: provider.ProviderGeneric,
		IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
		Generic: &provider.GenericProfile{
			Authentication: provider.AuthenticationAppPassword,
			IMAP:           provider.Endpoint{Host: "imap.example.test", Port: 993, Security: provider.TransportImplicitTLS},
			SMTP:           provider.Endpoint{Host: "smtp.example.test", Port: 587, Security: provider.TransportSTARTTLS},
			SentPolicy:     provider.SentDisabled,
			SyncMailboxIDs: []string{"INBOX"},
		},
	}
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, logical, "INBOX", 1, config); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
	delta := testDelta(logical, 1, "generic-inbox-message", "generic-inbox-thread", "generic-inbox-raw", "generic inbox", 0)
	delta.BaselineComplete = true
	delta.Provider.ID = "INBOX"
	delta.Messages[0].Attachments[0].PartID = "inbox-part"
	delta.Memberships[0].Provider.ID = "INBOX"
	if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	views, err := repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, liveAccount, 4, 4)
	if err != nil || len(views) != 1 || views[0].ProviderMailbox.Provider.ID != "INBOX" {
		t.Fatalf("runtime provider views = %#v, %v; want only synced INBOX", views, err)
	}
	page, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 10})
	if err != nil {
		t.Fatalf("snapshot with mutation-only generic mailbox = %v", err)
	}
	if len(page.Scope) != 1 || page.Scope[0].ProviderMailboxID != "INBOX" {
		t.Fatalf("projection scope = %#v, want only synced INBOX", page.Scope)
	}
}

// TestLiveTask6ProjectionReplayPreservesUnchangedAttachmentLifecycle is the
// Task 5/6 boundary regression: provider pages repeat stable normalized part
// metadata constantly, so a replay must not delete/reinsert the descriptor
// and cascade its current Task 6 binding/blob lifecycle state.
func TestLiveTask6ProjectionReplayPreservesUnchangedAttachmentLifecycle(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal("test operation failed")
	}
	delta := testDelta(logical, 1, "stable-attachment-message", "stable-attachment-thread", "stable-attachment-raw", "body", 0)
	delta.Messages[0].Attachments = []mail.Attachment{{
		PartID: "2", Filename: "stable.pdf", MIME: "application/pdf", Size: 4,
		Disposition: mail.DispositionAttachment,
	}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal("test operation failed")
	}

	// Seed one already-authenticated lifecycle record. The fixed values are
	// opaque SQL fixtures only; the assertions below intentionally observe no
	// blob key, wrapper, or digest outside the private database boundary.
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal("test operation failed")
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL DEFERRED"); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_quota(account_id,limit_bytes,used_bytes,reserved_bytes)
		VALUES($1,104857600,4,0)`, liveAccount.String()); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_blobs(
		account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
		canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state,backend_receipt_recorded
	) VALUES(
		$1,decode(repeat('11',32),'hex'),decode(repeat('22',32),'hex'),4,decode(repeat('33',32),'hex'),84,1,1048576,decode(repeat('44',32),'hex'),decode(repeat('55',4),'hex'),
		decode(repeat('66',12),'hex'),decode(repeat('77',56),'hex'),'filesystem','','available',true
	)`, liveAccount.String()); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `UPDATE node_attachments
		SET descriptor_generation=1,hydrated=true,content_digest=decode(repeat('22',32),'hex'),actual_size=4,blob_id=decode(repeat('11',32),'hex')
		WHERE account_id=$1 AND message_id='stable-attachment-message' AND part_id='2'`, liveAccount.String()); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `UPDATE node_attachment_bindings
		SET descriptor_generation=1,state='available',blob_id=decode(repeat('11',32),'hex'),ref_wrap_nonce=decode(repeat('88',12),'hex'),ref_wrapped_data_key=decode(repeat('99',56),'hex')
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id='stable-attachment-message' AND part_id='2'`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal("test operation failed")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("test operation failed")
	}

	replay := testDelta(logical, 1, "stable-attachment-message", "stable-attachment-thread", "stable-attachment-raw", "replayed body", 1)
	replay.Messages[0].Attachments = append([]mail.Attachment(nil), delta.Messages[0].Attachments...)
	if err := repository.CommitProviderDelta(ctx, liveAccount, replay); err != nil {
		t.Fatal("test operation failed")
	}
	var generation int64
	var hydrated bool
	var bindings int
	if err := repository.pool.QueryRow(ctx, `SELECT descriptor_generation,hydrated FROM node_attachments
		WHERE account_id=$1 AND message_id='stable-attachment-message' AND part_id='2'`, liveAccount.String()).Scan(&generation, &hydrated); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.pool.QueryRow(ctx, `SELECT count(*) FROM node_attachment_bindings
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id='stable-attachment-message' AND part_id='2' AND state='available'`, liveAccount.String(), logical.Bytes()).Scan(&bindings); err != nil {
		t.Fatal("test operation failed")
	}
	if generation != 1 || !hydrated || bindings != 1 {
		t.Fatalf("unchanged descriptor lifecycle generation/hydrated/bindings = %d/%t/%d, want 1/true/1", generation, hydrated, bindings)
	}
}

func TestLiveTask6DeferredQuotaAndOrphanBoundsRejectDirectSQLDrift(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin quota drift transaction")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_quota(account_id,limit_bytes,used_bytes,reserved_bytes)
		VALUES($1,104857600,1,0)`, liveAccount.String()); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal("stage quota drift")
	}
	if err := tx.Commit(ctx); !errors.Is(normalizeNodeError(err), mail.ErrConflict) {
		t.Fatal("deferred quota invariant accepted an impossible exact sum")
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_attachment_orphan_cleanup(backend_kind,blob_id,backend_version,ciphertext_size)
		VALUES('filesystem',$1,'',52436992)`, make([]byte, 32)); err != nil {
		t.Fatal("exact orphan ciphertext cap was rejected")
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_attachment_orphan_cleanup(backend_kind,blob_id,backend_version,ciphertext_size)
		VALUES('filesystem',$1,'',52436993)`, append([]byte{1}, make([]byte, 31)...)); !errors.Is(normalizeNodeError(err), mail.ErrConflict) {
		t.Fatal("orphan cleanup accepted ciphertext above exact cap")
	}
}

// TestLiveAttachmentStateConstraintsRejectImpossibleRows exercises the Task 6
// migration through a fully migrated disposable PostgreSQL schema. These are
// direct writes deliberately bypassing repository policy: PostgreSQL itself
// must refuse state combinations that could otherwise turn an incomplete
// publication into an available attachment after a crash or restore.
func TestLiveAttachmentStateConstraintsRejectImpossibleRows(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal("seed direct state constraint logical mailbox")
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_threads(account_id,id) VALUES($1,'state-constraint-thread')`, liveAccount.String()); err != nil {
		t.Fatal("seed direct state constraint thread")
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document)
		VALUES($1,'state-constraint-message','state-constraint-thread',clock_timestamp(),to_tsvector('simple','state'))`, liveAccount.String()); err != nil {
		t.Fatal("seed direct state constraint message")
	}
	for _, part := range []string{"1", "2", "3", "4", "5"} {
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_attachments(account_id,message_id,part_id,filename,mime,size)
			VALUES($1,'state-constraint-message',$2,'state.bin','application/octet-stream',0)`, liveAccount.String(), part); err != nil {
			t.Fatal("seed direct state constraint attachment")
		}
	}

	for _, test := range []struct {
		name  string
		query string
	}{
		{
			name: "available blob without exact backend version",
			query: `INSERT INTO node_attachment_blobs(
				account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
				canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state
			) VALUES(
				$1,decode(repeat('01',32),'hex'),decode(repeat('02',32),'hex'),0,decode(repeat('03',32),'hex'),84,1,1048576,
				decode(repeat('04',32),'hex'),decode(repeat('05',4),'hex'),decode(repeat('06',12),'hex'),decode(repeat('07',56),'hex'),
				's3',NULL,'available'
			)`,
		},
		{
			name: "publishing blob without stage token and leases",
			query: `INSERT INTO node_attachment_blobs(
				account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
				canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state
			) VALUES(
				$1,decode(repeat('11',32),'hex'),decode(repeat('12',32),'hex'),0,decode(repeat('13',32),'hex'),84,1,1048576,
				decode(repeat('14',32),'hex'),decode(repeat('15',4),'hex'),decode(repeat('16',12),'hex'),decode(repeat('17',56),'hex'),
				'filesystem','','publishing'
			)`,
		},
		{
			name: "available filesystem blob carrying a provider version",
			query: `INSERT INTO node_attachment_blobs(
				account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
				canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state
			) VALUES(
				$1,decode(repeat('18',32),'hex'),decode(repeat('19',32),'hex'),0,decode(repeat('1a',32),'hex'),84,1,1048576,
				decode(repeat('1b',32),'hex'),decode(repeat('1c',4),'hex'),decode(repeat('1d',12),'hex'),decode(repeat('1e',56),'hex'),
				'filesystem','unexpected-version','available'
			)`,
		},
		{
			name: "deleting blob without exact deadline pair",
			query: `INSERT INTO node_attachment_blobs(
				account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
				canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state,delete_after
			) VALUES(
				$1,decode(repeat('23',32),'hex'),decode(repeat('24',32),'hex'),0,decode(repeat('25',32),'hex'),84,1,1048576,
				decode(repeat('26',32),'hex'),decode(repeat('27',4),'hex'),decode(repeat('28',12),'hex'),decode(repeat('29',56),'hex'),
				'filesystem','','deleting',clock_timestamp()
			)`,
		},
		{
			name: "corrupt blob retaining publication stage",
			query: `INSERT INTO node_attachment_blobs(
				account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
				canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state,stage_id,publish_token,lease_expires_at,hard_deadline
			) VALUES(
				$1,decode(repeat('2a',32),'hex'),decode(repeat('2b',32),'hex'),0,decode(repeat('2c',32),'hex'),84,1,1048576,
				decode(repeat('2d',32),'hex'),decode(repeat('2e',4),'hex'),decode(repeat('2f',12),'hex'),decode(repeat('30',56),'hex'),
				'filesystem','','corrupt',decode(repeat('31',16),'hex'),decode(repeat('32',16),'hex'),clock_timestamp(),clock_timestamp()+interval '1 hour'
			)`,
		},
		{
			name: "cleanup required blob without delete deadline",
			query: `INSERT INTO node_attachment_blobs(
				account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
				canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state,hard_deadline
			) VALUES(
				$1,decode(repeat('33',32),'hex'),decode(repeat('34',32),'hex'),0,decode(repeat('35',32),'hex'),84,1,1048576,
				decode(repeat('36',32),'hex'),decode(repeat('37',4),'hex'),decode(repeat('38',12),'hex'),decode(repeat('39',56),'hex'),
				'filesystem','','cleanup_required',clock_timestamp()+interval '1 hour'
			)`,
		},
		{
			name: "remote binding retaining a claim reservation",
			query: `INSERT INTO node_attachment_bindings(
				account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,reserved_bytes
			) VALUES($1,$2,'state-constraint-message','1',1,'remote',1)`,
		},
		{
			name: "hydrating binding missing captured provider identity",
			query: `INSERT INTO node_attachment_bindings(
				account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,claim_token,claim_started_at,lease_expires_at,reserved_bytes
			) VALUES($1,$2,'state-constraint-message','3',1,'hydrating',decode(repeat('42',16),'hex'),clock_timestamp(),clock_timestamp()+interval '1 minute',52428800)`,
		},
		{
			name: "available binding missing exact wrapper",
			query: `INSERT INTO node_attachment_bindings(
				account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,blob_id
			) VALUES($1,$2,'state-constraint-message','4',1,'available',decode(repeat('44',32),'hex'))`,
		},
		{
			name: "corrupt binding retaining a blob authorization",
			query: `INSERT INTO node_attachment_bindings(
				account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,blob_id
			) VALUES($1,$2,'state-constraint-message','5',1,'corrupt',decode(repeat('46',32),'hex'))`,
		},
		{
			name: "hydrated aggregate missing blob binding",
			query: `INSERT INTO node_attachments(account_id,message_id,part_id,filename,mime,size,descriptor_generation,hydrated,content_digest,actual_size,blob_id)
				VALUES($1,'state-constraint-message','2','state.bin','application/octet-stream',0,1,true,decode(repeat('22',32),'hex'),0,NULL)`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := []any{liveAccount.String()}
			if strings.Contains(test.query, "$2") {
				args = append(args, logical.Bytes())
			}
			if _, err := repository.pool.Exec(ctx, test.query, args...); !errors.Is(normalizeNodeError(err), mail.ErrConflict) {
				t.Fatal("impossible attachment state was accepted by PostgreSQL")
			}
		})
	}
}

// TestLiveTask6ProjectionDescriptorChangeRetiresBindingInPlace proves the
// converse of the stable replay rule. A semantic descriptor change starts the
// next generation remotely, while the existing binding row is reset in place
// and its formerly referenced blob enters the durable delete lifecycle.
func TestLiveTask6ProjectionDescriptorChangeRetiresBindingInPlace(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal("test operation failed")
	}
	delta := testDelta(logical, 1, "changed-attachment-message", "changed-attachment-thread", "changed-attachment-raw", "body", 0)
	delta.Messages[0].Attachments = []mail.Attachment{{
		PartID: "2", Filename: "before.pdf", MIME: "application/pdf", Size: 4,
		Disposition: mail.DispositionAttachment,
	}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal("test operation failed")
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal("test operation failed")
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL DEFERRED"); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_quota(account_id,limit_bytes,used_bytes,reserved_bytes)
		VALUES($1,104857600,4,0)`, liveAccount.String()); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_blobs(
		account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
		canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state,backend_receipt_recorded
	) VALUES(
		$1,decode(repeat('a1',32),'hex'),decode(repeat('a2',32),'hex'),4,decode(repeat('a3',32),'hex'),84,1,1048576,decode(repeat('a4',32),'hex'),decode(repeat('a5',4),'hex'),
		decode(repeat('a6',12),'hex'),decode(repeat('a7',56),'hex'),'filesystem','','available',true
	)`, liveAccount.String()); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `UPDATE node_attachments
		SET descriptor_generation=1,hydrated=true,content_digest=decode(repeat('a2',32),'hex'),actual_size=4,blob_id=decode(repeat('a1',32),'hex')
		WHERE account_id=$1 AND message_id='changed-attachment-message' AND part_id='2'`, liveAccount.String()); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `UPDATE node_attachment_bindings
		SET descriptor_generation=1,state='available',blob_id=decode(repeat('a1',32),'hex'),ref_wrap_nonce=decode(repeat('a8',12),'hex'),ref_wrapped_data_key=decode(repeat('a9',56),'hex')
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id='changed-attachment-message' AND part_id='2'`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal("test operation failed")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("test operation failed")
	}
	var beforeCreated time.Time
	if err := repository.pool.QueryRow(ctx, `SELECT created_at FROM node_attachment_bindings
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id='changed-attachment-message' AND part_id='2'`, liveAccount.String(), logical.Bytes()).Scan(&beforeCreated); err != nil {
		t.Fatal("test operation failed")
	}

	changed := testDelta(logical, 1, "changed-attachment-message", "changed-attachment-thread", "changed-attachment-raw", "replayed body", 1)
	changed.Messages[0].Attachments = []mail.Attachment{{
		PartID: "2", Filename: "after.pdf", MIME: "application/pdf", Size: 4,
		Disposition: mail.DispositionAttachment,
	}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, changed); err != nil {
		t.Fatal("test operation failed")
	}
	var generation int64
	var hydrated, blobCleared bool
	if err := repository.pool.QueryRow(ctx, `SELECT descriptor_generation,hydrated,blob_id IS NULL FROM node_attachments
		WHERE account_id=$1 AND message_id='changed-attachment-message' AND part_id='2'`, liveAccount.String()).Scan(&generation, &hydrated, &blobCleared); err != nil {
		t.Fatal("test operation failed")
	}
	var bindingGeneration int64
	var bindingState string
	var bindingBlobCleared bool
	var afterCreated time.Time
	if err := repository.pool.QueryRow(ctx, `SELECT descriptor_generation,state,blob_id IS NULL,created_at FROM node_attachment_bindings
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id='changed-attachment-message' AND part_id='2'`, liveAccount.String(), logical.Bytes()).Scan(&bindingGeneration, &bindingState, &bindingBlobCleared, &afterCreated); err != nil {
		t.Fatal("test operation failed")
	}
	var blobState string
	if err := repository.pool.QueryRow(ctx, `SELECT state FROM node_attachment_blobs
		WHERE account_id=$1 AND blob_id=decode(repeat('a1',32),'hex')`, liveAccount.String()).Scan(&blobState); err != nil {
		t.Fatal("test operation failed")
	}
	if generation != 2 || hydrated || !blobCleared || bindingGeneration != 2 || bindingState != "remote" || !bindingBlobCleared || !afterCreated.Equal(beforeCreated) || blobState != "deleting" {
		t.Fatalf("descriptor change generation/hydration/binding/blob lifecycle = %d/%t/%t/%d/%s/%t/%t/%s, want 2/false/true/2/remote/true/true/deleting", generation, hydrated, blobCleared, bindingGeneration, bindingState, bindingBlobCleared, afterCreated.Equal(beforeCreated), blobState)
	}
}

// TestLiveTask6ProjectionMembershipBindingsFollowCanonicalMembership proves
// that attachment bindings are keyed by a logical mailbox/message/part, not by
// every provider raw-ID view.  It also exercises the DELETE RETURNING path for
// a wire removal (which intentionally carries no canonical message ID).
func TestLiveTask6ProjectionMembershipBindingsFollowCanonicalMembership(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal("test operation failed")
	}
	const sourceMessage = "binding-source"
	const partID = "part"
	first := testDelta(logical, 1, sourceMessage, "binding-source-thread", "first-raw", "binding-source", 0)
	first.Messages[0].Attachments = []mail.Attachment{{PartID: partID, Filename: "source.pdf", MIME: "application/pdf", Size: 4, Disposition: mail.DispositionAttachment}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, first); err != nil {
		t.Fatal("test operation failed")
	}
	assertBindingCount := func(messageID string, want int) {
		t.Helper()
		var got int
		if err := repository.pool.QueryRow(ctx, `SELECT count(*) FROM node_attachment_bindings
			WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4`, liveAccount.String(), logical.Bytes(), messageID, partID).Scan(&got); err != nil {
			t.Fatal("test operation failed")
		}
		if got != want {
			t.Fatalf("binding count mismatch: got=%d want=%d", got, want)
		}
	}
	assertBindingCount(sourceMessage, 1)
	seedLiveAvailableProjectionAttachment(t, repository, logical, sourceMessage, partID, "b")

	secondMembership := mail.ProviderDelta{
		LogicalMailbox: logical,
		Provider:       mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedCursor: cursorFor(1), ExpectedRevision: 1,
		Cursor: cursorFor(2), Revision: 2,
		Memberships: []mail.Membership{{
			LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "second-raw", MessageID: sourceMessage,
		}},
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, secondMembership); err != nil {
		t.Fatal("test operation failed")
	}
	assertBindingCount(sourceMessage, 1)

	removeFirst := mail.ProviderDelta{
		LogicalMailbox: logical,
		Provider:       mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedCursor: cursorFor(2), ExpectedRevision: 2,
		Cursor: cursorFor(3), Revision: 3,
		MembershipRemovals: []mail.MembershipRemoval{{
			LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "first-raw",
		}},
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, removeFirst); err != nil {
		t.Fatal("test operation failed")
	}
	assertBindingCount(sourceMessage, 1)
	var retainedState string
	if err := repository.pool.QueryRow(ctx, `SELECT state FROM node_attachment_blobs
		WHERE account_id=$1 AND blob_id=decode(repeat('b',64),'hex')`, liveAccount.String()).Scan(&retainedState); err != nil {
		t.Fatal("test operation failed")
	}
	if retainedState != "available" {
		t.Fatalf("non-final membership removal blob state = %q, want available", retainedState)
	}

	removeSecond := removeFirst
	removeSecond.ExpectedCursor, removeSecond.ExpectedRevision = cursorFor(3), 3
	removeSecond.Cursor, removeSecond.Revision = cursorFor(4), 4
	removeSecond.MembershipRemovals[0].RawID = "second-raw"
	if err := repository.CommitProviderDelta(ctx, liveAccount, removeSecond); err != nil {
		t.Fatal("test operation failed")
	}
	assertBindingCount(sourceMessage, 0)
	var ordinaryState string
	var ordinaryDeadline bool
	if err := repository.pool.QueryRow(ctx, `SELECT state,hard_deadline-delete_after=interval '24 hours'
		FROM node_attachment_blobs WHERE account_id=$1 AND blob_id=decode(repeat('b',64),'hex')`, liveAccount.String()).Scan(&ordinaryState, &ordinaryDeadline); err != nil {
		t.Fatal("test operation failed")
	}
	var ordinaryTombstones int
	if err := repository.pool.QueryRow(ctx, `SELECT count(*) FROM node_tombstones
		WHERE account_id=$1 AND message_id=$2`, liveAccount.String(), sourceMessage).Scan(&ordinaryTombstones); err != nil {
		t.Fatal("test operation failed")
	}
	if ordinaryState != "deleting" || !ordinaryDeadline || ordinaryTombstones != 0 {
		t.Fatalf("final membership revocation state/deadline/tombstone = %q/%t/%d, want deleting/true/0", ordinaryState, ordinaryDeadline, ordinaryTombstones)
	}

	readd := mail.ProviderDelta{
		LogicalMailbox: logical,
		Provider:       mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedCursor: cursorFor(4), ExpectedRevision: 4,
		Cursor: cursorFor(5), Revision: 5,
		Memberships: []mail.Membership{{
			LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "current-raw", MessageID: sourceMessage,
		}},
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, readd); err != nil {
		t.Fatal("test operation failed")
	}
	assertBindingCount(sourceMessage, 1)
	var state string
	if err := repository.pool.QueryRow(ctx, `SELECT state FROM node_attachment_bindings
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4`, liveAccount.String(), logical.Bytes(), sourceMessage, partID).Scan(&state); err != nil {
		t.Fatal("test operation failed")
	}
	if state != "remote" {
		t.Fatalf("re-added binding state = %q, want remote", state)
	}

	remapRawID := testDelta(logical, 1, "binding-target", "binding-target-thread", "current-raw", "binding-target", 5)
	remapRawID.Messages[0].Attachments = []mail.Attachment{{PartID: partID, Filename: "target.pdf", MIME: "application/pdf", Size: 4, Disposition: mail.DispositionAttachment}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, remapRawID); err != nil {
		t.Fatal("test operation failed")
	}
	assertBindingCount(sourceMessage, 0)
	assertBindingCount("binding-target", 1)
	seedLiveAvailableProjectionAttachment(t, repository, logical, "binding-target", partID, "c")

	confirmedAt := time.Now().UTC()
	confirmedDeletion := mail.ProviderDelta{
		LogicalMailbox: logical,
		Provider:       mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedCursor: cursorFor(6), ExpectedRevision: 6,
		Cursor: cursorFor(7), Revision: 7,
		Tombstones: []mail.Tombstone{{
			MessageID: "binding-target", PurgeAt: confirmedAt, ProviderConfirmed: true, RetainedUntil: confirmedAt.Add(time.Hour),
		}},
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, confirmedDeletion); err != nil {
		t.Fatal("test operation failed")
	}
	var confirmedState string
	var confirmedDeadline bool
	if err := repository.pool.QueryRow(ctx, `SELECT blob.state,blob.hard_deadline=tombstone.confirmed_at+interval '24 hours'
		FROM node_attachment_blobs AS blob
		JOIN node_tombstones AS tombstone ON tombstone.account_id=blob.account_id AND tombstone.message_id='binding-target'
		WHERE blob.account_id=$1 AND blob.blob_id=decode(repeat('c',64),'hex')`, liveAccount.String()).Scan(&confirmedState, &confirmedDeadline); err != nil {
		t.Fatal("test operation failed")
	}
	if confirmedState != "deleting" || !confirmedDeadline {
		t.Fatalf("provider-confirmed deletion state/deadline = %q/%t, want deleting/true", confirmedState, confirmedDeadline)
	}
}

func TestLiveAttachmentProjectionReplayPreservesSafeBlob(t *testing.T) {
	t.Run("unchanged", TestLiveTask6ProjectionReplayPreservesUnchangedAttachmentLifecycle)
	t.Run("semantic change", TestLiveTask6ProjectionDescriptorChangeRetiresBindingInPlace)
}

func TestLiveAttachmentBindingTracksLogicalMailboxMembership(t *testing.T) {
	TestLiveTask6ProjectionMembershipBindingsFollowCanonicalMembership(t)
}

func TestLiveProviderConfirmedDeletionSchedulesHardDeadline(t *testing.T) {
	TestLiveTask6ProjectionMembershipBindingsFollowCanonicalMembership(t)
}

func seedLiveAvailableProjectionAttachment(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, messageID, partID, hexNibble string) {
	t.Helper()
	ctx := context.Background()
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal("test operation failed")
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL DEFERRED"); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_quota(account_id,limit_bytes,used_bytes,reserved_bytes)
		VALUES($1,104857600,4,0)
		ON CONFLICT(tenant_id,account_id) DO UPDATE
		SET used_bytes=node_attachment_quota.used_bytes+4,updated_at=clock_timestamp()`, liveAccount.String()); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_attachment_blobs(
		account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
		canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state,backend_receipt_recorded
	) VALUES(
		$1,decode(repeat($2,64),'hex'),decode(repeat($2,64),'hex'),4,decode(repeat($2,64),'hex'),84,1,1048576,decode(repeat($2,64),'hex'),decode(repeat($2,8),'hex'),
		decode(repeat($2,24),'hex'),decode(repeat($2,112),'hex'),'filesystem','','available',true
		)`, liveAccount.String(), hexNibble); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `UPDATE node_attachments
		SET descriptor_generation=1,hydrated=true,content_digest=decode(repeat($4,64),'hex'),actual_size=4,blob_id=decode(repeat($4,64),'hex')
		WHERE account_id=$1 AND message_id=$2 AND part_id=$3`, liveAccount.String(), messageID, partID, hexNibble); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := tx.Exec(ctx, `UPDATE node_attachment_bindings
		SET descriptor_generation=1,state='available',blob_id=decode(repeat($5,64),'hex'),ref_wrap_nonce=decode(repeat($5,24),'hex'),ref_wrapped_data_key=decode(repeat($5,112),'hex')
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4`, liveAccount.String(), logical.Bytes(), messageID, partID, hexNibble); err != nil {
		t.Fatal("test operation failed")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("test operation failed")
	}
}

// The page transaction is the publication boundary: a lossless message,
// provider checkpoint, search revision, account revision, and contiguous
// identity-only changes either all commit or all remain at the prior state.
func TestLiveCommittedProjectionLedgerIsAtomicAndLossless(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal("test operation failed")
	}
	sent := time.Date(2026, 8, 12, 8, 9, 10, 0, time.FixedZone("offset", 2*60*60))
	message := mail.Message{
		ID: "lossless-message", ThreadID: "lossless-thread", Sender: "Sender <sender@example.test>", Recipients: []string{"To <to@example.test>"}, Subject: "lossless subject", Body: "plain body", ReceivedAt: time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC),
		RFCMessageID: "<lossless@example.test>", InReplyTo: []string{"<parent@example.test>"}, References: []string{"<root@example.test>", "<parent@example.test>"},
		From: []mail.Address{{DisplayName: "Sender", Mailbox: "sender@example.test"}}, SenderAddress: &mail.Address{DisplayName: "Envelope", Mailbox: "envelope@example.test"}, ReplyTo: []mail.Address{{DisplayName: "Reply", Mailbox: "reply@example.test"}}, To: []mail.Address{{DisplayName: "To", Mailbox: "to@example.test"}}, CC: []mail.Address{{DisplayName: "CC", Mailbox: "cc@example.test"}}, BCC: []mail.Address{{DisplayName: "BCC", Mailbox: "bcc@example.test"}}, SentAt: &sent,
		TextBody: mail.BodyValue{State: mail.BodyComplete, Value: "plain body"}, HTMLBody: mail.BodyValue{State: mail.BodyComplete, Value: "<p>html body</p>"},
		Attachments: []mail.Attachment{{PartID: "2", Filename: "inline.png", MIME: "image/png", Size: 42, Disposition: mail.DispositionInline, ContentID: "<cid@example.test>"}},
	}
	delta := mail.ProviderDelta{
		LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, Cursor: "lossless-cursor", Revision: 1, ObservedUIDValidity: 7, BaselineComplete: true,
		Messages:    []mail.Message{message},
		Memberships: []mail.Membership{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "7", MessageID: message.ID, ProviderStableID: "lossless-message", ProviderThreadID: "lossless-thread", Flags: []mail.MessageFlag{mail.FlagSeen}, Labels: []mail.ProviderLabel{{ID: "label-1", DisplayName: "Project"}}}},
	}
	committed, err := repository.CommitProjectionDelta(ctx, liveAccount, delta)
	if err != nil {
		t.Fatal("test assertion failed")
	}
	if committed.Revision != 1 || len(committed.Changes) != 1 || committed.Changes[0].Kind != mail.ProjectionUpsert || !committed.Changes[0].BaselineSuppressed {
		t.Fatal("test assertion failed")
	}
	loaded, err := repository.LoadCommittedProjection(ctx, liveAccount, committed.Revision)
	if err != nil || !reflect.DeepEqual(loaded, committed) {
		t.Fatal("test assertion failed")
	}
	read, err := repository.ReadMessage(ctx, liveAccount, message.ID)
	if err != nil {
		t.Fatal("test assertion failed")
	}
	if read.RFCMessageID != message.RFCMessageID || !reflect.DeepEqual(read.InReplyTo, message.InReplyTo) || !reflect.DeepEqual(read.References, message.References) || !reflect.DeepEqual(read.From, message.From) || read.SenderAddress == nil || *read.SenderAddress != *message.SenderAddress || !reflect.DeepEqual(read.ReplyTo, message.ReplyTo) || !reflect.DeepEqual(read.To, message.To) || !reflect.DeepEqual(read.CC, message.CC) || !reflect.DeepEqual(read.BCC, message.BCC) || read.SentAt == nil || !read.SentAt.Equal(sent) || read.TextBody != message.TextBody || read.HTMLBody != message.HTMLBody || !reflect.DeepEqual(read.Attachments, message.Attachments) {
		t.Fatal("test assertion failed")
	}
	bad := mail.ProviderDelta{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, ExpectedCursor: "lossless-cursor", ExpectedRevision: 1, Cursor: "must-not-commit", Revision: 2, Memberships: []mail.Membership{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "missing", MessageID: "missing-message"}}}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, bad); !errors.Is(err, mail.ErrNotFound) {
		t.Fatal("test assertion failed")
	}
	var head, cursor, rows uint64
	if err := repository.pool.QueryRow(ctx, "SELECT revision FROM node_projection_heads WHERE account_id=$1", liveAccount.String()).Scan(&head); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT projection_revision FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='inbox' AND active", liveAccount.String(), logical.Bytes()).Scan(&cursor); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_projection_changes WHERE account_id=$1", liveAccount.String()).Scan(&rows); err != nil {
		t.Fatal("test operation failed")
	}
	if head != 1 || cursor != 1 || rows != 1 {
		t.Fatalf("failed page leaked durable state: head=%d provider_revision=%d change_rows=%d", head, cursor, rows)
	}
}

func TestLiveBaselineSuppressedProjectionReceiptSurvivesRepositoryRestart(t *testing.T) {
	repository, schema := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	first := testDelta(logical, 1, "baseline-suppressed-message", "baseline-suppressed-thread", "baseline-suppressed-raw", "baseline suppressed", 0)
	committed, err := repository.CommitProjectionDelta(ctx, liveAccount, first)
	if err != nil {
		t.Fatal(err)
	}
	if committed.Revision != 1 || committed.Cursor != "cursor-1" || len(committed.Changes) != 1 || !committed.Changes[0].BaselineSuppressed {
		t.Fatalf("baseline-suppressed commit = %#v; want revision 1, cursor, and suppressed change", committed)
	}
	assertBaselineSuppressedProjectionReceipt(t, repository, ctx, committed)

	completion := mail.ProviderDelta{
		LogicalMailbox:   logical,
		Provider:         mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedCursor:   committed.Cursor,
		ExpectedRevision: committed.Revision,
		Cursor:           "cursor-2",
		Revision:         2,
		BaselineComplete: true,
	}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, completion); err != nil {
		t.Fatal(err)
	}
	if pending, err := repository.LoadPendingProjectionPublications(ctx, liveAccount, 10); err != nil || len(pending) != 0 {
		t.Fatalf("pending baseline-suppressed publications before restart = %#v, %v; want none", pending, err)
	}

	repository.Close()
	restarted, err := openSchema(ctx, os.Getenv("TEST_POSTGRES_URL"), schema)
	if err != nil {
		t.Fatal(err)
	}
	withLiveSealer(restarted)
	t.Cleanup(restarted.Close)
	assertBaselineSuppressedProjectionReceipt(t, restarted, ctx, committed)
	page, err := restarted.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 0, Target: 2, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Head != 2 || len(page.Changes) != 0 {
		t.Fatalf("client delta after baseline suppression = %#v; want head 2 and no suppressed changes", page)
	}
}

func assertBaselineSuppressedProjectionReceipt(t *testing.T, repository *Repository, ctx context.Context, committed mail.CommittedProjection) {
	t.Helper()
	var cursor string
	var published bool
	if err := repository.pool.QueryRow(ctx, "SELECT cursor,published_at IS NOT NULL FROM node_projection_outbox WHERE account_id=$1 AND revision=$2", liveAccount.String(), committed.Revision).Scan(&cursor, &published); err != nil {
		t.Fatal(err)
	}
	if cursor != committed.Cursor || !published {
		t.Fatalf("baseline-suppressed outbox receipt = cursor %q published=%t; want cursor %q and published", cursor, published, committed.Cursor)
	}
	pending, err := repository.LoadPendingProjectionPublications(ctx, liveAccount, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("baseline-suppressed outbox pending wake = %#v; want none", pending)
	}
	loaded, err := repository.LoadCommittedProjection(ctx, liveAccount, committed.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Cursor != committed.Cursor || len(loaded.Changes) != 1 || !loaded.Changes[0].BaselineSuppressed {
		t.Fatalf("reloaded baseline-suppressed projection = %#v; want exact cursor and suppressed change", loaded)
	}
}

func TestLiveSearchNormalizesPostgreSQLIncompatibleText(t *testing.T) {
	repository, _ := liveRepository(t)
	if _, err := repository.Search(context.Background(), liveAccount, "query\x00with-nul", 10); !errors.Is(err, mail.ErrConflict) {
		t.Fatal("test assertion failed")
	}
}

func TestLiveMessageReplayRemovesOnlyUnreferencedThreads(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "shared-first", "shared-thread", "shared-first-raw", "first", 0)); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "shared-second", "shared-thread", "shared-second-raw", "second", 1)); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "shared-first", "replacement-thread", "shared-first-raw", "replacement", 2)); err != nil {
		t.Fatal("test operation failed")
	}
	assertThreadProjection(t, repository, "shared-thread", 1)
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "shared-second", "second-replacement-thread", "shared-second-raw", "second replacement", 3)); err != nil {
		t.Fatal("test operation failed")
	}
	assertThreadProjection(t, repository, "shared-thread", 0)
}

func assertThreadProjection(t *testing.T, repository *Repository, threadID string, want int) {
	t.Helper()
	var count int
	if err := repository.pool.QueryRow(context.Background(), "SELECT count(*) FROM node_threads WHERE account_id=$1 AND id=$2", liveAccount.String(), threadID).Scan(&count); err != nil {
		t.Fatal("test operation failed")
	}
	if count != want {
		t.Fatalf("thread projection %q count = %d, want %d", threadID, count, want)
	}
}

func TestLiveCommitProviderDeltaIndexesModelValidFTSBoundaryMessage(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal("test operation failed")
	}
	delta := testDelta(logical, 1, "fts-boundary-message", "fts-boundary-thread", "fts-boundary-raw", ftsBoundaryBody(1<<20), 0)
	message := &delta.Messages[0]
	message.Sender = "senderneedle " + strings.Repeat("s", 4096-len("senderneedle "))
	message.Recipients = []string{"recipientneedle " + strings.Repeat("r", 4096-len("recipientneedle "))}
	message.Subject = "subjectneedle " + strings.Repeat("u", (1<<20)-len("subjectneedle "))
	message.Attachments = []mail.Attachment{{PartID: "1.2", Filename: "filenameneedle " + strings.Repeat("f", 512-len("filenameneedle ")), MIME: "application/mimeneedle", Size: 7}}
	if err := message.Validate(); err != nil {
		t.Fatal("test assertion failed")
	}
	_, err := repository.pool.Exec(ctx, "SELECT to_tsvector('simple',$1::text)", message.Body)
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != "54000" {
		t.Fatal("test assertion failed")
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal("test assertion failed")
	}
	for _, needle := range []string{"senderneedle", "recipientneedle", "subjectneedle", "bodyneedle", "filenameneedle", "application/mimeneedle"} {
		matches, err := repository.Search(ctx, liveAccount, needle, 10)
		if err != nil || len(matches) != 1 || matches[0].MessageID != message.ID {
			t.Fatal("test assertion failed")
		}
	}
	var bytes int
	if err := repository.pool.QueryRow(ctx, "SELECT pg_column_size(search_document) FROM node_messages WHERE account_id=$1 AND id=$2", liveAccount.String(), string(message.ID)).Scan(&bytes); err != nil {
		t.Fatal("test operation failed")
	}
	if bytes >= 1<<20 {
		t.Fatalf("stored tsvector size = %d, want less than PostgreSQL's 1 MiB limit", bytes)
	}
}

func ftsBoundaryBody(maximum int) string {
	var body strings.Builder
	body.Grow(maximum)
	body.WriteString("bodyneedle")
	for index := 0; ; index++ {
		token := fmt.Sprintf("term%08x", index)
		if body.Len()+1+len(token) > maximum {
			return body.String()
		}
		body.WriteByte(' ')
		body.WriteString(token)
	}
}

func TestLiveDraftAndOperationCASIdempotency(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	draft := mail.Draft{ID: "draft-1", Revision: 1, Subject: "one", Body: "one", UpdatedAt: time.Now().UTC(), To: []mail.Address{{Mailbox: "recipient@example.test"}}}
	if err := repository.SaveDraft(ctx, liveAccount, draft, 7); !errors.Is(err, mail.ErrConflict) {
		t.Fatal("test assertion failed")
	}
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal("test operation failed")
	}
	deletedAt := time.Now().UTC()
	tombstonedDraft := draft
	tombstonedDraft.Revision = 2
	tombstonedDraft.UpdatedAt = deletedAt
	tombstonedDraft.SyncState = mail.DraftDeleted
	tombstonedDraft.DeletedAt = &deletedAt
	if err := repository.SaveDraft(ctx, liveAccount, tombstonedDraft, 1); err != nil {
		t.Fatal("test assertion failed")
	}
	resurrection := tombstonedDraft
	resurrection.Revision = 3
	resurrection.UpdatedAt = deletedAt.Add(time.Second)
	resurrection.SyncState = mail.DraftLocal
	resurrection.DeletedAt = nil
	if err := repository.SaveDraft(ctx, liveAccount, resurrection, 2); !errors.Is(err, mail.ErrRevisionMismatch) {
		t.Fatal("test assertion failed")
	}
	// Continue the independent CAS race with an undeleted identity so the
	// tombstone assertion above cannot make this legacy concurrency proof vacuous.
	draft = mail.Draft{ID: "draft-cas-1", Revision: 1, Subject: "one", Body: "one", UpdatedAt: time.Now().UTC(), To: []mail.Address{{Mailbox: "recipient@example.test"}}}
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal("test operation failed")
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, body := range []string{"winner-a", "winner-b"} {
		body := body
		go func() {
			<-start
			results <- repository.SaveDraft(ctx, liveAccount, mail.Draft{ID: "draft-cas-1", Revision: 2, Body: body, UpdatedAt: time.Now().UTC(), To: []mail.Address{{Mailbox: "recipient@example.test"}}}, 1)
		}()
	}
	close(start)
	assertOneCASWinner(t, results)

	digest := mail.Digest([]byte("same-operation"))
	first, err := repository.RecordOperation(ctx, liveAccount, mail.Operation{ID: "operation-1", Digest: digest})
	if err != nil || first.State != mail.OperationPending {
		t.Fatal("test assertion failed")
	}
	second, err := repository.RecordOperation(ctx, liveAccount, mail.Operation{ID: "operation-1", Digest: digest})
	if err != nil || second.State != first.State || string(second.Result) != string(first.Result) || second.Digest != first.Digest {
		t.Fatal("test assertion failed")
	}
	if _, err := repository.RecordOperation(ctx, liveAccount, mail.Operation{ID: "operation-1", Digest: mail.Digest([]byte("different-operation"))}); !errors.Is(err, mail.ErrConflict) {
		t.Fatal("test assertion failed")
	}
	start = make(chan struct{})
	operationResults := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, err := repository.RecordOperation(ctx, liveAccount, mail.Operation{ID: "operation-concurrent", Digest: digest})
			operationResults <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-operationResults; err != nil {
			t.Fatal("test assertion failed")
		}
	}
	start = make(chan struct{})
	differentDigestResults := make(chan struct {
		operation mail.Operation
		err       error
	}, 2)
	for _, candidate := range []mail.Operation{
		{ID: "operation-concurrent-conflict", Digest: mail.Digest([]byte("concurrent-winner-a"))},
		{ID: "operation-concurrent-conflict", Digest: mail.Digest([]byte("concurrent-winner-b"))},
	} {
		candidate := candidate
		go func() {
			<-start
			operation, err := repository.RecordOperation(ctx, liveAccount, candidate)
			differentDigestResults <- struct {
				operation mail.Operation
				err       error
			}{operation: operation, err: err}
		}()
	}
	close(start)
	var winner mail.Operation
	var successes, conflicts int
	for range 2 {
		result := <-differentDigestResults
		if result.err == nil {
			successes++
			winner = result.operation
			continue
		}
		if errors.Is(result.err, mail.ErrConflict) {
			conflicts++
			continue
		}
		t.Fatal("test assertion failed")
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent different-digest RecordOperation() success/conflicts = %d/%d, want 1/1", successes, conflicts)
	}
	replayed, err := repository.RecordOperation(ctx, liveAccount, mail.Operation{ID: winner.ID, Digest: winner.Digest})
	if err != nil || replayed.ID != winner.ID || replayed.Digest != winner.Digest || replayed.State != winner.State || string(replayed.Result) != string(winner.Result) || replayed.Reconciled != winner.Reconciled {
		t.Fatal("test assertion failed")
	}
	if err := repository.TransitionOperation(ctx, liveAccount, "operation-1", mail.OperationDeliveryUncertain, nil, false); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.TransitionOperation(ctx, liveAccount, "operation-1", mail.OperationApplied, nil, false); !errors.Is(err, mail.ErrConflict) {
		t.Fatal("test assertion failed")
	}
	if err := repository.TransitionOperation(ctx, liveAccount, "operation-1", mail.OperationApplied, []byte("reconciled"), true); err != nil {
		t.Fatal("test assertion failed")
	}
}

// TestLiveProviderBackedDraftAttachmentProjectionUsesObservedCanonicalMapping
// proves that draft attachment facts bind only to the existing Task 5
// provider-stable message mapping. RFC Message-ID is descriptive metadata,
// never a node_messages identity or membership retargeting authority.
func TestLiveProviderBackedDraftAttachmentProjectionUsesObservedCanonicalMapping(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "DRAFTS", 1); err != nil {
		t.Fatal(err)
	}
	beforeObservation := mail.Draft{
		ID: "pending-before-provider-observation", Revision: 1, Body: "pending", UpdatedAt: time.Now().UTC(), LogicalMailbox: logical,
		ProviderRef: &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "raw-not-yet-observed"},
		Attachments: []mail.Attachment{{PartID: "8.8", Filename: "pending.bin", MIME: "application/octet-stream", Size: 1, Disposition: mail.DispositionAttachment}},
	}
	if err := repository.SaveDraft(ctx, liveAccount, beforeObservation, 0); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("pre-provider-observation draft persistence = %v, want fail-closed conflict", err)
	}
	var pendingArtifacts int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_attachments WHERE account_id=$1 AND part_id='8.8'", liveAccount.String()).Scan(&pendingArtifacts); err != nil || pendingArtifacts != 0 {
		t.Fatalf("pre-provider-observation attachment facts = %d err=%v; want zero", pendingArtifacts, err)
	}
	providerMessageID := mail.MessageID("provider-stable-draft")
	sharedRFCMessageID := "<shared-draft@example.test>"
	observed := testDelta(logical, 1, string(providerMessageID), "provider-thread", "raw-draft-1", "provider body", 0)
	observed.Provider = mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}
	observed.Memberships[0].Provider = observed.Provider
	observed.Messages[0].RFCMessageID = sharedRFCMessageID
	observed.Messages[0].Attachments = []mail.Attachment{{PartID: "1.2", Filename: "required.bin", MIME: "application/octet-stream", Size: 7, Disposition: mail.DispositionAttachment}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, observed); err != nil {
		t.Fatal(err)
	}

	// RFC Message-ID is not unique provider identity: another provider-stable
	// row may legitimately carry the same RFC value. The draft must neither
	// overwrite it nor choose it as its attachment identity.
	collision := testDelta(logical, 1, "provider-stable-unrelated", "unrelated-thread", "raw-unrelated", "unrelated body", 1)
	collision.Provider = mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}
	collision.Memberships[0].Provider = collision.Provider
	collision.Messages[0].RFCMessageID = sharedRFCMessageID
	if err := repository.CommitProviderDelta(ctx, liveAccount, collision); err != nil {
		t.Fatal(err)
	}
	rfc := []byte("From: sender@example.test\r\nTo: recipient@example.test\r\nMessage-ID: <durable-draft@example.test>\r\n\r\nbody")
	digest := mail.Digest(rfc)
	draft := mail.Draft{
		ID: "durable-draft", Revision: 1, Subject: "durable", Body: "body", UpdatedAt: time.Now().UTC(),
		LogicalMailbox: logical, From: []mail.Address{{Mailbox: "sender@example.test"}}, To: []mail.Address{{Mailbox: "recipient@example.test"}},
		RFCMessageID: sharedRFCMessageID, RFC5322: rfc, ContentDigest: digest[:], SyncState: mail.DraftAppended,
		ProviderRef: &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "raw-draft-1"},
		Attachments: []mail.Attachment{{PartID: "1.2", Filename: "required.bin", MIME: "application/octet-stream", Size: 7, Disposition: mail.DispositionAttachment}},
	}
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		query string
		args  []any
	}{
		{"SELECT count(*) FROM node_attachments WHERE account_id=$1 AND message_id=$2 AND part_id='1.2' AND hydrated=false", []any{liveAccount.String(), providerMessageID}},
		{"SELECT count(*) FROM node_attachment_bindings WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id='1.2' AND state='remote'", []any{liveAccount.String(), logical.Bytes(), providerMessageID}},
		{"SELECT count(*) FROM node_memberships WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='DRAFTS' AND epoch=1 AND raw_id='raw-draft-1' AND message_id=$3", []any{liveAccount.String(), logical.Bytes(), providerMessageID}},
	} {
		var count int
		if err := repository.pool.QueryRow(ctx, check.query, check.args...).Scan(&count); err != nil || count != 1 {
			t.Fatalf("draft attachment projection count = %d, err=%v; want one", count, err)
		}
	}
	var subject, body, rawMembership string
	if err := repository.pool.QueryRow(ctx, "SELECT subject,body FROM node_messages WHERE account_id=$1 AND id=$2", liveAccount.String(), "provider-stable-unrelated").Scan(&subject, &body); err != nil || subject != "subject unrelated body" || body != "" {
		t.Fatalf("RFC collision row = subject %q body %q err=%v; want preserved provider projection", subject, body, err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT message_id FROM node_memberships WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='DRAFTS' AND epoch=1 AND raw_id='raw-draft-1'", liveAccount.String(), logical.Bytes()).Scan(&rawMembership); err != nil || rawMembership != string(providerMessageID) {
		t.Fatalf("draft raw membership = %q err=%v; want provider-stable mapping %q", rawMembership, err, providerMessageID)
	}

	local := mail.Draft{ID: "local-before-provider", Revision: 1, Body: "local", UpdatedAt: time.Now().UTC(), To: []mail.Address{{Mailbox: "recipient@example.test"}}, Attachments: []mail.Attachment{{PartID: "9.9", Filename: "local.bin", MIME: "application/octet-stream", Size: 1, Disposition: mail.DispositionAttachment}}}
	if err := repository.SaveDraft(ctx, liveAccount, local, 0); err != nil {
		t.Fatal(err)
	}
	var localArtifacts int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_attachments WHERE account_id=$1 AND part_id='9.9'", liveAccount.String()).Scan(&localArtifacts); err != nil || localArtifacts != 0 {
		t.Fatalf("local pre-provider attachment facts = %d err=%v; want fail-closed zero", localArtifacts, err)
	}
}

func TestLiveProviderConfirmedPurgeCompactsBoundedTombstone(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal("test operation failed")
	}
	now := time.Now().UTC()
	delta := testDelta(logical, 1, "purge-message", "purge-thread", "purge-raw", "body-only-needle", 0)
	delta.Messages[0].Subject = "retained metadata subject"
	delta.Messages[0].Attachments = []mail.Attachment{{PartID: "1.2", Filename: "retained-attachment", MIME: "text/plain", Size: 4}}
	delta.Tombstones = []mail.Tombstone{{MessageID: "purge-message", PurgeAt: now, ProviderConfirmed: true, RetainedUntil: now.Add(time.Hour)}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.PurgeEligible(ctx, liveAccount, now.Add(time.Second), 16); err != nil {
		t.Fatal("test operation failed")
	}
	var bodies, messages, tombstones int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_message_bodies WHERE account_id=$1 AND message_id='purge-message'", liveAccount.String()).Scan(&bodies); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_messages WHERE account_id=$1 AND id='purge-message'", liveAccount.String()).Scan(&messages); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_tombstones WHERE account_id=$1 AND message_id='purge-message'", liveAccount.String()).Scan(&tombstones); err != nil {
		t.Fatal("test operation failed")
	}
	if bodies != 0 || messages != 0 || tombstones != 1 {
		t.Fatalf("confirmed purge rows body/message/tombstone = %d/%d/%d, want 0/0/1", bodies, messages, tombstones)
	}
	resurrection := testDelta(logical, 1, "purge-message", "purge-thread", "purge-raw", "resurrection", 1)
	if err := repository.CommitProviderDelta(ctx, liveAccount, resurrection); !errors.Is(err, mail.ErrConflict) {
		t.Fatal("test assertion failed")
	}
	if got, err := repository.Search(ctx, liveAccount, "needle", 10); err != nil || len(got) != 0 {
		t.Fatal("test assertion failed")
	}
	if err := repository.PurgeEligible(ctx, liveAccount, now.Add(2*time.Hour), 16); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_tombstones WHERE account_id=$1 AND message_id='purge-message'", liveAccount.String()).Scan(&tombstones); err != nil {
		t.Fatal("test operation failed")
	}
	if tombstones != 0 {
		t.Fatalf("expired anti-resurrection tombstone count = %d, want 0", tombstones)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, resurrection); err != nil {
		t.Fatal("test assertion failed")
	}
	tooLong := testDelta(logical, 1, "reject-message", "reject-thread", "reject-raw", "body", 1)
	tooLong.Tombstones = []mail.Tombstone{{MessageID: "reject-message", PurgeAt: now, ProviderConfirmed: false, RetainedUntil: now.Add(91 * 24 * time.Hour)}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, tooLong); !errors.Is(err, mail.ErrConflict) {
		t.Fatal("test assertion failed")
	}
}

func TestLiveTombstoneRejectsUnconfirmedExpiryBeyondCreatedAtBound(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	_, err := repository.pool.Exec(ctx, "INSERT INTO node_tombstones(account_id,message_id,purge_at,provider_confirmed,retained_until,confirmed_at,created_at) VALUES($1,'far-future-unconfirmed',clock_timestamp()+interval '91 days',false,clock_timestamp()+interval '91 days',NULL,clock_timestamp())", liveAccount.String())
	if err == nil {
		t.Fatal("direct SQL accepted an unconfirmed tombstone expiry beyond its created_at bound")
	}
	if !errors.Is(normalizeNodeError(err), mail.ErrConflict) {
		t.Fatal("test assertion failed")
	}
}

func TestLiveCommitProviderDeltaRollsBackEveryPersistenceStage(t *testing.T) {
	cases := []struct {
		name, relation, operation string
		baseline                  bool
		tombstone                 bool
		providerConfirmed         bool
		reassignedThread          bool
	}{
		{name: "thread", relation: "node_threads", operation: "INSERT"},
		{name: "message", relation: "node_messages", operation: "INSERT"},
		{name: "body", relation: "node_message_bodies", operation: "INSERT"},
		{name: "attachment-insert", relation: "node_attachments", operation: "INSERT"},
		{name: "attachment-delete", relation: "node_attachments", operation: "DELETE", baseline: true},
		{name: "membership", relation: "node_memberships", operation: "INSERT"},
		{name: "tombstone", relation: "node_tombstones", operation: "INSERT", tombstone: true},
		{name: "confirmed-tombstone-message-delete", relation: "node_messages", operation: "DELETE", baseline: true, tombstone: true, providerConfirmed: true},
		{name: "thread-cleanup", relation: "node_threads", operation: "DELETE", baseline: true, tombstone: true, providerConfirmed: true, reassignedThread: true},
		{name: "cursor", relation: "node_provider_mailboxes", operation: "UPDATE"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			repository, logical := liveRepository(t)
			ctx := context.Background()
			if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
				t.Fatal("test operation failed")
			}
			expected := uint64(0)
			if test.baseline {
				if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "baseline-message", "baseline-thread", "baseline-raw", "baseline", 0)); err != nil {
					t.Fatal("test operation failed")
				}
				expected = 1
			}
			if err := installDeltaFailureTrigger(ctx, repository, test.relation, test.operation); err != nil {
				t.Fatal("test operation failed")
			}
			delta := testDelta(logical, 1, "stage-message", "stage-thread", "stage-raw", "stage", expected)
			if test.baseline {
				threadID := "baseline-thread"
				if test.reassignedThread {
					threadID = "replacement-thread"
				}
				delta = testDelta(logical, 1, "baseline-message", threadID, "baseline-raw", "changed", expected)
			}
			if test.tombstone {
				now := time.Now().UTC()
				delta.Tombstones = []mail.Tombstone{{MessageID: delta.Messages[0].ID, PurgeAt: now, ProviderConfirmed: test.providerConfirmed, RetainedUntil: now.Add(time.Hour)}}
			}
			if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err == nil {
				t.Fatal("injected stage failure committed the provider delta")
			}
			assertDeltaRollback(t, repository, logical, expected, test.baseline)
		})
	}
}

func assertOneCASWinner(t *testing.T, results <-chan error) {
	t.Helper()
	var success, conflicts int
	for range 2 {
		err := <-results
		if err == nil {
			success++
		} else if errors.Is(err, mail.ErrRevisionMismatch) {
			conflicts++
		} else {
			t.Fatalf("concurrent CAS loser error = %v", err)
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("concurrent CAS success/conflicts = %d/%d, want 1/1", success, conflicts)
	}
}

func installDeltaFailureTrigger(ctx context.Context, repository *Repository, relation, operation string) error {
	if _, err := repository.pool.Exec(ctx, `CREATE FUNCTION node_test_delta_fail() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'injected CommitProviderDelta failure';
END;
$$`); err != nil {
		return err
	}
	_, err := repository.pool.Exec(ctx, "CREATE TRIGGER node_test_delta_fail BEFORE "+operation+" ON "+relation+" FOR EACH ROW EXECUTE FUNCTION node_test_delta_fail()")
	return err
}

func assertDeltaRollback(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, expected uint64, baseline bool) {
	t.Helper()
	ctx := context.Background()
	var cursor string
	var revision uint64
	if err := repository.pool.QueryRow(ctx, "SELECT cursor,projection_revision FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='inbox' AND epoch=1", liveAccount.String(), logical.Bytes()).Scan(&cursor, &revision); err != nil {
		t.Fatal("test operation failed")
	}
	if cursor != cursorFor(expected) || revision != expected {
		t.Fatalf("failed delta cursor/revision = %q/%d, want %q/%d", cursor, revision, cursorFor(expected), expected)
	}
	var messages, bodies, memberships, threads, tombstones int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_messages WHERE account_id=$1", liveAccount.String()).Scan(&messages); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_message_bodies WHERE account_id=$1", liveAccount.String()).Scan(&bodies); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_memberships WHERE account_id=$1", liveAccount.String()).Scan(&memberships); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_threads WHERE account_id=$1", liveAccount.String()).Scan(&threads); err != nil {
		t.Fatal("test operation failed")
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_tombstones WHERE account_id=$1", liveAccount.String()).Scan(&tombstones); err != nil {
		t.Fatal("test operation failed")
	}
	want := 0
	if baseline {
		want = 1
	}
	if messages != want || bodies != want || memberships != want || threads != want || tombstones != 0 {
		t.Fatalf("failed delta rows message/body/membership/thread/tombstone = %d/%d/%d/%d/%d, want %d/%d/%d/%d/0", messages, bodies, memberships, threads, tombstones, want, want, want, want)
	}
	if baseline {
		var body, attachment, membership, thread string
		var bodySealed []byte
		if err := repository.pool.QueryRow(ctx, "SELECT body,body_sealed FROM node_message_bodies WHERE account_id=$1 AND message_id='baseline-message'", liveAccount.String()).Scan(&body, &bodySealed); err != nil {
			t.Fatal("test operation failed")
		}
		body, err := repository.openText(ctx, contentseal.BodyText, messageBodyRow(liveAccount.String(), "baseline-message"), body, bodySealed)
		if err != nil {
			t.Fatal(err)
		}
		if err := repository.pool.QueryRow(ctx, "SELECT filename FROM node_attachments WHERE account_id=$1 AND message_id='baseline-message'", liveAccount.String()).Scan(&attachment); err != nil {
			t.Fatal("test operation failed")
		}
		if err := repository.pool.QueryRow(ctx, "SELECT message_id FROM node_memberships WHERE account_id=$1 AND raw_id='baseline-raw'", liveAccount.String()).Scan(&membership); err != nil {
			t.Fatal("test operation failed")
		}
		if err := repository.pool.QueryRow(ctx, "SELECT thread_id FROM node_messages WHERE account_id=$1 AND id='baseline-message'", liveAccount.String()).Scan(&thread); err != nil {
			t.Fatal("test operation failed")
		}
		if body != "baseline" || attachment != "attachment-baseline" || membership != "baseline-message" || thread != "baseline-thread" {
			t.Fatalf("failed delta changed baseline body/attachment/membership/thread = %q/%q/%q/%q", body, attachment, membership, thread)
		}
	}
}
