-- Task 6 is one atomic attachment-state migration. Attachment bytes are never
-- stored in PostgreSQL: this ledger holds only opaque ciphertext facts,
-- wrappers, claim/publish leases, and quota state needed to make publication
-- recoverable across processes.

-- Task 3's accepted generic secret envelope stays the sole persistence
-- boundary. Task 6 closes the account kind and exact scope here rather than
-- exposing a raw-key accessor or altering the earlier accepted migration.
ALTER TABLE node_secrets
  DROP CONSTRAINT node_secrets_secret_kind,
  DROP CONSTRAINT node_secrets_scope_kind;
ALTER TABLE node_secrets
  ADD CONSTRAINT node_secrets_secret_kind CHECK (
    secret_kind IN (
      'provider_oauth_credential','provider_password',
      'node_signing_private_key','node_agreement_private_key',
      'draft_content_key','search_cursor_authentication_key',
      'attachment_blob_root_key','node_noise_static_private_key',
      'account_matching_key','account_metadata_key',
      'node_central_session_credentials'
    )
  ),
  ADD CONSTRAINT node_secrets_scope_kind CHECK (
    (scope='account' AND logical_mailbox IS NULL AND secret_kind IN (
      'node_signing_private_key','node_agreement_private_key',
      'search_cursor_authentication_key','attachment_blob_root_key',
      'node_noise_static_private_key','account_matching_key',
      'account_metadata_key','node_central_session_credentials'
    ))
    OR
    (scope='mailbox' AND octet_length(logical_mailbox)=32 AND secret_kind IN (
      'provider_oauth_credential','provider_password','draft_content_key'
    ))
  );

-- Task 2 rows never had a PPABLOB1 object/wrapper. Upgrade all legacy
-- hydration claims fail-closed, even if stale fixtures had set a digest.
ALTER TABLE node_attachments
  ADD COLUMN descriptor_generation BIGINT NOT NULL DEFAULT 1,
  ADD COLUMN actual_size BIGINT,
  ADD COLUMN blob_id BYTEA;
ALTER TABLE node_attachments
  ADD CONSTRAINT node_attachments_descriptor_generation CHECK (
    descriptor_generation BETWEEN 1 AND 9223372036854775807
  ),
  ADD CONSTRAINT node_attachments_actual_size CHECK (
    actual_size IS NULL OR actual_size BETWEEN 0 AND 52428800
  ),
  ADD CONSTRAINT node_attachments_blob_id CHECK (
    blob_id IS NULL OR octet_length(blob_id)=32
  );
UPDATE node_attachments
  SET hydrated=false, content_digest=NULL, actual_size=NULL, blob_id=NULL;
ALTER TABLE node_attachments
  ADD CONSTRAINT node_attachments_hydration_aggregate CHECK (
    (hydrated AND content_digest IS NOT NULL AND octet_length(content_digest)=32
      AND actual_size IS NOT NULL AND blob_id IS NOT NULL)
    OR
    (NOT hydrated AND content_digest IS NULL AND actual_size IS NULL AND blob_id IS NULL)
  );

