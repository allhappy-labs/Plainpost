-- The Node's current Central notification session: the rotated refresh
-- credential and account-session lease. It is kept apart from the immutable
-- activation state, whose enrollment credential is bound into the activation
-- and is never rewritten, so a restart resumes from the newest credential
-- instead of the enrollment one. The encrypted payload includes account/node
-- bindings. Older binaries ignore this table and fall back to the enrollment
-- credential, which Central reconciles or, once expired, resumes.
CREATE TABLE node_notification_session (
  singleton BOOLEAN PRIMARY KEY DEFAULT true CHECK (singleton),
  account_id UUID NOT NULL,
  node_id UUID NOT NULL,
  state_revision BIGINT NOT NULL CHECK (state_revision > 0),
  algorithm TEXT NOT NULL CHECK (algorithm = 'aes-256-gcm+hkdf-sha256-notification-session-envelope-v1'),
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
