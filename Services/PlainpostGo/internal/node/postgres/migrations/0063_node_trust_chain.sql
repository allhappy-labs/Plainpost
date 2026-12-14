-- The Node's own copy of the account's device-signed trust chain. Requests
-- are authorized against node_trust_head, so the Node keeps serving while
-- Plainpost Central is unreachable.
--
-- node_trust_commits holds one contiguous run of the public chain, ending at
-- the head. commit_wire is the canonical signed commit; entry_wire is the
-- account.trust-history-entry.v1 with its evidence, when the Node has it (a
-- commit seeded from the Central-era current-authority state has none until
-- the chain is imported). Rows are only written together with the head.
CREATE TABLE node_trust_commits (
  account_id UUID NOT NULL,
  epoch BIGINT NOT NULL CHECK (epoch > 0),
  revision BIGINT NOT NULL CHECK (revision > 0),
  commit_digest BYTEA NOT NULL CHECK (octet_length(commit_digest) = 32),
  previous_commit_digest BYTEA CHECK (previous_commit_digest IS NULL OR octet_length(previous_commit_digest) = 32),
  commit_wire BYTEA NOT NULL CHECK (octet_length(commit_wire) BETWEEN 1 AND 262144),
  entry_wire BYTEA CHECK (entry_wire IS NULL OR octet_length(entry_wire) BETWEEN 1 AND 262144),
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (account_id, epoch, revision),
  UNIQUE (account_id, commit_digest)
);

-- The trusted head, encrypted and bound to the account and Node like
-- node_current_authority_state, written only by compare-and-swap on
-- state_revision. Older binaries ignore both tables and keep using
-- node_current_authority_state, which this migration leaves untouched.
CREATE TABLE node_trust_head (
  singleton BOOLEAN PRIMARY KEY DEFAULT true CHECK (singleton),
  account_id UUID NOT NULL,
  node_id UUID NOT NULL,
  state_revision BIGINT NOT NULL CHECK (state_revision > 0),
  algorithm TEXT NOT NULL CHECK (algorithm = 'aes-256-gcm+hkdf-sha256-trust-head-envelope-v1'),
  payload_nonce BYTEA NOT NULL CHECK (octet_length(payload_nonce) = 12),
  payload_ciphertext BYTEA NOT NULL CHECK (octet_length(payload_ciphertext) BETWEEN 17 AND 131088),
  key_version NUMERIC(20,0) NOT NULL CHECK (key_version > 0 AND key_version <= 18446744073709551615),
  wrap_nonce BYTEA NOT NULL CHECK (octet_length(wrap_nonce) = 12),
  wrapped_data_key BYTEA NOT NULL CHECK (octet_length(wrapped_data_key) = 48),
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (payload_nonce),
  UNIQUE (key_version, wrap_nonce)
);
