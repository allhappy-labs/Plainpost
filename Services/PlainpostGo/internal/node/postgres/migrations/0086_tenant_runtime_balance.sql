-- plainpost:expand
-- Tenant runtime balance. A process that holds clearly more than its fair
-- share hands tenants over to the others, and needs the share to decide:
-- the tenants a claim round may take, the live holders, and how many it
-- holds. A process that holds no lease (one that restarted after another
-- took every tenant) is exactly the one that needs tenants, yet the lease
-- table cannot show it: node_tenant_runtime_holders is its check-in. Every
-- process calls plainpost_tenant_runtime_balance each lease round, which
-- keeps its row live for p_ttl, so a process that died drops out of the
-- count one ttl after its last round. Like the leases, this is a directory
-- table: no tenant_id, no row-level security, and the runtime role reaches
-- it only through the SECURITY DEFINER function below. Additive: no earlier
-- binary reads or writes it, and plainpost_claim_tenant_runtimes is unchanged.
CREATE TABLE node_tenant_runtime_holders (
  holder text PRIMARY KEY CHECK (length(holder) BETWEEN 1 AND 128),
  seen_until timestamptz NOT NULL,
  ready boolean NOT NULL);

-- Checks p_holder in until now() + p_ttl (p_ttl zero checks it out: a process
-- shutting down; p_ttl past five minutes is refused, so a wrong value cannot
-- keep a dead process counted for long), drops every expired check-in, then
-- returns the tenants a claim may take (not erasing, as
-- plainpost_claim_tenant_runtimes counts them), the live holders, and the live
-- leases p_holder holds on them. The live holders are: checked in and ready
-- (p_ready: it can activate what it receives, so shedding toward it helps), a
-- live lease's holder with no live check-in (an earlier binary, which counts
-- through its leases as it always did), and p_holder itself. A process checked
-- in as not ready does not count even while it holds leases. ready_others is
-- how many of those live holders other than p_holder are ready (an earlier
-- binary's lease counts as ready), which tells a process that cannot activate
-- whether another can (plainpost_claim_balanced_tenant_runtimes). free_sample is
-- the lowest IDs, at most 16, of the tenants a claim may take that have no live
-- holder. That process compares them across rounds to tell a tenant no other is
-- taking (an earlier binary's smaller share can leave some) from one just shed; a
-- count could not, as it can be different tenants each time.
CREATE FUNCTION plainpost_tenant_runtime_balance(p_holder text, p_ttl interval, p_ready boolean)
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
  RETURN QUERY SELECT
    (SELECT count(*) FROM node_tenants t WHERE t.lifecycle <> 'erasing'),
    (SELECT count(*) FROM (
      SELECT h.holder FROM node_tenant_runtime_holders h WHERE h.seen_until > now() AND h.ready
      UNION SELECT lease.holder FROM node_tenant_runtime_leases lease WHERE lease.expires_at > now()
        AND NOT EXISTS (SELECT 1 FROM node_tenant_runtime_holders h WHERE h.holder = lease.holder AND h.seen_until > now())
      UNION SELECT p_holder) live),
    (SELECT count(*) FROM node_tenant_runtime_leases lease
      WHERE lease.holder = p_holder AND lease.expires_at > now()
        AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND t.lifecycle = 'erasing')),
    (SELECT count(*) FROM (
      SELECT h.holder FROM node_tenant_runtime_holders h WHERE h.seen_until > now() AND h.ready AND h.holder <> p_holder
      UNION SELECT lease.holder FROM node_tenant_runtime_leases lease WHERE lease.expires_at > now() AND lease.holder <> p_holder
        AND NOT EXISTS (SELECT 1 FROM node_tenant_runtime_holders h WHERE h.holder = lease.holder AND h.seen_until > now())) others),
    ARRAY(SELECT t.tenant_id FROM node_tenants t WHERE t.lifecycle <> 'erasing'
      AND NOT EXISTS (SELECT 1 FROM node_tenant_runtime_leases lease WHERE lease.tenant_id = t.tenant_id AND lease.expires_at > now())
      ORDER BY t.tenant_id LIMIT 16);
END
$$;

-- The claim round of this binary. It is 0085's with two changes that keep claims
-- and shedding in step. Its fair share counts the live holders as the balance
-- does: with 0085's, a process that cannot activate still counts through its
-- leases, so a healthy receiver stops at a smaller share than the one the shedder
-- sheds down to, and the tenants between the two stay free with nobody to claim
-- them. And p_fair_share false makes no fair-share claim: a process that cannot
-- activate while another can only renews its leases and takes what a device
-- waits for on it, so it does not take what a healthy process sheds. 0085's
-- function stays for an earlier binary.
CREATE FUNCTION plainpost_claim_balanced_tenant_runtimes(p_holder text, p_address text, p_ttl interval, p_max_new int, p_exclude uuid[], p_want uuid[], p_fair_share boolean)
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
  IF p_ttl IS NULL OR p_ttl <= interval '0' OR p_max_new IS NULL OR p_max_new < 0 OR p_fair_share IS NULL THEN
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
  IF p_fair_share THEN
    SELECT count(*) INTO tenants FROM node_tenants t WHERE t.lifecycle <> 'erasing';
    SELECT count(*) INTO holders FROM (
      SELECT h.holder FROM node_tenant_runtime_holders h WHERE h.seen_until > now() AND h.ready
      UNION SELECT lease.holder FROM node_tenant_runtime_leases lease WHERE lease.expires_at > now()
        AND NOT EXISTS (SELECT 1 FROM node_tenant_runtime_holders h WHERE h.holder = lease.holder AND h.seen_until > now())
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
  END IF;
  RETURN QUERY SELECT lease.tenant_id, lease.fence FROM node_tenant_runtime_leases lease
    WHERE lease.holder = p_holder AND lease.expires_at > now() AND NOT (lease.tenant_id = ANY(coalesce(p_exclude, '{}'::uuid[])))
      AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND t.lifecycle = 'erasing')
    ORDER BY lease.tenant_id;
END
$$;

-- A release now writes -infinity, not LEAST(expires_at, now()). A claim round
-- runs on its transaction's now(), which may be earlier than the release's: a
-- round that began before the release would still see the lease as live and
-- renew it at the same fence, though the holder has stopped that runtime and
-- another process may claim the tenant. Handing tenants over makes that race
-- routine. No now() is earlier than -infinity. The row stays, so the next
-- claim's fence keeps rising, as in 0074.
CREATE OR REPLACE FUNCTION plainpost_release_tenant_runtime(p_holder text, p_tenant uuid, p_fence bigint) RETURNS void
  LANGUAGE sql SECURITY DEFINER
  AS $$ UPDATE node_tenant_runtime_leases SET expires_at = '-infinity'
    WHERE tenant_id = p_tenant AND holder = p_holder AND fence = p_fence $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_tenant_runtime_balance(text, interval, boolean) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_claim_balanced_tenant_runtimes(text, text, interval, int, uuid[], uuid[], boolean) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_release_tenant_runtime(text, uuid, bigint) SET search_path = %I, pg_temp', current_schema());
END
$$;

-- Only the owner and the multi-mode runtime role (GrantRuntimeRole) may call
-- them.
REVOKE EXECUTE ON FUNCTION plainpost_tenant_runtime_balance(text, interval, boolean) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_claim_balanced_tenant_runtimes(text, text, interval, int, uuid[], uuid[], boolean) FROM PUBLIC;
