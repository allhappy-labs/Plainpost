-- plainpost:expand
-- The tenant's activity log (activity.v1, team-foundations design 2.7 and 4.1;
-- #24): one row per object an action changed, naming who acted (the verified
-- principal, the person it acts for, the signed origin, run and surface), what
-- they did and how it ended. Never content: no subject, body, address or label
-- name. seq orders an account's entries (a bigserial, so gaps are allowed and an
-- archive carries it); an entry a signed operation caused names its idempotency
-- key, and appending the same (operation, action, target) again is a no-op, so
-- a replay never writes an entry twice.
--
-- Append-only: a trigger refuses every UPDATE, every TRUNCATE, and a DELETE
-- except the two that end entries, the retention purge (400 days, owner
-- decision Q3 a) and tenant erase. Both set plainpost.activity_purge for their
-- transaction; a hosted tenant's erase deletes its node_tenants row, whose
-- cascade the trigger lets through once that row is gone or erasing (the
-- break-glass pattern of Sync Control 0001).
CREATE TABLE node_activity (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  seq bigserial NOT NULL,
  at timestamptz NOT NULL,
  principal_kind text NOT NULL CHECK (principal_kind IN ('device', 'agent', 'node', 'operator')),
  principal_id uuid NOT NULL,
  person_id uuid,
  origin text NOT NULL CHECK (origin IN ('human', 'agent', 'rule', 'schedule')),
  run_id text CHECK (run_id IS NULL OR octet_length(run_id) BETWEEN 1 AND 128),
  grant_id uuid,
  surface text CHECK (surface IS NULL OR octet_length(surface) BETWEEN 1 AND 32),
  action text NOT NULL CHECK (octet_length(action) BETWEEN 3 AND 64),
  target_kind text NOT NULL CHECK (octet_length(target_kind) BETWEEN 1 AND 32),
  target_id text NOT NULL CHECK (octet_length(target_id) BETWEEN 1 AND 512),
  logical_mailbox bytea CHECK (logical_mailbox IS NULL OR octet_length(logical_mailbox) = 32),
  conversation_key text CHECK (conversation_key IS NULL OR octet_length(conversation_key) BETWEEN 1 AND 128),
  result text NOT NULL CHECK (result IN ('applied', 'rejected', 'conflicted', 'uncertain')),
  operation_id text CHECK (operation_id IS NULL OR octet_length(operation_id) BETWEEN 1 AND 512),
  PRIMARY KEY (tenant_id, account_id, seq),
  CHECK ((principal_kind = 'agent') = (grant_id IS NOT NULL)),
  CHECK (principal_kind NOT IN ('agent', 'node') OR person_id IS NOT NULL),
  CHECK (principal_kind <> 'operator' OR (person_id IS NULL AND origin = 'human')),
  CHECK ((origin = 'agent') <= (run_id IS NOT NULL)));

CREATE UNIQUE INDEX node_activity_operation_target ON node_activity (tenant_id, account_id, operation_id, action, target_kind, target_id)
  WHERE operation_id IS NOT NULL;
CREATE INDEX node_activity_at ON node_activity (tenant_id, at);

-- account_id determines tenant_id, as on every per-account table (0096).
CREATE STATISTICS node_activity_tenant_account (dependencies) ON tenant_id, account_id FROM node_activity;

ALTER TABLE node_activity ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_activity FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_activity
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());

-- SECURITY INVOKER, as every trigger function on a tenant table, so RLS
-- applies. A purge's delete returns before node_tenants is read; a hosted
-- erase's cascade runs as plainpost_delete_tenant's owner, who may read it;
-- the runtime role may not read node_tenants, so any other delete of its is
-- refused there.
CREATE FUNCTION plainpost_activity_append_only() RETURNS trigger
  LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    IF coalesce(current_setting('plainpost.activity_purge', true), '') = 'on' THEN
      RETURN OLD;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM node_tenants AS t WHERE t.tenant_id = OLD.tenant_id AND t.lifecycle <> 'erasing') THEN
      RETURN OLD;
    END IF;
  END IF;
  RAISE EXCEPTION 'node_activity is append-only' USING ERRCODE = 'restrict_violation';
END
$$;

CREATE TRIGGER node_activity_append_only
  BEFORE UPDATE OR DELETE ON node_activity
  FOR EACH ROW EXECUTE FUNCTION plainpost_activity_append_only();

CREATE TRIGGER node_activity_no_truncate
  BEFORE TRUNCATE ON node_activity
  FOR EACH STATEMENT EXECUTE FUNCTION plainpost_activity_append_only();
