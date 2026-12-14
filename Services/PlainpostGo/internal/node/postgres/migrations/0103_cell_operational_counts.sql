-- plainpost:expand
-- OPS-6 in multi mode: the database-state gauges (scheduled jobs by state and
-- kind, stuck running jobs, the notification outbox backlog, provider
-- mailboxes by sync state) summed over every tenant of the cell. Row-level
-- security confines a runtime-role query to the context's tenant, so a
-- multi-mode process had none of these gauges. The function is SECURITY
-- DEFINER (its owner, the migrator, bypasses RLS) and returns counts only:
-- a metric name, a closed state, the job kind the Node itself writes, and a
-- count, never a tenant, account, mailbox or job. Every process of the cell
-- reports the same cell-wide values.
--
--   metric                         state                               kind
--   scheduled_jobs                 scheduled | running | failed        the job's kind
--   scheduled_jobs_stuck_running   ''                                  ''
--   notification_outbox_pending    ''                                  ''
--   sync_mailboxes                 current | retrying | blocked        ''
--   sync_mailboxes_baseline_incomplete  ''                             ''
--
-- The sync_mailboxes states are MailboxSyncSummary's: blocked when a blocked
-- tag is set, retrying when it has failures, current otherwise; active
-- mailboxes only.
CREATE FUNCTION plainpost_cell_operational_counts(p_stuck_before timestamptz)
  RETURNS TABLE (metric text, state text, kind text, count bigint)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$
    SELECT 'scheduled_jobs', j.state, j.kind, count(*) FROM node_scheduled_jobs j
      WHERE j.state IN ('scheduled','running','failed') GROUP BY j.state, j.kind
    UNION ALL
    SELECT 'scheduled_jobs_stuck_running', '', '', count(*) FROM node_scheduled_jobs j
      WHERE j.state = 'running' AND j.lease_until < p_stuck_before
    UNION ALL
    SELECT 'notification_outbox_pending', '', '', count(*) FROM node_notification_envelopes e
      WHERE e.completed_at IS NULL
    UNION ALL
    SELECT 'sync_mailboxes', s.state, '', count(*) FROM (
      SELECT CASE WHEN m.blocked_error_tag IS NOT NULL THEN 'blocked' WHEN m.failure_count > 0 THEN 'retrying' ELSE 'current' END AS state
        FROM node_provider_mailboxes m WHERE m.active) s
      GROUP BY s.state
    UNION ALL
    SELECT 'sync_mailboxes_baseline_incomplete', '', '', count(*) FROM node_provider_mailboxes m
      WHERE m.active AND m.baseline_state <> 'complete'
  $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_cell_operational_counts(timestamptz) SET search_path = %I, pg_temp', current_schema());
END
$$;

-- Only the owner and, through GrantRuntimeRole, the multi-mode runtime role
-- may call it.
REVOKE EXECUTE ON FUNCTION plainpost_cell_operational_counts(timestamptz) FROM PUBLIC;
