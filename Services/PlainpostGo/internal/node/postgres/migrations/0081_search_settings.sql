-- Search index settings (P0-6, spec §5.6, §7.1, §7.3). Each mail account
-- (logical mailbox) keeps a server-side body search index, or indexes only
-- sender, recipients and subject. node_search_settings is the Node account's
-- choice (no row: the cell's PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT),
-- node_search_mailbox_overrides a mail account's own choice (no row:
-- inherit), and node_search_rebuilds the queue of mail accounts whose rows
-- must be rewritten to target (1 headers only, 2 full), resuming after
-- after_message. node_messages.search_scope records what a row's
-- search_document holds (1 headers only, 2 full); every row written before
-- this migration holds the full document, so the constant default 2 is
-- correct and rewrites nothing. node_search_applied records, per mail
-- account, the scope every one of its rows is known to hold; a projection
-- commit that writes another scope deletes it and a finished rebuild sets it,
-- so a reconcile compares it with the effective setting instead of reading
-- the mail account's rows (no row: unknown, read once).
--
-- Not expand: a binary that predates this migration writes full documents
-- whatever the setting, so it must refuse the schema.
--
-- Turning an index off rewrites the rows headers-only; the old body terms
-- remain in dead tuples, WAL and backups until VACUUM and the backup
-- retention age them out, and in the planner statistics of search_document
-- (pg_statistic) until the next ANALYZE.

CREATE TABLE node_search_settings (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  body_index boolean NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (tenant_id, account_id),
  FOREIGN KEY (tenant_id, account_id) REFERENCES node_accounts(tenant_id, id) ON DELETE CASCADE);

CREATE TABLE node_search_mailbox_overrides (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  logical_mailbox bytea NOT NULL CHECK (octet_length(logical_mailbox) = 32),
  body_index boolean NOT NULL,
  PRIMARY KEY (tenant_id, account_id, logical_mailbox),
  FOREIGN KEY (tenant_id, account_id, logical_mailbox) REFERENCES node_logical_mailboxes(tenant_id, account_id, id) ON DELETE CASCADE);

CREATE TABLE node_search_rebuilds (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  logical_mailbox bytea NOT NULL CHECK (octet_length(logical_mailbox) = 32),
  target smallint NOT NULL CHECK (target IN (1, 2)),
  after_message text NOT NULL DEFAULT '',
  PRIMARY KEY (tenant_id, account_id, logical_mailbox),
  FOREIGN KEY (tenant_id, account_id, logical_mailbox) REFERENCES node_logical_mailboxes(tenant_id, account_id, id) ON DELETE CASCADE);

CREATE TABLE node_search_applied (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  logical_mailbox bytea NOT NULL CHECK (octet_length(logical_mailbox) = 32),
  scope smallint NOT NULL CHECK (scope IN (1, 2)),
  PRIMARY KEY (tenant_id, account_id, logical_mailbox),
  FOREIGN KEY (tenant_id, account_id, logical_mailbox) REFERENCES node_logical_mailboxes(tenant_id, account_id, id) ON DELETE CASCADE);

-- A constant default: no table rewrite. The check is added NOT VALID, then
-- validated, to keep the ACCESS EXCLUSIVE window short.
ALTER TABLE node_messages ADD COLUMN search_scope smallint NOT NULL DEFAULT 2;
ALTER TABLE node_messages ADD CONSTRAINT node_messages_search_scope CHECK (search_scope IN (1, 2)) NOT VALID;
ALTER TABLE node_messages VALIDATE CONSTRAINT node_messages_search_scope;

ALTER TABLE node_search_settings ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_search_settings FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_search_settings
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());

ALTER TABLE node_search_mailbox_overrides ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_search_mailbox_overrides FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_search_mailbox_overrides
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());

ALTER TABLE node_search_rebuilds ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_search_rebuilds FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_search_rebuilds
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());

ALTER TABLE node_search_applied ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_search_applied FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_search_applied
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
