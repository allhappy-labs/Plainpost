-- The repair pass's synthetic corpus (Spec A phase 5, P5-S1's gate, plan decision 9): 10,000 messages with what the
-- search projection reads, written the same way into an app DB by the Swift capture
-- (Tests/PlainpostDBTests/SearchRepairCorpusFixtureTests.swift) and into a core file by the Go gate
-- (core/store/sqlite/search_repair_test.go). Each side then projects every message with its own projection writer
-- and the sync metadata in search_repair_metadata, applies search-repair-gaps.sql, and digests the documents.
-- Only columns the app DB and the core share are written.

INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES
    ('g-inbox', 'acc-g', 'Inbox', 'INBOX', '\Inbox'),
    ('g-sent', 'acc-g', 'Sent Mail', '[Gmail]/Sent Mail', '\Sent'),
    ('g-bin', 'acc-g', 'Bin', '[Gmail]/Bin', '\Trash'),
    ('g-all', 'acc-g', 'All Mail', '[Gmail]/All Mail', '\All'),
    ('g-alpha', 'acc-g', 'Project Alpha', 'Project Alpha', NULL),
    ('i-inbox', 'acc-i', 'INBOX', 'INBOX', NULL),
    ('i-sent', 'acc-i', 'Sent Messages', 'Sent Messages', NULL),
    ('i-trash', 'acc-i', 'Deleted Messages', 'Deleted Messages', NULL),
    ('i-archive', 'acc-i', 'Archive', 'Archive', '\Archive'),
    ('i-kunden', 'acc-i', 'Kunden/Über', 'Kunden/&ANw-ber', NULL),
    ('d-inbox', 'acc-d', 'Posteingang', 'INBOX', NULL),
    ('d-sent', 'acc-d', 'Gesendet', 'INBOX.Gesendet', NULL),
    ('d-trash', 'acc-d', 'Papierkorb', 'INBOX.Papierkorb', NULL),
    ('d-junk', 'acc-d', 'Junk', 'INBOX.Junk', '\Junk'),
    ('d-items', 'acc-d', 'Sent Items', 'Sent Items', NULL);

CREATE TABLE search_repair_metadata (
    message_id TEXT PRIMARY KEY NOT NULL,
    to_json TEXT NOT NULL,
    cc_json TEXT NOT NULL,
    bcc_json TEXT NOT NULL,
    attachments_json TEXT NOT NULL,
    identifiers_json TEXT NOT NULL
);

