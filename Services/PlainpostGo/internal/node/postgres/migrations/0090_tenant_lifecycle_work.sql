-- plainpost:expand
-- What a tenant's pause and resume do (hosted spec §9.5). paused_at is when
-- the tenant left active: a repeated pause, or a move between paused and
-- suspended, keeps the first date.
ALTER TABLE node_tenants ADD COLUMN paused_at timestamptz;

-- A job the flip failed has not had its FailureObserver run, which needs the
-- tenant's sealing key and a Go handler (the push, the end of the draft's
-- follow-ups). The tenant's lifecycle worker does that once and clears this.
ALTER TABLE node_scheduled_jobs ADD COLUMN failure_notice_pending boolean NOT NULL DEFAULT false;
CREATE INDEX node_scheduled_jobs_failure_notice ON node_scheduled_jobs (tenant_id, account_id, id) WHERE failure_notice_pending;

-- The service notice is an erase warning (the admin notice route).
ALTER TABLE node_notification_events DROP CONSTRAINT node_notification_events_kind_check,
  ADD CONSTRAINT node_notification_events_kind_check CHECK (kind IN ('follow_up_due','snooze_returned','scheduled_send_sent','scheduled_send_failed','scheduled_send_late','service_notice'));

-- Fails each scheduled send of the tenant that fell due while it could not
-- run, and returns how many: it must never send by itself afterwards. That
-- covers a retry in its backoff, a run a crash left behind, and a run still
-- holding its lease: a claim made before the pause, whose BeginScheduledSend
-- finds its job failed. A job with a journal row is left alone: its send began
-- before the pause, and its next run reads the journal, never submits, and
-- reports what the journal says (sent, possibly sent, refused).
-- The rows are locked first, each statement taking its own snapshot, so a Begin
-- that committed meanwhile shows its journal row to the UPDATE.
-- The text is scheduledmail.HeldSendReason.
CREATE FUNCTION plainpost_fail_held_sends(p_tenant uuid, p_now timestamptz) RETURNS integer
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  failed integer;
BEGIN
  PERFORM 1 FROM node_scheduled_jobs j
    WHERE j.tenant_id = p_tenant AND j.kind = 'scheduled_send' AND j.due_at <= p_now AND j.state IN ('scheduled', 'running')
    FOR UPDATE;
  UPDATE node_scheduled_jobs j
    SET state = 'failed', lease_owner = NULL, lease_until = NULL, next_attempt_at = NULL,
        last_error = 'Plainpost Sync was paused.', failure_notice_pending = true, updated_at = clock_timestamp()
    WHERE j.tenant_id = p_tenant AND j.kind = 'scheduled_send' AND j.due_at <= p_now AND j.state IN ('scheduled', 'running')
      AND NOT EXISTS (SELECT 1 FROM node_scheduled_sends s WHERE s.tenant_id = j.tenant_id AND s.account_id = j.account_id AND s.job_id = j.id);
  GET DIAGNOSTICS failed = ROW_COUNT;
  RETURN failed;
END
$$;

-- The one writer of a tenant's lifecycle. The row lock orders flips, and the
-- failing shares the flip's transaction, so no worker can read active while
-- a send held by this pause is still scheduled.
CREATE OR REPLACE FUNCTION plainpost_set_tenant_lifecycle(p_tenant uuid, p_lifecycle text) RETURNS boolean
  LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  previous text;
BEGIN
  IF EXISTS (SELECT 1 FROM node_tenants WHERE tenant_id = p_tenant AND installation) THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: installation tenant';
  END IF;
  SELECT lifecycle INTO previous FROM node_tenants WHERE tenant_id = p_tenant FOR UPDATE;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  IF previous = 'erasing' AND p_lifecycle <> 'erasing' THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'plainpost: erasing tenant';
  END IF;
  IF p_lifecycle = 'active' AND previous IN ('paused', 'suspended') THEN
    PERFORM plainpost_fail_held_sends(p_tenant, clock_timestamp());
  END IF;
  UPDATE node_tenants SET lifecycle = p_lifecycle,
      paused_at = CASE
        WHEN p_lifecycle = 'active' THEN NULL
        WHEN p_lifecycle IN ('paused', 'suspended') AND previous = 'active' THEN clock_timestamp()
        ELSE paused_at END,
      updated_at = clock_timestamp()
    WHERE tenant_id = p_tenant;
  RETURN true;
END
$$;

-- Locks the tenant for this transaction and says whether it is suspended: a
-- lapse-driven lifecycle write stops here, because only an operator lifts a
-- suspension. NULL when there is no such tenant.
CREATE FUNCTION plainpost_tenant_suspended_for_update(p_tenant uuid) RETURNS boolean
  LANGUAGE sql SECURITY DEFINER AS $$
  SELECT lifecycle = 'suspended' FROM node_tenants WHERE tenant_id = p_tenant FOR UPDATE
$$;

-- The dispatcher's question, with the lifecycle in it: a paused or suspended
-- tenant's worker claims nothing, so a due job there must not wake it, keep it
-- looking busy, or hold it to this process. It still owes a failure notice.
CREATE OR REPLACE FUNCTION plainpost_due_job_tenants(p_holder text, p_now timestamptz, p_limit int) RETURNS SETOF uuid
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT l.tenant_id FROM node_tenant_runtime_leases l
        JOIN node_tenants t ON t.tenant_id = l.tenant_id
        WHERE l.holder = p_holder AND l.expires_at > now() AND (
          (t.lifecycle = 'active' AND EXISTS (SELECT 1 FROM node_scheduled_jobs j WHERE j.tenant_id = l.tenant_id AND (
             (j.state = 'scheduled' AND j.due_at <= p_now AND (j.next_attempt_at IS NULL OR j.next_attempt_at <= p_now))
             OR (j.state = 'running' AND j.lease_until <= p_now))))
          OR EXISTS (SELECT 1 FROM node_scheduled_jobs j WHERE j.tenant_id = l.tenant_id AND j.failure_notice_pending))
        LIMIT p_limit $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_due_job_tenants(text, timestamptz, int) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_tenant_suspended_for_update(uuid) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_fail_held_sends(uuid, timestamptz) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_set_tenant_lifecycle(uuid, text) SET search_path = %I, pg_temp', current_schema());
END
$$;

REVOKE EXECUTE ON FUNCTION plainpost_fail_held_sends(uuid, timestamptz) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION plainpost_tenant_suspended_for_update(uuid) FROM PUBLIC;
