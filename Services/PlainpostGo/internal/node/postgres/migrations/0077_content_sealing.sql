-- Content sealing (P0-4, spec §7.1). Each content column gains a sealed twin
-- (contentseal: XChaCha20-Poly1305 under the tenant data key, 49 bytes of
-- overhead per envelope). New writes leave the plaintext column empty or NULL
-- and store the envelope; reads prefer the envelope and fall back to the
-- plaintext a row written before this migration still holds. Headers, dates
-- and the body search index (node_messages.search_document) stay readable.
--
-- Not expand: a binary that predates this migration would read a sealed body
-- as empty, so it must refuse the schema. Every check that named a plaintext
-- column is dropped by name and restated in full; none is dropped outright.
-- Restated and new checks are added NOT VALID, then validated.

-- Message bodies.
ALTER TABLE node_message_bodies ADD COLUMN body_sealed bytea, ADD COLUMN html_body_sealed bytea;
ALTER TABLE node_message_bodies
  DROP CONSTRAINT node_message_bodies_text_value,
  DROP CONSTRAINT node_message_bodies_html_value,
  ADD CONSTRAINT node_message_bodies_text_value CHECK ((text_state='complete') OR (body='' AND body_sealed IS NULL)) NOT VALID,
  ADD CONSTRAINT node_message_bodies_html_value CHECK ((html_state='complete') = (html_body IS NOT NULL OR html_body_sealed IS NOT NULL)) NOT VALID,
  ADD CONSTRAINT node_message_bodies_body_sealed_only CHECK (body_sealed IS NULL OR body='') NOT VALID,
  ADD CONSTRAINT node_message_bodies_html_sealed_only CHECK (html_body IS NULL OR html_body_sealed IS NULL) NOT VALID,
  ADD CONSTRAINT node_message_bodies_body_sealed_bound CHECK (body_sealed IS NULL OR octet_length(body_sealed) <= 1048576+49) NOT VALID,
  ADD CONSTRAINT node_message_bodies_html_sealed_bound CHECK (html_body_sealed IS NULL OR octet_length(html_body_sealed) <= 1048576+49) NOT VALID;
ALTER TABLE node_message_bodies VALIDATE CONSTRAINT node_message_bodies_text_value;
ALTER TABLE node_message_bodies VALIDATE CONSTRAINT node_message_bodies_html_value;
ALTER TABLE node_message_bodies VALIDATE CONSTRAINT node_message_bodies_body_sealed_only;
ALTER TABLE node_message_bodies VALIDATE CONSTRAINT node_message_bodies_html_sealed_only;
ALTER TABLE node_message_bodies VALIDATE CONSTRAINT node_message_bodies_body_sealed_bound;
ALTER TABLE node_message_bodies VALIDATE CONSTRAINT node_message_bodies_html_sealed_bound;

-- Drafts. rfc5322 is sealed in 512 KiB segments (contentseal.SegmentBytes),
-- 49 bytes each; rfc5322_bytes is the plaintext length the size checks use.
ALTER TABLE node_drafts ADD COLUMN body_sealed bytea, ADD COLUMN markdown_body_sealed bytea,
  ADD COLUMN rfc5322_sealed bytea, ADD COLUMN rfc5322_bytes bigint;