WITH RECURSIVE generated(value) AS (
    SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < 10000
), shaped AS (
    SELECT
        value,
        printf('m-%05d', value) AS id,
        CASE value % 3 WHEN 0 THEN 'acc-g' WHEN 1 THEN 'acc-i' ELSE 'acc-d' END AS account,
        CASE value % 7
            WHEN 0 THEN 'alice' WHEN 1 THEN 'Bob.Smith' WHEN 2 THEN 'carol_ann' WHEN 3 THEN 'dave-o'
            WHEN 4 THEN 'Eve' WHEN 5 THEN 'frank+news' ELSE 'zoë'
        END AS local_part
    FROM generated
)
INSERT INTO messages (
    id, account_id, thread_id, from_email, from_display_name, subject, preview, body_text, body_html,
    smart_category, labels_json, is_seen, mailbox_path, is_deleted, sent_at, rfc_message_id, in_reply_to,
    references_json, reply_to_email, to_emails, cc_emails
)
SELECT
    id,
    account,
    CASE WHEN value % 23 = 0 THEN NULL ELSE printf('thr-%04d', value / 4) END,
    CASE value % 5
        WHEN 0 THEN local_part || '@Example.com'
        WHEN 1 THEN ' ' || local_part || '@example.org '
        ELSE local_part || printf('%d@example.net', value % 41)
    END,
    CASE
        WHEN value % 11 = 0 THEN NULL
        WHEN value % 13 = 0 THEN '  '
        WHEN value % 7 = 6 THEN printf('Zoë Ångström %d', value % 17)
        WHEN value % 7 = 3 THEN printf('O''Brien, Dave (%d)', value % 9)
        ELSE printf('Person %d', value % 50)
    END,
    CASE value % 9
        WHEN 0 THEN printf('Re: Budget review %d', value)
        WHEN 1 THEN printf('Fwd: Café menu — %d', value % 30)
        WHEN 2 THEN 'Quarterly project update'
        WHEN 3 THEN printf('Rechnung Nr. %d für März', value)
        WHEN 4 THEN printf('Flight to Lisbon 🛫 %d', value % 12)
        WHEN 5 THEN ''
        WHEN 6 THEN printf('[list] Weekly digest #%d', value % 52)
        WHEN 7 THEN printf('日本語の件名 %d', value % 8)
        ELSE printf('Meeting notes: "%d" & follow-ups', value)
    END,
    printf('Preview %d of the message, with a few words.', value),
    CASE
        WHEN value % 5 = 0 THEN ''
        WHEN value % 17 = 0 THEN printf('Plain body %d with ünïcödé, an emoji 😀 and tabs	inside.', value)
        ELSE printf('Plain body %d: project notes, milestones and the budget for the next quarter.', value)
    END,
    CASE
        WHEN value % 5 = 0 THEN CASE (value / 5) % 12
            WHEN 0 THEN printf('<p>HTML body %d with a <b>bold</b> word &amp; an entity.</p>', value)
            WHEN 1 THEN printf('<html><head><style>p { color: red; }</style><title>T</title></head><body><p>Styled %d</p><script>var x = 1;</script></body></html>', value)
            WHEN 2 THEN printf('<ul><li>First item %d</li><li>Second&nbsp;item</li></ul><ol><li>One</li><li>Two</li></ol>', value)
            WHEN 3 THEN printf('<table><tr><td>Cell %d</td><td>Other cell</td></tr><tr><td>Row two</td><td>&euro;12,50</td></tr></table>', value)
            WHEN 4 THEN printf('<div>Line one %d<br>Line two<br/>Line three</div><div>Next block</div>', value)
            WHEN 5 THEN printf('<p>Visit <a href="https://example.com/%d">our site</a> or <img src="x.png" alt="the logo"> today.</p>', value)
            WHEN 6 THEN printf('<blockquote>Quoted %d</blockquote><pre>  preformatted   text  </pre><h1>Heading</h1>', value)
            WHEN 7 THEN printf('<!-- a comment --><p>Entities: &lt;tag&gt; &quot;quoted&quot; &#39;apos&#39; &#x1F600; %d</p>', value)
            WHEN 8 THEN printf('<p>Grüße aus München, Straße %d.</p><p>日本語のテキスト。</p>', value)
            WHEN 9 THEN printf('<div><div><span>Nested %d</span></div></div><p></p><p>   </p>', value)
            WHEN 10 THEN '<p></p>'
            ELSE printf('Plain text inside html field %d &amp; more', value)
        END
        WHEN value % 5 = 1 THEN printf('<p>HTML alternative %d that the plain part overrides.</p>', value)
        ELSE NULL
    END,
    CASE value % 4 WHEN 0 THEN 'personal' WHEN 1 THEN 'newsletter' WHEN 2 THEN 'receipt' ELSE 'notification' END,
    CASE
        WHEN value % 19 = 0 THEN '["Receipts"]'
        WHEN value % 29 = 0 THEN '["flagged"]'
        WHEN value % 31 = 0 THEN '["Delegated", "Work"]'
        WHEN value % 43 = 0 THEN '["Ünïcode label", "a-b", "a_b"]'
        ELSE '[]'
    END,
    CASE WHEN value % 3 = 0 THEN 0 ELSE 1 END,
    CASE value % 3
        WHEN 0 THEN CASE value % 6 WHEN 0 THEN 'INBOX' ELSE CASE WHEN value % 4 = 1 THEN '[Gmail]/Bin' ELSE '[Gmail]/Sent Mail' END END
        WHEN 1 THEN CASE value % 5 WHEN 0 THEN 'Deleted Messages' WHEN 1 THEN 'Kunden/&ANw-ber' ELSE 'INBOX' END
        ELSE CASE value % 4 WHEN 0 THEN 'INBOX.Papierkorb' WHEN 1 THEN 'INBOX.Gesendet' WHEN 2 THEN 'Sent Items' ELSE 'INBOX' END
    END,
    CASE WHEN value % 101 = 0 THEN 1 ELSE 0 END,
    CASE WHEN value % 37 = 0 THEN NULL ELSE 1767225600 - value * 613 END,
    printf('<msg-%d@example.com>', value),
    CASE WHEN value % 4 = 0 THEN NULL ELSE printf('<msg-%d@example.com>', value - 1) END,
    '[]',
    NULL,
    CASE value % 4
        WHEN 0 THEN 'me@example.com'
        WHEN 1 THEN printf('Bob.Smith@example.com' || char(10) || 'alice%d@Example.com', value % 13)
        WHEN 2 THEN 'zed@example.com' || char(10) || 'a_b@example.com' || char(10) || 'a-b@example.com' || char(10) || 'a.b@example.com'
        ELSE ''
    END,
    CASE WHEN value % 6 = 0 THEN 'cc1@example.com' || char(10) || 'Cc2@Example.com' ELSE '' END
