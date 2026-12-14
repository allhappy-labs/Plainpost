-- plainpost:expand
-- plainpost:no-transaction
-- The unread counts (the app badge with every notification, and the folder
-- counts the apps ask for) read every membership of the account and opened
-- each one's flags to find the unread ones: work that grew with the mailbox,
-- not with what is unread, on every new message.
--
-- This index holds only the memberships that are neither seen nor deleted,
-- keyed by their mailbox, so a count reads the unread ones alone. The count's
-- query states the same condition, which is how the planner knows it may use
-- the index. Built CONCURRENTLY; the DROP removes what an interrupted build
-- left behind.
DROP INDEX CONCURRENTLY IF EXISTS node_memberships_unread;
CREATE INDEX CONCURRENTLY IF NOT EXISTS node_memberships_unread ON node_memberships (tenant_id, account_id, logical_mailbox, provider_mailbox_id, epoch, message_id) WHERE NOT (COALESCE(flags, '[]'::jsonb) ?| ARRAY['seen','deleted']);
