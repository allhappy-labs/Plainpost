-- The query fixture's accounts, for the Swift app DB only (accounts stay there); the core gets each account's
-- Sent folder from query-fixture-expected.json's sentMailboxes.
INSERT INTO accounts (id, display_name, email, username, sent_mailbox, imap_host, imap_port, smtp_host, smtp_port) VALUES
    ('acc-a', 'A', 'a@example.com', 'a', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-b', 'B', 'b@example.com', 'b', '[Gmail]/Sent Mail', 'imap.gmail.com', 993, 'smtp.gmail.com', 587),
    ('acc-n', 'N', 'n@example.com', 'n', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587);
