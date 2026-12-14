-- Durable opaque envelopes are prepared before relay I/O. This schema carries
-- no message/provider fields: local account identity is only the Node queue
-- partition and never crosses the relay seam.
CREATE TABLE node_notification_publications (
    account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
    revision BIGINT NOT NULL CHECK (revision > 0),
    recipient_set_digest BYTEA NOT NULL CHECK (octet_length(recipient_set_digest) = 32),
	trust_epoch BIGINT NOT NULL CHECK (trust_epoch > 0),
	trust_revision BIGINT NOT NULL CHECK (trust_revision > 0),
	trust_head BYTEA NOT NULL CHECK (octet_length(trust_head) = 32),
    terminal BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, revision),
    UNIQUE (account_id, revision, trust_epoch, trust_revision, trust_head)
);

-- Frozen agreement evidence is independent of claimable envelope rows: a
-- stable replay may suppress an old recipient's new envelope, but must never
-- erase its authenticated membership in this publication's trust snapshot.
CREATE TABLE node_notification_publication_recipients (
    account_id UUID NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    recipient_device_id UUID NOT NULL,
    routing_handle BYTEA NOT NULL CHECK (octet_length(routing_handle) = 32),
    agreement_public_key BYTEA NOT NULL CHECK (octet_length(agreement_public_key) = 65),
    PRIMARY KEY (account_id, revision, recipient_device_id),
    UNIQUE (account_id, revision, recipient_device_id, routing_handle, agreement_public_key),
    FOREIGN KEY (account_id, revision) REFERENCES node_notification_publications(account_id, revision) ON DELETE CASCADE
);

CREATE TABLE node_notification_envelopes (
    account_id UUID NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    envelope_digest BYTEA NOT NULL CHECK (octet_length(envelope_digest) = 32),
	-- Stable across projection revisions: one message/recipient/policy replay.
    replay_id BYTEA NOT NULL CHECK (octet_length(replay_id) = 32),
    recipient_device_id UUID NOT NULL,
    routing_handle BYTEA NOT NULL CHECK (octet_length(routing_handle) = 32),
    agreement_public_key BYTEA NOT NULL CHECK (octet_length(agreement_public_key) = 65),
    node_id UUID NOT NULL,
    trust_epoch BIGINT NOT NULL CHECK (trust_epoch > 0),
    trust_revision BIGINT NOT NULL CHECK (trust_revision > 0),
    trust_head BYTEA NOT NULL CHECK (octet_length(trust_head) = 32),
    collapse_digest BYTEA NOT NULL CHECK (octet_length(collapse_digest) = 32),
    expires_at TIMESTAMPTZ NOT NULL,
    envelope BYTEA NOT NULL CHECK (octet_length(envelope) BETWEEN 1 AND 4096),
    attempts SMALLINT NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 24),
    available_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    lease_generation BYTEA CHECK (lease_generation IS NULL OR octet_length(lease_generation) = 16),
    lease_until TIMESTAMPTZ,
    outcome TEXT CHECK (outcome IS NULL OR outcome IN ('accepted', 'idempotent', 'retryable', 'expired', 'revoked', 'malformed', 'rejected')),
    completed_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, revision, envelope_digest),
	UNIQUE (account_id, replay_id),
    FOREIGN KEY (account_id, revision) REFERENCES node_notification_publications(account_id, revision) ON DELETE CASCADE,
    FOREIGN KEY (account_id, revision, recipient_device_id, routing_handle, agreement_public_key)
        REFERENCES node_notification_publication_recipients(account_id, revision, recipient_device_id, routing_handle, agreement_public_key),
    FOREIGN KEY (account_id, revision, trust_epoch, trust_revision, trust_head)
        REFERENCES node_notification_publications(account_id, revision, trust_epoch, trust_revision, trust_head),
    CHECK ((outcome IS NULL OR outcome = 'retryable') = (completed_at IS NULL)),
    CHECK ((lease_generation IS NULL) = (lease_until IS NULL))
);

CREATE INDEX node_notification_envelopes_due_idx
    ON node_notification_envelopes(account_id, revision, available_at)
    WHERE outcome IS NULL OR outcome = 'retryable';
