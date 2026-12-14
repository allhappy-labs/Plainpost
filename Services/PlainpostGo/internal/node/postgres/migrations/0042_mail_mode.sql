-- Mail mode: several provider accounts per Plainpost account. This is the
-- single Node migration for mail-mode Tasks 4-6. Each provider account is one
-- logical mailbox with its own identity row, session configuration, import
-- record and credentials. Legacy single-account routes project the primary
-- logical mailbox; existing single-account data keeps its logical mailbox as
-- primary and its web OAuth client, so its projection is unchanged.

-- One Google identity per (account, identity) instead of per account. The
-- global UNIQUE(provider_identity_normalized) still keeps an identity bound to
-- exactly one Plainpost account.
ALTER TABLE node_google_provider_identities DROP CONSTRAINT node_google_provider_identities_pkey;
ALTER TABLE node_google_provider_identities ADD PRIMARY KEY (account_id, provider_identity_normalized);

-- A Gmail refresh token is bound to the OAuth client that issued it: 'web'
-- for /v1/providers/google, 'desktop' for tokens imported from a Mac.
ALTER TABLE node_provider_session_configs
  ADD COLUMN oauth_client TEXT NOT NULL DEFAULT 'web' CHECK (oauth_client IN ('web','desktop')),
  ADD CONSTRAINT node_provider_session_configs_oauth_client_kind CHECK (provider_kind = 'gmail' OR oauth_client = 'web');

-- Primary account: the oldest logical mailbox with an enabled session
-- configuration, at most one per Plainpost account. A logical mailbox that was
-- only reserved (never configured) is chosen only when the account has no
-- configured mailbox at all, and it yields to the first configuration that
-- commits. Later primaries are chosen when a configuration commits, never at
-- logical mailbox insert.
ALTER TABLE node_logical_mailboxes ADD COLUMN is_primary BOOLEAN NOT NULL DEFAULT false;
UPDATE node_logical_mailboxes AS l SET is_primary = true
  WHERE (l.account_id, l.id) IN (
    SELECT DISTINCT ON (logical.account_id) logical.account_id, logical.id
      FROM node_logical_mailboxes AS logical
      ORDER BY logical.account_id,
        EXISTS (SELECT 1 FROM node_provider_session_configs AS config
                WHERE config.account_id = logical.account_id AND config.logical_mailbox = logical.id AND config.enabled) DESC,
        logical.created_at, logical.id);
CREATE UNIQUE INDEX node_logical_mailboxes_one_primary ON node_logical_mailboxes(account_id) WHERE is_primary;

-- Sticky identifier namespace: true keeps historical raw Gmail
-- X-GM-MSGID/X-GM-THRID message and thread IDs, false namespaces them per
-- logical mailbox. Every pre-0042 mailbox keeps raw IDs; afterwards only the
-- first configured mailbox of an account gets raw IDs. Primary promotion never
-- changes it, so stored message IDs never switch.
ALTER TABLE node_logical_mailboxes ADD COLUMN raw_provider_ids BOOLEAN NOT NULL DEFAULT false;
UPDATE node_logical_mailboxes SET raw_provider_ids = true;

-- Imported provider credentials are recognized by a keyed digest only; the
-- credential itself stays in the encrypted mailbox-scoped SecretStore.
CREATE TABLE node_provider_imports (
  account_id UUID NOT NULL,
  logical_mailbox BYTEA NOT NULL CHECK (octet_length(logical_mailbox)=32),
  provider_identity_normalized TEXT NOT NULL CHECK (octet_length(provider_identity_normalized) BETWEEN 3 AND 320 AND provider_identity_normalized = lower(provider_identity_normalized)),
  provider_kind TEXT NOT NULL CHECK (provider_kind IN ('gmail','generic')),
  credential_digest BYTEA NOT NULL CHECK (octet_length(credential_digest)=32),
  generation NUMERIC(20,0) NOT NULL CHECK (generation BETWEEN 1 AND 18446744073709551615),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (account_id, logical_mailbox),
  UNIQUE (account_id, provider_identity_normalized),
  FOREIGN KEY (account_id, logical_mailbox) REFERENCES node_logical_mailboxes(account_id, id) ON DELETE CASCADE
);

-- The import digest key is account-scoped. Both lists are the complete lists
-- from 0038 plus 'provider_import_digest_key'.
ALTER TABLE node_secrets DROP CONSTRAINT node_secrets_secret_kind;
ALTER TABLE node_secrets DROP CONSTRAINT node_secrets_scope_kind;
ALTER TABLE node_secrets
 ADD CONSTRAINT node_secrets_secret_kind CHECK(secret_kind IN (
 'provider_oauth_credential','provider_oauth_pending_credential','provider_password','node_signing_private_key','node_agreement_private_key',
 'draft_content_key','node_noise_static_private_key','account_matching_key','account_metadata_key','node_central_session_credentials',
 'search_cursor_authentication_key','attachment_blob_root_key','calendar_oauth_credential','calendar_password','calendar_setup_journal',
 'calendar_setup_digest_key','provider_import_digest_key')),
 ADD CONSTRAINT node_secrets_scope_kind CHECK(
 (scope='account' AND logical_mailbox IS NULL AND calendar_connection IS NULL AND secret_kind IN (
 'provider_oauth_pending_credential','node_signing_private_key','node_agreement_private_key','node_noise_static_private_key',
 'account_matching_key','account_metadata_key','node_central_session_credentials','search_cursor_authentication_key','attachment_blob_root_key',
 'calendar_setup_digest_key','provider_import_digest_key')) OR
 (scope='mailbox' AND logical_mailbox IS NOT NULL AND octet_length(logical_mailbox)=32 AND calendar_connection IS NULL AND secret_kind IN ('provider_oauth_credential','provider_password','draft_content_key')) OR
 (scope='calendar' AND logical_mailbox IS NULL AND calendar_connection IS NOT NULL AND calendar_connection <> '00000000-0000-0000-0000-000000000000' AND secret_kind IN ('calendar_oauth_credential','calendar_password','calendar_setup_journal')));
