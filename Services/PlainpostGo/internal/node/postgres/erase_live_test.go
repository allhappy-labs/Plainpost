package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

func TestLivePurgeAccountFencesSingletonIdentityAndIsIdempotent(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := seedLiveProjectionPurgeFixture(t, ctx, repository, logical); err != nil {
		t.Fatal(err)
	}
	target := liveAccount
	wrong := mustAccountID("00000000-0000-4000-8000-000000000072")
	if _, err := repository.PurgeAccount(ctx, wrong); err == nil {
		t.Fatal("wrong account projection purge succeeded")
	}
	for _, table := range liveProjectionPurgeTables() {
		var count int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", target.String()).Scan(&count); err != nil {
			t.Fatalf("wrong-account count %s = %v", table, err)
		}
		if count != 1 {
			t.Fatalf("wrong-account purge widened into target %s count=%d", table, count)
		}
	}
	if err := repository.PurgeSecretsAndRoot(ctx, wrong); err == nil {
		t.Fatal("wrong account root purge succeeded")
	}
	if _, err := repository.PurgeAccount(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PurgeAccount(ctx, target); err != nil {
		t.Fatalf("idempotent purge = %v", err)
	}
	var targetCount int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_accounts WHERE id=$1", target.String()).Scan(&targetCount); err != nil {
		t.Fatal(err)
	}
	if targetCount != 1 {
		t.Fatalf("projection purge touched account root count=%d", targetCount)
	}
	if err := repository.PurgeSecretsAndRoot(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := repository.PurgeSecretsAndRoot(ctx, target); err != nil {
		t.Fatalf("root purge replay = %v", err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_accounts WHERE id=$1", target.String()).Scan(&targetCount); err != nil {
		t.Fatal(err)
	}
	if targetCount != 0 {
		t.Fatalf("root purge count=%d", targetCount)
	}
}

// This is the concrete PostgreSQL ownership proof for the lifecycle saga. It
// deliberately names every account-scoped relation PurgeAccount owns rather
// than relying on CASCADE from node_accounts: the account root and the two
// recovery journals must remain available until the later secrets/finalizer
// phases complete. The scanner cursor and orphan receipt are intentionally
// global, keyed by opaque backend scope/object facts rather than an account.
func TestLivePurgeAccountRemovesProjectionAndRetainsRecoveryEvidence(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := seedLiveProjectionPurgeFixture(t, ctx, repository, logical); err != nil {
		t.Fatal(err)
	}
	// Both attachment secrets (the locator key and the wrap root, 0122) go
	// with the account's other secrets.
	for index, kind := range []string{"attachment_blob_locator_key", "attachment_blob_wrap_root"} {
		marker := byte(0xa0 + 2*index)
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_secrets(account_id,scope,secret_kind,secret_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key) VALUES($1,'account',$2,1,'aes-256-gcm+hkdf-sha256-envelope-v1',$3,$4,1,$5,$6)",
			liveAccount.String(), kind, bytes.Repeat([]byte{marker}, 12), bytes.Repeat([]byte{0x91}, 48), bytes.Repeat([]byte{marker + 1}, 12), bytes.Repeat([]byte{0x93}, 48)); err != nil {
			t.Fatalf("seed %s = %v", kind, err)
		}
	}
	var attachmentSecrets int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_secrets WHERE account_id=$1 AND secret_kind IN ('attachment_blob_locator_key','attachment_blob_wrap_root')", liveAccount.String()).Scan(&attachmentSecrets); err != nil || attachmentSecrets != 2 {
		t.Fatalf("attachment secrets before the purge = %d, %v; want 2", attachmentSecrets, err)
	}

	accountTables := liveProjectionPurgeTables()
	for _, table := range accountTables {
		var count int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil {
			t.Fatalf("seed %s = %v", table, err)
		}
		if count == 0 {
			t.Fatalf("seed %s has no target row", table)
		}
	}

	if _, err := repository.ApplyUserRecordWrite(ctx, liveAccount, userrecord.Write{OperationID: "erase-tenant-op", Kind: userrecord.KindTemplate,
		RecordID: "erase-tenant", Payload: []byte(`{}`), Device: liveDevice(t), Scope: userrecord.ScopeTenant}); err != nil {
		t.Fatal(err)
	}
	tenantTables := []string{"node_tenant_record_heads", "node_tenant_records", "node_tenant_record_operations"}
	for _, table := range tenantTables {
		if count := liveTableCount(t, repository, table); count == 0 {
			t.Fatalf("seed %s has no tenant row", table)
		}
	}

	if _, err := repository.PurgeAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PurgeAccount(ctx, liveAccount); err != nil {
		t.Fatalf("projection replay = %v", err)
	}
	for _, table := range tenantTables {
		if count := liveTableCount(t, repository, table); count != 0 {
			t.Fatalf("projection purge retained %d %s rows", count, table)
		}
	}
	for _, table := range accountTables {
		var count int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil {
			t.Fatalf("count %s = %v", table, err)
		}
		if count != 0 {
			t.Fatalf("projection purge retained %d target %s rows", count, table)
		}
	}
	assertLivePurgeGlobalEvidence(t, repository)

	if err := repository.PurgeSecretsAndRoot(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	if err := repository.PurgeSecretsAndRoot(ctx, liveAccount); err != nil {
		t.Fatalf("root replay = %v", err)
	}
	for _, table := range []string{"node_secrets", "node_logical_mailboxes", "node_accounts"} {
		var count int
		column := "account_id"
		if table == "node_accounts" {
			column = "id"
		}
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE "+column+"=$1", liveAccount.String()).Scan(&count); err != nil {
			t.Fatalf("count root %s = %v", table, err)
		}
		if count != 0 {
			t.Fatalf("root purge retained %d target %s rows", count, table)
		}
	}
	assertLivePurgeGlobalEvidence(t, repository)
}

