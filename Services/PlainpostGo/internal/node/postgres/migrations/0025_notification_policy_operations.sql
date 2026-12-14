-- Exact authenticated retries are retained separately from provider mutation
-- operations. The key is account-scoped and the request digest prevents a
-- reused idempotency key from changing policy semantics.
CREATE TABLE node_notification_policy_operations (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    device_id UUID NOT NULL,
    trust_epoch NUMERIC(20,0) NOT NULL CHECK (trust_epoch BETWEEN 1 AND 18446744073709551615),
    idempotency_key TEXT NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 256),
    request_digest BYTEA NOT NULL CHECK (octet_length(request_digest) = 32),
    logical_mailbox BYTEA CHECK (logical_mailbox IS NULL OR octet_length(logical_mailbox) = 32),
    clear_override BOOLEAN NOT NULL,
    requested_mode TEXT CHECK (requested_mode IS NULL OR requested_mode IN ('rich_preview','sender_subject','generic','off')),
    expected_version INTEGER NOT NULL CHECK (expected_version BETWEEN 1 AND 65535),
    result_mode TEXT NOT NULL CHECK (result_mode IN ('rich_preview','sender_subject','generic','off')),
    result_version INTEGER NOT NULL CHECK (result_version BETWEEN 1 AND 65535),
    result_scope_version INTEGER NOT NULL CHECK (result_scope_version BETWEEN 1 AND 65535),
    result_override BOOLEAN NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, idempotency_key)
);

ALTER TABLE node_notification_mailbox_policies
    ADD CONSTRAINT node_notification_policy_version_u16
    CHECK (policy_version BETWEEN 1 AND 65535);
