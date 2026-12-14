-- The query fixture: rows of moved tables that both the Swift app DB (Tests/PlainpostUITests/
-- CoreStoreQueryFixtureTests.swift, after query-fixture-accounts.sql) and the core (query_crosscheck_test.go) load.
-- Swift dumps its store's answers to query-fixture-expected.json; the Go queries must give the same.
-- Times are whole seconds, so they survive Swift's Date round trip exactly.
--
-- Accounts: acc-a (Direct, explicit source), acc-b (Direct, no source row), acc-n (Sync Node, node mode).

INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at) VALUES
    ('acc-a', 'direct', NULL, NULL, NULL, NULL, 3, 1700000000),
    ('acc-n', 'node_backed', 'node', 'node1', 'LLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLL', 'imap:n@example.com', 1, 1700000000);

INSERT INTO mailboxes (id, account_id, name, path, special_use, is_selectable) VALUES
    ('mbx-a-inbox', 'acc-a', 'Inbox', 'INBOX', '\Inbox', 1),
    ('mbx-a-sent', 'acc-a', 'Sent', 'Sent', '\Sent', 1),
    ('mbx-a-archive', 'acc-a', 'Archive', 'Archive', '\Archive', 1),
    ('mbx-b-gmail', 'acc-b', '[Gmail]', '[Gmail]', NULL, 0),
    ('mbx-b-inbox', 'acc-b', 'Inbox', 'INBOX', NULL, 1),
    ('mbx-b-sent', 'acc-b', 'Sent Mail', '[Gmail]/Sent Mail', '\Sent', 1);

INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES
    ('thr_t1', 'acc-a', 'project plan', 'alice@example.com
a@example.com'),
    ('thr_t8', 'acc-a', 'orphan', ''),
    ('thr_b1', 'acc-b', 'hello', 'carol@example.com');

INSERT INTO messages (id, thread_id, account_id, from_email, from_display_name, subject, preview, body_text, body_html,
    smart_category, smart_priority, smart_requires_action, smart_confidence, labels_json, is_seen, mailbox_path,
    is_deleted, sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email, to_emails, cc_emails,
    bcc_emails, list_unsubscribe_json) VALUES
    ('a1', 'thr_t1', 'acc-a', 'alice@example.com', 'Alice', 'Project plan', 'Here is the plan', 'Plan body', '<p>Plan</p>',
        'personal', 'high', 1, 0.75, '["Work"]', 0, 'INBOX', 0, 1700000100, '<a1@x>', NULL, '[]', 'alice-reply@example.com',
        'a@example.com
bob@example.com', '', 'secret@example.com', '{"httpsURL":"https://u.example.com/x","mailto":"mailto:u@example.com","oneClick":true}'),
    ('a2', 'thr_t1', 'acc-a', 'a@example.com', NULL, 'Re: Project plan', 'Sounds good', 'Reply body', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'Sent', 0, 1700000200, '<a2@x>', '<a1@x>', '["<a1@x>"]', NULL,
        'alice@example.com', 'carol@example.com
', '', '{"httpsURL":"http://u.example.com/x","oneClick":true}'),
    ('a3', 'thr_t2', 'acc-a', ' dave@example.com ', '  ', 'Odd values', 'odd', '', '',
        'weird', 'urgent', 0, NULL, '[1,2]', 1, 'INBOX', 0, 1700000300, '  ', ' <x@y> ', 'not json', ' r@example.com ',
        ' x@example.com
  
y@example.com', '', '', 'broken'),
    ('a4', NULL, 'acc-a', 'erin@example.com', NULL, 'No thread, no date', 'none', '', NULL,
        'notification', 'low', 0, NULL, '[]', 0, 'INBOX', 0, NULL, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a5', 'thr_t3', 'acc-a', 'frank@example.com', NULL, 'Skipped by a rule', 'skip', '', NULL,
        'newsletter', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700000500, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a6', 'thr_t3', 'acc-a', 'frank@example.com', NULL, 'Released by a rule', 'released', '', NULL,
        'newsletter', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700000600, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a7', 'thr_t9', 'acc-a', 'gina@example.com', NULL, 'Deleted', 'gone', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 1, 1700000700, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a8', 'thr_t10', 'acc-a', 'hank@example.com', NULL, 'Hidden by a Node bulk job', 'hidden', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700000800, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a9', 'thr_t4', 'acc-a', 'billing@example.com', 'Billing', 'Invoice 42_% due', 'Your invoice', '', NULL,
        'receipt', 'normal', 0, 0.5, '["Bills","Paid"]', 1, 'INBOX', 0, 1700000900, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a10', 'thr_uid_1', 'acc-a', 'ivan@example.com', NULL, 'Re: Lunch plans', 'lunch?', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700001000, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a11', 'thr_uid_2', 'acc-a', 'ivan@example.com', NULL, 'lunch plans', 'yes', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'INBOX', 0, 1700001100, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a12', 'thr_uid_3', 'acc-a', 'a@example.com', NULL, 'FWD: Lunch Plans', 'fwd', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'Sent', 0, 1700001200, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a13', 'thr_t5', 'acc-a', 'jill@example.com', NULL, 'Archived newest', 'arch', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'Archive', 0, 1700001300, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a14', 'thr_t5', 'acc-a', 'jill@example.com', NULL, 'Archived older', 'arch', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'Archive', 0, 1700001250, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a15', 'thr_t6', 'acc-a', 'kim@example.com', NULL, 'Archived, but its thread is in the Inbox', 'arch', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'Archive', 0, 1700001500, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a16', 'thr_t6', 'acc-a', 'kim@example.com', NULL, 'In the Inbox', 'inbox', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700001600, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a17', 'thr_t11', 'acc-a', 'a@example.com', NULL, 'Still sending', 'sending', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'Sent', 0, 1700001700, '<draft-1@plainpost.local>', NULL, '[]', NULL, '', '', '', NULL),
    ('a18', 'thr_t12', 'acc-a', 'a@example.com', NULL, 'Sent and on the server', 'sent', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'Sent', 0, 1700001800, '<draft-2@plainpost.local>', NULL, '[]', NULL, '', '', '', NULL),
    ('a19', 'thr_t7', 'acc-a', 'a@example.com', NULL, 'Sent mail alone', 'sent', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'Archive', 0, 1700001900, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a20', 'thr_t13', NULL, 'lee@example.com', NULL, 'No owner column', 'legacy', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700002000, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a21', 'thr_t8', 'acc-a', 'mia@example.com', NULL, 'No membership', 'orphan', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700002100, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a22', NULL, 'acc-a', 'ned@example.com', NULL, 'Same time as a23', 'tie', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'INBOX', 0, 1700002200, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('a23', NULL, 'acc-a', 'ned@example.com', NULL, 'Same time as a22', 'tie', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700002200, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('b1', 'thr_b1', 'acc-b', 'carol@example.com', 'Carol', 'Hello', 'hi', 'Hi there', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700000150, '<b1@x>', NULL, '[]', NULL, 'b@example.com', '', '', NULL),
    ('b2', 'thr_b1', 'acc-b', 'b@example.com', NULL, 'Re: Hello', 'hey', 'Hey', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, '[Gmail]/Sent Mail', 0, 1700000250, '<b2@x>', '<b1@x>', '["<b1@x>"]', NULL, 'carol@example.com', '', 'boss@example.com', NULL),
    ('b3', 'thr_b2', 'acc-b', 'news@example.com', NULL, 'Weekly news', 'news', '', NULL,
        'newsletter', 'low', 0, NULL, '[]', 1, 'INBOX', 0, 1700000350, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('b4', 'thr_b3', 'acc-b', 'ops@example.com', NULL, 'Work item', 'work', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'Work', 0, 1700000450, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('b5', 'thr_b4', 'acc-b', 'ops@example.com', NULL, 'WORK item', 'work', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'WORK', 0, 1700000550, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('shared', 'thr_s1', 'acc-a', 'olga@example.com', NULL, 'Owned by A, filed in B', 'shared', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700000650, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('n1', 'thr_n1', 'acc-n', 'pat@example.com', NULL, 'Node one', 'n', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700000160, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('n2', 'thr_n2', 'acc-n', 'pat@example.com', NULL, 'Node two', 'n', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'INBOX', 0, 1700000260, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('n3', 'thr_n3', 'acc-n', 'pat@example.com', NULL, 'Node archived', 'n', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 'Archive', 0, 1700000360, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('n4', 'thr_n4', 'acc-n', 'n@example.com', NULL, 'Node sent', 'n', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 1, 'Sent', 0, 1700000460, NULL, NULL, '[]', NULL, '', '', '', NULL);

INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES
    ('acc-a', 'INBOX', 1, 1, 'a1', ''),
    ('acc-a', 'Sent', 1, 2, 'a2', '\Seen'),
    ('acc-a', 'inbox', 1, 3, 'a3', '\Seen'),
    ('acc-a', 'INBOX', 1, 4, 'a4', ''),
    ('acc-a', 'INBOX', 1, 5, 'a5', ''),
    ('acc-a', 'Archive', 1, 5, 'a5', ''),
    ('acc-a', 'INBOX', 1, 6, 'a6', ''),
    ('acc-a', 'INBOX', 1, 7, 'a7', ''),
    ('acc-a', 'INBOX', 1, 8, 'a8', ''),
    ('acc-a', 'INBOX', 1, 9, 'a9', '\Flagged \Seen'),
    ('acc-a', 'INBOX', 1, 10, 'a10', ''),
    ('acc-a', 'INBOX', 1, 11, 'a11', '\Seen'),
    ('acc-a', 'Sent', 1, 12, 'a12', '\Seen'),
    ('acc-a', 'Archive', 1, 13, 'a13', '\Seen'),
    ('acc-a', 'Archive', 1, 14, 'a14', '\Seen \Flagged'),
    ('acc-a', 'Archive', 1, 15, 'a15', '\Seen'),
    ('acc-a', 'INBOX', 1, 16, 'a16', ''),
    ('acc-a', 'Sent', 0, 0, 'a17', '\Seen'),
    ('acc-a', 'Sent', 1, 18, 'a18', '\Seen'),
    ('acc-a', 'Archive', 1, 19, 'a19', '\Seen'),
    ('acc-a', 'Sent', 1, 19, 'a19', '\Seen'),
    ('acc-a', 'INBOX', 1, 20, 'a20', ''),
    ('acc-a', 'INBOX', 1, 22, 'a22', '\Seen'),
    ('acc-a', 'INBOX', 1, 23, 'a23', ''),
    ('acc-b', 'INBOX', 7, 1, 'b1', '\Flagged'),
    ('acc-b', '[Gmail]/All Mail', 7, 1, 'b1', '\Flagged'),
    ('acc-b', '[Gmail]/Sent Mail', 7, 2, 'b2', '\Seen'),
    ('acc-b', 'INBOX', 7, 3, 'b3', '\Seen'),
    ('acc-b', '[Gmail]/All Mail', 7, 3, 'b3', '\Seen'),
    ('acc-b', 'Work', 7, 4, 'b4', ''),
    ('acc-b', 'WORK', 7, 5, 'b5', ''),
    ('acc-b', 'INBOX', 7, 6, 'shared', ''),
    ('acc-n', 'INBOX', 9, 1, 'n1', ''),
    ('acc-n', 'INBOX', 9, 2, 'n2', ''),
    ('acc-n', 'Archive', 9, 3, 'n3', ''),
    ('acc-n', 'Sent', 9, 4, 'n4', '\Seen');

INSERT INTO incoming_message_attachments (message_id, part_path, ordinal, filename, mime_type, byte_count, sha256, payload, content_id) VALUES
    ('a1', '2', 0, 'plan.pdf', 'application/pdf', 5, '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef', zeroblob(5), ''),
    ('a1', '3.1', 1, 'logo.png', NULL, 3, 'fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210', zeroblob(3), '<logo@x>'),
    ('a9', '2', 1, 'bad.pdf', 'application/pdf', 4, '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef', zeroblob(4), NULL);

INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at, released_at) VALUES
    ('a5', 'acc-a', 'skipInbox', '["rule-1"]', 1700000500, NULL),
    ('a6', 'acc-a', 'skipInbox', '["rule-1"]', 1700000600, 1700000700),
    ('a10', 'acc-a', 'markRead', '["rule-2"]', 1700001000, NULL);

INSERT INTO node_bulk_jobs (job_id, account_id, mailbox_path, payload, due_at, scheduled, created_at) VALUES
    ('job-1', 'acc-a', 'INBOX', x'00', 1700000800, 0, 1700000800);
INSERT INTO node_bulk_hidden (job_id, message_id, conversation_key) VALUES ('job-1', 'a8', 'thr_t10');

INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at) VALUES
    ('draft-1', 'h1', 'acc-a', 'submitting', 1700001700, 1700001700),
    ('draft-2', 'h2', 'acc-a', 'reserved', 1700001800, 1700001800);

INSERT INTO node_mirror_unread_counts (account_id, path_key, mailbox_path, node_id, logical_mailbox_id, is_inbox, server_unread, local_unread, read_at) VALUES
    ('acc-n', 'INBOX', 'INBOX', 'node1', 'LLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLL', 1, 40, 1, 1700000000),
    ('acc-n', 'Archive', 'Archive', 'node2', 'LLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLL', 0, 90, 0, 1700000000);
