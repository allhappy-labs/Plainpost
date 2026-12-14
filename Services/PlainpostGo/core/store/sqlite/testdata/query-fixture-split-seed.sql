-- The split query fixture (P5-T1): rows of moved tables that both the Swift app DB
-- (Tests/PlainpostDBTests/CoreSplitQueryFixtureTests.swift, after query-fixture-split-app.sql) and the core
-- (query_split_test.go) load. Swift dumps its split reads' answers, with the triage context its builder read, to
-- query-fixture-split-expected.json; the Go queries given that context must answer the same.
-- Times are whole seconds.
--
-- Accounts (app DB): acc-a (address Me@A.example), acc-b, acc-c. Splits, overrides and reminder returns live in the
-- app DB too: see the capture test.

INSERT INTO mail_labels (id, title, normalized_title, description, smart_inbox_enabled, created_at, updated_at, auto_done, auto_done_since) VALUES
    ('trips', 'Trips', 'trips', 'Travel plans', 1, 0, 0, 0, NULL),
    ('promo', 'Promo', 'promo', 'Offers', 1, 0, 0, 1, 1700000000),
    ('later', 'Later', 'later', 'Turned on later', 1, 0, 0, 1, 1800000000);
-- Turning Auto Done on stamps auto_done_since with the wall clock (a trigger); the fixture's times are fixed.
UPDATE mail_labels SET auto_done_since = 1700000000 WHERE id = 'promo';
UPDATE mail_labels SET auto_done_since = 1800000000 WHERE id = 'later';

INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview, smart_category, is_seen, mailbox_path,
    is_deleted, sent_at, rfc_message_id, to_emails, cc_emails) VALUES
    -- acc-a. thr_t1: the account wrote in it (a02, its address in another case), so it's Important.
    ('a01', 'thr_t1', 'acc-a', 'alice@example.com', 'Project plan', 'plan', 'newsletter', 0, 'INBOX', 0, 1700000100, '<a01@x>', 'me@a.example', ''),
    ('a02', 'thr_t1', 'acc-a', 'me@a.example', 'Re: Project plan', 'ok', 'personal', 1, 'Sent', 0, 1700000200, '<a02@x>', 'alice@example.com', ''),
    ('a03', 'thr_t1', 'acc-a', 'alice@example.com', 'Re: Project plan', 'thanks', 'personal', 1, 'INBOX', 0, 1700000300, '<a03@x>', 'me@a.example', ''),
    -- thr_t2: a newsletter conversation; a05 came back from Done (auto_done_log, still in the Inbox).
    ('a04', 'thr_t2', 'acc-a', 'news@paper.example', 'Weekly', 'news', 'newsletter', 0, 'INBOX', 0, 1700000400, '<a04@x>', 'me@a.example', ''),
    ('a05', 'thr_t2', 'acc-a', 'news@paper.example', 'Weekly 2', 'news', 'newsletter', 1, 'INBOX', 0, 1700000500, '<a05@x>', 'me@a.example', ''),
    ('a06', NULL, 'acc-a', 'alerts@bank.example', 'Sign-in', 'alert', 'security', 0, 'INBOX', 0, 1700000600, '<a06@x>', 'me@a.example', ''),
    ('a07', NULL, 'acc-a', 'shop@store.example', 'Receipt', 'paid', 'receipt', 0, 'INBOX', 0, 1700000700, '<a07@x>', 'me@a.example', ''),
    -- Overrides: a08's untrimmed, mixed-case sender is pinned to newsletters; a09 to Important; a10 to a removed split.
    ('a08', 'thr_t3', 'acc-a', ' Moved@Shop.TEST' || char(9), 'Sale', 'sale', 'personal', 0, 'INBOX', 0, 1700000800, '<a08@x>', 'me@a.example', ''),
    ('a09', NULL, 'acc-a', 'pinned@vip.example', 'VIP news', 'vip', 'newsletter', 0, 'INBOX', 0, 1700000900, '<a09@x>', 'me@a.example', ''),
    ('a10', NULL, 'acc-a', 'gone@old.example', 'Ping', 'ping', 'notification', 0, 'INBOX', 0, 1700001000, '<a10@x>', 'me@a.example', ''),
    -- The filter split: domain work.example and subject "budget".
    ('a11', 'thr_t4', 'acc-a', 'x@work.example', 'Budget Q3', 'numbers', 'personal', 0, 'INBOX', 0, 1700001100, '<a11@x>', 'me@a.example', ''),
    ('a12', 'thr_t4', 'acc-a', 'x@work.example', 'Re: Budget Q3', 'more', 'personal', 1, 'INBOX', 0, 1700001200, '<a12@x>', 'me@a.example', ''),
    ('a13', NULL, 'acc-a', 'y@sub.work.example', 'Budget', 'sub', 'weird', 0, 'INBOX', 0, 1700001300, '<a13@x>', 'me@a.example', ''),
    -- The recipient split (also shown in Important): a whole To address, and a Cc in another case.
    ('a14', NULL, 'acc-a', 'sender@x.example', 'Team note', 'team', 'support', 0, 'INBOX', 0, 1700001400, '<a14@x>', 'a@x.example' || char(10) || 'team@list.example', ''),
    ('a15', NULL, 'acc-a', 'bob@x.example', 'Trip', 'cc', 'travel', 1, 'INBOX', 0, 1700001500, '<a15@x>', 'me@a.example', 'Team@List.example'),
    ('a16', NULL, 'acc-a', 'zed@z.example', 'Hello from Zed', 'zed', 'personal', 0, 'INBOX', 0, 1700001600, '<a16@x>', 'me@a.example', ''),
    ('a17', NULL, 'acc-a', 'agent@travel.example', 'Flights', 'flights', 'finance', 0, 'INBOX', 0, 1700001700, '<a17@x>', 'ateam@list.example', ''),
    -- Rule holds: a18 held by Skip Inbox (left out), a19's released.
    ('a18', NULL, 'acc-a', 'held@rule.example', 'Held', 'held', 'notification', 0, 'INBOX', 0, 1700001800, '<a18@x>', 'me@a.example', ''),
    ('a19', NULL, 'acc-a', 'released@rule.example', 'Released', 'released', 'notification', 0, 'INBOX', 0, 1700001900, '<a19@x>', 'me@a.example', ''),
    ('a20', NULL, 'acc-a', 'deleted@example.com', 'Deleted', 'gone', 'personal', 0, 'INBOX', 1, 1700002000, '<a20@x>', 'me@a.example', ''),
    ('a21', 'thr_t5', 'acc-a', 'alice@example.com', 'Archived', 'arch', 'personal', 0, 'Archive', 0, 1700002100, '<a21@x>', 'me@a.example', ''),
    -- Legacy uid threads group by normalized subject.
    ('a22', 'thr_uid_9', 'acc-a', 'carol@example.com', 'Lunch plans', 'lunch', 'personal', 0, 'INBOX', 0, 1700002200, '<a22@x>', 'me@a.example', ''),
    ('a23', 'thr_uid_10', 'acc-a', 'carol@example.com', 'Re: Lunch plans', 'lunch', 'social', 1, 'INBOX', 0, 1700002300, '<a23@x>', 'me@a.example', ''),
    -- A tie on sent_at (id breaks it) and a message without a date.
    ('a24', NULL, 'acc-a', 'tie@example.com', 'Tie 1', 'tie', 'system', 0, 'INBOX', 0, 1700002400, '<a24@x>', 'me@a.example', ''),
    ('a25', NULL, 'acc-a', 'tie@example.com', 'Tie 2', 'tie', 'system', 1, 'INBOX', 0, 1700002400, '<a25@x>', 'me@a.example', ''),
    ('a26', NULL, 'acc-a', 'nodate@example.com', 'No date', 'nodate', 'personal', 0, 'INBOX', 0, NULL, '<a26@x>', 'me@a.example', ''),
    ('a27', NULL, 'acc-a', 'promo@deals.example', 'Deal', 'deal', 'unknown', 0, 'INBOX', 0, 1700002700, '<a27@x>', 'me@a.example', ''),
    -- acc-b. thr_b1 came back (an unseen return names b01); b04 too, later; b03's return was seen.
    ('b01', 'thr_b1', 'acc-b', 'carol@example.com', 'Hello', 'hi', 'newsletter', 0, 'INBOX', 0, 1700000150, '<b01@x>', 'b@example.com', ''),
    ('b02', 'thr_b1', 'acc-b', 'carol@example.com', 'Re: Hello', 'hi again', 'newsletter', 1, 'INBOX', 0, 1700000250, '<b02@x>', 'b@example.com', ''),
    ('b03', NULL, 'acc-b', 'ping@service.example', 'Ping', 'ping', 'notification', 0, 'INBOX', 0, 1700000350, '<b03@x>', 'b@example.com', ''),
    ('b04', NULL, 'acc-b', 'news@paper.example', 'Weekly', 'news', 'newsletter', 0, 'INBOX', 0, 1700000450, '<b04@x>', 'b@example.com', ''),
    ('b05', 'thr_b2', 'acc-b', 'news2@paper.example', 'Digest', 'digest', 'newsletter', 0, 'INBOX', 0, 1700000550, '<b05@x>', 'b@example.com', ''),
    ('b06', 'thr_b2', 'acc-b', 'B@Example.com', 'Re: Digest', 'reply', 'personal', 1, 'Sent', 0, 1700000650, '<b06@x>', 'news2@paper.example', ''),
    ('b07', NULL, 'acc-b', 'someone@example.org', 'Unknown', 'unknown', 'unknown', 1, 'INBOX', 0, 1700000750, '<b07@x>', 'b@example.com', ''),
    -- A return naming a message only in the Archive doesn't count.
    ('b08', NULL, 'acc-b', 'old@example.org', 'Old', 'old', 'personal', 0, 'Archive', 0, 1700000850, '<b08@x>', 'b@example.com', ''),
    -- acc-c.
    ('c01', 'thr_c1', 'acc-c', 'friend@example.net', 'Dinner', 'dinner', 'personal', 0, 'INBOX', 0, 1700000175, '<c01@x>', 'c@example.com', ''),
    ('c02', NULL, 'acc-c', 'news@paper.example', 'Weekly', 'news', 'newsletter', 1, 'INBOX', 0, 1700000275, '<c02@x>', 'c@example.com', '');

INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
    SELECT account_id, mailbox_path, 1, CAST(substr(id, 2) AS INTEGER) + (unicode(id) - 97) * 100, id FROM messages;

INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at, released_at) VALUES
    ('a18', 'acc-a', 'skipInbox', '["rule_1"]', 1700001800, NULL),
    ('a19', 'acc-a', 'skipInbox', '["rule_1"]', 1700001900, 1700001950);

INSERT INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at) VALUES
    ('a17', 'trips', 'smartInbox', '', 0),
    ('a15', 'trips', 'user', '', 0),
    ('a01', 'promo', 'smartInbox', '', 0),
    ('a04', 'promo', 'smartInbox', '', 0),
    ('a07', 'promo', 'smartInbox', '', 0),
    ('a09', 'promo', 'smartInbox', '', 0),
    ('a11', 'promo', 'smartInbox', '', 0),
    ('a13', 'promo', 'smartInbox', '', 0),
    ('a27', 'promo', 'smartInbox', '', 0),
    ('a27', 'trips', 'smartInbox', '', 0),
    ('a06', 'later', 'smartInbox', '', 0),
    ('b04', 'promo', 'smartInbox', '', 0),
    ('b05', 'promo', 'smartInbox', '', 0),
    ('c01', 'promo', 'user', '', 0),
    ('c02', 'promo', 'smartInbox', '', 0);

INSERT INTO message_label_exclusions (message_id, label_id, created_at) VALUES ('b04', 'promo', 0);

INSERT INTO auto_done_log (message_id, label_id, account_id, done_at) VALUES
    ('a07', 'promo', 'acc-a', 1700003000),
    ('a05', 'promo', 'acc-a', 1700003000);

-- The search index's documents for the query: splits (from:zed). a13's mentions zed, but it's deleted.
INSERT INTO mail_search_documents (message_id, thread_id, account_id, sent_at, sort_date, sender, sender_email, subject,
    is_seen, is_flagged, is_delegated, is_deleted, is_trash, is_inbox, is_sent, has_attachments, has_documents) VALUES
    ('a16', NULL, 'acc-a', 1700001600, 1700001600, 'zed@z.example', 'zed@z.example', 'Hello from Zed', 0, 0, 0, 0, 0, 1, 0, 0, 0),
    ('a13', NULL, 'acc-a', 1700001300, 1700001300, 'zed@sub.work.example', 'zed@sub.work.example', 'Budget', 0, 0, 0, 1, 0, 1, 0, 0, 0),
    ('a11', 'thr_t4', 'acc-a', 1700001100, 1700001100, 'x@work.example', 'x@work.example', 'Budget Q3', 0, 0, 0, 0, 0, 1, 0, 0, 0);
