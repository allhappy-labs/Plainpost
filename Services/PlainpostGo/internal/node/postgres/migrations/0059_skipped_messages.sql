-- A provider message the sync cannot keep, even as a minimal message, is
-- skipped so its mailbox keeps syncing. This table is the durable record that
-- it exists and why it is absent. A later sweep that keeps or removes the
-- message deletes its row; an epoch change drops the rows with their mailbox.
CREATE TABLE node_skipped_messages (
  account_id UUID NOT NULL,
  logical_mailbox BYTEA NOT NULL,
  provider_mailbox_id TEXT NOT NULL,
  epoch NUMERIC(20,0) NOT NULL,
  raw_id TEXT NOT NULL CHECK (octet_length(raw_id) BETWEEN 1 AND 512),
  error_tag TEXT NOT NULL CHECK (error_tag IN ('invalid','unsupported','authentication','permission','not_found','conflict','rate_limited','unavailable','protocol','tls','resource_limit','closed')),
  first_seen_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  last_seen_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (account_id, logical_mailbox, provider_mailbox_id, epoch, raw_id),
  FOREIGN KEY (account_id, logical_mailbox, provider_mailbox_id, epoch)
    REFERENCES node_provider_mailboxes(account_id, logical_mailbox, provider_mailbox_id, epoch) ON DELETE CASCADE
);
