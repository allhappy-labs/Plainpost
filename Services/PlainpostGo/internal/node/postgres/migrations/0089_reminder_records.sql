-- plainpost:expand
-- Retention's hourly look for live reminder records past their month. The table's primary key
-- goes through the account and kind, which that look doesn't name per account. Like every tenant
-- table's index it leads with the tenant, the rows row-level security shows.
CREATE INDEX node_user_records_reminder_retention ON node_user_records (tenant_id, updated_at)
    WHERE kind IN ('reminder_return.v1','reminder_seen.v1') AND NOT deleted;
