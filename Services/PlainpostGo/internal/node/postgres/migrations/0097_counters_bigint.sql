-- Node counters and provider coordinates become BIGINT.
--
-- Under row-level security PostgreSQL uses a predicate as an index condition
-- only when its operator function is LEAKPROOF; the numeric comparison
-- functions are not, the int8 ones are. Every range or equality predicate on
-- a NUMERIC(20,0) column of a tenant table was therefore a filter applied
-- after reading the whole (tenant_id, account_id) index prefix: the deltas
-- long-poll re-arm (revision > $2 AND revision <= $3) read an account's entire
-- change log to return nothing. With BIGINT these predicates are index
-- conditions.
--
-- Every value converted here provably fits in BIGINT: revisions, epochs,
-- generations, key versions, watermarks and the attachment size are Node
-- counters or byte counts that start at 0 or 1 and grow by one (or by bytes),
-- IMAP UIDVALIDITY, failure and attempt counts are 32-bit, and a CONDSTORE
-- mod-sequence is at most 2^63-1 (RFC 7162). The Go side refuses a value above
-- 2^63-1 before it reaches SQL. The rows' existing CHECK constraints keep
-- their lower bounds; the separate upper-bound-only constraints are dropped
-- because BIGINT is the bound now.
--
-- Not converted: account-trust epochs (node_client_sequences.trust_epoch,
-- node_operations.signer_trust_epoch, node_calendar_setup.trust_epoch,
-- node_calendar_disconnect.trust_epoch,
-- node_notification_policy_operations.trust_epoch) and signed-request
-- sequences (node_client_sequences.last_sequence). Their wire contract
-- (account-v1 PositiveUInt64, node-session-v1 sequence 1...UInt64.max) admits
-- the full unsigned range and they are only read by equality on a primary key
-- or carried along, never range-scanned.
--
-- Cost: each table below is rewritten once (one ALTER TABLE per table, all of
-- its columns together) under an ACCESS EXCLUSIVE lock, with its indexes
-- rebuilt. node_projection_changes_retention is dropped first: it has exactly
-- the primary key's columns, so it was a second copy every insert maintained
-- and the rewrite would otherwise rebuild it too. The foreign keys onto
-- node_provider_mailboxes(epoch) are dropped and re-added around the rewrite
-- (a numeric column cannot reference a bigint one), which re-validates them
-- with one anti-join each.

DROP INDEX node_projection_changes_retention;

ALTER TABLE node_memberships DROP CONSTRAINT node_memberships_provider_fk;
ALTER TABLE node_notification_watermarks DROP CONSTRAINT node_watermark_provider_fk;
ALTER TABLE node_drafts DROP CONSTRAINT node_drafts_provider_fk;
ALTER TABLE node_drafts DROP CONSTRAINT node_drafts_previous_provider_fk;
ALTER TABLE node_projection_changes DROP CONSTRAINT node_projection_changes_account_id_logical_mailbox_provide_fkey;
ALTER TABLE node_provider_mailbox_roles DROP CONSTRAINT node_provider_mailbox_roles_account_id_logical_mailbox_pro_fkey;
ALTER TABLE node_skipped_messages DROP CONSTRAINT node_skipped_messages_account_id_logical_mailbox_provider__fkey;

-- Mail sync and projection.
ALTER TABLE node_provider_mailboxes
  DROP CONSTRAINT node_provider_epoch_u64,
  DROP CONSTRAINT node_provider_projection_revision_u64,
  ALTER COLUMN epoch TYPE bigint,
  ALTER COLUMN projection_revision TYPE bigint,
  ALTER COLUMN failure_count TYPE bigint,
  ALTER COLUMN observed_uid_validity TYPE bigint;
ALTER TABLE node_memberships
  ALTER COLUMN epoch TYPE bigint,
  ALTER COLUMN mod_sequence TYPE bigint;
ALTER TABLE node_projection_changes
  ALTER COLUMN revision TYPE bigint,
  ALTER COLUMN provider_epoch TYPE bigint;
ALTER TABLE node_projection_heads
  ALTER COLUMN revision TYPE bigint,
  ALTER COLUMN earliest_retained_revision TYPE bigint;
ALTER TABLE node_projection_outbox ALTER COLUMN revision TYPE bigint;
ALTER TABLE node_search_revisions ALTER COLUMN revision TYPE bigint;
ALTER TABLE node_provider_mailbox_roles ALTER COLUMN provider_epoch TYPE bigint;
ALTER TABLE node_skipped_messages ALTER COLUMN epoch TYPE bigint;
ALTER TABLE node_logical_mailboxes ALTER COLUMN authority_epoch TYPE bigint;
ALTER TABLE node_provider_imports ALTER COLUMN generation TYPE bigint;
ALTER TABLE node_mail_notification_watermarks ALTER COLUMN revision TYPE bigint;
ALTER TABLE node_notification_watermarks
  DROP CONSTRAINT node_watermark_u64,
  ALTER COLUMN epoch TYPE bigint,
  ALTER COLUMN watermark TYPE bigint;
ALTER TABLE node_operations
  ALTER COLUMN attempt TYPE bigint,
  ALTER COLUMN authority_epoch TYPE bigint,
  ALTER COLUMN provider_epoch TYPE bigint,
  ALTER COLUMN move_target_provider_epoch TYPE bigint,
  ALTER COLUMN draft_expected_revision TYPE bigint,
  ALTER COLUMN draft_append_provider_epoch TYPE bigint;
