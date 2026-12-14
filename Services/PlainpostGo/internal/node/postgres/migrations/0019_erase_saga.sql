CREATE TABLE node_erase_journal (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    version SMALLINT NOT NULL CHECK (version = 1),
    target_handle BYTEA NOT NULL CHECK (octet_length(target_handle) = 32),
    deletion_generation BIGINT NOT NULL CHECK (deletion_generation > 0),
    phase TEXT NOT NULL CHECK (phase IN (
        'prepared', 'writers_stopped', 'attachments_purged', 'database_purged',
        'secrets_purged', 'backups_purged', 'receipt_written', 'acknowledged'
    )),
    repository_digest BYTEA NOT NULL CHECK (octet_length(repository_digest) = 32),
    result_digest BYTEA NOT NULL CHECK (octet_length(result_digest) = 32),
    outer_result_digest BYTEA NOT NULL CHECK (octet_length(outer_result_digest) = 32),
    operator_action_required BOOLEAN NOT NULL DEFAULT FALSE,
    authentication_tag BYTEA NOT NULL CHECK (octet_length(authentication_tag) = 32),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    CHECK (
        (phase IN ('prepared', 'writers_stopped', 'attachments_purged') AND
            repository_digest = decode(repeat('00', 32), 'hex') AND
            result_digest = decode(repeat('00', 32), 'hex') AND
            outer_result_digest = decode(repeat('00', 32), 'hex') AND
            NOT operator_action_required)
        OR
        (phase IN ('database_purged', 'secrets_purged') AND
            repository_digest <> decode(repeat('00', 32), 'hex') AND
            result_digest = decode(repeat('00', 32), 'hex') AND
            outer_result_digest = decode(repeat('00', 32), 'hex') AND
            NOT operator_action_required)
        OR
        (phase IN ('backups_purged', 'receipt_written') AND
            repository_digest <> decode(repeat('00', 32), 'hex') AND
            result_digest <> decode(repeat('00', 32), 'hex') AND
            outer_result_digest = decode(repeat('00', 32), 'hex'))
        OR
        (phase = 'acknowledged' AND
            repository_digest <> decode(repeat('00', 32), 'hex') AND
            result_digest <> decode(repeat('00', 32), 'hex') AND
            outer_result_digest <> decode(repeat('00', 32), 'hex'))
    )
);
