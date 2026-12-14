-- plainpost:expand
-- The per-tenant erase saga (multi mode). Binary N (the P0-4 head) keeps
-- working on this schema: the two functions it calls that change here
-- (plainpost_create_tenant and plainpost_claim_tenant_runtimes) keep their
-- signatures and result types and only become stricter.

-- One erasure receipt per erased tenant. It is a directory table, like
-- node_tenants: no tenant_id setting and no row-level security. It keeps no
-- foreign key to node_tenants, so it outlives the purge as the tenant's
-- tombstone, and holds times and counts only (never content, provider
-- identities or account IDs). The runtime role has no privilege on it and
-- reaches it only through the SECURITY DEFINER functions below.
CREATE TABLE node_tenant_erasures (
  tenant_id uuid PRIMARY KEY,
  phase text NOT NULL CHECK (phase IN ('requested', 'workers_stopped', 'provider_drained', 'key_destroyed', 'purged')),
  requested_at timestamptz NOT NULL,
  provider_deadline timestamptz NOT NULL,
  purge_deadline timestamptz NULL,
  key_destroy_confirmed_at timestamptz NULL,
  key_destroyed_at timestamptz NULL,
  purged_at timestamptz NULL,
  -- The erase report: non-negative counts under six fixed names.
  report jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (
    jsonb_typeof(report) = 'object'
    AND report - ARRAY['snoozesReturned', 'snoozesFailed', 'sendsSaved', 'sendsFailed', 'calendarRevoked', 'calendarFailed']::text[] = '{}'::jsonb
    AND NOT jsonb_path_exists(report, '$.* ? (@.type() != "number" || @ < 0)')),
  -- The saga's claim: the holder working on it until claim_expires_at
  -- (database time), and a fence that rises with every claim.
  holder text NULL CHECK (holder IS NULL OR length(holder) BETWEEN 1 AND 128),
  claim_expires_at timestamptz NULL,
  fence bigint NOT NULL DEFAULT 0,
  -- When a holder last claimed it (database time): the claim takes the
  -- erase worked least recently, so erases take turns and a stuck one
  -- never blocks the others.
  last_worked_at timestamptz NULL,
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  CHECK ((phase IN ('key_destroyed', 'purged')) = (key_destroyed_at IS NOT NULL)),
  CHECK ((key_destroyed_at IS NULL) = (purge_deadline IS NULL)),
  CHECK ((phase = 'purged') = (purged_at IS NOT NULL)));

-- The erase phases in order.
CREATE FUNCTION plainpost_tenant_erase_phase_rank(p_phase text) RETURNS integer
  LANGUAGE sql IMMUTABLE
  AS $$ SELECT array_position(ARRAY['requested', 'workers_stopped', 'provider_drained', 'key_destroyed', 'purged']::text[], p_phase) $$;

-- Requests tenant p_tenant's erase: in one transaction the receipt is
-- written (phase requested, the provider deadline p_provider_window after
-- p_now) and the tenant becomes erasing. A tenant that already has a
-- receipt gets it back unchanged (a repeat, or a purged tenant). No row: the
-- tenant does not exist. The installation tenant is refused.
CREATE FUNCTION plainpost_request_tenant_erase(p_tenant uuid, p_now timestamptz, p_provider_window interval)
  RETURNS TABLE(tenant_id uuid, phase text, requested_at timestamptz, provider_deadline timestamptz, purge_deadline timestamptz,
    key_destroy_confirmed_at timestamptz, key_destroyed_at timestamptz, purged_at timestamptz, report jsonb, fence bigint)
  LANGUAGE plpgsql SECURITY DEFINER AS $$
#variable_conflict use_column
DECLARE
  row_installation boolean;
BEGIN
  IF p_tenant IS NULL OR p_now IS NULL OR p_provider_window IS NULL OR p_provider_window <= interval '0' THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid tenant erase request';
  END IF;
  SELECT t.installation INTO row_installation FROM node_tenants t WHERE t.tenant_id = p_tenant FOR UPDATE;
  IF FOUND AND row_installation THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: installation tenant';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM node_tenant_erasures e WHERE e.tenant_id = p_tenant) THEN
    IF row_installation IS NULL THEN
      RETURN;
    END IF;
    UPDATE node_tenants SET lifecycle = 'erasing', updated_at = clock_timestamp() WHERE node_tenants.tenant_id = p_tenant;
    INSERT INTO node_tenant_erasures (tenant_id, phase, requested_at, provider_deadline)
      VALUES (p_tenant, 'requested', p_now, p_now + p_provider_window);
  ELSIF row_installation IS NOT NULL THEN
    -- A receipt whose tenant still exists is erasing: keep it so.
    UPDATE node_tenants SET lifecycle = 'erasing', updated_at = clock_timestamp()
      WHERE node_tenants.tenant_id = p_tenant AND lifecycle <> 'erasing';
  END IF;
  RETURN QUERY SELECT e.tenant_id, e.phase, e.requested_at, e.provider_deadline, e.purge_deadline,
    e.key_destroy_confirmed_at, e.key_destroyed_at, e.purged_at, e.report, e.fence
    FROM node_tenant_erasures e WHERE e.tenant_id = p_tenant;
