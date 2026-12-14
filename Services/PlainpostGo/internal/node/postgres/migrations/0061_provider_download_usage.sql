-- How many bytes each mail account has downloaded over IMAP, by hour. Gmail
-- limits an account to about 2,500 MB of IMAP downloads a day and then locks
-- every client out of it until the day is over; the Node keeps a rolling
-- 24-hour sum to pause a first sync well before that. Hours older than two
-- days are pruned as new ones are written.
CREATE TABLE node_provider_download_usage (
  account_id UUID NOT NULL,
  logical_mailbox BYTEA NOT NULL,
  hour_start TIMESTAMPTZ NOT NULL,
  bytes BIGINT NOT NULL CHECK (bytes >= 0),
  PRIMARY KEY (account_id, logical_mailbox, hour_start),
  FOREIGN KEY (account_id, logical_mailbox) REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE
);
