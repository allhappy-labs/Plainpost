-- plainpost:expand
-- Tenant directory functions and per-tenant bootstrap verifiers. The directory
-- functions are SECURITY DEFINER so a runtime role with no privilege on
-- node_tenants can resolve, create and transition tenants, and nothing else.
-- plainpost_tenant_by_host takes CanonicalOrigin(Host); it does not
-- canonicalize again.
CREATE FUNCTION plainpost_tenant_by_host(p_origin text)
  RETURNS TABLE(tenant_id uuid, origin text, lifecycle text, installation boolean, created_at timestamptz)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT tenant_id, origin, lifecycle, installation, created_at FROM node_tenants WHERE origin = p_origin $$;

CREATE FUNCTION plainpost_tenant_by_id(p_tenant uuid)
  RETURNS TABLE(tenant_id uuid, origin text, lifecycle text, installation boolean, created_at timestamptz)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT tenant_id, origin, lifecycle, installation, created_at FROM node_tenants WHERE tenant_id = p_tenant $$;

-- A hosted tenant never joins a self-hosted installation's database. A
-- duplicate origin fails on node_tenants_origin_key (23505).
CREATE FUNCTION plainpost_create_tenant(p_tenant uuid, p_origin text) RETURNS timestamptz
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  created timestamptz;
BEGIN
  IF EXISTS (SELECT 1 FROM node_tenants WHERE installation) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: installation database';
  END IF;
  INSERT INTO node_tenants (tenant_id, origin) VALUES (p_tenant, p_origin) RETURNING node_tenants.created_at INTO created;
  RETURN created;
END
$$;

-- False when the tenant does not exist. Erasing is terminal: a tenant that
-- is erasing never moves to another lifecycle (the runtime lease claim drops
-- an erasing tenant's lease row, so a later tenure would restart its fences
-- at 1 and a stale fence could match it).
CREATE FUNCTION plainpost_set_tenant_lifecycle(p_tenant uuid, p_lifecycle text) RETURNS boolean
  LANGUAGE plpgsql SECURITY DEFINER AS $$
BEGIN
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

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_tenant_by_host(text) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_by_id(uuid) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_create_tenant(uuid, text) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_set_tenant_lifecycle(uuid, text) SET search_path = %I, pg_temp', current_schema());
END
$$;

-- SECURITY DEFINER functions run with the owner's rights, so only the roles
-- that need one may call it: the owner (single mode, the migrator), and the
-- multi-mode runtime role through GrantRuntimeRole. plainpost_tenant_default()
-- is a column default, so every role that inserts tenant rows needs it.
-- plainpost_installation_tenant() writes node_tenants and is for the
-- single-mode owner only.
REVOKE EXECUTE ON FUNCTION plainpost_tenant_default() FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_installation_tenant() FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_by_host(text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_by_id(uuid) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_create_tenant(uuid, text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_set_tenant_lifecycle(uuid, text) FROM PUBLIC;

-- The bootstrap verifier descriptor of each tenant (multi mode stores it here
-- instead of PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE).
CREATE TABLE node_bootstrap_verifiers (
  tenant_id uuid PRIMARY KEY DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  descriptor bytea NOT NULL CHECK (octet_length(descriptor) BETWEEN 1 AND 4096),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp());

ALTER TABLE node_bootstrap_verifiers ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_bootstrap_verifiers FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_bootstrap_verifiers
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