END
$$;

-- Records Sync Control's confirmation that the external destroyer deleted
-- tenant p_tenant's Transit key (the first confirmation stands). It is
-- accepted only from provider_drained on: before that the erase still needs
-- the key (snoozes, pending sends and Calendar tokens are read under it), and
-- is refused. No row: the tenant has no receipt.
CREATE FUNCTION plainpost_confirm_tenant_key_destroyed(p_tenant uuid, p_now timestamptz)
  RETURNS TABLE(tenant_id uuid, phase text, requested_at timestamptz, provider_deadline timestamptz, purge_deadline timestamptz,
    key_destroy_confirmed_at timestamptz, key_destroyed_at timestamptz, purged_at timestamptz, report jsonb, fence bigint)
  LANGUAGE plpgsql SECURITY DEFINER AS $$
#variable_conflict use_column
BEGIN
  IF p_tenant IS NULL OR p_now IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid key destroyed confirmation';
  END IF;
  IF EXISTS (SELECT 1 FROM node_tenant_erasures e WHERE e.tenant_id = p_tenant AND e.phase IN ('requested', 'workers_stopped')) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: erase not drained';
  END IF;
  RETURN QUERY UPDATE node_tenant_erasures e
    SET key_destroy_confirmed_at = coalesce(e.key_destroy_confirmed_at, p_now), updated_at = clock_timestamp()
    WHERE e.tenant_id = p_tenant
    RETURNING e.tenant_id, e.phase, e.requested_at, e.provider_deadline, e.purge_deadline,
      e.key_destroy_confirmed_at, e.key_destroyed_at, e.purged_at, e.report, e.fence;
END
$$;

-- Claims one unfinished erase for p_holder until p_ttl from now (database
-- time): of those nobody holds, whose claim expired or that p_holder holds,
-- the one worked least recently. Erases take turns, so one that cannot move
-- on (an external destroyer that never confirms) never blocks another.
-- Every claim raises the fence, so a holder whose claim moved on can no
-- longer advance it. A row another claimer has locked is skipped. No row:
-- nothing to claim.
CREATE FUNCTION plainpost_claim_tenant_erase(p_holder text, p_ttl interval)
  RETURNS TABLE(tenant_id uuid, phase text, requested_at timestamptz, provider_deadline timestamptz, purge_deadline timestamptz,
    key_destroy_confirmed_at timestamptz, key_destroyed_at timestamptz, purged_at timestamptz, report jsonb, fence bigint)
  LANGUAGE plpgsql SECURITY DEFINER AS $$
#variable_conflict use_column
DECLARE
  claimed uuid;
BEGIN
  IF p_holder IS NULL OR length(p_holder) NOT BETWEEN 1 AND 128 OR p_ttl IS NULL OR p_ttl <= interval '0' THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid tenant erase claim';
  END IF;
  SELECT e.tenant_id INTO claimed FROM node_tenant_erasures e
    WHERE e.phase <> 'purged' AND (e.holder IS NULL OR e.holder = p_holder OR e.claim_expires_at <= now())
    ORDER BY e.last_worked_at NULLS FIRST, e.requested_at, e.tenant_id
    LIMIT 1 FOR UPDATE SKIP LOCKED;
  IF claimed IS NULL THEN
    RETURN;
  END IF;
  RETURN QUERY UPDATE node_tenant_erasures e
    SET holder = p_holder, claim_expires_at = now() + p_ttl, fence = e.fence + 1, last_worked_at = now(), updated_at = clock_timestamp()
    WHERE e.tenant_id = claimed
    RETURNING e.tenant_id, e.phase, e.requested_at, e.provider_deadline, e.purge_deadline,
      e.key_destroy_confirmed_at, e.key_destroyed_at, e.purged_at, e.report, e.fence;
END
$$;

-- Extends p_holder's claim of p_tenant at p_fence to p_ttl from now, while
-- it still holds it unexpired. False: the claim moved on.
CREATE FUNCTION plainpost_renew_tenant_erase(p_holder text, p_tenant uuid, p_fence bigint, p_ttl interval) RETURNS boolean
  LANGUAGE plpgsql SECURITY DEFINER AS $$
