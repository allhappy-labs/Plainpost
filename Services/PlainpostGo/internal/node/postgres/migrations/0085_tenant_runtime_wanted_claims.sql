-- plainpost:expand
-- A claim round that also takes the tenants a device is waiting for. A
-- process that answers a device request for a tenant with no live holder
-- (an empty 503) names that tenant in p_want on its next round, and the round
-- claims it if it is still free or expired, even when this holder is at its
-- fair share. Otherwise the only process the device reaches (the edge routes
-- by Host) may be at its share while the process under it waits a whole
-- round interval, and turn-on waits with it. Every other rule is 0080's: an
-- erasing tenant, an excluded one and one another holder holds live are never
-- taken, at most p_max_new tenants are claimed in all, and the wanted tenants
-- count against the fair-share claims of the same round. Concurrent claimers
-- skip each other's locked tenants, and the conflict arm re-checks expiry on
-- the newest row version, so a tenant still has one live holder. Additive:
-- the five-argument function stays for an earlier binary.
CREATE FUNCTION plainpost_claim_tenant_runtimes(p_holder text, p_address text, p_ttl interval, p_max_new int, p_exclude uuid[], p_want uuid[])
  RETURNS TABLE(tenant_id uuid, fence bigint)
  LANGUAGE plpgsql SECURITY DEFINER AS $$
#variable_conflict use_column
DECLARE
  tenants bigint;
  holders bigint;
  held bigint;
  taken bigint := 0;
  wanted bigint;
BEGIN
  IF p_ttl IS NULL OR p_ttl <= interval '0' OR p_max_new IS NULL OR p_max_new < 0 THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid tenant runtime claim';
  END IF;
  UPDATE node_tenant_runtime_leases lease
    SET expires_at = now() + p_ttl, address = p_address
    WHERE lease.holder = p_holder AND lease.expires_at > now() AND NOT (lease.tenant_id = ANY(coalesce(p_exclude, '{}'::uuid[])))
      AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND t.lifecycle = 'erasing');
  GET DIAGNOSTICS held = ROW_COUNT;
  IF p_max_new > 0 AND cardinality(coalesce(p_want, '{}'::uuid[])) > 0 THEN
    INSERT INTO node_tenant_runtime_leases AS lease (tenant_id, holder, address, fence, expires_at)
      SELECT free.tenant_id, p_holder, p_address, 1, now() + p_ttl FROM (
        SELECT t.tenant_id FROM node_tenants t
          LEFT JOIN node_tenant_runtime_leases existing ON existing.tenant_id = t.tenant_id
          WHERE t.tenant_id = ANY(p_want) AND t.lifecycle <> 'erasing' AND (existing.tenant_id IS NULL OR existing.expires_at <= now())
            AND NOT (t.tenant_id = ANY(coalesce(p_exclude, '{}'::uuid[])))
          ORDER BY t.tenant_id
          LIMIT p_max_new
          FOR NO KEY UPDATE OF t SKIP LOCKED) free
      ON CONFLICT (tenant_id) DO UPDATE
        SET holder = excluded.holder, address = excluded.address, fence = lease.fence + 1, expires_at = excluded.expires_at
        WHERE lease.expires_at <= now();
    GET DIAGNOSTICS taken = ROW_COUNT;
  END IF;
  SELECT count(*) INTO tenants FROM node_tenants WHERE lifecycle <> 'erasing';
  SELECT count(*) INTO holders FROM (
    SELECT holder FROM node_tenant_runtime_leases WHERE expires_at > now()
    UNION SELECT p_holder) live;
  wanted := LEAST(p_max_new - taken, ceil(tenants::numeric / holders)::bigint - held - taken);
  IF wanted > 0 THEN
    INSERT INTO node_tenant_runtime_leases AS lease (tenant_id, holder, address, fence, expires_at)
      SELECT free.tenant_id, p_holder, p_address, 1, now() + p_ttl FROM (
        SELECT t.tenant_id FROM node_tenants t
          LEFT JOIN node_tenant_runtime_leases existing ON existing.tenant_id = t.tenant_id
          WHERE t.lifecycle <> 'erasing' AND (existing.tenant_id IS NULL OR existing.expires_at <= now())
            AND NOT (t.tenant_id = ANY(coalesce(p_exclude, '{}'::uuid[])))
          ORDER BY t.tenant_id
          LIMIT wanted
          FOR NO KEY UPDATE OF t SKIP LOCKED) free
      ON CONFLICT (tenant_id) DO UPDATE
        SET holder = excluded.holder, address = excluded.address, fence = lease.fence + 1, expires_at = excluded.expires_at
        WHERE lease.expires_at <= now();
  END IF;
  RETURN QUERY SELECT lease.tenant_id, lease.fence FROM node_tenant_runtime_leases lease
    WHERE lease.holder = p_holder AND lease.expires_at > now() AND NOT (lease.tenant_id = ANY(coalesce(p_exclude, '{}'::uuid[])))
      AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND t.lifecycle = 'erasing')
    ORDER BY lease.tenant_id;
END
$$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_claim_tenant_runtimes(text, text, interval, int, uuid[], uuid[]) SET search_path = %I, pg_temp', current_schema());
END
$$;

-- Only the owner and the multi-mode runtime role (GrantRuntimeRole) may call
-- it.
REVOKE EXECUTE ON FUNCTION plainpost_claim_tenant_runtimes(text, text, interval, int, uuid[], uuid[]) FROM PUBLIC;
