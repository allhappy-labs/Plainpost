-- Calendar setup request digests are keyed with a Node-held, account-scoped
-- random key so a stored digest cannot confirm a guessed CalDAV password.
ALTER TABLE node_secrets DROP CONSTRAINT node_secrets_secret_kind;
ALTER TABLE node_secrets DROP CONSTRAINT node_secrets_scope_kind;
ALTER TABLE node_secrets
 ADD CONSTRAINT node_secrets_secret_kind CHECK(secret_kind IN (
 'provider_oauth_credential','provider_oauth_pending_credential','provider_password','node_signing_private_key','node_agreement_private_key',
 'draft_content_key','node_noise_static_private_key','account_matching_key','account_metadata_key','node_central_session_credentials',
 'search_cursor_authentication_key','attachment_blob_root_key','calendar_oauth_credential','calendar_password','calendar_setup_journal',
 'calendar_setup_digest_key')),
 ADD CONSTRAINT node_secrets_scope_kind CHECK(
 (scope='account' AND logical_mailbox IS NULL AND calendar_connection IS NULL AND secret_kind IN (
 'provider_oauth_pending_credential','node_signing_private_key','node_agreement_private_key','node_noise_static_private_key',
 'account_matching_key','account_metadata_key','node_central_session_credentials','search_cursor_authentication_key','attachment_blob_root_key',
 'calendar_setup_digest_key')) OR
 (scope='mailbox' AND logical_mailbox IS NOT NULL AND octet_length(logical_mailbox)=32 AND calendar_connection IS NULL AND secret_kind IN ('provider_oauth_credential','provider_password','draft_content_key')) OR
 (scope='calendar' AND logical_mailbox IS NULL AND calendar_connection IS NOT NULL AND calendar_connection <> '00000000-0000-0000-0000-000000000000' AND secret_kind IN ('calendar_oauth_credential','calendar_password','calendar_setup_journal')));
