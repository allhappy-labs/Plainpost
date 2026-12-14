-- plainpost:expand
-- The attachment trigger functions addressed rows by account_id alone and left
-- the tenant to row-level security. That does not confine the BYPASSRLS
-- migrator (operations tenant-import) or the owner running a cascade
-- (plainpost_delete_tenant), and account IDs are unique per tenant only, so
-- there another tenant's rows answered these checks, were locked, and could be
-- updated. Each statement now names the tenant too. For one tenant's rows, the
-- only rows RLS ever showed them, nothing changes. Same security (invoker) and
-- settings; only the assertion functions' signatures change, and an older
-- binary never calls those itself.

CREATE FUNCTION node_assert_attachment_blob_integrity(checked_tenant uuid, checked_account uuid, checked_blob bytea) RETURNS void
  LANGUAGE plpgsql AS $$
BEGIN
  IF checked_blob IS NULL THEN
    RETURN;
  END IF;
  IF EXISTS (
    SELECT 1 FROM node_attachment_blobs
      WHERE tenant_id=checked_tenant AND account_id=checked_account AND blob_id=checked_blob AND state='available'
  ) AND NOT EXISTS (
    SELECT 1 FROM node_attachment_bindings
      WHERE tenant_id=checked_tenant AND account_id=checked_account AND blob_id=checked_blob AND state='available'
  ) THEN
    RAISE EXCEPTION 'available attachment blob requires available binding' USING ERRCODE='23514';
  END IF;
  IF EXISTS (
    SELECT 1 FROM node_attachment_blobs
      WHERE tenant_id=checked_tenant AND account_id=checked_account AND blob_id=checked_blob AND state='deleting'
  ) AND EXISTS (
    SELECT 1 FROM node_attachment_bindings
      WHERE tenant_id=checked_tenant AND account_id=checked_account AND blob_id=checked_blob
  ) THEN
    RAISE EXCEPTION 'deleting attachment blob retains binding' USING ERRCODE='23514';
  END IF;
END;
$$;

CREATE FUNCTION node_assert_attachment_quota_integrity(checked_tenant uuid, checked_account uuid) RETURNS void
  LANGUAGE plpgsql AS $$
DECLARE
  stored_used BIGINT;
  stored_reserved BIGINT;
  exact_used BIGINT;
  exact_reserved BIGINT;
  quota_found BOOLEAN;
BEGIN
  SELECT used_bytes,reserved_bytes INTO stored_used,stored_reserved
    FROM node_attachment_quota WHERE tenant_id=checked_tenant AND account_id=checked_account;
  quota_found := FOUND;
  SELECT COALESCE(sum(plaintext_size),0) INTO exact_used
    FROM node_attachment_blobs
    WHERE tenant_id=checked_tenant AND account_id=checked_account AND state IN ('available','deleting','corrupt','cleanup_required');
  SELECT COALESCE(sum(reserved_bytes),0) INTO exact_reserved
    FROM node_attachment_bindings WHERE tenant_id=checked_tenant AND account_id=checked_account;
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

-- The runtime role runs these inside its own writes. A role that may execute
-- the old assertion may execute the new one from this commit on, not only from
-- the next GrantRuntimeRole, so a running Node's writes keep working.
DO $$
DECLARE
  grantee_name text;
  pair record;
BEGIN
  FOR pair IN SELECT * FROM (VALUES
    ('node_assert_attachment_blob_integrity(uuid, bytea)'::regprocedure, 'node_assert_attachment_blob_integrity(uuid, uuid, bytea)'),
    ('node_assert_attachment_quota_integrity(uuid)'::regprocedure, 'node_assert_attachment_quota_integrity(uuid, uuid)')) AS t(old_function, new_function)
  LOOP
    FOR grantee_name IN
      SELECT quote_ident(r.rolname) FROM pg_proc p, aclexplode(p.proacl) AS acl JOIN pg_roles r ON r.oid = acl.grantee
        WHERE p.oid = pair.old_function AND acl.privilege_type = 'EXECUTE'
    LOOP
      EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO %s', pair.new_function, grantee_name);
    END LOOP;
  END LOOP;
END
$$;

