-- The sync-state query fixture's app-DB rows, for the Swift app DB only (P5-r5): the accounts stay in the app DB.
-- acc-x has core rows but no account, as an account removed while its rows linger.
INSERT INTO accounts (id, display_name, email, username, sent_mailbox, imap_host, imap_port, smtp_host, smtp_port) VALUES
    ('acc-a', 'A', 'a@example.com', 'a', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-b', 'B', 'b@example.com', 'b', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-c', 'C', 'c@example.com', 'c', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-d', 'D', 'd@example.com', 'd', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-e', 'E', 'e@example.com', 'e', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-f', 'F', 'f@example.com', 'f', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587);
