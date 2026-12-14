-- plainpost:expand
-- A provider account removed from the Node left no trace: the account
-- catalog simply stopped listing it. A device could not tell "removed" from
-- "not listed in this answer" (an account the catalog cannot describe, a
-- configuration switched off), and it answered absence by removing its copy
-- of the account with its mail (SW-3).
--
-- The removal now leaves the logical mailbox's ID here, and the catalog lists
-- it as removed. Only that lets a device let go of its copy. A row holds no
-- mail and no address. Rows are kept for half a year, long enough for a
-- device that was away; a device away longer keeps the account until the
-- person removes it there.
CREATE TABLE node_removed_logical_mailboxes (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  logical_mailbox bytea NOT NULL CHECK (octet_length(logical_mailbox) = 32),
  removed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (tenant_id, account_id, logical_mailbox));

-- account_id determines tenant_id, as on every per-account table (0096).
CREATE STATISTICS node_removed_logical_mailboxes_tenant_account (dependencies) ON tenant_id, account_id FROM node_removed_logical_mailboxes;

ALTER TABLE node_removed_logical_mailboxes ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_removed_logical_mailboxes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_removed_logical_mailboxes
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