FROM shaped;

-- The sync metadata each projection gets (IncomingMessageSearchMetadata): recipients as the sync saw them (the
-- messages row's to and cc, plus a bcc), attachments and the message identifiers.
WITH RECURSIVE generated(value) AS (
    SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < 10000
)
INSERT INTO search_repair_metadata (message_id, to_json, cc_json, bcc_json, attachments_json, identifiers_json)
SELECT
    printf('m-%05d', value),
    CASE value % 4
        WHEN 0 THEN '["me@example.com"]'
        WHEN 1 THEN printf('["Bob.Smith@example.com", "alice%d@Example.com"]', value % 13)
        WHEN 2 THEN '["zed@example.com", "a_b@example.com", "a-b@example.com", "a.b@example.com", "1st@example.com"]'
        ELSE '[]'
    END,
    CASE WHEN value % 6 = 0 THEN '["cc1@example.com", "Cc2@Example.com"]' ELSE '[]' END,
    CASE WHEN value % 10 = 0 THEN '["hidden@example.com", "Archive@Example.com"]' ELSE '[]' END,
    CASE value % 8
        WHEN 0 THEN printf('[{"filename": "report-%d.pdf", "mimeType": "application/pdf"}, {"filename": "Image.PNG", "mimeType": null}]', value)
        WHEN 3 THEN '[{"filename": "notes.txt", "mimeType": "application/octet-stream"}, {"filename": "data.csv", "mimeType": "text/csv"}]'
        WHEN 5 THEN '[{"filename": "photo.jpg", "mimeType": "image/jpeg"}, {"filename": "photo.jpg", "mimeType": "image/jpeg"}]'
        WHEN 6 THEN '[{"filename": "Zeitplan Über.docx", "mimeType": null}, {"filename": "archive.zip", "mimeType": "application/zip"}]'
        ELSE '[]'
    END,
    CASE WHEN value % 4 = 0
        THEN printf('["<msg-%d@example.com>"]', value)
        ELSE printf('["<msg-%d@example.com>", "<msg-%d@example.com>", "<root@example.com>"]', value, value - 1)
    END
FROM generated;

-- Memberships: one per message, a second for every ninth (an All Mail or Archive copy); IMAP flags in the forms
-- servers send; an INTERNALDATE where the message has no sent time.
WITH RECURSIVE generated(value) AS (
    SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < 10000
)
INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags, internal_date)
SELECT m.account_id, m.mailbox_path, 1, value + 1, m.id,
    CASE value % 6
        WHEN 0 THEN '\Seen'
        WHEN 1 THEN '\Flagged'
        WHEN 2 THEN '(\Flagged \Seen)'
        WHEN 3 THEN '$Delegated'
        WHEN 4 THEN '\Seen,\Flagged'
        ELSE ''
    END,
    CASE WHEN m.sent_at IS NULL THEN 1767225600 - value * 7 ELSE NULL END
FROM generated
JOIN messages m ON m.id = printf('m-%05d', value);

INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags, internal_date)
SELECT m.account_id,
    CASE m.account_id WHEN 'acc-g' THEN '[Gmail]/All Mail' WHEN 'acc-i' THEN 'Archive' ELSE 'INBOX' END,
    2, CAST(substr(m.id, 3) AS INTEGER) + 1, m.id, '', NULL
FROM messages m
WHERE CAST(substr(m.id, 3) AS INTEGER) % 9 = 0;
