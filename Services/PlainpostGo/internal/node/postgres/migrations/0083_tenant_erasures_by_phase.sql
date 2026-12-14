-- plainpost:expand
-- The erase receipts in one phase, oldest first (the tenant admin's
-- GET /admin/v1/erasures?phase=, which Sync Control reads to reconcile
-- erases it has not confirmed). Additive: no earlier binary calls it. Tenant
-- IDs, phases and request times only; never content. The runtime role has no
-- direct grant on node_tenant_erasures, so it reads them only through this
-- definer, as through the others of 0080.
CREATE FUNCTION plainpost_tenant_erasures_in_phase(p_phase text, p_limit int)
  RETURNS TABLE(tenant_id uuid, phase text, requested_at timestamptz)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT e.tenant_id, e.phase, e.requested_at FROM node_tenant_erasures e
        WHERE e.phase = p_phase ORDER BY e.requested_at, e.tenant_id LIMIT p_limit $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_tenant_erasures_in_phase(text, int) SET search_path = %I, pg_temp', current_schema());
END
$$;

REVOKE EXECUTE ON FUNCTION plainpost_tenant_erasures_in_phase(text, int) FROM PUBLIC;
