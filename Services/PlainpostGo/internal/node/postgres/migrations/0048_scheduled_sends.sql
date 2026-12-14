-- Send Later's own journal (scheduled-mail spec §4.2). A row is written in the transaction
-- that moves its draft to send_pending, before the SMTP submit, and settled with the outcome.
-- A 'sending' row seen by a later attempt means the earlier one stopped mid-submit: the
-- message is never resent and is reported as possibly sent.
CREATE TABLE node_scheduled_sends (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    job_id TEXT NOT NULL CHECK (length(job_id) BETWEEN 1 AND 128),
    draft_id TEXT NOT NULL CHECK (length(draft_id) BETWEEN 1 AND 512),
    sending_revision NUMERIC(20,0) NOT NULL CHECK (sending_revision > 0),
    state TEXT NOT NULL CHECK (state IN ('sending','sent','uncertain','failed')),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, job_id)
);
