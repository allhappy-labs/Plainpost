-- plainpost:expand
-- A tenant's scheduled erase (erase_schedule.v1): an operator (Sync Control)
-- sets a pending erase date without changing the tenant's lifecycle, every
-- member device sees it in /v1/status, and any member device cancels it. The
-- Node never erases on its own: the operator erases later through
-- plainpost_request_scheduled_tenant_erase, which refuses a schedule that is
-- no longer in force. Additive: no earlier binary reads or writes it.
--
-- One row per schedule ID, kept for good: a cancelled ID is never revived,
-- and a consumed one stays after the purge, so a retried scheduled erase of
-- a purged tenant still answers its receipt. A tenant has at most one
-- schedule in force (node_tenant_erase_schedules_in_force). It is a
-- directory table, like node_tenant_erasures: no tenant_id setting and no
-- row-level security, and the runtime role reaches it only through the
-- SECURITY DEFINER functions below. plainpost_delete_tenant removes the
-- tenant's rows except the consumed ones. Times and a fixed reason only,
-- never content or account IDs.
CREATE TABLE node_tenant_erase_schedules (
  schedule_id uuid PRIMARY KEY, tenant_id uuid NOT NULL,
  reason text NOT NULL CHECK (reason = 'start_over'),
  state text NOT NULL CHECK (state IN ('scheduled','cancelled','consumed')),
  erases_at timestamptz NOT NULL, requested_at timestamptz NOT NULL,
  cancelled_at timestamptz, cancelled_by text CHECK (cancelled_by IN ('device','operator')),
  CHECK ((state = 'cancelled') = (cancelled_at IS NOT NULL)));
CREATE UNIQUE INDEX node_tenant_erase_schedules_in_force ON node_tenant_erase_schedules (tenant_id) WHERE state = 'scheduled';
CREATE INDEX node_tenant_erase_schedules_tenant ON node_tenant_erase_schedules (tenant_id);

-- Sets tenant p_tenant's erase schedule p_schedule. Answers:
--   'created'   a new schedule;
--   'same'      p_schedule is already this tenant's and scheduled (a
--               retry; the stored row is unchanged, its erases_at wins);
--   'cancelled' p_schedule was cancelled: it is never revived;
--   'exists'    p_schedule is another tenant's, or another schedule of
--               this tenant is in force;
--   'erasing'   p_schedule was consumed, or the tenant is erasing, or
--               erased (no row, a receipt);
--   'missing'   no such tenant, or the installation tenant.
-- The tenant row is locked first, then the schedule row, as in every
-- function here, so two of them never wait on each other in a cycle. Rows
-- of other IDs are never changed.
CREATE FUNCTION plainpost_set_tenant_erase_schedule(p_tenant uuid, p_schedule uuid, p_reason text, p_erases_at timestamptz, p_now timestamptz)
  RETURNS text
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  row_installation boolean;
  row_lifecycle text;
  owner_tenant uuid;
  current_state text;
BEGIN
  IF p_tenant IS NULL OR p_schedule IS NULL OR p_reason IS DISTINCT FROM 'start_over' OR p_erases_at IS NULL OR p_now IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid tenant erase schedule';
  END IF;
  SELECT t.installation, t.lifecycle INTO row_installation, row_lifecycle FROM node_tenants t WHERE t.tenant_id = p_tenant FOR UPDATE;
  IF NOT FOUND THEN
    IF EXISTS (SELECT 1 FROM node_tenant_erasures e WHERE e.tenant_id = p_tenant) THEN
      RETURN 'erasing';
    END IF;
    RETURN 'missing';
  END IF;
  IF row_installation THEN
    RETURN 'missing';
  END IF;
  SELECT s.tenant_id, s.state INTO owner_tenant, current_state FROM node_tenant_erase_schedules s WHERE s.schedule_id = p_schedule FOR UPDATE;
  IF FOUND THEN
    IF owner_tenant <> p_tenant THEN
      RETURN 'exists';
    ELSIF current_state = 'scheduled' THEN
      IF row_lifecycle = 'erasing' THEN
        RETURN 'erasing';
      END IF;
      RETURN 'same';
    ELSIF current_state = 'cancelled' THEN
      RETURN 'cancelled';
    END IF;
    RETURN 'erasing';
  END IF;
  IF row_lifecycle = 'erasing' THEN
    RETURN 'erasing';
  END IF;
  IF EXISTS (SELECT 1 FROM node_tenant_erase_schedules s WHERE s.tenant_id = p_tenant AND s.state = 'scheduled') THEN
    RETURN 'exists';
  END IF;
  INSERT INTO node_tenant_erase_schedules (schedule_id, tenant_id, reason, state, erases_at, requested_at)
    VALUES (p_schedule, p_tenant, p_reason, 'scheduled', p_erases_at, p_now);
  RETURN 'created';
