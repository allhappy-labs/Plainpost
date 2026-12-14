-- The Node reads' query fixture (P6-q; phase 6 plan decision 6): core-table rows for the Swift capture
-- (Tests/PlainpostDBTests/CoreNodeQueryFixtureTests.swift, into an unsplit app DB) and the Go replays
-- (query_node_test.go, ffi's reads_node_test.go, into a core file). node_client_status isn't here: the Swift app DB
-- has no such table (P6-fb's, core-only); query_node_test.go seeds its own.
--
-- Accounts: acc-n1 follows node-1 (Node mode); acc-n2 node-1 in fallback; acc-n3 node-2 in fallback (no accounts
-- row in the app DB, so pendingDirectDeferrals drops it); acc-d is Direct with a leftover mirror bootstrap row; acc-x
-- has no source row.

INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at) VALUES
    ('acc-n1', 'node_backed', 'node', 'node-1', 'LLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLL', 'imap:me@n1', 4, 1),
    ('acc-n2', 'node_backed', 'fallback', 'node-1', 'MMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMM', 'imap:me@n2', 2, 1),
    ('acc-n3', 'node_backed', 'fallback', 'node-2', 'NNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNN', 'imap:me@n3', 0, 1),
    ('acc-d', 'direct', NULL, NULL, NULL, NULL, 3, 1);

INSERT INTO node_mirror_account_bootstrap (account_id, node_id, logical_mailbox_id, snapshot_cursor, complete, updated_at) VALUES
    ('acc-n1', 'node-1', 'LLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLL', '', 1, 0),
    ('acc-n2', 'node-1', 'MMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMMM', '', 1, 0),
    ('acc-n3', 'node-2', 'NNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNNN', '', 0, 0),
    ('acc-d', 'node-1', 'LLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLL', '', 1, 0);
INSERT INTO node_mirror_pass_state (node_id, last_succeeded_at) VALUES ('node-1', 1700000000.5);

INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview, smart_category, is_seen, mailbox_path, is_deleted, sent_at) VALUES
    ('m1', 'thr_m1', 'acc-n1', 'x@example.com', 'S m1', 'p', 'personal', 0, 'INBOX', 0, 100),
    ('m2', 'thr_m2', 'acc-n1', 'x@example.com', 'S m2', 'p', 'personal', 0, 'INBOX', 0, 101),
    ('m3', 'thr_m3', 'acc-n1', 'x@example.com', 'S m3', 'p', 'personal', 0, 'INBOX', 0, 102),
    ('m4', 'thr_m4', 'acc-n2', 'x@example.com', 'S m4', 'p', 'personal', 0, 'INBOX', 0, 103),
    ('m5', 'thr_m5', 'acc-n2', 'x@example.com', 'S m5', 'p', 'personal', 0, 'INBOX', 0, 104),
    ('m6', 'thr_m6', 'acc-n3', 'x@example.com', 'S m6', 'p', 'personal', 0, 'INBOX', 0, 105),
    ('m7', 'thr_m7', 'acc-n1', 'x@example.com', 'S m7', 'p', 'personal', 0, 'INBOX', 0, 106),
    ('b1', 'thr_b1', 'acc-n1', 'x@example.com', 'S b1', 'p', 'personal', 0, 'INBOX', 0, 107),
    ('b2', 'thr_b2', 'acc-n1', 'x@example.com', 'S b2', 'p', 'personal', 0, 'INBOX', 0, 108),
    ('b3', 'thr_b3', 'acc-n1', 'x@example.com', 'S b3', 'p', 'personal', 0, 'INBOX', 0, 109),
    ('b4', 'thr_b4', 'acc-n1', 'x@example.com', 'S b4', 'p', 'personal', 0, 'INBOX', 1, 110),
    ('b5', 'thr_b5', 'acc-n1', 'x@example.com', 'S b5', 'p', 'personal', 0, 'Archive', 0, 111),
    ('b6', 'thr_b6', 'acc-n1', 'x@example.com', 'S b6', 'p', 'personal', 0, 'inbox', 0, 112);
-- b1 in INBOX; b2 in 'inbox' (NOCASE); b3 and b6 have no membership (their own path INBOX / inbox); b4 is deleted;
-- b5 is only in Archive.
INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
    ('acc-n1', 'INBOX', 1, 1, 'b1'), ('acc-n1', 'inbox', 1, 2, 'b2'), ('acc-n1', 'INBOX', 1, 4, 'b4'),
    ('acc-n1', 'Archive', 1, 5, 'b5'), ('acc-n1', 'INBOX', 1, 11, 'm1'), ('acc-n2', 'INBOX', 1, 14, 'm4');

