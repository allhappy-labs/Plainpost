-- The split query fixture's app-DB rows, for the Swift app DB only (P5-T1): accounts, sender overrides and reminder
-- returns stay in the app DB, and the core gets them in the triage context (query-fixture-split-expected.json's
-- context, which the Swift builder read). The splits are written by the capture test.
INSERT INTO accounts (id, display_name, email, username, sent_mailbox, imap_host, imap_port, smtp_host, smtp_port) VALUES
    ('acc-a', 'A', 'Me@A.example', 'a', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-b', 'B', 'b@example.com', 'b', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-c', 'C', 'c@example.com', 'c', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587);

-- Pins: to a split, to Important (stored in another case), to a removed split, and a13's sender to the team split.
INSERT INTO sender_split_overrides (address, record_id, target_split_id, updated_at) VALUES
    ('moved@shop.test', 's_1', 'newsletters', 1700000010),
    ('Pinned@VIP.example', 's_2', 'important', 1700000020),
    ('gone@old.example', 's_3', 'removed', 1700000030),
    ('y@sub.work.example', 's_4', 'team', 1700000040);

INSERT INTO reminder_returns (job_id, account_id, rfc_message_ids_json, subject, sender, returned_at, seen_at) VALUES
    ('j1', 'acc-b', '["<b01@x>"]', 'Hello', 'carol@example.com', 1700009000, NULL),
    ('j2', 'acc-b', '["<b04@x>"]', 'Weekly', 'news@paper.example', 1700009500, NULL),
    ('j3', 'acc-b', '["<b03@x>"]', 'Ping', 'ping@service.example', 1700009600, 1700009700),
    ('j4', 'acc-b', '["<b08@x>"]', 'Old', 'old@example.org', 1700009900, NULL),
    ('j5', 'acc-a', '["<a23@x>"]', 'Lunch', 'carol@example.com', 1700009200, NULL),
    ('j6', 'acc-a', '["<a04@x>","<missing@x>"]', 'Weekly', 'news@paper.example', 1700008000, NULL);
INSERT INTO reminder_return_messages (job_id, account_id, rfc_message_id) VALUES
    ('j1', 'acc-b', '<b01@x>'), ('j2', 'acc-b', '<b04@x>'), ('j3', 'acc-b', '<b03@x>'), ('j4', 'acc-b', '<b08@x>'),
    ('j5', 'acc-a', '<a23@x>'), ('j6', 'acc-a', '<a04@x>'), ('j6', 'acc-a', '<missing@x>');
