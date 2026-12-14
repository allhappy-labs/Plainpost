-- plainpost:expand
-- The tenant admin API (multi mode). Binary N (the P0-4 head) keeps working
-- on this schema: plainpost_tenant_by_host/by_id keep their five columns,
-- and the functions it calls only become stricter, with the same signature.

-- When Sync Control schedules a hosted tenant's pause and erase; NULL is
-- unscheduled.
ALTER TABLE node_tenants
  ADD COLUMN pauses_at timestamptz NULL,
  ADD COLUMN erases_at timestamptz NULL;

-- The directory functions of this binary: the 0073 pair plus the schedule.
-- A later contract migration drops the 0073 pair.
CREATE FUNCTION plainpost_tenant_record_by_host(p_origin text)
  RETURNS TABLE(tenant_id uuid, origin text, lifecycle text, installation boolean, created_at timestamptz, pauses_at timestamptz, erases_at timestamptz)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT tenant_id, origin, lifecycle, installation, created_at, pauses_at, erases_at FROM node_tenants WHERE origin = p_origin $$;

CREATE FUNCTION plainpost_tenant_record_by_id(p_tenant uuid)
  RETURNS TABLE(tenant_id uuid, origin text, lifecycle text, installation boolean, created_at timestamptz, pauses_at timestamptz, erases_at timestamptz)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT tenant_id, origin, lifecycle, installation, created_at, pauses_at, erases_at FROM node_tenants WHERE tenant_id = p_tenant $$;

-- A hosted tenant's origin has the public-origin shape of
-- Protocol/node-sync-v1/fixtures/origin-v1.json, exactly as Go
-- (enrollment.CanonicalEndpoint), Swift and Python check it: "https://", a
-- lowercase DNS name of at least two labels of 1-63 bytes of [a-z0-9-] that
-- neither start nor end with '-', at most 253 bytes, whose last label is not
-- an IPv4 part (all digits, or 0x and hex digits), not equal to or under a
-- reserved local name, then ':' and a port 1-65535 without a leading zero.
-- The 0073 checks (installation database, duplicate origin) are unchanged.
CREATE OR REPLACE FUNCTION plainpost_create_tenant(p_tenant uuid, p_origin text) RETURNS timestamptz
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  created timestamptz;
  host text;
  last_label text;
BEGIN
  IF EXISTS (SELECT 1 FROM node_tenants WHERE installation) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: installation database';
  END IF;
  IF p_origin IS NULL OR octet_length(p_origin) > 300
    OR p_origin !~ '^https://[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+:[1-9][0-9]{0,4}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: origin is not canonical';
  END IF;
  host := substring(p_origin FROM '^https://([^:]+):');
  last_label := substring(host FROM '([^.]+)$');
  IF octet_length(host) > 253
    OR substring(p_origin FROM ':([0-9]+)$')::integer > 65535
    OR last_label ~ '^([0-9]+|0x[0-9a-f]*)$'
    OR host ~ '(^|\.)(localhost|local|internal|home\.arpa|lan|test)$' THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: origin is not canonical';
  END IF;
  INSERT INTO node_tenants (tenant_id, origin) VALUES (p_tenant, p_origin) RETURNING node_tenants.created_at INTO created;
  RETURN created;
END
$$;

-- As 0073, and the installation tenant of a self-hosted Node has no
-- lifecycle to change: it is refused before anything else.
CREATE OR REPLACE FUNCTION plainpost_set_tenant_lifecycle(p_tenant uuid, p_lifecycle text) RETURNS boolean
  LANGUAGE plpgsql SECURITY DEFINER AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM node_tenants WHERE tenant_id = p_tenant AND installation) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: installation tenant';
  END IF;
  UPDATE node_tenants SET lifecycle = p_lifecycle, updated_at = clock_timestamp()
    WHERE tenant_id = p_tenant AND (lifecycle <> 'erasing' OR p_lifecycle = 'erasing');
  IF FOUND THEN
    RETURN true;
  END IF;
  IF EXISTS (SELECT 1 FROM node_tenants WHERE tenant_id = p_tenant) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: erasing tenant';
  END IF;
  RETURN false;