-- Two Node messages link m1 (n-005 is the lower); acc-n2's n-001 is another account's key.
INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state) VALUES
    ('acc-n1', 'n-010', 'm1', 'complete'), ('acc-n1', 'n-005', 'm1', 'complete'), ('acc-n1', 'n-002', 'm2', 'complete'),
    ('acc-n1', 'n-003', 'm3', 'pending'), ('acc-n1', 'n-001', 'm7', 'complete'), ('acc-n2', 'n-001', 'm4', 'complete'),
    ('acc-n2', 'N-020', 'm5', 'failed');

-- The intent journal, in updated_at order (its stamp triggers lift an older updated_at to the newest).
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000001', 'acc-n1', 'archive', 'node', 'admitted', 'm1', NULL, 10, 10, '10000000-0000-4000-8000-000000000001', NULL, 'Archive', NULL, 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000002', 'acc-n1', 'mark_read', 'node', 'uncertain', 'm2', NULL, 11, 11, '10000000-0000-4000-8000-000000000002', NULL, NULL, NULL, 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000003', 'acc-n1', 'flag', 'node', 'confirmed', 'm1', NULL, 12, 12, '10000000-0000-4000-8000-000000000003', NULL, NULL, NULL, 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000004', 'acc-n1', 'delete', 'direct', 'dispatching', 'm3', NULL, 13, 13, NULL, NULL, NULL, NULL, 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000005', 'acc-n1', 'send', NULL, 'pending', NULL, 'd1', 14, 14, NULL, 'h1', NULL, NULL, 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000006', 'acc-n1', 'send', 'node', 'failed', NULL, 'd1', 15, 20, '10000000-0000-4000-8000-000000000006', 'h2', NULL, NULL, 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000007', 'acc-n1', 'send', 'node', 'unconfirmed', NULL, 'd2', 16, 21, '10000000-0000-4000-8000-000000000007', NULL, NULL, NULL, 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000008', 'acc-n1', 'send', 'node', 'unconfirmed_after_removal', NULL, 'd3', 17, 21, '10000000-0000-4000-8000-000000000008', NULL, NULL, NULL, 1, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason, first_deferred_at) VALUES ('00000000-0000-4000-8000-000000000009', 'acc-n2', 'send', 'direct', 'failed', NULL, 'd4', 18, 21, NULL, NULL, NULL, NULL, 0, 1, 'mail_server_unreachable', 18.5);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason, first_deferred_at, deferral_due_at, next_attempt_at) VALUES ('00000000-0000-4000-8000-000000000010', 'acc-n2', 'mark_unread', NULL, 'pending', 'm4', NULL, 19, 22, NULL, NULL, NULL, NULL, 0, 2, 'mail_server_unreachable', 19.25, 30, 31);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000011', 'acc-n2', 'move', NULL, 'pending', 'm5', NULL, 20, 23, NULL, NULL, 'Folder', NULL, 0, 1, 'google_unreachable');
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000012', 'acc-n2', 'credential_push', NULL, 'pending', NULL, NULL, 21, 24, NULL, NULL, NULL, NULL, 0, 1, 'sign_in_refused_for_now');
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000013', 'acc-n3', 'archive', NULL, 'pending', 'm6', NULL, 22, 25, NULL, NULL, 'Archive', NULL, 0, 1, 'sign_in_refused_for_now');
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000014', 'acc-n1', 'archive', NULL, 'pending', 'm7', NULL, 23, 26, NULL, NULL, NULL, NULL, 0, 1, 'mail_server_unreachable');
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000015', 'acc-d', 'send', 'direct', 'confirmed', NULL, 'd5', 24, 27, NULL, NULL, NULL, NULL, 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason, send_later_base_revision, send_later_carries_markdown) VALUES ('00000000-0000-4000-8000-000000000016', 'acc-n1', 'save_draft', NULL, 'pending', NULL, 'd1', 25, 28, NULL, NULL, NULL, NULL, 0, 0, NULL, '7', 1);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000017', 'acc-n1', 'send', 'node', 'admitted', NULL, 'd1', 26, 29, '10000000-0000-4000-8000-000000000017', 'h3', NULL, '3', 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000018', 'acc-n1', 'mark_read', 'node', 'admitted', 'm1', NULL, 27, 30, '10000000-0000-4000-8000-000000000018', NULL, NULL, NULL, 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000019', 'acc-n2', 'mark_read', 'node', 'uncertain', 'm4', NULL, 28, 30, '10000000-0000-4000-8000-000000000019', NULL, NULL, NULL, 0, 0, NULL);
INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, draft_id, created_at, updated_at, idempotency_key, content_hash, archive_mailbox, send_revision, reported, deferral_count, deferral_reason) VALUES ('00000000-0000-4000-8000-000000000020', 'acc-n1', 'send', 'node', 'failed', NULL, 'd6', 29, 30.25, '10000000-0000-4000-8000-000000000020', NULL, NULL, NULL, 0, 0, NULL);

