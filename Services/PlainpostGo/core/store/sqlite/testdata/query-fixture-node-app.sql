-- The Node reads' query fixture's app-DB rows (P6-q), for the Swift app DB only: the accounts whose names
-- pendingDirectDeferrals shows (acc-n3 has none, so its deferral isn't shown).
INSERT INTO accounts (id, display_name, email, username, sent_mailbox, imap_host, imap_port, smtp_host, smtp_port) VALUES
    ('acc-n1', 'Node One', 'me@n1.example', 'n1', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-n2', 'Node Two', 'me@n2.example', 'n2', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-d', 'Direct', 'me@d.example', 'd', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587);