CREATE TABLE node_attachment_blobs (
  account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
  blob_id BYTEA NOT NULL CHECK (octet_length(blob_id)=32),
  plaintext_digest BYTEA NOT NULL CHECK (octet_length(plaintext_digest)=32),
  plaintext_size BIGINT NOT NULL CHECK (plaintext_size BETWEEN 0 AND 52428800),
  ciphertext_digest BYTEA NOT NULL CHECK (octet_length(ciphertext_digest)=32),
  ciphertext_size BIGINT NOT NULL CHECK (ciphertext_size BETWEEN 84 AND 52436992),
  format INTEGER NOT NULL CHECK (format=1),
  chunk_size INTEGER NOT NULL CHECK (chunk_size=1048576),
  object_id BYTEA NOT NULL CHECK (octet_length(object_id)=32),
  nonce_prefix BYTEA NOT NULL CHECK (octet_length(nonce_prefix)=4),
  root_generation INTEGER NOT NULL DEFAULT 1 CHECK (root_generation=1),
  canonical_wrap_nonce BYTEA NOT NULL CHECK (octet_length(canonical_wrap_nonce)=12),
  canonical_wrapped_data_key BYTEA NOT NULL CHECK (octet_length(canonical_wrapped_data_key)=48),
  backend_kind TEXT NOT NULL CHECK (backend_kind IN ('filesystem','s3')),
  backend_version TEXT,
  stage_id BYTEA CHECK (octet_length(stage_id)=16),
  state TEXT NOT NULL CHECK (state IN ('publishing','available','deleting','corrupt','cleanup_required')),
  publish_token BYTEA CHECK (octet_length(publish_token)=16),
  lease_expires_at TIMESTAMPTZ,
  delete_after TIMESTAMPTZ,
  hard_deadline TIMESTAMPTZ,
  reconcile_attempted_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(account_id,blob_id),
  UNIQUE(account_id,plaintext_digest,plaintext_size),
  CHECK (
    (backend_kind='filesystem' AND backend_version='')
    OR
    (backend_kind='s3' AND (
      backend_version IS NULL
      OR (octet_length(backend_version) BETWEEN 1 AND 1024 AND backend_version !~ '[[:cntrl:]]')
    ))
  ),
  CHECK (
    (state='publishing' AND stage_id IS NOT NULL AND publish_token IS NOT NULL
      AND lease_expires_at IS NOT NULL AND hard_deadline IS NOT NULL
      AND lease_expires_at <= hard_deadline AND delete_after IS NULL)
    OR
    (state='available' AND stage_id IS NULL AND publish_token IS NULL
      AND lease_expires_at IS NULL AND delete_after IS NULL AND hard_deadline IS NULL
      AND ((backend_kind='filesystem' AND backend_version='')
        OR (backend_kind='s3' AND backend_version IS NOT NULL AND backend_version<>'')))
    OR
    (state='deleting' AND stage_id IS NULL AND publish_token IS NULL
      AND lease_expires_at IS NULL AND delete_after IS NOT NULL AND hard_deadline IS NOT NULL
      AND delete_after <= hard_deadline)
    OR
    (state='corrupt' AND stage_id IS NULL AND publish_token IS NULL
      AND lease_expires_at IS NULL AND delete_after IS NULL AND hard_deadline IS NULL)
    OR
    (state='cleanup_required' AND stage_id IS NULL AND publish_token IS NULL
      AND lease_expires_at IS NULL AND delete_after IS NOT NULL AND hard_deadline IS NOT NULL
      AND delete_after <= hard_deadline)
  )
);
CREATE INDEX node_attachment_blobs_reconcile
  ON node_attachment_blobs(state,lease_expires_at,delete_after,hard_deadline,account_id);
CREATE INDEX node_attachment_blobs_publishing_attempts
  ON node_attachment_blobs(reconcile_attempted_at NULLS FIRST,hard_deadline,account_id,blob_id)
  WHERE state='publishing';
CREATE INDEX node_attachment_blobs_available_attempts
  ON node_attachment_blobs(reconcile_attempted_at NULLS FIRST,updated_at,account_id,blob_id)
  WHERE state='available';
CREATE INDEX node_attachment_blobs_deleting_attempts
  ON node_attachment_blobs(reconcile_attempted_at NULLS FIRST,delete_after,account_id,blob_id)
  WHERE state='deleting';
CREATE UNIQUE INDEX node_attachment_blobs_stage_unique
  ON node_attachment_blobs(stage_id) WHERE stage_id IS NOT NULL;

-- A managed object with no blob row normally receives the 24-hour
-- lost-acknowledgement grace. If its backend cannot prove a creation time, the
-- node records only opaque exact-object cleanup evidence. There is deliberately
-- no account foreign key: an orphan has no durable account owner, and the
-- BlobKey/version pair is sufficient to prevent a false erase claim.
CREATE TABLE node_attachment_orphan_cleanup (
  backend_kind TEXT NOT NULL CHECK (backend_kind IN ('filesystem','s3')),
  blob_id BYTEA NOT NULL CHECK (octet_length(blob_id)=32),
  backend_version TEXT NOT NULL,
  ciphertext_size BIGINT NOT NULL CHECK (ciphertext_size BETWEEN 0 AND 52436992),
  first_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  last_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(backend_kind,blob_id,backend_version),
  CHECK (
    (backend_kind='filesystem' AND backend_version='')
    OR
    (backend_kind='s3' AND octet_length(backend_version) BETWEEN 1 AND 1024 AND backend_version !~ '[[:cntrl:]]')
  )
);