BEGIN
  IF p_ttl IS NULL OR p_ttl <= interval '0' THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid tenant erase renewal';
  END IF;
  UPDATE node_tenant_erasures SET claim_expires_at = now() + p_ttl
    WHERE tenant_id = p_tenant AND holder = p_holder AND fence = p_fence AND claim_expires_at > now() AND phase <> 'purged';
  RETURN FOUND;
END
$$;

-- Ends p_holder's claim of p_tenant at p_fence at once, so the next claim
-- (of any holder) may take it, or another erase.
CREATE FUNCTION plainpost_release_tenant_erase(p_holder text, p_tenant uuid, p_fence bigint) RETURNS void
  LANGUAGE sql SECURITY DEFINER
  AS $$ UPDATE node_tenant_erasures SET holder = NULL, claim_expires_at = NULL
    WHERE tenant_id = p_tenant AND holder = p_holder AND fence = p_fence $$;

-- Moves tenant p_tenant's erase from p_from to p_to (the same phase, which
-- records the report only, or the next one) with p_report, while p_holder
-- still holds the claim at p_fence, unexpired. Reaching key_destroyed sets
-- key_destroyed_at to p_now and the purge deadline p_purge_window later;
-- reaching purged sets purged_at and ends the claim. False: the claim moved
-- on (another fence, holder or phase, or it expired).
CREATE FUNCTION plainpost_advance_tenant_erase(p_holder text, p_tenant uuid, p_fence bigint, p_from text, p_to text, p_report jsonb, p_now timestamptz, p_purge_window interval)
  RETURNS boolean
  LANGUAGE plpgsql SECURITY DEFINER AS $$
#variable_conflict use_column
BEGIN
  IF p_holder IS NULL OR p_tenant IS NULL OR p_fence IS NULL OR p_now IS NULL OR p_report IS NULL
    OR p_purge_window IS NULL OR p_purge_window <= interval '0'
    OR plainpost_tenant_erase_phase_rank(p_from) IS NULL OR plainpost_tenant_erase_phase_rank(p_to) IS NULL
    OR plainpost_tenant_erase_phase_rank(p_to) - plainpost_tenant_erase_phase_rank(p_from) NOT IN (0, 1) THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid tenant erase advance';
  END IF;
  UPDATE node_tenant_erasures e SET
    phase = p_to,
    report = p_report,
    key_destroyed_at = CASE WHEN p_to = 'key_destroyed' AND p_from <> p_to THEN p_now ELSE e.key_destroyed_at END,
    purge_deadline = CASE WHEN p_to = 'key_destroyed' AND p_from <> p_to THEN p_now + p_purge_window ELSE e.purge_deadline END,
    purged_at = CASE WHEN p_to = 'purged' AND p_from <> p_to THEN p_now ELSE e.purged_at END,
    holder = CASE WHEN p_to = 'purged' THEN NULL ELSE e.holder END,
    claim_expires_at = CASE WHEN p_to = 'purged' THEN NULL ELSE e.claim_expires_at END,
    updated_at = clock_timestamp()
    WHERE e.tenant_id = p_tenant AND e.holder = p_holder AND e.fence = p_fence AND e.claim_expires_at > now() AND e.phase = p_from;
  RETURN FOUND;
END
$$;

-- Tenant p_tenant's receipt; no row when it has none.
CREATE FUNCTION plainpost_tenant_erasure(p_tenant uuid)
  RETURNS TABLE(tenant_id uuid, phase text, requested_at timestamptz, provider_deadline timestamptz, purge_deadline timestamptz,
    key_destroy_confirmed_at timestamptz, key_destroyed_at timestamptz, purged_at timestamptz, report jsonb, fence bigint)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT e.tenant_id, e.phase, e.requested_at, e.provider_deadline, e.purge_deadline,
    e.key_destroy_confirmed_at, e.key_destroyed_at, e.purged_at, e.report, e.fence
    FROM node_tenant_erasures e WHERE e.tenant_id = p_tenant $$;

-- How many erases are overdue at p_now, by stage: "key", the key not yet
-- destroyed p_key_grace after the provider deadline; "purge", not purged
-- past the purge deadline. Counts only, never a tenant.
CREATE FUNCTION plainpost_tenant_erasures_overdue(p_now timestamptz, p_key_grace interval)
  RETURNS TABLE(key_overdue bigint, purge_overdue bigint)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT
    count(*) FILTER (WHERE e.key_destroyed_at IS NULL AND e.provider_deadline + p_key_grace < p_now),
    count(*) FILTER (WHERE e.purged_at IS NULL AND e.purge_deadline < p_now)
    FROM node_tenant_erasures e WHERE e.phase <> 'purged' $$;

