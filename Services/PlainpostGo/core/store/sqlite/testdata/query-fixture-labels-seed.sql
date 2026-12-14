-- The label query fixture (P5-r3): rows of moved tables that both the Swift app DB
-- (Tests/PlainpostDBTests/CoreLabelQueryFixtureTests.swift, after query-fixture-labels-app.sql) and the core
-- (query_labels_test.go) load. Swift dumps its label, rule-bookkeeping and Auto Done reads' answers to
-- query-fixture-labels-expected.json; the core's reads must answer the same. Times are whole seconds.
--
-- Accounts (app DB): acc-a (address Me@A.example), acc-b. acc-a marks "Deleted Messages" \Trash, so its unmarked
-- "Trash" is an ordinary folder; acc-b marks nothing, so "[Gmail]/Bin" is Trash by name.

INSERT INTO mailboxes (id, account_id, name, path, special_use, is_selectable) VALUES
    ('mb-a-inbox', 'acc-a', 'INBOX', 'INBOX', NULL, 1),
    ('mb-a-archive', 'acc-a', 'Archive', 'Archive', '\Archive', 1),
    ('mb-a-deleted', 'acc-a', 'Deleted Messages', 'Deleted Messages', '\Trash', 1),
    ('mb-a-trash', 'acc-a', 'Trash', 'Trash', NULL, 1),
    ('mb-a-junk', 'acc-a', 'Junk', 'Junk', '\Junk', 1),
    ('mb-b-inbox', 'acc-b', 'INBOX', 'INBOX', NULL, 1),
    ('mb-b-bin', 'acc-b', 'Bin', '[Gmail]/Bin', NULL, 1),
    ('mb-b-spam', 'acc-b', 'Spam', '[Gmail]/Spam', NULL, 1);

INSERT INTO mail_labels (id, title, normalized_title, description, smart_inbox_enabled, scope_account_id, created_at, updated_at, synced, auto_done, auto_done_since) VALUES
    ('g-trips', 'Trips', 'trips', 'Travel plans', 1, NULL, 1600000000, 1600000100, 1, 0, NULL),
    ('g-promo', 'Promo', 'promo', 'Offers', 1, NULL, 1600000000, 1600000200, 0, 1, NULL),
    ('g-later', 'Later', 'later', 'Turned on later', 1, NULL, 1600000000, 1600000300, 1, 1, NULL),
    ('g-zeta', 'zeta', 'zeta', '', 0, NULL, 1600000000, 1600000400, 0, 0, NULL),
    ('a-work', 'Work', 'work', 'Work mail', 0, 'acc-a', 1600000000, 1600000500, 1, 0, NULL),
    ('a-apple', 'apple', 'apple', '', 1, 'acc-a', 1600000000, 1600000600, 0, 0, NULL),
    ('a-trips', 'TRIPS', 'trips', 'Same title as g-trips', 0, 'acc-a', 1600000000, 1600000700, 0, 0, NULL),
    ('b-bills', 'Bills', 'bills', '', 1, 'acc-b', 1600000000, 1600000800, 1, 0, NULL);
-- Turning Auto Done on stamps auto_done_since with the wall clock (a trigger); the fixture's times are fixed.
UPDATE mail_labels SET auto_done_since = 1700000000 WHERE id = 'g-promo';
UPDATE mail_labels SET auto_done_since = 1800000000 WHERE id = 'g-later';

INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES
    ('thr_b9', 'acc-b', 'orphan', 'x@example.com');

