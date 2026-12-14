-- plainpost:expand
-- Auto Done's shared log (auto_done.v1, one record per Node message a device marked Done or the person kept in the
-- Inbox) ends with the reminder records, a month after its last change: retention's hourly look now names three
-- kinds. The new index's predicate takes in the old one's, so an older binary's two-kind look still uses it.
CREATE INDEX node_user_records_device_record_retention ON node_user_records (tenant_id, updated_at)
    WHERE kind IN ('reminder_return.v1','reminder_seen.v1','auto_done.v1') AND NOT deleted;
DROP INDEX node_user_records_reminder_retention;
