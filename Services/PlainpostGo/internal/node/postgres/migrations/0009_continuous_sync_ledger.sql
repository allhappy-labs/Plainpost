-- Task 5 is unshipped, so its complete continuous-sync schema is one additive
-- migration after the accepted Task 3 head.  This prevents deployments from
-- exposing a checkpoint without its matching durable operation ledger.

-- A cursor alone cannot distinguish a multi-page first import from an
-- ordinary incremental pass; retry state must survive process restart.
ALTER TABLE node_provider_mailboxes
  ADD COLUMN observed_uid_validity NUMERIC(10,0),
  ADD COLUMN baseline_state TEXT NOT NULL DEFAULT 'pending',
  ADD COLUMN failure_count NUMERIC(10,0) NOT NULL DEFAULT 0,
  ADD COLUMN next_attempt_at TIMESTAMPTZ,
  ADD COLUMN last_success_at TIMESTAMPTZ,
  ADD COLUMN blocked_error_tag TEXT;

-- Pre-Task-5 rows have no durable proof that their original import completed.
-- Preserve the projection but require an explicit silent baseline.
UPDATE node_provider_mailboxes
  SET cursor='', projection_revision=0, baseline_state='pending',
      observed_uid_validity=NULL, failure_count=0, next_attempt_at=NULL,
      last_success_at=NULL, blocked_error_tag=NULL;

ALTER TABLE node_provider_mailboxes
  ADD CONSTRAINT node_provider_observed_uid_validity_u32 CHECK (
    observed_uid_validity IS NULL
    OR observed_uid_validity BETWEEN 1 AND 4294967295
  ),
  ADD CONSTRAINT node_provider_baseline_state CHECK (
    baseline_state IN ('pending','running','complete')
  ),
  ADD CONSTRAINT node_provider_baseline_checkpoint CHECK (
    (baseline_state='pending' AND cursor='' AND projection_revision=0)
    OR (baseline_state='running' AND cursor<>'' AND projection_revision>0)
    OR (baseline_state='complete' AND cursor<>'' AND projection_revision>0)
  ),
  ADD CONSTRAINT node_provider_failure_count_u32 CHECK (
    failure_count BETWEEN 0 AND 4294967295
  ),
  ADD CONSTRAINT node_provider_blocked_error_tag CHECK (
    blocked_error_tag IS NULL
    OR blocked_error_tag IN (
      'invalid','unsupported','authentication','permission','not_found',
      'conflict','rate_limited','unavailable','protocol','tls',
      'resource_limit','closed'
    )
  ),
  ADD CONSTRAINT node_provider_blocked_retry_state CHECK (
    blocked_error_tag IS NULL OR next_attempt_at IS NULL
  );

-- Provider I/O needs a durable distinction between a record that has not
-- begun a side effect and one whose provider outcome must reconcile.
ALTER TABLE node_operations
  ADD COLUMN logical_mailbox BYTEA,
  ADD COLUMN authority_epoch NUMERIC(20,0),
  ADD COLUMN operation_kind TEXT,
  ADD COLUMN canonical_bytes BYTEA,
  ADD COLUMN attempt NUMERIC(10,0) NOT NULL DEFAULT 0,
  ADD COLUMN available_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  ADD COLUMN created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  ADD COLUMN lease_owner TEXT,
  ADD COLUMN lease_expires_at TIMESTAMPTZ,
  ADD COLUMN provider_started_at TIMESTAMPTZ,
  ADD COLUMN reconciliation_started_at TIMESTAMPTZ,
  ADD COLUMN evidence_kind TEXT,
  ADD COLUMN message_id TEXT,
  ADD COLUMN provider_mailbox_id TEXT,
  ADD COLUMN raw_id TEXT,
  ADD COLUMN provider_reference TEXT,
  ADD COLUMN sent_copy_state TEXT,
  ADD COLUMN retry_disposition TEXT;

