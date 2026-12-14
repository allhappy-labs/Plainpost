-- Ingest hooks (sync-node-platform; rules, follow-ups, snooze). A hook may
-- suppress a message's new-mail push; the notification content source reads
-- this table. Node-originated provider actions queue here and run on the
-- mailbox session lane.
CREATE TABLE node_ingest_notification_suppressions (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    message_id TEXT NOT NULL CHECK (octet_length(message_id) BETWEEN 1 AND 512),
    hook TEXT NOT NULL CHECK (octet_length(hook) BETWEEN 1 AND 64),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, message_id)
);

CREATE TABLE node_ingest_actions (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    id UUID NOT NULL,
    logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox) = 32),
    message_id TEXT NOT NULL CHECK (octet_length(message_id) BETWEEN 1 AND 512),
    kind TEXT NOT NULL CHECK (kind IN ('move','set_seen')),
    destination_path TEXT CHECK (destination_path IS NULL OR octet_length(destination_path) BETWEEN 1 AND 512),
    destination_role TEXT CHECK (destination_role IS NULL OR destination_role IN ('inbox','junk','trash','archive','all')),
    seen BOOLEAN,
    source TEXT NOT NULL CHECK (octet_length(source) BETWEEN 1 AND 64),
    source_ref TEXT NOT NULL DEFAULT '' CHECK (octet_length(source_ref) <= 256),
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','running','done','failed')),
    attempts SMALLINT NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 6),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    lease_owner TEXT,
    lease_until TIMESTAMPTZ,
    last_error TEXT CHECK (last_error IS NULL OR octet_length(last_error) <= 512),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    completed_at TIMESTAMPTZ,
    PRIMARY KEY (account_id, id),
    FOREIGN KEY (account_id, logical_mailbox) REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE,
    CHECK ((kind = 'move') = (destination_path IS NOT NULL OR destination_role IS NOT NULL)),
    CHECK (destination_path IS NULL OR destination_role IS NULL),
    CHECK ((kind = 'set_seen') = (seen IS NOT NULL)),
    CHECK ((lease_owner IS NULL) = (lease_until IS NULL))
);

CREATE INDEX node_ingest_actions_work ON node_ingest_actions(next_attempt_at, created_at) WHERE state IN ('pending','running');
CREATE INDEX node_ingest_actions_source ON node_ingest_actions(account_id, source, source_ref);