END
$$;

-- Tenant p_tenant's erase schedule: the one in force, else the latest
-- requested; no row when it has none.
CREATE FUNCTION plainpost_tenant_erase_schedule(p_tenant uuid)
  RETURNS TABLE(schedule_id uuid, reason text, state text, erases_at timestamptz, requested_at timestamptz, cancelled_at timestamptz)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT s.schedule_id, s.reason, s.state, s.erases_at, s.requested_at, s.cancelled_at
        FROM node_tenant_erase_schedules s WHERE s.tenant_id = p_tenant
        ORDER BY (s.state = 'scheduled') DESC, s.requested_at DESC, s.schedule_id LIMIT 1 $$;

-- Cancels tenant p_tenant's schedule in force, by p_by ('device' or
-- 'operator'). The outcome is 'cancelled' with the cancelled schedule's
-- row; 'none' when nothing is scheduled; 'consumed' when the erase began
-- (a consumed schedule exists, or the tenant is erasing anyway after an
-- unscheduled erase), so a cancel can no longer stop it. The tenant row is
-- share-locked first, so a cancel and an erase of the tenant take turns.
CREATE FUNCTION plainpost_cancel_tenant_erase_schedule(p_tenant uuid, p_by text, p_now timestamptz)
  RETURNS TABLE(outcome text, schedule_id uuid, reason text, state text, erases_at timestamptz, requested_at timestamptz, cancelled_at timestamptz)
  LANGUAGE plpgsql SECURITY DEFINER AS $$
#variable_conflict use_column
DECLARE
  row_lifecycle text;
BEGIN
  IF p_tenant IS NULL OR p_by IS NULL OR p_by NOT IN ('device', 'operator') OR p_now IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid tenant erase schedule cancel';
  END IF;
  SELECT t.lifecycle INTO row_lifecycle FROM node_tenants t WHERE t.tenant_id = p_tenant FOR SHARE;
  IF row_lifecycle = 'erasing' OR EXISTS (SELECT 1 FROM node_tenant_erase_schedules s WHERE s.tenant_id = p_tenant AND s.state = 'consumed') THEN
    RETURN QUERY SELECT 'consumed'::text, NULL::uuid, NULL::text, NULL::text, NULL::timestamptz, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;
  RETURN QUERY UPDATE node_tenant_erase_schedules s SET state = 'cancelled', cancelled_at = p_now, cancelled_by = p_by
    WHERE s.tenant_id = p_tenant AND s.state = 'scheduled'
    RETURNING 'cancelled'::text, s.schedule_id, s.reason, s.state, s.erases_at, s.requested_at, s.cancelled_at;
  IF NOT FOUND THEN
    RETURN QUERY SELECT 'none'::text, NULL::uuid, NULL::text, NULL::text, NULL::timestamptz, NULL::timestamptz, NULL::timestamptz;
  END IF;
END
$$;

