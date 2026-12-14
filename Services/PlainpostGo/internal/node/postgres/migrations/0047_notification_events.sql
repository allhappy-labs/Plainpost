-- Typed (non-mail) notifications (sync-node-platform §4.5). A feature writes
-- the event in its own transaction; a drain seals and relays it through the
-- existing envelope outbox under revision 2^62 + sequence, a key space no
-- projection revision reaches.
CREATE TABLE node_notification_event_heads (
    account_id UUID PRIMARY KEY REFERENCES node_accounts(id) ON DELETE CASCADE,
    sequence BIGINT NOT NULL DEFAULT 0 CHECK (sequence >= 0 AND sequence < 4611686018427387904)
);

CREATE TABLE node_notification_events (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    event_id TEXT NOT NULL CHECK (octet_length(event_id) BETWEEN 1 AND 200),
    sequence BIGINT NOT NULL CHECK (sequence > 0),
    logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox) = 32),
    kind TEXT NOT NULL CHECK (kind IN ('follow_up_due','snooze_returned','scheduled_send_sent','scheduled_send_failed','scheduled_send_late')),
    thread_id TEXT NOT NULL CHECK (octet_length(thread_id) BETWEEN 1 AND 512),
    message_id TEXT NOT NULL CHECK (octet_length(message_id) BETWEEN 1 AND 512),
    sender TEXT NOT NULL CHECK (octet_length(sender) BETWEEN 1 AND 160),
    subject TEXT NOT NULL CHECK (octet_length(subject) BETWEEN 1 AND 200),
    preview TEXT NOT NULL DEFAULT '' CHECK (octet_length(preview) <= 240),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    published_at TIMESTAMPTZ,
    outcome TEXT CHECK (outcome IS NULL OR outcome IN ('published','skipped')),
    PRIMARY KEY (account_id, event_id),
    UNIQUE (account_id, sequence),
    FOREIGN KEY (account_id, logical_mailbox) REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE,
    CHECK ((published_at IS NULL) = (outcome IS NULL))
);

CREATE INDEX node_notification_events_pending ON node_notification_events(account_id, sequence) WHERE published_at IS NULL;
