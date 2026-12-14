-- User content for a core-mail.sqlite made with core-schema-v31.sql (the schema schema 31 shipped): a row in every
-- carry-over table (carryover.go), drafts and send requests in each ownership kind, an undoSend, a directSendLater,
-- a directFollowUp, an approvedDelivery and a denySend job, a core_mutations row of each kind v14 had, and the user-record sync.
-- TestCarryOverFromEveryFrozenSchema creates the fixture, runs this, and carries it into the current schema. A new
-- carry-over table needs a row here (the test says which).
-- Foreign keys are off while it runs: the child rows name a message that is a cache (it doesn't come over).

INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES ('m1', 'acc-direct', 'a@example.com', 'Subject', 'Preview', 'primary');

INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc-direct', 'direct', 3, 100);
INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
    VALUES ('acc-node', 'node_backed', 'node', 'node-1', 'lmb_000000000000000000000000000000000000000', 'gmail:user@example.com', 7, 100);
INSERT INTO sync_preferences (account_id, download_complete_history, recent_message_limit, real_time_monitoring_enabled) VALUES ('acc-direct', 1, 250, 0);
INSERT INTO mailbox_sync_preferences (account_id, mailbox_path, mode) VALUES ('acc-direct', 'Archive', 'never');

INSERT INTO mail_labels (id, title, normalized_title, description, smart_inbox_enabled, scope_account_id, created_at, updated_at, synced, auto_done)
    VALUES ('label-1', 'Receipts', 'receipts', 'Shop mail', 1, NULL, 10, 11, 1, 0);
INSERT INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at) VALUES ('m1', 'label-1', 'user', '', 12);
INSERT INTO message_label_exclusions (message_id, label_id, created_at) VALUES ('m1', 'label-1', 13);
INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES ('m1', 1, 14);
INSERT INTO mail_queued_changes (operation_id, message_id, kind, removed_keys, was_flagged, shown_at) VALUES ('op-queued', 'm1', 'archive', '[]', 0, 15);
INSERT INTO mail_confirmed_changes (message_id, account_id, operation_id, destination, removed_keys, flagged, confirmed_at, expires_at)
    VALUES ('m1', 'acc-node', 'op-confirmed', 'Trash', '[]', NULL, 16, 1000);
INSERT INTO auto_done_log (message_id, label_id, account_id, done_at, reason) VALUES ('m1', 'label-1', 'acc-direct', 17, 'kept');

INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind, revision, base_revision, editor_principal, editor_device)
    VALUES ('draft-account', '{"body":"account"}', 'acc-direct', 'account', 3, 2, 'self', 'device-1');
INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('draft-global', '{"body":"global"}', NULL, 'global');
INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('draft-shared', '{"body":"shared"}', NULL, 'shared');
INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('draft-ambiguous', '{"body":"ambiguous"}', NULL, 'ambiguous');
INSERT INTO core_server_drafts (draft_id, account_id, mailbox_path, uid_validity, uid, revision) VALUES ('draft-account', 'acc-direct', 'Drafts', 9, 41, 3);
INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at, source_generation)
    VALUES ('draft-account', 'hash-1', 'acc-direct', 'submitting', 18, 19, 3);
INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES ('request-account', '{"status":"pending"}', 'acc-direct', 'account');
INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES ('request-global', '{"status":"approved"}', NULL, 'global');

INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, created_at, updated_at, idempotency_key, canonical_operation)
    VALUES ('00000000-0000-4000-8000-000000000001', 'acc-node', 'archive', 'node', 'admitted', 'm1', 20, 21,
            '00000000-0000-4000-8000-0000000000a1', X'7b7d');
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, draft_id, content_hash, send_revision, created_at, updated_at)
    VALUES ('00000000-0000-4000-8000-000000000002', 'acc-direct', 'send', 'direct', 'dispatching', 'draft-account', 'hash-1', '1', 22, 23);
INSERT INTO mail_intent_batch_operations (idempotency_key, account_id, canonical_operation, created_at)
    VALUES ('00000000-0000-4000-8000-0000000000a1', 'acc-node', X'7b7d', 24);
