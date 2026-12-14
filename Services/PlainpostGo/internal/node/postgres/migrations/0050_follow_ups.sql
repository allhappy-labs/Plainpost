-- Follow-up reminders (scheduled-mail spec §4.3). A row is created with its follow_up job
-- and satisfied by the ingest hook when a reply arrives. rfc_message_id is the sent
-- message's Message-ID (<draftID@plainpost.local>); thread_id and sent_message_id are
-- learned when the Sent copy is ingested. job_id names the job currently standing for the
-- follow-up: the reminder itself, or, once due, the parked job the Follow-ups mailbox lists.
CREATE TABLE node_follow_ups (
    account_id UUID NOT NULL,
    follow_up_id TEXT NOT NULL CHECK (length(follow_up_id) BETWEEN 1 AND 64),
    logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox) = 32),
    draft_id TEXT NOT NULL CHECK (length(draft_id) BETWEEN 1 AND 512),
    rfc_message_id TEXT NOT NULL CHECK (octet_length(rfc_message_id) BETWEEN 5 AND 998),
    thread_id TEXT CHECK (thread_id IS NULL OR length(thread_id) BETWEEN 1 AND 512),
    sent_message_id TEXT CHECK (sent_message_id IS NULL OR length(sent_message_id) BETWEEN 1 AND 512),
    from_address TEXT NOT NULL DEFAULT '' CHECK (length(from_address) <= 320),
    recipient TEXT NOT NULL DEFAULT '' CHECK (length(recipient) <= 400),
    subject TEXT NOT NULL DEFAULT '' CHECK (octet_length(subject) <= 998),
    sent_at TIMESTAMPTZ,
    due_at TIMESTAMPTZ NOT NULL,
    alerts BOOLEAN NOT NULL DEFAULT true,
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','satisfied','due','dismissed')),
    job_id TEXT NOT NULL CHECK (length(job_id) BETWEEN 1 AND 128),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, follow_up_id),
    FOREIGN KEY (account_id, logical_mailbox)
        REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE
);

CREATE INDEX node_follow_ups_open_rfc ON node_follow_ups(account_id, rfc_message_id) WHERE state IN ('pending','due');
CREATE INDEX node_follow_ups_open_thread ON node_follow_ups(account_id, thread_id) WHERE state IN ('pending','due') AND thread_id IS NOT NULL;
CREATE INDEX node_follow_ups_draft ON node_follow_ups(account_id, draft_id);
