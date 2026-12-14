-- A self-hosted Node database at schema 0069, before tenancy. Plain INSERTs
-- only; TestLiveInPlaceUpgradeStampsEveryRow loads it and then runs 0070.
INSERT INTO node_accounts (id) VALUES ('6f1e2d3c-4b5a-4968-8776-655443322110');

INSERT INTO node_logical_mailboxes (account_id, id, is_primary)
VALUES ('6f1e2d3c-4b5a-4968-8776-655443322110', decode(repeat('ab', 32), 'hex'), true);

INSERT INTO node_provider_mailboxes (account_id, logical_mailbox, provider_mailbox_id, epoch, cursor, projection_revision, baseline_state)
VALUES ('6f1e2d3c-4b5a-4968-8776-655443322110', decode(repeat('ab', 32), 'hex'), 'inbox', 1, 'cursor-3', 3, 'complete');

INSERT INTO node_threads (account_id, id) VALUES
  ('6f1e2d3c-4b5a-4968-8776-655443322110', 'thread-1'),
  ('6f1e2d3c-4b5a-4968-8776-655443322110', 'thread-2');

INSERT INTO node_messages (account_id, id, thread_id, sender, subject, received_at, search_document) VALUES
  ('6f1e2d3c-4b5a-4968-8776-655443322110', 'message-1', 'thread-1', 'ada@example.test', 'First', '2026-01-01T10:00:00Z', to_tsvector('simple', 'First hello')),
  ('6f1e2d3c-4b5a-4968-8776-655443322110', 'message-2', 'thread-1', 'ada@example.test', 'Second', '2026-01-02T10:00:00Z', to_tsvector('simple', 'Second reply')),
  ('6f1e2d3c-4b5a-4968-8776-655443322110', 'message-3', 'thread-2', 'bob@example.test', 'Third', '2026-01-03T10:00:00Z', to_tsvector('simple', 'Third note'));

INSERT INTO node_message_bodies (account_id, message_id, body) VALUES
  ('6f1e2d3c-4b5a-4968-8776-655443322110', 'message-1', 'First hello'),
  ('6f1e2d3c-4b5a-4968-8776-655443322110', 'message-2', 'Second reply'),
  ('6f1e2d3c-4b5a-4968-8776-655443322110', 'message-3', 'Third note');

INSERT INTO node_memberships (account_id, logical_mailbox, provider_mailbox_id, epoch, raw_id, message_id) VALUES
  ('6f1e2d3c-4b5a-4968-8776-655443322110', decode(repeat('ab', 32), 'hex'), 'inbox', 1, 'raw-1', 'message-1'),
  ('6f1e2d3c-4b5a-4968-8776-655443322110', decode(repeat('ab', 32), 'hex'), 'inbox', 1, 'raw-2', 'message-2'),
  ('6f1e2d3c-4b5a-4968-8776-655443322110', decode(repeat('ab', 32), 'hex'), 'inbox', 1, 'raw-3', 'message-3');

INSERT INTO node_user_records (account_id, kind, record_id, revision, payload, deleted, updated_by_device)
VALUES ('6f1e2d3c-4b5a-4968-8776-655443322110', 'signature', 'record-1', 1, '{}'::bytea, false, '0d1c2b3a-4958-4776-8594-a3b2c1d0e0f1');
INSERT INTO node_user_record_heads (account_id, revision) VALUES ('6f1e2d3c-4b5a-4968-8776-655443322110', 1);

INSERT INTO node_scheduled_jobs (account_id, id, logical_mailbox, kind, due_at, payload)
VALUES ('6f1e2d3c-4b5a-4968-8776-655443322110', 'job-1', decode(repeat('ab', 32), 'hex'), 'send_later', '2026-02-01T09:00:00Z', '{}'::bytea);

INSERT INTO node_draft_uploads (account_id, digest, total_bytes, created_at, expires_at)
VALUES ('6f1e2d3c-4b5a-4968-8776-655443322110', decode(repeat('cd', 32), 'hex'), 524298, '2026-01-05T00:00:00Z', '2026-01-06T00:00:00Z');
INSERT INTO node_draft_upload_chunks (account_id, digest, total_bytes, chunk_index, content) VALUES
  ('6f1e2d3c-4b5a-4968-8776-655443322110', decode(repeat('cd', 32), 'hex'), 524298, 0, decode(repeat('00', 524288), 'hex')),
  ('6f1e2d3c-4b5a-4968-8776-655443322110', decode(repeat('cd', 32), 'hex'), 524298, 1, decode(repeat('01', 10), 'hex'));

INSERT INTO node_installation_state (state_revision, algorithm, payload_nonce, payload_ciphertext, key_version, wrap_nonce, wrapped_data_key)
VALUES (1, 'aes-256-gcm+hkdf-sha256-installation-envelope-v1', decode(repeat('01', 12), 'hex'), decode(repeat('02', 32), 'hex'), 1, decode(repeat('03', 12), 'hex'), decode(repeat('04', 48), 'hex'));

INSERT INTO node_secret_key_state (state, active_version, active_check_nonce, active_check_ciphertext)
VALUES ('stable', 1, decode(repeat('05', 12), 'hex'), decode(repeat('06', 48), 'hex'));

INSERT INTO node_cleanup_checkpoint (version, target_handle, deletion_generation, phase, result_digest, authentication_tag)
VALUES (1, decode(repeat('07', 32), 'hex'), 1, 'prepared', decode(repeat('00', 32), 'hex'), decode(repeat('08', 32), 'hex'));

INSERT INTO node_trust_head (account_id, node_id, state_revision, algorithm, payload_nonce, payload_ciphertext, key_version, wrap_nonce, wrapped_data_key)
VALUES ('6f1e2d3c-4b5a-4968-8776-655443322110', '1a2b3c4d-5e6f-4071-8293-a4b5c6d7e8f9', 1, 'aes-256-gcm+hkdf-sha256-trust-head-envelope-v1', decode(repeat('09', 12), 'hex'), decode(repeat('0a', 32), 'hex'), 1, decode(repeat('0b', 12), 'hex'), decode(repeat('0c', 48), 'hex'));

INSERT INTO node_central_link (account_id, node_id, state_revision, algorithm, payload_nonce, payload_ciphertext, key_version, wrap_nonce, wrapped_data_key)
VALUES ('6f1e2d3c-4b5a-4968-8776-655443322110', '1a2b3c4d-5e6f-4071-8293-a4b5c6d7e8f9', 1, 'aes-256-gcm+hkdf-sha256-central-link-envelope-v1', decode(repeat('0d', 12), 'hex'), decode(repeat('0e', 32), 'hex'), 1, decode(repeat('0f', 12), 'hex'), decode(repeat('10', 48), 'hex'));
INSERT INTO node_central_link_sync (account_id, generation, synced_generation)
VALUES ('6f1e2d3c-4b5a-4968-8776-655443322110', 1, 0);
