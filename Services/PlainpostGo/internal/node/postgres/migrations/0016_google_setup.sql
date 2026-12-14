-- Gmail provisioning records only normalized identity, opaque discovery
-- handles, and private provider mailbox coordinates. OAuth request/token
-- material remains exclusively in the encrypted SecretStore.

ALTER TABLE node_logical_mailboxes ADD COLUMN authority_epoch NUMERIC(20,0) NOT NULL DEFAULT 1
  CHECK (authority_epoch BETWEEN 1 AND 18446744073709551615);

ALTER TABLE node_secrets
  DROP CONSTRAINT node_secrets_secret_kind,
  DROP CONSTRAINT node_secrets_scope_kind;
ALTER TABLE node_secrets
  ADD CONSTRAINT node_secrets_secret_kind CHECK (secret_kind IN (
    'provider_oauth_credential','provider_oauth_pending_credential',
    'provider_password','node_signing_private_key','node_agreement_private_key',
    'draft_content_key','node_noise_static_private_key','account_matching_key',
    'account_metadata_key','node_central_session_credentials',
    'search_cursor_authentication_key','attachment_blob_root_key'
  )),
  ADD CONSTRAINT node_secrets_scope_kind CHECK (
    (scope='account' AND logical_mailbox IS NULL AND secret_kind IN (
      'provider_oauth_pending_credential','node_signing_private_key',
      'node_agreement_private_key','node_noise_static_private_key',
      'account_matching_key','account_metadata_key',
      'node_central_session_credentials','search_cursor_authentication_key',
      'attachment_blob_root_key'
    ))
    OR
    (scope='mailbox' AND octet_length(logical_mailbox)=32 AND secret_kind IN (
      'provider_oauth_credential','provider_password','draft_content_key'
    ))
  );

CREATE TABLE node_google_provider_identities (
  account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
  provider_identity_normalized TEXT NOT NULL CHECK (
    octet_length(provider_identity_normalized) BETWEEN 3 AND 320
    AND provider_identity_normalized=lower(provider_identity_normalized)
    AND position(chr(10) IN provider_identity_normalized)=0
    AND position(chr(13) IN provider_identity_normalized)=0
  ),
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(account_id),
  UNIQUE(account_id,provider_identity_normalized),
  UNIQUE(provider_identity_normalized)
);

CREATE TABLE node_google_discovery_generations (
  id BIGSERIAL PRIMARY KEY,
  account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE,
  provider_identity_normalized TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  assigned_at TIMESTAMPTZ,
  UNIQUE(account_id),
  FOREIGN KEY(account_id,provider_identity_normalized)
    REFERENCES node_google_provider_identities(account_id,provider_identity_normalized)
    ON DELETE CASCADE
);

CREATE TABLE node_google_discovery_mailboxes (
  generation_id BIGINT NOT NULL REFERENCES node_google_discovery_generations(id) ON DELETE CASCADE,
  mailbox_handle TEXT NOT NULL CHECK (
    octet_length(mailbox_handle)=43
    AND mailbox_handle ~ '^[A-Za-z0-9_-]{43}$'
  ),
  provider_mailbox_id TEXT NOT NULL CHECK(octet_length(provider_mailbox_id) BETWEEN 1 AND 512),
  display_name TEXT NOT NULL CHECK(octet_length(display_name) BETWEEN 0 AND 512),
  selectable BOOLEAN NOT NULL DEFAULT true CHECK(selectable),
  special_use TEXT NOT NULL CHECK(special_use IN ('none','inbox','sent','drafts','trash','junk','archive','all')),
  PRIMARY KEY(generation_id,mailbox_handle),
  UNIQUE(generation_id,provider_mailbox_id),
  UNIQUE(mailbox_handle)
);
CREATE UNIQUE INDEX node_google_discovery_special_use_once
  ON node_google_discovery_mailboxes(generation_id,special_use)
  WHERE special_use <> 'none';

-- Active mailbox/session runtime state remains node_provider_mailboxes plus
-- node_provider_session_configs. This table only decorates those rows with
-- the discovery role needed by later mutation resolution.
CREATE TABLE node_provider_mailbox_roles (
  account_id UUID NOT NULL,
  logical_mailbox BYTEA NOT NULL CHECK(octet_length(logical_mailbox)=32),
  provider_mailbox_id TEXT NOT NULL CHECK(octet_length(provider_mailbox_id) BETWEEN 1 AND 512),
  provider_epoch NUMERIC(20,0) NOT NULL CHECK(provider_epoch BETWEEN 1 AND 18446744073709551615),
  special_use TEXT NOT NULL CHECK(special_use IN ('none','inbox','sent','drafts','trash','junk','archive','all')),
  assigned_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(account_id,logical_mailbox,provider_mailbox_id,provider_epoch),
  FOREIGN KEY(account_id,logical_mailbox,provider_mailbox_id,provider_epoch)
    REFERENCES node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch)
    ON DELETE CASCADE
);
CREATE UNIQUE INDEX node_provider_mailbox_roles_special_use_once
  ON node_provider_mailbox_roles(account_id,logical_mailbox,special_use)
  WHERE special_use <> 'none';