CREATE OR REPLACE FUNCTION node_attachment_binding_blob_integrity() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'INSERT' THEN
    PERFORM node_assert_attachment_blob_integrity(OLD.tenant_id, OLD.account_id, OLD.blob_id);
  END IF;
  IF TG_OP <> 'DELETE' THEN
    PERFORM node_assert_attachment_blob_integrity(NEW.tenant_id, NEW.account_id, NEW.blob_id);
  END IF;
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION node_attachment_binding_integrity() RETURNS trigger
  LANGUAGE plpgsql AS $$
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
    FROM node_attachment_blobs WHERE tenant_id=NEW.tenant_id AND account_id=NEW.account_id AND blob_id=NEW.blob_id;
  IF blob_state IS DISTINCT FROM 'available' THEN
    RAISE EXCEPTION 'available attachment binding requires available blob' USING ERRCODE='23514';
  END IF;
  SELECT content_digest,actual_size,descriptor_generation,hydrated,blob_id
    INTO descriptor_digest,descriptor_size,descriptor_current_generation,descriptor_hydrated,descriptor_blob
    FROM node_attachments WHERE tenant_id=NEW.tenant_id AND account_id=NEW.account_id AND message_id=NEW.message_id AND part_id=NEW.part_id;
  IF NOT descriptor_hydrated OR descriptor_current_generation IS DISTINCT FROM NEW.descriptor_generation
      OR descriptor_blob IS DISTINCT FROM NEW.blob_id OR descriptor_digest IS NULL OR descriptor_size IS NULL
      OR descriptor_digest IS DISTINCT FROM blob_digest OR descriptor_size IS DISTINCT FROM blob_size THEN
    RAISE EXCEPTION 'available attachment binding facts disagree' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION node_attachment_binding_quota_integrity() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' THEN
    PERFORM node_assert_attachment_quota_integrity(OLD.tenant_id, OLD.account_id);
  ELSE
    PERFORM node_assert_attachment_quota_integrity(NEW.tenant_id, NEW.account_id);
  END IF;
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION node_attachment_blob_integrity() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  PERFORM node_assert_attachment_blob_integrity(NEW.tenant_id, NEW.account_id, NEW.blob_id);
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION node_attachment_blob_quota_integrity() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' THEN
    PERFORM node_assert_attachment_quota_integrity(OLD.tenant_id, OLD.account_id);
  ELSE
    PERFORM node_assert_attachment_quota_integrity(NEW.tenant_id, NEW.account_id);
  END IF;
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION node_attachment_descriptor_integrity() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.hydrated THEN
    IF NOT EXISTS (
      SELECT 1 FROM node_attachment_bindings
        WHERE tenant_id=NEW.tenant_id AND account_id=NEW.account_id AND message_id=NEW.message_id AND part_id=NEW.part_id
          AND descriptor_generation=NEW.descriptor_generation AND state='available'
          AND blob_id=NEW.blob_id
    ) THEN
      RAISE EXCEPTION 'hydrated attachment aggregate requires available binding' USING ERRCODE='23514';
    END IF;
  ELSIF EXISTS (
    SELECT 1 FROM node_attachment_bindings
      WHERE tenant_id=NEW.tenant_id AND account_id=NEW.account_id AND message_id=NEW.message_id AND part_id=NEW.part_id
        AND state='available'
  ) THEN
    RAISE EXCEPTION 'remote attachment aggregate retains available binding' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION node_attachment_publishing_integrity() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.state='publishing' AND NOT EXISTS (
    SELECT 1 FROM node_attachment_bindings
      WHERE tenant_id=NEW.tenant_id AND account_id=NEW.account_id AND state='hydrating' AND stage_id=NEW.stage_id
  ) THEN
    RAISE EXCEPTION 'publishing attachment blob requires hydrating stage owner' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION node_attachment_quota_integrity() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' THEN
    PERFORM node_assert_attachment_quota_integrity(OLD.tenant_id, OLD.account_id);
  ELSE
    PERFORM node_assert_attachment_quota_integrity(NEW.tenant_id, NEW.account_id);
  END IF;
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION node_enforce_attachment_limits() RETURNS trigger
  LANGUAGE plpgsql AS $$
DECLARE
  attachment_count INTEGER;
  metadata_bytes BIGINT;
BEGIN
  PERFORM 1 FROM node_messages WHERE tenant_id=NEW.tenant_id AND account_id=NEW.account_id AND id=NEW.message_id FOR UPDATE;
  SELECT count(*), COALESCE(sum(octet_length(part_id) + octet_length(filename) + octet_length(mime) + COALESCE(octet_length(content_digest), 0)), 0)
    INTO attachment_count, metadata_bytes
    FROM node_attachments
    WHERE tenant_id=NEW.tenant_id AND account_id=NEW.account_id AND message_id=NEW.message_id;
  IF attachment_count > 256 OR metadata_bytes > 65536 THEN
    RAISE EXCEPTION 'node attachment projection exceeds bounded metadata' USING ERRCODE = '23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION node_schedule_unreferenced_attachment_blob() RETURNS trigger
  LANGUAGE plpgsql AS $$
DECLARE
  confirmed TIMESTAMPTZ;
  scheduled TIMESTAMPTZ := clock_timestamp();
BEGIN
  IF TG_OP='INSERT' OR OLD.blob_id IS NULL THEN
    RETURN NULL;
  END IF;
  IF EXISTS (
    SELECT 1 FROM node_attachment_bindings
      WHERE tenant_id=OLD.tenant_id AND account_id=OLD.account_id AND blob_id=OLD.blob_id AND state='available'
  ) THEN
    RETURN NULL;
  END IF;
  SELECT confirmed_at INTO confirmed
    FROM node_tombstones
    WHERE tenant_id=OLD.tenant_id AND account_id=OLD.account_id AND message_id=OLD.message_id AND provider_confirmed
    LIMIT 1;
  UPDATE node_attachment_blobs
    SET state='deleting',delete_after=scheduled,
        hard_deadline=CASE WHEN confirmed IS NULL THEN scheduled + interval '24 hours'
                           ELSE confirmed + interval '24 hours' END,
        updated_at=scheduled
    WHERE tenant_id=OLD.tenant_id AND account_id=OLD.account_id AND blob_id=OLD.blob_id AND state='available';
  RETURN NULL;
END;
$$;

DROP FUNCTION node_assert_attachment_blob_integrity(uuid, bytea);
DROP FUNCTION node_assert_attachment_quota_integrity(uuid);
