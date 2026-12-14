-- The label query fixture's app-DB rows, for the Swift app DB only (P5-r3): accounts, the rule run the run items
-- belong to, and the sender pinned to Important (passed to the core in the triage context of
-- query-fixture-labels-expected.json).
INSERT INTO accounts (id, display_name, email, username, sent_mailbox, imap_host, imap_port, smtp_host, smtp_port) VALUES
    ('acc-a', 'A', 'Me@A.example', 'a', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-b', 'B', 'b@example.com', 'b', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587);

INSERT INTO sender_split_overrides (address, record_id, target_split_id, updated_at) VALUES
    ('VIP@example.com', 's_1', 'important', 1700000020);

INSERT INTO mail_rule_runs (id, rule_id, created_at, total_items, enqueued_items) VALUES
    ('run-1', 'rule_1', 1700000000, 7, 5),
    ('run-2', 'rule_2', 1700000000, 0, 0);