INSERT INTO node_send_intents (account_id, source_generation, idempotency_key, canonical_operation_sha256, state, created_at, updated_at, canonical_operation)
    VALUES ('acc-node', 7, 'send-key-1', zeroblob(32), 'reserved', 25, 26, X'7b7d');
INSERT INTO node_bulk_jobs (job_id, account_id, mailbox_path, payload, due_at, scheduled, created_at) VALUES ('bulk-1', 'acc-node', 'INBOX', X'7b7d', 27, 1, 28);
INSERT INTO node_bulk_hidden (job_id, message_id, conversation_key) VALUES ('bulk-1', 'm1', 'conv-1');
INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at, moved_uid_validity, moved_uid)
    VALUES ('m1', 'acc-direct', 'move', '["rule-1"]', 29, 9, 42);
INSERT INTO core_mail_rule_runs (id, rule_id, rule_revision, node_accounts, state, created_at, available_at, node_id, fences_json, label_ids_json, total_items, enqueued_items)
    VALUES ('run-1', 'rule-1', 'rev-1', 1, 'applied', 1795000000, 1795000010, 'node-a', '{"acc_1":1}', '["lbl"]', 1, 1);
INSERT INTO mail_rule_run_items (run_id, ordinal, message_id, account_id, actions_json, job_ids_json, state, owner_account_id, ownership_kind)
    VALUES ('run-1', 0, 'm1', 'acc-direct', '[]', '[]', 'pending', 'acc-direct', 'account');

INSERT INTO core_mutations (id, kind, account_id, message_id, idempotency_key, payload_json, state, available_at, created_at, updated_at)
    VALUES ('mutation-action', 'action', 'acc-direct', 'm1', 'key-action', '{}', 'queued', 30, 30, 30),
           ('mutation-seen', 'seen', 'acc-direct', 'm1', 'key-seen', '{}', 'running', 31, 31, 31),
           ('mutation-rule', 'ruleMove', 'acc-direct', 'm1', 'key-rule', '{}', 'uncertain', 32, 32, 32),
           ('mutation-delivery', 'approvedDelivery', 'acc-direct', NULL, 'key-delivery', '{"requestID":"request-account"}', 'queued', 33, 33, 33),
           ('mutation-erase', 'serverDraftErase', 'acc-direct', NULL, 'key-erase', '{}', 'failed', 34, 34, 34),
           ('mutation-calendar', 'calendarMail', 'acc-direct', NULL, 'key-calendar', '{}', 'queued', 35, 35, 35),
           ('mutation-sent-copy', 'sentCopyAppend', 'acc-direct', 'm1', 'sent-copy:m1', '{"messageID":"m1","sentMailbox":"Sent","rfcMessageID":"<d1@plainpost.local>","mime":"QUJD"}', 'queued', 36, 36, 36);

INSERT INTO core_mail_rules (id, record_json, scope_account_id, updated_at) VALUES ('rule-1', '{"id":"rule-1"}', 'acc-direct', '2026-11-01T00:00:00Z');
INSERT INTO core_mail_rule_status (rule_id, revision, payload_json, node_id) VALUES ('rule-1', 2, '{}', '30000000-0000-4000-8000-000000000003');
INSERT INTO core_inbox_splits (id, record_json, position, updated_at) VALUES ('split-1', '{"id":"split-1"}', 1, 35);
INSERT INTO core_sender_split_overrides (address, record_id, target_split_id, updated_at) VALUES ('news@example.com', 'override-1', 'split-1', 36);
INSERT INTO core_reminder_returns (job_id, account_id, rfc_message_ids_json, subject, sender, returned_at, seen_at, alert_settled)
    VALUES ('remind-1', 'acc-direct', '["<a@example.com>"]', 'Subject', 'a@example.com', 37, NULL, 0);
INSERT INTO core_reminder_return_messages (job_id, account_id, rfc_message_id) VALUES ('remind-1', 'acc-direct', '<a@example.com>');
INSERT INTO core_inbox_notification_policies (account_id, policy) VALUES ('acc-direct', 'important');
INSERT INTO core_definitions_import (id, imported_at) VALUES (1, 38);