-- Recovery evidence is a closed structured identity, never a delimiter-
-- encoded text key. This mirrors Task 4's exact Message-ID grammar while
-- retaining separately bounded opaque mailbox/raw identifiers for membership
-- evidence.
CREATE OR REPLACE FUNCTION node_valid_recovery_message_id(value TEXT) RETURNS BOOLEAN
IMMUTABLE LANGUAGE sql AS $$
  SELECT COALESCE(
    value IS NOT NULL
    AND octet_length(value) BETWEEN 5 AND 998
    AND octet_length(value) = char_length(value)
    AND left(value,1) = '<'
    AND right(value,1) = '>'
    AND length(value) - length(replace(value,'@','')) = 1
    AND split_part(substring(value from 2 for char_length(value)-2),'@',1) <> ''
    AND split_part(substring(value from 2 for char_length(value)-2),'@',2) <> ''
    AND left(split_part(substring(value from 2 for char_length(value)-2),'@',2),1) <> '.'
    AND right(split_part(substring(value from 2 for char_length(value)-2),'@',2),1) <> '.'
    AND strpos(substring(value from 2 for char_length(value)-2),'(') = 0
    AND strpos(substring(value from 2 for char_length(value)-2),')') = 0
    AND strpos(substring(value from 2 for char_length(value)-2),'<') = 0
    AND strpos(substring(value from 2 for char_length(value)-2),'>') = 0
    AND strpos(substring(value from 2 for char_length(value)-2),'[') = 0
    AND strpos(substring(value from 2 for char_length(value)-2),']') = 0
    AND strpos(substring(value from 2 for char_length(value)-2),',') = 0
    AND strpos(substring(value from 2 for char_length(value)-2),':') = 0
    AND strpos(substring(value from 2 for char_length(value)-2),';') = 0
    AND strpos(substring(value from 2 for char_length(value)-2),chr(92)) = 0
    AND strpos(substring(value from 2 for char_length(value)-2),chr(34)) = 0
    AND strpos(substring(value from 2 for char_length(value)-2),' ') = 0
    AND strpos(substring(value from 2 for char_length(value)-2),chr(9)) = 0
    AND strpos(substring(value from 2 for char_length(value)-2),chr(10)) = 0
    AND strpos(substring(value from 2 for char_length(value)-2),chr(13)) = 0,
    false
  )
$$;

ALTER TABLE node_operations
  DROP CONSTRAINT node_operations_state_check,
  DROP CONSTRAINT node_operation_state_transition;

