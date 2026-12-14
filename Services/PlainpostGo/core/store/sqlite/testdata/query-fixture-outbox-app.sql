-- The outbox and ownership query fixture's app-DB rows, for the Swift app DB only (P5-r4): accounts, rules and
-- their runs, deletion intents, and the thread-keyed caches the change log's follow-ups keep.
INSERT INTO accounts (id, display_name, email, username, sent_mailbox, imap_host, imap_port, smtp_host, smtp_port) VALUES
    ('acc-a', 'A', 'me@acc-a.example', 'a', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-b', 'B', 'me@acc-b.example', 'b', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-c', 'C', 'me@acc-c.example', 'c', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-d', 'D', 'me@acc-d.example', 'd', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587),
    ('acc-e', 'E', 'me@acc-e.example', 'e', 'Sent', 'imap.example.com', 993, 'smtp.example.com', 587);

INSERT INTO mail_rules (id, name, is_enabled, scope_account_id, created_at, updated_at) VALUES
    ('r-global', 'Global', 1, NULL, 0, 0), ('r-a', 'Mine', 1, 'acc-a', 0, 0);
INSERT INTO mail_rule_runs (id, rule_id, created_at, total_items, enqueued_items) VALUES
    ('run-1', 'r-global', 0, 2, 2), ('run-2', 'r-a', 0, 1, 1), ('run-3', 'r-global', 0, 1, 1);
INSERT INTO mail_rule_label_actions (rule_id, label_id, ordinal) VALUES
    ('r-global', 'lab-a', 0), ('r-a', 'lab-gone', 0);

-- acc-a's intent matches its Direct source; acc-b's names a generation but its source is a Sync Node's; acc-c's
-- names one with no source row; acc-e's names none.
INSERT INTO account_deletion_intents (account_id, credential_record_keys_json, created_at, direct_source_generation) VALUES
    ('acc-a', '[]', 0, 3), ('acc-b', '[]', 0, 5), ('acc-c', '[]', 0, 7), ('acc-e', '[]', 0, NULL);

INSERT INTO auto_drafts (message_id, account_id, thread_key, replies_json, provider_id, model_id, created_at) VALUES
    ('a1', 'acc-a', 'thr_a1', '[]', 'p', 'm', 0), ('a2', 'acc-a', 'thr_a1', '[]', 'p', 'm', 0),
    ('a4', 'acc-a', 'thr_old', '[]', 'p', 'm', 0), ('a5', 'acc-a', 'thr_a2', '[]', 'p', 'm', 0),
    ('a6', 'acc-a', 'message_a6', '[]', 'p', 'm', 0), ('c1', 'acc-c', 'legacy_subject_old topic', '[]', 'p', 'm', 0),
    ('ghost', 'acc-a', 'thr_a1', '[]', 'p', 'm', 0);
INSERT INTO thread_summaries (account_id, thread_key, version, text, provider_id, model_id, created_at) VALUES
    ('acc-a', 'thr_old', 'v', 't', 'p', 'm', 0), ('acc-a', 'thr_a2', 'v', 't', 'p', 'm', 0),
    ('acc-a', 'message_a6', 'v', 't', 'p', 'm', 0), ('acc-c', 'legacy_subject_old topic', 'v', 't', 'p', 'm', 0),
    ('acc-c', 'legacy_subject_gone', 'v', 't', 'p', 'm', 0), ('acc-a', 'message_a5', 'v', 't', 'p', 'm', 0);