ALTER TABLE node_drafts
  DROP CONSTRAINT node_drafts_markdown_within_draft_cap,
  ADD CONSTRAINT node_drafts_markdown_within_draft_cap
    CHECK (COALESCE(octet_length(markdown_body), octet_length(markdown_body_sealed)-49) IS NULL
      OR COALESCE(octet_length(markdown_body), octet_length(markdown_body_sealed)-49) + COALESCE(rfc5322_bytes, octet_length(rfc5322)) <= 184320
      OR COALESCE(octet_length(markdown_body), octet_length(markdown_body_sealed)-49) <= 98304) NOT VALID,
  ADD CONSTRAINT node_drafts_body_sealed_only CHECK (body_sealed IS NULL OR body='') NOT VALID,
  ADD CONSTRAINT node_drafts_markdown_sealed_only CHECK (markdown_body_sealed IS NULL OR markdown_body IS NULL) NOT VALID,
  ADD CONSTRAINT node_drafts_body_sealed_bound CHECK (body_sealed IS NULL OR octet_length(body_sealed) <= 1048576+49) NOT VALID,
  ADD CONSTRAINT node_drafts_markdown_sealed_bound CHECK (markdown_body_sealed IS NULL OR octet_length(markdown_body_sealed) <= 1048576+49) NOT VALID,
  ADD CONSTRAINT node_drafts_rfc5322_sealed_length CHECK ((rfc5322_sealed IS NULL) = (rfc5322_bytes IS NULL)) NOT VALID,
  ADD CONSTRAINT node_drafts_rfc5322_sealed_only CHECK (rfc5322_sealed IS NULL OR octet_length(rfc5322)=0) NOT VALID,
  ADD CONSTRAINT node_drafts_rfc5322_bytes_within_draft_cap CHECK (rfc5322_bytes IS NULL OR rfc5322_bytes BETWEEN 1 AND 36700160) NOT VALID,
  ADD CONSTRAINT node_drafts_rfc5322_sealed_segments CHECK (rfc5322_sealed IS NULL OR octet_length(rfc5322_sealed) = rfc5322_bytes + 49*ceil(rfc5322_bytes/524288.0)) NOT VALID;
ALTER TABLE node_drafts VALIDATE CONSTRAINT node_drafts_markdown_within_draft_cap;
ALTER TABLE node_drafts VALIDATE CONSTRAINT node_drafts_body_sealed_only;
ALTER TABLE node_drafts VALIDATE CONSTRAINT node_drafts_markdown_sealed_only;
ALTER TABLE node_drafts VALIDATE CONSTRAINT node_drafts_body_sealed_bound;
ALTER TABLE node_drafts VALIDATE CONSTRAINT node_drafts_markdown_sealed_bound;
ALTER TABLE node_drafts VALIDATE CONSTRAINT node_drafts_rfc5322_sealed_length;
ALTER TABLE node_drafts VALIDATE CONSTRAINT node_drafts_rfc5322_sealed_only;
ALTER TABLE node_drafts VALIDATE CONSTRAINT node_drafts_rfc5322_bytes_within_draft_cap;
ALTER TABLE node_drafts VALIDATE CONSTRAINT node_drafts_rfc5322_sealed_segments;

-- Draft upload chunks: a chunk is stored either plain or as one envelope.
ALTER TABLE node_draft_upload_chunks ADD COLUMN content_sealed bytea;
ALTER TABLE node_draft_upload_chunks
  DROP CONSTRAINT node_draft_upload_chunks_length,
  ADD CONSTRAINT node_draft_upload_chunks_length CHECK (
    (content_sealed IS NULL AND octet_length(content) = LEAST(524288::bigint, total_bytes - chunk_index::bigint * 524288))
    OR (octet_length(content) = 0 AND octet_length(content_sealed) = LEAST(524288::bigint, total_bytes - chunk_index::bigint * 524288) + 49)) NOT VALID;
ALTER TABLE node_draft_upload_chunks VALIDATE CONSTRAINT node_draft_upload_chunks_length;

-- Operations. The two checks naming canonical_bytes are restated by name; a
-- sealed operation carries canonical_sealed in place of canonical_bytes.
ALTER TABLE node_operations ADD COLUMN canonical_sealed bytea;
DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM pg_constraint c
    JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY (c.conkey)
    WHERE c.conrelid = 'node_operations'::regclass AND c.contype = 'c' AND a.attname = 'canonical_bytes'
      AND c.conname NOT IN ('node_operations_canonical', 'node_operations_identity_shape')
  ) THEN
    RAISE EXCEPTION 'node_operations has an unexpected check on canonical_bytes';
  END IF;
