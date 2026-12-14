-- plainpost:expand
-- A tenant move between cells had no state of its own (NL-3). The runbook
-- suspended the tenant, but a suspended tenant keeps its runtime: provider
-- sync, ingest, notifications and the Central link ran on, and the client
-- API served every read and most writes. Writes after the export never
-- reached the destination, both cells ran the tenant once the destination
-- resumed, and the source's removal was refused for as long as mail arrived.
--
-- moving_since is the move's hold. While it is set:
--   - no runtime claim takes the tenant and no holder keeps its lease, the
--     way an erasing tenant is left out: its node stops, so nothing syncs,
--     no due work runs (due work needs the caller's live lease) and its
--     clients are answered "unavailable";
--   - the tenant's row does not change: a lifecycle, schedule, limits or
--     erase write is refused with 'plainpost: moving tenant'. The billing
--     lifecycle the tenant had (paused, suspended) is the one it has after
--     the move.
-- Only plainpost_end_tenant_move clears it.
ALTER TABLE node_tenants ADD COLUMN moving_since timestamptz;

CREATE FUNCTION plainpost_keep_moving_tenant() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.moving_since IS NOT NULL AND NEW.moving_since IS NOT NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: moving tenant';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER node_tenants_keep_moving BEFORE UPDATE ON node_tenants
  FOR EACH ROW EXECUTE FUNCTION plainpost_keep_moving_tenant();

-- An erase schedule is a row of its own, so the row guard above does not
-- see it: a schedule is neither set nor cancelled for a moving tenant. The
-- schedule functions lock the tenant's row first, as the begin does, so the
-- two never interleave. Only those functions write the table, so the guard
-- reads the directory as their owner does.
CREATE FUNCTION plainpost_keep_moving_tenant_schedule() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = NEW.tenant_id AND t.moving_since IS NOT NULL) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: moving tenant';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER node_tenant_erase_schedules_keep_moving BEFORE INSERT OR UPDATE ON node_tenant_erase_schedules
  FOR EACH ROW EXECUTE FUNCTION plainpost_keep_moving_tenant_schedule();

-- plainpost_begin_tenant_move sets the hold: 'moving' (also when it was
-- set already), or why not: 'not_found', 'installation', 'erasing',
-- 'scheduled' (an erase schedule is in force: it would not travel).
CREATE FUNCTION plainpost_begin_tenant_move(p_tenant uuid) RETURNS text
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  row_installation boolean;
  row_lifecycle text;
  row_moving timestamptz;
BEGIN
  SELECT t.installation, t.lifecycle, t.moving_since INTO row_installation, row_lifecycle, row_moving
    FROM node_tenants t WHERE t.tenant_id = p_tenant FOR UPDATE;
  IF NOT FOUND THEN
    RETURN 'not_found';
  END IF;
  IF row_installation THEN
    RETURN 'installation';
  END IF;
  IF row_lifecycle = 'erasing' THEN
    RETURN 'erasing';
  END IF;
  IF row_moving IS NULL THEN
    IF EXISTS (SELECT 1 FROM node_tenant_erase_schedules s WHERE s.tenant_id = p_tenant AND s.state = 'scheduled') THEN
      RETURN 'scheduled';
    END IF;
    UPDATE node_tenants SET moving_since = clock_timestamp(), updated_at = clock_timestamp() WHERE tenant_id = p_tenant;
  END IF;
  RETURN 'moving';
END
$$;

-- plainpost_end_tenant_move clears the hold: 'ended' (also when none was
-- set), or 'not_found', 'installation'.
CREATE FUNCTION plainpost_end_tenant_move(p_tenant uuid) RETURNS text
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  row_installation boolean;
  row_moving timestamptz;
BEGIN
  SELECT t.installation, t.moving_since INTO row_installation, row_moving
    FROM node_tenants t WHERE t.tenant_id = p_tenant FOR UPDATE;
  IF NOT FOUND THEN
    RETURN 'not_found';
  END IF;
  IF row_installation THEN
    RETURN 'installation';
  END IF;
  IF row_moving IS NOT NULL THEN
    UPDATE node_tenants SET moving_since = NULL, updated_at = clock_timestamp() WHERE tenant_id = p_tenant;
  END IF;
  RETURN 'ended';
END
$$;

-- plainpost_tenant_move reads the hold and whether a runtime still holds
-- the tenant (a live lease): a move's export and the source's removal wait
-- for running to be false. No row for an unknown tenant.
CREATE FUNCTION plainpost_tenant_move(p_tenant uuid)
  RETURNS TABLE(moving_since timestamptz, running boolean)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT t.moving_since,
          EXISTS (SELECT 1 FROM node_tenant_runtime_leases lease WHERE lease.tenant_id = t.tenant_id AND lease.expires_at > now())
        FROM node_tenants t WHERE t.tenant_id = p_tenant $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_keep_moving_tenant() SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_keep_moving_tenant_schedule() SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_begin_tenant_move(uuid) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_end_tenant_move(uuid) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_move(uuid) SET search_path = %I, pg_temp', current_schema());
END
$$;

REVOKE EXECUTE ON FUNCTION plainpost_keep_moving_tenant() FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_keep_moving_tenant_schedule() FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_begin_tenant_move(uuid) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_end_tenant_move(uuid) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_move(uuid) FROM PUBLIC;

-- The runtime claims and the balance leave a moving tenant out exactly as
-- they leave out an erasing one. Each function below is its last definition
-- with that one condition widened.

