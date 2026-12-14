-- Reconciliation of an uncertain provider write has its own bounded budget,
-- independent of how many times a pending dispatch was retried.
ALTER TABLE node_calendar_operations
 ADD COLUMN reconcile_attempts BIGINT NOT NULL DEFAULT 0,
 ADD CONSTRAINT node_calendar_operation_reconcile_attempts_valid CHECK(reconcile_attempts>=0);
UPDATE node_calendar_operations SET reconcile_attempts=0 WHERE calendar_state='uncertain';
