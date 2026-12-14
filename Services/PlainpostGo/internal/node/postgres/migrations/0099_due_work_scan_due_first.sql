-- plainpost:expand
-- The dispatcher's question costs what is due, not what is held, and it asks
-- for the per-tenant work that used to poll on its own.
--
-- 0094 took the process's held tenants first and probed each work table once
-- per held tenant (nested loops over node_calendar_connections,
-- node_rule_message_actions and node_ingest_actions, and plainpost_due_job_tenants
-- probed node_scheduled_jobs the same way): at 10,000 held tenants and nothing
-- due, 27 ms and ~80,000 buffer hits every round. Now every branch scans its
-- work table's partial index (or a table that holds only queued work) on its
-- own, with no reference to the held set; the few tenants found are then
-- checked against their lease (primary key) and their lifecycle. Results are
-- unchanged for the 0094 kinds.
--
-- New kinds (duework.Work), each its worker's own question, so the worker
-- waits for a wake instead of looking every 30 s:
--   64   Snoozes: a first snooze waiting for its folder, or a snooze that
--        ended in the last two minutes: the folder worker then sweeps every
--        30 s on its own while a snooze is within its 24 h window (and at
--        start), so a tenant stays in this answer only while it has work to
--        start, not for a day after every snooze.
--   128  Invitations: a calendar invitation job pending.
--   256  Lifecycle: a failure notice owed, or a live snooze of a paused or
--        suspended tenant (lifecyclework returns them).
--   512  Recorded: a mailbox whose head receipt is a recorded (signed)
--        mutation that never reached the provider and is due
--        (Repository.UnfinishedDurableOperations and the driver's filter).
--   1024 Trust: a join offer whose MAC key outlived its expiry, or that
--        expired more than a day ago (PruneJoinOffers, joinOfferRetention).
--   2048 SearchRebuild: a queued search rebuild (node_search_rebuilds holds
--        only queued work).

-- Running jobs whose lease may have lapsed, without scanning every scheduled one.
CREATE INDEX node_scheduled_jobs_running_lease ON node_scheduled_jobs (lease_until) WHERE state = 'running';
-- Snoozes that just ended, across tenants.
CREATE INDEX node_snoozes_finished_recent ON node_snoozes (updated_at) WHERE state IN ('returned','cancelled','failed');
-- Pending invitation jobs.
CREATE INDEX node_calendar_invitation_jobs_pending ON node_calendar_invitation_jobs (tenant_id) WHERE state = 'pending';
-- Join offers by expiry, across tenants.
CREATE INDEX node_join_offers_due ON node_join_offers (expires_at);
-- Paused and suspended tenants (few).
CREATE INDEX node_tenants_held_back ON node_tenants (tenant_id) WHERE lifecycle IN ('paused','suspended');

-- Same signature, owner and grants as 0094; the bits of 0094 are unchanged.
-- gate: 0 any lifecycle, 1 not paused or suspended (lifecycleWorkActive),
-- 2 active (the scheduler's claim, 0090).
CREATE OR REPLACE FUNCTION plainpost_due_work_tenants(p_holder text, p_now timestamptz, p_apply_before timestamptz, p_calendar_reconcile int, p_limit int)
  RETURNS TABLE(tenant_id uuid, work int)
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ WITH due(tenant_id, work, gate) AS MATERIALIZED (
          -- 1 Jobs: a scheduled job due (active tenants only) ...
          SELECT DISTINCT j.tenant_id, 1, 2 FROM node_scheduled_jobs j
          WHERE j.state IN ('scheduled','running') AND j.state = 'scheduled' AND j.due_at <= p_now
            AND (j.next_attempt_at IS NULL OR j.next_attempt_at <= p_now)
          UNION ALL
          -- ... or running past its lease ...
          SELECT DISTINCT j.tenant_id, 1, 2 FROM node_scheduled_jobs j
          WHERE j.state = 'running' AND j.lease_until <= p_now
          UNION ALL
          -- ... and, in any lifecycle, a failure notice owed (also 256).
          SELECT DISTINCT j.tenant_id, 1 | 256, 0 FROM node_scheduled_jobs j WHERE j.failure_notice_pending
          UNION ALL
          -- 2 Calendar: Repository.ClaimPending.
          SELECT DISTINCT o.tenant_id, 2, 0 FROM node_calendar_operations o
          JOIN node_calendar_connections c ON c.tenant_id = o.tenant_id AND c.account_id = o.account_id AND c.id = o.connection_id
          WHERE o.frozen_operation IS NOT NULL
            AND (o.calendar_state IN ('pending','in_flight','uncertain') OR o.delivery_state IN ('pending','in_flight'))
            AND c.enabled AND c.generation = o.connection_generation
            AND (o.lease_until IS NULL OR o.lease_until <= p_now)
            AND (o.calendar_state IN ('pending','in_flight')
              OR (o.calendar_state = 'uncertain' AND o.reconcile_attempts < p_calendar_reconcile)
              OR (o.calendar_state = 'confirmed' AND o.delivery_state IN ('pending','in_flight')))
          UNION ALL
          -- 4 Rules: Repository.ClaimRuleActions (a running action whose lease
          -- expired is due: it is failed or claimed again) ...
          SELECT DISTINCT a.tenant_id, 4, 0 FROM node_rule_message_actions a
          WHERE a.state IN ('pending','running')
            AND ((a.state = 'pending' AND a.available_at <= p_now) OR (a.state = 'running' AND a.lease_until <= p_now))
          UNION ALL
          -- ... PendingApplyRequests, only where the rules worker applies them ...
          SELECT DISTINCT r.tenant_id, 4, 1 FROM node_user_records r
          WHERE r.kind = 'mail_rule_apply.v1' AND NOT r.deleted AND r.updated_at <= p_apply_before
            AND NOT EXISTS (SELECT 1 FROM node_rule_runs run WHERE run.tenant_id = r.tenant_id AND run.account_id = r.account_id AND run.run_id = r.record_id)
          UNION ALL
          -- ... and RequeueRuleMovesAwaitingJunk, run by the same gated pass.
          SELECT DISTINCT a.tenant_id, 4, 1 FROM node_rule_message_actions a
          WHERE a.state = 'skipped' AND a.action = 'moveToJunk' AND a.last_error = 'no_junk_mailbox'
            AND EXISTS (SELECT 1 FROM node_provider_mailbox_roles role
              JOIN node_provider_mailboxes box ON box.tenant_id = role.tenant_id AND box.account_id = role.account_id
                AND box.logical_mailbox = role.logical_mailbox AND box.provider_mailbox_id = role.provider_mailbox_id
                AND box.epoch = role.provider_epoch AND box.active
              WHERE role.tenant_id = a.tenant_id AND role.account_id = a.account_id
                AND role.logical_mailbox = a.logical_mailbox AND role.special_use = 'junk')
          UNION ALL
          -- 8 Actions and 16 BulkActions: Repository.ClaimIngestActions by class.
          SELECT DISTINCT i.tenant_id, CASE WHEN i.source = 'bulk_mail' THEN 16 ELSE 8 END, 0 FROM node_ingest_actions i
          WHERE i.state IN ('pending','running')
            AND ((i.state = 'pending' AND i.next_attempt_at <= p_now) OR (i.state = 'running' AND i.lease_until <= p_now))
          UNION ALL
          -- 32 Events: Repository.PendingNotificationEvents.
          SELECT DISTINCT e.tenant_id, 32, 0 FROM node_notification_events e WHERE e.published_at IS NULL
          UNION ALL
          -- 64 Snoozes: AwaitingFolderSnoozes, and a snooze that just ended
          -- (the start of RecentlyFinishedSnoozes' window).
          SELECT DISTINCT s.tenant_id, 64, 0 FROM node_snoozes s WHERE s.state = 'awaiting_folder'
          UNION ALL
          SELECT DISTINCT s.tenant_id, 64, 0 FROM node_snoozes s
          WHERE s.state IN ('returned','cancelled','failed') AND s.updated_at >= p_now - interval '2 minutes'
          UNION ALL
          -- 128 Invitations: PendingInvitationJobs.
          SELECT DISTINCT j.tenant_id, 128, 0 FROM node_calendar_invitation_jobs j
          JOIN node_calendar_invitations i ON i.tenant_id = j.tenant_id AND i.account_id = j.account_id
            AND i.message_id = j.message_id AND i.invitation_id = j.invitation_id
          WHERE j.state = 'pending'
          UNION ALL
          -- 256 Lifecycle: a paused or suspended tenant's live snoozes
          -- (ReturnAllForPause's LiveSnoozes); the failure notices are above.
          SELECT t.tenant_id, 256, 0 FROM node_tenants t
          WHERE t.lifecycle IN ('paused','suspended')
            AND EXISTS (SELECT 1 FROM node_snoozes s WHERE s.tenant_id = t.tenant_id AND s.state IN ('awaiting_folder','active','returning'))
          UNION ALL
          -- 512 Recorded: each mailbox's head (ClaimMailboxOperation's order)
          -- when the recorded-mutation driver would start it now.
          SELECT DISTINCT head.tenant_id, 512, 0 FROM (
            SELECT DISTINCT ON (o.tenant_id, o.account_id, o.logical_mailbox)
              o.tenant_id, o.state, o.provider_started_at, o.available_at, o.signer_device_id, o.canonical_bytes IS NOT NULL OR o.canonical_sealed IS NOT NULL AS canonical
            FROM node_operations o
            WHERE o.logical_mailbox IS NOT NULL AND o.state IN ('pending','executing','reconciling')
            ORDER BY o.tenant_id, o.account_id, o.logical_mailbox, o.available_at, o.created_at, o.id) head
          WHERE head.state IN ('pending','executing') AND head.provider_started_at IS NULL AND head.available_at <= p_now
            AND head.signer_device_id IS NOT NULL AND head.canonical
          UNION ALL
          -- 1024 Trust: PruneJoinOffers' two writes.
          SELECT DISTINCT o.tenant_id, 1024, 0 FROM node_join_offers o
          WHERE o.expires_at <= p_now
            AND (o.mac_key <> decode(repeat('00', 32), 'hex') OR o.expires_at < p_now - interval '24 hours')
          UNION ALL
          -- 2048 SearchRebuild: RebuildSearchBatch's queue.
          SELECT DISTINCT b.tenant_id, 2048, 0 FROM node_search_rebuilds b)
        SELECT due.tenant_id, bit_or(due.work)::int FROM due
        JOIN node_tenant_runtime_leases l ON l.tenant_id = due.tenant_id
        JOIN node_tenants t ON t.tenant_id = due.tenant_id
        WHERE l.holder = p_holder AND l.expires_at > now()
          AND (due.gate = 0
            OR (due.gate = 1 AND t.lifecycle NOT IN ('paused','suspended'))
            OR (due.gate = 2 AND t.lifecycle = 'active'))
        GROUP BY due.tenant_id LIMIT p_limit $$;

-- The rebalancer's due-job read (0090), the same way round: the due jobs
-- first, then the lease.
CREATE OR REPLACE FUNCTION plainpost_due_job_tenants(p_holder text, p_now timestamptz, p_limit int) RETURNS SETOF uuid
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ WITH due(tenant_id, gate) AS MATERIALIZED (
          SELECT DISTINCT j.tenant_id, 2 FROM node_scheduled_jobs j
          WHERE j.state IN ('scheduled','running') AND j.state = 'scheduled' AND j.due_at <= p_now
            AND (j.next_attempt_at IS NULL OR j.next_attempt_at <= p_now)
          UNION ALL
          SELECT DISTINCT j.tenant_id, 2 FROM node_scheduled_jobs j
          WHERE j.state = 'running' AND j.lease_until <= p_now
          UNION ALL
          SELECT DISTINCT j.tenant_id, 0 FROM node_scheduled_jobs j WHERE j.failure_notice_pending)
        SELECT DISTINCT due.tenant_id FROM due
        JOIN node_tenant_runtime_leases l ON l.tenant_id = due.tenant_id
        JOIN node_tenants t ON t.tenant_id = due.tenant_id
        WHERE l.holder = p_holder AND l.expires_at > now() AND (due.gate = 0 OR t.lifecycle = 'active')
        LIMIT p_limit $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_due_work_tenants(text, timestamptz, timestamptz, int, int) SET search_path = %I, pg_temp', current_schema());
  EXECUTE format('ALTER FUNCTION plainpost_due_job_tenants(text, timestamptz, int) SET search_path = %I, pg_temp', current_schema());
END
$$;