INSERT INTO core_jobs (id, kind, account_id, due_at, run_at, payload_json, state, attempts, expected_source_generation, created_at)
    VALUES ('job-undo', 'undoSend', 'acc-direct', 39, 39, '{"draftID":"draft-account","expectedHash":"hash-1"}', 'scheduled', 0, 3, 39),
           ('job-snooze', 'directSnooze', 'acc-direct', 40, 40, '{}', 'scheduled', 0, 3, 40),
           ('job-send-later', 'directSendLater', 'acc-direct', 41, 41, '{"draftID":"draft-account","expectedHash":"hash-1"}', 'scheduled', 0, 3, 41),
           ('job-follow-up', 'directFollowUp', 'acc-direct', 42, 42, '{"draftID":"draft-account","alerts":true}', 'scheduled', 0, NULL, 42),
           ('job-approved-delivery', 'approvedDelivery', 'acc-direct', 43, 43, '{"requestID":"srq_draft-account","actorID":"local-user"}', 'scheduled', 0, NULL, 43),
           ('job-deny-send', 'denySend', 'acc-direct', 44, 44, '{"requestID":"srq_draft-account","actorID":"local-user"}', 'scheduled', 0, NULL, 44);
INSERT INTO core_direct_snoozes (job_id, account_id, conversation_key, own_addresses_json, early_wake, wake_reason, snoozed_at)
    VALUES ('job-snooze', 'acc-direct', 'conv-1', '["me@example.com"]', 1, NULL, 41);
INSERT INTO core_direct_snoozed_messages (job_id, message_id, rfc_message_id, position) VALUES ('job-snooze', 'm1', '<a@example.com>', 0);

INSERT INTO core_user_record_outbox (kind, record_id, operation_id, payload, queued_seq, base_revision, scope, node_id, available_at) VALUES ('rule', 'rule-1', 'op-record', X'7b7d', 1, 4, 'member', '30000000-0000-4000-8000-000000000003', 1795000000.5);
INSERT INTO core_user_record_remote (kind, record_id, revision, deleted, parked_payload, scope, node_id) VALUES ('rule', 'rule-1', 4, 0, NULL, 'member', '30000000-0000-4000-8000-000000000003');
INSERT INTO core_user_record_repull (kind, account_ids_json, node_id) VALUES ('rule', '["acc-direct"]', '30000000-0000-4000-8000-000000000003');
INSERT INTO core_user_record_sync_state (id, state_json) VALUES (1, '{}');
INSERT INTO core_user_record_kinds (kind, active, host, delivered_through, initial_marker) VALUES ('rule', 1, 0, 5, NULL);
INSERT INTO core_user_record_inbox (kind, entry, record_id, revision, deleted, payload, node_id) VALUES ('rule', 'record', 'rule-1', 4, 0, X'7b7d', '30000000-0000-4000-8000-000000000003');
INSERT INTO core_reminder_removed_mailboxes (logical_mailbox_id) VALUES ('lmb_000000000000000000000000000000000000001');

-- A carried client value (calendar_erasures.go).
INSERT INTO core_store_meta (key, value) VALUES ('client.carried.fixture', 'kept');

-- The carried-orphan record (schema 18, orphans.go).
INSERT INTO core_carried_messages (message_id, account_id) VALUES ('msg_carried_fixture', 'acc_fixture');
INSERT INTO core_carried_copies (message_id, account_id, mailbox_path, uid_validity, uid) VALUES ('msg_carried_fixture', 'acc_fixture', '[Gmail]/All Mail', 7, 900);

-- Schema 19: a Direct account's change inside its undo window (not_before, actor), one cancelled, and the undo entry.
INSERT INTO mail_intent_journal (operation_id, account_id, kind, state, message_id, created_at, updated_at, not_before, actor)
    VALUES ('00000000-0000-4000-8000-0000000000d1', 'acc-direct', 'archive', 'pending', 'm1', 100, 100, 104, 'person:local');
