-- Notification presentation policy and the per-mailbox committed producer
-- watermark are Node-local. They contain no message content or credentials.
CREATE TABLE node_notification_policy_defaults (
    account_id UUID PRIMARY KEY REFERENCES node_accounts(id) ON DELETE CASCADE,
    mode TEXT NOT NULL DEFAULT 'rich_preview'
        CHECK (mode IN ('rich_preview','sender_subject','generic','off')),
    policy_version INTEGER NOT NULL DEFAULT 1 CHECK (policy_version BETWEEN 1 AND 65535),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE node_notification_mailbox_policies (
    account_id UUID NOT NULL,
    logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox) = 32),
    mode TEXT NOT NULL CHECK (mode IN ('rich_preview','sender_subject','generic','off')),
    policy_version INTEGER NOT NULL CHECK (policy_version BETWEEN 1 AND 65535),
    cleared BOOLEAN NOT NULL DEFAULT false,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, logical_mailbox),
    FOREIGN KEY (account_id, logical_mailbox)
        REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE
);

CREATE TABLE node_mail_notification_watermarks (
    account_id UUID NOT NULL,
    logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox) = 32),
    revision NUMERIC(20,0) NOT NULL DEFAULT 0
        CHECK (revision BETWEEN 0 AND 18446744073709551615),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, logical_mailbox),
    FOREIGN KEY (account_id, logical_mailbox)
        REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE
);