END
$$;
ALTER TABLE node_operations
  DROP CONSTRAINT node_operations_canonical,
  DROP CONSTRAINT node_operations_identity_shape,
  ADD CONSTRAINT node_operations_canonical CHECK (
    (canonical_bytes IS NULL OR octet_length(canonical_bytes) BETWEEN 1 AND 262144)
    AND (canonical_sealed IS NULL OR octet_length(canonical_sealed) BETWEEN 1+49 AND 262144+49)
    AND (canonical_bytes IS NULL OR canonical_sealed IS NULL)) NOT VALID,
  ADD CONSTRAINT node_operations_identity_shape CHECK (COALESCE(
    (logical_mailbox IS NULL
      AND authority_epoch IS NULL
      AND operation_kind IS NULL
      AND (canonical_bytes IS NULL AND canonical_sealed IS NULL)
      AND evidence_kind IS NULL
      AND message_id IS NULL
      AND provider_mailbox_id IS NULL
      AND provider_epoch IS NULL
      AND raw_id IS NULL
      AND move_target_provider_mailbox_id IS NULL
      AND move_target_provider_epoch IS NULL)
    OR
    (logical_mailbox IS NOT NULL
      AND authority_epoch IS NOT NULL
      AND operation_kind IS NOT NULL
      AND (canonical_bytes IS NOT NULL OR canonical_sealed IS NOT NULL)
      AND (
        (evidence_kind = 'message_id'
          AND node_valid_recovery_message_id(message_id)
          AND provider_mailbox_id IS NULL
          AND provider_epoch IS NULL
          AND raw_id IS NULL)
        OR
        (evidence_kind = 'membership'
          AND message_id IS NULL
          AND octet_length(provider_mailbox_id) BETWEEN 1 AND 512
          AND provider_epoch BETWEEN 1 AND 18446744073709551615
          AND octet_length(raw_id) BETWEEN 1 AND 512)
        OR
        (signer_device_id IS NULL
          AND signer_trust_epoch IS NULL
          AND state IN ('applied','rejected','conflicted','delivery_uncertain')
          AND (state <> 'delivery_uncertain' OR reconciled)
          AND provider_epoch IS NULL
          AND move_target_provider_mailbox_id IS NULL
          AND move_target_provider_epoch IS NULL
          AND draft_id IS NULL
          AND draft_action IS NULL
          AND draft_expected_revision IS NULL
          AND draft_append_provider_mailbox_id IS NULL
          AND draft_append_provider_epoch IS NULL
          AND (
            (evidence_kind = 'message_id'
              AND node_valid_recovery_message_id(message_id)
              AND provider_mailbox_id IS NULL
              AND raw_id IS NULL)
            OR
            (evidence_kind = 'membership'
              AND message_id IS NULL
              AND octet_length(provider_mailbox_id) BETWEEN 1 AND 512
              AND octet_length(raw_id) BETWEEN 1 AND 512)
          ))
      ))
  , false)) NOT VALID;
ALTER TABLE node_operations VALIDATE CONSTRAINT node_operations_canonical;
ALTER TABLE node_operations VALIDATE CONSTRAINT node_operations_identity_shape;

