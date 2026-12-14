-- plainpost:expand
-- Conversation objects (conversation-objects-v1; the conversation-state design, §3.3 and
-- §5.2; issue #25): per-person and shared state on a conversation that is not provider truth
-- (read, pin, snooze, assignment, status, comment …). A record is filed under a scope, one of
-- the account's logical mailboxes, and is keyed by its object ID inside it. Every write takes
-- the next revision of its scope, so a device pulls "everything in this scope after revision N"
-- (the changes feed). The Node needs no knowledge of kinds: cardinality is in the ID, and an
-- unknown kind round-trips untouched.
--
-- The payload is sealed from the first write (payload_sealed); payload is never written and is
-- only the plaintext column the content-seal backfill and a key rotation read. owner is the
-- principal the object belongs to (a person, or the team), writer the person who stored the
-- revision; neither is a foreign key, so a record outlives its author's membership. actor is
-- the request's actor as the writer sent it (issue #24's placeholder, a JSON object of at most
-- 4096 bytes). Tombstones keep no payload and are kept: a device that was offline still sees
-- the delete. A logical mailbox's removal takes its objects with it.
--
-- Expand: a binary from before this migration never reads these tables.
CREATE TABLE node_conversation_object_heads (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  scope_id bytea NOT NULL CHECK (octet_length(scope_id) = 32),
  revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
  PRIMARY KEY (tenant_id, account_id, scope_id),
  FOREIGN KEY (tenant_id, account_id, scope_id) REFERENCES node_logical_mailboxes(tenant_id, account_id, id) ON DELETE CASCADE);

CREATE TABLE node_conversation_objects (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  scope_id bytea NOT NULL CHECK (octet_length(scope_id) = 32),
  object_id text NOT NULL CHECK (object_id ~ '^(s\.[0-9a-f]{40}|a\.[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})$'),
  conversation_key text NOT NULL CHECK (conversation_key ~ '^(cv1_|cv1s_|cvl_|gmt1_)[0-9a-f]{40}$'),
  keys text[] NOT NULL CHECK (cardinality(keys) BETWEEN 1 AND 32 AND keys[1] = conversation_key),
  object_kind text NOT NULL CHECK (object_kind ~ '^[a-z][a-z0-9_]{0,63}$'),
  owner text NOT NULL CHECK (octet_length(owner) BETWEEN 1 AND 64),
  visibility text NOT NULL CHECK (visibility IN ('owner', 'scope')),
  revision bigint NOT NULL CHECK (revision > 0),
  base_revision bigint NOT NULL CHECK (base_revision >= 0),
  payload bytea CHECK (payload IS NULL),
  payload_sealed bytea CHECK (payload_sealed IS NULL OR octet_length(payload_sealed) BETWEEN 1+54 AND 16384+54),
  actor bytea NOT NULL CHECK (octet_length(actor) BETWEEN 2 AND 4096),
  deleted boolean NOT NULL,
  created_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL CHECK (updated_at >= created_at),
  writer text NOT NULL CHECK (octet_length(writer) BETWEEN 1 AND 64),
  writer_device uuid,
  PRIMARY KEY (tenant_id, account_id, scope_id, object_id),
  FOREIGN KEY (tenant_id, account_id, scope_id) REFERENCES node_logical_mailboxes(tenant_id, account_id, id) ON DELETE CASCADE,
  CHECK (deleted = (payload_sealed IS NULL)));

-- The changes feed: one scope's records after a revision, in revision order.
CREATE UNIQUE INDEX node_conversation_objects_revision ON node_conversation_objects (tenant_id, account_id, scope_id, revision);
-- The single-valued check across anchors (design §2.3): a live single of one scope, kind and
-- owner whose keys meet a write's.
CREATE INDEX node_conversation_objects_keys ON node_conversation_objects USING gin (keys) WHERE NOT deleted;

-- Exact authenticated retries, per writing person: the request digest keeps a reused operation
-- ID from changing a record, and one person's IDs never answer another's. A conflict or a
-- refusal writes nothing here, so its operation ID stays free.
CREATE TABLE node_conversation_object_operations (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  writer text NOT NULL CHECK (octet_length(writer) BETWEEN 1 AND 64),
  operation_id text NOT NULL CHECK (octet_length(operation_id) BETWEEN 1 AND 128),
  request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  scope_id bytea NOT NULL CHECK (octet_length(scope_id) = 32),
  object_id text NOT NULL,
  result_revision bigint NOT NULL CHECK (result_revision > 0),
  result_created_at timestamptz NOT NULL,
  result_updated_at timestamptz NOT NULL,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (tenant_id, account_id, writer, operation_id),
  FOREIGN KEY (tenant_id, account_id) REFERENCES node_accounts(tenant_id, id) ON DELETE CASCADE);

-- account_id determines tenant_id, as on every per-account table (0096).
CREATE STATISTICS node_conversation_object_heads_tenant_account (dependencies) ON tenant_id, account_id FROM node_conversation_object_heads;
CREATE STATISTICS node_conversation_objects_tenant_account (dependencies) ON tenant_id, account_id FROM node_conversation_objects;
CREATE STATISTICS node_conversation_object_operations_tenant_account (dependencies) ON tenant_id, account_id FROM node_conversation_object_operations;

ALTER TABLE node_conversation_object_heads ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_conversation_object_heads FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_conversation_object_heads
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());

ALTER TABLE node_conversation_objects ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_conversation_objects FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_conversation_objects
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());

ALTER TABLE node_conversation_object_operations ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_conversation_object_operations FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_conversation_object_operations
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
