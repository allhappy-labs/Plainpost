package postgres

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

// NewEraseJournal keeps the PostgreSQL pool private while exposing the
// account-bound lifecycle journal to the production operation graph.
func (r *Repository) NewEraseJournal(ctx context.Context) (lifecycle.EraseJournal, error) {
	if r == nil || r.pool == nil {
		return nil, lifecycle.ErrUnavailable
	}
	return lifecycle.NewPostgresEraseJournal(ctx, r.pool)
}

// PurgeAccount removes only the account-scoped projection and operational
// rows. It intentionally retains node_secrets and the empty account root for
// the following dedicated secrets phase, and never touches either erase
// journal. Every statement is account-bound and runs atomically.
func (r *Repository) PurgeAccount(ctx context.Context, account identity.AccountID) ([32]byte, error) {
	if r == nil || r.pool == nil || ctx == nil || ctx.Err() != nil || account.IsZero() {
		return [32]byte{}, errors.New("node projection purge is unavailable")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return [32]byte{}, errors.New("node projection purge is unavailable")
	}
	defer tx.Rollback(ctx)
	// A large account's purge takes long: no statement timeout (PG-3).
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return [32]byte{}, errors.New("node projection purge is unavailable")
	}
	var installed string
	if err := tx.QueryRow(ctx, "SELECT id FROM node_accounts FOR UPDATE").Scan(&installed); err != nil || installed != account.String() {
		return [32]byte{}, errors.New("node projection purge is unavailable")
	}
	// Retain the connection root for the dedicated secret-erasure phase, but
	// fence workers and remove credential-facing configuration before projection purge.
	if _, err := tx.Exec(ctx, "UPDATE node_calendar_connections SET generation=CASE WHEN enabled THEN generation+1 ELSE generation END,enabled=false,endpoint='',username='',attendee_address='',sending_mailbox=NULL WHERE account_id=$1", account.String()); err != nil {
		return [32]byte{}, errors.New("node projection purge is unavailable")
	}
	for _, table := range []string{
		"node_calendar_operations", "node_calendar_collections",
		"node_client_sequences", "node_central_link", "node_central_link_sync", "node_push_tokens", "node_trust_head", "node_trust_commits", "node_pending_devices", "node_join_offers", "node_device_labels", "node_attachment_publishing_cleanup",
		"node_attachment_bindings", "node_attachment_blobs",
		"node_attachment_quota", "node_projection_outbox", "node_projection_changes", "node_search_revisions",
		"node_recovery_confirmations", "node_search_applied", "node_search_rebuilds", "node_search_mailbox_overrides", "node_search_settings",
		"node_projection_heads", "node_mailbox_credential_meta", "node_provider_session_configs", "node_draft_upload_chunks", "node_draft_uploads", "node_drafts", "node_notification_policy_operations", "node_mail_notification_watermarks", "node_notification_mailbox_policies", "node_notification_policy_defaults", "node_user_record_operations", "node_user_records", "node_user_record_heads", "node_conversation_object_operations", "node_conversation_objects", "node_conversation_object_heads", "node_departed_persons", "node_scheduled_job_operations", "node_scheduled_jobs", "node_scheduled_sends", "node_follow_ups", "node_snoozes", "node_snooze_folders", "node_ingest_actions", "node_ingest_notification_suppressions", "node_ingest_hook_retries", "node_provider_authorization_replays", "node_rule_message_actions", "node_rule_runs",
		"node_notification_events", "node_notification_event_heads", "node_notification_envelopes", "node_notification_publication_recipients", "node_notification_publications",
		"node_clients", "node_tombstones", "node_removed_logical_mailboxes", "node_operation_move_messages", "node_attachments", "node_memberships", "node_message_bodies",
		"node_messages", "node_threads", "node_provider_mailboxes", "node_operations",
	} {
		if _, err := tx.Exec(ctx, "DELETE FROM "+table+" WHERE account_id=$1", account.String()); err != nil {
			return [32]byte{}, errors.New("node projection purge is unavailable")
		}
	}
	// The activity log (0124) is append-only: erase is one of the two deletes its
	// trigger lets through.
	if _, err := tx.Exec(ctx, "SET LOCAL plainpost.activity_purge = 'on'"); err != nil {
		return [32]byte{}, errors.New("node projection purge is unavailable")
	}
	if _, err := tx.Exec(ctx, "DELETE FROM node_activity WHERE account_id=$1", account.String()); err != nil {
		return [32]byte{}, errors.New("node projection purge is unavailable")
	}
	// Tenant-scope records (0105): the installed account is its tenant's only
	// member, so its erase takes the tenant's records too.
	for _, table := range []string{"node_tenant_record_operations", "node_tenant_records", "node_tenant_record_heads"} {
		if _, err := tx.Exec(ctx, "DELETE FROM "+table+" WHERE tenant_id=plainpost_current_tenant()"); err != nil {
			return [32]byte{}, errors.New("node projection purge is unavailable")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return [32]byte{}, errors.New("node projection purge is unavailable")
	}
	return sha256.Sum256([]byte("Plainpost.SyncNodeProjectionPurged.v1")), nil
}

// PurgeSecretsAndRoot is the dedicated final database phase. It first removes
// every encrypted account/mailbox secret, then the now-unreferenced mailbox
// roots and account root. Singleton key state and both crash journals remain.
func (r *Repository) PurgeSecretsAndRoot(ctx context.Context, account identity.AccountID) error {
	if r == nil || r.pool == nil || ctx == nil || ctx.Err() != nil || account.IsZero() {
		return errors.New("node secret purge is unavailable")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return errors.New("node secret purge is unavailable")
	}
	defer tx.Rollback(ctx)
	var installed string
	if err := tx.QueryRow(ctx, "SELECT id FROM node_accounts FOR UPDATE").Scan(&installed); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return errors.New("node secret purge is unavailable")
		}
		var remaining int
		if err := tx.QueryRow(ctx, "SELECT (SELECT count(*) FROM node_secrets WHERE account_id=$1)+(SELECT count(*) FROM node_logical_mailboxes WHERE account_id=$1)", account.String()).Scan(&remaining); err != nil || remaining != 0 {
			return errors.New("node secret purge is unavailable")
		}
		return tx.Commit(ctx)
	} else if installed != account.String() {
		return errors.New("node secret purge is unavailable")
	}
	for _, table := range []string{"node_secrets", "node_calendar_connections", "node_logical_mailboxes", "node_accounts"} {
		column := "account_id"
		if table == "node_accounts" {
			column = "id"
		}
		if _, err := tx.Exec(ctx, "DELETE FROM "+table+" WHERE "+column+"=$1", account.String()); err != nil {
			return errors.New("node secret purge is unavailable")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return errors.New("node secret purge is unavailable")
	}
	return nil
}