-- The transition guard's only definition was 0009's. It is restated with
-- canonical_sealed beside canonical_bytes and stays SECURITY INVOKER.
CREATE OR REPLACE FUNCTION node_operation_transition_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.logical_mailbox IS NULL AND (NEW.authority_epoch IS NOT NULL OR NEW.operation_kind IS NOT NULL OR (NEW.canonical_bytes IS NOT NULL OR NEW.canonical_sealed IS NOT NULL) OR NEW.evidence_kind IS NOT NULL OR NEW.message_id IS NOT NULL OR NEW.provider_mailbox_id IS NOT NULL OR NEW.raw_id IS NOT NULL) THEN
      RAISE EXCEPTION 'invalid legacy operation insertion' USING ERRCODE='23514';
    END IF;
    IF NEW.logical_mailbox IS NOT NULL AND (NEW.authority_epoch IS NULL OR NEW.operation_kind IS NULL OR (NEW.canonical_bytes IS NULL AND NEW.canonical_sealed IS NULL) OR NEW.state <> 'pending' OR NEW.reconciled OR octet_length(NEW.result) <> 0 OR NEW.attempt <> 0 OR NEW.lease_owner IS NOT NULL OR NEW.provider_started_at IS NOT NULL OR NEW.reconciliation_started_at IS NOT NULL OR NEW.evidence_kind IS NULL OR NEW.provider_reference IS NOT NULL OR NEW.sent_copy_state IS NOT NULL OR NEW.retry_disposition IS NOT NULL) THEN
      RAISE EXCEPTION 'invalid continuous sync operation insertion' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;

  -- Sealing a stored operation (0077) moves canonical_bytes into
  -- canonical_sealed and changes nothing else, in any state. Resealing it
  -- under another key version (the content backfill after a key change)
  -- replaces canonical_sealed with an envelope of a different version and
  -- changes nothing else. These are the only changes either column may make;
  -- a sealed value never changes under the same key version.
  IF OLD.canonical_sealed IS NULL AND NEW.canonical_sealed IS NOT NULL
      AND OLD.canonical_bytes IS NOT NULL AND NEW.canonical_bytes IS NULL
      AND (to_jsonb(NEW) - 'canonical_bytes' - 'canonical_sealed') = (to_jsonb(OLD) - 'canonical_bytes' - 'canonical_sealed') THEN
    RETURN NEW;
  END IF;
  IF OLD.canonical_sealed IS NOT NULL AND NEW.canonical_sealed IS NOT NULL
      AND OLD.canonical_bytes IS NULL AND NEW.canonical_bytes IS NULL
      AND substring(NEW.canonical_sealed from 2 for 8) <> substring(OLD.canonical_sealed from 2 for 8)
      AND (to_jsonb(NEW) - 'canonical_sealed') = (to_jsonb(OLD) - 'canonical_sealed') THEN
    RETURN NEW;
  END IF;

  -- Existing Task 2 rows are deliberately not reinterpreted. New continuous
  -- sync rows are fenced by this transition graph and repository CAS.
  IF OLD.logical_mailbox IS NULL THEN
    IF NEW.logical_mailbox IS NOT NULL OR NEW.authority_epoch IS NOT NULL
        OR NEW.operation_kind IS NOT NULL OR (NEW.canonical_bytes IS NOT NULL OR NEW.canonical_sealed IS NOT NULL)
        OR NEW.provider_started_at IS NOT NULL OR NEW.reconciliation_started_at IS NOT NULL
        OR NEW.evidence_kind IS NOT NULL OR NEW.message_id IS NOT NULL OR NEW.provider_mailbox_id IS NOT NULL OR NEW.raw_id IS NOT NULL
        OR NEW.provider_reference IS NOT NULL OR NEW.sent_copy_state IS NOT NULL THEN
      RAISE EXCEPTION 'legacy operation cannot become continuous sync operation' USING ERRCODE='23514';
    END IF;
    IF NEW.state = OLD.state THEN
      RETURN NEW;
    END IF;
    IF OLD.state = 'pending' AND NOT NEW.reconciled
        AND NEW.state IN ('applied','rejected','conflicted','delivery_uncertain') THEN
      RETURN NEW;
    END IF;
    IF OLD.state = 'delivery_uncertain' AND NEW.reconciled
        AND NEW.state IN ('applied','rejected','conflicted') THEN
      RETURN NEW;
    END IF;
    RAISE EXCEPTION 'invalid legacy operation state transition' USING ERRCODE='23514';
  END IF;
  IF NEW.logical_mailbox IS DISTINCT FROM OLD.logical_mailbox
      OR NEW.authority_epoch IS DISTINCT FROM OLD.authority_epoch
      OR NEW.operation_kind IS DISTINCT FROM OLD.operation_kind
      OR NEW.canonical_bytes IS DISTINCT FROM OLD.canonical_bytes
      OR NEW.canonical_sealed IS DISTINCT FROM OLD.canonical_sealed
      OR NEW.evidence_kind IS DISTINCT FROM OLD.evidence_kind
      OR NEW.message_id IS DISTINCT FROM OLD.message_id
      OR NEW.provider_mailbox_id IS DISTINCT FROM OLD.provider_mailbox_id
      OR NEW.raw_id IS DISTINCT FROM OLD.raw_id
      OR NEW.digest IS DISTINCT FROM OLD.digest THEN
    RAISE EXCEPTION 'immutable continuous sync operation identity' USING ERRCODE='23514';
  END IF;
  -- A proven RetrySafe error is the sole transition that may discard a prior
  -- attempt's ambiguity boundary. The new attempt must record its own start
  -- before provider I/O; every other start-evidence rewrite is forbidden.
  IF OLD.provider_started_at IS NOT NULL AND NEW.provider_started_at IS DISTINCT FROM OLD.provider_started_at
      AND NOT (
        OLD.state = 'executing'
        AND NEW.state = 'pending'
        AND NEW.retry_disposition = 'safe'
        AND NEW.provider_started_at IS NULL
      ) THEN
    RAISE EXCEPTION 'provider start evidence is immutable' USING ERRCODE='23514';
  END IF;
  IF OLD.state IN ('applied','rejected','conflicted','delivery_uncertain') THEN
    IF OLD.state = 'delivery_uncertain' AND NEW.reconciled
        AND NEW.state IN ('applied','rejected','conflicted') THEN
      RETURN NEW;
    END IF;
    RAISE EXCEPTION 'continuous sync terminal operation is immutable' USING ERRCODE='23514';
  END IF;
  IF NEW.state = OLD.state THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'pending' AND NEW.state = 'executing' THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'executing' AND NEW.state = 'pending'
      AND NEW.retry_disposition = 'safe'
      AND NOT NEW.reconciled
      AND octet_length(NEW.result) = 0
      AND NEW.lease_owner IS NULL
      AND NEW.lease_expires_at IS NULL THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'executing' AND NEW.state IN ('reconciling','applied','rejected','conflicted','delivery_uncertain') THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'reconciling' AND NEW.state IN ('applied','rejected','conflicted','delivery_uncertain') THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'invalid continuous sync operation state transition' USING ERRCODE='23514';
