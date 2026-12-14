
CREATE TABLE IF NOT EXISTS calendar_connections (
 account_id TEXT NOT NULL, id TEXT NOT NULL,
 generation INTEGER NOT NULL CHECK(generation>=1),
 enabled INTEGER NOT NULL,
 provider_kind TEXT NOT NULL,
 endpoint TEXT NOT NULL DEFAULT '', username TEXT NOT NULL DEFAULT '',
 sending_mailbox BLOB, attendee_address TEXT NOT NULL DEFAULT '',
 delivery_owner TEXT NOT NULL,
 PRIMARY KEY(account_id,id)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS calendar_setup (
 account_id TEXT NOT NULL,
 operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 connection_id TEXT NOT NULL,
 expected_generation INTEGER NOT NULL,
 generation INTEGER NOT NULL CHECK(generation BETWEEN 1 AND 9007199254740991),
 trust_epoch INTEGER NOT NULL CHECK(trust_epoch>0),
 authorization_digest BLOB CHECK(authorization_digest IS NULL OR length(authorization_digest)=32),
 request_digest BLOB NOT NULL CHECK(length(request_digest)=32),
 state TEXT NOT NULL,
 terminal_result BLOB CHECK(terminal_result IS NULL OR length(terminal_result)<=1048576),
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,connection_id) REFERENCES calendar_connections(account_id,id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE UNIQUE INDEX IF NOT EXISTS calendar_setup_code ON calendar_setup(account_id,authorization_digest) WHERE authorization_digest IS NOT NULL;
CREATE INDEX IF NOT EXISTS calendar_setup_connection ON calendar_setup(account_id,connection_id,state);
CREATE TABLE IF NOT EXISTS calendar_disconnect (
 account_id TEXT NOT NULL,
 operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 connection_id TEXT NOT NULL,
 generation INTEGER NOT NULL,
 trust_epoch INTEGER NOT NULL,
 request_digest BLOB NOT NULL CHECK(length(request_digest)=32),
 result BLOB NOT NULL,
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,connection_id) REFERENCES calendar_connections(account_id,id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS calendar_operations (
 account_id TEXT NOT NULL, operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 connection_id TEXT NOT NULL,
 connection_generation INTEGER NOT NULL CHECK(connection_generation>=1),
 request_digest BLOB NOT NULL CHECK(length(request_digest)=32), command BLOB NOT NULL, request_body BLOB NOT NULL,
 delivery_owner TEXT NOT NULL,
 calendar_state TEXT NOT NULL, delivery_state TEXT NOT NULL,
 result_code TEXT NOT NULL DEFAULT '', event_id TEXT NOT NULL, revision TEXT NOT NULL DEFAULT '',
 lease_owner TEXT, lease_until INTEGER,
 created_at INTEGER NOT NULL,
 resolved_event BLOB CHECK(resolved_event IS NULL OR length(resolved_event)<=65536),
 frozen_operation BLOB CHECK(frozen_operation IS NULL OR length(frozen_operation)<=12582912),
 intent_digest BLOB, hidden_provider_id TEXT,
 sent_copy TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts>=0),
 reconcile_attempts INTEGER NOT NULL DEFAULT 0 CHECK(reconcile_attempts>=0),
 payload_scrubbed INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(account_id,operation_id),
 CHECK((lease_owner IS NULL)=(lease_until IS NULL)),
 CHECK((frozen_operation IS NULL AND intent_digest IS NULL) OR (frozen_operation IS NOT NULL AND length(intent_digest)=32)),
 CHECK(hidden_provider_id IS NULL OR length(CAST(hidden_provider_id AS BLOB)) BETWEEN 1 AND 4096),
 FOREIGN KEY(account_id,connection_id) REFERENCES calendar_connections(account_id,id) ON DELETE CASCADE
);
-- ClaimPending's walk: the work index holds only operations a worker may still claim, oldest first.
CREATE INDEX IF NOT EXISTS calendar_operations_work ON calendar_operations(created_at,operation_id)
 WHERE frozen_operation IS NOT NULL AND (calendar_state IN ('pending','in_flight','uncertain') OR delivery_state IN ('pending','in_flight'));
CREATE INDEX IF NOT EXISTS calendar_operations_intent ON calendar_operations(account_id,intent_digest,created_at);
CREATE INDEX IF NOT EXISTS calendar_operations_hidden ON calendar_operations(account_id,connection_id,hidden_provider_id) WHERE hidden_provider_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS calendar_operations_connection ON calendar_operations(account_id,connection_id,connection_generation);
CREATE INDEX IF NOT EXISTS calendar_operations_created ON calendar_operations(account_id,created_at);
CREATE TABLE IF NOT EXISTS calendar_operation_aliases (
 account_id TEXT NOT NULL, operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 canonical_id TEXT NOT NULL, request_digest BLOB NOT NULL CHECK(length(request_digest)=32),
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,canonical_id) REFERENCES calendar_operations(account_id,operation_id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS calendar_operation_aliases_canonical ON calendar_operation_aliases(account_id,canonical_id);
-- An admitted operation's identity and frozen intent never change; a scrub (disconnect) only ever removes payloads.
CREATE TRIGGER IF NOT EXISTS calendar_operation_immutable BEFORE UPDATE ON calendar_operations
WHEN NEW.account_id IS NOT OLD.account_id OR NEW.operation_id IS NOT OLD.operation_id OR NEW.connection_id IS NOT OLD.connection_id
 OR NEW.connection_generation IS NOT OLD.connection_generation OR NEW.request_digest IS NOT OLD.request_digest
 OR NEW.command IS NOT OLD.command OR NEW.request_body IS NOT OLD.request_body OR NEW.delivery_owner IS NOT OLD.delivery_owner
 OR NEW.created_at IS NOT OLD.created_at OR NEW.resolved_event IS NOT OLD.resolved_event
 OR NEW.intent_digest IS NOT OLD.intent_digest OR NEW.hidden_provider_id IS NOT OLD.hidden_provider_id
 OR (OLD.payload_scrubbed AND NOT NEW.payload_scrubbed)
 OR (NEW.frozen_operation IS NOT OLD.frozen_operation AND (OLD.payload_scrubbed OR NOT NEW.payload_scrubbed OR NEW.frozen_operation IS NULL))
BEGIN SELECT RAISE(ABORT, 'immutable calendar operation'); END;
