-- Client attachment IDs are durable opaque capabilities. Their exact tuple is
-- private to the Node: the client receives only a 32-byte random raw-base64url
-- handle, resolved under the authenticated account.
CREATE TABLE node_client_attachment_capabilities (
  account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
  logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox)=32),
  message_id TEXT NOT NULL CHECK (octet_length(message_id) BETWEEN 1 AND 512),
  part_id TEXT NOT NULL CHECK (octet_length(part_id) BETWEEN 1 AND 512),
  handle TEXT NOT NULL CHECK (
    octet_length(handle)=43 AND handle ~ '^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$'
  ),
  declared_size BIGINT NOT NULL CHECK (declared_size BETWEEN 0 AND 52428800),
  declared_digest BYTEA CHECK (declared_digest IS NULL OR octet_length(declared_digest)=32),
  metadata_digest BYTEA NOT NULL CHECK (octet_length(metadata_digest)=32),
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(account_id,logical_mailbox,message_id,part_id),
  UNIQUE(handle),
  FOREIGN KEY(account_id,logical_mailbox)
    REFERENCES node_logical_mailboxes(account_id,id) ON DELETE CASCADE,
  FOREIGN KEY(account_id,message_id,part_id)
    REFERENCES node_attachments(account_id,message_id,part_id) ON DELETE CASCADE
);
