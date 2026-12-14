-- plainpost:expand
-- A restored Node has no high-water mark: its old head may hold a recovery key
-- used or replaced since. Each restore counts up here, and a Node's recovery
-- routes wait until a member device confirms the head at the current count.
-- This count is the installation's, like the tenant directory, so it has no
-- tenant and no row-level security.
CREATE TABLE node_restore_generation (generation bigint NOT NULL CHECK (generation >= 0));
INSERT INTO node_restore_generation (generation) VALUES (0);

CREATE TABLE node_recovery_confirmations (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  generation bigint NOT NULL CHECK (generation >= 0),
  PRIMARY KEY (tenant_id, account_id));
ALTER TABLE node_recovery_confirmations ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_recovery_confirmations FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_recovery_confirmations
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
