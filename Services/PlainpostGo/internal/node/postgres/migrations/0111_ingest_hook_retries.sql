-- plainpost:expand
-- An ingest hook (mail rules, a snooze woken by a reply, a follow-up answered
-- by a reply) decides on newly arrived mail inside the page's commit. A hook
-- that failed there was rolled back by itself and the page committed without
-- it, so those messages were never decided on: a rule never ran on them, a
-- snooze or follow-up never saw its reply.
--
-- The page now leaves a row here for each hook that failed, with the
-- messages it was given. The rules worker runs the hook again on them, with
-- back-off, and drops the row once the hook ran or after a bounded number of
-- attempts. A binary from before this migration never reads this table.
CREATE TABLE node_ingest_hook_retries (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  logical_mailbox bytea NOT NULL CHECK (octet_length(logical_mailbox) = 32),
  id uuid NOT NULL DEFAULT gen_random_uuid(),
  hook text NOT NULL CHECK (octet_length(hook) BETWEEN 1 AND 64),
  message_ids text[] NOT NULL CHECK (cardinality(message_ids) >= 1),
  attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at timestamptz NOT NULL,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (tenant_id, account_id, id),
  FOREIGN KEY (tenant_id, account_id, logical_mailbox) REFERENCES node_logical_mailboxes(tenant_id, account_id, id) ON DELETE CASCADE);

CREATE INDEX node_ingest_hook_retries_due ON node_ingest_hook_retries (tenant_id, account_id, next_attempt_at);

-- account_id determines tenant_id, as on every per-account table (0096).
CREATE STATISTICS node_ingest_hook_retries_tenant_account (dependencies) ON tenant_id, account_id FROM node_ingest_hook_retries;

ALTER TABLE node_ingest_hook_retries ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_ingest_hook_retries FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_ingest_hook_retries
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
