-- Attachment locator / wrap-root split (crypto-ops hygiene design §2.3). The
-- one attachment_blob_root_key becomes two account secrets:
-- attachment_blob_locator_key names blobs and is never rotated, and
-- attachment_blob_wrap_root wraps their data keys by generation
-- (u64be(generation) ‖ key, plus the previous generation's while a rotation
-- rewraps). A stored wrapper becomes u64be(wrap generation) ‖ AES-GCM(data
-- key), 56 bytes, so a rotation rewraps it from generation n to n+1 and then
-- drops n; the blobs and their IDs are unchanged. The blob row's unused
-- root_generation (always 1) goes.
--
-- Not expand, and with no compatibility for the old root or 48-byte
-- wrappers: the cutover erases the Node, so neither exists. A database that
-- still holds one fails the checks below.
ALTER TABLE node_secrets DROP CONSTRAINT node_secrets_secret_kind;
ALTER TABLE node_secrets DROP CONSTRAINT node_secrets_scope_kind;
ALTER TABLE node_secrets
 ADD CONSTRAINT node_secrets_secret_kind CHECK(secret_kind IN (
 'provider_oauth_credential','provider_oauth_pending_credential','provider_password','node_signing_private_key','node_agreement_private_key',
 'draft_content_key','node_noise_static_private_key','account_matching_key','account_metadata_key','node_central_session_credentials',
 'search_cursor_authentication_key','attachment_blob_locator_key','attachment_blob_wrap_root','calendar_oauth_credential','calendar_password',
 'calendar_setup_journal','calendar_setup_digest_key','provider_import_digest_key')),
 ADD CONSTRAINT node_secrets_scope_kind CHECK(
 (scope='account' AND logical_mailbox IS NULL AND calendar_connection IS NULL AND secret_kind IN (
 'provider_oauth_pending_credential','node_signing_private_key','node_agreement_private_key','node_noise_static_private_key',
 'account_matching_key','account_metadata_key','node_central_session_credentials','search_cursor_authentication_key',
 'attachment_blob_locator_key','attachment_blob_wrap_root','calendar_setup_digest_key','provider_import_digest_key')) OR
 (scope='mailbox' AND logical_mailbox IS NOT NULL AND octet_length(logical_mailbox)=32 AND calendar_connection IS NULL AND secret_kind IN ('provider_oauth_credential','provider_password','draft_content_key')) OR
 (scope='calendar' AND logical_mailbox IS NULL AND calendar_connection IS NOT NULL AND calendar_connection <> '00000000-0000-0000-0000-000000000000' AND secret_kind IN ('calendar_oauth_credential','calendar_password','calendar_setup_journal')));

-- A wrapper's generation is at least 1.
ALTER TABLE node_attachment_blobs
  DROP COLUMN root_generation,
  DROP CONSTRAINT node_attachment_blobs_canonical_wrapped_data_key_check,
  ADD CONSTRAINT node_attachment_blobs_canonical_wrapped_data_key_check CHECK (octet_length(canonical_wrapped_data_key)=56
    AND substring(canonical_wrapped_data_key from 1 for 8) <> '\x0000000000000000'::bytea);

ALTER TABLE node_attachment_bindings
  DROP CONSTRAINT node_attachment_bindings_ref_wrapped_data_key_check,
  DROP CONSTRAINT node_attachment_bindings_publishing_ref_wrapped_data_key_check,
  ADD CONSTRAINT node_attachment_bindings_ref_wrapped_data_key_check CHECK (octet_length(ref_wrapped_data_key)=56
    AND substring(ref_wrapped_data_key from 1 for 8) <> '\x0000000000000000'::bytea),
  ADD CONSTRAINT node_attachment_bindings_publishing_ref_wrapped_data_key_check CHECK (octet_length(publishing_ref_wrapped_data_key)=56
    AND substring(publishing_ref_wrapped_data_key from 1 for 8) <> '\x0000000000000000'::bytea);