-- The Task 2/5 descriptor aggregate can only name an owned Task 6 blob.  The
-- relation is deferred because the available transaction inserts the blob,
-- wrapper binding, and aggregate as one atomic state transition.
ALTER TABLE node_attachments
  ADD CONSTRAINT node_attachments_blob_fk
  FOREIGN KEY(account_id,blob_id) REFERENCES node_attachment_blobs(account_id,blob_id)
  DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE node_attachment_bindings (
  account_id UUID NOT NULL,
  logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox)=32),
  message_id TEXT NOT NULL CHECK (octet_length(message_id) BETWEEN 1 AND 512),
  part_id TEXT NOT NULL CHECK (octet_length(part_id) BETWEEN 1 AND 512),
  descriptor_generation BIGINT NOT NULL CHECK (descriptor_generation BETWEEN 1 AND 9223372036854775807),
  state TEXT NOT NULL CHECK (state IN ('remote','hydrating','available','corrupt')),
  blob_id BYTEA CHECK (octet_length(blob_id)=32),
  ref_wrap_nonce BYTEA CHECK (octet_length(ref_wrap_nonce)=12),
  ref_wrapped_data_key BYTEA CHECK (octet_length(ref_wrapped_data_key)=48),
  publishing_ref_wrap_nonce BYTEA CHECK (octet_length(publishing_ref_wrap_nonce)=12),
  publishing_ref_wrapped_data_key BYTEA CHECK (octet_length(publishing_ref_wrapped_data_key)=48),
  claim_token BYTEA CHECK (octet_length(claim_token)=16),
  claim_started_at TIMESTAMPTZ,
  lease_expires_at TIMESTAMPTZ,
  reserved_bytes BIGINT NOT NULL DEFAULT 0 CHECK (reserved_bytes BETWEEN 0 AND 52428800),
  stage_id BYTEA CHECK (octet_length(stage_id)=16),
  captured_provider_mailbox_id TEXT,
  captured_provider_epoch BIGINT,
  captured_provider_raw_id TEXT,
  captured_projection_revision BIGINT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(account_id,logical_mailbox,message_id,part_id),
  FOREIGN KEY(account_id,logical_mailbox) REFERENCES node_logical_mailboxes(account_id,id) ON DELETE CASCADE,
  FOREIGN KEY(account_id,message_id,part_id) REFERENCES node_attachments(account_id,message_id,part_id) ON DELETE CASCADE,
  FOREIGN KEY(account_id,blob_id) REFERENCES node_attachment_blobs(account_id,blob_id) DEFERRABLE INITIALLY DEFERRED,
  CHECK (captured_provider_mailbox_id IS NULL OR octet_length(captured_provider_mailbox_id) BETWEEN 1 AND 512),
  CHECK (captured_provider_raw_id IS NULL OR octet_length(captured_provider_raw_id) BETWEEN 1 AND 512),
  CHECK (captured_provider_epoch IS NULL OR captured_provider_epoch BETWEEN 1 AND 9223372036854775807),
  CHECK (captured_projection_revision IS NULL OR captured_projection_revision BETWEEN 0 AND 9223372036854775807),
  CHECK (
    (state='remote' AND blob_id IS NULL AND ref_wrap_nonce IS NULL AND ref_wrapped_data_key IS NULL
      AND publishing_ref_wrap_nonce IS NULL AND publishing_ref_wrapped_data_key IS NULL
      AND claim_token IS NULL AND claim_started_at IS NULL AND lease_expires_at IS NULL AND reserved_bytes=0 AND stage_id IS NULL
      AND captured_provider_mailbox_id IS NULL AND captured_provider_epoch IS NULL
      AND captured_provider_raw_id IS NULL AND captured_projection_revision IS NULL)
    OR
    (state='hydrating' AND blob_id IS NULL AND ref_wrap_nonce IS NULL AND ref_wrapped_data_key IS NULL
      AND ((publishing_ref_wrap_nonce IS NULL AND publishing_ref_wrapped_data_key IS NULL)
        OR (publishing_ref_wrap_nonce IS NOT NULL AND publishing_ref_wrapped_data_key IS NOT NULL))
      AND claim_token IS NOT NULL AND claim_started_at IS NOT NULL AND lease_expires_at IS NOT NULL AND reserved_bytes=52428800
      AND captured_provider_mailbox_id IS NOT NULL AND captured_provider_epoch IS NOT NULL
      AND captured_provider_raw_id IS NOT NULL AND captured_projection_revision IS NOT NULL)
    OR
    (state='available' AND blob_id IS NOT NULL AND ref_wrap_nonce IS NOT NULL AND ref_wrapped_data_key IS NOT NULL
      AND publishing_ref_wrap_nonce IS NULL AND publishing_ref_wrapped_data_key IS NULL
      AND claim_token IS NULL AND claim_started_at IS NULL AND lease_expires_at IS NULL AND reserved_bytes=0 AND stage_id IS NULL
      AND captured_provider_mailbox_id IS NULL AND captured_provider_epoch IS NULL
      AND captured_provider_raw_id IS NULL AND captured_projection_revision IS NULL)
    OR
    (state='corrupt' AND blob_id IS NULL AND ref_wrap_nonce IS NULL AND ref_wrapped_data_key IS NULL
      AND publishing_ref_wrap_nonce IS NULL AND publishing_ref_wrapped_data_key IS NULL
      AND claim_token IS NULL AND claim_started_at IS NULL AND lease_expires_at IS NULL AND reserved_bytes=0 AND stage_id IS NULL
      AND captured_provider_mailbox_id IS NULL AND captured_provider_epoch IS NULL
      AND captured_provider_raw_id IS NULL AND captured_projection_revision IS NULL)
  )
);
CREATE INDEX node_attachment_bindings_claim
  ON node_attachment_bindings(account_id,state,lease_expires_at,logical_mailbox,message_id,part_id);