-- Requests tenant p_tenant's erase on the precondition that its schedule
-- p_schedule is in force. In one transaction it locks the tenant row, then
-- that schedule row, then: 'scheduled' becomes 'consumed' and the 0080
-- erase is requested; already 'consumed' returns the existing receipt (a
-- purged tenant's included: the consumed row outlives the purge); anything
-- else (cancelled, another tenant's or no such ID) raises 'plainpost: erase
-- schedule cancelled' and writes nothing. A tenant that does not exist (no
-- row and no receipt) returns no row; the installation tenant is refused
-- as by plainpost_request_tenant_erase. The due time is not checked: the
-- operator owns it.
CREATE FUNCTION plainpost_request_scheduled_tenant_erase(p_tenant uuid, p_schedule uuid, p_now timestamptz, p_provider_window interval)
  RETURNS TABLE(tenant_id uuid, phase text, requested_at timestamptz, provider_deadline timestamptz, purge_deadline timestamptz,
    key_destroy_confirmed_at timestamptz, key_destroyed_at timestamptz, purged_at timestamptz, report jsonb, fence bigint)
  LANGUAGE plpgsql SECURITY DEFINER AS $$
#variable_conflict use_column
DECLARE
  row_installation boolean;
  current_state text;
BEGIN
  IF p_tenant IS NULL OR p_schedule IS NULL OR p_now IS NULL OR p_provider_window IS NULL OR p_provider_window <= interval '0' THEN
    RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'plainpost: invalid tenant erase request';
  END IF;
  SELECT t.installation INTO row_installation FROM node_tenants t WHERE t.tenant_id = p_tenant FOR UPDATE;
  IF FOUND AND row_installation THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: installation tenant';
  END IF;
  IF row_installation IS NULL AND NOT EXISTS (SELECT 1 FROM node_tenant_erasures e WHERE e.tenant_id = p_tenant) THEN
    RETURN;
  END IF;
  SELECT s.state INTO current_state FROM node_tenant_erase_schedules s WHERE s.schedule_id = p_schedule AND s.tenant_id = p_tenant FOR UPDATE;
  IF NOT FOUND OR current_state = 'cancelled' THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: erase schedule cancelled';
  END IF;
  IF current_state = 'scheduled' THEN
    UPDATE node_tenant_erase_schedules s SET state = 'consumed' WHERE s.schedule_id = p_schedule;
  END IF;
  RETURN QUERY SELECT r.tenant_id, r.phase, r.requested_at, r.provider_deadline, r.purge_deadline,
    r.key_destroy_confirmed_at, r.key_destroyed_at, r.purged_at, r.report, r.fence
    FROM plainpost_request_tenant_erase(p_tenant, p_now, p_provider_window) r;
END
$$;

-- plainpost_delete_tenant (0079) also deletes the tenant's erase schedules,
-- which keep no foreign key to node_tenants, except the consumed one: it
-- outlives the purge with the erase receipt, so a retried scheduled erase
-- answers that receipt. Otherwise unchanged.
CREATE OR REPLACE FUNCTION plainpost_delete_tenant(p_tenant uuid) RETURNS boolean
  LANGUAGE plpgsql SECURITY DEFINER AS $$
BEGIN
  DELETE FROM node_tenants WHERE tenant_id = p_tenant AND NOT installation AND lifecycle = 'erasing';
  IF FOUND THEN
    DELETE FROM node_tenant_erase_schedules WHERE tenant_id = p_tenant AND state <> 'consumed';
    RETURN true;
  END IF;
  IF EXISTS (SELECT 1 FROM node_tenants WHERE tenant_id = p_tenant) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: tenant not erasing';
  END IF;
  RETURN false;
END
$$;

-- CREATE OR REPLACE resets a function's SET clauses, so the re-created
-- plainpost_delete_tenant is pinned again with the new ones.
DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_set_tenant_erase_schedule(uuid, uuid, text, timestamptz, timestamptz) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_erase_schedule(uuid) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_cancel_tenant_erase_schedule(uuid, text, timestamptz) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_request_scheduled_tenant_erase(uuid, uuid, timestamptz, interval) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_delete_tenant(uuid) SET search_path = %I, pg_temp', current_schema());
END
$$;

-- New functions are executable by PUBLIC by default; the definers are for
-- the owner and, through GrantRuntimeRole, the multi-mode runtime role only.
-- CREATE OR REPLACE keeps the earlier grants; revoking again is a no-op.
REVOKE EXECUTE ON FUNCTION plainpost_set_tenant_erase_schedule(uuid, uuid, text, timestamptz, timestamptz) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_erase_schedule(uuid) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_cancel_tenant_erase_schedule(uuid, text, timestamptz) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_request_scheduled_tenant_erase(uuid, uuid, timestamptz, interval) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_delete_tenant(uuid) FROM PUBLIC;