ALTER TABLE node_operations
  ADD CONSTRAINT node_operations_state_check CHECK (state IN ('pending','executing','reconciling','applied','rejected','conflicted','delivery_uncertain')),
  ADD CONSTRAINT node_operations_logical_mailbox CHECK (logical_mailbox IS NULL OR octet_length(logical_mailbox)=32),
  ADD CONSTRAINT node_operations_authority_epoch CHECK (authority_epoch IS NULL OR authority_epoch BETWEEN 1 AND 18446744073709551615),
  ADD CONSTRAINT node_operations_kind CHECK (operation_kind IS NULL OR operation_kind IN ('set_flags','set_labels','move','delete','append','submit')),
  ADD CONSTRAINT node_operations_canonical CHECK (canonical_bytes IS NULL OR octet_length(canonical_bytes) BETWEEN 1 AND 262144),
  ADD CONSTRAINT node_operations_identity_shape CHECK (COALESCE(
    (logical_mailbox IS NULL
      AND authority_epoch IS NULL
      AND operation_kind IS NULL
      AND canonical_bytes IS NULL
      AND evidence_kind IS NULL
      AND message_id IS NULL
      AND provider_mailbox_id IS NULL
      AND raw_id IS NULL)
    OR
    (logical_mailbox IS NOT NULL
      AND authority_epoch IS NOT NULL
      AND operation_kind IS NOT NULL
      AND canonical_bytes IS NOT NULL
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
  , false)),
  ADD CONSTRAINT node_operations_result_bound CHECK (octet_length(result) <= 1048576),
  ADD CONSTRAINT node_operations_attempt CHECK (attempt BETWEEN 0 AND 4294967295),
  ADD CONSTRAINT node_operations_lease_pair CHECK ((lease_owner IS NULL) = (lease_expires_at IS NULL)),
  ADD CONSTRAINT node_operations_lease_owner CHECK (lease_owner IS NULL OR length(lease_owner) BETWEEN 1 AND 64),
  ADD CONSTRAINT node_operations_executing_lease CHECK (state <> 'executing' OR (lease_owner IS NOT NULL AND lease_expires_at IS NOT NULL)),
  ADD CONSTRAINT node_operations_nonexecuting_no_lease CHECK (state = 'executing' OR (lease_owner IS NULL AND lease_expires_at IS NULL)),
  ADD CONSTRAINT node_operations_reconciling_started CHECK (state <> 'reconciling' OR provider_started_at IS NOT NULL),
  ADD CONSTRAINT node_operations_evidence_kind CHECK (evidence_kind IS NULL OR evidence_kind IN ('message_id','membership')),
  ADD CONSTRAINT node_operations_recovery_evidence_shape CHECK (COALESCE(
    (evidence_kind IS NULL AND message_id IS NULL AND provider_mailbox_id IS NULL AND raw_id IS NULL)
    OR (evidence_kind = 'message_id' AND node_valid_recovery_message_id(message_id) AND provider_mailbox_id IS NULL AND raw_id IS NULL)
    OR (evidence_kind = 'membership' AND message_id IS NULL AND octet_length(provider_mailbox_id) BETWEEN 1 AND 512 AND octet_length(raw_id) BETWEEN 1 AND 512)
  , false)),
  ADD CONSTRAINT node_operations_provider_reference CHECK (provider_reference IS NULL OR length(provider_reference) <= 256),
  ADD CONSTRAINT node_operations_sent_copy CHECK (sent_copy_state IS NULL OR sent_copy_state IN ('not_applicable','provider_managed','appended','observed','missing','unknown')),
  ADD CONSTRAINT node_operations_reconciled_terminal CHECK (NOT reconciled OR state IN ('applied','rejected','conflicted'));

CREATE OR REPLACE FUNCTION node_operation_transition_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.logical_mailbox IS NULL AND (NEW.authority_epoch IS NOT NULL OR NEW.operation_kind IS NOT NULL OR NEW.canonical_bytes IS NOT NULL OR NEW.evidence_kind IS NOT NULL OR NEW.message_id IS NOT NULL OR NEW.provider_mailbox_id IS NOT NULL OR NEW.raw_id IS NOT NULL) THEN
      RAISE EXCEPTION 'invalid legacy operation insertion' USING ERRCODE='23514';
    END IF;
    IF NEW.logical_mailbox IS NOT NULL AND (NEW.authority_epoch IS NULL OR NEW.operation_kind IS NULL OR NEW.canonical_bytes IS NULL OR NEW.state <> 'pending' OR NEW.reconciled OR octet_length(NEW.result) <> 0 OR NEW.attempt <> 0 OR NEW.lease_owner IS NOT NULL OR NEW.provider_started_at IS NOT NULL OR NEW.reconciliation_started_at IS NOT NULL OR NEW.evidence_kind IS NULL OR NEW.provider_reference IS NOT NULL OR NEW.sent_copy_state IS NOT NULL OR NEW.retry_disposition IS NOT NULL) THEN
      RAISE EXCEPTION 'invalid continuous sync operation insertion' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;

  -- Existing Task 2 rows are deliberately not reinterpreted. New continuous
  -- sync rows are fenced by this transition graph and repository CAS.
  IF OLD.logical_mailbox IS NULL THEN
    IF NEW.logical_mailbox IS NOT NULL OR NEW.authority_epoch IS NOT NULL
        OR NEW.operation_kind IS NOT NULL OR NEW.canonical_bytes IS NOT NULL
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

CREATE TRIGGER node_operation_transition_guard
  BEFORE INSERT OR UPDATE ON node_operations
  FOR EACH ROW EXECUTE FUNCTION node_operation_transition_guard();

CREATE INDEX node_operations_lane_claim
  ON node_operations(account_id,logical_mailbox,available_at,created_at,id)
  WHERE logical_mailbox IS NOT NULL AND state IN ('pending','executing','reconciling');

-- Lossless normalized projection. Structured values remain validated
-- in the mail module as well; these database checks prevent a direct writer
-- from smuggling an unbounded or differently-shaped document into search.
CREATE OR REPLACE FUNCTION node_valid_address_array(value JSONB) RETURNS BOOLEAN
IMMUTABLE LANGUAGE sql AS $$
  SELECT jsonb_typeof(value) = 'array'
    AND jsonb_array_length(value) <= 256
    AND pg_column_size(value) <= 65536
    AND NOT EXISTS (
      SELECT 1
      FROM jsonb_array_elements(value) AS element(value)
      WHERE jsonb_typeof(element.value) <> 'object'
        OR (SELECT count(*) FROM jsonb_object_keys(element.value)) <> 2
        OR NOT (element.value ? 'display_name' AND element.value ? 'mailbox')
        OR jsonb_typeof(element.value->'display_name') <> 'string'
        OR jsonb_typeof(element.value->'mailbox') <> 'string'
        OR octet_length(element.value->>'display_name') > 4096
        OR octet_length(element.value->>'mailbox') > 4096
    )
$$;

CREATE OR REPLACE FUNCTION node_valid_optional_address(value JSONB) RETURNS BOOLEAN
IMMUTABLE LANGUAGE sql AS $$
  SELECT value IS NULL OR node_valid_address_array(jsonb_build_array(value))
$$;

CREATE OR REPLACE FUNCTION node_valid_bounded_strings(value JSONB, maximum_count INTEGER, maximum_item_bytes INTEGER, maximum_total_bytes INTEGER) RETURNS BOOLEAN
IMMUTABLE LANGUAGE sql AS $$
  SELECT jsonb_typeof(value) = 'array'
    AND jsonb_array_length(value) <= maximum_count
    AND pg_column_size(value) <= maximum_total_bytes
    AND NOT EXISTS (
      SELECT 1 FROM jsonb_array_elements(value) AS element(value)
      WHERE jsonb_typeof(element.value) <> 'string'
        OR octet_length(element.value #>> '{}') > maximum_item_bytes
    )
$$;

CREATE OR REPLACE FUNCTION node_valid_provider_labels(value JSONB) RETURNS BOOLEAN
IMMUTABLE LANGUAGE sql AS $$
  SELECT jsonb_typeof(value) = 'array'
    AND jsonb_array_length(value) <= 256
    AND pg_column_size(value) <= 65536
    AND NOT EXISTS (
      SELECT 1
      FROM jsonb_array_elements(value) AS element(value)
      WHERE jsonb_typeof(element.value) <> 'object'
        OR (SELECT count(*) FROM jsonb_object_keys(element.value)) <> 2
        OR NOT (element.value ? 'id' AND element.value ? 'display_name')
        OR jsonb_typeof(element.value->'id') <> 'string'
        OR jsonb_typeof(element.value->'display_name') <> 'string'
        OR octet_length(element.value->>'id') NOT BETWEEN 1 AND 512
        OR octet_length(element.value->>'display_name') > 512
    )
$$;

CREATE OR REPLACE FUNCTION node_valid_attachment_descriptors(value JSONB) RETURNS BOOLEAN
IMMUTABLE LANGUAGE sql AS $$
  SELECT jsonb_typeof(value) = 'array'
    AND jsonb_array_length(value) <= 256
    AND pg_column_size(value) <= 65536
    AND NOT EXISTS (
      SELECT 1
      FROM jsonb_array_elements(value) AS element(value)
      WHERE jsonb_typeof(element.value) <> 'object'
        OR (SELECT count(*) FROM jsonb_object_keys(element.value)) <> 8
        OR NOT (element.value ?& ARRAY['part_id','filename','mime','size','hydrated','content_digest','disposition','content_id'])
        OR jsonb_typeof(element.value->'part_id') <> 'string'
        OR jsonb_typeof(element.value->'filename') <> 'string'
        OR jsonb_typeof(element.value->'mime') <> 'string'
        OR jsonb_typeof(element.value->'size') <> 'number'
        OR jsonb_typeof(element.value->'hydrated') <> 'boolean'
        OR jsonb_typeof(element.value->'content_digest') <> 'string'
        OR jsonb_typeof(element.value->'disposition') <> 'string'
        OR jsonb_typeof(element.value->'content_id') <> 'string'
        OR octet_length(element.value->>'part_id') NOT BETWEEN 1 AND 512
        OR octet_length(element.value->>'filename') NOT BETWEEN 1 AND 512
        OR octet_length(element.value->>'mime') NOT BETWEEN 1 AND 255
        OR (element.value->>'size') !~ '^[0-9]+$'
        OR length(element.value->>'size') > 20
        OR (length(element.value->>'size') = 20 AND element.value->>'size' > '18446744073709551615')
        OR octet_length(element.value->>'content_digest') NOT IN (0,44)
        OR (octet_length(element.value->>'content_digest') = 44 AND element.value->>'content_digest' !~ '^[A-Za-z0-9+/]{43}=$')
        OR (element.value->'hydrated') IS DISTINCT FROM CASE
          WHEN octet_length(element.value->>'content_digest') = 44 THEN 'true'::jsonb
          ELSE 'false'::jsonb
        END
        OR element.value->>'disposition' NOT IN ('none','inline','attachment')
        OR octet_length(element.value->>'content_id') > 998
    )
    AND NOT EXISTS (
      SELECT element.value->>'part_id'
      FROM jsonb_array_elements(value) AS element(value)
      GROUP BY element.value->>'part_id'
      HAVING count(*) > 1
    )
$$;

ALTER TABLE node_messages
  ADD COLUMN rfc_message_id TEXT,
  ADD COLUMN in_reply_to JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN message_references JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN from_addresses JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN sender_address JSONB,
  ADD COLUMN reply_to_addresses JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN to_addresses JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN cc_addresses JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN bcc_addresses JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN sent_at TIMESTAMPTZ;

ALTER TABLE node_messages
  ADD CONSTRAINT node_messages_rfc_message_id CHECK (rfc_message_id IS NULL OR octet_length(rfc_message_id) BETWEEN 5 AND 998),
  ADD CONSTRAINT node_messages_in_reply_to CHECK (node_valid_bounded_strings(in_reply_to,256,998,65536)),
  ADD CONSTRAINT node_messages_references CHECK (node_valid_bounded_strings(message_references,256,998,65536)),
  ADD CONSTRAINT node_messages_from_addresses CHECK (node_valid_address_array(from_addresses)),
  ADD CONSTRAINT node_messages_sender_address CHECK (node_valid_optional_address(sender_address)),
  ADD CONSTRAINT node_messages_reply_to_addresses CHECK (node_valid_address_array(reply_to_addresses)),
  ADD CONSTRAINT node_messages_to_addresses CHECK (node_valid_address_array(to_addresses)),
  ADD CONSTRAINT node_messages_cc_addresses CHECK (node_valid_address_array(cc_addresses)),
  ADD CONSTRAINT node_messages_bcc_addresses CHECK (node_valid_address_array(bcc_addresses));

ALTER TABLE node_message_bodies
  ADD COLUMN text_state TEXT NOT NULL DEFAULT 'complete',
  ADD COLUMN html_state TEXT NOT NULL DEFAULT 'absent',
  ADD COLUMN html_body TEXT;

ALTER TABLE node_message_bodies
  ADD CONSTRAINT node_message_bodies_text_state CHECK (text_state IN ('complete','absent','malformed','omitted_oversized')),
  ADD CONSTRAINT node_message_bodies_html_state CHECK (html_state IN ('complete','absent','malformed','omitted_oversized')),
  ADD CONSTRAINT node_message_bodies_text_value CHECK ((text_state='complete') OR body=''),
  ADD CONSTRAINT node_message_bodies_html_value CHECK ((html_state='complete') = (html_body IS NOT NULL)),
  ADD CONSTRAINT node_message_bodies_html_bound CHECK (html_body IS NULL OR octet_length(html_body) <= 1048576);

ALTER TABLE node_memberships
  ADD COLUMN provider_stable_id TEXT,
  ADD COLUMN provider_thread_id TEXT,
  ADD COLUMN flags JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN labels JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN mod_sequence NUMERIC(20,0);

ALTER TABLE node_memberships
  ADD CONSTRAINT node_memberships_provider_stable_id CHECK (provider_stable_id IS NULL OR octet_length(provider_stable_id) BETWEEN 1 AND 512),
  ADD CONSTRAINT node_memberships_provider_thread_id CHECK (provider_thread_id IS NULL OR octet_length(provider_thread_id) BETWEEN 1 AND 512),
  ADD CONSTRAINT node_memberships_flags CHECK (node_valid_bounded_strings(flags,256,64,16384)),
  ADD CONSTRAINT node_memberships_labels CHECK (node_valid_provider_labels(labels)),
  ADD CONSTRAINT node_memberships_mod_sequence CHECK (mod_sequence IS NULL OR mod_sequence BETWEEN 1 AND 18446744073709551615);

ALTER TABLE node_attachments
  ADD COLUMN disposition TEXT NOT NULL DEFAULT 'none',
  ADD COLUMN content_id TEXT NOT NULL DEFAULT '';

ALTER TABLE node_attachments
  ADD CONSTRAINT node_attachments_disposition CHECK (disposition IN ('none','inline','attachment')),
  ADD CONSTRAINT node_attachments_content_id CHECK (octet_length(content_id) <= 998);

-- Full draft state is intentionally in the same account-local durable
-- projection.  Attachment bytes remain Task 6's responsibility; descriptors
-- here only bind a draft revision to its required parts.
ALTER TABLE node_drafts
  ADD COLUMN logical_mailbox BYTEA,
  ADD COLUMN from_addresses JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN to_addresses JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN cc_addresses JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN bcc_addresses JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN markdown_body TEXT,
  ADD COLUMN rfc_message_id TEXT,
  ADD COLUMN rfc5322 BYTEA NOT NULL DEFAULT '',
  ADD COLUMN content_digest BYTEA,
  ADD COLUMN source_thread_id TEXT,
  ADD COLUMN in_reply_to JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN message_references JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN provider_mailbox_id TEXT,
  ADD COLUMN provider_epoch NUMERIC(20,0),
  ADD COLUMN provider_raw_id TEXT,
  ADD COLUMN previous_provider_mailbox_id TEXT,
  ADD COLUMN previous_provider_epoch NUMERIC(20,0),
  ADD COLUMN previous_provider_raw_id TEXT,
  ADD COLUMN provider_sync_state TEXT NOT NULL DEFAULT 'local',
  ADD COLUMN deleted_at TIMESTAMPTZ,
  ADD COLUMN attachments JSONB NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE node_drafts
  ADD CONSTRAINT node_drafts_logical_mailbox CHECK (logical_mailbox IS NULL OR octet_length(logical_mailbox)=32),
  ADD CONSTRAINT node_drafts_from_addresses CHECK (node_valid_address_array(from_addresses)),
  ADD CONSTRAINT node_drafts_to_addresses CHECK (node_valid_address_array(to_addresses)),
  ADD CONSTRAINT node_drafts_cc_addresses CHECK (node_valid_address_array(cc_addresses)),
  ADD CONSTRAINT node_drafts_bcc_addresses CHECK (node_valid_address_array(bcc_addresses)),
  ADD CONSTRAINT node_drafts_markdown_bound CHECK (markdown_body IS NULL OR octet_length(markdown_body)<=1048576),
  ADD CONSTRAINT node_drafts_message_id CHECK (rfc_message_id IS NULL OR octet_length(rfc_message_id) BETWEEN 5 AND 998),
  ADD CONSTRAINT node_drafts_rfc5322_bound CHECK (octet_length(rfc5322)<=1048576),
  ADD CONSTRAINT node_drafts_content_digest CHECK (content_digest IS NULL OR octet_length(content_digest)=32),
  ADD CONSTRAINT node_drafts_source_thread_id CHECK (source_thread_id IS NULL OR octet_length(source_thread_id) BETWEEN 1 AND 512),
  ADD CONSTRAINT node_drafts_in_reply_to CHECK (node_valid_bounded_strings(in_reply_to,256,998,65536)),
  ADD CONSTRAINT node_drafts_references CHECK (node_valid_bounded_strings(message_references,256,998,65536)),
  ADD CONSTRAINT node_drafts_provider_ref CHECK ((provider_mailbox_id IS NULL AND provider_epoch IS NULL AND provider_raw_id IS NULL) OR (logical_mailbox IS NOT NULL AND provider_mailbox_id IS NOT NULL AND provider_epoch BETWEEN 1 AND 18446744073709551615 AND provider_raw_id IS NOT NULL AND octet_length(provider_mailbox_id) BETWEEN 1 AND 512 AND octet_length(provider_raw_id) BETWEEN 1 AND 512)),
  ADD CONSTRAINT node_drafts_previous_provider_ref CHECK ((previous_provider_mailbox_id IS NULL AND previous_provider_epoch IS NULL AND previous_provider_raw_id IS NULL) OR (logical_mailbox IS NOT NULL AND previous_provider_mailbox_id IS NOT NULL AND previous_provider_epoch BETWEEN 1 AND 18446744073709551615 AND previous_provider_raw_id IS NOT NULL AND octet_length(previous_provider_mailbox_id) BETWEEN 1 AND 512 AND octet_length(previous_provider_raw_id) BETWEEN 1 AND 512)),
  ADD CONSTRAINT node_drafts_provider_sync_state CHECK (provider_sync_state IN ('local','append_pending','appended','delete_pending','deleted','reconciling')),
  ADD CONSTRAINT node_drafts_deleted_provider_state CHECK (deleted_at IS NULL OR provider_sync_state IN ('delete_pending','deleted','reconciling')),
  ADD CONSTRAINT node_drafts_attachments CHECK (node_valid_attachment_descriptors(attachments)),
  ADD CONSTRAINT node_drafts_logical_fk FOREIGN KEY(account_id,logical_mailbox) REFERENCES node_logical_mailboxes(account_id,id) ON DELETE CASCADE,
  ADD CONSTRAINT node_drafts_provider_fk FOREIGN KEY(account_id,logical_mailbox,provider_mailbox_id,provider_epoch) REFERENCES node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch) ON DELETE RESTRICT;

ALTER TABLE node_drafts
  ADD CONSTRAINT node_drafts_previous_provider_fk FOREIGN KEY(account_id,logical_mailbox,previous_provider_mailbox_id,previous_provider_epoch) REFERENCES node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch) ON DELETE RESTRICT;

