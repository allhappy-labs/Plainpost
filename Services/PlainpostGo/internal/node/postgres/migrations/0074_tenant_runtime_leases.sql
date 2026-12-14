-- plainpost:expand
-- Tenant runtime leases: in multi mode one Node process holds each tenant's
-- whole runtime (mailboxes, scheduler, rules, retention and API) through a row
-- lease. This is a directory table, like node_tenants: no tenant_id setting and
-- no row-level security. The runtime role has no privilege on it and reaches
-- it only through the SECURITY DEFINER functions below. Every time is the
-- database's now(), the start of the calling transaction, so holders on
-- different hosts never compare their own clocks.
CREATE TABLE node_tenant_runtime_leases (
  tenant_id uuid PRIMARY KEY REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  holder text NOT NULL CHECK (length(holder) BETWEEN 1 AND 128),
  address text NOT NULL CHECK (length(address) BETWEEN 1 AND 2048),
  fence bigint NOT NULL,
  expires_at timestamptz NOT NULL);

-- One claim round of p_holder. It drops this holder's leases on erasing
-- tenants, renews its other live leases, then claims at most
-- LEAST(p_max_new, cap - held) tenants that have no live lease, where cap is
-- the fair share ceil(tenants / live holders) counting p_holder. It never
-- releases a lease to make room (a process that joins late takes only free or
-- expired tenants). A claimed lease's fence is the previous fence plus one, so
-- a fence never repeats for a tenant. It returns every lease p_holder holds.
-- p_exclude names tenants p_holder must shed: their leases are neither
-- renewed, claimed nor returned, so they lapse at their expiry (a runtime
-- that could not be stopped gives its tenant up to another process).
CREATE FUNCTION plainpost_claim_tenant_runtimes(p_holder text, p_address text, p_ttl interval, p_max_new int, p_exclude uuid[])
  RETURNS TABLE(tenant_id uuid, fence bigint)
  LANGUAGE plpgsql SECURITY DEFINER AS $$
#variable_conflict use_column
DECLARE
  tenants bigint;
  holders bigint;
  held bigint;
  wanted bigint;
BEGIN
  IF p_ttl IS NULL OR p_ttl <= interval '0' OR p_max_new IS NULL OR p_max_new < 0 THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid tenant runtime claim';
  END IF;
  DELETE FROM node_tenant_runtime_leases lease
    USING node_tenants t
    WHERE lease.tenant_id = t.tenant_id AND lease.holder = p_holder AND t.lifecycle = 'erasing';
  UPDATE node_tenant_runtime_leases
    SET expires_at = now() + p_ttl, address = p_address
    WHERE holder = p_holder AND expires_at > now() AND NOT (tenant_id = ANY(coalesce(p_exclude, '{}'::uuid[])));
  GET DIAGNOSTICS held = ROW_COUNT;
  SELECT count(*) INTO tenants FROM node_tenants WHERE lifecycle <> 'erasing';
  SELECT count(*) INTO holders FROM (
    SELECT holder FROM node_tenant_runtime_leases WHERE expires_at > now()
    UNION SELECT p_holder) live;
  wanted := LEAST(p_max_new, ceil(tenants::numeric / holders)::bigint - held);
  IF wanted > 0 THEN
    -- A concurrent claimer skips the tenants this round locked. NO KEY UPDATE
    -- does not conflict with the KEY SHARE lock that every tenant-table insert
    -- takes through its foreign key to node_tenants, so a claim neither skips
    -- nor blocks a tenant that is being written. The conflict arm re-checks
    -- expiry on the newest row version, so a renewal that committed meanwhile
    -- keeps its lease.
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
    ORDER BY lease.tenant_id;
END
$$;

-- Whether p_holder still holds p_tenant's lease at fence p_fence, unexpired.
CREATE FUNCTION plainpost_tenant_runtime_held(p_holder text, p_tenant uuid, p_fence bigint) RETURNS boolean
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT EXISTS (SELECT 1 FROM node_tenant_runtime_leases
    WHERE tenant_id = p_tenant AND holder = p_holder AND fence = p_fence AND expires_at > now()) $$;

-- Ends p_holder's tenure p_fence of p_tenant at once. The row stays,
-- expired, so the next claim's fence keeps rising. Another holder's lease,
-- and a later tenure of the same holder (a re-claim at a higher fence), are
-- untouched.
CREATE FUNCTION plainpost_release_tenant_runtime(p_holder text, p_tenant uuid, p_fence bigint) RETURNS void
  LANGUAGE sql SECURITY DEFINER
  AS $$ UPDATE node_tenant_runtime_leases SET expires_at = LEAST(expires_at, now())
    WHERE tenant_id = p_tenant AND holder = p_holder AND fence = p_fence $$;

-- The live holder of p_tenant and its cell address; no row when none.
CREATE FUNCTION plainpost_tenant_runtime_holder(p_tenant uuid)
  RETURNS TABLE(holder text, address text)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT holder, address FROM node_tenant_runtime_leases WHERE tenant_id = p_tenant AND expires_at > now() $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_claim_tenant_runtimes(text, text, interval, int, uuid[]) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_runtime_held(text, uuid, bigint) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_release_tenant_runtime(text, uuid, bigint) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_runtime_holder(uuid) SET search_path = %I, pg_temp', current_schema());
END
$$;

-- Only the owner and the multi-mode runtime role (GrantRuntimeRole) may call
-- them.
REVOKE EXECUTE ON FUNCTION plainpost_claim_tenant_runtimes(text, text, interval, int, uuid[]) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_runtime_held(text, uuid, bigint) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_release_tenant_runtime(text, uuid, bigint) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_runtime_holder(uuid) FROM PUBLIC;