-- As 0079, and an ID with an erasure receipt is refused: an erased tenant's
-- ID never comes back (its Transit key name would be reused).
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
  IF EXISTS (SELECT 1 FROM node_tenant_erasures WHERE tenant_id = p_tenant) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: tenant erased';
  END IF;
  INSERT INTO node_tenants (tenant_id, origin) VALUES (p_tenant, p_origin) RETURNING node_tenants.created_at INTO created;
  RETURN created;
END
$$;

-- As 0074, except for erasing tenants: a holder's lease on one is neither
-- renewed, returned nor deleted, so it lapses at its expiry, or earlier when
-- the old holder, having stopped that runtime, releases it
-- (plainpost_release_tenant_runtime). The erase saga waits for no live
-- holder, so it never starts while a runtime still runs the tenant.
CREATE OR REPLACE FUNCTION plainpost_claim_tenant_runtimes(p_holder text, p_address text, p_ttl interval, p_max_new int, p_exclude uuid[])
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
  UPDATE node_tenant_runtime_leases lease
    SET expires_at = now() + p_ttl, address = p_address
    WHERE lease.holder = p_holder AND lease.expires_at > now() AND NOT (lease.tenant_id = ANY(coalesce(p_exclude, '{}'::uuid[])))
      AND NOT EXISTS (SELECT 1 FROM node_tenants t WHERE t.tenant_id = lease.tenant_id AND t.lifecycle = 'erasing');
  GET DIAGNOSTICS held = ROW_COUNT;
  SELECT count(*) INTO tenants FROM node_tenants WHERE lifecycle <> 'erasing';
  SELECT count(*) INTO holders FROM (
    SELECT holder FROM node_tenant_runtime_leases WHERE expires_at > now()
    UNION SELECT p_holder) live;
  wanted := LEAST(p_max_new, ceil(tenants::numeric / holders)::bigint - held);
  IF wanted > 0 THEN
    -- As 0074: a concurrent claimer skips the tenants this round locked, and
    -- the conflict arm re-checks expiry on the newest row version.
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

-- CREATE OR REPLACE resets a function's SET clauses, so the two re-created
-- functions are pinned again with the new ones.
DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_request_tenant_erase(uuid, timestamptz, interval) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_confirm_tenant_key_destroyed(uuid, timestamptz) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_claim_tenant_erase(text, interval) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_renew_tenant_erase(text, uuid, bigint, interval) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_release_tenant_erase(text, uuid, bigint) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_advance_tenant_erase(text, uuid, bigint, text, text, jsonb, timestamptz, interval) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_erasure(uuid) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_erasures_overdue(timestamptz, interval) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_erase_phase_rank(text) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_create_tenant(uuid, text) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_claim_tenant_runtimes(text, text, interval, int, uuid[]) SET search_path = %I, pg_temp', current_schema());
END
$$;

