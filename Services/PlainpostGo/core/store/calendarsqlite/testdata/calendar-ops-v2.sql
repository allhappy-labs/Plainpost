
DROP INDEX IF EXISTS calendar_operations_work;
CREATE INDEX IF NOT EXISTS calendar_operations_claim ON calendar_operations(created_at,operation_id)
 WHERE frozen_operation IS NOT NULL AND NOT payload_scrubbed AND (calendar_state IN ('pending','in_flight') OR (calendar_state='uncertain' AND reconcile_attempts<12) OR (calendar_state='confirmed' AND delivery_state IN ('pending','in_flight')));
CREATE INDEX IF NOT EXISTS calendar_operations_calendar_in_flight ON calendar_operations(account_id) WHERE calendar_state='in_flight';
CREATE INDEX IF NOT EXISTS calendar_operations_delivery_in_flight ON calendar_operations(account_id) WHERE delivery_state='in_flight';
CREATE INDEX IF NOT EXISTS calendar_setup_in_flight ON calendar_setup(account_id) WHERE state='in_flight';
CREATE TABLE IF NOT EXISTS calendar_carry_over_erasures (
 account_id TEXT NOT NULL, message_id TEXT NOT NULL,
 PRIMARY KEY(account_id,message_id)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS calendar_carry_over_failures (
 aside TEXT NOT NULL PRIMARY KEY, attempts INTEGER NOT NULL CHECK(attempts>=1), last_error TEXT NOT NULL,
 kept TEXT, failed_at INTEGER NOT NULL
) WITHOUT ROWID;
