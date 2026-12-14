-- The AI-input fixture (P5-r6): Smart Inbox inputs and label state, the AI conversation reference, Ask Mail's
-- knowledge filters, the account's and a conversation's messages, and the Auto Draft candidates, facts and markers.
-- A copy of query-fixture-rows-seed.sql (P5-r1) with the AI inputs' own cases appended, so the fixtures change
-- independently. Tests/PlainpostDBTests/CoreAIInputsQueryFixtureTests.swift loaded it into a Swift app DB and dumped
-- what today's Swift SQL answered to query-fixture-ai-expected.json; core/ffi's TestAIReadsMatchSwiftStoreThroughTheABI
-- loads it into a core and must give the same through Call.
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

-- The rows' own cases.
-- Legacy owners: x1 has no owner column and copies in two accounts (ambiguous); x2 has no owner column, no copy, and
-- acc-b's thread; x3 is acc-b's by its column but has a copy only in acc-a.
INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES
    ('thr_x2', 'acc-b', 'legacy', 'quinn@example.com');
INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview, smart_category, is_seen, mailbox_path,
    is_deleted, sent_at, rfc_message_id) VALUES
    ('x1', 'thr_t1', NULL, 'quinn@example.com', 'Two owners', 'x', 'personal', 0, 'INBOX', 0, 1700003000, '<x1@x>'),
    ('x2', 'thr_x2', NULL, 'quinn@example.com', 'Thread owner only', 'x', 'personal', 1, 'Archive', 0, 1700003100, NULL),
    ('x3', 'thr_b2', 'acc-b', 'quinn@example.com', 'Copy elsewhere', 'x', 'personal', 0, 'Archive', 0, NULL, '<b1@x>'),
    ('x4', 'thr_b1', 'acc-b', 'carol@example.com', 'Same Message-ID, deleted', 'x', 'personal', 0, 'INBOX', 1, 1700003300,
        '<b1@x>');

-- Duplicates and local copies: b1 delivered twice into acc-b's INBOX (uid 60), a2 and a4 with local (negative) uids
-- in Archive at uid_validity 0, a16 also in a folder flagged \Inbox, x1 in both accounts.
INSERT INTO mailboxes (id, account_id, name, path, special_use, is_selectable) VALUES
    ('mbx-b-prio', 'acc-b', 'Priority', 'Priority', '\INBOX', 1),
    ('mbx-a-lower', 'acc-a', 'archive', 'archive', NULL, 1);
INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags, internal_date) VALUES
    ('acc-b', 'INBOX', 7, 60, 'b1', '', 1700000140),
    ('acc-b', 'INBOX', 0, -2, 'b1', '', NULL),
    ('acc-a', 'Archive', 0, -1, 'a2', '\Seen', NULL),
    ('acc-a', 'archive', 0, -3, 'a4', '', NULL),
    ('acc-b', 'Priority', 7, 40, 'b4', '', NULL),
    ('acc-a', 'INBOX', 1, 30, 'x1', '', 1700002990),
    ('acc-b', 'Archive', 7, 31, 'x1', '', NULL),
    ('acc-a', 'Archive', 1, 33, 'x3', '', NULL);
UPDATE mailbox_messages SET internal_date = 1700000090 WHERE message_id = 'a1' AND mailbox_path = 'INBOX';
UPDATE mailbox_messages SET internal_date = 1700000700 WHERE message_id = 'a6' AND mailbox_path = 'INBOX';
-- A clock ahead of the host's: the arrival is later than now in the fixture's alert reads.
UPDATE mailbox_messages SET internal_date = 1800000000 WHERE message_id = 'n2';