-- The ledger is a private publication contract.  It is intentionally a
-- compact identity/change record, never a second message projection or client
-- wire format.
CREATE TABLE node_projection_heads (
  account_id UUID PRIMARY KEY REFERENCES node_accounts(id) ON DELETE CASCADE,
  revision NUMERIC(20,0) NOT NULL DEFAULT 0 CHECK(revision BETWEEN 0 AND 18446744073709551615),
  earliest_retained_revision NUMERIC(20,0) NOT NULL DEFAULT 0 CHECK(earliest_retained_revision BETWEEN 0 AND 18446744073709551615 AND earliest_retained_revision <= revision),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
INSERT INTO node_projection_heads(account_id) SELECT id FROM node_accounts ON CONFLICT DO NOTHING;

CREATE TABLE node_search_revisions (
  account_id UUID NOT NULL,
  logical_mailbox BYTEA NOT NULL CHECK(octet_length(logical_mailbox)=32),
  revision NUMERIC(20,0) NOT NULL DEFAULT 0 CHECK(revision BETWEEN 0 AND 18446744073709551615),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(account_id,logical_mailbox),
  FOREIGN KEY(account_id,logical_mailbox) REFERENCES node_logical_mailboxes(account_id,id) ON DELETE CASCADE
);
INSERT INTO node_search_revisions(account_id,logical_mailbox)
  SELECT account_id,id FROM node_logical_mailboxes ON CONFLICT DO NOTHING;

CREATE TABLE node_projection_changes (
  account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
  revision NUMERIC(20,0) NOT NULL CHECK(revision BETWEEN 1 AND 18446744073709551615),
  ordinal INTEGER NOT NULL CHECK(ordinal BETWEEN 0 AND 499),
  logical_mailbox BYTEA NOT NULL CHECK(octet_length(logical_mailbox)=32),
  provider_mailbox_id TEXT NOT NULL CHECK(octet_length(provider_mailbox_id) BETWEEN 1 AND 512),
  provider_epoch NUMERIC(20,0) NOT NULL CHECK(provider_epoch BETWEEN 1 AND 18446744073709551615),
  change_kind TEXT NOT NULL CHECK(change_kind IN ('upsert','membership_removed','tombstoned','epoch_reset','baseline_complete')),
  message_id TEXT CHECK(message_id IS NULL OR octet_length(message_id) BETWEEN 1 AND 512),
  thread_id TEXT CHECK(thread_id IS NULL OR octet_length(thread_id) BETWEEN 1 AND 512),
  baseline_suppressed BOOLEAN NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(account_id,revision,ordinal),
  FOREIGN KEY(account_id,logical_mailbox) REFERENCES node_logical_mailboxes(account_id,id) ON DELETE CASCADE,
  FOREIGN KEY(account_id,logical_mailbox,provider_mailbox_id,provider_epoch) REFERENCES node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch) ON DELETE RESTRICT
);
CREATE INDEX node_projection_changes_retention ON node_projection_changes(account_id,revision,ordinal);
CREATE INDEX node_projection_changes_created_at ON node_projection_changes(account_id,created_at,revision,ordinal);

