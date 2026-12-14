-- Content seal format 0x02 (contentseal; crypto-ops hygiene design §2.2, O1 A):
-- every sealed value carries its key scope, u8(kind) ‖ lp(scope ID), after the
-- key version. Only the tenant scope is written (kind 0x00, empty ID), so a
-- value's overhead grows from 49 to 54 bytes; the key version stays at bytes
-- 2–9, so the backfill's and the reseal trigger's version reads are unchanged.
-- Every check that restates the overhead is restated with 54.
--
-- Not expand, and with no reader for the 0x01 format: the cutover erases the
-- Node, so no 0x01 value exists. A database that still holds one fails the
-- equality checks below instead of carrying two formats.
ALTER TABLE node_message_bodies
  DROP CONSTRAINT node_message_bodies_body_sealed_bound,
  DROP CONSTRAINT node_message_bodies_html_sealed_bound,
  DROP CONSTRAINT node_message_bodies_list_unsubscribe_sealed_check,
  DROP CONSTRAINT node_message_bodies_list_unsubscribe_post_sealed_check,
  ADD CONSTRAINT node_message_bodies_body_sealed_bound CHECK (body_sealed IS NULL OR octet_length(body_sealed) <= 1048576+54),
  ADD CONSTRAINT node_message_bodies_html_sealed_bound CHECK (html_body_sealed IS NULL OR octet_length(html_body_sealed) <= 1048576+54),
  ADD CONSTRAINT node_message_bodies_list_unsubscribe_sealed_check CHECK (list_unsubscribe_sealed IS NULL OR octet_length(list_unsubscribe_sealed) BETWEEN 1+54 AND 4096+54),
  ADD CONSTRAINT node_message_bodies_list_unsubscribe_post_sealed_check CHECK (list_unsubscribe_post_sealed IS NULL OR octet_length(list_unsubscribe_post_sealed) BETWEEN 1+54 AND 4096+54);

ALTER TABLE node_drafts
  DROP CONSTRAINT node_drafts_markdown_within_draft_cap,
  DROP CONSTRAINT node_drafts_body_sealed_bound,
  DROP CONSTRAINT node_drafts_markdown_sealed_bound,
  DROP CONSTRAINT node_drafts_rfc5322_sealed_segments,
  ADD CONSTRAINT node_drafts_markdown_within_draft_cap
    CHECK (COALESCE(octet_length(markdown_body), octet_length(markdown_body_sealed)-54) IS NULL
      OR COALESCE(octet_length(markdown_body), octet_length(markdown_body_sealed)-54) + COALESCE(rfc5322_bytes, octet_length(rfc5322)) <= 184320
      OR COALESCE(octet_length(markdown_body), octet_length(markdown_body_sealed)-54) <= 98304),
  ADD CONSTRAINT node_drafts_body_sealed_bound CHECK (body_sealed IS NULL OR octet_length(body_sealed) <= 1048576+54),
  ADD CONSTRAINT node_drafts_markdown_sealed_bound CHECK (markdown_body_sealed IS NULL OR octet_length(markdown_body_sealed) <= 1048576+54),
  ADD CONSTRAINT node_drafts_rfc5322_sealed_segments CHECK (rfc5322_sealed IS NULL OR octet_length(rfc5322_sealed) = rfc5322_bytes + 54*ceil(rfc5322_bytes/524288.0));

ALTER TABLE node_draft_upload_chunks
  DROP CONSTRAINT node_draft_upload_chunks_length,
  ADD CONSTRAINT node_draft_upload_chunks_length CHECK (
    (content_sealed IS NULL AND octet_length(content) = LEAST(524288::bigint, total_bytes - chunk_index::bigint * 524288))
    OR (octet_length(content) = 0 AND octet_length(content_sealed) = LEAST(524288::bigint, total_bytes - chunk_index::bigint * 524288) + 54));

ALTER TABLE node_operations
  DROP CONSTRAINT node_operations_canonical,
  ADD CONSTRAINT node_operations_canonical CHECK (
    (canonical_bytes IS NULL OR octet_length(canonical_bytes) BETWEEN 1 AND 262144)
    AND (canonical_sealed IS NULL OR octet_length(canonical_sealed) BETWEEN 1+54 AND 262144+54)
    AND (canonical_bytes IS NULL OR canonical_sealed IS NULL));

ALTER TABLE node_user_records
  DROP CONSTRAINT node_user_records_payload_sealed_bound,
  ADD CONSTRAINT node_user_records_payload_sealed_bound CHECK (payload_sealed IS NULL OR octet_length(payload_sealed) BETWEEN 2+54 AND 65536+54);

ALTER TABLE node_tenant_records
  DROP CONSTRAINT node_tenant_records_payload_sealed_check,
  ADD CONSTRAINT node_tenant_records_payload_sealed_check CHECK (payload_sealed IS NULL OR octet_length(payload_sealed) BETWEEN 2+54 AND 65536+54);

ALTER TABLE node_notification_events
  DROP CONSTRAINT node_notification_events_preview_sealed_bound,
  ADD CONSTRAINT node_notification_events_preview_sealed_bound CHECK (preview_sealed IS NULL OR octet_length(preview_sealed) <= 240+54);
