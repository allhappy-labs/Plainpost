CREATE TABLE node_calendar_setup (
 account_id UUID NOT NULL,
 operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 connection_id UUID NOT NULL,
 expected_generation NUMERIC(20,0) NOT NULL,
 generation NUMERIC(20,0) NOT NULL CHECK(generation BETWEEN 1 AND 9007199254740991),
 trust_epoch NUMERIC(20,0) NOT NULL CHECK(trust_epoch>0),
 authorization_digest BYTEA CHECK(authorization_digest IS NULL OR octet_length(authorization_digest)=32),
 request_digest BYTEA NOT NULL CHECK(octet_length(request_digest)=32),
 state TEXT NOT NULL CHECK(state IN ('pending','in_flight','confirmed','failed','uncertain')),
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,connection_id) REFERENCES node_calendar_connections(account_id,id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX node_calendar_setup_code ON node_calendar_setup(account_id,authorization_digest) WHERE authorization_digest IS NOT NULL;
CREATE UNIQUE INDEX node_calendar_setup_active ON node_calendar_setup(account_id,connection_id) WHERE state IN ('pending','in_flight');
ALTER TABLE node_secrets DROP CONSTRAINT node_secrets_secret_kind;
ALTER TABLE node_secrets DROP CONSTRAINT node_secrets_scope_kind;
ALTER TABLE node_secrets
 ADD CONSTRAINT node_secrets_secret_kind CHECK(secret_kind IN (
 'provider_oauth_credential','provider_oauth_pending_credential','provider_password','node_signing_private_key','node_agreement_private_key',
 'draft_content_key','node_noise_static_private_key','account_matching_key','account_metadata_key','node_central_session_credentials',
 'search_cursor_authentication_key','attachment_blob_root_key','calendar_oauth_credential','calendar_password','calendar_setup_journal')),
 ADD CONSTRAINT node_secrets_scope_kind CHECK(
 (scope='account' AND logical_mailbox IS NULL AND calendar_connection IS NULL AND secret_kind IN (
 'provider_oauth_pending_credential','node_signing_private_key','node_agreement_private_key','node_noise_static_private_key',
 'account_matching_key','account_metadata_key','node_central_session_credentials','search_cursor_authentication_key','attachment_blob_root_key')) OR
 (scope='mailbox' AND logical_mailbox IS NOT NULL AND octet_length(logical_mailbox)=32 AND calendar_connection IS NULL AND secret_kind IN ('provider_oauth_credential','provider_password','draft_content_key')) OR
 (scope='calendar' AND logical_mailbox IS NULL AND calendar_connection IS NOT NULL AND calendar_connection <> '00000000-0000-0000-0000-000000000000' AND secret_kind IN ('calendar_oauth_credential','calendar_password','calendar_setup_journal')));

CREATE TABLE node_calendar_disconnect (
 account_id UUID NOT NULL,
 operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 connection_id UUID NOT NULL,
 generation NUMERIC(20,0) NOT NULL,
 trust_epoch NUMERIC(20,0) NOT NULL,
 request_digest BYTEA NOT NULL CHECK(octet_length(request_digest)=32),
 result BYTEA NOT NULL,
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,connection_id) REFERENCES node_calendar_connections(account_id,id) ON DELETE CASCADE
);
