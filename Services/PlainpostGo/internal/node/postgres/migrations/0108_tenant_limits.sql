-- plainpost:expand
-- A hosted tenant's own limits (node-admin.tenant-limits.v1; crypto and
-- operations hygiene design §2.7): what Central derived from the plan of the
-- tenant's billing subject, as Sync Control set it. NULL is no document: the
-- cell's configured values apply. The members are the wire's (mailboxes,
-- scheduledSendsPerDay, recipientsPerMessage, dailyDownloadMB), each optional;
-- the Node checks their bounds and that none is above the cell's value before
-- it stores them, and the cell's value stays the ceiling when it reads them.
-- Additive: no earlier binary reads or writes the column. Like the rest of
-- node_tenants, the runtime role reaches it only through the SECURITY DEFINER
-- functions below.
ALTER TABLE node_tenants
  ADD COLUMN limits jsonb NULL CHECK (limits IS NULL OR (jsonb_typeof(limits) = 'object' AND octet_length(limits::text) <= 512));

-- Sets (or, with NULL, clears) tenant p_tenant's limits. Answers 'set', or
-- 'missing' for no such tenant and for the installation tenant; an erasing
-- tenant is refused.
CREATE FUNCTION plainpost_set_tenant_limits(p_tenant uuid, p_limits jsonb) RETURNS text
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  row_installation boolean;
  row_lifecycle text;
BEGIN
  SELECT t.installation, t.lifecycle INTO row_installation, row_lifecycle FROM node_tenants t WHERE t.tenant_id = p_tenant FOR UPDATE;
  IF NOT FOUND OR row_installation THEN
    RETURN 'missing';
  END IF;
  IF row_lifecycle = 'erasing' THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: erasing tenant';
  END IF;
  UPDATE node_tenants SET limits = p_limits, updated_at = clock_timestamp() WHERE tenant_id = p_tenant;
  RETURN 'set';
END
$$;

-- Tenant p_tenant's limits, NULL with none (and for no such tenant).
CREATE FUNCTION plainpost_tenant_limits(p_tenant uuid) RETURNS jsonb
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT limits FROM node_tenants WHERE tenant_id = p_tenant $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_set_tenant_limits(uuid, jsonb) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_limits(uuid) SET search_path = %I, pg_temp', current_schema());
END
$$;

REVOKE EXECUTE ON FUNCTION plainpost_set_tenant_limits(uuid, jsonb) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_limits(uuid) FROM PUBLIC;
