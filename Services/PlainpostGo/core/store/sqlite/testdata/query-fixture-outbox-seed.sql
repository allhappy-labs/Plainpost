-- The outbox and ownership query fixture (P5-r4): rows of moved tables that both the Swift app DB
-- (Tests/PlainpostDBTests/CoreOutboxQueryFixtureTests.swift, after query-fixture-outbox-app.sql) and the core
-- (query_outbox_test.go) load. Swift dumps its reads' answers to query-fixture-outbox-expected.json; the Go
-- requests must answer the same. Accounts (app DB): acc-a (Direct, generation 3), acc-b (Sync Node in fallback,
-- generation 5), acc-c (no source row: implicit Direct), acc-d (an orphan membership), acc-e (a missing thread).

INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at) VALUES
    ('acc-a', 'direct', NULL, NULL, NULL, NULL, 3, 0),
    ('acc-b', 'node_backed', 'fallback', 'node-1', 'lmbBbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 'imap:b', 5, 0),
    ('acc-d', 'direct', NULL, NULL, NULL, NULL, 0, 0),
    ('acc-e', 'direct', NULL, NULL, NULL, NULL, 1, 0);

INSERT INTO mailboxes (id, account_id, name, path) VALUES
    ('mb-a-in', 'acc-a', 'Inbox', 'INBOX'), ('mb-a-sent', 'acc-a', 'Sent', 'Sent'), ('mb-a-arc', 'acc-a', 'Archive', 'Archive'),
    ('mb-b-z', 'acc-b', 'Zeta', 'Zeta'), ('mb-b-a', 'acc-b', 'Alpha', 'Alpha'), ('mb-b-in', 'acc-b', 'Inbox', 'INBOX'),
    ('mb-b-lo', 'acc-b', 'alpha', 'alpha'),
    ('mb-c-in', 'acc-c', 'Inbox', 'INBOX'), ('mb-d-in', 'acc-d', 'Inbox', 'INBOX'), ('mb-e-in', 'acc-e', 'Inbox', 'INBOX');

INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES
    ('thr_a1', 'acc-a', 'plan', '[]'), ('thr_a2', 'acc-a', 'weekly', '[]'), ('thr_s', 'acc-a', 'shared', '[]'),
    ('thr_b1', 'acc-b', 'hello', '[]'), ('thr_uid_c1', 'acc-c', 'old topic', '[]');

-- a3 is deleted, a4 has no date, a6 and b3 have no thread; s1 is held by acc-a and acc-b (its acc-b copy in a
-- lower-case 'inbox'); b2 is acc-b's in acc-a's thread; c1/c2 are a legacy per-UID subject group; x1 is acc-c's
-- held only in acc-a's Archive; x2 is acc-b's held only in acc-a's INBOX; n1 has no account (its thread's is acc-b),
-- n2 nothing at all; y1 names a thread with no row.
INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview, smart_category, is_seen, mailbox_path,
    is_deleted, sent_at, rfc_message_id) VALUES
    ('a1', 'thr_a1', 'acc-a', 'alice@example.com', 'Plan', 'p', 'personal', 0, 'INBOX', 0, 100, '<a1@x>'),
    ('a2', 'thr_a1', 'acc-a', 'me@acc-a.example', 'Re: Plan', 'p', 'personal', 1, 'Sent', 0, 200, '<a2@x>'),
    ('a3', 'thr_a1', 'acc-a', 'alice@example.com', 'Re: Plan', 'p', 'personal', 0, 'INBOX', 1, 300, '<a3@x>'),
    ('a4', 'thr_a2', 'acc-a', 'news@paper.example', 'Weekly', 'p', 'newsletter', 0, 'INBOX', 0, NULL, '<a4@x>'),
    ('a5', 'thr_a2', 'acc-a', 'news@paper.example', 'Weekly 2', 'p', 'newsletter', 0, 'INBOX', 0, 500, '<a5@x>'),
    ('a6', NULL, 'acc-a', 'bank@bank.example', 'Lonely', 'p', 'security', 0, 'INBOX', 0, 600, '<a6@x>'),
    ('s1', 'thr_s', 'acc-a', 'carol@example.com', 'Shared', 'p', 'personal', 0, 'INBOX', 0, 700, '<s1@x>'),
    ('b1', 'thr_b1', 'acc-b', 'dave@example.com', 'Hello', 'p', 'personal', 0, 'Zeta', 0, 800, '<b1@x>'),
    ('b2', 'thr_a2', 'acc-b', 'erin@example.com', 'Crossed', 'p', 'personal', 0, 'INBOX', 0, 900, '<b2@x>'),
    ('b3', NULL, 'acc-b', 'frank@example.com', 'Lonely B', 'p', 'personal', 0, 'INBOX', 0, 950, '<b3@x>'),
    ('c1', 'thr_uid_c1', 'acc-c', 'gina@example.com', 'Re: Old topic', 'p', 'personal', 0, 'INBOX', 0, 1000, '<c1@x>'),
    ('c2', 'thr_uid_c2', 'acc-c', 'gina@example.com', 'Old Topic ', 'p', 'personal', 0, 'INBOX', 0, 1100, '<c2@x>'),
    ('x1', NULL, 'acc-c', 'hal@example.com', 'Stray', 'p', 'personal', 0, 'Lost', 0, 1200, '<x1@x>'),
    ('x2', 'thr_b1', 'acc-b', 'ivy@example.com', 'Re: Hello', 'p', 'personal', 0, 'Alpha', 0, 1300, '<x2@x>'),
    ('n1', 'thr_b1', NULL, 'jo@example.com', 'Re: Hello', 'p', 'personal', 0, 'INBOX', 0, 1400, '<n1@x>'),
    ('n2', NULL, NULL, 'kim@example.com', 'Nobody', 'p', 'personal', 0, 'INBOX', 0, 1500, '<n2@x>'),
    ('y1', 'thr_missing', 'acc-e', 'lee@example.com', 'Gone', 'p', 'personal', 0, 'INBOX', 0, 1600, '<y1@x>');

INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
    ('acc-a', 'INBOX', 1, 1, 'a1'), ('acc-a', 'Sent', 1, 2, 'a2'), ('acc-a', 'INBOX', 1, 3, 'a3'),
    ('acc-a', 'INBOX', 1, 4, 'a4'), ('acc-a', 'INBOX', 1, 5, 'a5'), ('acc-a', 'INBOX', 1, 6, 'a6'),
    ('acc-a', 'INBOX', 1, 7, 's1'), ('acc-b', 'inbox', 2, 70, 's1'), ('acc-b', 'INBOX', 2, 71, 's1'),
    ('acc-b', 'Zeta', 2, 1, 'b1'), ('acc-b', 'INBOX', 2, 2, 'b2'),
    ('acc-c', 'INBOX', 3, 1, 'c1'), ('acc-c', 'INBOX', 3, 2, 'c2'),
    ('acc-a', 'Archive', 1, 8, 'x1'), ('acc-a', 'INBOX', 1, 9, 'x2'),
    ('acc-c', 'INBOX', 3, 3, 'y1'),
    -- acc-d's membership of a message that isn't stored.
    ('acc-d', 'INBOX', 4, 1, 'ghost');

INSERT INTO mail_labels (id, title, normalized_title, description, smart_inbox_enabled, scope_account_id, created_at, updated_at) VALUES
    ('lab-g', 'Global', 'global', '', 0, NULL, 0, 0), ('lab-a', 'Mine', 'mine', '', 0, 'acc-a', 0, 0);

-- Rule runs (their runs and rules are app-DB rows): run-1 of a global rule holds an acc-a and an acc-b item, run-2
-- of acc-a's rule only acc-a's, run-3 of a global rule only acc-a's.
INSERT INTO mail_rule_run_items (run_id, ordinal, message_id, account_id, actions_json, job_ids_json, state, error_message, owner_account_id, ownership_kind) VALUES
    ('run-1', 0, 'a1', 'acc-a', '[]', '[]', 'completed', NULL, 'acc-a', 'account'),
    ('run-1', 1, 'b1', 'acc-b', '[]', '[]', 'queued', 'slow', 'acc-b', 'account'),
    ('run-2', 0, 'a2', 'acc-a', '[]', '[]', 'failed', 'boom', 'acc-a', 'account'),
    ('run-3', 0, 'a5', 'acc-a', '[]', '[]', 'completed', NULL, 'acc-a', 'account');

INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at, source_generation) VALUES
    ('drf_dev_1', 'h1', 'acc-a', 'reserved', 10, 11, 3),
    ('drf_dev_1', 'h0', 'acc-a', 'sent', 5, 6, 3),
    ('drf_dev_2', 'h2', 'acc-a', 'submitting', 10, 12, 3),
    ('drf_dev_6', 'h6', 'acc-a', 'uncertain', 10, 13.5, NULL),
    ('drf_dev_5', 'h5', 'acc-b', 'uncertain', 10, 14, 5);

INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES
    ('drf_dev_1', '{"id":"drf_dev_1","accountID":"acc-a","from":"me@acc-a.example","to":["peer@example.com"],"subject":"Re: hello","bodyPlain":"body","createdBy":"device","aiGenerated":false,"sourceThreadID":"thr_a1","inReplyTo":"<a1@x>"}', 'acc-a', 'account'),
    ('drf_dev_2', '{"id":"drf_dev_2","accountID":"acc-a","from":"me@acc-a.example","to":["peer@example.com"],"subject":"Re: hello","bodyPlain":"body","createdBy":"device","aiGenerated":false,"inReplyTo":"<a6@x>"}', 'acc-a', 'account'),
    ('drf_dev_3', '{"id":"drf_dev_3","accountID":"acc-a","from":"me@acc-a.example","to":["peer@example.com"],"subject":"Re: hello","bodyPlain":"body","createdBy":"device","aiGenerated":false,"inReplyTo":"<b1@x>"}', 'acc-a', 'account'),
    ('drf_dev_4', '{"id":"drf_dev_4","accountID":"acc-a","from":"me@acc-a.example","to":["peer@example.com"],"subject":"Re: hello","bodyPlain":"body","createdBy":"device","aiGenerated":false,"sourceThreadID":"thr_a2","scheduledSendAt":800000000}', 'acc-a', 'account'),
    ('drf_dev_5', '{"id":"drf_dev_5","accountID":"acc-b","from":"me@acc-b.example","to":["peer@example.com"],"subject":"Re: hello","bodyPlain":"body","createdBy":"device","aiGenerated":false,"sourceThreadID":"thr_b1"}', 'acc-b', 'account'),
    ('drf_dev_6', '{"id":"drf_dev_6","accountID":"acc-a","from":"me@acc-a.example","to":["peer@example.com"],"subject":"New","bodyPlain":"body","createdBy":"device","aiGenerated":false}', 'acc-a', 'account'),
    ('drf_web_1', '{"id":"drf_web_1","accountID":"acc-a","from":"me@acc-a.example","to":["peer@example.com"],"subject":"Re: hello","bodyPlain":"body","createdBy":"web","aiGenerated":false,"sourceThreadID":"thr_a1"}', 'acc-a', 'account'),
    ('drf_ai_j1', '{"id":"drf_ai_j1","accountID":"acc-a","from":"me@acc-a.example","to":["peer@example.com"],"subject":"Re: hello","bodyPlain":"body","createdBy":"local-operation-agent","aiGenerated":true,"sourceThreadID":"thr_a2"}', 'acc-a', 'account'),
    ('drf_dev_7', '{"id":"drf_dev_7","accountID":"acc-c","from":"me@acc-c.example","to":["peer@example.com"],"subject":"Re: hello","bodyPlain":"body","createdBy":"device","aiGenerated":false,"inReplyTo":"<c2@x>"}', 'acc-c', 'account'),
    ('drf_leg_1', '{"id":{"rawValue":"drf_leg_1"},"accountID":{"rawValue":"acc-a"},"createdBy":"legacy","sourceThreadID":{"rawValue":"thr_a1"}}', NULL, 'shared'),
    ('drf_leg_2', '{"id":{"rawValue":"drf_leg_2"},"accountID":{"rawValue":"acc-a"},"createdBy":"legacy","inReplyTo":"<a6@x>"}', NULL, 'shared');


INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES
    ('req_1', '{"id":"req_1","draftID":"drf_dev_1","requestedBy":"device","status":"pending","requestedDraftHash":"h-drf_dev_1","riskScore":1,"riskFlags":[]}', 'acc-a', 'account'),
    ('req_2', '{"id":"req_2","draftID":"drf_dev_5","requestedBy":"device","status":"approved","requestedDraftHash":"h-drf_dev_5","riskScore":1,"riskFlags":[]}', 'acc-b', 'account'),
    ('req_3', '{"id":"req_3","draftID":"drf_web_1","requestedBy":"device","status":"denied","requestedDraftHash":"h-drf_web_1","riskScore":1,"riskFlags":[]}', 'acc-a', 'account'),
    ('req_4', '{"id":"req_4","draftID":"drf_dev_7","requestedBy":"device","status":"pending","requestedDraftHash":"h-drf_dev_7","riskScore":1,"riskFlags":[]}', 'acc-c', 'account');