END
$$;

-- Sets (or, with NULL, clears) a hosted tenant's scheduled pause and erase.
-- False when the tenant does not exist; the installation tenant and an
-- erasing tenant are refused.
CREATE FUNCTION plainpost_set_tenant_schedule(p_tenant uuid, p_pauses_at timestamptz, p_erases_at timestamptz) RETURNS boolean
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  row_installation boolean;
  row_lifecycle text;
BEGIN
  SELECT installation, lifecycle INTO row_installation, row_lifecycle FROM node_tenants WHERE tenant_id = p_tenant FOR UPDATE;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  IF row_installation THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: installation tenant';
  END IF;
  IF row_lifecycle = 'erasing' THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: erasing tenant';
  END IF;
  UPDATE node_tenants SET pauses_at = p_pauses_at, erases_at = p_erases_at, updated_at = clock_timestamp() WHERE tenant_id = p_tenant;
  RETURN true;
END
$$;

-- Deletes an erasing hosted tenant and, through ON DELETE CASCADE, every
-- row it owns. False when the tenant does not exist; any other tenant (one
-- not erasing, or the installation tenant) is refused.
CREATE FUNCTION plainpost_delete_tenant(p_tenant uuid) RETURNS boolean
  LANGUAGE plpgsql SECURITY DEFINER AS $$
BEGIN
  DELETE FROM node_tenants WHERE tenant_id = p_tenant AND NOT installation AND lifecycle = 'erasing';
  IF FOUND THEN
    RETURN true;
  END IF;
  IF EXISTS (SELECT 1 FROM node_tenants WHERE tenant_id = p_tenant) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: tenant not erasing';
  END IF;
  RETURN false;
END
$$;

-- Every tenant table cascades from node_tenants, so deleting a self-hosted
-- Node's installation row would erase the Node. No role may: a row DELETE of
-- it, and a TRUNCATE while it exists, are refused. The trigger function runs
-- as the invoker.
CREATE FUNCTION plainpost_keep_installation_tenant() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    IF OLD.installation THEN
      RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: installation tenant';
    END IF;
    RETURN OLD;
  END IF;
  IF EXISTS (SELECT 1 FROM node_tenants WHERE installation) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: installation tenant';
  END IF;
  RETURN NULL;
END
$$;

CREATE TRIGGER node_tenants_keep_installation BEFORE DELETE ON node_tenants
  FOR EACH ROW EXECUTE FUNCTION plainpost_keep_installation_tenant();
CREATE TRIGGER node_tenants_keep_installation_truncate BEFORE TRUNCATE ON node_tenants
  FOR EACH STATEMENT EXECUTE FUNCTION plainpost_keep_installation_tenant();

-- CREATE OR REPLACE resets a function's SET clauses, so the two re-created
-- functions are pinned again with the new ones.
DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_tenant_record_by_host(text) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_record_by_id(uuid) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_create_tenant(uuid, text) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_set_tenant_lifecycle(uuid, text) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_set_tenant_schedule(uuid, timestamptz, timestamptz) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_delete_tenant(uuid) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_keep_installation_tenant() SET search_path = %I, pg_temp', current_schema());
END
$$;

-- New functions are executable by PUBLIC by default; the definers are for
-- the owner and, through GrantRuntimeRole, the multi-mode runtime role only.
-- CREATE OR REPLACE keeps the 0073 grants; revoking again is a no-op.
REVOKE EXECUTE ON FUNCTION plainpost_tenant_record_by_host(text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_record_by_id(uuid) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_create_tenant(uuid, text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_set_tenant_lifecycle(uuid, text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_set_tenant_schedule(uuid, timestamptz, timestamptz) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_delete_tenant(uuid) FROM PUBLIC;