INSERT INTO mail_intent_journal (operation_id, account_id, kind, state, message_id, created_at, updated_at, withdrawal)
    VALUES ('00000000-0000-4000-8000-0000000000d2', 'acc-direct', 'flag', 'failed', 'm1', 100, 101, 'cancelled');
INSERT INTO undo_entries (id, scope, title, actor, created_at, expires_at, state, operations, inverse)
    VALUES ('00000000-0000-4000-8000-0000000000e1', '', 'Archived', 'person:local', 100, 700, 'open',
        '["00000000-0000-4000-8000-0000000000d1"]',
        '[{"operationID":"00000000-0000-4000-8000-0000000000d1","intentKind":"move","messageID":"m1","folder":"INBOX"}]');
INSERT INTO action_requests (idempotency_key, fingerprint, created_at)
    VALUES ('5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69', '0000000000000000000000000000000000000000000000000000000000000001', 100);
INSERT INTO action_tokens (token_hash, idempotency_key, expires_at)
    VALUES ('0000000000000000000000000000000000000000000000000000000000000002', '5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69', 700);

-- Schema 23: a Direct-local pin and an unsent object write (conversation-state design §5.1).
INSERT INTO core_conversation_state (scope_id, object_id, conversation_key, keys_json, object_kind, owner, visibility, revision, payload, deleted, created_at, updated_at)
    VALUES ('AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 's.0123456789abcdef0123456789abcdef01234567', 'cv1_0123456789abcdef0123456789abcdef01234567',
        '["cv1_0123456789abcdef0123456789abcdef01234567"]', 'pin', 'self', 'owner', '1', X'7b7d', 0, 30, 31);