func liveProjectionPurgeTables() []string {
	return []string{
		"node_client_sequences", "node_trust_head", "node_trust_commits", "node_pending_devices", "node_join_offers", "node_device_labels", "node_attachment_publishing_cleanup",
		"node_attachment_bindings", "node_attachment_blobs", "node_attachment_quota",
		"node_projection_outbox", "node_projection_changes", "node_search_revisions",
		"node_search_settings", "node_search_mailbox_overrides", "node_search_rebuilds", "node_search_applied", "node_ingest_hook_retries", "node_provider_authorization_replays",
		"node_projection_heads", "node_mailbox_credential_meta", "node_provider_session_configs", "node_draft_uploads", "node_draft_upload_chunks", "node_drafts",
		"node_notification_envelopes", "node_notification_publication_recipients", "node_notification_publications",
		"node_notification_watermarks", "node_mail_notification_watermarks", "node_notification_policy_defaults", "node_notification_mailbox_policies", "node_notification_policy_operations", "node_clients", "node_tombstones", "node_attachments",
		"node_memberships", "node_message_bodies", "node_messages", "node_threads",
		"node_provider_mailboxes", "node_operations", "node_follow_ups",
		"node_scheduled_jobs", "node_scheduled_job_operations", "node_scheduled_sends",
		"node_ingest_actions", "node_ingest_notification_suppressions", "node_notification_events", "node_notification_event_heads",
		"node_user_record_heads", "node_user_records", "node_user_record_operations",
		"node_rule_message_actions", "node_rule_runs",
		"node_snoozes", "node_snooze_folders",
		"node_conversation_object_heads", "node_conversation_objects", "node_conversation_object_operations",
		"node_departed_persons",
	}
}

func TestLivePurgeAccountCancellationRollbackAndClosedPoolFailClosed(t *testing.T) {
	t.Run("cancelled context leaves target untouched", func(t *testing.T) {
		repository, logical := liveRepository(t)
		if err := seedLiveProjectionPurgeFixture(t, context.Background(), repository, logical); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := repository.PurgeAccount(ctx, liveAccount); err == nil {
			t.Fatal("cancelled projection purge succeeded")
		}
		for _, table := range liveProjectionPurgeTables() {
			var count int
			if err := repository.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table+" WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil {
				t.Fatalf("cancelled count %s = %v", table, err)
			}
			if count != 1 {
				t.Fatalf("cancelled purge changed %s count=%d", table, count)
			}
		}
		assertLiveAccountRoot(t, repository, 1)
	})
	t.Run("failed final delete rolls back every earlier table", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		if err := seedLiveProjectionPurgeFixture(t, ctx, repository, logical); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, `CREATE FUNCTION fail_erase_operations_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'erase rollback marker'; END $$;
			CREATE TRIGGER fail_erase_operations_delete BEFORE DELETE ON node_operations FOR EACH ROW EXECUTE FUNCTION fail_erase_operations_delete()`); err != nil {
			t.Fatal(err)
		}
		err := func() error {
			_, err := repository.PurgeAccount(ctx, liveAccount)
			return err
		}()
		if err == nil || strings.Contains(err.Error(), "erase rollback marker") {
			t.Fatalf("rollback error leaked or succeeded: %v", err)
		}
		if _, err := repository.pool.Exec(ctx, "DROP TRIGGER fail_erase_operations_delete ON node_operations; DROP FUNCTION fail_erase_operations_delete()"); err != nil {
			t.Fatal(err)
		}
		for _, table := range liveProjectionPurgeTables() {
			var count int
			if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("rollback retained %s count=%d", table, count)
			}
		}
		assertLiveAccountRoot(t, repository, 1)
	})
	t.Run("closed pool returns a redacted failure", func(t *testing.T) {
		repository, _ := liveRepository(t)
		repository.Close()
		if _, err := repository.PurgeAccount(context.Background(), liveAccount); err == nil || strings.Contains(strings.ToLower(err.Error()), "connection") {
			t.Fatalf("closed pool error leaked or succeeded: %v", err)
		}
	})
}

