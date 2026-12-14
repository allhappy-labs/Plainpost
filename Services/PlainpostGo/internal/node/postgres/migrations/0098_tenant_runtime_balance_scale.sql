-- plainpost:expand
-- The lease round stays linear in the cell's tenants.
--
-- Every renewal moves every live lease's expires_at past the newest value the
-- last ANALYZE saw, and expires_at has no index (one would make every renewal a
-- non-HOT update), so between autoanalyzes the planner estimates
-- `expires_at > now()` at one row. 0086's balance read anti-joined every tenant
-- against the live leases for its free sample, and with that estimate planned
-- it as a nested loop over a materialized scan of every lease: tenants x leases
-- comparisons, 0.5 s at 4,000 tenants and 1.2 s at 10,000, past the round's
-- 2 s bound soon after. The free sample is now an outer join on the lease's
-- primary key, the shape the claim already uses: the estimate of the expiry
-- filter no longer decides the join, which is a merge of the two primary keys
-- (or index probes), and stops at the sixteenth free tenant. The holder counts
-- take each live holder once before they look it up among the check-ins,
-- instead of once per lease. Results are unchanged.
--
-- The lease table is renewed in one UPDATE per holder per round. At the
-- default fillfactor every page is full, so a renewal finds no room for the new
-- row versions on the same page and most renewals move rows to new pages: at
-- 4,000 tenants the bench's table was 4,572 pages (36 MB) for 4,000 rows, read
-- whole by every renewal, claim and balance. At fillfactor 40 a page keeps room
-- for every row's next version (HOT, pruned on the next visit), so the table
-- stays near its live size. CLUSTER rewrites the existing table once at the new
-- fillfactor (a short exclusive lock on a small table); SET WITHOUT CLUSTER
-- leaves no clustering mark behind.
ALTER TABLE node_tenant_runtime_leases SET (fillfactor = 40);
CLUSTER node_tenant_runtime_leases USING node_tenant_runtime_leases_pkey;
ALTER TABLE node_tenant_runtime_leases SET WITHOUT CLUSTER;

CREATE OR REPLACE FUNCTION plainpost_tenant_runtime_balance(p_holder text, p_ttl interval, p_ready boolean)
  RETURNS TABLE(tenants bigint, holders bigint, held bigint, ready_others bigint, free_sample uuid[])
  LANGUAGE plpgsql SECURITY DEFINER AS $$
#variable_conflict use_column
BEGIN
  IF p_holder IS NULL OR length(p_holder) NOT BETWEEN 1 AND 128 OR p_ttl IS NULL OR p_ttl < interval '0' OR p_ttl > interval '5 minutes' OR p_ready IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid tenant runtime balance';
  END IF;
  DELETE FROM node_tenant_runtime_holders WHERE seen_until <= now() OR (p_ttl = interval '0' AND holder = p_holder);
  IF p_ttl > interval '0' THEN
    INSERT INTO node_tenant_runtime_holders AS checked (holder, seen_until, ready) VALUES (p_holder, now() + p_ttl, p_ready)
      ON CONFLICT (holder) DO UPDATE SET seen_until = excluded.seen_until, ready = excluded.ready;
  END IF;
  RETURN QUERY
  WITH lease_holders AS MATERIALIZED (
    -- Each holder with a live lease, once.
    SELECT DISTINCT lease.holder FROM node_tenant_runtime_leases lease WHERE lease.expires_at > now()),
  unchecked AS MATERIALIZED (
    -- Those with no live check-in: an earlier binary, which counts through its
    -- leases (and as ready).
    SELECT l.holder FROM lease_holders l
      WHERE NOT EXISTS (SELECT 1 FROM node_tenant_runtime_holders h WHERE h.holder = l.holder AND h.seen_until > now()))
  SELECT
    (SELECT count(*) FROM node_tenants t WHERE t.lifecycle <> 'erasing'),
    (SELECT count(*) FROM (
      SELECT h.holder FROM node_tenant_runtime_holders h WHERE h.seen_until > now() AND h.ready
      UNION SELECT u.holder FROM unchecked u
      UNION SELECT p_holder) live),
    (SELECT count(*) FROM node_tenant_runtime_leases lease
      WHERE lease.holder = p_holder AND lease.expires_at > now()
        AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND t.lifecycle = 'erasing')),
    (SELECT count(*) FROM (
      SELECT h.holder FROM node_tenant_runtime_holders h WHERE h.seen_until > now() AND h.ready AND h.holder <> p_holder
      UNION SELECT u.holder FROM unchecked u WHERE u.holder <> p_holder) others),
    ARRAY(SELECT t.tenant_id FROM node_tenants t
      LEFT JOIN node_tenant_runtime_leases lease ON lease.tenant_id = t.tenant_id
      WHERE t.lifecycle <> 'erasing' AND (lease.tenant_id IS NULL OR lease.expires_at <= now())
      ORDER BY t.tenant_id LIMIT 16);
END
$$;

-- CREATE OR REPLACE keeps the grants (0086 revoked PUBLIC) but not the pinned
-- search_path.
DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_tenant_runtime_balance(text, interval, boolean) SET search_path = %I, pg_temp', current_schema());
END
$$;