-- New functions are executable by PUBLIC by default; the definers are for
-- the owner and, through GrantRuntimeRole, the multi-mode runtime role only.
-- CREATE OR REPLACE keeps the earlier grants; revoking again is a no-op.
REVOKE EXECUTE ON FUNCTION plainpost_request_tenant_erase(uuid, timestamptz, interval) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_confirm_tenant_key_destroyed(uuid, timestamptz) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_claim_tenant_erase(text, interval) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_renew_tenant_erase(text, uuid, bigint, interval) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_release_tenant_erase(text, uuid, bigint) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_advance_tenant_erase(text, uuid, bigint, text, text, jsonb, timestamptz, interval) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_erasure(uuid) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_erasures_overdue(timestamptz, interval) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_create_tenant(uuid, text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_claim_tenant_runtimes(text, text, interval, int, uuid[]) FROM PUBLIC;

-- Tenant import (package tenantexport). An import inserts a tenant's rows
-- as they were, in every state, but node_operations' insert guards admit
-- only fresh rows. plainpost_restore_tenant_rows inserts the rows of the
-- tenant being imported from the caller's temporary table into a guarded
-- tenant table, and the guards admit exactly those inserts: the restore
-- marker (plainpost.tenant_restore) names the row's tenant AND the
-- inserting role owns the table. The multi-mode runtime role owns nothing
-- (CheckTenancy), so setting the marker itself admits nothing; it reaches
-- the bypass only through the definer, which accepts only the tenant of
-- the transaction's own tenant setting, created by this very transaction
-- through plainpost_create_restored_tenant (its restore_xact), and only rows
-- of that tenant. (A single-mode
-- Node role owns its tables, and could set the marker; it can as well
-- disable the triggers it owns, so the marker gives it nothing new.)

-- restore_xact is the top-level transaction that created a tenant through
-- an import (plainpost_create_restored_tenant), and NULL for every other
-- tenant. It is written only by that INSERT and never changes: an UPDATE of
-- the row (a lifecycle or schedule change, say) leaves it as it was, so it
-- proves "created by this transaction" where xmin (the latest writer, 32
-- bits) cannot.
ALTER TABLE node_tenants ADD COLUMN restore_xact xid8;

CREATE FUNCTION plainpost_keep_restore_xact() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = '42501', MESSAGE = 'plainpost: restore_xact is immutable';
END
$$;
CREATE TRIGGER node_tenants_keep_restore_xact BEFORE UPDATE ON node_tenants
  FOR EACH ROW WHEN (NEW.restore_xact IS DISTINCT FROM OLD.restore_xact) EXECUTE FUNCTION plainpost_keep_restore_xact();

-- plainpost_create_restored_tenant is plainpost_create_tenant for an
-- import: the same checks, and the row records the creating transaction.
CREATE FUNCTION plainpost_create_restored_tenant(p_tenant uuid, p_origin text) RETURNS timestamptz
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
  IF EXISTS (SELECT 1 FROM node_tenant_erasures WHERE tenant_id = p_tenant) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: tenant erased';
  END IF;
  INSERT INTO node_tenants (tenant_id, origin, restore_xact) VALUES (p_tenant, p_origin, pg_current_xact_id()) RETURNING node_tenants.created_at INTO created;
  RETURN created;
END
$$;

-- plainpost_tenant_being_restored refuses unless p_tenant is the
-- transaction's tenant and its directory row was created by this
-- transaction.
CREATE FUNCTION plainpost_tenant_being_restored(p_tenant uuid) RETURNS void
  LANGUAGE plpgsql AS $$
BEGIN
  IF p_tenant IS NULL OR p_tenant IS DISTINCT FROM plainpost_current_tenant()
     OR NOT EXISTS (SELECT 1 FROM node_tenants WHERE tenant_id = p_tenant AND NOT installation AND restore_xact = pg_current_xact_id()) THEN
    RAISE EXCEPTION USING ERRCODE = '42501', MESSAGE = 'plainpost: tenant is not being restored';
  END IF;
END
$$;

CREATE FUNCTION plainpost_restore_tenant_rows(p_tenant uuid, p_table regclass, p_source regclass) RETURNS bigint
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  column_list text;
  foreign_rows boolean;
  inserted bigint;
BEGIN
  PERFORM plainpost_tenant_being_restored(p_tenant);
  -- A tenant table of this schema, under row-level security, with an
  -- insert guard (a BEFORE INSERT row trigger): the only tables an import
  -- needs the bypass for. And a temporary table of this session.
  IF NOT EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = p_table AND c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r' AND c.relrowsecurity
       AND EXISTS (SELECT 1 FROM pg_trigger tg WHERE tg.tgrelid = c.oid AND NOT tg.tgisinternal AND tg.tgtype::int & 7 = 7))
     OR NOT EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = p_source AND c.relpersistence = 't' AND c.relnamespace = pg_my_temp_schema()) THEN
    RAISE EXCEPTION USING ERRCODE = '42501', MESSAGE = 'plainpost: not a tenant restore';
  END IF;
  SELECT string_agg(quote_ident(a.attname), ', ' ORDER BY a.attnum) INTO column_list
    FROM pg_attribute a WHERE a.attrelid = p_table AND a.attnum > 0 AND NOT a.attisdropped;
  EXECUTE format('SELECT EXISTS (SELECT 1 FROM %s WHERE tenant_id IS DISTINCT FROM $1)', p_source) INTO foreign_rows USING p_tenant;
  IF foreign_rows THEN
    RAISE EXCEPTION USING ERRCODE = '42501', MESSAGE = 'plainpost: restore rows of another tenant';
  END IF;
  PERFORM set_config('plainpost.tenant_restore', p_tenant::text, true);
  EXECUTE format('INSERT INTO %s (%s) SELECT %s FROM %s WHERE tenant_id = $1', p_table, column_list, column_list, p_source) USING p_tenant;
  GET DIAGNOSTICS inserted = ROW_COUNT;
  PERFORM set_config('plainpost.tenant_restore', '', true);
  RETURN inserted;
END
$$;

