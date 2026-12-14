-- Current notification authority is populated only from a verified pairing
-- record. Historical publication recipients remain immutable replay evidence
-- and are intentionally not queried by RecipientAuthority.
CREATE TABLE node_notification_recipients (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    recipient_device_id UUID NOT NULL,
    trust_epoch BIGINT NOT NULL CHECK (trust_epoch > 0),
    trust_revision BIGINT NOT NULL CHECK (trust_revision > 0),
    trust_head BYTEA NOT NULL CHECK (octet_length(trust_head) = 32),
    routing_handle BYTEA NOT NULL CHECK (octet_length(routing_handle) = 32),
    agreement_public_key BYTEA NOT NULL CHECK (octet_length(agreement_public_key) = 65),
    active BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, recipient_device_id)
);

CREATE UNIQUE INDEX node_notification_recipients_active_route_idx
    ON node_notification_recipients(account_id, routing_handle)
    WHERE active;

CREATE INDEX node_notification_recipients_current_idx
    ON node_notification_recipients(account_id, trust_epoch, trust_revision)
    WHERE active;