INSERT INTO core_conversation_object_outbox (scope_id, object_id, node_id, base_revision, payload, operation_id, queued_at)
    VALUES ('AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 's.0123456789abcdef0123456789abcdef01234567', '', '1', X'7b7d', 'op-object', 32);

-- Schema 24: a local agent grant a person approved, revoked, with the last sequence it accepted (agent-actions slice 7).
INSERT INTO agent_grants (grant_id, issue_fingerprint, label, client_name, agent_key, capabilities, logical_mailbox_ids,
        not_before, expires_at, issued_at, issued_by, revoked_at, revoked_by, last_sequence, last_used_at)
    VALUES ('7d9c1d0e-2f4b-5a6c-8d7e-9f0a1b2c3d4e', 'abababababababababababababababababababababababababababababababab', 'Claude Desktop', 'claude-desktop',
        X'04' || X'6b17d1f2e12c4247f8bce6e563a440f277037d812deb33a0f4a13945d898c296' || X'4fe342e2fe1a7f9b8ee7eb4a7c0f9e162bce33576b315ececbb6406837bf51f5',
        '["read","change"]', '["acc_fixture"]', 100, 7776100, 100, '{"origin":"human","surface":"ui"}', 200,
        '{"origin":"human","surface":"ui"}', 7, 150);

-- The approval queue (schema 26): a waiting change, an approved one with its result and run key, and a repeated
-- request's key on the waiting one.
INSERT INTO action_approvals (approval_id, fingerprint, action_id, action, actor, owner, grant_label, reason, context, card,
    account_ids, created_at, expires_at, state)
    VALUES ('0b9d1c8e-6f1a-5c2b-9a3d-4e5f60718293', 'fp-1', 'mail.archive', '{"kind":"mail.archive","messageIDs":["m1"]}',
        '{"origin":"agent","surface":"mcp","grantID":"7c1e2d3f-4a5b-5c6d-8e7f-90a1b2c3d4e5"}', '7c1e2d3f-4a5b-5c6d-8e7f-90a1b2c3d4e5',
        'Claude Desktop', 'bulk_change', '{"attended":false,"tainted":true}', '{"targetCount":30}', '["acc-direct"]', 100, 86500, 'waiting');
INSERT INTO action_approvals (approval_id, fingerprint, action_id, action, actor, owner, context, card, account_ids, undo_title,
    undo_window_ms, created_at, expires_at, state, answered_at, answered_by, selection, result, run_key)
    VALUES ('1c0e2d9f-7a2b-5d3c-8b4e-5f60718293a4', 'fp-2', 'mail.trash', '{"kind":"mail.trash","messageIDs":["m1"]}',
        '{"origin":"agent"}', '', '{"attended":false,"tainted":true}', '{"targetCount":1,"trash":true}', '["acc-direct"]',
        'Trash', 0, 100, 86500, 'approved', 200, '{"origin":"human","surface":"ui"}', '["m1"]', '{"kind":"ActionResult"}',
        '3e2a4f1b-9c4d-5f5e-8d60-718293a4b5c6');
INSERT INTO action_approval_keys (approval_key, approval_id, fingerprint)
    VALUES ('2d1f3e0a-8b3c-5e4d-9c5f-60718293a4b5', '0b9d1c8e-6f1a-5c2b-9a3d-4e5f60718293', 'fp-3');
-- Schema 27: the account registry (CR-3), an OAuth account in needsSignIn with its Sent mailbox, and a deletion under way.
INSERT INTO core_accounts (account_id, scope, email, display_name, username, auth_kind, auth_state, imap_host, imap_port,
        imap_security, smtp_host, smtp_port, smtp_security, sent_mailbox, origin, created_at, updated_at)
    VALUES ('acc2_fixture', 'personal', 'fixture@example.test', 'Fixture', 'fixture@example.test', 'oauthGoogle',
        'needsSignIn', 'imap.gmail.com', 993, 'ssl', 'smtp.gmail.com', 465, 'implicitTLS', '[Gmail]/Sent Mail', 'device',
        100, 101);
INSERT INTO core_account_deletions (account_id, source_generation, secret_kinds_json, purge_json, created_at)
    VALUES ('acc2_deleting', 3, '["imapPassword","smtpPassword"]', '{"nodeMailboxID":null}', 102);
-- Schema 29: an account that came through the Sync Node and knows no server (CR-5).
INSERT INTO core_accounts (account_id, scope, email, display_name, username, auth_kind, auth_state, imap_host, imap_port,
        imap_security, smtp_host, smtp_port, smtp_security, sent_mailbox, origin, created_at, updated_at)
    VALUES ('acc2_node_fixture', 'personal', 'node@example.test', 'node@example.test', 'node@example.test', 'password',
        'ok', '', 993, 'ssl', '', 465, 'implicitTLS', NULL, 'node', 103, 103);
-- Schema 30: an activity log entry (TF-14) and the device ID its entries name.
INSERT INTO core_activity (seq, account_id, thread_id, at, origin, run_id, surface, action, target_kind, target_id,
        logical_mailbox_id, result, operation_id, undo_of)
    VALUES (7, 'acc', 't1', 1795000000, 'agent', 'run-1', 'agent_chat', 'mail.archive', 'message', 'm1', NULL, 'applied',
        'op-activity-1', NULL);
INSERT INTO core_store_meta (key, value) VALUES ('client.carried.activity.device-id', '22222222-2222-4222-8222-222222222222');
INSERT INTO mail_intent_bulk_jobs (job_id, account_id, kind, folder, idempotency_key, state, canonical_operation, not_before,
        next_read_at, created_at, updated_at)
    VALUES ('bk-00000000-0000-4000-8000-0000000000b1', 'acc-node', 'archive', NULL, '00000000-0000-4000-8000-0000000000b2',
        'submitted', X'7b7d', 20, 30, 20, 21);
INSERT INTO mail_intent_bulk_members (operation_id, job_id, node_message_ids)
    VALUES ('00000000-0000-4000-8000-000000000001', 'bk-00000000-0000-4000-8000-0000000000b1', '["node-m1"]');

-- Account purges (schema 34): a pending purge and what its batches removed and moved so far.
INSERT INTO core_account_purges (account_id, started_at) VALUES ('acc-gone', 100);
INSERT INTO core_account_purge_messages (account_id, message_id, preserved) VALUES ('acc-gone', 'm-removed', 0);
INSERT INTO core_account_purge_messages (account_id, message_id, preserved) VALUES ('acc-gone', 'm-moved', 1);