INSERT INTO messages (id, thread_id, account_id, from_email, from_display_name, subject, preview, body_text, body_html,
    smart_category, labels_json, is_seen, is_flagged, mailbox_path, is_deleted, sent_at, rfc_message_id, in_reply_to,
    references_json, reply_to_email, to_emails, cc_emails) VALUES
    -- acc-a. thr_1: the account wrote in it (m02).
    ('m01', 'thr_1', 'acc-a', 'alice@example.com', ' Alice ', 'Plan', 'plan', 'Plan body', '<p>Plan</p>', 'personal', '["Trips"]', 0, 1, 'INBOX', 0, 1700000100, ' <m01@x> ', NULL, '[]', ' reply@example.com ', 'me@a.example', 'cc@example.com'),
    ('m02', 'thr_1', 'acc-a', 'ME@a.example', NULL, 'Re: Plan', 'ok', '', '', 'personal', '[]', 1, 0, 'Sent', 0, 1700000200, '<m02@x>', '<m01@x>', '["<m01@x>"]', NULL, 'alice@example.com', ''),
    -- thr_2: a newsletter conversation, Promo by Smart Inbox.
    ('m03', 'thr_2', 'acc-a', 'news@paper.example', 'Paper', 'Weekly', 'news', 'news body', NULL, 'newsletter', '["Promo"]', 0, 0, 'INBOX', 0, 1700000300, '<m03@x>', NULL, '[]', NULL, 'me@a.example', ''),
    ('m04', 'thr_2', 'acc-a', 'news@paper.example', NULL, 'Weekly 2', 'news', 'news body 2', NULL, 'newsletter', '["Promo"]', 1, 0, 'INBOX', 0, 1700000400, '<m04@x>', NULL, '[]', NULL, 'me@a.example' || char(10) || 'other@a.example', ''),
    -- A sender pinned to Important.
    ('m05', NULL, 'acc-a', ' vip@Example.com ', NULL, 'VIP', 'vip', 'vip', NULL, 'newsletter', '[]', 0, 0, 'INBOX', 0, 1700000500, '<m05@x>', NULL, '[]', NULL, 'me@a.example', ''),
    -- Trash and Junk: the legacy unmarked Trash (ordinary here), the marked Trash, Junk, a copy in the Inbox and Junk.
    ('m06', NULL, 'acc-a', 'old@example.com', NULL, 'Old', 'old', 'old', NULL, 'personal', '[]', 1, 0, 'Trash', 0, 1700000600, '<m06@x>', NULL, '[]', NULL, 'me@a.example', ''),
    ('m07', NULL, 'acc-a', 'old@example.com', NULL, 'Deleted', 'gone', 'gone', NULL, 'personal', '[]', 1, 0, 'Deleted Messages', 0, 1700000700, '<m07@x>', NULL, '[]', NULL, 'me@a.example', ''),
    ('m08', NULL, 'acc-a', 'spam@example.com', NULL, 'Spam', 'spam', 'spam', NULL, 'personal', '[]', 0, 0, 'Junk', 0, 1700000800, '<m08@x>', NULL, '[]', NULL, 'me@a.example', ''),
    ('m09', NULL, 'acc-a', 'both@example.com', NULL, 'Both', 'both', 'both', NULL, 'personal', '[]', 0, 0, 'INBOX', 0, 1700000900, '<m09@x>', NULL, '[]', NULL, 'me@a.example', ''),
    -- Deleted, then no date, then a tie on the date with m12.
    ('m10', NULL, 'acc-a', 'deleted@example.com', NULL, 'Deleted row', 'x', 'x', NULL, 'personal', '[]', 0, 0, 'INBOX', 1, 1700001000, '<m10@x>', NULL, '[]', NULL, 'me@a.example', ''),
    ('m11', NULL, 'acc-a', 'nodate@example.com', NULL, 'No date', 'nodate', '', NULL, 'personal', '[]', 0, 0, 'INBOX', 0, NULL, NULL, NULL, '[]', NULL, '', ''),
    ('m12', NULL, 'acc-a', 'tie@example.com', NULL, 'Tie', 'tie', 'tie', NULL, 'personal', '[]', 0, 0, 'INBOX', 0, 1700001200, '<m12@x>', NULL, '[]', NULL, 'me@a.example', ''),
    -- A blank account: the membership says acc-a.
    ('m13', NULL, '  ', 'blank@example.com', NULL, 'Blank account', 'blank', 'blank', NULL, 'personal', '[]', 0, 0, 'INBOX', 0, 1700001200, '<m13@x>', NULL, '[]', NULL, 'me@a.example', ''),
    -- acc-b. Bin is Trash by name; Spam is Junk by path.
    ('n01', NULL, 'acc-b', 'carol@example.com', NULL, 'Hello', 'hi', 'hi', NULL, 'personal', '["Bills"]', 0, 0, 'INBOX', 0, 1700000150, '<n01@x>', NULL, '[]', NULL, 'b@example.com', ''),
    ('n02', NULL, 'acc-b', 'carol@example.com', NULL, 'Binned', 'bin', 'bin', NULL, 'personal', '[]', 0, 0, '[Gmail]/Bin', 0, 1700000250, '<n02@x>', NULL, '[]', NULL, 'b@example.com', ''),
    ('n03', NULL, 'acc-b', 'junk@example.com', NULL, 'Junk', 'junk', 'junk', NULL, 'personal', '[]', 0, 0, '[Gmail]/Spam', 0, 1700000350, '<n03@x>', NULL, '[]', NULL, 'b@example.com', ''),
    -- No account and no membership: its thread's account.
    ('n04', 'thr_b9', NULL, 'x@example.com', NULL, 'Orphan', 'orphan', 'orphan', NULL, 'personal', '[]', 0, 0, 'Trash', 0, 1700000450, '<n04@x>', NULL, '[]', NULL, '', '');

INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
    ('acc-a', 'INBOX', 1, 1, 'm01'),
    ('acc-a', 'Archive', 1, 1, 'm01'),
    ('acc-a', 'Sent', 1, 2, 'm02'),
    ('acc-a', 'INBOX', 1, 3, 'm03'),
    ('acc-a', 'INBOX', 1, 4, 'm04'),
    ('acc-a', 'INBOX', 1, 5, 'm05'),
    ('acc-a', 'Trash', 1, 6, 'm06'),
    ('acc-a', 'Deleted Messages', 1, 7, 'm07'),
    ('acc-a', 'Junk', 1, 8, 'm08'),
    ('acc-a', 'INBOX', 1, 9, 'm09'),
    ('acc-a', 'Junk', 1, 9, 'm09'),
    ('acc-a', 'INBOX', 1, 10, 'm10'),
    ('acc-a', 'INBOX', 1, 11, 'm11'),
    ('acc-a', 'INBOX', 1, 12, 'm12'),
    ('acc-a', 'INBOX', 1, 13, 'm13'),
    ('acc-b', 'INBOX', 1, 1, 'n01'),
    ('acc-b', '[Gmail]/Bin', 1, 2, 'n02'),
    ('acc-b', '[Gmail]/Spam', 1, 3, 'n03');

INSERT INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at) VALUES
    ('m01', 'g-trips', 'user', '', 1700000110),
    ('m01', 'g-trips', 'rule', 'rule_1', 1700000120),
    ('m01', 'a-work', 'rule', 'rule_2', 1700000130),
    ('m01', 'g-promo', 'smartInbox', '', 1700000140),
    ('m03', 'g-promo', 'smartInbox', '', 1700000310),
    ('m04', 'g-promo', 'smartInbox', '', 1700000410),
    ('m05', 'g-promo', 'smartInbox', '', 1700000510),
    ('m09', 'g-later', 'smartInbox', '', 1700000910),
    ('m12', 'a-apple', 'user', '', 1700001210),
    ('m12', 'g-promo', 'rule', 'rule_1', 1700001220),
    ('n01', 'b-bills', 'user', '', 1700000160),
    ('n01', 'g-promo', 'smartInbox', '', 1700000170);

INSERT INTO message_label_exclusions (message_id, label_id, created_at) VALUES
    ('m04', 'g-promo', 1700000420),
    ('m12', 'g-trips', 1700001230),
    ('n01', 'g-trips', 1700000180);

INSERT INTO auto_done_log (message_id, label_id, account_id, done_at) VALUES
    ('m03', 'g-promo', 'acc-a', 1700003000),
    ('n01', 'g-promo', 'acc-b', 1700003100);

INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at, released_at) VALUES
    ('m03', 'acc-a', 'skipInbox', '["rule_1"]', 1700000320, NULL),
    ('m04', 'acc-a', 'skipInbox', '["rule_1"]', 1700000420, 1700000450),
    ('m04', 'acc-a', 'markAsRead', '["rule_1"]', 1700000420, NULL),
    ('n01', 'acc-b', 'moveToJunk', '["rule_2"]', 1700000170, NULL);

INSERT INTO mail_rule_run_items (run_id, ordinal, message_id, account_id, actions_json, job_ids_json, state) VALUES
    ('run-1', 0, 'm01', 'acc-a', '["skipInbox"]', '["job-1"]', 'pending'),
    ('run-1', 1, 'm03', 'acc-a', '["skipInbox","markAsRead"]', '["job-2","job-3"]', 'enqueued'),
    ('run-1', 2, 'm04', 'acc-a', '["moveToJunk"]', '[]', 'failed'),
    ('run-1', 3, 'm05', 'acc-a', '["skipInbox"]', '["job-4"]', 'completed'),
    ('run-1', 4, 'm09', 'acc-a', '["skipInbox"]', '["job-5"]', 'cancelled'),
    ('run-1', 5, 'n01', 'acc-b', '["moveToJunk"]', '[]', 'node'),
    ('run-1', 6, 'n03', 'acc-b', '["moveToJunk"]', '["job-6", "job-gone"]', 'enqueued');
