CREATE TABLE IF NOT EXISTS calendar_node_intent_scopes (
 account_id TEXT NOT NULL, operation_id TEXT NOT NULL, node_id TEXT NOT NULL,
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,operation_id) REFERENCES calendar_node_intents(account_id,operation_id) ON UPDATE CASCADE ON DELETE CASCADE
) WITHOUT ROWID;