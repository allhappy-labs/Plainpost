-- plainpost:expand
-- A departed member's data (crypto-ops hygiene design §2.6, owner decision O5 A; issue #41):
-- when a trust head drops a person's last record, the head's transaction deletes that person's
-- owner-only conversation objects and tombstones the member records they wrote, and keeps
-- scope-visible objects they authored (shown as a former member's).
--
-- updated_by_person is the person (trust v2 person ID, a lowercase UUID) whose device wrote a
-- member record's revision; NULL for a Node-authored revision and for a revision written before
-- this migration. It names the records a departure takes.
--
-- node_departed_persons lists the persons of the account who have no record in the trust head.
-- A conversation-object or member-record write by a listed person is refused inside its own
-- transaction, so a request that was admitted against the older head and commits after the
-- departure cannot leave new private data behind (both run SERIALIZABLE, so one of the two is
-- retried and sees the other). A head that lists the person again removes the row.
--
-- Expand: an older binary never reads the table and writes NULL in the column.
ALTER TABLE node_user_records ADD COLUMN updated_by_person text
  CHECK (updated_by_person IS NULL OR octet_length(updated_by_person) BETWEEN 1 AND 64);

CREATE INDEX node_user_records_person ON node_user_records (tenant_id, account_id, updated_by_person)
  WHERE updated_by_person IS NOT NULL AND NOT deleted;

-- A departure's owner-only objects, without a scan of the account's objects.
CREATE INDEX node_conversation_objects_owner ON node_conversation_objects (tenant_id, account_id, owner)
  WHERE visibility = 'owner';

CREATE TABLE node_departed_persons (
  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,
  account_id uuid NOT NULL,
  person text NOT NULL CHECK (octet_length(person) BETWEEN 1 AND 64),
  departed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (tenant_id, account_id, person),
  FOREIGN KEY (tenant_id, account_id) REFERENCES node_accounts(tenant_id, id) ON DELETE CASCADE);

CREATE STATISTICS node_departed_persons_tenant_account (dependencies) ON tenant_id, account_id FROM node_departed_persons;

ALTER TABLE node_departed_persons ENABLE ROW LEVEL SECURITY;
ALTER TABLE node_departed_persons FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON node_departed_persons
  USING (tenant_id = plainpost_current_tenant())
  WITH CHECK (tenant_id = plainpost_current_tenant());
