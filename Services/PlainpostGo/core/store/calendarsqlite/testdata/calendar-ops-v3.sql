
CREATE TABLE IF NOT EXISTS calendar_node_intents (
 account_id TEXT NOT NULL, operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 512),
 kind TEXT NOT NULL, command BLOB NOT NULL, state TEXT NOT NULL, receipt BLOB,
 created_at INTEGER NOT NULL, sent_at INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL,
 next_check INTEGER, checks INTEGER NOT NULL DEFAULT 0 CHECK(checks>=0),
 PRIMARY KEY(account_id,operation_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS calendar_node_intents_due ON calendar_node_intents(next_check) WHERE next_check IS NOT NULL;
CREATE INDEX IF NOT EXISTS calendar_node_intents_updated ON calendar_node_intents(updated_at);
