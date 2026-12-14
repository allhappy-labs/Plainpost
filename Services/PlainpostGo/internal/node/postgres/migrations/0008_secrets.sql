CREATE TABLE node_secret_key_state (
  singleton BOOLEAN PRIMARY KEY DEFAULT true CHECK (singleton),
  state TEXT NOT NULL CHECK (state IN ('stable','rewrapping')),
  active_version NUMERIC(20,0) NOT NULL CHECK (active_version > 0 AND active_version <= 18446744073709551615),
  active_check_nonce BYTEA NOT NULL CHECK (octet_length(active_check_nonce)=12),
  active_check_ciphertext BYTEA NOT NULL CHECK (octet_length(active_check_ciphertext)=48),
  target_version NUMERIC(20,0) CHECK (target_version > 0 AND target_version <= 18446744073709551615),
  target_check_nonce BYTEA CHECK (octet_length(target_check_nonce)=12),
  target_check_ciphertext BYTEA CHECK (octet_length(target_check_ciphertext)=48),
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(), updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  CHECK ((state='stable' AND target_version IS NULL AND target_check_nonce IS NULL AND target_check_ciphertext IS NULL) OR (state='rewrapping' AND target_version=active_version+1 AND target_check_nonce IS NOT NULL AND target_check_ciphertext IS NOT NULL))
);
CREATE TABLE node_secrets (
  id BIGSERIAL PRIMARY KEY, account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
  scope TEXT NOT NULL CHECK (scope IN ('account','mailbox')), logical_mailbox BYTEA,
  secret_kind TEXT NOT NULL CHECK (secret_kind IN ('provider_oauth_credential','provider_password','node_signing_private_key','node_agreement_private_key','draft_content_key')),
  secret_revision NUMERIC(20,0) NOT NULL CHECK(secret_revision>0 AND secret_revision<=18446744073709551615),
  algorithm TEXT NOT NULL CHECK(algorithm='aes-256-gcm+hkdf-sha256-envelope-v1'),
  payload_nonce BYTEA NOT NULL CHECK(octet_length(payload_nonce)=12), payload_ciphertext BYTEA NOT NULL CHECK(octet_length(payload_ciphertext) BETWEEN 17 AND 65552),
  key_version NUMERIC(20,0) NOT NULL CHECK(key_version>0 AND key_version<=18446744073709551615), wrap_nonce BYTEA NOT NULL CHECK(octet_length(wrap_nonce)=12), wrapped_data_key BYTEA NOT NULL CHECK(octet_length(wrapped_data_key)=48),
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(), updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  CHECK((scope='account' AND logical_mailbox IS NULL AND secret_kind IN ('node_signing_private_key','node_agreement_private_key')) OR (scope='mailbox' AND octet_length(logical_mailbox)=32 AND secret_kind IN ('provider_oauth_credential','provider_password','draft_content_key'))),
  FOREIGN KEY(account_id,logical_mailbox) REFERENCES node_logical_mailboxes(account_id,id) ON DELETE CASCADE,
  UNIQUE NULLS NOT DISTINCT(account_id,logical_mailbox,secret_kind), UNIQUE(payload_nonce), UNIQUE(key_version,wrap_nonce)
);
