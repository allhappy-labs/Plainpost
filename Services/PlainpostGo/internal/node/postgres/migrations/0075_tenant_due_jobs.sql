-- plainpost:expand
-- Cross-tenant scheduler dispatch. In multi mode one dispatcher per process
-- asks which of the tenants it holds have due jobs, then wakes each tenant's
-- own scheduler worker, which claims in the tenant's context through RLS.
-- The function is SECURITY DEFINER so the runtime role, which has no tenant
-- in context and no privilege on node_tenant_runtime_leases, can ask it; it
-- returns tenant IDs only, never job data.
CREATE INDEX node_scheduled_jobs_due_global ON node_scheduled_jobs (due_at, id)
  WHERE state IN ('scheduled','running');   -- the one cross-tenant index (catalog allowlist); 0071 turned node_scheduled_jobs_work into (tenant_id, due_at, id)

-- The WHERE clause is the one ClaimDueJobs uses. p_now is the caller's clock,
-- as in ClaimDueJobs; the lease is live by the database's now(), as in 0074.
CREATE FUNCTION plainpost_due_job_tenants(p_holder text, p_now timestamptz, p_limit int) RETURNS SETOF uuid
  LANGUAGE sql STABLE SECURITY DEFINER
  AS $$ SELECT DISTINCT j.tenant_id FROM node_scheduled_jobs j
        JOIN node_tenant_runtime_leases l ON l.tenant_id = j.tenant_id AND l.holder = p_holder AND l.expires_at > now()
        WHERE (j.state = 'scheduled' AND j.due_at <= p_now AND (j.next_attempt_at IS NULL OR j.next_attempt_at <= p_now))
           OR (j.state = 'running' AND j.lease_until <= p_now)
        LIMIT p_limit $$;

DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION plainpost_due_job_tenants(text, timestamptz, int) SET search_path = %I, pg_temp', current_schema());
END
$$;

-- Only the owner and, through GrantRuntimeRole, the multi-mode runtime role
-- may call it.
REVOKE EXECUTE ON FUNCTION plainpost_due_job_tenants(text, timestamptz, int) FROM PUBLIC;
