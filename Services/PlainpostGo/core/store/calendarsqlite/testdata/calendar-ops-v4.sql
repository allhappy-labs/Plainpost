
CREATE INDEX IF NOT EXISTS calendar_operations_delivery_queued ON calendar_operations(account_id,operation_id) WHERE delivery_state='queued';
