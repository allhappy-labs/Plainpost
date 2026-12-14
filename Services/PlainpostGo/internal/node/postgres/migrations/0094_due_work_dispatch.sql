-- plainpost:expand
-- Process-wide dispatch of every tenant's background work (duework.Dispatcher).
-- In multi mode a tenant's workers (scheduled jobs, calendar operations, mail
-- rules, ingest and bulk actions, notification events) wait for a wake instead
-- of polling their tables every second or two. Once per round the process asks
-- this function which tenants it holds have work due, and of which kinds, then
-- wakes those workers, which claim in the tenant's context through RLS. Each
-- branch is its worker's claim predicate, so a woken worker finds the work and
-- a tenant with none due is not woken. The work bits are duework.Work's.
-- The function is SECURITY DEFINER, like plainpost_due_job_tenants (0075), so
-- the runtime role, which has no tenant in context and no privilege on the
-- directory tables, can ask it; it returns tenant IDs and bits only. Its owner
-- bypasses RLS (CheckTenancy proves it), so every join names tenant_id itself.

-- The rules worker's two other questions get small partial indexes of their own:
-- existing-mail apply requests, and Junk moves skipped for want of a Junk folder.
CREATE INDEX node_user_records_rule_apply ON node_user_records (tenant_id, updated_at)
  WHERE kind = 'mail_rule_apply.v1' AND NOT deleted;
CREATE INDEX node_rule_message_actions_awaiting_junk ON node_rule_message_actions (tenant_id, account_id, logical_mailbox)
  WHERE state = 'skipped' AND action = 'moveToJunk' AND last_error = 'no_junk_mailbox';

-- p_now is the caller's clock, as in the claims; a lease is live by the
-- database's now(), as in 0074. p_apply_before is p_now - rules.ApplyGrace and
-- p_calendar_reconcile is calendar.MaxReconcileAttempts.
CREATE FUNCTION plainpost_due_work_tenants(p_holder text, p_now timestamptz, p_apply_before timestamptz, p_calendar_reconcile int, p_limit int)
  RETURNS TABLE(tenant_id uuid, work int)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ WITH held AS MATERIALIZED (
          SELECT l.tenant_id, t.lifecycle FROM node_tenant_runtime_leases l
          JOIN node_tenants t ON t.tenant_id = l.tenant_id
          WHERE l.holder = p_holder AND l.expires_at > now()),
        due AS (
          -- 1 Jobs: the scheduler's own question (0090), lifecycle included.
          SELECT j.due AS tenant_id, 1 AS work FROM plainpost_due_job_tenants(p_holder, p_now, p_limit) AS j(due)
          UNION ALL
          -- 2 Calendar: Repository.ClaimPending.
          SELECT o.tenant_id, 2 FROM node_calendar_operations o
          JOIN node_calendar_connections c ON c.tenant_id = o.tenant_id AND c.account_id = o.account_id AND c.id = o.connection_id
          WHERE o.tenant_id IN (SELECT h.tenant_id FROM held h)
            AND o.frozen_operation IS NOT NULL
            AND (o.calendar_state IN ('pending','in_flight','uncertain') OR o.delivery_state IN ('pending','in_flight'))
            AND c.enabled AND c.generation = o.connection_generation
            AND (o.lease_until IS NULL OR o.lease_until <= p_now)
            AND (o.calendar_state IN ('pending','in_flight')
              OR (o.calendar_state = 'uncertain' AND o.reconcile_attempts < p_calendar_reconcile)
              OR (o.calendar_state = 'confirmed' AND o.delivery_state IN ('pending','in_flight')))
          UNION ALL
          -- 4 Rules: Repository.ClaimRuleActions (a running action whose lease
          -- expired is due: it is failed or claimed again) ...
          SELECT a.tenant_id, 4 FROM node_rule_message_actions a
          WHERE a.tenant_id IN (SELECT h.tenant_id FROM held h)
            AND a.state IN ('pending','running')
            AND ((a.state = 'pending' AND a.available_at <= p_now) OR (a.state = 'running' AND a.lease_until <= p_now))
          UNION ALL
          -- ... PendingApplyRequests, only where the rules worker applies them
          -- (lifecycleWorkActive: not paused or suspended) ...
          SELECT r.tenant_id, 4 FROM node_user_records r
          WHERE r.tenant_id IN (SELECT h.tenant_id FROM held h WHERE h.lifecycle NOT IN ('paused','suspended'))
            AND r.kind = 'mail_rule_apply.v1' AND NOT r.deleted AND r.updated_at <= p_apply_before
            AND NOT EXISTS (SELECT 1 FROM node_rule_runs run WHERE run.tenant_id = r.tenant_id AND run.account_id = r.account_id AND run.run_id = r.record_id)
          UNION ALL
          -- ... and RequeueRuleMovesAwaitingJunk, run by the same gated pass.
          SELECT a.tenant_id, 4 FROM node_rule_message_actions a
          WHERE a.tenant_id IN (SELECT h.tenant_id FROM held h WHERE h.lifecycle NOT IN ('paused','suspended'))
            AND a.state = 'skipped' AND a.action = 'moveToJunk' AND a.last_error = 'no_junk_mailbox'
            AND EXISTS (SELECT 1 FROM node_provider_mailbox_roles role
              JOIN node_provider_mailboxes box ON box.tenant_id = role.tenant_id AND box.account_id = role.account_id
                AND box.logical_mailbox = role.logical_mailbox AND box.provider_mailbox_id = role.provider_mailbox_id
                AND box.epoch = role.provider_epoch AND box.active
              WHERE role.tenant_id = a.tenant_id AND role.account_id = a.account_id
                AND role.logical_mailbox = a.logical_mailbox AND role.special_use = 'junk')
          UNION ALL
          -- 8 Actions and 16 BulkActions: Repository.ClaimIngestActions by class.
          SELECT i.tenant_id, CASE WHEN i.source = 'bulk_mail' THEN 16 ELSE 8 END FROM node_ingest_actions i
          WHERE i.tenant_id IN (SELECT h.tenant_id FROM held h)
            AND i.state IN ('pending','running')
            AND ((i.state = 'pending' AND i.next_attempt_at <= p_now) OR (i.state = 'running' AND i.lease_until <= p_now))
          UNION ALL
          -- 32 Events: Repository.PendingNotificationEvents.
          SELECT e.tenant_id, 32 FROM node_notification_events e
          WHERE e.tenant_id IN (SELECT h.tenant_id FROM held h) AND e.published_at IS NULL)
        SELECT due.tenant_id, bit_or(due.work)::int FROM due GROUP BY due.tenant_id LIMIT p_limit $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_due_work_tenants(text, timestamptz, timestamptz, int, int) SET search_path = %I, pg_temp', current_schema());
END
$$;

-- Only the owner and, through GrantRuntimeRole, the multi-mode runtime role
-- may call it.
REVOKE EXECUTE ON FUNCTION plainpost_due_work_tenants(text, timestamptz, timestamptz, int, int) FROM PUBLIC;
