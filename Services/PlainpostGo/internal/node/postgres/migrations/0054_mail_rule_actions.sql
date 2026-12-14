-- Mail rules run by the Node (rules plan 2). Each row is one rule decision for
-- one message: an action, the rules that asked for it, and its provider work,
-- which the rules worker drains through the mailbox session lane. A row is
-- also the "a rule already acted on this message" marker: the ingest hook
-- never decides again for a message that has one, by message ID or, within
-- the logical mailbox, by its Message-ID header (a generic IMAP message moved
-- back to the Inbox comes back under a new message ID).
CREATE TABLE node_rule_message_actions (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox) = 32),
    message_id TEXT NOT NULL CHECK (octet_length(message_id) BETWEEN 1 AND 512),
    rfc_message_id TEXT CHECK (rfc_message_id IS NULL OR octet_length(rfc_message_id) BETWEEN 5 AND 998),
    action TEXT NOT NULL CHECK (action IN ('moveToJunk','skipInbox','markAsRead','suppressNotification')),
    rule_ids JSONB NOT NULL CHECK (jsonb_typeof(rule_ids) = 'array'),
    run_id TEXT CHECK (run_id IS NULL OR octet_length(run_id) BETWEEN 1 AND 512),
    state TEXT NOT NULL CHECK (state IN ('pending','running','done','failed','skipped')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    -- set when the action first waits for an unavailable mailbox lane (or an
    -- unsynced mailbox); cleared once the provider was actually tried
    deferred_since TIMESTAMPTZ,
    available_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    lease_owner TEXT CHECK (lease_owner IS NULL OR octet_length(lease_owner) BETWEEN 1 AND 200),
    lease_until TIMESTAMPTZ,
    last_error TEXT CHECK (last_error IS NULL OR octet_length(last_error) <= 512),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, logical_mailbox, message_id, action),
    FOREIGN KEY (account_id, logical_mailbox) REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE,
    CHECK ((lease_owner IS NULL) = (lease_until IS NULL)),
    CHECK ((state = 'running') = (lease_owner IS NOT NULL))
);

CREATE INDEX node_rule_message_actions_due ON node_rule_message_actions(account_id, available_at) WHERE state IN ('pending','running');
CREATE INDEX node_rule_message_actions_rfc ON node_rule_message_actions(account_id, logical_mailbox, rfc_message_id) WHERE rfc_message_id IS NOT NULL;

-- One row per existing-mail run (a device's "also move existing messages").
CREATE TABLE node_rule_runs (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    run_id TEXT NOT NULL CHECK (octet_length(run_id) BETWEEN 1 AND 512),
    rule_id TEXT NOT NULL CHECK (octet_length(rule_id) BETWEEN 1 AND 512),
    matched INTEGER NOT NULL CHECK (matched >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, run_id)
);
