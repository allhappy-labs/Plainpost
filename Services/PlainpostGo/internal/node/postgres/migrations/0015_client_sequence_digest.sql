-- The Task 5 cursor is frozen. A cursor written before this migration has no
-- canonical transcript identity, so its zero digest cannot authenticate a
-- normal retry; the next exact sequence replaces it.
ALTER TABLE node_client_sequences
  ADD COLUMN last_request_digest BYTEA NOT NULL DEFAULT decode(repeat('00', 32), 'hex'),
  ADD CONSTRAINT node_client_sequences_last_request_digest_length
    CHECK (octet_length(last_request_digest) = 32);
