-- What Swift's release builds left behind in the search documents of a file they projected (plan decision 9, the
-- R4-input gap), applied after the projection on both sides (search-repair-synthetic.sql). search_repair_expected
-- lists the documents the repair pass must rewrite, and why; it must rewrite no other.
CREATE TABLE search_repair_expected (message_id TEXT PRIMARY KEY NOT NULL, reason TEXT NOT NULL);

-- The legacy label backfill (migration v27) rewrote labels_json in a release build without refreshing the search
-- row, so the row keeps the labels it had.
INSERT INTO search_repair_expected (message_id, reason)
SELECT id, 'label' FROM messages WHERE CAST(substr(id, 3) AS INTEGER) % 53 = 0;
UPDATE messages SET labels_json = '["Legacy Receipts"]'
WHERE id IN (SELECT message_id FROM search_repair_expected WHERE reason = 'label');

-- The HTML backfill hadn't reached an HTML-only message: its row has no body text, nor the fingerprint of the HTML.
INSERT OR IGNORE INTO search_repair_expected (message_id, reason)
SELECT m.id, 'html' FROM messages m
WHERE m.body_text = '' AND m.body_html IS NOT NULL AND CAST(substr(m.id, 3) AS INTEGER) % 35 = 0;
UPDATE mail_search_documents SET body_text = '', body_source_fingerprint = NULL
WHERE message_id IN (SELECT message_id FROM search_repair_expected WHERE reason = 'html');