CREATE INDEX node_attachment_bindings_blob
  ON node_attachment_bindings(account_id,blob_id) WHERE blob_id IS NOT NULL;
CREATE UNIQUE INDEX node_attachment_bindings_stage_unique
  ON node_attachment_bindings(stage_id) WHERE stage_id IS NOT NULL;

-- A publishing intent can be retained only when its exact backend outcome is
-- ambiguous. This records the bounded opaque receipt tuple without claiming
-- deletion or releasing quota; a later authenticated receipt or proven
-- absence resolves the underlying blob transactionally.
CREATE TABLE node_attachment_publishing_cleanup (
  account_id UUID NOT NULL,
  blob_id BYTEA NOT NULL CHECK (octet_length(blob_id)=32),
  stage_id BYTEA NOT NULL CHECK (octet_length(stage_id)=16),
  publish_token BYTEA NOT NULL CHECK (octet_length(publish_token)=16),
  first_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  last_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(account_id,blob_id),
  FOREIGN KEY(account_id,blob_id) REFERENCES node_attachment_blobs(account_id,blob_id) ON DELETE CASCADE
);

-- The reconciler visits at most one bounded opaque backend page per pass.
-- Cursor bytes are adapter-private continuation tokens, keyed by a one-way
-- backend scope digest rather than a path, account, bucket key, or credential.
-- Deleting the row is the explicit end-of-namespace wrap to the beginning.
CREATE TABLE node_attachment_reconcile_cursors (
  scanner_scope BYTEA PRIMARY KEY CHECK (octet_length(scanner_scope)=32),
  cursor BYTEA NOT NULL CHECK (octet_length(cursor) BETWEEN 1 AND 4096),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

-- A blob becomes eligible for physical deletion only when its final current
-- authorization binding disappears. Provider-confirmed deletion reaches this
-- transition through the attachment cascade; a final ordinary membership
-- revocation reaches it directly. The tombstone timestamp is used only when
-- the provider has actually confirmed canonical deletion.
CREATE FUNCTION node_schedule_unreferenced_attachment_blob() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  confirmed TIMESTAMPTZ;
  scheduled TIMESTAMPTZ := clock_timestamp();
BEGIN
  IF TG_OP='INSERT' OR OLD.blob_id IS NULL THEN
    RETURN NULL;
  END IF;
  IF EXISTS (
    SELECT 1 FROM node_attachment_bindings
      WHERE account_id=OLD.account_id AND blob_id=OLD.blob_id AND state='available'
  ) THEN
    RETURN NULL;
  END IF;
  SELECT confirmed_at INTO confirmed
    FROM node_tombstones
    WHERE account_id=OLD.account_id AND message_id=OLD.message_id AND provider_confirmed
    LIMIT 1;
  UPDATE node_attachment_blobs
    SET state='deleting',delete_after=scheduled,
        hard_deadline=CASE WHEN confirmed IS NULL THEN scheduled + interval '24 hours'
                           ELSE confirmed + interval '24 hours' END,
        updated_at=scheduled
    WHERE account_id=OLD.account_id AND blob_id=OLD.blob_id AND state='available';
  RETURN NULL;
END;
$$;
CREATE TRIGGER node_schedule_unreferenced_attachment_blob_trigger
  AFTER DELETE OR UPDATE OF blob_id,state ON node_attachment_bindings
  FOR EACH ROW EXECUTE FUNCTION node_schedule_unreferenced_attachment_blob();

-- A quota row is created under the same serializable transaction that first
-- claims a hydration. There is no unlimited/default quota row in production.
CREATE TABLE node_attachment_quota (
  account_id UUID PRIMARY KEY REFERENCES node_accounts(id) ON DELETE CASCADE,
  limit_bytes BIGINT NOT NULL CHECK (limit_bytes BETWEEN 104857600 AND 9223372036854775807),
  used_bytes BIGINT NOT NULL DEFAULT 0 CHECK (used_bytes >= 0),
  reserved_bytes BIGINT NOT NULL DEFAULT 0 CHECK (reserved_bytes >= 0),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  CHECK (used_bytes + reserved_bytes <= limit_bytes)
);

-- Quota counters are a cached transactional aggregate, never an independent
-- source of truth. Recompute both exact sums at commit so direct SQL, a
-- partially restored transaction, or a missed application update cannot make
-- quota appear lower or higher than its charged blob and binding rows.
CREATE FUNCTION node_assert_attachment_quota_integrity(checked_account UUID)
RETURNS void LANGUAGE plpgsql AS $$
DECLARE
  stored_used BIGINT;
  stored_reserved BIGINT;
  exact_used BIGINT;
  exact_reserved BIGINT;
	quota_found BOOLEAN;
BEGIN
  SELECT used_bytes,reserved_bytes INTO stored_used,stored_reserved
    FROM node_attachment_quota WHERE account_id=checked_account;
	quota_found := FOUND;
  SELECT COALESCE(sum(plaintext_size),0) INTO exact_used
    FROM node_attachment_blobs
    WHERE account_id=checked_account AND state IN ('available','deleting','corrupt','cleanup_required');
  SELECT COALESCE(sum(reserved_bytes),0) INTO exact_reserved
    FROM node_attachment_bindings WHERE account_id=checked_account;
	IF NOT quota_found THEN
	  IF exact_used <> 0 OR exact_reserved <> 0 THEN
	    RAISE EXCEPTION 'attachment storage accounting requires quota row' USING ERRCODE='23514';
	  END IF;
    RETURN;
  END IF;
  IF stored_used IS DISTINCT FROM exact_used OR stored_reserved IS DISTINCT FROM exact_reserved THEN
    RAISE EXCEPTION 'attachment quota counters disagree with exact storage accounting' USING ERRCODE='23514';
  END IF;
END;
$$;

CREATE FUNCTION node_attachment_blob_quota_integrity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM node_assert_attachment_quota_integrity(CASE WHEN TG_OP='DELETE' THEN OLD.account_id ELSE NEW.account_id END);
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER node_attachment_blob_quota_integrity_trigger
  AFTER INSERT OR UPDATE OR DELETE ON node_attachment_blobs
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION node_attachment_blob_quota_integrity();

CREATE FUNCTION node_attachment_binding_quota_integrity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM node_assert_attachment_quota_integrity(CASE WHEN TG_OP='DELETE' THEN OLD.account_id ELSE NEW.account_id END);
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER node_attachment_binding_quota_integrity_trigger
  AFTER INSERT OR UPDATE OR DELETE ON node_attachment_bindings
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION node_attachment_binding_quota_integrity();

CREATE FUNCTION node_attachment_quota_integrity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM node_assert_attachment_quota_integrity(CASE WHEN TG_OP='DELETE' THEN OLD.account_id ELSE NEW.account_id END);
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER node_attachment_quota_integrity_trigger
  AFTER INSERT OR UPDATE OR DELETE ON node_attachment_quota
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION node_attachment_quota_integrity();

-- Every existing descriptor is remote. Bind only a logical mailbox with an
-- active provider membership; no legacy hydrated bit manufactures a wrapper.
INSERT INTO node_attachment_bindings(
  account_id,logical_mailbox,message_id,part_id,descriptor_generation,state
)
SELECT DISTINCT attachment.account_id,membership.logical_mailbox,attachment.message_id,
  attachment.part_id,attachment.descriptor_generation,'remote'
FROM node_attachments AS attachment
JOIN node_memberships AS membership
  ON membership.account_id=attachment.account_id
 AND membership.message_id=attachment.message_id
JOIN node_provider_mailboxes AS provider
  ON provider.account_id=membership.account_id
 AND provider.logical_mailbox=membership.logical_mailbox
 AND provider.provider_mailbox_id=membership.provider_mailbox_id
 AND provider.epoch=membership.epoch AND provider.active;

-- Deferred cross-row integrity: a binding can become available only with an
-- available blob whose plaintext facts agree with the descriptor aggregate;
-- an available blob must retain at least one available binding. Serializable
-- repository transactions make the checks race-safe, not best-effort.
CREATE FUNCTION node_attachment_binding_integrity() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  descriptor_digest BYTEA;
  descriptor_size BIGINT;
  descriptor_current_generation BIGINT;
  descriptor_hydrated BOOLEAN;
  descriptor_blob BYTEA;
  blob_state TEXT;
  blob_digest BYTEA;
  blob_size BIGINT;
BEGIN
  IF NEW.state <> 'available' THEN
    RETURN NULL;
  END IF;
  SELECT state,plaintext_digest,plaintext_size INTO blob_state,blob_digest,blob_size
    FROM node_attachment_blobs WHERE account_id=NEW.account_id AND blob_id=NEW.blob_id;
  IF blob_state IS DISTINCT FROM 'available' THEN
    RAISE EXCEPTION 'available attachment binding requires available blob' USING ERRCODE='23514';
  END IF;
  SELECT content_digest,actual_size,descriptor_generation,hydrated,blob_id
    INTO descriptor_digest,descriptor_size,descriptor_current_generation,descriptor_hydrated,descriptor_blob
    FROM node_attachments WHERE account_id=NEW.account_id AND message_id=NEW.message_id AND part_id=NEW.part_id;
  IF NOT descriptor_hydrated OR descriptor_current_generation IS DISTINCT FROM NEW.descriptor_generation
      OR descriptor_blob IS DISTINCT FROM NEW.blob_id OR descriptor_digest IS NULL OR descriptor_size IS NULL
      OR descriptor_digest IS DISTINCT FROM blob_digest OR descriptor_size IS DISTINCT FROM blob_size THEN
    RAISE EXCEPTION 'available attachment binding facts disagree' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER node_attachment_binding_integrity_trigger
  AFTER INSERT OR UPDATE ON node_attachment_bindings
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION node_attachment_binding_integrity();

CREATE FUNCTION node_assert_attachment_blob_integrity(checked_account UUID, checked_blob BYTEA)
RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  IF checked_blob IS NULL THEN
    RETURN;
  END IF;
  IF EXISTS (
    SELECT 1 FROM node_attachment_blobs
      WHERE account_id=checked_account AND blob_id=checked_blob AND state='available'
  ) AND NOT EXISTS (
    SELECT 1 FROM node_attachment_bindings
      WHERE account_id=checked_account AND blob_id=checked_blob AND state='available'
  ) THEN
    RAISE EXCEPTION 'available attachment blob requires available binding' USING ERRCODE='23514';
  END IF;
  IF EXISTS (
    SELECT 1 FROM node_attachment_blobs
      WHERE account_id=checked_account AND blob_id=checked_blob AND state='deleting'
  ) AND EXISTS (
    SELECT 1 FROM node_attachment_bindings
      WHERE account_id=checked_account AND blob_id=checked_blob
  ) THEN
    RAISE EXCEPTION 'deleting attachment blob retains binding' USING ERRCODE='23514';
  END IF;
END;
$$;

CREATE FUNCTION node_attachment_blob_integrity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM node_assert_attachment_blob_integrity(NEW.account_id, NEW.blob_id);
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER node_attachment_blob_integrity_trigger
  AFTER INSERT OR UPDATE ON node_attachment_blobs
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION node_attachment_blob_integrity();

-- A binding DELETE/UPDATE can orphan a formerly available blob without
-- touching the blob row.  Re-run the same deferred checks for its old and new
-- blob identities so direct SQL cannot bypass the zero-reference lifecycle.
CREATE FUNCTION node_attachment_binding_blob_integrity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'INSERT' THEN
    PERFORM node_assert_attachment_blob_integrity(OLD.account_id, OLD.blob_id);
  END IF;
  IF TG_OP <> 'DELETE' THEN
    PERFORM node_assert_attachment_blob_integrity(NEW.account_id, NEW.blob_id);
  END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER node_attachment_binding_blob_integrity_trigger
  AFTER INSERT OR UPDATE OR DELETE ON node_attachment_bindings
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION node_attachment_binding_blob_integrity();

-- A descriptor aggregate is a projection convenience, never an independent
-- authorization source.  This trigger makes a direct hydrated aggregate or a
-- generation swap fail unless its exact current bindings agree at commit.
CREATE FUNCTION node_attachment_descriptor_integrity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.hydrated THEN
    IF NOT EXISTS (
      SELECT 1 FROM node_attachment_bindings
        WHERE account_id=NEW.account_id AND message_id=NEW.message_id AND part_id=NEW.part_id
          AND descriptor_generation=NEW.descriptor_generation AND state='available'
          AND blob_id=NEW.blob_id
    ) THEN
      RAISE EXCEPTION 'hydrated attachment aggregate requires available binding' USING ERRCODE='23514';
    END IF;
  ELSIF EXISTS (
    SELECT 1 FROM node_attachment_bindings
      WHERE account_id=NEW.account_id AND message_id=NEW.message_id AND part_id=NEW.part_id
        AND state='available'
  ) THEN
    RAISE EXCEPTION 'remote attachment aggregate retains available binding' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER node_attachment_descriptor_integrity_trigger
  AFTER INSERT OR UPDATE ON node_attachments
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION node_attachment_descriptor_integrity();

-- A stage is owned by one hydrating claim.  The blob may appear only after the
-- stage is sealed, but once it is publishing the matching claim/stage pair is
-- mandatory and cannot be redirected to another descriptor.
CREATE FUNCTION node_attachment_publishing_integrity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.state='publishing' AND NOT EXISTS (
    SELECT 1 FROM node_attachment_bindings
      WHERE account_id=NEW.account_id AND state='hydrating' AND stage_id=NEW.stage_id
  ) THEN
    RAISE EXCEPTION 'publishing attachment blob requires hydrating stage owner' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER node_attachment_publishing_integrity_trigger
  AFTER INSERT OR UPDATE ON node_attachment_blobs
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION node_attachment_publishing_integrity();
