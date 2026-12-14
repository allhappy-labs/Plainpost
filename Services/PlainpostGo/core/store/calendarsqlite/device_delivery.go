package calendarsqlite

// The device's queued delivery (P7-e1, decision 8): the durable group's version 4 adds the partial index the
// worker's reconciliation of queued deliveries walks (QueuedDeliveries). The state itself needs no DDL: step states
// are checked in Go (storerules.DeviceStepValid), not by CHECK constraints.
func init() {
	addOpsMigration(4, `
CREATE INDEX IF NOT EXISTS calendar_operations_delivery_queued ON calendar_operations(account_id,operation_id) WHERE delivery_state='queued';
`)
}