ALTER TABLE node_drafts
  DROP CONSTRAINT node_draft_revision_u64,
  ALTER COLUMN revision TYPE bigint,
  ALTER COLUMN provider_epoch TYPE bigint,
  ALTER COLUMN previous_provider_epoch TYPE bigint;
ALTER TABLE node_clients
  DROP CONSTRAINT node_client_revision_u64,
  ALTER COLUMN revision TYPE bigint;
ALTER TABLE node_attachments
  DROP CONSTRAINT node_attachment_size_u64,
  ALTER COLUMN size TYPE bigint;
ALTER TABLE node_scheduled_sends ALTER COLUMN sending_revision TYPE bigint;

-- Calendar generations, revisions and the iCalendar SEQUENCE (already bounded
-- to 2^53-1).
ALTER TABLE node_calendar_connections ALTER COLUMN generation TYPE bigint;
ALTER TABLE node_calendar_disconnect ALTER COLUMN generation TYPE bigint;
ALTER TABLE node_calendar_operations ALTER COLUMN connection_generation TYPE bigint;
ALTER TABLE node_calendar_setup
  ALTER COLUMN expected_generation TYPE bigint,
  ALTER COLUMN generation TYPE bigint;
ALTER TABLE node_calendar_sync_generations
  ALTER COLUMN connection_generation TYPE bigint,
  ALTER COLUMN revision TYPE bigint;
ALTER TABLE node_calendar_sync_staging ALTER COLUMN generation TYPE bigint;
ALTER TABLE node_calendar_invitation_events ALTER COLUMN sequence TYPE bigint;

-- Node-local key versions and secret revisions.
ALTER TABLE node_secret_key_state
  ALTER COLUMN active_version TYPE bigint,
  ALTER COLUMN target_version TYPE bigint;
ALTER TABLE node_secrets
  ALTER COLUMN key_version TYPE bigint,
  ALTER COLUMN secret_revision TYPE bigint;
ALTER TABLE node_installation_state ALTER COLUMN key_version TYPE bigint;
ALTER TABLE node_trust_head ALTER COLUMN key_version TYPE bigint;
ALTER TABLE node_central_link ALTER COLUMN key_version TYPE bigint;
ALTER TABLE node_content_seal_state ALTER COLUMN key_version TYPE bigint;

ALTER TABLE node_memberships ADD CONSTRAINT node_memberships_provider_fk
  FOREIGN KEY (tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch)
  REFERENCES node_provider_mailboxes(tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch) ON DELETE RESTRICT;
ALTER TABLE node_notification_watermarks ADD CONSTRAINT node_watermark_provider_fk
  FOREIGN KEY (tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch)
  REFERENCES node_provider_mailboxes(tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch) ON DELETE CASCADE;
ALTER TABLE node_drafts ADD CONSTRAINT node_drafts_provider_fk
  FOREIGN KEY (tenant_id, account_id, logical_mailbox, provider_mailbox_id, provider_epoch)
  REFERENCES node_provider_mailboxes(tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch) ON DELETE RESTRICT;
ALTER TABLE node_drafts ADD CONSTRAINT node_drafts_previous_provider_fk
  FOREIGN KEY (tenant_id, account_id, logical_mailbox, previous_provider_mailbox_id, previous_provider_epoch)
  REFERENCES node_provider_mailboxes(tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch) ON DELETE RESTRICT;
ALTER TABLE node_projection_changes ADD CONSTRAINT node_projection_changes_provider_fk
  FOREIGN KEY (tenant_id, account_id, logical_mailbox, provider_mailbox_id, provider_epoch)
  REFERENCES node_provider_mailboxes(tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch) ON DELETE RESTRICT;
ALTER TABLE node_provider_mailbox_roles ADD CONSTRAINT node_provider_mailbox_roles_provider_fk
  FOREIGN KEY (tenant_id, account_id, logical_mailbox, provider_mailbox_id, provider_epoch)
  REFERENCES node_provider_mailboxes(tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch) ON DELETE CASCADE;
ALTER TABLE node_skipped_messages ADD CONSTRAINT node_skipped_messages_provider_fk
  FOREIGN KEY (tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch)
  REFERENCES node_provider_mailboxes(tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch) ON DELETE CASCADE;

-- Changing a column's type discards its planner statistics, and a rewrite is
-- not a modification autoanalyze counts, so a populated table is analyzed now
-- (a sample of at most 30,000 rows each). Empty tables are left to
-- autoanalyze, as in 0096.
DO $$
DECLARE
  name text;
BEGIN
  FOR name IN
    SELECT c.relname FROM pg_class AS c
    WHERE c.relnamespace = to_regnamespace(current_schema()) AND c.relkind = 'r' AND c.reltuples > 0
      AND c.relname IN ('node_provider_mailboxes', 'node_memberships', 'node_projection_changes', 'node_projection_heads',
        'node_projection_outbox', 'node_search_revisions', 'node_provider_mailbox_roles', 'node_skipped_messages',
        'node_logical_mailboxes', 'node_provider_imports', 'node_mail_notification_watermarks', 'node_notification_watermarks',
        'node_operations', 'node_drafts', 'node_clients', 'node_attachments', 'node_scheduled_sends',
        'node_calendar_connections', 'node_calendar_disconnect', 'node_calendar_operations', 'node_calendar_setup',
        'node_calendar_sync_generations', 'node_calendar_sync_staging', 'node_calendar_invitation_events',
        'node_secret_key_state', 'node_secrets', 'node_installation_state', 'node_trust_head', 'node_central_link',
        'node_content_seal_state')
    ORDER BY c.relname
  LOOP
    EXECUTE format('ANALYZE %I', name);
  END LOOP;
END
$$;
