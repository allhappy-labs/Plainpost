-- The Node has no account until an Apple-approved activation succeeds. This
-- singleton is therefore intentionally independent of node_accounts.
CREATE TABLE node_installation_state (
  singleton BOOLEAN PRIMARY KEY DEFAULT true CHECK (singleton),
  state_revision BIGINT NOT NULL CHECK (state_revision > 0),
  algorithm TEXT NOT NULL CHECK (algorithm = 'aes-256-gcm+hkdf-sha256-installation-envelope-v1'),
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