-- Bulk jobs: job-2 is the oldest; job-0 and job-1 tie on created_at (job ID breaks it). Hidden rows go in out of ID
-- order, so rowid order shows.
INSERT INTO node_bulk_jobs (job_id, account_id, mailbox_path, payload, due_at, scheduled, created_at) VALUES
    ('job-1', 'acc-n1', 'INBOX', X'7B2261223A317D', 100, 0, 10),
    ('job-2', 'acc-n1', 'Archive', X'00FF', 200.5, 1, 5),
    ('job-0', 'acc-n2', 'Spam', X'01', 300, 0, 10);
INSERT INTO node_bulk_hidden (job_id, message_id, conversation_key) VALUES
    ('job-1', 'b5', 'thr_b5'), ('job-1', 'b1', 'thr_b1'), ('job-1', 'b4', 'thr_b4'), ('job-1', 'b3', 'thr_b3'),
    ('job-1', 'b2', 'thr_b2'), ('job-1', 'b6', 'message_b6'), ('job-1', 'gone', 'thr_gone'),
    ('job-2', 'b5', 'thr_b5'), ('job-2', 'b1', 'thr_b1');

-- Node send intents: acc-n1's three unresolved have their exact bytes (k-c is applied); acc-n2's is a legacy hash-only
-- reservation and acc-n3's bytes don't match their hash (unresolvedNodeSends refuses both).
INSERT INTO node_send_intents (account_id, source_generation, idempotency_key, canonical_operation_sha256, state, created_at, updated_at, canonical_operation) VALUES
    ('acc-n1', 4, 'k-a', X'8DB66EA7CD9C5DB3A509B05489FA57E6BD3B6008017CD7B6C350824FEDE44007', 'reserved', 1, 1, X'7B226F70223A2261227D'),
    ('acc-n1', 4, 'k-c', X'8DB66EA7CD9C5DB3A509B05489FA57E6BD3B6008017CD7B6C350824FEDE44007', 'applied', 1.5, 1.5, X'7B226F70223A2261227D'),
    ('acc-n1', 4, 'k-d', X'C401CDEE14496EF7373DEE1F7623664150B9C498ABE9F1400465195DA2AD93C4', 'uncertain', 2, 2, X'7B226F70223A2264227D'),
    ('acc-n1', 3, 'k-b', X'826A3D72C9E2EBB4563DDBC4EA99BF86DB8D3D8270B6B5147F974EB28497004D', 'pending', 2, 2, X'7B226F70223A2262227D'),
    ('acc-n2', 2, 'k-e', X'C49FEA7425FA7F8699897A97C159C6690267D9003BB78C53FAFA8FC15C325D84', 'reserved', 1, 1, NULL),
    ('acc-n3', 0, 'k-f', X'D9298A10D1B0735837DC4BD85DAC641B0F3CEF27A47E5D53A54F2F3F5B2FCFFA', 'pending', 1, 1, X'7B226F70223A2266227D');

INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES
    ('req_1', '{"id":"req_1","status":"approved","deliveryOperationID":"00000000-0000-4000-8000-000000000017"}', 'acc-n1', 'account'),
    ('req_2', '{"id":"req_2","status":"approved"}', 'acc-n1', 'account'),
    ('req_0', '{"id":"req_0","status":"approved","deliveryOperationID":"op-other"}', 'acc-n2', 'account'),
    ('req_3', '{"id":"req_3","status":"sent","deliveryOperationID":"00000000-0000-4000-8000-000000000006"}', 'acc-n1', 'account'),
    ('req_4', '{"id":"req_4","status":"pending"}', NULL, 'ambiguous');