-- A projection revision is authoritative only after its checkpoint and change
-- rows commit. The outbox records the separate, fallible publisher handoff in
-- that same transaction, so a crash after commit cannot lose the wake. It is
-- intentionally a one-bit delivery ledger rather than a second client DTO.
CREATE TABLE node_projection_outbox (
  account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
  revision NUMERIC(20,0) NOT NULL CHECK(revision BETWEEN 1 AND 18446744073709551615),
  cursor TEXT NOT NULL DEFAULT '' CHECK(octet_length(cursor) <= 512),
  published_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(account_id,revision)
);
CREATE INDEX node_projection_outbox_pending
  ON node_projection_outbox(account_id,revision)
  WHERE published_at IS NULL;

-- Runtime configuration contains only non-secret Gmail identity data. The
-- refresh credential stays mailbox-scoped in Task 3's SecretStore; opening a
-- session is therefore impossible until the supervisor owns its process lock.
CREATE TABLE node_provider_session_configs (
  account_id UUID NOT NULL,
  logical_mailbox BYTEA NOT NULL CHECK(octet_length(logical_mailbox)=32),
  provider_kind TEXT NOT NULL CHECK(provider_kind='gmail'),
  imap_username TEXT NOT NULL CHECK(octet_length(imap_username) BETWEEN 1 AND 512),
  smtp_username TEXT NOT NULL CHECK(octet_length(smtp_username) BETWEEN 1 AND 512),
  enabled BOOLEAN NOT NULL DEFAULT true,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(account_id,logical_mailbox),
  FOREIGN KEY(account_id,logical_mailbox) REFERENCES node_logical_mailboxes(account_id,id) ON DELETE CASCADE
);
CREATE INDEX node_provider_session_configs_enabled
  ON node_provider_session_configs(account_id,logical_mailbox)
  WHERE enabled;