-- Valid attachments with real digests on a16: a 70000-byte image (past the 64 KiB inline limit), a 6-byte image
-- that names a Content-ID, and a 2-byte text part. And x2 with a large image typed in upper case (an inline image
-- matches any case; its stored metadata is invalid).
INSERT INTO incoming_message_attachments (message_id, part_path, ordinal, filename, mime_type, byte_count, sha256, payload, content_id) VALUES
    ('a16', '2', 0, 'big.png', 'image/png', 70000, 'f51b279903037b37ea1828a1021499995718d38016cad6c0da30962a41be052f', zeroblob(70000), NULL),
    ('a16', '3', 1, 'dot.gif', 'image/gif', 6, 'b0f66adc83641586656866813fd9dd0b8ebb63796075661ba45d1aa8089e1d44', zeroblob(6), '<dot@x>'),
    ('a16', '4', 2, 'note.txt', 'text/plain', 2, '96a296d224f285c67bee93c30f8a309157f0daa35dc5b87e410b78630a09cfc7', zeroblob(2), ''),
    ('x2', '2', 0, 'huge.jpg', 'IMAGE/JPEG', 70000, 'f51b279903037b37ea1828a1021499995718d38016cad6c0da30962a41be052f', zeroblob(70000), NULL);

INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES
    ('a1', 1, 1700000100),
    ('b1', 0, 1700000150);

-- The AI inputs' own cases.
-- Trash and Junk: acc-a marks \Trash and has an unmarked "Junk"; acc-b marks \Junk; acc-n marks no Trash, so its
-- "Deleted Items" is Trash by name; acc-a's "Old Trash" isn't (acc-a marks its own). Recent mail for Auto Drafts and
-- Smart Inbox: r1–r9 between 1700090000 and 1700100000; long and HTML-only bodies; drafts that reply.
INSERT INTO mailboxes (id, account_id, name, path, special_use, is_selectable) VALUES
    ('mbx-a-trash', 'acc-a', 'Bin', 'Bin', '\Trash', 1),
    ('mbx-a-junk', 'acc-a', 'Junk', 'Junk', NULL, 1),
    ('mbx-a-oldtrash', 'acc-a', 'Old Trash', 'Old Trash', NULL, 1),
    ('mbx-b-spam', 'acc-b', 'Spam', '[Gmail]/Spam', '\Junk', 1),
    ('mbx-n-deleted', 'acc-n', 'Deleted Items', 'Deleted Items', NULL, 1);
INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES
    ('thr_r1', 'acc-a', 'need an answer', 'rob@example.com'),
    ('thr_r5', 'acc-b', 'sign this', 'sam@example.com'),
    ('thr_nobody', '', 'nobody', ''),
    ('thr_other', 'acc-b', 'other', '');
