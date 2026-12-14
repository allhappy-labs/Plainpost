CREATE TABLE node_cleanup_checkpoint (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    version SMALLINT NOT NULL CHECK (version = 1),
    target_handle BYTEA NOT NULL CHECK (octet_length(target_handle) = 32),
    deletion_generation BIGINT NOT NULL CHECK (deletion_generation > 0),
    phase TEXT NOT NULL CHECK (phase IN ('prepared', 'stopped', 'purged', 'acknowledged')),
    result_digest BYTEA NOT NULL CHECK (octet_length(result_digest) = 32),
    authentication_tag BYTEA NOT NULL CHECK (octet_length(authentication_tag) = 32),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    CHECK (
        (phase IN ('prepared', 'stopped') AND result_digest = decode(repeat('00', 32), 'hex')) OR
        (phase IN ('purged', 'acknowledged') AND result_digest <> decode(repeat('00', 32), 'hex'))
    )
);
