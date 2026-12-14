-- Bound all wire-derived scalar values to their documented unsigned-64 and
-- byte limits. The projection deliberately retains message metadata after a
-- body purge, so tombstones have independently bounded retention.
ALTER TABLE node_provider_mailboxes
  ADD CONSTRAINT node_provider_epoch_u64 CHECK (epoch <= 18446744073709551615),
  ADD CONSTRAINT node_provider_projection_revision_u64 CHECK (projection_revision <= 18446744073709551615),
  ADD CONSTRAINT node_provider_cursor_bytes CHECK (octet_length(cursor) <= 512);
ALTER TABLE node_attachments
  ADD CONSTRAINT node_attachment_size_u64 CHECK (size <= 18446744073709551615);
ALTER TABLE node_drafts
  ADD CONSTRAINT node_draft_revision_u64 CHECK (revision <= 18446744073709551615),
  ADD CONSTRAINT node_draft_subject_bytes CHECK (octet_length(subject) <= 1048576),
  ADD CONSTRAINT node_draft_body_bytes CHECK (octet_length(body) <= 1048576);
ALTER TABLE node_operations
  ADD CONSTRAINT node_operation_result_bytes CHECK (octet_length(result) <= 1048576);
ALTER TABLE node_notification_watermarks
  ADD CONSTRAINT node_watermark_u64 CHECK (watermark <= 18446744073709551615);
ALTER TABLE node_clients
  ADD CONSTRAINT node_client_revision_u64 CHECK (revision <= 18446744073709551615);
ALTER TABLE node_message_bodies
  ADD CONSTRAINT node_message_body_bytes CHECK (octet_length(body) <= 1048576);
ALTER TABLE node_tombstones
  ADD COLUMN created_at TIMESTAMPTZ NOT NULL DEFAULT now();
UPDATE node_tombstones
  SET retained_until = purge_at + interval '30 days'
  WHERE retained_until IS NULL;
ALTER TABLE node_tombstones
  ALTER COLUMN retained_until SET NOT NULL,
  ADD CONSTRAINT node_tombstone_message_id_bytes CHECK (octet_length(message_id) BETWEEN 1 AND 512),
  ADD CONSTRAINT node_tombstone_confirmed_due CHECK (NOT provider_confirmed OR purge_at <= created_at + interval '24 hours'),
  ADD CONSTRAINT node_tombstone_retention_bounds CHECK (retained_until >= purge_at AND retained_until <= purge_at + interval '90 days');