-- Extend the operation identity with the accepted trust coordinates and an
-- explicit Task 4 retry disposition.  Their bytes remain opaque to SQL.
ALTER TABLE node_operations
  ADD COLUMN signer_device_id UUID,
  ADD COLUMN signer_trust_epoch NUMERIC(20,0);

ALTER TABLE node_operations
  ADD CONSTRAINT node_operations_signer_coordinates CHECK ((signer_device_id IS NULL AND signer_trust_epoch IS NULL) OR (signer_device_id IS NOT NULL AND signer_trust_epoch BETWEEN 1 AND 18446744073709551615)),
  ADD CONSTRAINT node_operations_retry_disposition CHECK (retry_disposition IS NULL OR retry_disposition IN ('safe','never','reconcile_first')),
  ADD CONSTRAINT node_operations_pending_retry_safety CHECK (state <> 'pending' OR provider_started_at IS NULL OR retry_disposition = 'safe');

-- The dedicated SecretStore key has account scope and is the only authentication
-- key used by search cursors.  It is not derived from a master/signing key.
-- 0008 used both an inline secret_kind CHECK and a table-level scope/kind
-- CHECK. Replace both names explicitly: PostgreSQL derives the former name
-- from the column and the latter from the table, so dropping only one would
-- still reject the new cursor-key kind.
ALTER TABLE node_secrets
  DROP CONSTRAINT node_secrets_secret_kind_check,
  DROP CONSTRAINT node_secrets_check;
ALTER TABLE node_secrets
  ADD CONSTRAINT node_secrets_secret_kind CHECK (secret_kind IN ('provider_oauth_credential','provider_password','node_signing_private_key','node_agreement_private_key','draft_content_key','search_cursor_authentication_key')),
  ADD CONSTRAINT node_secrets_scope_kind CHECK ((scope='account' AND logical_mailbox IS NULL AND secret_kind IN ('node_signing_private_key','node_agreement_private_key','search_cursor_authentication_key')) OR (scope='mailbox' AND octet_length(logical_mailbox)=32 AND secret_kind IN ('provider_oauth_credential','provider_password','draft_content_key')));