func assertLiveAccountRoot(t *testing.T, repository *Repository, want int) {
	t.Helper()
	var count int
	if err := repository.pool.QueryRow(context.Background(), "SELECT count(*) FROM node_accounts WHERE id=$1", liveAccount.String()).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("account root count=%d, want %d", count, want)
	}
}

func seedLiveProjectionPurgeFixture(t *testing.T, ctx context.Context, repository *Repository, logical identity.LogicalMailboxID) error {
	t.Helper()
	// One real committed delta supplies the projection's FK graph. The explicit
	// inserts below cover the durable operational and attachment rows which a
	// single provider page need not create.
	logicalBytes := logical.Bytes()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		return err
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "erase-message", "erase-thread", "erase-raw", "erase", 0)); err != nil {
		return err
	}
	// Use the real notification outbox to ensure this fixture retains a
	// cryptographically valid frozen publication, recipient, and envelope.
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		return err
	}
	key := notification.PublicationKey{Account: liveAccount, Revision: 2}
	item := liveNotificationStoredEnvelope(t, liveAccount)
	if _, err := outbox.Prepare(ctx, key, func() (notification.PreparedBatch, error) {
		return livePrepared(key, item), nil
	}); err != nil {
		return err
	}
	account := liveAccount.String()
	bytes32 := bytes.Repeat([]byte{0x11}, 32)
	bytes16 := bytes.Repeat([]byte{0x22}, 16)
	bytes12 := bytes.Repeat([]byte{0x33}, 12)
	bytes48 := bytes.Repeat([]byte{0x44}, 48)
	statements := []struct {
		query string
		args  []any
	}{
		{"INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username) VALUES($1,$2,'gmail','fixture@example.test','fixture@example.test')", []any{account, logicalBytes}},
		{"INSERT INTO node_drafts(account_id,id,revision,updated_at) VALUES($1,'erase-draft',1,clock_timestamp())", []any{account}},
		// A draft upload with one chunk (0068).
		{"INSERT INTO node_draft_uploads(account_id,digest,total_bytes,created_at,expires_at) VALUES($1,$2,4,now(),now()+interval '24 hours')", []any{account, bytes32}},
		{"INSERT INTO node_draft_upload_chunks(account_id,digest,total_bytes,chunk_index,content) VALUES($1,$2,4,0,'\\x61626364'::bytea)", []any{account, bytes32}},
		{"INSERT INTO node_operations(account_id,id,digest,state) VALUES($1,'erase-operation',$2,'applied')", []any{account, bytes32}},
		// A pending reminder, the device operation that scheduled it, and a Send Later journal row.
		{"INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,'erase-follow-up-job',$2,'follow_up',clock_timestamp()+interval '1 hour',$3)", []any{account, logicalBytes, []byte(`{"follow_up_id":"erase-follow-up","draft_id":"drf_erase"}`)}},
		{"INSERT INTO node_scheduled_job_operations(account_id,idempotency_key,request_digest,device_id,job_id,result_state) VALUES($1,'erase-schedule',$2,'00000000-0000-4000-8000-000000000031','erase-follow-up-job','applied')", []any{account, bytes32}},
		{"INSERT INTO node_scheduled_sends(account_id,job_id,draft_id,sending_revision,state) VALUES($1,'erase-send-job','drf_erase',2,'sent')", []any{account}},
		// The platform's ingest, typed-push and synced-record rows.
		{"INSERT INTO node_ingest_actions(account_id,id,logical_mailbox,message_id,kind,destination_role,source) VALUES($1,'00000000-0000-4000-8000-000000000041',$2,'erase-message','move','junk','rules')", []any{account, logicalBytes}},
		{"INSERT INTO node_ingest_notification_suppressions(account_id,message_id,hook) VALUES($1,'erase-message','rules')", []any{account}},
		// A Node-run rule's decision and an existing-mail run.
		{"INSERT INTO node_rule_message_actions(account_id,logical_mailbox,message_id,action,rule_ids,state) VALUES($1,$2,'erase-message','moveToJunk','[\"erase-rule\"]','pending')", []any{account, logicalBytes}},
		{"INSERT INTO node_rule_runs(account_id,run_id,rule_id,matched) VALUES($1,'erase-run','erase-rule',1)", []any{account}},
		// A snooze and its account's Snoozed folder.
		{"INSERT INTO node_snoozes(account_id,job_id,logical_mailbox,thread_id,wake_at,message_refs,state) VALUES($1,'erase-snooze-job',$2,'erase-thread',clock_timestamp()+interval '1 hour','[{\"message_id\":\"erase-message\",\"rfc_message_id\":\"<erase@x>\"}]','active')", []any{account, logicalBytes}},
		{"INSERT INTO node_snooze_folders(account_id,logical_mailbox,folder_path) VALUES($1,$2,'Plainpost/Snoozed')", []any{account, logicalBytes}},
		{"INSERT INTO node_notification_event_heads(account_id,sequence) VALUES($1,1)", []any{account}},
		{"INSERT INTO node_notification_events(account_id,event_id,sequence,logical_mailbox,kind,thread_id,message_id,sender,subject) VALUES($1,'erase-event',1,$2,'follow_up_due','erase-thread','erase-message','Ada','Plans')", []any{account, logicalBytes}},
		{"INSERT INTO node_user_record_heads(account_id,revision) VALUES($1,1)", []any{account}},
		{"INSERT INTO node_user_records(account_id,kind,record_id,revision,payload,deleted,updated_by_device) VALUES($1,'rule','erase-rule',1,$2,false,'00000000-0000-4000-8000-000000000031')", []any{account, []byte(`{}`)}},
		{"INSERT INTO node_user_record_operations(account_id,operation_id,request_digest,kind,record_id,result_revision,result_deleted) VALUES($1,'erase-record-operation',$2,'rule','erase-rule',1,false)", []any{account, bytes32}},
		{"INSERT INTO node_tombstones(account_id,message_id,purge_at,provider_confirmed,retained_until) VALUES($1,'erase-message',clock_timestamp(),false,clock_timestamp()+interval '24 hours')", []any{account}},
		{"INSERT INTO node_clients(account_id,id,revision) VALUES($1,'00000000-0000-4000-8000-000000000031',1)", []any{account}},
		{"INSERT INTO node_notification_watermarks(account_id,client_id,logical_mailbox,provider_mailbox_id,epoch,watermark) VALUES($1,'00000000-0000-4000-8000-000000000031',$2,'inbox',1,1)", []any{account, logicalBytes}},
		// The search index settings and a queued rebuild (0081).
		{"INSERT INTO node_search_settings(account_id,body_index) VALUES($1,false)", []any{account}},
		{"INSERT INTO node_search_mailbox_overrides(account_id,logical_mailbox,body_index) VALUES($1,$2,true)", []any{account, logicalBytes}},
		// A mailbox credential's metadata (0120).
		{"INSERT INTO node_mailbox_credential_meta(account_id,logical_mailbox,provider,subject_address,subject_digest,grant_kind) VALUES($1,$2,'imap','ada@example.test',$3,'password')", []any{account, logicalBytes, bytes32}},
		{"INSERT INTO node_search_rebuilds(account_id,logical_mailbox,target) VALUES($1,$2,3)", []any{account, logicalBytes}},
		{"INSERT INTO node_ingest_hook_retries(account_id,logical_mailbox,hook,message_ids,next_attempt_at) VALUES($1,$2,'rules',ARRAY['m1'],clock_timestamp())", []any{account, logicalBytes}},
		{"INSERT INTO node_provider_authorization_replays(account_id,replay_digest,logical_mailbox,state,credential_digest) VALUES($1,decode(repeat('0a',32),'hex'),$2,'created',decode(repeat('0b',32),'hex'))", []any{account, logicalBytes}},
		{"INSERT INTO node_search_applied(account_id,logical_mailbox,scope) VALUES($1,$2,3)", []any{account, logicalBytes}},
		{"INSERT INTO node_notification_policy_defaults(account_id,mode,policy_version) VALUES($1,'rich_preview',1)", []any{account}},
		{"INSERT INTO node_notification_mailbox_policies(account_id,logical_mailbox,mode,policy_version) VALUES($1,$2,'generic',2)", []any{account, logicalBytes}},
		{"INSERT INTO node_notification_policy_operations(account_id,device_id,trust_epoch,idempotency_key,request_digest,clear_override,requested_mode,expected_version,result_mode,result_version,result_scope_version,result_override) VALUES($1,'00000000-0000-4000-8000-000000000031',1,'erase-policy-operation',$2,false,'generic',1,'generic',2,1,false)", []any{account, bytes32}},
		{"INSERT INTO node_client_sequences(account_id,client_id,node_id,trust_epoch,last_sequence) VALUES($1,'00000000-0000-4000-8000-000000000031','00000000-0000-4000-8000-000000000032',1,1)", []any{account}},
		{"INSERT INTO node_trust_head(singleton,account_id,node_id,state_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key) VALUES(true,$1,'00000000-0000-4000-8000-000000000032',1,'aes-256-gcm+hkdf-sha256-trust-head-envelope-v1',$2,$3,1,$4,$5)", []any{account, bytes.Repeat([]byte{0x58}, 12), bytes.Repeat([]byte{0x59}, 17), bytes.Repeat([]byte{0x68}, 12), bytes48}},
		{"INSERT INTO node_trust_commits(account_id,epoch,revision,commit_digest,commit_wire) VALUES($1,1,1,$2,$3)", []any{account, bytes32, []byte("commit")}},
		{"INSERT INTO node_join_offers(offer_id,account_id,creator_device_id,operator,offer_wire,mac_key,expires_at) VALUES(md5($1::uuid::text)::uuid,$1::uuid,'00000000-0000-4000-8000-000000000031',false,$2,$3,clock_timestamp()+interval '10 minutes')", []any{account, []byte("offer"), bytes32}},
		{"INSERT INTO node_pending_devices(offer_id,account_id,device_id,request_wire,request_mac,pending_wire,expires_at) VALUES(md5($1::uuid::text)::uuid,$1::uuid,'00000000-0000-4000-8000-000000000033',$2,$3,$4,clock_timestamp()+interval '5 minutes')", []any{account, []byte("request"), bytes32, []byte("pending")}},
		{"INSERT INTO node_device_labels(account_id,device_id,label) VALUES($1,'00000000-0000-4000-8000-000000000031','Erase Mac')", []any{account}},
		{"INSERT INTO node_attachment_orphan_cleanup(backend_kind,blob_id,backend_version,ciphertext_size) VALUES('filesystem',$1,'',84)", []any{bytes.Repeat([]byte{0xaa}, 32)}},
		{"INSERT INTO node_attachment_reconcile_cursors(scanner_scope,cursor) VALUES($1,$2)", []any{bytes.Repeat([]byte{0xbb}, 32), []byte("opaque-cursor")}},
		{"INSERT INTO node_cleanup_checkpoint(singleton,version,target_handle,deletion_generation,phase,result_digest,authentication_tag) VALUES(true,1,$1,1,'prepared',$2,$3)", []any{bytes.Repeat([]byte{0xcc}, 32), make([]byte, 32), bytes.Repeat([]byte{0xdd}, 32)}},
		{"INSERT INTO node_erase_journal(singleton,version,target_handle,deletion_generation,phase,repository_digest,result_digest,outer_result_digest,authentication_tag) VALUES(true,1,$1,1,'prepared',$2,$2,$2,$3)", []any{bytes.Repeat([]byte{0xee}, 32), make([]byte, 32), bytes.Repeat([]byte{0xff}, 32)}},
		{"INSERT INTO node_secret_key_state(singleton,state,active_version,active_check_nonce,active_check_ciphertext) VALUES(true,'stable',1,$1,$2)", []any{bytes12, bytes48}},
		{"INSERT INTO node_secrets(account_id,scope,secret_kind,secret_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key) VALUES($1,'account','node_signing_private_key',1,'aes-256-gcm+hkdf-sha256-envelope-v1',$2,$3,1,$4,$5)", []any{account, bytes.Repeat([]byte{0x90}, 12), bytes.Repeat([]byte{0x91}, 17), bytes.Repeat([]byte{0x92}, 12), bytes.Repeat([]byte{0x93}, 48)}},
	}
	for _, statement := range statements {
		if _, err := repository.pool.Exec(ctx, statement.query, statement.args...); err != nil {
			return err
		}
	}
	// Attachment quota integrity is a deferred cross-row invariant. Seed its
	// non-public blob and cached aggregate in one transaction, exactly as the
	// production attachment owner does.
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "INSERT INTO node_attachment_quota(account_id,limit_bytes,used_bytes,reserved_bytes) VALUES($1,104857600,4,0)", account); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "INSERT INTO node_attachment_blobs(account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state) VALUES($1,$2,$3,4,$4,84,1,1048576,$5,$6,$7,$8,'filesystem','','corrupt')", account, bytes32, bytes.Repeat([]byte{0x77}, 32), bytes.Repeat([]byte{0x88}, 32), bytes.Repeat([]byte{0x99}, 32), []byte{1, 2, 3, 4}, bytes12, bytes.Repeat([]byte{0x44}, 56)); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "INSERT INTO node_attachment_publishing_cleanup(account_id,blob_id,stage_id,publish_token) VALUES($1,$2,$3,$4)", account, bytes32, bytes16, bytes16); err != nil {
		return err
	}
	if err := repository.UpsertFollowUp(ctx, tx, FollowUp{AccountID: liveAccount, FollowUpID: "erase-follow-up", LogicalMailbox: logical, DraftID: "drf_erase",
		RFCMessageID: "<drf_erase@plainpost.local>", DueAt: time.Now().Add(time.Hour), JobID: "erase-follow-up-job"}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if _, err = repository.ApplyConversationObjectWrite(ctx, liveAccount, liveConversationPin(logical, "erase-person", "erase-pin-op")); err != nil {
		return err
	}
	// A departed person (0125): the erase takes the departed list too.
	_, err = repository.pool.Exec(ctx, "INSERT INTO node_departed_persons(account_id,person) VALUES($1,'erase-departed')", liveAccount.String())
	return err
}