CREATE OR REPLACE FUNCTION plainpost_claim_tenant_runtimes(p_holder text, p_address text, p_ttl interval, p_max_new int, p_exclude uuid[], p_want uuid[])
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
      AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND (t.lifecycle = 'erasing' OR t.moving_since IS NOT NULL));
  GET DIAGNOSTICS held = ROW_COUNT;
  IF p_max_new > 0 AND cardinality(coalesce(p_want, '{}'::uuid[])) > 0 THEN
    INSERT INTO node_tenant_runtime_leases AS lease (tenant_id, holder, address, fence, expires_at)
      SELECT free.tenant_id, p_holder, p_address, 1, now() + p_ttl FROM (
        SELECT t.tenant_id FROM node_tenants t
          LEFT JOIN node_tenant_runtime_leases existing ON existing.tenant_id = t.tenant_id
          WHERE t.tenant_id = ANY(p_want) AND (t.lifecycle <> 'erasing' AND t.moving_since IS NULL) AND (existing.tenant_id IS NULL OR existing.expires_at <= now())
            AND NOT (t.tenant_id = ANY(coalesce(p_exclude, '{}'::uuid[])))
          ORDER BY t.tenant_id
          LIMIT p_max_new
          FOR NO KEY UPDATE OF t SKIP LOCKED) free
      ON CONFLICT (tenant_id) DO UPDATE
        SET holder = excluded.holder, address = excluded.address, fence = lease.fence + 1, expires_at = excluded.expires_at
        WHERE lease.expires_at <= now();
    GET DIAGNOSTICS taken = ROW_COUNT;
  END IF;
  SELECT count(*) INTO tenants FROM node_tenants WHERE lifecycle <> 'erasing' AND moving_since IS NULL;
  SELECT count(*) INTO holders FROM (
    SELECT holder FROM node_tenant_runtime_leases WHERE expires_at > now()
    UNION SELECT p_holder) live;
  wanted := LEAST(p_max_new - taken, ceil(tenants::numeric / holders)::bigint - held - taken);
  IF wanted > 0 THEN
    INSERT INTO node_tenant_runtime_leases AS lease (tenant_id, holder, address, fence, expires_at)
      SELECT free.tenant_id, p_holder, p_address, 1, now() + p_ttl FROM (
        SELECT t.tenant_id FROM node_tenants t
          LEFT JOIN node_tenant_runtime_leases existing ON existing.tenant_id = t.tenant_id
          WHERE (t.lifecycle <> 'erasing' AND t.moving_since IS NULL) AND (existing.tenant_id IS NULL OR existing.expires_at <= now())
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
      AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND (t.lifecycle = 'erasing' OR t.moving_since IS NOT NULL))
    ORDER BY lease.tenant_id;
END
$$;

CREATE OR REPLACE FUNCTION plainpost_claim_balanced_tenant_runtimes(p_holder text, p_address text, p_ttl interval, p_max_new int, p_exclude uuid[], p_want uuid[], p_fair_share boolean)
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
      AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND (t.lifecycle = 'erasing' OR t.moving_since IS NOT NULL));
  GET DIAGNOSTICS held = ROW_COUNT;
  IF p_max_new > 0 AND cardinality(coalesce(p_want, '{}'::uuid[])) > 0 THEN
    INSERT INTO node_tenant_runtime_leases AS lease (tenant_id, holder, address, fence, expires_at)
      SELECT free.tenant_id, p_holder, p_address, 1, now() + p_ttl FROM (
        SELECT t.tenant_id FROM node_tenants t
          LEFT JOIN node_tenant_runtime_leases existing ON existing.tenant_id = t.tenant_id
          WHERE t.tenant_id = ANY(p_want) AND (t.lifecycle <> 'erasing' AND t.moving_since IS NULL) AND (existing.tenant_id IS NULL OR existing.expires_at <= now())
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
    SELECT count(*) INTO tenants FROM node_tenants t WHERE (t.lifecycle <> 'erasing' AND t.moving_since IS NULL);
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
            WHERE (t.lifecycle <> 'erasing' AND t.moving_since IS NULL) AND (existing.tenant_id IS NULL OR existing.expires_at <= now())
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
      AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND (t.lifecycle = 'erasing' OR t.moving_since IS NOT NULL))
    ORDER BY lease.tenant_id;
END
$$;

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
    (SELECT count(*) FROM node_tenants t WHERE (t.lifecycle <> 'erasing' AND t.moving_since IS NULL)),
    (SELECT count(*) FROM (
      SELECT h.holder FROM node_tenant_runtime_holders h WHERE h.seen_until > now() AND h.ready
      UNION SELECT u.holder FROM unchecked u
      UNION SELECT p_holder) live),
    (SELECT count(*) FROM node_tenant_runtime_leases lease
      WHERE lease.holder = p_holder AND lease.expires_at > now()
        AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND (t.lifecycle = 'erasing' OR t.moving_since IS NOT NULL))),
    (SELECT count(*) FROM (
      SELECT h.holder FROM node_tenant_runtime_holders h WHERE h.seen_until > now() AND h.ready AND h.holder <> p_holder
      UNION SELECT u.holder FROM unchecked u WHERE u.holder <> p_holder) others),
    ARRAY(SELECT t.tenant_id FROM node_tenants t
      LEFT JOIN node_tenant_runtime_leases lease ON lease.tenant_id = t.tenant_id
      WHERE (t.lifecycle <> 'erasing' AND t.moving_since IS NULL) AND (lease.tenant_id IS NULL OR lease.expires_at <= now())
      ORDER BY t.tenant_id LIMIT 16);
END
$$;
-- CREATE OR REPLACE resets a function's settings: each keeps its fixed
-- search_path.
DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_claim_tenant_runtimes(text, text, interval, int, uuid[], uuid[]) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_claim_balanced_tenant_runtimes(text, text, interval, int, uuid[], uuid[], boolean) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_runtime_balance(text, interval, boolean) SET search_path = %I, pg_temp', current_schema());
END
$$;