END
$$;

-- User records. The unnamed 0044 check deleted = (payload IS NULL) is
-- restated under its generated name.
ALTER TABLE node_user_records ADD COLUMN payload_sealed bytea;
DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM pg_constraint c
    JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY (c.conkey)
    WHERE c.conrelid = 'node_user_records'::regclass AND c.contype = 'c' AND a.attname = 'payload'
      AND c.conname NOT IN ('node_user_records_check', 'node_user_records_payload_check')
  ) THEN
    RAISE EXCEPTION 'node_user_records has an unexpected check on payload';
  END IF;
END
$$;
ALTER TABLE node_user_records
  DROP CONSTRAINT node_user_records_check,
  ADD CONSTRAINT node_user_records_check CHECK (deleted = (payload IS NULL AND payload_sealed IS NULL)) NOT VALID,
  ADD CONSTRAINT node_user_records_payload_sealed_only CHECK (payload IS NULL OR payload_sealed IS NULL) NOT VALID,
  ADD CONSTRAINT node_user_records_payload_sealed_bound CHECK (payload_sealed IS NULL OR octet_length(payload_sealed) BETWEEN 2+49 AND 65536+49) NOT VALID;
ALTER TABLE node_user_records VALIDATE CONSTRAINT node_user_records_check;
ALTER TABLE node_user_records VALIDATE CONSTRAINT node_user_records_payload_sealed_only;
ALTER TABLE node_user_records VALIDATE CONSTRAINT node_user_records_payload_sealed_bound;

-- Notification event previews.
ALTER TABLE node_notification_events ADD COLUMN preview_sealed bytea;
ALTER TABLE node_notification_events
  ADD CONSTRAINT node_notification_events_preview_sealed_only CHECK (preview_sealed IS NULL OR preview='') NOT VALID,
  ADD CONSTRAINT node_notification_events_preview_sealed_bound CHECK (preview_sealed IS NULL OR octet_length(preview_sealed) <= 240+49) NOT VALID;
ALTER TABLE node_notification_events VALIDATE CONSTRAINT node_notification_events_preview_sealed_only;
ALTER TABLE node_notification_events VALIDATE CONSTRAINT node_notification_events_preview_sealed_bound;

-- The key version a tenant's content backfill finished under: every content
-- row of the tenant is sealed with it or a later one.
CREATE TABLE node_content_seal_state (
  tenant_id uuid PRIMARY KEY DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  key_version numeric(20,0) NOT NULL CHECK (key_version BETWEEN 1 AND 18446744073709551615),
  completed_at timestamptz NOT NULL DEFAULT clock_timestamp());

ALTER TABLE node_content_seal_state ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_content_seal_state FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_content_seal_state
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