func assertLivePurgeGlobalEvidence(t *testing.T, repository *Repository) {
	t.Helper()
	for _, table := range []string{"node_attachment_orphan_cleanup", "node_attachment_reconcile_cursors", "node_cleanup_checkpoint", "node_erase_journal", "node_secret_key_state", "node_schema_migrations"} {
		var count int
		if err := repository.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatalf("count retained %s = %v", table, err)
		}
		if count == 0 {
			t.Fatalf("purge removed required recovery evidence from %s", table)
		}
	}
}

// Account erasure with pending calendar work: projection purge removes every
// calendar projection, operation, invitation and sync row while fencing the
// retained connection roots; late worker/sync/credential effects with the old
// generation fail; the dedicated root phase removes secrets and histories.
func TestCalendarLiveEraseCascades(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	account := liveAccount.String()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	n, err := provider.NormalizeMIMEMessage(strings.NewReader(invitationRaw))
	if err != nil {
		t.Fatal(err)
	}
	delta := testDelta(logical, 1, "m", "t", "1", "body", 0)
	delta.Messages[0].Attachments = nil
	delta.Messages[0].From = []mail.Address{{Mailbox: "org@example.test"}}
	delta.Messages[0].To = []mail.Address{{Mailbox: "me@example.test"}}
	for _, p := range n.CalendarParts {
		delta.Messages[0].CalendarParts = append(delta.Messages[0].CalendarParts, mail.CalendarPart{Path: p.Path, Method: p.Method, ContentType: p.ContentType})
	}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	decoded, err := provider.DecodeCalendarParts(strings.NewReader(invitationRaw))
	if err != nil || len(decoded) != 1 {
		t.Fatalf("calendar part %d %v", len(decoded), err)
	}
	invitations := calendar.InvitationService{Store: repository, ParseInvitations: ical.ParseInvitations, MessageIdentity: repository.InvitationMessageIdentity}
	if _, err := invitations.IngestInvitation(ctx, liveAccount, "m", decoded[0].Bytes); err != nil {
		t.Fatal(err)
	}
	// Only trusted organizer updates queue reconciliation work.
	if err := repository.UpsertInvitations(ctx, liveAccount, "m", []calendar.Invitation{{ID: "erase-trusted", MessageID: "m", UID: "trusted-u", Organizer: "org@example.test", AttendeeAddress: "me@example.test", Method: "REQUEST", State: "actionable", Trusted: true}}); err != nil {
		t.Fatal(err)
	}

	connection := calendarLiveConnection(liveAccount)
	connection.SendingMailbox, connection.AttendeeAddress = logical, "me@example.test"
	if err := repository.PutConnection(ctx, connection, 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "cal", Connection: calendarConnection, ProviderID: "/cal/", Writable: true}
	if err := repository.PutCollections(ctx, liveAccount, calendarConnection, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	source := calendar.Resource{Account: liveAccount, Connection: calendarConnection, Calendar: "cal", Kind: "caldav", ProviderID: "/cal/event.ics", Revision: "etag-1", Data: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20260913T080000Z\r\nDTSTART:20260914T090000Z\r\nORGANIZER:mailto:org@example.test\r\nATTENDEE:mailto:me@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}
	event := calendar.Event{ID: "event-1", Key: calendar.EventKey{Account: liveAccount, Connection: calendarConnection, Calendar: "cal", ProviderID: source.ProviderID, UID: "u"}, Revision: source.Revision}
	if err := repository.PublishProjection(ctx, liveAccount, calendarConnection, 1, "cal", "", &calendar.Batch{Complete: true, Checkpoint: "cp-1", Resources: []calendar.Resource{source}}, time.Now(), []calendar.Event{event}); err != nil {
		t.Fatal(err)
	}
	linked := calendar.Invitation{ID: "erase-invite", MessageID: "m", UID: "u", Organizer: "org@example.test", AttendeeAddress: "me@example.test", Method: "REQUEST"}
	match, err := repository.ResolveInvitation(ctx, liveAccount, calendarConnection, linked)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.LinkInvitation(ctx, liveAccount, match, linked); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"INSERT INTO node_calendar_invitation_links(account_id,connection_id,calendar_id,invitation_id,message_id,event_id,invitation) VALUES($1,$2,'cal','erase-invite','m','event-1','invitation')",
		"INSERT INTO node_calendar_sync_staging(account_id,connection_id,calendar_id,generation,provider_id,resource) VALUES($1,$2,'cal',1,'/staging','uncommitted')",
	} {
		if _, err := repository.pool.Exec(ctx, statement, account, string(calendarConnection)); err != nil {
			t.Fatal(err)
		}
	}
	// Pending work: one dispatched provider write, plus a repeated-click alias.
	op := calendarLiveResponse(liveAccount, "erase-op", "accepted")
	if _, err := repository.BeginOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	click := calendarLiveResponse(liveAccount, "erase-click", "accepted")
	if _, err := repository.BeginOperation(ctx, click); err != nil {
		t.Fatal(err)
	}
	claimed, err := repository.ClaimPending(ctx, "erase-worker", time.Now())
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim %v %v", claimed, err)
	}
	inFlight := claimed[0].Receipt
	inFlight.Calendar = "in_flight"
	if err := repository.AdvanceOperation(ctx, liveAccount, "erase-op", claimed[0].Receipt, inFlight); err != nil {
		t.Fatal(err)
	}
	// Setup and disconnect histories on other connection UUIDs.
	setupConnection := calendar.ConnectionID("10000000-0000-4000-8000-0000000000e1")
	setup := calendar.SetupRecord{Account: liveAccount, OperationID: "erase-setup", Connection: setupConnection, Generation: 1, TrustEpoch: 1, Digest: sha256.Sum256([]byte("erase-setup")), State: "pending"}
	if _, err := repository.BeginCalendarSetup(ctx, setup, calendar.Connection{Account: liveAccount, ID: setupConnection, Generation: 1, Kind: "google", Delivery: "google", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	disconnectedConnection := calendarLiveConnection(liveAccount)
	disconnectedConnection.ID = "10000000-0000-4000-8000-0000000000e2"
	if err := repository.PutConnection(ctx, disconnectedConnection, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.DisconnectCalendar(ctx, calendar.SetupRecord{Account: liveAccount, OperationID: "erase-disconnect", Connection: disconnectedConnection.ID, ExpectedGeneration: 1, Generation: 2, TrustEpoch: 1, Digest: sha256.Sum256([]byte("erase-disconnect"))}); err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.NewPostgresSecretStore(ctx, repository.pool, calendarKeySource{secrets.KeySet{CurrentVersion: 1, Current: [32]byte{9}}}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Close()
	credential, err := secrets.NewCalendarGenerationSecretRef(liveAccount, uuid.MustParse(string(calendarConnection)), 1, secrets.SecretKindCalendarPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Put(ctx, credential, []byte("erase fixture credential")); err != nil {
		t.Fatal(err)
	}

	projectionTables := []string{"node_calendar_operations", "node_calendar_operation_aliases", "node_calendar_collections", "node_calendar_resources", "node_calendar_events", "node_calendar_invitation_links", "node_calendar_sync_staging", "node_calendar_sync_generations", "node_calendar_invitations", "node_calendar_invitation_jobs", "node_mail_calendar_parts", "node_calendar_uid_index", "node_calendar_invitation_events", "node_mail_calendar_discovery"}
	rootTables := []string{"node_calendar_connections", "node_calendar_setup", "node_calendar_disconnect", "node_secrets"}
	count := func(table string) int {
		t.Helper()
		var n int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", account).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	for _, table := range append(append([]string{}, projectionTables...), rootTables...) {
		if count(table) == 0 {
			t.Fatalf("fixture did not seed %s", table)
		}
	}

	for replay := 0; replay < 2; replay++ {
		if _, err := repository.PurgeAccount(ctx, liveAccount); err != nil {
			t.Fatalf("projection purge %d: %v", replay, err)
		}
	}
	for _, table := range projectionTables {
		if n := count(table); n != 0 {
			t.Errorf("projection purge retained %d %s rows", n, table)
		}
	}
	rows, err := repository.pool.Query(ctx, "SELECT id,generation,enabled,endpoint,username,attendee_address,sending_mailbox IS NULL FROM node_calendar_connections WHERE account_id=$1 ORDER BY id", account)
	if err != nil {
		t.Fatal(err)
	}
	fenced := map[string]uint64{}
	for rows.Next() {
		var id, endpoint, username, attendee string
		var generation uint64
		var enabled, noMailbox bool
		if err := rows.Scan(&id, &generation, &enabled, &endpoint, &username, &attendee, &noMailbox); err != nil {
			t.Fatal(err)
		}
		if enabled || endpoint != "" || username != "" || attendee != "" || !noMailbox {
			t.Errorf("connection %s retained credential-facing configuration or stayed enabled", id)
		}
		fenced[id] = generation
	}
	rows.Close()
	if fenced[string(calendarConnection)] != 2 || fenced[string(setupConnection)] != 2 || fenced[string(disconnectedConnection.ID)] != 2 {
		t.Fatalf("erase fence generations = %v", fenced)
	}

	// Late effects that were in flight when erasure started.
	confirmed := inFlight
	confirmed.Calendar = "confirmed"
	if err := repository.AdvanceOperation(ctx, liveAccount, "erase-op", inFlight, confirmed); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Errorf("late provider settle: %v", err)
	}
	if err := repository.CommitBatch(ctx, liveAccount, calendarConnection, 1, "cal", calendar.Batch{Complete: true, Checkpoint: "late", Resources: []calendar.Resource{source}}); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Errorf("late sync page: %v", err)
	}
	if err := repository.PutCollections(ctx, liveAccount, calendarConnection, 1, []calendar.Collection{col}); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Errorf("late catalog: %v", err)
	}
	if _, err := repository.BeginOperation(ctx, calendarLiveResponse(liveAccount, "erase-late-op", "declined")); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Errorf("late admission: %v", err)
	}
	if err := repository.AdvanceCalendarSetup(ctx, setup, "pending", "in_flight"); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Errorf("late setup exchange: %v", err)
	}
	if err := keys.Put(ctx, credential, []byte("late refresh")); !errors.Is(err, secrets.ErrConflict) {
		t.Errorf("late credential refresh: %v", err)
	}
	if claimed, err := repository.ClaimPending(ctx, "erase-worker-2", time.Now().Add(24*time.Hour)); err != nil || len(claimed) != 0 {
		t.Errorf("erased work claimable: %v %v", claimed, err)
	}
	for _, table := range projectionTables {
		if n := count(table); n != 0 {
			t.Errorf("late effect resurrected %d %s rows", n, table)
		}
	}

	for replay := 0; replay < 2; replay++ {
		if err := repository.PurgeSecretsAndRoot(ctx, liveAccount); err != nil {
			t.Fatalf("root purge %d: %v", replay, err)
		}
	}
	for _, table := range append(append([]string{}, projectionTables...), rootTables...) {
		if n := count(table); n != 0 {
			t.Errorf("root purge retained %d %s rows", n, table)
		}
	}
	if _, err := keys.Get(ctx, credential); !errors.Is(err, secrets.ErrNotFound) {
		t.Errorf("erased credential readable: %v", err)
	}
}
