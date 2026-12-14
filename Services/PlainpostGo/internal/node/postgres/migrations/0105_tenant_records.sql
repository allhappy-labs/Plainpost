-- plainpost:expand
-- Tenant-scope user records (user_records_cas.v1): team-wide records (team
-- rules, templates, label definitions, shared signatures) that every member's
-- devices read, in one revision sequence per tenant. node_user_records' shape
-- without the account key; updated_by_account and updated_by_device name the
-- writer, and are not foreign keys, so a record outlives its author's account.
-- The payload is sealed from the first write (payload_sealed); payload is
-- never written and is only the plaintext column the content-seal backfill
-- and a key rotation read. A binary from before this migration never reads
-- these tables, and member records (node_user_records) are unchanged: their
-- compare-and-set is code.
CREATE TABLE node_tenant_record_heads (
  tenant_id uuid PRIMARY KEY DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0));

CREATE TABLE node_tenant_records (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  kind text NOT NULL CHECK (octet_length(kind) BETWEEN 4 AND 64),
  record_id text NOT NULL CHECK (octet_length(record_id) BETWEEN 1 AND 128),
  revision bigint NOT NULL CHECK (revision > 0),
  payload bytea CHECK (payload IS NULL),
  payload_sealed bytea CHECK (payload_sealed IS NULL OR octet_length(payload_sealed) BETWEEN 2+49 AND 65536+49),
  deleted boolean NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by_account uuid NOT NULL,
  updated_by_device uuid NOT NULL,
  PRIMARY KEY (tenant_id, kind, record_id),
  CHECK (deleted = (payload_sealed IS NULL)));

CREATE UNIQUE INDEX node_tenant_records_revision ON node_tenant_records (tenant_id, revision);

-- Exact authenticated retries, per writing account: the request digest keeps
-- a reused operation ID from changing a record, and one member's IDs never
-- answer another's.
CREATE TABLE node_tenant_record_operations (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  operation_id text NOT NULL CHECK (octet_length(operation_id) BETWEEN 1 AND 128),
  request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  kind text NOT NULL,
  record_id text NOT NULL,
  result_revision bigint NOT NULL CHECK (result_revision > 0),
  result_deleted boolean NOT NULL,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (tenant_id, account_id, operation_id));

-- account_id determines tenant_id, as on every per-account table (0096).
CREATE STATISTICS node_tenant_record_operations_tenant_account (dependencies) ON tenant_id, account_id FROM node_tenant_record_operations;

ALTER TABLE node_tenant_record_heads ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_tenant_record_heads FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_tenant_record_heads
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());

ALTER TABLE node_tenant_records ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_tenant_records FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_tenant_records
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());

ALTER TABLE node_tenant_record_operations ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_tenant_record_operations FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_tenant_record_operations
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