-- plainpost_advance_tenant_sequence moves the sequence of p_table.p_column
-- (a tenant table's serial column) to at least the largest value the
-- importing tenant's rows hold, never back: ALTER SEQUENCE holds the
-- sequence against nextval until the transaction ends (an import calls it
-- last, just before COMMIT), so GREATEST(last_value, largest) cannot be
-- overtaken. The value is the function's own reading of the tenant's rows,
-- capped below 2^62, so no caller can push a shared sequence near its end.
CREATE FUNCTION plainpost_advance_tenant_sequence(p_tenant uuid, p_table regclass, p_column text) RETURNS void
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  sequence_name text;
  largest bigint;
  current_value bigint;
  current_called boolean;
BEGIN
  PERFORM plainpost_tenant_being_restored(p_tenant);
  IF NOT EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = p_table AND c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r' AND c.relrowsecurity) THEN
    RAISE EXCEPTION USING ERRCODE = '42501', MESSAGE = 'plainpost: not a tenant table';
  END IF;
  sequence_name := pg_get_serial_sequence(p_table::text, p_column);
  IF sequence_name IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = '42501', MESSAGE = 'plainpost: not a tenant sequence';
  END IF;
  EXECUTE format('SELECT max(%I)::bigint FROM %s WHERE tenant_id = $1', p_column, p_table) INTO largest USING p_tenant;
  IF largest IS NULL THEN
    RETURN;
  END IF;
  IF largest >= 4611686018427387904 THEN
    RAISE EXCEPTION USING ERRCODE = '22003', MESSAGE = 'plainpost: restored sequence value out of range';
  END IF;
  EXECUTE format('ALTER SEQUENCE %s INCREMENT BY 1', sequence_name);
  EXECUTE format('SELECT last_value, is_called FROM %s', sequence_name) INTO current_value, current_called;
  -- nextval hands out last_value next while is_called is false.
  IF largest > current_value OR (largest = current_value AND NOT current_called) THEN
    PERFORM setval(sequence_name::regclass, largest, true);
  END IF;
END
$$;

-- The insert guards admit an import's rows (above); every other insert is
-- checked as before.
CREATE OR REPLACE FUNCTION node_operation_transition_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    -- An import's insert (plainpost_restore_tenant_rows): the marker
    -- names this row's tenant and the inserting role owns the table.
    IF coalesce(current_setting('plainpost.tenant_restore', true), '') = NEW.tenant_id::text
       AND EXISTS (SELECT 1 FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID AND pg_catalog.pg_has_role(current_user, c.relowner, 'MEMBER')) THEN
      RETURN NEW;
    END IF;
    IF NEW.logical_mailbox IS NULL AND (NEW.authority_epoch IS NOT NULL OR NEW.operation_kind IS NOT NULL OR (NEW.canonical_bytes IS NOT NULL OR NEW.canonical_sealed IS NOT NULL) OR NEW.evidence_kind IS NOT NULL OR NEW.message_id IS NOT NULL OR NEW.provider_mailbox_id IS NOT NULL OR NEW.raw_id IS NOT NULL) THEN
      RAISE EXCEPTION 'invalid legacy operation insertion' USING ERRCODE='23514';
    END IF;
    IF NEW.logical_mailbox IS NOT NULL AND (NEW.authority_epoch IS NULL OR NEW.operation_kind IS NULL OR (NEW.canonical_bytes IS NULL AND NEW.canonical_sealed IS NULL) OR NEW.state <> 'pending' OR NEW.reconciled OR octet_length(NEW.result) <> 0 OR NEW.attempt <> 0 OR NEW.lease_owner IS NOT NULL OR NEW.provider_started_at IS NOT NULL OR NEW.reconciliation_started_at IS NOT NULL OR NEW.evidence_kind IS NULL OR NEW.provider_reference IS NOT NULL OR NEW.sent_copy_state IS NOT NULL OR NEW.retry_disposition IS NOT NULL) THEN
      RAISE EXCEPTION 'invalid continuous sync operation insertion' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;

  -- Sealing a stored operation (0077) moves canonical_bytes into
  -- canonical_sealed and changes nothing else, in any state. Resealing it
  -- under another key version (the content backfill after a key change)
  -- replaces canonical_sealed with an envelope of a different version and
  -- changes nothing else. These are the only changes either column may make;
  -- a sealed value never changes under the same key version.
  IF OLD.canonical_sealed IS NULL AND NEW.canonical_sealed IS NOT NULL
      AND OLD.canonical_bytes IS NOT NULL AND NEW.canonical_bytes IS NULL
      AND (to_jsonb(NEW) - 'canonical_bytes' - 'canonical_sealed') = (to_jsonb(OLD) - 'canonical_bytes' - 'canonical_sealed') THEN
    RETURN NEW;
  END IF;
  IF OLD.canonical_sealed IS NOT NULL AND NEW.canonical_sealed IS NOT NULL
      AND OLD.canonical_bytes IS NULL AND NEW.canonical_bytes IS NULL
      AND substring(NEW.canonical_sealed from 2 for 8) <> substring(OLD.canonical_sealed from 2 for 8)
      AND (to_jsonb(NEW) - 'canonical_sealed') = (to_jsonb(OLD) - 'canonical_sealed') THEN
    RETURN NEW;
  END IF;

  -- Existing Task 2 rows are deliberately not reinterpreted. New continuous
  -- sync rows are fenced by this transition graph and repository CAS.
  IF OLD.logical_mailbox IS NULL THEN
    IF NEW.logical_mailbox IS NOT NULL OR NEW.authority_epoch IS NOT NULL
        OR NEW.operation_kind IS NOT NULL OR (NEW.canonical_bytes IS NOT NULL OR NEW.canonical_sealed IS NOT NULL)
        OR NEW.provider_started_at IS NOT NULL OR NEW.reconciliation_started_at IS NOT NULL
        OR NEW.evidence_kind IS NOT NULL OR NEW.message_id IS NOT NULL OR NEW.provider_mailbox_id IS NOT NULL OR NEW.raw_id IS NOT NULL
        OR NEW.provider_reference IS NOT NULL OR NEW.sent_copy_state IS NOT NULL THEN
      RAISE EXCEPTION 'legacy operation cannot become continuous sync operation' USING ERRCODE='23514';
    END IF;
    IF NEW.state = OLD.state THEN
      RETURN NEW;
    END IF;
    IF OLD.state = 'pending' AND NOT NEW.reconciled
        AND NEW.state IN ('applied','rejected','conflicted','delivery_uncertain') THEN
      RETURN NEW;
    END IF;
    IF OLD.state = 'delivery_uncertain' AND NEW.reconciled
        AND NEW.state IN ('applied','rejected','conflicted') THEN
      RETURN NEW;
    END IF;
    RAISE EXCEPTION 'invalid legacy operation state transition' USING ERRCODE='23514';
  END IF;
  IF NEW.logical_mailbox IS DISTINCT FROM OLD.logical_mailbox
      OR NEW.authority_epoch IS DISTINCT FROM OLD.authority_epoch
      OR NEW.operation_kind IS DISTINCT FROM OLD.operation_kind
      OR NEW.canonical_bytes IS DISTINCT FROM OLD.canonical_bytes
      OR NEW.canonical_sealed IS DISTINCT FROM OLD.canonical_sealed
      OR NEW.evidence_kind IS DISTINCT FROM OLD.evidence_kind
      OR NEW.message_id IS DISTINCT FROM OLD.message_id
      OR NEW.provider_mailbox_id IS DISTINCT FROM OLD.provider_mailbox_id
      OR NEW.raw_id IS DISTINCT FROM OLD.raw_id
      OR NEW.digest IS DISTINCT FROM OLD.digest THEN
    RAISE EXCEPTION 'immutable continuous sync operation identity' USING ERRCODE='23514';
  END IF;
  -- A proven RetrySafe error is the sole transition that may discard a prior
  -- attempt's ambiguity boundary. The new attempt must record its own start
  -- before provider I/O; every other start-evidence rewrite is forbidden.
  IF OLD.provider_started_at IS NOT NULL AND NEW.provider_started_at IS DISTINCT FROM OLD.provider_started_at
      AND NOT (
        OLD.state = 'executing'
        AND NEW.state = 'pending'
        AND NEW.retry_disposition = 'safe'
        AND NEW.provider_started_at IS NULL
      ) THEN
    RAISE EXCEPTION 'provider start evidence is immutable' USING ERRCODE='23514';
  END IF;
  IF OLD.state IN ('applied','rejected','conflicted','delivery_uncertain') THEN
    IF OLD.state = 'delivery_uncertain' AND NEW.reconciled
        AND NEW.state IN ('applied','rejected','conflicted') THEN
      RETURN NEW;
    END IF;
    RAISE EXCEPTION 'continuous sync terminal operation is immutable' USING ERRCODE='23514';
  END IF;
  IF NEW.state = OLD.state THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'pending' AND NEW.state = 'executing' THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'executing' AND NEW.state = 'pending'
      AND NEW.retry_disposition = 'safe'
      AND NOT NEW.reconciled
      AND octet_length(NEW.result) = 0
      AND NEW.lease_owner IS NULL
      AND NEW.lease_expires_at IS NULL THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'executing' AND NEW.state IN ('reconciling','applied','rejected','conflicted','delivery_uncertain') THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'reconciling' AND NEW.state IN ('applied','rejected','conflicted','delivery_uncertain') THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'invalid continuous sync operation state transition' USING ERRCODE='23514';
END
$$;

CREATE OR REPLACE FUNCTION node_operation_provider_generation_immutable_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    -- An import's insert (plainpost_restore_tenant_rows): the marker
    -- names this row's tenant and the inserting role owns the table.
    IF coalesce(current_setting('plainpost.tenant_restore', true), '') = NEW.tenant_id::text
       AND EXISTS (SELECT 1 FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID AND pg_catalog.pg_has_role(current_user, c.relowner, 'MEMBER')) THEN
      RETURN NEW;
    END IF;
    IF NEW.logical_mailbox IS NOT NULL
       AND (NEW.evidence_kind='membership' OR NEW.operation_kind='move')
       AND (NEW.provider_epoch IS NULL OR (NEW.operation_kind='move' AND (NEW.move_target_provider_mailbox_id IS NULL OR NEW.move_target_provider_epoch IS NULL))) THEN
      RAISE EXCEPTION 'new logical operation cannot omit provider generation evidence' USING ERRCODE='23514';
    END IF;
    IF NEW.logical_mailbox IS NULL AND (
      NEW.provider_epoch IS NOT NULL
      OR NEW.move_target_provider_mailbox_id IS NOT NULL
      OR NEW.move_target_provider_epoch IS NOT NULL
    ) THEN
      RAISE EXCEPTION 'legacy operation cannot carry provider generation evidence' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;
  IF NEW.logical_mailbox IS NULL AND (
    NEW.provider_epoch IS NOT NULL
    OR NEW.move_target_provider_mailbox_id IS NOT NULL
    OR NEW.move_target_provider_epoch IS NOT NULL
  ) THEN
    RAISE EXCEPTION 'legacy operation cannot gain provider generation evidence' USING ERRCODE='23514';
  END IF;
  IF NEW.logical_mailbox IS NOT NULL AND (
    NEW.provider_epoch IS DISTINCT FROM OLD.provider_epoch
    OR NEW.move_target_provider_mailbox_id IS DISTINCT FROM OLD.move_target_provider_mailbox_id
    OR NEW.move_target_provider_epoch IS DISTINCT FROM OLD.move_target_provider_epoch
  ) THEN
    RAISE EXCEPTION 'provider generation evidence is immutable' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END
$$;

CREATE OR REPLACE FUNCTION node_operation_draft_child_immutable_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    -- An import's insert (plainpost_restore_tenant_rows): the marker
    -- names this row's tenant and the inserting role owns the table.
    IF coalesce(current_setting('plainpost.tenant_restore', true), '') = NEW.tenant_id::text
       AND EXISTS (SELECT 1 FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID AND pg_catalog.pg_has_role(current_user, c.relowner, 'MEMBER')) THEN
      RETURN NEW;
    END IF;
    IF NEW.logical_mailbox IS NULL AND (
      NEW.draft_id IS NOT NULL
      OR NEW.draft_action IS NOT NULL
      OR NEW.draft_expected_revision IS NOT NULL
      OR NEW.draft_append_provider_mailbox_id IS NOT NULL
      OR NEW.draft_append_provider_epoch IS NOT NULL
    ) THEN
      RAISE EXCEPTION 'legacy operation cannot carry draft child evidence' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;
  IF NEW.draft_id IS DISTINCT FROM OLD.draft_id
      OR NEW.draft_action IS DISTINCT FROM OLD.draft_action
      OR NEW.draft_expected_revision IS DISTINCT FROM OLD.draft_expected_revision
      OR NEW.draft_append_provider_mailbox_id IS DISTINCT FROM OLD.draft_append_provider_mailbox_id
      OR NEW.draft_append_provider_epoch IS DISTINCT FROM OLD.draft_append_provider_epoch THEN
    RAISE EXCEPTION 'draft child evidence is immutable' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END
$$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_tenant_being_restored(uuid) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_create_restored_tenant(uuid, text) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_keep_restore_xact() SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_restore_tenant_rows(uuid, regclass, regclass) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_advance_tenant_sequence(uuid, regclass, text) SET search_path = %I, pg_temp', current_schema());
END
$$;

REVOKE EXECUTE ON FUNCTION plainpost_tenant_being_restored(uuid) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_create_restored_tenant(uuid, text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_restore_tenant_rows(uuid, regclass, regclass) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_advance_tenant_sequence(uuid, regclass, text) FROM PUBLIC;
