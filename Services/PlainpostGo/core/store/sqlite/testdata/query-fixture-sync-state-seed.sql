-- The sync-state query fixture's core rows (P5-r5): sources, sync preferences, mailbox sync preferences and states,
-- and Node mirror bootstraps. Loaded into Swift's unsplit app DB by CoreSyncStateQueryFixtureTests and into a core
-- writer by query_sync_state_test.go.
--   acc-a  Direct; preferences (complete history, 250, no real time); five mailbox states (an error, a stale one, an
--          unknown phase, a finished one); mailbox preferences with an unknown mode and two cases of one name.
--   acc-b  Sync Node, node mode; a bootstrap that never completed; a recent-message limit of 0 (Swift clamps to 1).
--   acc-c  Sync Node in fallback; no bootstrap, no preferences, no states.
--   acc-d  no source row (Direct at generation 0); 'Inbox' and 'inbox' states; a limit of 20000 (clamped to 10000).
--   acc-e  Direct; nothing synced yet.
--   acc-f  Sync Node, node mode; a completed bootstrap.
--   acc-x  no account in the app DB: node mode, a state newer than every other.
INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at) VALUES
    ('acc-a', 'direct', NULL, NULL, NULL, NULL, 2, 1700000100),
    ('acc-b', 'node_backed', 'node', '11111111-1111-4111-8111-111111111111', 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbA', 'imap:b@example.com', 5, 1700000200),
    ('acc-c', 'node_backed', 'fallback', '11111111-1111-4111-8111-111111111111', 'ccccccccccccccccccccccccccccccccccccccccccA', 'imap:c@example.com', 1, 1700000300),
    ('acc-e', 'direct', NULL, NULL, NULL, NULL, 0, 1700000950),
    ('acc-f', 'node_backed', 'node', '22222222-2222-4222-8222-222222222222', 'ffffffffffffffffffffffffffffffffffffffffffA', 'imap:f@example.com', 3, 1700000400),
    ('acc-x', 'node_backed', 'node', '22222222-2222-4222-8222-222222222222', 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxA', 'imap:x@example.com', 7, 1700000500);

INSERT INTO node_mirror_account_bootstrap (account_id, node_id, logical_mailbox_id, snapshot_cursor, complete, ever_complete, updated_at) VALUES
    ('acc-b', '11111111-1111-4111-8111-111111111111', 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbA', 'cursor-b', 0, 0, 1700000900),
    ('acc-f', '22222222-2222-4222-8222-222222222222', 'ffffffffffffffffffffffffffffffffffffffffffA', 'cursor-f', 1, 1, 1700000600),
    ('acc-x', '22222222-2222-4222-8222-222222222222', 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxA', 'cursor-x', 0, 0, 1700000980);

INSERT INTO sync_preferences (account_id, download_complete_history, recent_message_limit, real_time_monitoring_enabled) VALUES
    ('acc-a', 1, 250, 0),
    ('acc-b', 0, 0, 1),
    ('acc-d', 0, 20000, 1),
    ('acc-f', 0, 2, 1),
    ('acc-x', 1, 50, 1);

INSERT INTO mailbox_sync_preferences (account_id, mailbox_path, mode) VALUES
    ('acc-a', 'INBOX', 'recent'),
    ('acc-a', 'Archive', 'complete'),
    ('acc-a', 'archive', 'recent'),
    ('acc-a', 'Junk', 'off'),
    ('acc-a', 'Projects', 'bogus'),
    ('acc-b', 'INBOX', 'off'),
    ('acc-x', 'INBOX', 'complete');

INSERT INTO mailbox_sync_state (account_id, mailbox_path, phase, uid_validity, downloaded_count, estimated_total, complete, last_error, updated_at, baseline_complete) VALUES
    ('acc-a', 'INBOX', 'backfill', 7, 120, 300, 0, NULL, 1700000700, 1),
    ('acc-a', 'Archive', 'recent-import', 7, 10, 40, 0, 'timeout', 1700000800, 0),
    ('acc-a', 'Junk', 'discovery', NULL, 0, NULL, 0, NULL, 1700000100, 0),
    ('acc-a', 'Sent', 'weird', 7, 5, 5, 1, NULL, 1700000600, 0),
    ('acc-a', 'Zeta', 'incremental', 7, 3, 0, 1, NULL, 1700000650.5, 1),
    ('acc-b', 'INBOX', 'idle', 9, 44, 44, 1, NULL, 1700000450, 1),
    ('acc-d', 'inbox', 'discovery', NULL, 0, 0, 0, NULL, 1700000990, 0),
    ('acc-d', 'Inbox', 'idle', 3, 8, NULL, 1, 'stale error', 1700000300, 0),
    ('acc-x', 'INBOX', 'recent-import', 1, 2, 9, 0, NULL, 1700009999, 0);
