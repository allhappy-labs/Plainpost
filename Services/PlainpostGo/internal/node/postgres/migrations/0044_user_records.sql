-- Node user records: account-level records (mail rules, templates) synced
-- across the account's devices through the Sync Node. Last arrival wins per
-- (kind, record_id); every write takes the next account revision so a device
-- pulls "everything after revision N". Payload bytes are stored exactly as a
-- client sent them, so kinds this Node does not understand round-trip untouched.
CREATE TABLE node_user_record_heads (
    account_id UUID PRIMARY KEY REFERENCES node_accounts(id) ON DELETE CASCADE,
    revision BIGINT NOT NULL DEFAULT 0 CHECK (revision >= 0)
);

CREATE TABLE node_user_records (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (octet_length(kind) BETWEEN 4 AND 64),
    record_id TEXT NOT NULL CHECK (octet_length(record_id) BETWEEN 1 AND 128),
    revision BIGINT NOT NULL CHECK (revision > 0),
    payload BYTEA CHECK (payload IS NULL OR octet_length(payload) BETWEEN 2 AND 65536),
    deleted BOOLEAN NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    updated_by_device UUID NOT NULL,
    PRIMARY KEY (account_id, kind, record_id),
    CHECK (deleted = (payload IS NULL))
);

CREATE UNIQUE INDEX node_user_records_account_revision ON node_user_records(account_id, revision);

-- Exact authenticated retries. The request digest keeps a reused operation ID
-- from changing a record.
CREATE TABLE node_user_record_operations (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    operation_id TEXT NOT NULL CHECK (octet_length(operation_id) BETWEEN 1 AND 128),
    request_digest BYTEA NOT NULL CHECK (octet_length(request_digest) = 32),
    kind TEXT NOT NULL,
    record_id TEXT NOT NULL,
    result_revision BIGINT NOT NULL CHECK (result_revision > 0),
    result_deleted BOOLEAN NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, operation_id)
);
