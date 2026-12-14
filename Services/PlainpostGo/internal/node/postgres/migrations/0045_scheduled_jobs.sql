-- Node scheduler (sync-node-platform §4.4). Jobs are created and changed only
-- by client-signed operations; due_at is an absolute UTC instant chosen on the
-- device, and the Node's clock decides when it runs.
CREATE TABLE node_scheduled_jobs (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    id TEXT NOT NULL CHECK (id ~ '^[A-Za-z0-9._-]{1,128}$'),
    logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox) = 32),
    kind TEXT NOT NULL CHECK (kind ~ '^[a-z][a-z0-9_]{0,63}$'),
    due_at TIMESTAMPTZ NOT NULL,
    payload BYTEA NOT NULL CHECK (octet_length(payload) BETWEEN 2 AND 16384),
    state TEXT NOT NULL DEFAULT 'scheduled' CHECK (state IN ('scheduled','running','done','failed','cancelled')),
    lease_owner TEXT,
    lease_until TIMESTAMPTZ,
    attempts SMALLINT NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 6),
    next_attempt_at TIMESTAMPTZ,
    last_error TEXT CHECK (last_error IS NULL OR octet_length(last_error) <= 512),
    executed_at TIMESTAMPTZ,
    late_by_seconds BIGINT CHECK (late_by_seconds IS NULL OR late_by_seconds >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, id),
    FOREIGN KEY (account_id, logical_mailbox) REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE,
    CHECK ((lease_owner IS NULL) = (lease_until IS NULL)),
    CHECK ((state = 'running') = (lease_owner IS NOT NULL))
);

CREATE INDEX node_scheduled_jobs_work ON node_scheduled_jobs(due_at, id) WHERE state IN ('scheduled','running');
CREATE INDEX node_scheduled_jobs_listing ON node_scheduled_jobs(account_id, logical_mailbox, kind, due_at);

CREATE TABLE node_scheduled_job_operations (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    idempotency_key TEXT NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    request_digest BYTEA NOT NULL CHECK (octet_length(request_digest) = 32),
    device_id UUID NOT NULL,
    job_id TEXT NOT NULL,
    result_state TEXT NOT NULL CHECK (result_state IN ('applied','rejected')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, idempotency_key)
);
