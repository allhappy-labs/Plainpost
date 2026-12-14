-- Snooze (snooze spec §4.1). message_refs records exactly which messages the Node moves into
-- the Snoozed folder, by Node message ID and RFC Message-ID: generic IMAP gives a moved message
-- a new Node ID, so a return finds it again by Message-ID. 'awaiting_folder' covers an
-- account's first snooze, while the Node creates and syncs the folder.
CREATE TABLE node_snoozes (
    account_id UUID NOT NULL,
    job_id TEXT NOT NULL CHECK (length(job_id) BETWEEN 1 AND 128),
    logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox) = 32),
    thread_id TEXT NOT NULL CHECK (length(thread_id) BETWEEN 1 AND 512),
    folder_path TEXT NOT NULL DEFAULT '' CHECK (length(folder_path) <= 512),
    snoozed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    wake_at TIMESTAMPTZ NOT NULL,
    message_refs JSONB NOT NULL CHECK (jsonb_typeof(message_refs) = 'array' AND jsonb_array_length(message_refs) BETWEEN 1 AND 500),
    subject TEXT NOT NULL DEFAULT '' CHECK (octet_length(subject) <= 998),
    sender TEXT NOT NULL DEFAULT '' CHECK (length(sender) <= 400),
    state TEXT NOT NULL CHECK (state IN ('awaiting_folder','active','returning','returned','cancelled','failed')),
    early_wake BOOLEAN NOT NULL DEFAULT false,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, job_id),
    FOREIGN KEY (account_id, logical_mailbox) REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE
);

CREATE INDEX node_snoozes_active_thread ON node_snoozes(account_id, thread_id) WHERE state = 'active';
CREATE INDEX node_snoozes_awaiting ON node_snoozes(updated_at) WHERE state = 'awaiting_folder';
CREATE INDEX node_snoozes_returned ON node_snoozes(account_id, updated_at) WHERE state IN ('returning','returned');
CREATE INDEX node_snoozes_failed ON node_snoozes(updated_at) WHERE state = 'failed';

-- The provider path of each mail account's Snoozed folder, found or created on first use.
CREATE TABLE node_snooze_folders (
    account_id UUID NOT NULL,
    logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox) = 32),
    folder_path TEXT NOT NULL CHECK (length(folder_path) BETWEEN 1 AND 512),
    PRIMARY KEY (account_id, logical_mailbox),
    FOREIGN KEY (account_id, logical_mailbox) REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE
);
