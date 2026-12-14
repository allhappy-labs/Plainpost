-- plainpost:expand
-- Each tenant's data key, wrapped by its own OpenBao Transit key
-- (PLAINPOST_NODE_KEY_PROVIDER=openbao). The Node stores only the Transit
-- ciphertext; the plaintext key lives in process memory. destroyed_at marks a
-- tenant whose Transit key was deleted, so no process unwraps it again. The
-- file provider stores no row here.
CREATE TABLE node_tenant_keys (
  tenant_id uuid PRIMARY KEY DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  provider text NOT NULL CHECK (provider = 'openbao'),
  transit_key text NOT NULL CHECK (transit_key ~ '^plainpost-tenant-[0-9a-f-]{36}$'),
  wrapped_key text NOT NULL CHECK (octet_length(wrapped_key) BETWEEN 12 AND 512 AND wrapped_key LIKE 'vault:v%:%'),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  destroyed_at timestamptz);

ALTER TABLE node_tenant_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_tenant_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_tenant_keys
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