INSERT INTO messages (id, thread_id, account_id, from_email, from_display_name, subject, preview, body_text, body_html,
    smart_category, smart_priority, smart_requires_action, smart_confidence, labels_json, is_seen, is_flagged,
    mailbox_path, is_deleted, sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email, to_emails,
    cc_emails, bcc_emails, list_unsubscribe_json) VALUES
    ('t1', 'thr_t1', 'acc-a', 'spam@example.com', 'Spammer', 'Win', 'win', 'Bin body', NULL,
        'promotion', 'low', 0, NULL, '[]', 0, 0, 'Bin', 0, 1700004000, '<t1@x>', NULL, '[]', NULL, 'a@example.com', '', '', NULL),
    ('t2', 'thr_b2', 'acc-b', 'junk@example.com', NULL, 'Cheap', 'cheap', 'Spam body', NULL,
        'promotion', 'low', 0, NULL, '[]', 1, 0, '[Gmail]/Spam', 0, 1700004100, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('t3', 'thr_n1', 'acc-n', 'gone@example.com', NULL, 'Deleted item', 'del', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 0, 'Deleted Items', 0, 1700004200, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('t4', 'thr_t1', 'acc-a', 'keep@example.com', NULL, 'Old trash folder', 'old', '', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 0, 'Old Trash', 0, 1700004300, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('t5', 'thr_t1', 'acc-a', 'junkish@example.com', NULL, 'Unmarked junk', 'junk', '', NULL,
        'promotion', 'normal', 0, NULL, '[]', 0, 0, 'Junk', 0, 1700004400, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('r1', 'thr_r1', 'acc-a', 'Rob@Example.com', 'Rob O''Neil', 'Need an answer', 'Can you reply?', 'Please reply by Friday.', NULL,
        'personal', 'high', 1, 0.9, '["Work"]', 0, 1, 'INBOX', 0, 1700099000, '<r1@x>', NULL, '[]', NULL,
        'a@example.com
second@example.com', 'cc1@example.com
', '', NULL),
    ('r2', 'thr_r1', 'acc-a', 'rob@example.com', 'Rob', 'Re: Need an answer', 'Still waiting', '  
	 ', '<html><body><p>Still <b>waiting</b> for you</p></body></html>',
        'personal', 'normal', 1, NULL, '[]', 0, 0, 'INBOX', 0, 1700099500, '<r2@x>', '<r1@x>', '["<r1@x>"]', NULL,
        'a@example.com', '', '', NULL),
    ('r3', 'thr_r3', 'acc-a', 'a@example.com', NULL, 'From myself', 'self', 'I wrote this', NULL,
        'personal', 'normal', 1, NULL, '[]', 1, 0, 'INBOX', 0, 1700098000, '<r3@x>', NULL, '[]', NULL, 'a@example.com', '', '', NULL),
    ('r4', 'thr_r4', 'acc-a', 'list@example.com', NULL, 'List mail', 'list', 'Unsubscribe below', NULL,
        'newsletter', 'normal', 1, NULL, '[]', 0, 0, 'INBOX', 0, 1700097000, '<r4@x>', NULL, '[]', NULL, '', '', '',
        '{"mailto":"mailto:off@example.com","oneClick":false}'),
    ('r5', 'thr_r5', 'acc-b', 'SAM@example.com', NULL, 'Sign this', 'sign', 'Sign the contract', NULL,
        'personal', 'high', 1, NULL, '[]', 0, 0, 'INBOX', 0, 1700096000, '<r5@x>', NULL, '[]', NULL, 'b@example.com', '', '', NULL),
    ('r6', 'thr_r6', 'acc-a', 'empty@example.com', NULL, '', '', '', '',
        'personal', 'normal', 1, NULL, '[]', 0, 0, 'INBOX', 0, 1700095000, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('r7', 'thr_r7', 'acc-a', 'arch@example.com', NULL, 'Archived ask', 'arch', 'Body', NULL,
        'personal', 'normal', 1, NULL, '[]', 0, 0, 'Archive', 0, 1700094000, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('r8', 'thr_r8', 'acc-a', 'old@example.com', NULL, 'Old ask', 'old', 'Body', NULL,
        'personal', 'normal', 1, NULL, '[]', 0, 0, 'INBOX', 0, 1700000050, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('r9', 'thr_r9', 'acc-a', 'held@example.com', NULL, 'Held by a rule', 'held', 'Body', NULL,
        'personal', 'normal', 1, NULL, '[]', 0, 0, 'INBOX', 0, 1700093000, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('r10', 'thr_r10', 'acc-a', 'gone@example.com', NULL, 'Deleted ask', 'gone', 'Body', NULL,
        'personal', 'normal', 1, NULL, '[]', 0, 0, 'INBOX', 1, 1700092000, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('r11', 'thr_r11', 'acc-a', 'preview@example.com', NULL, 'Preview only', 'Only a preview', '', NULL,
        'personal', 'normal', 1, NULL, '[]', 0, 0, 'INBOX', 0, NULL, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('r12', 'thr_nobody', NULL, 'nobody@example.com', NULL, 'Nobody owns it', 'nobody', 'Body', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 0, 'INBOX', 0, 1700091000, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('r13', 'thr_other', 'acc-a', 'mixed@example.com', NULL, 'Thread of another account', 'mixed', 'Body', NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 0, 'INBOX', 0, 1700090500, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('long1', 'thr_long', 'acc-a', 'long@example.com', NULL, 'Long body', 'long', replace(hex(zeroblob(10000)), '00', 'ab'), NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 0, 'INBOX', 0, 1700090000, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('long2', 'thr_long', 'acc-a', 'long@example.com', NULL, 'Exactly at the cut', 'cut', replace(hex(zeroblob(16384)), '00', 'é'), NULL,
        'personal', 'normal', 0, NULL, '[]', 0, 0, 'INBOX', 0, 1700090100, NULL, NULL, '[]', NULL, '', '', '', NULL),
    ('long3', 'thr_long', 'acc-a', 'long@example.com', NULL, 'HTML only, long', 'html', '', '<p>' || replace(hex(zeroblob(40000)), '00', 'xy') || '</p>',
        'personal', 'normal', 0, NULL, '[]', 0, 0, 'INBOX', 0, 1700090200, NULL, NULL, '[]', NULL, '', '', '', NULL);
INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES
    ('acc-a', 'Bin', 1, 40, 't1', ''),
    ('acc-b', '[Gmail]/Spam', 7, 41, 't2', '\Seen'),
    ('acc-n', 'Deleted Items', 9, 42, 't3', ''),
    ('acc-a', 'Old Trash', 1, 43, 't4', ''),
    ('acc-a', 'Junk', 1, 44, 't5', ''),
    ('acc-a', 'INBOX', 1, 50, 'r1', '\Flagged'),
    ('acc-a', 'INBOX', 1, 51, 'r2', ''),
    ('acc-a', 'INBOX', 1, 52, 'r3', '\Seen'),
    ('acc-a', 'INBOX', 1, 53, 'r4', ''),
    ('acc-b', 'INBOX', 7, 54, 'r5', ''),
    ('acc-a', 'INBOX', 1, 55, 'r6', ''),
    ('acc-a', 'Archive', 1, 56, 'r7', ''),
    ('acc-a', 'INBOX', 1, 57, 'r8', ''),
    ('acc-a', 'INBOX', 1, 58, 'r9', ''),
    ('acc-a', 'INBOX', 1, 59, 'r10', ''),
    ('acc-a', 'INBOX', 1, 60, 'r11', ''),
    ('acc-b', 'INBOX', 7, 61, 'r12', ''),
    ('acc-a', 'INBOX', 1, 62, 'r13', ''),
    ('acc-a', 'INBOX', 1, 63, 'long1', ''),
    ('acc-a', 'INBOX', 1, 64, 'long2', ''),
    ('acc-a', 'INBOX', 1, 65, 'long3', '');
INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at, released_at) VALUES
    ('r9', 'acc-a', 'moveToJunk', '["rule-3"]', 1700093000, NULL);
INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES
    ('drf-user-1', '{"sourceThreadID":{"rawValue":"thr_r1"}}', 'acc-a', 'account'),
    ('drf-user-2', '{"inReplyTo":"<r5@x>"}', 'acc-b', 'account'),
    ('drf-user-3', '{"sourceThreadID":"thr_r4"}', 'acc-b', 'account'),
    ('drf_ai_job1', '{"sourceThreadID":{"rawValue":"thr_r6"}}', 'acc-a', 'account');
INSERT INTO mail_labels (id, title, normalized_title, description, smart_inbox_enabled, scope_account_id, created_at, updated_at) VALUES
    ('lbl-any', 'Any', 'any', 'Anything', 1, NULL, 1700000000, 1700000000),
    ('lbl-a', 'Only A', 'only a', 'A only', 1, 'acc-a', 1700000000, 1700000000),
    ('lbl-b', 'Only B', 'only b', 'B only', 1, 'acc-b', 1700000000, 1700000000);
INSERT INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at) VALUES
    ('r1', 'lbl-any', 'smartInbox', '', 1700099000),
    ('r1', 'lbl-a', 'smartInbox', '', 1700099000),
    ('r1', 'lbl-b', 'user', '', 1700099000),
    ('r1', 'lbl-any', 'smartInbox', 'other', 1700099000),
    ('r2', 'lbl-a', 'rule', 'rule-1', 1700099000);
INSERT INTO message_label_exclusions (message_id, label_id, created_at) VALUES
    ('r1', 'lbl-b', 1700099000),
    ('r2', 'lbl-any', 1700099000);
